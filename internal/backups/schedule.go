package backups

// The server's own backups: one every so often, one before a new version changes its database,
// and one when someone asks for it, each in the backups' folder, with the oldest of each kind
// removed past how many are kept. What became of the last is kept, for the API to say, and in
// the audit log.
//
// A backup is written under a name of its own, and named for what it is once it is whole: a
// file of a backup's name is one that was finished. With a bucket, each is then copied there as
// well, and the bucket keeps as many of each kind as the folder does: a backup that is in the
// folder and could not be copied is one that failed.

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// fileName is a backup's in the folder: acentric-<time>-<kind>-<version>.tar.
var fileName = regexp.MustCompile(`^acentric-(\d{4}-\d\d-\d\dT\d\d-\d\d-\d\dZ)-(scheduled|before-upgrade|manual)-(.+)\.tar$`)

const stampLayout = "2006-01-02T15-04-05Z"

// File is a backup in the folder, or in the bucket.
type File struct {
	Name    string
	Kind    protocol.BackupKind
	Version string
	// CreatedAt is when it was taken, in ms, as its name says.
	CreatedAt int64
	Bytes     int64
}

// fileOf is the backup a file of name is, or false when that is not a backup's name.
func fileOf(name string, bytes int64) (File, bool) {
	m := fileName.FindStringSubmatch(name)
	if m == nil {
		return File{}, false
	}
	at, err := time.Parse(stampLayout, m[1])
	if err != nil {
		return File{}, false
	}
	return File{Name: name, Kind: protocol.BackupKind(m[2]), Version: m[3], CreatedAt: at.UnixMilli(), Bytes: bytes}, true
}

func newestFirst(files []File) {
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].CreatedAt != files[j].CreatedAt {
			return files[i].CreatedAt > files[j].CreatedAt
		}
		return files[i].Name > files[j].Name
	})
}

// List is the backups in dir, newest first.
func List(dir string) []File {
	entries, _ := os.ReadDir(dir)
	var out []File
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if f, ok := fileOf(e.Name(), info.Size()); ok {
			out = append(out, f)
		}
	}
	newestFirst(out)
	return out
}

func listBucket(ctx context.Context, b *Bucket) ([]File, error) {
	objects, err := b.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []File
	for _, o := range objects {
		if f, ok := fileOf(o.Name, o.Bytes); ok {
			out = append(out, f)
		}
	}
	newestFirst(out)
	return out, nil
}

// needs is what a backup of data needs on disk, and some to spare: its database and blobs.
func needs(data string) int64 {
	bytes := sizeOf(filepath.Join(data, Database))
	_ = filepath.WalkDir(filepath.Join(data, blobsDir), func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				bytes += info.Size()
			}
		}
		return nil
	})
	return bytes + bytes/10 + 1_048_576
}

// Audit records what became of a backup in the audit log: action is backup.made or
// backup.failed, name the backup's when there is one.
type Audit func(ctx context.Context, by protocol.Principal, action, name string, detail map[string]any)

// Last is what became of the last backup.
type Last struct {
	OK    bool
	At    int64
	Name  string
	Error string
}

// Options is how backups are taken.
type Options struct {
	// Data is the folder of data they are of.
	Data string
	// Dir is the folder they go in.
	Dir     string
	EveryMs int64
	Keep    int
	// Version is the server's: what each is named with.
	Version string
	Keys    []Key
	Audit   Audit
	// Bucket is where each is copied to as well: nil for none.
	Bucket *Bucket
	// Failed is told of each backup that failed.
	Failed func()
	Now    func() time.Time
	Log    *slog.Logger
}

// Backups are the backups the server takes, as Options says.
type Backups struct {
	o Options

	// taking is held while one is taken: the next waits for it.
	taking sync.Mutex

	mu       sync.Mutex
	next     *int64
	last     *Last
	newest   *int64
	failures int
	closed   bool
}

// New is backups taken as o says. None is scheduled until Start.
func New(o Options) *Backups {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Backups{o: o}
}

func (b *Backups) Dir() string    { return b.o.Dir }
func (b *Backups) EveryMs() int64 { return b.o.EveryMs }
func (b *Backups) Keep() int      { return b.o.Keep }

// BucketURL is where in a bucket each is copied to as well: "" when there is none.
func (b *Backups) BucketURL() string {
	if b.o.Bucket == nil {
		return ""
	}
	return b.o.Bucket.URL()
}

// Next is when the next scheduled backup is taken: nil when none is, as when they are closed.
func (b *Backups) Next() *int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.next
}

// Last is what became of the last one taken: nil for none.
func (b *Backups) Last() *Last {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.last
}

// NewestAt is when the newest backup there is was taken, as the folder says: nil for none.
func (b *Backups) NewestAt() *int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.newest
}

// Placed is a backup, where it is: in the folder on the server, in the bucket, or both.
type Placed struct {
	File
	OnServer bool
	InBucket bool
}

// List is the backups there are, in the folder and in the bucket, newest first; and what went
// wrong listing the bucket, when something did.
func (b *Backups) List(ctx context.Context) ([]Placed, string) {
	here := List(b.o.Dir)
	var (
		there     []File
		bucketErr string
	)
	if b.o.Bucket != nil {
		var err error
		if there, err = listBucket(ctx, b.o.Bucket); err != nil {
			bucketErr = err.Error()
		}
	}
	inBucket := map[string]bool{}
	for _, f := range there {
		inBucket[f.Name] = true
	}
	onServer := map[string]bool{}
	var all []File
	for _, f := range here {
		onServer[f.Name] = true
		all = append(all, f)
	}
	for _, f := range there {
		if !onServer[f.Name] {
			all = append(all, f)
		}
	}
	newestFirst(all)
	out := make([]Placed, len(all))
	for i, f := range all {
		out[i] = Placed{File: f, OnServer: onServer[f.Name], InBucket: inBucket[f.Name]}
	}
	return out, bucketErr
}

// SameDisk is whether the backups are on the disk of what they back up, and so lost with it.
func (b *Backups) SameDisk() bool {
	_ = os.MkdirAll(b.o.Dir, 0o700)
	return sameDisk(b.o.Dir, b.o.Data)
}

// Start schedules backups: the first once one is due, as the newest scheduled one in the folder
// says, or a minute from now when there is none or it is due already.
func (b *Backups) Start(ctx context.Context) {
	there := List(b.o.Dir)
	now := b.o.Now().UnixMilli()
	due := now
	for _, f := range there {
		if f.Kind == protocol.BackupScheduled {
			due = f.CreatedAt + b.o.EveryMs
			break
		}
	}
	due = max(due, now+60_000)
	b.mu.Lock()
	if len(there) > 0 {
		newest := there[0].CreatedAt
		b.newest = &newest
	}
	if !b.closed {
		b.next = &due
	}
	b.mu.Unlock()
	// Said at the start, and not only at the first backup: a bucket it cannot reach.
	if bucket := b.o.Bucket; bucket != nil {
		go func() {
			probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			if err := bucket.ProbeList(probeCtx); err != nil {
				b.o.Log.Warn(fmt.Sprintf("backups are not copied to %s: %v", bucket.URL(), err))
				return
			}
			b.o.Log.Info(fmt.Sprintf("backups are copied to %s as well", bucket.URL()))
		}()
	}
}

// Tick takes the scheduled backup when it is due, and schedules the next once it is taken.
func (b *Backups) Tick(ctx context.Context) {
	b.mu.Lock()
	due := b.next != nil && !b.closed && b.o.Now().UnixMilli() >= *b.next
	b.mu.Unlock()
	if !due {
		return
	}
	_, _ = b.Take(ctx, protocol.BackupScheduled, protocol.Principal{Kind: protocol.PrincipalSystem})
	b.mu.Lock()
	if !b.closed {
		next := b.o.Now().UnixMilli() + b.o.EveryMs
		b.next = &next
	}
	b.mu.Unlock()
}

// Take takes a backup now, of kind, by by: into the folder, with the oldest of its kind past how
// many are kept removed. It waits for one being taken already.
func (b *Backups) Take(ctx context.Context, kind protocol.BackupKind, by protocol.Principal) (File, error) {
	b.taking.Lock()
	defer b.taking.Unlock()
	ctx = context.WithoutCancel(ctx)
	started := b.o.Now()
	file, err := b.write(ctx, kind)
	written := err == nil
	if err == nil {
		b.prune(kind)
		if b.o.Bucket != nil {
			if perr := b.o.Bucket.Put(ctx, filepath.Join(b.o.Dir, file.Name), file.Name); perr != nil {
				err = fmt.Errorf("%s is in %s, and was not copied to the bucket: %w", file.Name, b.o.Dir, perr)
			}
		}
	}
	if err != nil {
		b.mu.Lock()
		b.last = &Last{OK: false, At: b.o.Now().UnixMilli(), Error: err.Error()}
		b.failures++
		b.mu.Unlock()
		if b.o.Failed != nil {
			b.o.Failed()
		}
		detail := map[string]any{"kind": kind, "error": err.Error()}
		name := ""
		if written {
			name = file.Name
			detail["name"] = name
		}
		if b.o.Audit != nil {
			b.o.Audit(ctx, by, "backup.failed", name, detail)
		}
		b.o.Log.Error("the backup failed: " + err.Error())
		return File{}, err
	}
	b.mu.Lock()
	b.last = &Last{OK: true, At: b.o.Now().UnixMilli(), Name: file.Name}
	created := file.CreatedAt
	b.newest = &created
	b.mu.Unlock()
	detail := map[string]any{"name": file.Name, "kind": kind, "bytes": file.Bytes, "ms": b.o.Now().Sub(started).Milliseconds()}
	where := filepath.Join(b.o.Dir, file.Name)
	if b.o.Bucket != nil {
		detail["bucket"] = b.o.Bucket.URL()
		where += " and " + b.o.Bucket.URL()
	}
	if b.o.Audit != nil {
		b.o.Audit(ctx, by, "backup.made", file.Name, detail)
	}
	b.o.Log.Info("backed up to " + where)
	b.pruneBucket(ctx, kind)
	return file, nil
}

func (b *Backups) write(ctx context.Context, kind protocol.BackupKind) (File, error) {
	if err := os.MkdirAll(b.o.Dir, 0o700); err != nil {
		return File{}, err
	}
	need := needs(b.o.Data)
	if free, ok := diskFree(b.o.Dir); ok && free < uint64(need) {
		return File{}, fmt.Errorf("%s has %d MB free, and a backup needs about %d MB", b.o.Dir, free/1_048_576, (need+1_048_575)/1_048_576)
	}
	at := b.o.Now().UTC()
	name := fmt.Sprintf("acentric-%s-%s-%s.tar", at.Format(stampLayout), kind, b.o.Version)
	path := filepath.Join(b.o.Dir, name)
	m, err := WriteFile(ctx, path, MakeOptions{Data: b.o.Data, Version: b.o.Version, Kind: kind, Keys: b.o.Keys, Now: func() time.Time { return at }})
	if err != nil {
		return File{}, err
	}
	return File{Name: name, Kind: kind, Version: b.o.Version, CreatedAt: m.CreatedAt, Bytes: sizeOf(path)}, nil
}

// WriteFile takes a backup to the file at path: written under a name of its own, and named path
// once it is whole.
func WriteFile(ctx context.Context, path string, opts MakeOptions) (Manifest, error) {
	partial := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".partial")
	f, err := os.OpenFile(partial, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return Manifest{}, err
	}
	bw := bufio.NewWriterSize(f, 256<<10)
	m, err := Make(ctx, bw, opts)
	if err == nil {
		err = bw.Flush()
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(partial, path)
	}
	if err != nil {
		_ = os.Remove(partial)
		return Manifest{}, err
	}
	return m, nil
}

// keeps is how many of kind are kept.
func (b *Backups) keeps(kind protocol.BackupKind) int {
	if kind == protocol.BackupBeforeUpgrade {
		return min(b.o.Keep, 2)
	}
	return b.o.Keep
}

// prune removes the oldest backups of kind in the folder past how many are kept.
func (b *Backups) prune(kind protocol.BackupKind) {
	var own []File
	for _, f := range List(b.o.Dir) {
		if f.Kind == kind {
			own = append(own, f)
		}
	}
	for i := b.keeps(kind); i < len(own); i++ {
		_ = os.Remove(filepath.Join(b.o.Dir, own[i].Name))
	}
}

// pruneBucket removes the oldest backups of kind in the bucket past how many are kept. What goes
// wrong is said, and the backup that was copied is still one that was made.
func (b *Backups) pruneBucket(ctx context.Context, kind protocol.BackupKind) {
	if b.o.Bucket == nil {
		return
	}
	files, err := listBucket(ctx, b.o.Bucket)
	var own []File
	for _, f := range files {
		if f.Kind == kind {
			own = append(own, f)
		}
	}
	for i := b.keeps(kind); err == nil && i < len(own); i++ {
		err = b.o.Bucket.Remove(ctx, own[i].Name)
	}
	if err != nil {
		b.o.Log.Warn(fmt.Sprintf("the oldest backups in %s were not removed: %v", b.o.Bucket.URL(), err))
	}
}

// Close stops scheduling, and waits for a backup being taken.
func (b *Backups) Close() {
	b.mu.Lock()
	b.closed = true
	b.next = nil
	b.mu.Unlock()
	b.taking.Lock()
	defer b.taking.Unlock()
}

// placedOf is p as the API says it.
func placedOf(p Placed) protocol.Backup {
	return protocol.Backup{Name: p.Name, Kind: p.Kind, Version: p.Version, CreatedAt: p.CreatedAt, Bytes: p.Bytes, OnServer: p.OnServer, InBucket: p.InBucket}
}
