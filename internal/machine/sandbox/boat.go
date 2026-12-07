// Package sandbox provides core.SandboxProvider implementations.
// BoatProvider integrates with Boat (boat.dev) cloud sandboxes ([MACH-013]..[MACH-015]).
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

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	// DefaultBoatAPIURL is Boat's production REST API base URL.
	DefaultBoatAPIURL = "https://boat.dev/api/v1"
	// BoatProvisionPath is where the template's boot script looks for one-time daemon enrollment JSON.
	BoatProvisionPath = "/home/user/.acentric-provision.json"
)

// BoatSize describes one of Boat's four fixed (vCPU, memoryGB) presets.
type BoatSize struct {
	Type     string
	Label    string
	VCPU     int
	MemoryGB int
}

// BoatSizes lists the only (vCPU, memoryGB) pairs Boat supports.
var BoatSizes = []BoatSize{
	{Type: "small", Label: "Small", VCPU: 2, MemoryGB: 4},
	{Type: "default", Label: "Default", VCPU: 4, MemoryGB: 8},
	{Type: "large", Label: "Large", VCPU: 8, MemoryGB: 16},
	{Type: "xlarge", Label: "XLarge", VCPU: 16, MemoryGB: 32},
}

// BoatOptions configures the Boat cloud sandbox provider.
type BoatOptions struct {
	BaseURL       string
	HTTPClient    *http.Client
	PollInterval  time.Duration
	StartTimeout  time.Duration
	SaveTimeout   time.Duration
	ScriptTimeout time.Duration
}

// BoatProvider implements core.SandboxProvider, core.SizeValidator, and core.RichTemplateBuilder for Boat (boat.dev).
type BoatProvider struct {
	baseURL       string
	httpClient    *http.Client
	uploadClient  *http.Client
	pollInterval  time.Duration
	startTimeout  time.Duration
	saveTimeout   time.Duration
	scriptTimeout time.Duration
}

var (
	_ core.SandboxProvider     = (*BoatProvider)(nil)
	_ core.SizeValidator       = (*BoatProvider)(nil)
	_ core.RichTemplateBuilder = (*BoatProvider)(nil)
	_ core.SandboxLister       = (*BoatProvider)(nil)
)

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

func (b *BoatProvider) Spec() protocol.SandboxProvider {
	presets := make([]protocol.SandboxSizePreset, 0, len(BoatSizes))
	for _, s := range BoatSizes {
		presets = append(presets, protocol.SandboxSizePreset{
			ID:       s.Type,
			Label:    s.Label,
			VCPU:     s.VCPU,
			MemoryGB: s.MemoryGB,
		})
	}
	return protocol.SandboxProvider{
		ID:          "boat",
		Name:        "Boat",
		Auth:        "api_key",
		Idle:        "provider",
		Persistence: "persistent",
		Templates:   "snapshot",
		Sizing: protocol.SandboxSizing{
			Mode:    "presets",
			Presets: presets,
		},
	}
}

// ValidateSize verifies that size matches one of Boat's four presets (or is empty, defaulting to "default").
func (b *BoatProvider) ValidateSize(size protocol.SandboxSizeSpec) error {
	_, err := resolveBoatSizeType(size)
	return err
}

func resolveBoatSizeType(size protocol.SandboxSizeSpec) (string, error) {
	if size.Preset != "" {
		for _, s := range BoatSizes {
			if s.Type == size.Preset {
				return s.Type, nil
			}
		}
		return "", fmt.Errorf("Boat has no %q size preset (valid: small, default, large, xlarge)", size.Preset)
	}
	if size.VCPU == 0 && size.MemoryGB == 0 {
		return "default", nil
	}
	for _, s := range BoatSizes {
		if s.VCPU == size.VCPU && s.MemoryGB == size.MemoryGB {
			return s.Type, nil
		}
	}
	return "", fmt.Errorf("Boat has no %d vCPU / %d GB size. Its sizes: 2 vCPU / 4 GB, 4 vCPU / 8 GB, 8 vCPU / 16 GB, 16 vCPU / 32 GB", size.VCPU, size.MemoryGB)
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
		return core.ErrSandboxCredential
	case "gone":
		return core.ErrSandboxGone
	case "busy":
		return core.ErrSandboxBusy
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

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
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

func (b *BoatProvider) Create(ctx context.Context, params core.SandboxCreateParams) (string, error) {
	if strings.TrimSpace(params.TemplateID) == "" {
		return "", errors.New("A sandbox at Boat is made from a template of its account")
	}
	sizeType, err := resolveBoatSizeType(params.Size)
	if err != nil {
		return "", err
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
		"type":       sizeType,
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
func (b *BoatProvider) List(ctx context.Context, apiKey protocol.Secret, cfg map[string]string, label, value string) ([]core.ProviderSandbox, error) {
	var found []core.ProviderSandbox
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
			found = append(found, core.ProviderSandbox{ID: sb.ID, State: MapBoatState(sb.State), Labels: sb.Labels})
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

func (b *BoatProvider) BuildTemplate(ctx context.Context, apiKey protocol.Secret, cfg map[string]string, name string, src protocol.SandboxTemplateSource) (string, string, error) {
	return b.BuildTemplateWithParams(ctx, core.TemplateBuildParams{
		APIKey:       apiKey,
		Config:       cfg,
		Name:         name,
		SnapshotName: "acentric-" + name,
		Source:       src,
	})
}
