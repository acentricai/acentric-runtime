package backups

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/store/sqlite"
)

func TestPlaceOfParsing(t *testing.T) {
	env := func(k string) string {
		switch k {
		case "AWS_ENDPOINT_URL_S3":
			return "https://r2.example.com"
		case "AWS_REGION":
			return "auto"
		}
		return ""
	}
	p, ok := PlaceOf("s3://my-bucket/prod/backups/", env)
	if !ok {
		t.Fatal("expected valid PlaceOf")
	}
	if p.Bucket != "my-bucket" || p.Prefix != "prod/backups/" || p.URL != "s3://my-bucket/prod/backups" || p.Endpoint != "https://r2.example.com" || p.Region != "auto" {
		t.Fatalf("unexpected Place: %+v", p)
	}
	pRoot, ok := PlaceOf("s3://my-bucket", nil)
	if !ok || pRoot.Prefix != "" || pRoot.URL != "s3://my-bucket" {
		t.Fatalf("unexpected root Place: %+v ok=%v", pRoot, ok)
	}
	for _, bad := range []string{"", "https://example.com/b", "s3://BAD_UPPER/x", "s3://a"} {
		if _, ok := PlaceOf(bad, nil); ok {
			t.Errorf("PlaceOf(%q) = ok, want false", bad)
		}
	}
}

func seedBackupDataDir(t *testing.T, key []byte) (dataDir, blobDigest string) {
	t.Helper()
	ctx := context.Background()
	dataDir = t.TempDir()

	s, err := sqlite.Open(filepath.Join(dataDir, Database))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer s.Close()

	// Write a content-addressed blob file and link it from a deployment.
	blobBytes := []byte("export default { name: 'demo' }")
	sum := sha256.Sum256(blobBytes)
	blobDigest = hex.EncodeToString(sum[:])
	bpath := filepath.Join(dataDir, filepath.FromSlash(blobPath(blobDigest)))
	if err := os.MkdirAll(filepath.Dir(bpath), 0o700); err != nil {
		t.Fatalf("mkdir blob: %v", err)
	}
	if err := os.WriteFile(bpath, blobBytes, 0o600); err != nil {
		t.Fatalf("write blob: %v", err)
	}

	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO agents (id, name, active_version, active_deployment_id, latest_version, latest_deployment_id, created_at)
		 VALUES ('agt_1', 'demo', 1, 'dep_1', 1, 'dep_1', 1000)`); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO deployments (id, agent_id, version, hash, blob_digest, manifest_json, definition_json, created_at)
		 VALUES ('dep_1', 'agt_1', 1, ?, ?, '{}', '{}', 1000)`, blobDigest, blobDigest); err != nil {
		t.Fatalf("seed deployment: %v", err)
	}

	sealer, err := kit.NewAESGCMSealer(key)
	if err != nil {
		t.Fatalf("new sealer: %v", err)
	}
	sealed, err := sealer.Seal([]byte("super-secret"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if err := s.SetAgentSecret(ctx, "agt_1", kit.SealedSecretRecord{Name: "API_KEY", SealedValue: sealed, UpdatedAt: 1000}); err != nil {
		t.Fatalf("set secret: %v", err)
	}
	return dataDir, blobDigest
}

func TestBackupMakeCheckAndRestoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	keyBytes := bytes.Repeat([]byte{0x55}, 32)
	key := KeyOf(keyBytes)
	dataDir, digest := seedBackupDataDir(t, keyBytes)

	archivePath := filepath.Join(t.TempDir(), "snap.tar")
	m, err := WriteFile(ctx, archivePath, MakeOptions{
		Data:    dataDir,
		Version: "1.0.0",
		Kind:    protocol.BackupManual,
		Keys:    []Key{key},
	})
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if m.Format != Format || m.Blobs.Count != 1 || len(m.Keys) != 1 || m.Keys[0] != key.ID {
		t.Fatalf("unexpected manifest: %+v", m)
	}

	// Check reports missing keys when none are given, and empty when matching key ID is given.
	f, err := os.Open(archivePath)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	_, missing, err := Check(ctx, f, nil, t.TempDir())
	_ = f.Close()
	if err != nil || len(missing) != 1 || missing[0] != key.ID {
		t.Fatalf("Check(no keys) = (missing=%v, err=%v), want [%s]", missing, err, key.ID)
	}

	// Restore into a populated directory refuses when key is missing (unless WithoutKeys).
	restoreDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(restoreDir, "old-marker.txt"), []byte("keep"), 0o600)
	rawArchive, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	if _, err := Restore(ctx, RestoreOptions{Data: restoreDir, Input: bytes.NewReader(rawArchive)}); err == nil {
		t.Fatal("expected Restore without required key to fail")
	}

	done, err := Restore(ctx, RestoreOptions{
		Data:  restoreDir,
		Input: bytes.NewReader(rawArchive),
		Keys:  []string{key.ID},
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if done.Before == "" {
		t.Fatal("expected previous data moved aside into before-restore-*")
	}
	if _, err := os.Stat(filepath.Join(done.Before, "old-marker.txt")); err != nil {
		t.Fatalf("expected old-marker.txt preserved in %s: %v", done.Before, err)
	}
	if _, err := os.Stat(filepath.Join(restoreDir, filepath.FromSlash(blobPath(digest)))); err != nil {
		t.Fatalf("expected restored blob file: %v", err)
	}
}

func TestUnpackRejectsMisplacedBlobShardAndTampering(t *testing.T) {
	ctx := context.Background()
	blobBytes := []byte("hello-blob")
	sum := sha256.Sum256(blobBytes)
	digest := hex.EncodeToString(sum[:])

	// Craft a tar whose blob shard prefix ("ff/ff") does NOT match digest[:2]/digest[2:4].
	badShard := "ff/ff"
	if strings.HasPrefix(digest, "ffff") {
		badShard = "00/00"
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	m := Manifest{Format: Format, Engine: "1.0.0", Schema: sqlite.Schema(), Kind: protocol.BackupManual}
	m.Database.Bytes = 1
	m.Database.SHA256 = "00"
	mBytes, _ := json.Marshal(m)
	_ = tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o600, Size: int64(len(mBytes)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(mBytes)
	badName := "blobs/" + badShard + "/" + digest
	_ = tw.WriteHeader(&tar.Header{Name: badName, Mode: 0o600, Size: int64(len(blobBytes)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(blobBytes)
	_ = tw.Close()

	if _, err := Unpack(ctx, bytes.NewReader(buf.Bytes()), t.TempDir()); err == nil || !strings.Contains(err.Error(), badName) {
		t.Fatalf("expected Unpack to reject misplaced blob shard %s, got %v", badName, err)
	}
}

func TestBackupsPruneAndHoldPortHandover(t *testing.T) {
	ctx := context.Background()
	keyBytes := bytes.Repeat([]byte{0x77}, 32)
	dataDir, _ := seedBackupDataDir(t, keyBytes)
	backupDir := t.TempDir()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	b := New(Options{
		Data:    dataDir,
		Dir:     backupDir,
		EveryMs: DefaultEveryMs,
		Keep:    3,
		Version: "1.0.0",
		Keys:    []Key{KeyOf(keyBytes)},
		Now:     func() time.Time { return now },
	})
	defer b.Close()

	// before-upgrade backups are capped at min(Keep, 2) = 2.
	for i := 0; i < 3; i++ {
		if _, err := b.Take(ctx, protocol.BackupBeforeUpgrade, protocol.Principal{Kind: protocol.PrincipalSystem}); err != nil {
			t.Fatalf("Take #%d: %v", i, err)
		}
		now = now.Add(time.Minute)
	}
	if files := List(backupDir); len(files) != 2 {
		t.Fatalf("expected 2 before-upgrade backups after pruning, got %d", len(files))
	}

	// HoldPort answers 200 on /health/live, 503 on /health, and hands TCP listener seamlessly to real server.
	h, err := HoldPort("127.0.0.1:0", "2.0.0")
	if err != nil {
		t.Fatalf("HoldPort: %v", err)
	}
	addr := h.ln.Addr().String()

	respLive, err := http.Get("http://" + addr + "/health/live")
	if err != nil || respLive.StatusCode != http.StatusOK {
		t.Fatalf("GET /health/live while holding = (%v, %v), want 200", respLive, err)
	}
	_ = respLive.Body.Close()

	respReady, err := http.Get("http://" + addr + "/health")
	if err != nil || respReady.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /health while holding = (%v, %v), want 503", respReady, err)
	}
	_ = respReady.Body.Close()

	ln := h.Listener()
	realSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "handed-over")
	})}
	go func() { _ = realSrv.Serve(ln) }()
	defer realSrv.Close()

	respAfter, err := http.Get("http://" + addr + "/health")
	if err != nil {
		t.Fatalf("GET after handover: %v", err)
	}
	body, _ := io.ReadAll(respAfter.Body)
	_ = respAfter.Body.Close()
	if respAfter.StatusCode != http.StatusOK || string(body) != "handed-over" {
		t.Fatalf("after handover = (%d, %q), want (200, handed-over)", respAfter.StatusCode, body)
	}
}
