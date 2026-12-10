package backups

// How the server backs itself up, and the backups that are taken so ([SRV-019]): the
// environment's ACENTRIC_BACKUP_EVERY, ACENTRIC_BACKUP_KEEP and ACENTRIC_BACKUP_URL until they are
// set through the API, and then those, kept in the database, the bucket's secret sealed. Set,
// they take the place of the backups there were without a restart: the old are closed, once the
// one being taken is, and the new started. The folder they go in is the environment's always: a
// path on the server is not the API's to choose.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/ops"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Type aliases to ops backup settings records to avoid a backups <-> store import cycle.
type (
	SettingsRecord = ops.BackupSettingsRecord
	BucketRecord   = ops.BackupBucketRecord
)

// How often, and how many, when the environment says neither.
const (
	DefaultEveryMs int64 = 86_400_000
	DefaultKeep          = 3
)

// Env is the environment's backup settings: nil for ACENTRIC_BACKUP_EVERY=off.
type Env struct {
	EveryMs int64
	Keep    int
	// Bucket is ACENTRIC_BACKUP_URL's, reached with AWS's own credentials: nil without it.
	Bucket *Place
}

// Effective is how the server backs itself up, from wherever that is said.
type Effective struct {
	Enabled bool
	EveryMs int64
	Keep    int
	Bucket  *Place
	// Credentials are the bucket's access key: nil for AWS's own credentials.
	Credentials *Credentials
}

func fromEnv(env *Env) Effective {
	if env == nil {
		return Effective{EveryMs: DefaultEveryMs, Keep: DefaultKeep}
	}
	return Effective{Enabled: true, EveryMs: env.EveryMs, Keep: env.Keep, Bucket: env.Bucket}
}

// fromStored is those set through the API, the bucket's secret opened with sealer.
func fromStored(rec SettingsRecord, sealer kit.Sealer) (Effective, error) {
	e := Effective{Enabled: rec.Enabled, EveryMs: rec.EveryMs, Keep: rec.Keep}
	if rec.Bucket == nil {
		return e, nil
	}
	place, ok := PlaceOf(rec.Bucket.URL, bucketEnv(rec.Bucket.Endpoint, rec.Bucket.Region))
	if !ok {
		return e, fmt.Errorf("%s is not a bucket", rec.Bucket.URL)
	}
	secret, err := sealer.Open(rec.Bucket.Secret)
	if err != nil {
		return e, fmt.Errorf("the backups' bucket's secret does not open: %w", err)
	}
	e.Bucket = &place
	e.Credentials = &Credentials{AccessKeyID: rec.Bucket.AccessKeyID, SecretAccessKey: string(secret)}
	return e, nil
}

func bucketEnv(endpoint, region string) func(string) string {
	return func(name string) string {
		switch name {
		case "AWS_ENDPOINT_URL_S3":
			return endpoint
		case "AWS_REGION":
			return region
		}
		return ""
	}
}

// SettingsStore is where what is set through the API is kept.
type SettingsStore interface {
	GetBackupSettings(ctx context.Context) (*SettingsRecord, error)
	PutBackupSettings(ctx context.Context, rec SettingsRecord) error
}

// ControlOptions is what a Control keeps its backups with.
type ControlOptions struct {
	Store  SettingsStore
	Sealer kit.Sealer
	// Env is the environment's settings: nil for ACENTRIC_BACKUP_EVERY=off.
	Env *Env
	// Base is how each backup is taken, but for how often, how many and the bucket: Data, Dir,
	// Version, Keys, Audit, Failed, Now and Log.
	Base Options
	// Configured records a change of them in the audit log.
	Configured func(ctx context.Context, by protocol.Principal, detail map[string]any)
}

// Control is the server's backups, as they are set now.
type Control struct {
	o ControlOptions

	// changing is held while they are changed: one change at a time.
	changing sync.Mutex

	mu      sync.Mutex
	stored  *SettingsRecord
	current *Backups
	started bool
	closed  bool
}

// NewControl is the server's backups. Nothing is taken until Load and Start.
func NewControl(o ControlOptions) *Control {
	if o.Base.Now == nil {
		o.Base.Now = time.Now
	}
	if o.Base.Log == nil {
		o.Base.Log = slog.New(slog.DiscardHandler)
	}
	return &Control{o: o}
}

// Load reads what was set through the API, and makes the backups so. They are not started yet.
func (c *Control) Load(ctx context.Context) error {
	rec, err := c.o.Store.GetBackupSettings(ctx)
	if err != nil && !errors.Is(err, kit.ErrNotFound) {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stored = rec
	c.current = c.make(ctx, c.effective())
	return nil
}

// Start starts the backups there are.
func (c *Control) Start(ctx context.Context) {
	c.mu.Lock()
	c.started = true
	current := c.current
	c.mu.Unlock()
	if current != nil {
		current.Start(ctx)
	}
}

// Current is the backups taken now: nil while they are off.
func (c *Control) Current() *Backups {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

// Tick takes the scheduled backup when it is due.
func (c *Control) Tick(ctx context.Context) {
	if current := c.Current(); current != nil {
		current.Tick(ctx)
	}
}

// effective is how they are set now. c.mu is held.
func (c *Control) effective() Effective {
	if c.stored == nil {
		return fromEnv(c.o.Env)
	}
	e, err := fromStored(*c.stored, c.o.Sealer)
	if err != nil {
		// Backups are taken all the same, to the folder: a server is not kept from starting by
		// a bucket.
		url := "the bucket"
		if c.stored.Bucket != nil {
			url = c.stored.Bucket.URL
		}
		c.o.Base.Log.Warn(fmt.Sprintf("backups are not copied to %s: %v", url, err))
		e.Bucket, e.Credentials = nil, nil
	}
	return e
}

// make is the backups taken as e says: nil when they are off.
func (c *Control) make(ctx context.Context, e Effective) *Backups {
	if !e.Enabled {
		return nil
	}
	return New(c.options(ctx, e))
}

func (c *Control) options(ctx context.Context, e Effective) Options {
	o := c.o.Base
	o.EveryMs, o.Keep, o.Bucket = e.EveryMs, e.Keep, nil
	if e.Bucket != nil {
		bucket, err := OpenBucket(ctx, *e.Bucket, e.Credentials)
		if err != nil {
			o.Log.Warn(fmt.Sprintf("backups are not copied to %s: %v", e.Bucket.URL, err))
		} else {
			o.Bucket = bucket
		}
	}
	return o
}

// Settings is how they are set now. Never the bucket's secret.
func (c *Control) Settings() protocol.BackupSettings {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.settings()
}

func ptr[T any](v T) *T { return &v }

func orNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (c *Control) settings() protocol.BackupSettings {
	if c.stored == nil {
		e := fromEnv(c.o.Env)
		out := protocol.BackupSettings{Source: "environment", Enabled: e.Enabled, EveryMs: e.EveryMs, Keep: e.Keep, Dir: c.o.Base.Dir}
		if e.Bucket != nil {
			out.Bucket = &protocol.BackupBucket{URL: e.Bucket.URL, Endpoint: orNil(e.Bucket.Endpoint), Region: orNil(e.Bucket.Region)}
		}
		return out
	}
	s := c.stored
	out := protocol.BackupSettings{Source: "api", Enabled: s.Enabled, EveryMs: s.EveryMs, Keep: s.Keep, Dir: c.o.Base.Dir, ChangedAt: ptr(s.ChangedAt)}
	if s.Bucket != nil {
		out.Bucket = &protocol.BackupBucket{URL: s.Bucket.URL, Endpoint: orNil(s.Bucket.Endpoint), Region: orNil(s.Bucket.Region), AccessKeyID: ptr(s.Bucket.AccessKeyID)}
	}
	return out
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", kit.ErrInvalidRequest, fmt.Sprintf(format, args...))
}

// Configure sets them, in place of the environment's or those set before: a bucket is checked
// first, by writing to it and removing what was written. One change at a time.
func (c *Control) Configure(ctx context.Context, req protocol.SetBackupSettingsRequest, by protocol.Principal) (protocol.BackupSettings, error) {
	if req.EveryMs < protocol.BackupEveryLeastMs || req.EveryMs > protocol.BackupEveryMostMs {
		return protocol.BackupSettings{}, invalid("everyMs is how often one is taken, from 600000 (ten minutes) to %d (a year)", protocol.BackupEveryMostMs)
	}
	if req.Keep < protocol.BackupKeepLeast || req.Keep > protocol.BackupKeepMost {
		return protocol.BackupSettings{}, invalid("keep is how many of each kind are kept, from %d to %d", protocol.BackupKeepLeast, protocol.BackupKeepMost)
	}
	c.changing.Lock()
	defer c.changing.Unlock()
	c.mu.Lock()
	closed, before := c.closed, c.stored
	c.mu.Unlock()
	if closed {
		return protocol.BackupSettings{}, fmt.Errorf("%w: the server is stopping", kit.ErrUnavailable)
	}
	var bucket *BucketRecord
	if req.Bucket != nil {
		var err error
		if bucket, err = c.bucketOf(ctx, *req.Bucket, before); err != nil {
			return protocol.BackupSettings{}, err
		}
	}
	rec := SettingsRecord{
		Enabled: req.Enabled, EveryMs: req.EveryMs, Keep: req.Keep, Bucket: bucket,
		ChangedAt: c.o.Base.Now().UnixMilli(),
	}
	if by.Kind == protocol.PrincipalKey {
		rec.ChangedBy = by.ID
	}
	if err := c.o.Store.PutBackupSettings(ctx, rec); err != nil {
		return protocol.BackupSettings{}, err
	}
	if c.o.Configured != nil {
		detail := map[string]any{"enabled": rec.Enabled, "everyMs": rec.EveryMs, "keep": rec.Keep}
		if bucket != nil {
			detail["bucket"] = bucket.URL
		}
		c.o.Configured(ctx, by, detail)
	}

	// The backups taken so from now on: those there were finish the one they are taking.
	c.mu.Lock()
	c.stored = &rec
	settings := c.settings()
	if c.closed {
		c.mu.Unlock()
		return settings, nil
	}
	old := c.current
	effective := c.effective()
	c.current = c.make(ctx, effective)
	current, started := c.current, c.started
	c.mu.Unlock()
	if old != nil {
		old.Close()
	}
	if started && current != nil {
		current.Start(ctx)
	}
	if effective.Enabled {
		c.o.Base.Log.Info(fmt.Sprintf("backups are taken every %d minutes, as set through the API", effective.EveryMs/60_000))
	} else {
		c.o.Base.Log.Info("backups are off, as set through the API")
	}
	return settings, nil
}

// bucketOf is the bucket as it is kept: reached first, and its secret sealed.
func (c *Control) bucketOf(ctx context.Context, asked protocol.SetBackupBucket, before *SettingsRecord) (*BucketRecord, error) {
	endpoint, region := "", ""
	if asked.Endpoint != nil {
		endpoint = strings.TrimSpace(*asked.Endpoint)
		if u, err := url.Parse(endpoint); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, invalid("bucket.endpoint is where a store that is not S3 is reached, such as https://<account>.r2.cloudflarestorage.com, and is %s", endpoint)
		}
	}
	if asked.Region != nil {
		region = strings.TrimSpace(*asked.Region)
		if region == "" || len(region) > 64 {
			return nil, invalid("bucket.region is a region, such as us-east-1")
		}
	}
	keyID := strings.TrimSpace(asked.AccessKeyID)
	if keyID == "" || len(keyID) > 256 {
		return nil, invalid("bucket.accessKeyId is the access key the bucket is reached with")
	}
	var secret string
	switch {
	case asked.SecretAccessKey != nil:
		secret = *asked.SecretAccessKey
		if secret == "" || len(secret) > 1024 {
			return nil, invalid("bucket.secretAccessKey is the secret of the access key")
		}
	case before != nil && before.Bucket != nil && before.Bucket.AccessKeyID == keyID:
		opened, err := c.o.Sealer.Open(before.Bucket.Secret)
		if err != nil {
			return nil, fmt.Errorf("%w: the secret set before does not open: give secretAccessKey again", kit.ErrConflict)
		}
		secret = string(opened)
	default:
		return nil, invalid("secretAccessKey is the secret of the access key, and is needed for a key not set before")
	}
	place, ok := PlaceOf(asked.URL, bucketEnv(endpoint, region))
	if !ok {
		return nil, invalid("%s is not a bucket: s3://bucket/folder", asked.URL)
	}
	if err := reach(ctx, place, &Credentials{AccessKeyID: keyID, SecretAccessKey: secret}); err != nil {
		return nil, fmt.Errorf("%w: the bucket is not reached: %v", kit.ErrConflict, err)
	}
	sealed, err := c.o.Sealer.Seal([]byte(secret))
	if err != nil {
		return nil, err
	}
	return &BucketRecord{URL: place.URL, Endpoint: endpoint, Region: region, AccessKeyID: keyID, Secret: sealed}, nil
}

// reach writes a small file to the bucket and removes it: that backups can be copied there.
func reach(ctx context.Context, place Place, creds *Credentials) error {
	bucket, err := OpenBucket(ctx, place, creds)
	if err != nil {
		return err
	}
	folder, err := os.MkdirTemp("", "acentric-bucket-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(folder)
	name := ".acentric-check-" + randomHex(6)
	path := filepath.Join(folder, name)
	if err := os.WriteFile(path, []byte("This is written to check that backups can be copied here.\n"), 0o600); err != nil {
		return err
	}
	if err := bucket.ProbeList(ctx); err != nil {
		return err
	}
	if err := bucket.Put(ctx, path, name); err != nil {
		return err
	}
	return bucket.Remove(ctx, name)
}

// Close takes no backup from now on, and waits for one being taken.
func (c *Control) Close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.changing.Lock()
	defer c.changing.Unlock()
	if current := c.Current(); current != nil {
		current.Close()
	}
}

// List is GET /v1/backups: nil when they are off.
func (c *Control) List(ctx context.Context) (*protocol.Backups, error) {
	b := c.Current()
	if b == nil {
		return nil, nil
	}
	items, bucketErr := b.List(ctx)
	out := &protocol.Backups{
		Dir: b.Dir(), SameDisk: b.SameDisk(), EveryMs: b.EveryMs(), Keep: b.Keep(),
		Next: b.Next(), Items: make([]protocol.Backup, len(items)),
	}
	for i, p := range items {
		out.Items[i] = placedOf(p)
	}
	if url := b.BucketURL(); url != "" {
		out.Bucket = &protocol.BackupBucketState{URL: url, Error: orNil(bucketErr)}
	}
	if last := b.Last(); last != nil {
		out.Last = &protocol.LastBackup{OK: last.OK, At: last.At}
		if last.OK {
			out.Last.Name = ptr(last.Name)
		} else {
			out.Last.Error = ptr(last.Error)
		}
	}
	return out, nil
}

// Take is POST /v1/backups: a backup taken now, by by. Nil when they are off.
func (c *Control) Take(ctx context.Context, by protocol.Principal) (*protocol.Backup, error) {
	b := c.Current()
	if b == nil {
		return nil, nil
	}
	f, err := b.Take(ctx, protocol.BackupManual, by)
	if err != nil {
		return nil, err
	}
	// Taken, it is in the folder, and in the bucket when there is one.
	out := placedOf(Placed{File: f, OnServer: true, InBucket: b.BucketURL() != ""})
	return &out, nil
}
