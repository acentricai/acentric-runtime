package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const maxReleaseFeedBytes = 8 << 20

var defaultReleaseHTTPClient = &http.Client{Timeout: 10 * time.Second}

// HTTPReleaseFeed fetches available releases from a JSON release feed endpoint.
type HTTPReleaseFeed struct {
	URL    string
	Client *http.Client
}

var _ ReleaseFeed = (*HTTPReleaseFeed)(nil)

func (f *HTTPReleaseFeed) Fetch(ctx context.Context, channel string) ([]protocol.ReleaseInfo, error) {
	if f.URL == "" {
		return []protocol.ReleaseInfo{}, nil
	}
	client := f.Client
	if client == nil {
		client = defaultReleaseHTTPClient
	}
	parsed, err := url.Parse(f.URL)
	if err != nil {
		return nil, err
	}
	q := parsed.Query()
	q.Set("channel", channel)
	parsed.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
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
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxReleaseFeedBytes)).Decode(&payload); err != nil {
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

var _ ReleaseFeed = (*StaticReleaseFeed)(nil)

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

// GitHubReleaseFeed reads this engine's releases at GitHub ([SRV-021]): for prod, the releases
// whose tags are plain versions (vX.Y.Z, the version X.Y.Z), not drafts or pre-releases; for nightly, the nightly
// pre-release, by the version its title names. What is sent is the request alone, with no word of
// this server but its version in the user agent.
type GitHubReleaseFeed struct {
	// URL is where the releases are listed: GitHub's, without it.
	URL    string
	Client *http.Client
}

var _ ReleaseFeed = (*GitHubReleaseFeed)(nil)

const githubReleases = "https://api.github.com/repos/acentricai/acentric-runtime/releases?per_page=50"

var (
	plainVersion   = regexp.MustCompile(`^v?\d+\.\d+\.\d+$`)
	nightlyVersion = regexp.MustCompile(`\((nightly-[^)\s]+)\)`)
)

func (f *GitHubReleaseFeed) Fetch(ctx context.Context, channel string) ([]protocol.ReleaseInfo, error) {
	url := f.URL
	if url == "" {
		url = githubReleases
	}
	client := f.Client
	if client == nil {
		client = defaultReleaseHTTPClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "acentric-server/"+protocol.Version)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GitHub's releases could not be read: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("GitHub's releases could not be read: GitHub answered %d", resp.StatusCode)
	}
	var listed []struct {
		Tag         string `json:"tag_name"`
		Name        string `json:"name"`
		Draft       bool   `json:"draft"`
		Prerelease  bool   `json:"prerelease"`
		PublishedAt string `json:"published_at"`
		Body        string `json:"body"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxReleaseFeedBytes)).Decode(&listed); err != nil {
		return nil, fmt.Errorf("GitHub did not answer with a list of releases: %w", err)
	}
	out := []protocol.ReleaseInfo{}
	for _, r := range listed {
		if r.Draft {
			continue
		}
		at, err := time.Parse(time.RFC3339, r.PublishedAt)
		if err != nil {
			continue
		}
		var version string
		switch {
		case channel == "nightly" && r.Tag == "nightly":
			m := nightlyVersion.FindStringSubmatch(r.Name)
			if m == nil {
				continue
			}
			version = m[1]
		case channel != "nightly" && !r.Prerelease && plainVersion.MatchString(r.Tag):
			version = strings.TrimPrefix(r.Tag, "v")
		default:
			continue
		}
		out = append(out, protocol.ReleaseInfo{
			Version:     version,
			Channel:     channel,
			Notes:       strings.TrimSpace(r.Body),
			PublishedAt: at.UnixMilli(),
		})
	}
	return out, nil
}
