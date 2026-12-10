// Package backups is the server's own backups ([SRV-019], [SRV-020], [SRV-025]): an archive
// of its data, taken every so often, before a new version changes its database, and when asked
// for; kept in a folder, and copied to a bucket as well; checked, and put back.
package backups

// A backup of a server's data, and putting one back.
//
// What a server keeps is a SQLite database and, beside it, the code of agents' deployments and
// the images and files of conversations, each a file named by its SHA-256 (see blob.FSStore). A
// backup is a tar archive of:
//
//   manifest.json         what the backup is: of which version, of which schema, when, and
//                         which keys what is sealed in it needs
//   acentric.db           the database, as it was at one moment, taken while the server goes on
//                         writing
//   blobs/ab/cd/<digest>  every blob that database refers to
//
// Keeping a blob writes its file first, then the database's row, and no blob's file is removed:
// so every blob the database refers to has its file.
//
// The key that seals secrets and model accounts' keys is never in a backup. The manifest says
// which keys sealed what is in it, by their IDs, so that a restore knows before it puts anything
// back whether this server can open them.

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/ops"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/store/sqlite"
	"github.com/acentricai/acentric-runtime/internal/store/sqlstore"
)

// Format is the version of the format: what a restore checks it can read.
const Format = 1

// Database is the database's file, in the folder of data and in a backup.
const Database = "acentric.db"

const blobsDir = "blobs"

// Key is a key secrets are sealed with, and its ID: the start of its digest, so the same key is
// the same ID wherever it is given.
type Key struct {
	ID  string
	Key []byte
}

// KeyOf is key with its ID.
func KeyOf(key []byte) Key {
	sum := sha256.Sum256(key)
	return Key{ID: hex.EncodeToString(sum[:])[:12], Key: key}
}

// Manifest is what a backup is.
type Manifest struct {
	Format int `json:"format"`
	// Engine is the version of the server whose data it is.
	Engine string `json:"engine"`
	// Schema is how many migrations its database has had.
	Schema    int                 `json:"schema"`
	Kind      protocol.BackupKind `json:"kind"`
	CreatedAt int64               `json:"createdAt"`
	Database  struct {
		Bytes  int64  `json:"bytes"`
		SHA256 string `json:"sha256"`
	} `json:"database"`
	Blobs struct {
		Count int   `json:"count"`
		Bytes int64 `json:"bytes"`
	} `json:"blobs"`
	// Keys are the IDs of the keys that sealed what is in it: the keys a server needs to open it.
	Keys []string `json:"keys"`
}

// blobPath is where a blob's file is, from the folder of data, as blob.FSStore has it.
func blobPath(digest string) string {
	return blobsDir + "/" + digest[:2] + "/" + digest[2:4] + "/" + digest
}

var blobEntry = regexp.MustCompile(`^blobs/[0-9a-f]{2}/[0-9a-f]{2}/([0-9a-f]{64})$`)

func randomHex(n int) string {
	s, _ := kit.RandomHex(n)
	return s
}

// referenced is what the database db refers to of the blobs.
const referenced = `SELECT blob_digest FROM deployments UNION SELECT digest FROM actor_blobs ORDER BY 1`

// MakeOptions is what Make takes a backup of, and how.
type MakeOptions struct {
	// Data is the folder of data: the database and its blobs.
	Data string
	// Version is the server's.
	Version string
	Kind    protocol.BackupKind
	// Keys are the keys the server was given: what is sealed in the database is said to need
	// those of them that open it.
	Keys []Key
	Now  func() time.Time
}

// Make takes a backup of the data in opts.Data and writes it to out.
func Make(ctx context.Context, out io.Writer, opts MakeOptions) (Manifest, error) {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	path := filepath.Join(opts.Data, Database)
	if _, err := os.Stat(path); err != nil {
		return Manifest{}, fmt.Errorf("there is no database in %s to back up: is it the server's ACENTRIC_DATA?", opts.Data)
	}
	// The snapshot is made beside the database, on its disk, which may not be the backups': one
	// that would fill it is not begun, as the server writes there too.
	needs := sizeOf(path) + sizeOf(path+"-wal")
	if free, ok := diskFree(opts.Data); ok && free < uint64(needs) {
		return Manifest{}, fmt.Errorf("%s has %d MB free, and the copy of the database a backup is made from needs about %d MB beside it", opts.Data, free/1_048_576, (needs+1_048_575)/1_048_576)
	}
	snapshot := filepath.Join(opts.Data, ".backup-"+randomHex(6)+".db")
	defer os.Remove(snapshot)
	if err := snapshotTo(ctx, path, snapshot); err != nil {
		return Manifest{}, fmt.Errorf("the database could not be copied: %w", err)
	}

	m := Manifest{Format: Format, Engine: opts.Version, Kind: opts.Kind, Keys: []string{}}
	var digests []string
	if err := withDB(snapshot, func(db *sql.DB) error {
		schema, _, err := sqlite.SchemaIn(db)
		if err != nil {
			return err
		}
		m.Schema = schema
		if digests, err = column(ctx, db, referenced); err != nil {
			return err
		}
		m.Keys, err = keysOf(ctx, db, opts.Keys)
		return err
	}); err != nil {
		return Manifest{}, fmt.Errorf("the copy of the database could not be read: %w", err)
	}
	sizes := make([]int64, len(digests))
	for i, digest := range digests {
		info, err := os.Stat(filepath.Join(opts.Data, filepath.FromSlash(blobPath(digest))))
		if err != nil {
			return Manifest{}, fmt.Errorf("the blob %s, which the database refers to, is not in the folder of blobs", digest)
		}
		sizes[i] = info.Size()
		m.Blobs.Bytes += info.Size()
	}
	m.Blobs.Count = len(digests)
	db, err := os.Stat(snapshot)
	if err != nil {
		return Manifest{}, err
	}
	m.Database.Bytes = db.Size()
	if m.Database.SHA256, err = sha256Of(snapshot); err != nil {
		return Manifest{}, err
	}
	m.CreatedAt = now().UnixMilli()

	at := time.UnixMilli(m.CreatedAt)
	tw := tar.NewWriter(out)
	text, _ := json.MarshalIndent(m, "", "  ")
	text = append(text, '\n')
	if err := tw.WriteHeader(header("manifest.json", int64(len(text)), at)); err != nil {
		return Manifest{}, err
	}
	if _, err := tw.Write(text); err != nil {
		return Manifest{}, err
	}
	if err := copyIn(tw, snapshot, Database, m.Database.Bytes, at); err != nil {
		return Manifest{}, err
	}
	for i, digest := range digests {
		if err := copyIn(tw, filepath.Join(opts.Data, filepath.FromSlash(blobPath(digest))), blobPath(digest), sizes[i], at); err != nil {
			return Manifest{}, err
		}
	}
	if err := tw.Close(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

func header(name string, size int64, at time.Time) *tar.Header {
	return &tar.Header{Name: name, Mode: 0o600, Size: size, ModTime: at, Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}
}

// copyIn writes the file at path into the archive, as name.
func copyIn(tw *tar.Writer, path, name string, size int64, at time.Time) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("%s went while it was being backed up, and the backup is not whole: take it again", name)
	}
	defer f.Close()
	if err := tw.WriteHeader(header(name, size, at)); err != nil {
		return err
	}
	n, err := io.Copy(tw, io.LimitReader(f, size))
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("%s changed while it was being backed up", name)
	}
	return nil
}

func sizeOf(path string) int64 {
	if info, err := os.Stat(path); err == nil {
		return info.Size()
	}
	return 0
}

func sha256Of(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// snapshotTo copies the database at path, as it is now, to dst, whatever is written to it while
// it is copied.
func snapshotTo(ctx context.Context, path, dst string) error {
	return withDB(path, func(db *sql.DB) error {
		if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout = 10000`); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, `VACUUM INTO ?`, dst)
		return err
	})
}

func withDB(path string, fn func(*sql.DB) error) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return fn(db)
}

func column(ctx context.Context, db *sql.DB, query string) ([]string, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// keysOf is the IDs of those of keys that sealed what the database db has sealed in it.
func keysOf(ctx context.Context, db *sql.DB, keys []Key) ([]string, error) {
	if len(keys) == 0 {
		return []string{}, nil
	}
	sealers := make([]*kit.AESGCMSealer, len(keys))
	for i, k := range keys {
		s, err := kit.NewAESGCMSealer(k.Key)
		if err != nil {
			return nil, err
		}
		sealers[i] = s
	}
	used := map[string]bool{}
	for _, tc := range sqlstore.SealedColumns {
		if len(used) == len(keys) {
			break
		}
		table, col, _ := strings.Cut(tc, ".")
		// A database of a version before this one may not have it yet.
		var there int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, col).Scan(&there); err != nil {
			return nil, err
		}
		if there == 0 {
			continue
		}
		rows, err := db.QueryContext(ctx, fmt.Sprintf(`SELECT %s FROM %s WHERE %s IS NOT NULL`, col, table, col))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var sealed []byte
			if err := rows.Scan(&sealed); err != nil {
				rows.Close()
				return nil, err
			}
			for i, s := range sealers {
				if len(sealed) == 0 {
					break
				}
				if _, err := s.Open(sealed); err == nil {
					used[keys[i].ID] = true
					break
				}
			}
			if len(used) == len(keys) {
				break
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(used))
	for id := range used {
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}

// Unpack reads a backup into folder, as a folder of data: its database and its blobs. Each file
// is checked as it comes: the database against the manifest, and each blob against its name.
// Then the database is checked through, for being one this version runs and for having every
// blob it refers to.
func Unpack(ctx context.Context, input io.Reader, folder string) (Manifest, error) {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return Manifest{}, err
	}
	var (
		m        *Manifest
		database bool
		blobs    = map[string]bool{}
	)
	tr := tar.NewReader(input)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if m == nil {
				return Manifest{}, errors.New("this is no backup of Acentric's")
			}
			return Manifest{}, fmt.Errorf("the backup is not whole: %w", err)
		}
		if m == nil {
			if hdr.Name != "manifest.json" {
				return Manifest{}, errors.New("this is no backup of Acentric's")
			}
			text, err := io.ReadAll(io.LimitReader(tr, 1<<20))
			if err != nil {
				return Manifest{}, err
			}
			read, err := readManifest(text)
			if err != nil {
				return Manifest{}, err
			}
			m = &read
			continue
		}
		digest := ""
		if match := blobEntry.FindStringSubmatch(hdr.Name); match != nil && hdr.Name == blobPath(match[1]) {
			digest = match[1]
		}
		switch {
		case hdr.Name == Database && hdr.Typeflag == tar.TypeReg:
			sum, err := save(tr, filepath.Join(folder, Database))
			if err != nil {
				return Manifest{}, err
			}
			if hdr.Size != m.Database.Bytes || sum != m.Database.SHA256 {
				return Manifest{}, errors.New("the backup's database is not the one it was taken with: it is damaged")
			}
			database = true
		case digest != "" && hdr.Typeflag == tar.TypeReg:
			dst := filepath.Join(folder, filepath.FromSlash(hdr.Name))
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return Manifest{}, err
			}
			sum, err := save(tr, dst)
			if err != nil {
				return Manifest{}, err
			}
			if sum != digest {
				return Manifest{}, fmt.Errorf("the blob %s of the backup is damaged", digest)
			}
			blobs[digest] = true
		default:
			return Manifest{}, fmt.Errorf("the backup has %s in it, which no backup has", hdr.Name)
		}
	}
	if m == nil {
		return Manifest{}, errors.New("this is no backup of Acentric's: it is empty")
	}
	if !database {
		return Manifest{}, errors.New("the backup has no database in it")
	}
	err := withDB(filepath.Join(folder, Database), func(db *sql.DB) error {
		checked, err := column(ctx, db, `PRAGMA integrity_check`)
		if err != nil || len(checked) != 1 || checked[0] != "ok" {
			return errors.New("the backup's database does not check through: it is damaged")
		}
		schema, _, err := sqlite.SchemaIn(db)
		if err != nil || schema != m.Schema {
			return errors.New("the backup's database is not what it says")
		}
		wanted, err := column(ctx, db, referenced)
		if err != nil {
			return errors.New("the backup's database is not what it says")
		}
		missing := 0
		for _, d := range wanted {
			if !blobs[d] {
				missing++
			}
		}
		if missing > 0 {
			return fmt.Errorf("the backup does not have %d of its blobs", missing)
		}
		return nil
	})
	if err != nil {
		return Manifest{}, err
	}
	return *m, nil
}

func readManifest(text []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(text, &m); err != nil {
		return Manifest{}, errors.New("this is no backup of Acentric's: its manifest is not JSON")
	}
	if m.Format != Format {
		return Manifest{}, fmt.Errorf("the backup is of format %d, and this version reads %d", m.Format, Format)
	}
	if m.Schema > sqlite.Schema() {
		return Manifest{}, fmt.Errorf("the backup was taken by a newer version (%s), whose database this one cannot run", m.Engine)
	}
	return m, nil
}

// save writes what comes to a file, and gives its SHA-256.
func save(r io.Reader, path string) (string, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("the backup is not whole: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Check reads a backup through and checks it, as Restore would, without putting it anywhere:
// into a folder of temp's, removed after. It gives the manifest, and the keys it needs that are
// not among keys.
func Check(ctx context.Context, input io.Reader, keys []string, temp string) (Manifest, []string, error) {
	folder := filepath.Join(temp, ".check-"+randomHex(6))
	defer os.RemoveAll(folder)
	m, err := Unpack(ctx, input, folder)
	if err != nil {
		return Manifest{}, nil, err
	}
	return m, MissingKeys(m, keys), nil
}

// MissingKeys are the keys a backup needs that a server was not given.
func MissingKeys(m Manifest, given []string) []string {
	var out []string
	for _, id := range m.Keys {
		if !slices.Contains(given, id) {
			out = append(out, id)
		}
	}
	return out
}

// RestoreOptions is what Restore puts back, and where.
type RestoreOptions struct {
	Data  string
	Input io.Reader
	// Keys are the IDs of the keys this server was given.
	Keys        []string
	WithoutKeys bool
	// Keep are names of folders in Data that are left where they are: the backups' own.
	Keep []string
	Now  func() time.Time
}

// Restored is what Restore did.
type Restored struct {
	Manifest Manifest
	// Before is where what was in the folder of data before was put: "" when it had nothing.
	Before string
}

// lockFile is the server's lock, in the folder of data (see ops.AcquireDataLock).
const lockFile = "server.lock"

// Restore puts a backup back in opts.Data. No server may be running on it: the lock says so.
// The backup is read and checked whole before anything of the data is touched. What was there
// is moved, not removed, into before-restore-<time> beside it. A backup that needs a key this
// server was not given is refused, unless WithoutKeys: then all else is put back, and what that
// key sealed does not open.
func Restore(ctx context.Context, opts RestoreOptions) (Restored, error) {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	lock, err := ops.AcquireDataLock(opts.Data)
	if err != nil {
		return Restored{}, fmt.Errorf("a server is running on %s, or a restore is: one at a time has its data. Stop it first", opts.Data)
	}
	defer lock.Release()
	at := strings.NewReplacer(":", "-", ".", "-").Replace(now().UTC().Format("2006-01-02T15:04:05.000Z"))
	staging := filepath.Join(opts.Data, ".restore-"+at)
	defer os.RemoveAll(staging)
	m, err := Unpack(ctx, opts.Input, staging)
	if err != nil {
		return Restored{}, err
	}
	if missing := MissingKeys(m, opts.Keys); len(missing) > 0 && !opts.WithoutKeys {
		return Restored{}, fmt.Errorf("the backup has secrets or model accounts' keys sealed with the key %s, which this server was not given. Give it that key as ACENTRIC_SECRET_KEY, or in ACENTRIC_SECRET_KEYS_OLD, or restore with --without-keys to put back all else", strings.Join(missing, ", "))
	}
	// What was there goes aside: moved, on the same disk, and so at once.
	stays := map[string]bool{lockFile: true, ".restore-" + at: true}
	for _, name := range opts.Keep {
		stays[name] = true
	}
	entries, err := os.ReadDir(opts.Data)
	if err != nil {
		return Restored{}, err
	}
	var there []string
	for _, e := range entries {
		if !stays[e.Name()] && !strings.HasPrefix(e.Name(), "before-restore-") {
			there = append(there, e.Name())
		}
	}
	out := Restored{Manifest: m}
	if len(there) > 0 {
		out.Before = filepath.Join(opts.Data, "before-restore-"+at)
		if err := os.Mkdir(out.Before, 0o700); err != nil {
			return Restored{}, err
		}
		for _, name := range there {
			if err := os.Rename(filepath.Join(opts.Data, name), filepath.Join(out.Before, name)); err != nil {
				return Restored{}, err
			}
		}
	}
	if err := os.Rename(filepath.Join(staging, Database), filepath.Join(opts.Data, Database)); err != nil {
		return Restored{}, err
	}
	// A backup with no blobs has no folder of them.
	if err := os.Rename(filepath.Join(staging, blobsDir), filepath.Join(opts.Data, blobsDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return Restored{}, err
	}
	return out, nil
}
