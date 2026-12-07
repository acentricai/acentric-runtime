package ops

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// RestoreOptions configures backup archive restoration into a target data directory ([SRV-025]).
type RestoreOptions struct {
	ExpectedSHA256 string // Optional SHA-256 hex digest check before extracting
	Force          bool   // Allow restoring into a non-empty target directory
}

// RestoreResult summarizes a completed backup restoration.
type RestoreResult struct {
	BackupID  string `json:"backupId"`
	Version   string `json:"version"`
	SHA256    string `json:"sha256"`
	DBBytes   int64  `json:"dbBytes"`
	BlobCount int    `json:"blobCount"`
}

// RestoreArchive verifies and extracts a backup tar.gz archive (acentric.db + blobs/*) into targetDataDir.
func RestoreArchive(archivePath, targetDataDir string, opts RestoreOptions) (RestoreResult, error) {
	if strings.TrimSpace(archivePath) == "" || strings.TrimSpace(targetDataDir) == "" {
		return RestoreResult{}, errors.New("archivePath and targetDataDir are required")
	}

	// Refuse overwriting non-empty dataDir unless Force is set.
	if !opts.Force {
		if entries, err := os.ReadDir(targetDataDir); err == nil && len(entries) > 0 {
			return RestoreResult{}, fmt.Errorf("target data directory %q is not empty (pass force to overwrite)", targetDataDir)
		}
	}

	// Compute SHA-256 of the archive before extracting.
	f, err := os.Open(archivePath)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return RestoreResult{}, fmt.Errorf("hash archive: %w", err)
	}
	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if opts.ExpectedSHA256 != "" && !strings.EqualFold(gotSHA, strings.TrimSpace(opts.ExpectedSHA256)) {
		return RestoreResult{}, fmt.Errorf("archive sha256 mismatch: want %s got %s", opts.ExpectedSHA256, gotSHA)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return RestoreResult{}, err
	}

	gz, err := gzip.NewReader(f)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("open gzip stream: %w", err)
	}
	defer gz.Close()

	if err := os.MkdirAll(targetDataDir, 0o700); err != nil {
		return RestoreResult{}, fmt.Errorf("create target dir: %w", err)
	}

	res := RestoreResult{SHA256: gotSHA}
	tr := tar.NewReader(gz)
	hasDB := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return RestoreResult{}, fmt.Errorf("read tar entry: %w", err)
		}
		clean := filepath.ToSlash(filepath.Clean(hdr.Name))
		if strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
			return RestoreResult{}, fmt.Errorf("unsafe tar entry path %q", hdr.Name)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}

		switch {
		case clean == "manifest.json":
			var m struct {
				ID      string `json:"id"`
				Version string `json:"version"`
			}
			if data, err := io.ReadAll(io.LimitReader(tr, 1024*1024)); err == nil {
				_ = json.Unmarshal(data, &m)
				res.BackupID = m.ID
				res.Version = m.Version
			}
		case clean == "acentric.db":
			dst := filepath.Join(targetDataDir, "acentric.db")
			n, err := writeFileFromReader(dst, tr)
			if err != nil {
				return RestoreResult{}, fmt.Errorf("extract acentric.db: %w", err)
			}
			res.DBBytes = n
			hasDB = true
		case strings.HasPrefix(clean, "blobs/"):
			rel := strings.TrimPrefix(clean, "blobs/")
			if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") {
				return RestoreResult{}, fmt.Errorf("unsafe blob path %q", hdr.Name)
			}
			dst := filepath.Join(targetDataDir, "blobs", filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return RestoreResult{}, err
			}
			if _, err := writeFileFromReader(dst, tr); err != nil {
				return RestoreResult{}, fmt.Errorf("extract blob %s: %w", rel, err)
			}
			res.BlobCount++
		}
	}

	if !hasDB {
		return RestoreResult{}, errors.New("backup archive is missing acentric.db")
	}
	return res, nil
}

func writeFileFromReader(dst string, r io.Reader) (int64, error) {
	tmp := dst + ".restore.tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(out, r)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return 0, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return 0, closeErr
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	return n, nil
}
