package harness

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/backups"
	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/ops"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/server"
	"github.com/acentricai/acentric-runtime/internal/store/postgres"
	"github.com/acentricai/acentric-runtime/internal/store/sqlite"
)

// startBackups is a runtime's own backups, as a server's are, of the folder its database is in.
func startBackups(t *testing.T, rt *Runtime, opts RuntimeOptions, store backups.SettingsStore, sealer core.Sealer, key []byte, opsSvc *ops.OpsService, metrics *ops.Metrics, logger *slog.Logger) *backups.Control {
	t.Helper()
	if opts.DBPath == "" || opts.PostgresDSN != "" {
		t.Fatal("a runtime's own backups are of a database in a folder: give DBPath")
	}
	data := filepath.Dir(opts.DBPath)
	b := opts.Backups
	dir := b.Dir
	if dir == "" {
		dir = filepath.Join(data, "backups")
	}
	var env *backups.Env
	if !b.Off {
		env = &backups.Env{EveryMs: b.EveryMs, Keep: b.Keep}
		if env.EveryMs == 0 {
			env.EveryMs = backups.DefaultEveryMs
		}
		if env.Keep == 0 {
			env.Keep = backups.DefaultKeep
		}
	}
	keys := []backups.Key{}
	if !opts.NoSecretKey {
		keys = append(keys, backups.KeyOf(key))
		for _, old := range opts.OldMasterKeys {
			keys = append(keys, backups.KeyOf(old))
		}
	}
	c := backups.NewControl(backups.ControlOptions{
		Store:  store,
		Sealer: sealer,
		Env:    env,
		Base: backups.Options{
			Data:    data,
			Dir:     dir,
			Version: protocol.Version,
			Keys:    keys,
			Audit: func(ctx context.Context, by protocol.Principal, action, name string, detail map[string]any) {
				opsSvc.RecordAudit(ctx, by, action, "backup", name, "", detail)
			},
			Failed: metrics.BackupFailed,
			Now:    rt.Now,
			Log:    logger,
		},
		Configured: func(ctx context.Context, by protocol.Principal, detail map[string]any) {
			opsSvc.RecordAudit(ctx, by, "backup.configured", "backup_settings", "default", "", detail)
		},
	})
	if err := c.Load(context.Background()); err != nil {
		t.Fatalf("load backups: %v", err)
	}
	c.Start(context.Background())
	t.Cleanup(c.Close)
	return c
}

// backupsDep is the runtime's backups, for its API: nil when it takes none.
func (r *Runtime) backupsDep() server.Backups {
	if r.backups == nil {
		return nil
	}
	return r.backups
}

// TickBackups takes the runtime's scheduled backup when it is due, at its clock.
func (r *Runtime) TickBackups(t *testing.T) {
	t.Helper()
	if r.backups == nil {
		t.Fatal("the runtime takes no backups: give RuntimeOptions.Backups")
	}
	r.backups.Tick(context.Background())
}

// HoldPort answers at addr, as a server does while it upgrades its database to version, until
// the returned func lets the port go.
func HoldPort(addr, version string) (func(), error) {
	h, err := backups.HoldPort(addr, version)
	if err != nil {
		return nil, err
	}
	return h.Close, nil
}

// MakeOlderDatabase makes a database at path as a server of the version before this one left
// it: of all this version's migrations but the last, with what it is given to keep.
func MakeOlderDatabase(t *testing.T, path string) {
	t.Helper()
	if err := sqlite.MakeOlder(path); err != nil {
		t.Fatalf("make an older database: %v", err)
	}
}

// MakeNewerDatabase makes a SQLite database at path as a newer version leaves it: with every
// migration of this version's, and one this version does not know.
func MakeNewerDatabase(t *testing.T, path string) {
	t.Helper()
	s, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("make a newer database: %v", err)
	}
	defer s.Close()
	if _, err := s.DB().Exec(`INSERT INTO schema_migrations (name) VALUES ('999_of_a_newer_version.sql')`); err != nil {
		t.Fatalf("make a newer database: %v", err)
	}
}

// MakeNewerPostgres makes the Postgres database at dsn as a newer version leaves it: with every
// migration of this version's, and one this version does not know.
func MakeNewerPostgres(t *testing.T, dsn string) {
	t.Helper()
	s, err := postgres.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("make a newer database: %v", err)
	}
	defer s.Close()
	if _, err := s.DB().Exec(`INSERT INTO schema_migrations (name, applied_at) VALUES ('999_of_a_newer_version.sql', 0)`); err != nil {
		t.Fatalf("make a newer database: %v", err)
	}
}

// FakeBucket is a store that speaks S3's API, by path, as MinIO does: what a server's backups
// are copied to in tests.
type FakeBucket struct {
	// URL is where it is reached: AWS_ENDPOINT_URL_S3.
	URL string
	// AccessKeyID is the one access key it takes, and Secret its secret: a request not signed
	// with them is refused.
	AccessKeyID string
	Secret      string

	mu      sync.Mutex
	objects map[string][]byte
	failing bool
}

// NewFakeBucket is a store that takes the access key accessKeyID, with secret, alone.
func NewFakeBucket(t *testing.T, accessKeyID, secret string) *FakeBucket {
	t.Helper()
	b := &FakeBucket{AccessKeyID: accessKeyID, Secret: secret, objects: map[string][]byte{}}
	ts := httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(ts.Close)
	b.URL = ts.URL
	return b
}

// Failing has the store refuse what is written to it from now on, or take it again.
func (b *FakeBucket) Failing(failing bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failing = failing
}

// Names are the names of what is in bucket, under prefix, in order.
func (b *FakeBucket) Names(bucket, prefix string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for key := range b.objects {
		if name, ok := strings.CutPrefix(key, bucket+"/"+prefix); ok {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// Put puts data in bucket at key.
func (b *FakeBucket) Put(bucket, key string, data []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[bucket+"/"+key] = data
}

// Object is what is in bucket at key: nil for nothing.
func (b *FakeBucket) Object(bucket, key string) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.objects[bucket+"/"+key]
}

func (b *FakeBucket) refuse(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+code+`</Code><Message>`+code+`</Message></Error>`)
}

func (b *FakeBucket) serve(w http.ResponseWriter, r *http.Request) {
	if !strings.Contains(r.Header.Get("Authorization"), "Credential="+b.AccessKeyID+"/") {
		b.refuse(w, http.StatusForbidden, "InvalidAccessKeyId")
		return
	}
	if !signedWith(r, b.Secret) {
		b.refuse(w, http.StatusForbidden, "SignatureDoesNotMatch")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && key == "":
		type content struct {
			Key          string
			Size         int64
			LastModified string
		}
		type result struct {
			XMLName     xml.Name `xml:"ListBucketResult"`
			Name        string
			Prefix      string
			KeyCount    int
			IsTruncated bool
			Contents    []content
		}
		prefix := r.URL.Query().Get("prefix")
		out := result{Name: bucket, Prefix: prefix}
		for k, v := range b.objects {
			if name, ok := strings.CutPrefix(k, bucket+"/"); ok && strings.HasPrefix(name, prefix) {
				out.Contents = append(out.Contents, content{Key: name, Size: int64(len(v)), LastModified: time.Unix(0, 0).UTC().Format(time.RFC3339)})
			}
		}
		sort.Slice(out.Contents, func(i, j int) bool { return out.Contents[i].Key < out.Contents[j].Key })
		out.KeyCount = len(out.Contents)
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPut:
		if b.failing {
			b.refuse(w, http.StatusServiceUnavailable, "SlowDown")
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			b.refuse(w, http.StatusBadRequest, "IncompleteBody")
			return
		}
		b.objects[path] = body
		w.Header().Set("ETag", `"0"`)
	case r.Method == http.MethodGet:
		body, ok := b.objects[path]
		if !ok {
			b.refuse(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		_, _ = w.Write(body)
	case r.Method == http.MethodDelete:
		delete(b.objects, path)
		w.WriteHeader(http.StatusNoContent)
	default:
		b.refuse(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

// signedWith is whether r is signed with secret, as AWS's Signature Version 4 signs.
func signedWith(r *http.Request, secret string) bool {
	auth := r.Header.Get("Authorization")
	rest, ok := strings.CutPrefix(auth, "AWS4-HMAC-SHA256 ")
	if !ok {
		return false
	}
	fields := map[string]string{}
	for _, part := range strings.Split(rest, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		fields[k] = v
	}
	cred := strings.Split(fields["Credential"], "/")
	if len(cred) != 5 {
		return false
	}
	date, region, service := cred[1], cred[2], cred[3]
	signed := strings.Split(fields["SignedHeaders"], ";")
	var headers strings.Builder
	for _, name := range signed {
		value := r.Header.Get(name)
		if name == "host" {
			value = r.Host
		}
		headers.WriteString(name + ":" + strings.Join(strings.Fields(value), " ") + "\n")
	}
	query := r.URL.Query()
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var pairs []string
	for _, k := range keys {
		for _, v := range query[k] {
			pairs = append(pairs, awsEscape(k)+"="+awsEscape(v))
		}
	}
	canonical := strings.Join([]string{
		r.Method, r.URL.EscapedPath(), strings.Join(pairs, "&"), headers.String(),
		fields["SignedHeaders"], r.Header.Get("X-Amz-Content-Sha256"),
	}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	scope := strings.Join(cred[1:], "/")
	toSign := "AWS4-HMAC-SHA256\n" + r.Header.Get("X-Amz-Date") + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	key := []byte("AWS4" + secret)
	for _, part := range []string{date, region, service, "aws4_request"} {
		key = hmacOf(key, part)
	}
	return hmac.Equal([]byte(hex.EncodeToString(hmacOf(key, toSign))), []byte(fields["Signature"]))
}

func hmacOf(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// awsEscape escapes as SigV4 does: all but unreserved characters.
func awsEscape(s string) string {
	return strings.NewReplacer("+", "%20", "%7E", "~").Replace(url.QueryEscape(s))
}

// SQLiteAutoVacuum is the auto_vacuum of the SQLite database at path, as the server opens it:
// 0 none, 1 full, 2 incremental.
func SQLiteAutoVacuum(t *testing.T, path string) int {
	t.Helper()
	s, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer s.Close()
	var mode int
	if err := s.DB().QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		t.Fatalf("auto_vacuum of %s: %v", path, err)
	}
	return mode
}
