// Package ops implements operational adapters for backups, release feeds, and bundled binary downloads.
package ops

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// DBSnapshooter writes a consistent SQLite database snapshot to dstPath.
type DBSnapshooter interface {
	SnapshotTo(ctx context.Context, dstPath string) error
}

// LocalBackupExecutor writes consistent SQLite + blob tar.gz archives to a local directory
// or any S3-compatible bucket via AWS Signature Version 4 ([SRV-025]).
type LocalBackupExecutor struct {
	snapshooter DBSnapshooter
	blobDir     string
	s3          *S3Client
	s3Verify    func(ctx context.Context, dest core.BackupDestConfig) error
	s3Upload    func(ctx context.Context, dest core.BackupDestConfig, key string, archive []byte, shaHex string) (string, error)
}

var (
	_ core.BackupExecutor = (*LocalBackupExecutor)(nil)
	_ core.BackupDeleter  = (*LocalBackupExecutor)(nil)
)

// NewBackupExecutor constructs a LocalBackupExecutor with built-in S3 SigV4 support.
func NewBackupExecutor(snapshooter DBSnapshooter, blobDir string) *LocalBackupExecutor {
	return &LocalBackupExecutor{
		snapshooter: snapshooter,
		blobDir:     blobDir,
		s3:          NewS3Client(nil),
	}
}

// SetS3Hooks allows tests or S3 adapters to handle S3 verify & upload cleanly.
func (e *LocalBackupExecutor) SetS3Hooks(
	verify func(ctx context.Context, dest core.BackupDestConfig) error,
	upload func(ctx context.Context, dest core.BackupDestConfig, key string, archive []byte, shaHex string) (string, error),
) {
	e.s3Verify = verify
	e.s3Upload = upload
}

// Verify checks destination writability before saving backup settings.
func (e *LocalBackupExecutor) Verify(ctx context.Context, dest core.BackupDestConfig) error {
	switch dest.Destination {
	case "local":
		if dest.LocalDir == "" {
			return errors.New("local backup dir is required")
		}
		if err := os.MkdirAll(dest.LocalDir, 0o700); err != nil {
			return fmt.Errorf("create backup dir: %w", err)
		}
		probe := filepath.Join(dest.LocalDir, ".acentric-probe")
		if err := os.WriteFile(probe, []byte("ok\n"), 0o600); err != nil {
			return fmt.Errorf("write probe file: %w", err)
		}
		_ = os.Remove(probe)
		return nil
	case "s3":
		if e.s3Verify != nil {
			return e.s3Verify(ctx, dest)
		}
		return e.s3.VerifyProbe(ctx, dest)
	default:
		return fmt.Errorf("unsupported destination %q", dest.Destination)
	}
}

// Run captures a consistent DB snapshot + blobs into a tar.gz archive with SHA-256 checksum.
func (e *LocalBackupExecutor) Run(ctx context.Context, backupID string, dest core.BackupDestConfig) (core.BackupArtifact, error) {
	archiveBytes, err := e.buildArchive(ctx, backupID)
	if err != nil {
		return core.BackupArtifact{}, err
	}
	sum := sha256.Sum256(archiveBytes)
	shaHex := hex.EncodeToString(sum[:])

	switch dest.Destination {
	case "local":
		if err := os.MkdirAll(dest.LocalDir, 0o700); err != nil {
			return core.BackupArtifact{}, err
		}
		outPath := filepath.Join(dest.LocalDir, backupID+".tar.gz")
		tmpPath := outPath + ".tmp"
		if err := os.WriteFile(tmpPath, archiveBytes, 0o600); err != nil {
			return core.BackupArtifact{}, err
		}
		if err := os.Rename(tmpPath, outPath); err != nil {
			_ = os.Remove(tmpPath)
			return core.BackupArtifact{}, err
		}
		return core.BackupArtifact{
			Location:  outPath,
			SizeBytes: int64(len(archiveBytes)),
			SHA256:    shaHex,
		}, nil
	case "s3":
		key := joinS3Key(dest.S3Prefix, backupID+".tar.gz")
		var loc string
		var err error
		if e.s3Upload != nil {
			loc, err = e.s3Upload(ctx, dest, key, archiveBytes, shaHex)
		} else {
			loc, err = e.s3.PutObject(ctx, dest, key, archiveBytes, shaHex)
		}
		if err != nil {
			return core.BackupArtifact{}, err
		}
		return core.BackupArtifact{
			Location:  loc,
			SizeBytes: int64(len(archiveBytes)),
			SHA256:    shaHex,
		}, nil
	default:
		return core.BackupArtifact{}, fmt.Errorf("unsupported destination %q", dest.Destination)
	}
}

func (e *LocalBackupExecutor) buildArchive(ctx context.Context, backupID string) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	manifest, _ := json.MarshalIndent(map[string]any{
		"id":        backupID,
		"version":   protocol.Version,
		"channel":   protocol.Channel,
		"createdAt": time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	if err := writeTarBytes(tw, "manifest.json", manifest); err != nil {
		return nil, err
	}

	if e.snapshooter != nil {
		tmpDir, err := os.MkdirTemp("", "acentric-bkp-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmpDir)
		snapPath := filepath.Join(tmpDir, "acentric.db")
		if err := e.snapshooter.SnapshotTo(ctx, snapPath); err != nil {
			return nil, fmt.Errorf("snapshot database: %w", err)
		}
		dbBytes, err := os.ReadFile(snapPath)
		if err != nil {
			return nil, err
		}
		if err := writeTarBytes(tw, "acentric.db", dbBytes); err != nil {
			return nil, err
		}
	}

	if e.blobDir != "" {
		if info, err := os.Stat(e.blobDir); err == nil && info.IsDir() {
			_ = filepath.WalkDir(e.blobDir, func(p string, d os.DirEntry, wErr error) error {
				if wErr != nil || d.IsDir() {
					return nil
				}
				rel, err := filepath.Rel(e.blobDir, p)
				if err != nil {
					return nil
				}
				f, err := os.Open(p)
				if err != nil {
					return nil
				}
				defer f.Close()
				fi, err := f.Stat()
				if err != nil {
					return nil
				}
				hdr := &tar.Header{
					Name: "blobs/" + filepath.ToSlash(rel),
					Mode: 0o600,
					Size: fi.Size(),
				}
				if err := tw.WriteHeader(hdr); err != nil {
					return err
				}
				_, err = io.Copy(tw, f)
				return err
			})
		}
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Delete removes an old backup archive from local disk or S3 for retention pruning ([SRV-025]).
func (e *LocalBackupExecutor) Delete(ctx context.Context, dest core.BackupDestConfig, location string) error {
	if location == "" {
		return nil
	}
	switch dest.Destination {
	case "local":
		err := os.Remove(location)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	case "s3":
		return e.s3.DeleteObject(ctx, dest, location)
	default:
		return nil
	}
}

func writeTarBytes(tw *tar.Writer, name string, data []byte) error {
	if err := tw.WriteHeader(&tar.Header{
		Name: name,
		Mode: 0o600,
		Size: int64(len(data)),
	}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}
