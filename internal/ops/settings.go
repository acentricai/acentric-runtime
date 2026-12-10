package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const searchSettingKey = "search"

type searchSettingValue struct {
	Provider string `json:"provider"`
}

// SettingsService manages server-level operational settings (e.g. fallback web search).
type SettingsService struct {
	store           SettingsStore
	sealer          kit.Sealer
	audit           kit.AuditRecorder
	getenv          func(string) string
	now             func() time.Time
	searchValidator func(ctx context.Context, provider, apiKey string) error
}

// SetSearchValidator attaches a probe function used to verify a search key before saving ([SRV-036]).
func (s *SettingsService) SetSearchValidator(fn func(ctx context.Context, provider, apiKey string) error) {
	s.searchValidator = fn
}

// SetAudit attaches an immutable audit recorder for settings mutations.
func (s *SettingsService) SetAudit(audit kit.AuditRecorder) { s.audit = audit }

// NewSettingsService constructs a SettingsService.
func NewSettingsService(store SettingsStore, sealer kit.Sealer, getenv func(string) string, now func() time.Time) *SettingsService {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if now == nil {
		now = time.Now
	}
	return &SettingsService{
		store:  store,
		sealer: sealer,
		getenv: getenv,
		now:    now,
	}
}

// GetSearchSettings returns the active fallback search backend metadata (never the key).
func (s *SettingsService) GetSearchSettings(ctx context.Context, p protocol.Principal) (protocol.SearchSettings, error) {
	if !p.CanEngine(protocol.PermOpsManage) {
		return protocol.SearchSettings{}, fmt.Errorf("%w: requires ops:manage permission", kit.ErrForbidden)
	}
	return s.readSearchSettings(ctx)
}

// UpdateSearchSettings validates, seals, and saves the fallback search backend.
func (s *SettingsService) UpdateSearchSettings(ctx context.Context, p protocol.Principal, req protocol.UpdateSearchSettingsRequest) (protocol.SearchSettings, error) {
	if !p.CanEngine(protocol.PermOpsManage) {
		return protocol.SearchSettings{}, fmt.Errorf("%w: requires ops:manage permission", kit.ErrForbidden)
	}
	prov := strings.TrimSpace(strings.ToLower(req.Provider))
	if !isValidSearchProvider(prov) {
		return protocol.SearchSettings{}, fmt.Errorf("%w: search provider must be exa or tavily", kit.ErrInvalidRequest)
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		return protocol.SearchSettings{}, fmt.Errorf("%w: apiKey is required", kit.ErrInvalidRequest)
	}
	// The key is tried with a search before it is kept ([SRV-036]).
	if s.searchValidator != nil {
		if err := s.searchValidator(ctx, prov, apiKey); err != nil {
			if errors.Is(err, kit.ErrSearchKeyRejected) {
				return protocol.SearchSettings{}, fmt.Errorf("%w: %s refused the API key", kit.ErrInvalidRequest, prov)
			}
			return protocol.SearchSettings{}, fmt.Errorf("%w: the key could not be tried with %s: %v", kit.ErrUnavailable, prov, err)
		}
	}

	valJSON, err := json.Marshal(searchSettingValue{Provider: prov})
	if err != nil {
		return protocol.SearchSettings{}, err
	}
	sealed, err := s.sealer.Seal([]byte(apiKey))
	if err != nil {
		return protocol.SearchSettings{}, err
	}
	nowMs := s.now().UnixMilli()
	if err := s.store.PutServerSetting(ctx, ServerSettingRecord{
		Key:          searchSettingKey,
		ValueJSON:    valJSON,
		SealedSecret: sealed,
		UpdatedAt:    nowMs,
	}); err != nil {
		return protocol.SearchSettings{}, err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "settings.search.update", "settings", "search", prov, map[string]any{"provider": prov})
	}
	return protocol.SearchSettings{
		Provider:  &prov,
		Source:    "api",
		UpdatedAt: &nowMs,
	}, nil
}

// DeleteSearchSettings removes API-configured search settings (reverting to env fallback if set).
func (s *SettingsService) DeleteSearchSettings(ctx context.Context, p protocol.Principal) error {
	if !p.CanEngine(protocol.PermOpsManage) {
		return fmt.Errorf("%w: requires ops:manage permission", kit.ErrForbidden)
	}
	if err := s.store.DeleteServerSetting(ctx, searchSettingKey); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "settings.search.delete", "settings", "search", "", nil)
	}
	return nil
}

// ResolveSearch returns the active fallback search provider and unsealed API key for internal harness use.
func (s *SettingsService) ResolveSearch(ctx context.Context) (provider string, apiKey string, ok bool, err error) {
	rec, err := s.store.GetServerSetting(ctx, searchSettingKey)
	if err == nil {
		var val searchSettingValue
		if err := json.Unmarshal(rec.ValueJSON, &val); err != nil {
			return "", "", false, err
		}
		if isValidSearchProvider(val.Provider) {
			rawKey, err := s.sealer.Open(rec.SealedSecret)
			if err != nil {
				return "", "", false, err
			}
			return val.Provider, string(rawKey), true, nil
		}
	} else if !errors.Is(err, kit.ErrNotFound) {
		return "", "", false, err
	}
	envProv := strings.TrimSpace(strings.ToLower(s.getenv("ACENTRIC_SEARCH_PROVIDER")))
	envKey := strings.TrimSpace(s.getenv("ACENTRIC_SEARCH_API_KEY"))
	if isValidSearchProvider(envProv) && envKey != "" {
		return envProv, envKey, true, nil
	}
	return "", "", false, nil
}

func (s *SettingsService) readSearchSettings(ctx context.Context) (protocol.SearchSettings, error) {
	rec, err := s.store.GetServerSetting(ctx, searchSettingKey)
	if err == nil {
		var val searchSettingValue
		if err := json.Unmarshal(rec.ValueJSON, &val); err != nil {
			return protocol.SearchSettings{}, err
		}
		if isValidSearchProvider(val.Provider) {
			p := val.Provider
			ts := rec.UpdatedAt
			return protocol.SearchSettings{Provider: &p, Source: "api", UpdatedAt: &ts}, nil
		}
	} else if !errors.Is(err, kit.ErrNotFound) {
		return protocol.SearchSettings{}, err
	}
	envProv := strings.TrimSpace(strings.ToLower(s.getenv("ACENTRIC_SEARCH_PROVIDER")))
	envKey := strings.TrimSpace(s.getenv("ACENTRIC_SEARCH_API_KEY"))
	if isValidSearchProvider(envProv) && envKey != "" {
		return protocol.SearchSettings{Provider: &envProv, Source: "env", UpdatedAt: nil}, nil
	}
	return protocol.SearchSettings{Provider: nil, Source: "none", UpdatedAt: nil}, nil
}

func isValidSearchProvider(p string) bool {
	return p == "exa" || p == "tavily"
}
