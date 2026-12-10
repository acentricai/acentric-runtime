// Package sandbox provides machines.SandboxProvider implementations.
// BoatProvider integrates with Boat (boat.dev) cloud sandboxes (machines/boat.md..machines/boat.md).
package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	// DefaultBoatAPIURL is Boat's production REST API base URL.
	DefaultBoatAPIURL = "https://boat.dev/api/v1"
	// BoatProvisionPath is where the template's boot script looks for one-time daemon enrollment JSON.
	BoatProvisionPath = "/home/user/.acentric-provision.json"
)

// BoatOptions configures the Boat cloud sandbox provider.
type BoatOptions struct {
	BaseURL       string
	HTTPClient    *http.Client
	PollInterval  time.Duration
	StartTimeout  time.Duration
	SaveTimeout   time.Duration
	ScriptTimeout time.Duration
}

// BoatProvider is Boat's adapter (boat.dev).
type BoatProvider struct {
	baseURL       string
	httpClient    *http.Client
	uploadClient  *http.Client
	pollInterval  time.Duration
	startTimeout  time.Duration
	saveTimeout   time.Duration
	scriptTimeout time.Duration
}

var _ machines.SandboxProvider = (*BoatProvider)(nil)

// NewBoatProvider constructs a Boat cloud sandbox provider.
func NewBoatProvider(opts BoatOptions) *BoatProvider {
	base := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if base == "" {
		base = DefaultBoatAPIURL
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: 60 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	uploadClient := opts.HTTPClient
	if uploadClient == nil {
		uploadClient = &http.Client{Timeout: 5 * time.Minute}
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 3 * time.Second
	}
	startT := opts.StartTimeout
	if startT <= 0 {
		startT = 5 * time.Minute
	}
	saveT := opts.SaveTimeout
	if saveT <= 0 {
		saveT = 30 * time.Minute
	}
	scriptT := opts.ScriptTimeout
	if scriptT <= 0 {
		scriptT = 15 * time.Minute
	}
	return &BoatProvider{
		baseURL:       base,
		httpClient:    client,
		uploadClient:  uploadClient,
		pollInterval:  poll,
		startTimeout:  startT,
		saveTimeout:   saveT,
		scriptTimeout: scriptT,
	}
}

// MapBoatState converts Boat API sandbox states into canonical protocol.SandboxState values.
func MapBoatState(state string) protocol.SandboxState {
	switch state {
	case "init", "provisioning", "provisioned", "cloning":
		return protocol.SandboxStarting
	case "ready", "idle", "running":
		return protocol.SandboxRunning
	case "archiving":
		return protocol.SandboxStopping
	case "archived":
		return protocol.SandboxStopped
	case "error":
		return protocol.SandboxError
	case "cancelled":
		return protocol.SandboxGone
	default:
		return protocol.SandboxUnknown
	}
}

type boatError struct {
	Status   int
	BoatCode string
	Message  string
	Reason   string // "credential" | "gone" | "busy"
}

func (e *boatError) Error() string { return e.Message }

// Unwrap is the engine's own name for what Boat answered, for it to act on.
func (e *boatError) Unwrap() error {
	switch e.Reason {
	case "credential":
		return machines.ErrSandboxCredential
	case "gone":
		return machines.ErrSandboxGone
	case "busy":
		return machines.ErrSandboxBusy
	}
	return nil
}

func (b *BoatProvider) baseFor(cfg map[string]string) string {
	if cfg != nil {
		if u := strings.TrimRight(strings.TrimSpace(cfg["baseUrl"]), "/"); u != "" {
			return u
		}
	}
	return b.baseURL
}

func (b *BoatProvider) call(
	ctx context.Context,
	apiKey protocol.Secret,
	cfg map[string]string,
	method, path string,
	body any,
	headers map[string]string,
	out any,
) error {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.baseFor(cfg)+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey.Expose())
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("Boat could not be reached: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return fmt.Errorf("read Boat response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseBoatError(resp.StatusCode, respBytes)
	}
	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return fmt.Errorf("decode Boat response: %w", err)
		}
	}
	return nil
}

func parseBoatError(status int, body []byte) *boatError {
	var envelope struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &envelope)
	code := envelope.Error.Code
	if code == "" {
		code = envelope.Code
	}
	msg := envelope.Error.Message
	if msg == "" {
		msg = envelope.Message
	}
	if len(msg) > 300 {
		msg = msg[:300]
	}

	text := fmt.Sprintf("Boat answered %d", status)
	if code != "" {
		text += " " + code
	}
	if msg != "" {
		text += ": " + msg
	}

	be := &boatError{Status: status, BoatCode: code, Message: text}
	switch {
	case status == http.StatusUnauthorized:
		be.Message = "Boat refused the account's API key: add the account again with a new key"
		be.Reason = "credential"
	case status == http.StatusNotFound:
		be.Reason = "gone"
	case code == "sandbox_stopping":
		be.Reason = "busy"
	}
	return be
}

func isBoatGone(err error) bool {
	var be *boatError
	return errors.As(err, &be) && be.Reason == "gone"
}

func boatCodeOf(err error) string {
	var be *boatError
	if errors.As(err, &be) {
		return be.BoatCode
	}
	return ""
}

func (b *BoatProvider) WhoAmI(ctx context.Context, apiKey protocol.Secret, cfg map[string]string) (string, error) {
	var res struct {
		User struct {
			Email string `json:"email"`
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := b.call(ctx, apiKey, cfg, http.MethodGet, "/me", nil, nil, &res); err != nil {
		return "", err
	}
	who := res.User.Email
	if who == "" {
		who = res.User.Login
	}
	if len(who) > 254 {
		who = who[:254]
	}
	return who, nil
}

func (b *BoatProvider) Create(ctx context.Context, params machines.SandboxCreateParams) (string, error) {
	if strings.TrimSpace(params.TemplateID) == "" {
		return "", errors.New("A sandbox at Boat is made from a template of its account")
	}
	provJSON, err := json.Marshal(params.Provision)
	if err != nil {
		return "", err
	}
	headers := map[string]string{}
	if params.IdempotencyKey != "" {
		headers["idempotency-key"] = params.IdempotencyKey
	}
	var res struct {
		Sandbox struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"sandbox"`
	}
	err = b.call(ctx, params.APIKey, params.Config, http.MethodPost, "/sandboxes", map[string]any{
		"from":       params.TemplateID,
		"type":       params.Size,
		"name":       "acentric " + params.Name,
		"ttlSeconds": params.IdleTimeoutSeconds,
		"labels":     params.Labels,
		"files": []map[string]string{
			{"path": BoatProvisionPath, "content": string(provJSON)},
		},
	}, headers, &res)
	if err != nil {
		return "", err
	}
	if res.Sandbox.ID == "" {
		return "", errors.New("Boat answered without a sandbox")
	}
	return res.Sandbox.ID, nil
}

func (b *BoatProvider) State(ctx context.Context, apiKey protocol.Secret, cfg map[string]string, id string) (protocol.SandboxState, error) {
	var res struct {
		Sandbox struct {
			State string `json:"state"`
		} `json:"sandbox"`
	}
	err := b.call(ctx, apiKey, cfg, http.MethodGet, "/sandboxes/"+url.PathEscape(id), nil, nil, &res)
	if err != nil {
		if isBoatGone(err) {
			return protocol.SandboxGone, nil
		}
		return protocol.SandboxUnknown, err
	}
	if res.Sandbox.State == "" {
		return protocol.SandboxGone, nil
	}
	return MapBoatState(res.Sandbox.State), nil
}

func (b *BoatProvider) Start(ctx context.Context, apiKey protocol.Secret, cfg map[string]string, id string, idleSeconds int) error {
	err := b.call(ctx, apiKey, cfg, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/resume", map[string]any{
		"ttlSeconds": idleSeconds,
	}, nil, nil)
	if err != nil && boatCodeOf(err) == "sandbox_resuming" {
		return nil
	}
	return err
}

func (b *BoatProvider) Stop(ctx context.Context, apiKey protocol.Secret, cfg map[string]string, id string) error {
	// Boat stops sandboxes automatically when their TTL expires; shorten TTL to 1s for immediate archival.
	err := b.call(ctx, apiKey, cfg, http.MethodPatch, "/sandboxes/"+url.PathEscape(id), map[string]any{
		"ttlSeconds": 1,
	}, nil, nil)
	if err != nil && isBoatGone(err) {
		return nil
	}
	return err
}

func (b *BoatProvider) KeepFor(ctx context.Context, apiKey protocol.Secret, cfg map[string]string, id string, idleSeconds int) error {
	return b.call(ctx, apiKey, cfg, http.MethodPatch, "/sandboxes/"+url.PathEscape(id), map[string]any{
		"ttlSeconds": idleSeconds,
	}, nil, nil)
}

func (b *BoatProvider) Delete(ctx context.Context, apiKey protocol.Secret, cfg map[string]string, id string) error {
	err := b.call(ctx, apiKey, cfg, http.MethodDelete, "/sandboxes/"+url.PathEscape(id), nil, map[string]string{
		"x-ascii-confirm-delete": id,
	}, nil)
	if err != nil && isBoatGone(err) {
		return nil
	}
	return err
}

// List is the account's sandboxes that have a label, as Boat lists them a page at a time.
func (b *BoatProvider) List(ctx context.Context, apiKey protocol.Secret, cfg map[string]string, label, value string) ([]machines.ProviderSandbox, error) {
	var found []machines.ProviderSandbox
	cursor := ""
	for page := 0; page < 50; page++ {
		q := url.Values{}
		q.Set("label", label+"="+value)
		q.Set("limit", "200")
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var res struct {
			Sandboxes []struct {
				ID     string            `json:"id"`
				State  string            `json:"state"`
				Labels map[string]string `json:"labels"`
			} `json:"sandboxes"`
			PageInfo struct {
				NextCursor string `json:"nextCursor"`
				HasMore    bool   `json:"hasMore"`
			} `json:"pageInfo"`
		}
		if err := b.call(ctx, apiKey, cfg, http.MethodGet, "/sandboxes?"+q.Encode(), nil, nil, &res); err != nil {
			return nil, err
		}
		for _, sb := range res.Sandboxes {
			if sb.ID == "" {
				continue
			}
			found = append(found, machines.ProviderSandbox{ID: sb.ID, State: MapBoatState(sb.State), Labels: sb.Labels})
		}
		if !res.PageInfo.HasMore || res.PageInfo.NextCursor == "" {
			break
		}
		cursor = res.PageInfo.NextCursor
	}
	return found, nil
}

func (b *BoatProvider) DeleteTemplate(ctx context.Context, apiKey protocol.Secret, cfg map[string]string, name string) error {
	err := b.call(ctx, apiKey, cfg, http.MethodDelete, "/saved-snapshots/"+url.PathEscape(name), nil, nil, nil)
	if err != nil && isBoatGone(err) {
		return nil
	}
	return err
}
