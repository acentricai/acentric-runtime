package main

// `acentric-server backup [file|-]`, `check-backup [file|-]` and `restore [file|-]
// [--without-keys]` ([SRV-030]): a backup of the data, taken beside a server that runs on it; one
// checked; one put back, with no server running. Without a file, or with -, a backup goes to
// stdout and is read from stdin, so that it passes through `docker exec` and `kubectl exec`. A
// backup in a bucket is checked and put back from its URL, s3://bucket/folder/name.tar, reached
// as the server reaches its bucket. And `acentric-server compact`: the database vacuumed, with no
// server running on it.

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/acentricai/acentric-runtime/internal/backups"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/ops"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/store/sqlite"
)

// keysOf are the keys the server was given.
func keysOf(s settings) []backups.Key {
	var out []backups.Key
	if s.SecretKey != nil {
		out = append(out, backups.Key{ID: s.SecretKey.ID, Key: s.SecretKey.Key})
	}
	for _, k := range s.OldKeys {
		out = append(out, backups.Key{ID: k.ID, Key: k.Key})
	}
	return out
}

func keyIDs(s settings) []string {
	var out []string
	for _, k := range keysOf(s) {
		out = append(out, k.ID)
	}
	return out
}

// withPostgres is what a command of the data says to a server whose database is in Postgres.
func withPostgres(s settings) bool {
	if resolveStorageBackend(s.StorageBackend, s.DatabaseURL) != kit.StoragePostgres {
		return false
	}
	fmt.Fprintln(os.Stderr, "This server keeps its database in Postgres, which is backed up and put back with Postgres's own tools (pg_dump and pg_restore), and its folder of blobs as a folder is")
	return true
}

func runBackupCommand(s settings, command string, args []string) int {
	said := func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }
	if withPostgres(s) {
		return 1
	}
	file, withoutKeys, err := parseBackupArgs(command, args)
	if err != nil {
		said("%s", err.Error())
		return 2
	}
	named := file != "" && file != "-"
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	run := func() (int, error) {
		if command == "backup" {
			opts := backups.MakeOptions{Data: s.Data, Version: protocol.Version, Kind: protocol.BackupManual, Keys: keysOf(s)}
			var m backups.Manifest
			var err error
			if named {
				m, err = backups.WriteFile(ctx, file, opts)
			} else {
				out := bufio.NewWriterSize(os.Stdout, 1<<20)
				if m, err = backups.Make(ctx, out, opts); err == nil {
					err = out.Flush()
				}
			}
			if err != nil {
				return 1, err
			}
			to := ""
			if named {
				to = " to " + file
			}
			said("backed up %d blobs and the database, %d MB, of schema %d%s", m.Blobs.Count, (m.Database.Bytes+m.Blobs.Bytes+1_048_575)/1_048_576, m.Schema, to)
			if len(m.Keys) > 0 {
				said("what is sealed in it opens with the key %s, which is not in it", strings.Join(m.Keys, ", "))
			}
			return 0, nil
		}
		var input io.Reader = os.Stdin
		switch {
		case named && strings.HasPrefix(file, "s3://"):
			body, err := backups.ReadObject(ctx, file, os.Getenv)
			if err != nil {
				return 1, err
			}
			defer body.Close()
			input = body
		case named:
			f, err := os.Open(file)
			if err != nil {
				return 1, fmt.Errorf("there is no backup at %s", file)
			}
			defer f.Close()
			input = f
		}
		input = bufio.NewReaderSize(input, 1<<20)
		if command == "check-backup" {
			if err := os.MkdirAll(s.Data, 0o700); err != nil {
				return 1, err
			}
			m, missing, err := backups.Check(ctx, input, keyIDs(s), s.Data)
			if err != nil {
				return 1, err
			}
			of := " of " + m.Engine
			if m.Kind == protocol.BackupBeforeUpgrade {
				of = ", before upgrading to " + m.Engine
			}
			said("a whole %s backup%s, taken %s, with %d blobs", m.Kind, of, time.UnixMilli(m.CreatedAt).UTC().Format(time.RFC3339Nano), m.Blobs.Count)
			if len(missing) > 0 {
				said("it needs the key %s, which this server was not given", strings.Join(missing, ", "))
				return 3, nil
			}
			return 0, nil
		}
		// The backups' own folder stays where it is, when it is inside the data folder (direct or nested).
		var keep []string
		if keepEntry := backupKeepEntry(s.Data, s.BackupDir); keepEntry != "" {
			keep = append(keep, keepEntry)
		}
		done, err := backups.Restore(ctx, backups.RestoreOptions{Data: s.Data, Input: input, Keys: keyIDs(s), WithoutKeys: withoutKeys, Keep: keep})
		if err != nil {
			return 1, err
		}
		said("restored the backup of %s, taken %s, to %s", done.Manifest.Engine, time.UnixMilli(done.Manifest.CreatedAt).UTC().Format(time.RFC3339Nano), s.Data)
		if done.Before != "" {
			said("what was there before is in %s", done.Before)
		}
		return 0, nil
	}
	code, err := run()
	if err != nil {
		said("%s", err.Error())
	}
	return code
}

// runCompact vacuums the database, with no server running on it: what it does not use is given
// back to the disk, and from then on what is removed is, as it goes.
func runCompact(s settings) int {
	said := func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }
	if withPostgres(s) {
		return 1
	}
	err := func() error {
		lock, err := ops.AcquireDataLock(s.Data)
		if err != nil {
			return fmt.Errorf("a server is running on %s, or a restore is: one at a time has its data. Stop it first", s.Data)
		}
		defer lock.Release()
		path := filepath.Join(s.Data, backups.Database)
		schema, there, err := sqlite.SchemaOf(path)
		if err != nil {
			return err
		}
		if !there {
			return fmt.Errorf("there is no database in %s", s.Data)
		}
		if schema != sqlite.Schema() {
			return fmt.Errorf("the database is at version %d, and this server's is %d: start the server of this version on it first", schema, sqlite.Schema())
		}
		before := spaceOf(path)
		if free, ok := diskFree(s.Data); ok && free < uint64(before+before/10) {
			return fmt.Errorf("%s has %d MB free, and compacting needs about %d MB", s.Data, free/1_048_576, (before+before/10+1_048_575)/1_048_576)
		}
		db, err := sql.Open("sqlite", path)
		if err != nil {
			return err
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		for _, stmt := range []string{"PRAGMA auto_vacuum = INCREMENTAL", "VACUUM", "PRAGMA wal_checkpoint(TRUNCATE)"} {
			if _, err := db.Exec(stmt); err != nil {
				return err
			}
		}
		_ = db.Close()
		said("compacted the database from %d MB to %d MB", (before+524_288)/1_048_576, (spaceOf(path)+524_288)/1_048_576)
		return nil
	}()
	if err != nil {
		said("%s", err.Error())
		return 1
	}
	return 0
}

// spaceOf is how large the database is, with its write-ahead log.
func spaceOf(path string) int64 {
	var n int64
	for _, p := range []string{path, path + "-wal"} {
		if info, err := os.Stat(p); err == nil {
			n += info.Size()
		}
	}
	return n
}

func parseBackupArgs(command string, args []string) (file string, withoutKeys bool, err error) {
	for _, arg := range args {
		if arg == "--without-keys" {
			if command != "restore" {
				return "", false, fmt.Errorf("%s does not take --without-keys", command)
			}
			withoutKeys = true
			continue
		}
		if arg != "-" && strings.HasPrefix(arg, "-") {
			return "", false, fmt.Errorf("%s: unknown flag %q", command, arg)
		}
		if file != "" {
			return "", false, fmt.Errorf("%s: unexpected argument %q", command, arg)
		}
		file = arg
	}
	return file, withoutKeys, nil
}

// backupKeepEntry returns the top-level entry name inside dataDir that holds backupDir
// (even if backupDir is nested multiple levels under dataDir), or "" if outside dataDir.
func backupKeepEntry(dataDir, backupDir string) string {
	if dataDir == "" || backupDir == "" {
		return ""
	}
	rel, err := filepath.Rel(filepath.Clean(dataDir), filepath.Clean(backupDir))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	return first
}
