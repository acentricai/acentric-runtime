package ops

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const updaterAliveMaxAge = 60 * time.Second

var validUpdaterStates = map[string]bool{
	"idle":        true,
	"downloading": true,
	"downloaded":  true,
	"waiting":     true,
	"updating":    true,
	"done":        true,
	"failed":      true,
	"cancelled":   true,
}

// UpdaterFolder communicates with an external updater sidecar via shared `alive`, `status`,
// and atomic `request` key=value files inside ACENTRIC_UPDATER_DIR ([SRV-029]).
type UpdaterFolder struct {
	dir string
	now func() time.Time
}

var _ UpdaterBridge = (*UpdaterFolder)(nil)

// NewUpdaterFolder constructs an UpdaterFolder rooted at dir.
func NewUpdaterFolder(dir string, now func() time.Time) *UpdaterFolder {
	if now == nil {
		now = time.Now
	}
	return &UpdaterFolder{dir: dir, now: now}
}

func (u *UpdaterFolder) alive() bool {
	raw, err := os.ReadFile(filepath.Join(u.dir, "alive"))
	if err != nil {
		return false
	}
	ts := parseUnixSecondsMs(strings.TrimSpace(string(raw)))
	if ts == nil {
		return false
	}
	age := u.now().UnixMilli() - *ts
	return age >= -5000 && age < updaterAliveMaxAge.Milliseconds()
}

// Status returns the updater sidecar's live state, or nil if the sidecar heartbeat is absent/stale.
func (u *UpdaterFolder) Status() *protocol.UpdaterStatus {
	if !u.alive() {
		return nil
	}
	raw, _ := os.ReadFile(filepath.Join(u.dir, "status"))
	kv := parseKVLines(string(raw))
	state := kv["state"]
	if !validUpdaterStates[state] {
		state = "idle"
	}
	return &protocol.UpdaterStatus{
		State:     state,
		Version:   optString(kv["version"]),
		At:        parseUnixSecondsMs(kv["at"]),
		Error:     optString(kv["error"]),
		ChangedAt: parseUnixSecondsMs(kv["changed"]),
	}
}

// WriteRequest atomically writes `<dir>/request` via temp-file + fsync + rename so the sidecar never reads a partial file.
func (u *UpdaterFolder) WriteRequest(req protocol.UpdateRequestRecord) error {
	if strings.ContainsAny(req.Version, "\r\n") {
		return fmt.Errorf("invalid update version %q", req.Version)
	}
	if err := os.MkdirAll(u.dir, 0o755); err != nil {
		return err
	}
	var atSec int64
	if req.ScheduledAt != nil && *req.ScheduledAt > 0 {
		atSec = *req.ScheduledAt / 1000
	}
	idHex, err := kit.RandomHex(8)
	if err != nil {
		return err
	}
	tmpHex, err := kit.RandomHex(4)
	if err != nil {
		return err
	}

	content := fmt.Sprintf("id=%s\naction=install\nversion=%s\nat=%d\n", idHex, req.Version, atSec)
	tmpPath := filepath.Join(u.dir, ".request-"+tmpHex)
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(u.dir, "request")); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// CancelRequest removes `<dir>/request` if present.
func (u *UpdaterFolder) CancelRequest() error {
	err := os.Remove(filepath.Join(u.dir, "request"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func parseKVLines(text string) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		v := strings.TrimSpace(line[idx+1:])
		out[k] = v
	}
	return out
}

func parseUnixSecondsMs(raw string) *int64 {
	if raw == "" {
		return nil
	}
	sec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || sec <= 0 {
		return nil
	}
	ms := sec * 1000
	return &ms
}

func optString(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}
