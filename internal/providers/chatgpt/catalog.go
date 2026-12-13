package chatgpt

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// AccountModels preserves the plan's display order but never expands the adapter's capabilities.
func (p *Provider) AccountModels(ctx context.Context, token protocol.Secret) ([]protocol.ProviderModel, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.apiBaseURL+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token.Expose())
	req.Header.Set("Accept", "application/json")
	resp, err := p.callClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot reach ChatGPT model catalog", kit.ErrUnavailable)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		kind := kit.ErrProviderFailed
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			kind = kit.ErrUnavailable
		}
		return nil, fmt.Errorf("%w: ChatGPT model catalog returned HTTP %d", kind, resp.StatusCode)
	}
	var catalog struct {
		Models []struct {
			Slug        string `json:"slug"`
			Visibility  string `json:"visibility"`
			DisplayName string `json:"display_name"`
		} `json:"models"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil || json.Unmarshal(data, &catalog) != nil || catalog.Models == nil {
		return nil, fmt.Errorf("%w: invalid ChatGPT model catalog", kit.ErrUnavailable)
	}
	models := make([]protocol.ProviderModel, 0, len(description.Models))
	seen := map[string]bool{}
	for _, entry := range catalog.Models {
		if entry.Visibility != "list" || seen[entry.Slug] {
			continue
		}
		m, ok := description.Model(entry.Slug)
		if !ok {
			continue
		}
		seen[m.ID] = true
		if name := strings.TrimSpace(entry.DisplayName); name != "" {
			m.Name = name
		}
		models = append(models, m)
	}
	return models, nil
}
