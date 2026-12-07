package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// HTTPReleaseFeed fetches available releases from a JSON release feed endpoint.
type HTTPReleaseFeed struct {
	URL    string
	Client *http.Client
}

var _ core.ReleaseFeed = (*HTTPReleaseFeed)(nil)

func (f *HTTPReleaseFeed) Fetch(ctx context.Context, channel string) ([]protocol.ReleaseInfo, error) {
	if f.URL == "" {
		return []protocol.ReleaseInfo{}, nil
	}
	client := f.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL+"?channel="+channel, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("release feed HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Releases []protocol.ReleaseInfo `json:"releases"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Releases, nil
}

// StaticReleaseFeed is a thread-safe in-memory release feed for deterministic conformance tests.
type StaticReleaseFeed struct {
	mu       sync.Mutex
	releases []protocol.ReleaseInfo
	fetches  int
}

var _ core.ReleaseFeed = (*StaticReleaseFeed)(nil)

func NewStaticReleaseFeed(releases ...protocol.ReleaseInfo) *StaticReleaseFeed {
	return &StaticReleaseFeed{releases: releases}
}

func (f *StaticReleaseFeed) SetReleases(releases []protocol.ReleaseInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append([]protocol.ReleaseInfo(nil), releases...)
}

func (f *StaticReleaseFeed) FetchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetches
}

func (f *StaticReleaseFeed) Fetch(_ context.Context, _ string) ([]protocol.ReleaseInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches++
	return append([]protocol.ReleaseInfo(nil), f.releases...), nil
}
