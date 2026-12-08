package backups

// Before a new version changes the database ([SRV-039]): a backup of it, taken first, which is
// what a person goes back to when the new version is not what they wanted. And while that
// backup is taken and the database changed, which takes a while on a large one, the server's
// port answers that it is upgrading: 503 to everything, but 200 at /health/live, which says the
// process is there. So what watches it (a Kubernetes probe, a load balancer) tells a server that
// is upgrading from one that died, and does not stop it in the middle, to start it again and
// back it up again.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/store/sqlite"
)

// Holding is a port held until the server itself takes it: its listener is handed over, so
// that no request finds the port closed between the two.
type Holding struct {
	ln     *holdListener
	srv    *http.Server
	served chan struct{}
}

// holdListener is the port's listener, whose Accept ends once it is handed over.
type holdListener struct {
	*net.TCPListener
	handed atomic.Bool
}

func (l *holdListener) Accept() (net.Conn, error) {
	c, err := l.TCPListener.Accept()
	if l.handed.Load() {
		if c != nil {
			_ = c.Close()
		}
		return nil, net.ErrClosed
	}
	return c, err
}

func (l *holdListener) Close() error {
	if l.handed.Load() {
		return nil
	}
	return l.TCPListener.Close()
}

// HoldPort answers at addr that the server is upgrading its database to version.
func HoldPort(addr, version string) (*Holding, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	send := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "30")
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	type health struct {
		OK        bool   `json:"ok"`
		Version   string `json:"version"`
		Upgrading bool   `json:"upgrading"`
	}
	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/health/live":
				send(w, http.StatusOK, health{OK: true, Version: version, Upgrading: true})
			case "/health", "/v1/health":
				send(w, http.StatusServiceUnavailable, health{OK: false, Version: version, Upgrading: true})
			default:
				id := randomHex(8)
				w.Header().Set("X-Request-Id", id)
				send(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{
					"code":      "unavailable",
					"message":   fmt.Sprintf("The server is upgrading its database to %s, and answers once it has", version),
					"requestId": id,
				}})
			}
		}),
	}
	h := &Holding{ln: &holdListener{TCPListener: ln.(*net.TCPListener)}, srv: srv, served: make(chan struct{})}
	go func() {
		defer close(h.served)
		_ = srv.Serve(h.ln)
	}()
	return h, nil
}

// Listener stops answering that the server is upgrading, and hands the port's listener over to
// the server itself.
func (h *Holding) Listener() net.Listener {
	h.ln.handed.Store(true)
	_ = h.ln.SetDeadline(time.Now())
	<-h.served
	_ = h.ln.SetDeadline(time.Time{})
	_ = h.srv.Close()
	return h.ln.TCPListener
}

// Close lets the port go, for a server that does not start.
func (h *Holding) Close() {
	if h == nil {
		return
	}
	_ = h.srv.Close()
	<-h.served
}

// Upgrading is whether the database in data is one this version changes: there, and of fewer
// migrations than this version's.
func Upgrading(data string) (bool, error) {
	schema, there, err := sqlite.SchemaOf(filepath.Join(data, Database))
	if err != nil {
		return false, err
	}
	return there && schema < sqlite.Schema(), nil
}

// BeforeUpgradeOptions is how the backup before an upgrade is taken.
type BeforeUpgradeOptions struct {
	// Base is how backups are taken: Data, Dir, Version, Keys, Now and Log.
	Base   Options
	Env    *Env
	Sealer core.Sealer
}

// BeforeUpgrade takes a backup of a database this version is about to change, before it does,
// as the backups are set: through the API, or in the environment. A database that is this
// version's already, or that is not there yet, needs none, and neither does a server whose
// backups are off. It says whether it took one.
func BeforeUpgrade(ctx context.Context, o BeforeUpgradeOptions) (bool, error) {
	upgrading, err := Upgrading(o.Base.Data)
	if err != nil || !upgrading {
		return false, err
	}
	effective := fromEnv(o.Env)
	if rec, ok := storedIn(ctx, filepath.Join(o.Base.Data, Database)); ok {
		if effective, err = fromStored(rec, o.Sealer); err != nil {
			effective.Bucket, effective.Credentials = nil, nil
		}
	}
	if !effective.Enabled {
		return false, nil
	}
	c := NewControl(ControlOptions{Base: o.Base})
	o.Base = c.o.Base
	o.Base.Log.Info("this version changes the database: backing it up first, to " + o.Base.Dir)
	before := New(c.options(ctx, effective))
	defer before.Close()
	// Named for the version it was taken before upgrading to.
	if _, err := before.Take(ctx, protocol.BackupBeforeUpgrade, protocol.Principal{Kind: protocol.PrincipalSystem}); err != nil {
		return false, fmt.Errorf("the backup before this version changes the database failed, so it was not changed: %w. Make room in %s, or turn backups off to start without one", err, o.Base.Dir)
	}
	return true, nil
}

// storedIn is how the backups were set through the API, read from the database at path with no
// server running on it: false when they were not, or the database is of a version that kept
// them otherwise.
func storedIn(ctx context.Context, path string) (core.BackupSettingsRecord, bool) {
	var (
		rec     core.BackupSettingsRecord
		enabled int
		bucket  core.BackupBucketRecord
	)
	err := withDB(path, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `
			SELECT enabled, every_ms, keep, bucket_url, bucket_endpoint, bucket_region,
			       bucket_access_key_id, bucket_sealed_secret, changed_at
			FROM backup_settings WHERE id = 1`).Scan(
			&enabled, &rec.EveryMs, &rec.Keep, &bucket.URL, &bucket.Endpoint, &bucket.Region,
			&bucket.AccessKeyID, &bucket.Secret, &rec.ChangedAt)
	})
	if err != nil {
		return rec, false
	}
	rec.Enabled = enabled != 0
	if bucket.URL != "" {
		rec.Bucket = &bucket
	}
	return rec, true
}
