package conformance_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// keyIDOf is a key's ID, as a backup's manifest says it: the start of its SHA-256.
func keyIDOf(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])[:12]
}

// backedUpRuntime is a runtime with backups of its own, of a folder of data with a deployment,
// an actor's blob and a sealed account in it.
func backedUpRuntime(t *testing.T, key []byte, b harness.BackupOptions) (*harness.Runtime, string, string, string) {
	t.Helper()
	data := t.TempDir()
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{
		DBPath:    filepath.Join(data, "acentric.db"),
		BlobDir:   filepath.Join(data, "blobs"),
		MasterKey: key,
		Backups:   &b,
	})
	rt.SetupOwner(t, "backups@example.com", "strong-password-1")
	if r := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-acc", APIKey: "valid-key",
	}, "", nil); r.StatusCode != http.StatusCreated {
		t.Fatalf("create account: %d", r.StatusCode)
	}
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Backed up."},
	}
	rt.RegisterScriptedBundle("// backed-up-v1", def, nil, nil, nil)
	if r := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "backed-up", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// backed-up-v1",
	}, "", nil); r.StatusCode >= 300 {
		t.Fatalf("deploy: %d", r.StatusCode)
	}
	var created protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/backed-up/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &created)
	digest := rt.PutActorBlob(t, created.Actor.ID, "text/plain", []byte("precious-blob-data"))
	return rt, data, created.Actor.ID, digest
}

type archiveEntry struct {
	name string
	body []byte
}

func readArchive(t *testing.T, raw []byte) []archiveEntry {
	t.Helper()
	var out []archiveEntry
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("read the backup: %v", err)
		}
		body, _ := io.ReadAll(tr)
		out = append(out, archiveEntry{name: hdr.Name, body: body})
	}
}

func writeArchive(t *testing.T, entries []archiveEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		_ = tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o600, Size: int64(len(e.body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(e.body)
	}
	_ = tw.Close()
	return buf.Bytes()
}

func errorOf(t *testing.T, rt *harness.Runtime, method, path string, body any) (int, protocol.ErrorBody) {
	t.Helper()
	var env protocol.ErrorEnvelope
	r := rt.DoJSON(t, rt.Client, method, path, body, "", &env)
	return r.StatusCode, env.Error
}

func auditOf(t *testing.T, rt *harness.Runtime, action string) []protocol.AuditEvent {
	t.Helper()
	var list protocol.AuditEventListResponse
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/audit-events?action="+action, nil, "", &list)
	return list.Items
}

func strOf(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// How the server backs itself up is the environment's until it is set through the API, and set,
// it takes the place of the backups there were without a restart. A bucket is checked by writing
// to it, and its secret is kept sealed, and never said.
func TestBackupSettingsThroughTheAPI(t *testing.T) {
	harness.Spec(t, "SRV-019")
	rt, data, _, _ := backedUpRuntime(t, bytes.Repeat([]byte{0x21}, 32), harness.BackupOptions{Keep: 2})

	var denied protocol.CreateKeyResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "no-ops", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine}, Permissions: []protocol.Permission{protocol.PermActorsRead},
	}, "", &denied)
	anon := rt.NewClient(t)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/v1/backups"}, {http.MethodPost, "/v1/backups"},
		{http.MethodGet, "/v1/backups/settings"}, {http.MethodPut, "/v1/backups/settings"},
	} {
		if r := rt.DoJSON(t, anon, route.method, route.path, protocol.SetBackupSettingsRequest{Enabled: true, EveryMs: 3_600_000, Keep: 1}, denied.Token, nil); r.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s without ops:manage: %d, want 403", route.method, route.path, r.StatusCode)
		}
	}

	var got protocol.BackupSettings
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups/settings", nil, "", &got)
	if got.Source != "environment" || !got.Enabled || got.EveryMs != 86_400_000 || got.Keep != 2 ||
		got.Dir != filepath.Join(data, "backups") || got.Bucket != nil || got.ChangedAt != nil {
		t.Fatalf("the environment's settings: %+v", got)
	}

	bucket := harness.NewFakeBucket(t, "AKIAGOOD", "s3-secret-xyz")
	good := func(secret *string) protocol.SetBackupSettingsRequest {
		region := "us-east-1"
		return protocol.SetBackupSettingsRequest{Enabled: true, EveryMs: 3_600_000, Keep: 2, Bucket: &protocol.SetBackupBucket{
			URL: "s3://acentric-bkp/prod", Endpoint: &bucket.URL, Region: &region, AccessKeyID: "AKIAGOOD", SecretAccessKey: secret,
		}}
	}
	secret := "s3-secret-xyz"
	wrong := "not-the-secret"
	for _, c := range []struct {
		name string
		req  protocol.SetBackupSettingsRequest
		code int
	}{
		{"too often", protocol.SetBackupSettingsRequest{Enabled: true, EveryMs: 599_999, Keep: 2}, http.StatusBadRequest},
		{"too seldom", protocol.SetBackupSettingsRequest{Enabled: true, EveryMs: 365*86_400_000 + 1, Keep: 2}, http.StatusBadRequest},
		{"none kept", protocol.SetBackupSettingsRequest{Enabled: true, EveryMs: 3_600_000, Keep: 0}, http.StatusBadRequest},
		{"too many kept", protocol.SetBackupSettingsRequest{Enabled: true, EveryMs: 3_600_000, Keep: 1001}, http.StatusBadRequest},
		{"not a bucket", func() protocol.SetBackupSettingsRequest {
			r := good(&secret)
			r.Bucket.URL = "https://acentric-bkp/prod"
			return r
		}(), http.StatusBadRequest},
		{"no secret for a new key", good(nil), http.StatusBadRequest},
		{"a secret the bucket refuses", good(&wrong), http.StatusConflict},
	} {
		code, body := errorOf(t, rt, http.MethodPut, "/v1/backups/settings", c.req)
		if code != c.code {
			t.Fatalf("%s: %d %+v, want %d", c.name, code, body, c.code)
		}
		if c.code == http.StatusConflict && !strings.Contains(body.Message, "the bucket is not reached") {
			t.Fatalf("%s: %q", c.name, body.Message)
		}
	}
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups/settings", nil, "", &got)
	if got.Source != "environment" {
		t.Fatalf("what was refused was kept: %+v", got)
	}

	resp := rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/backups/settings", good(&secret), "", &got)
	if resp.StatusCode != http.StatusOK || got.Source != "api" || !got.Enabled || got.EveryMs != 3_600_000 || got.Keep != 2 ||
		got.Bucket == nil || got.Bucket.URL != "s3://acentric-bkp/prod" || strOf(got.Bucket.Endpoint) != bucket.URL ||
		strOf(got.Bucket.Region) != "us-east-1" || strOf(got.Bucket.AccessKeyID) != "AKIAGOOD" || got.ChangedAt == nil || *got.ChangedAt != rt.Now().UnixMilli() {
		t.Fatalf("set through the API: %d %+v", resp.StatusCode, got)
	}
	if names := bucket.Names("acentric-bkp", ""); len(names) != 0 {
		t.Fatalf("the check left %v in the bucket", names)
	}
	_, raw := rt.GetRaw(t, rt.Client, "/v1/backups/settings", "")
	if strings.Contains(string(raw), secret) {
		t.Fatalf("the bucket's secret was said: %s", raw)
	}
	// The backups taken from now on are those: scheduled anew, and copied to the bucket.
	var now protocol.Backups
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups", nil, "", &now)
	if now.EveryMs != 3_600_000 || now.Keep != 2 || now.Bucket == nil || now.Bucket.URL != "s3://acentric-bkp/prod" ||
		now.Next == nil || *now.Next != rt.Now().UnixMilli()+60_000 {
		t.Fatalf("the backups were not replaced: %+v", now)
	}
	var taken protocol.Backup
	if r := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/backups", nil, "", &taken); r.StatusCode != http.StatusCreated || !taken.InBucket {
		t.Fatalf("a backup with the bucket set: %d %+v", r.StatusCode, taken)
	}
	if bucket.Object("acentric-bkp", "prod/"+taken.Name) == nil {
		t.Fatalf("%s is not in the bucket: %v", taken.Name, bucket.Names("acentric-bkp", ""))
	}

	// The secret set before is kept for the same access key, and opens: the bucket takes it.
	rt.Advance(time.Minute)
	if r := rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/backups/settings", good(nil), "", &got); r.StatusCode != http.StatusOK {
		t.Fatalf("the same access key without its secret: %d", r.StatusCode)
	}
	other := good(nil)
	other.Bucket.AccessKeyID = "AKIAOTHER"
	if code, _ := errorOf(t, rt, http.MethodPut, "/v1/backups/settings", other); code != http.StatusBadRequest {
		t.Fatalf("another access key without its secret: %d", code)
	}
	events := auditOf(t, rt, "backup.configured")
	if len(events) != 2 || !strings.Contains(string(events[0].Details), "s3://acentric-bkp/prod") || strings.Contains(string(events[0].Details), secret) {
		t.Fatalf("backup.configured: %+v", events)
	}

	// Off, there are none to list or take, and the settings say so.
	if r := rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/backups/settings", protocol.SetBackupSettingsRequest{Enabled: false, EveryMs: 3_600_000, Keep: 2}, "", &got); r.StatusCode != http.StatusOK || got.Enabled || got.Bucket != nil {
		t.Fatalf("off: %d %+v", r.StatusCode, got)
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		if code, body := errorOf(t, rt, method, "/v1/backups", nil); code != http.StatusServiceUnavailable || body.Code != protocol.ErrUnavailable {
			t.Fatalf("%s /v1/backups while off: %d %+v", method, code, body)
		}
	}
	if !strings.Contains(rt.Log(), "backups are off, as set through the API") {
		t.Fatalf("the log does not say they are off:\n%s", rt.Log())
	}
}

// A backup is a tar of its manifest, the database and the blobs it refers to, named for when and
// why it was taken; the oldest of each kind past how many are kept go, in the folder and in the
// bucket; and a copy to the bucket that fails is a backup that failed.
func TestBackupsTakenKeptAndCopied(t *testing.T) {
	harness.Spec(t, "SRV-020")
	key := bytes.Repeat([]byte{0x31}, 32)
	rt, data, _, digest := backedUpRuntime(t, key, harness.BackupOptions{Keep: 2})
	dir := filepath.Join(data, "backups")

	var first protocol.Backup
	if r := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/backups", nil, "", &first); r.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/backups: %d", r.StatusCode)
	}
	want := "acentric-" + rt.Now().UTC().Format("2006-01-02T15-04-05Z") + "-manual-" + protocol.Version + ".tar"
	if first.Name != want || first.Kind != protocol.BackupManual || first.Version != protocol.Version ||
		first.CreatedAt != rt.Now().UnixMilli() || !first.OnServer || first.InBucket || first.Bytes == 0 {
		t.Fatalf("the backup: %+v, want %s", first, want)
	}
	raw, err := os.ReadFile(filepath.Join(dir, first.Name))
	if err != nil || int64(len(raw)) != first.Bytes {
		t.Fatalf("the backup's file: %v (%d bytes)", err, len(raw))
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".*.partial")); len(left) > 0 {
		t.Fatalf("a partial backup was left: %v", left)
	}

	entries := readArchive(t, raw)
	if len(entries) != 4 || entries[0].name != "manifest.json" || entries[1].name != "acentric.db" {
		t.Fatalf("the archive's entries: %v", entries)
	}
	var manifest struct {
		Format    int    `json:"format"`
		Engine    string `json:"engine"`
		Schema    int    `json:"schema"`
		Kind      string `json:"kind"`
		CreatedAt int64  `json:"createdAt"`
		Database  struct {
			Bytes  int64  `json:"bytes"`
			SHA256 string `json:"sha256"`
		} `json:"database"`
		Blobs struct {
			Count int   `json:"count"`
			Bytes int64 `json:"bytes"`
		} `json:"blobs"`
		Keys []string `json:"keys"`
	}
	if err := json.Unmarshal(entries[0].body, &manifest); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	dbSum := sha256.Sum256(entries[1].body)
	code := []byte("// backed-up-v1")
	codeSum := sha256.Sum256(code)
	blobs := map[string]string{}
	for _, e := range entries[2:] {
		blobs[e.name] = string(e.body)
	}
	blobPath := func(d string) string { return "blobs/" + d[:2] + "/" + d[2:4] + "/" + d }
	if manifest.Format != 1 || manifest.Engine != protocol.Version || manifest.Schema < 1 || manifest.Kind != "manual" ||
		manifest.CreatedAt != first.CreatedAt || manifest.Database.Bytes != int64(len(entries[1].body)) ||
		manifest.Database.SHA256 != hex.EncodeToString(dbSum[:]) || manifest.Blobs.Count != 2 ||
		manifest.Blobs.Bytes != int64(len(code)+len("precious-blob-data")) ||
		len(manifest.Keys) != 1 || manifest.Keys[0] != keyIDOf(key) {
		t.Fatalf("manifest: %+v", manifest)
	}
	if blobs[blobPath(digest)] != "precious-blob-data" || blobs[blobPath(hex.EncodeToString(codeSum[:]))] != string(code) {
		t.Fatalf("the archive's blobs: %v", blobs)
	}
	if strings.Contains(string(raw), hex.EncodeToString(key)) {
		t.Fatal("the key is in the backup")
	}

	var list protocol.Backups
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups", nil, "", &list)
	if list.Dir != dir || !list.SameDisk || list.Bucket != nil || list.EveryMs != 86_400_000 || list.Keep != 2 ||
		list.Next == nil || list.Last == nil || !list.Last.OK || strOf(list.Last.Name) != first.Name ||
		len(list.Items) != 1 || list.Items[0] != first {
		t.Fatalf("GET /v1/backups: %+v", list)
	}

	// Two are kept of each kind: the oldest goes, and those of another kind stay.
	scheduled := "acentric-2020-01-01T00-00-00Z-scheduled-" + protocol.Version + ".tar"
	if err := os.WriteFile(filepath.Join(dir, scheduled), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var names []string
	for range 2 {
		rt.Advance(time.Second)
		var b protocol.Backup
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/backups", nil, "", &b)
		names = append(names, b.Name)
	}
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups", nil, "", &list)
	if len(list.Items) != 3 || list.Items[0].Name != names[1] || list.Items[1].Name != names[0] || list.Items[2].Name != scheduled {
		t.Fatalf("the backups kept: %+v", list.Items)
	}
	if err := os.Remove(filepath.Join(dir, scheduled)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, first.Name)); !os.IsNotExist(err) {
		t.Fatalf("the oldest was not removed: %v", err)
	}
	if made := auditOf(t, rt, "backup.made"); len(made) != 3 || made[0].Resource.ID != names[1] || !strings.Contains(string(made[0].Details), `"kind":"manual"`) {
		t.Fatalf("backup.made: %+v", made)
	}
	if !strings.Contains(rt.Log(), "backed up to "+filepath.Join(dir, names[1])) {
		t.Fatalf("the log does not say where it backed up to:\n%s", rt.Log())
	}

	// With a bucket, each is copied there as well, and the bucket keeps as many.
	bucket := harness.NewFakeBucket(t, "AKIAKEEP", "keep-secret")
	secret := "keep-secret"
	rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/backups/settings", protocol.SetBackupSettingsRequest{Enabled: true, EveryMs: 86_400_000, Keep: 2, Bucket: &protocol.SetBackupBucket{
		URL: "s3://kept/acentric", Endpoint: &bucket.URL, AccessKeyID: "AKIAKEEP", SecretAccessKey: &secret,
	}}, "", nil)
	var copied []string
	for range 3 {
		rt.Advance(time.Second)
		var b protocol.Backup
		if r := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/backups", nil, "", &b); r.StatusCode != http.StatusCreated || !b.InBucket {
			t.Fatalf("a backup copied to the bucket: %d %+v", r.StatusCode, b)
		}
		copied = append(copied, b.Name)
	}
	if got := bucket.Names("kept", "acentric/"); len(got) != 2 || got[0] != copied[1] || got[1] != copied[2] {
		t.Fatalf("the bucket keeps %v, want %v", got, copied[1:])
	}
	// One that is only in the bucket is listed as so.
	if err := os.Remove(filepath.Join(dir, copied[1])); err != nil {
		t.Fatal(err)
	}
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups", nil, "", &list)
	if list.Bucket == nil || list.Bucket.URL != "s3://kept/acentric" || list.Bucket.Error != nil || len(list.Items) != 2 ||
		!list.Items[0].OnServer || !list.Items[0].InBucket || list.Items[1].OnServer || !list.Items[1].InBucket {
		t.Fatalf("where they are: %+v", list)
	}

	// A copy that fails is a backup that failed.
	bucket.Failing(true)
	rt.Advance(time.Second)
	code2, body := errorOf(t, rt, http.MethodPost, "/v1/backups", nil)
	if code2 != http.StatusServiceUnavailable || !strings.Contains(body.Message, "was not copied to the bucket") {
		t.Fatalf("a backup the bucket refused: %d %+v", code2, body)
	}
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups", nil, "", &list)
	if list.Last == nil || list.Last.OK || list.Last.At != rt.Now().UnixMilli() || !strings.Contains(strOf(list.Last.Error), "was not copied to the bucket") {
		t.Fatalf("the last backup: %+v", list.Last)
	}
	if failed := auditOf(t, rt, "backup.failed"); len(failed) != 1 || !strings.Contains(string(failed[0].Details), "was not copied") {
		t.Fatalf("backup.failed: %+v", failed)
	}
	if !strings.Contains(rt.Log(), "the backup failed: ") {
		t.Fatalf("the log does not say the backup failed:\n%s", rt.Log())
	}
	mresp, err := http.Get(rt.MetricsURL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	metrics, _ := io.ReadAll(mresp.Body)
	_ = mresp.Body.Close()
	if !strings.Contains(string(metrics), "acentric_backup_failures_total 1") {
		t.Fatalf("metrics:\n%s", metrics)
	}
}

// The first scheduled backup is taken once the newest scheduled one says the next is due, but no
// sooner than a minute after the server starts, and each after it every so often. The environment
// says how often, how many, where, and the bucket each is copied to as well.
func TestBackupsScheduledAndFromTheEnvironment(t *testing.T) {
	harness.Spec(t, "SRV-025")
	rt, _, _, _ := backedUpRuntime(t, bytes.Repeat([]byte{0x41}, 32), harness.BackupOptions{EveryMs: 6 * 3_600_000})
	var list protocol.Backups
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups", nil, "", &list)
	start := rt.Now().UnixMilli()
	if list.Next == nil || *list.Next != start+60_000 || list.EveryMs != 6*3_600_000 || list.Keep != 3 {
		t.Fatalf("the first is a minute from now: %+v", list)
	}
	rt.Advance(59 * time.Second)
	rt.TickBackups(t)
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups", nil, "", &list)
	if len(list.Items) != 0 {
		t.Fatalf("taken before it was due: %+v", list.Items)
	}
	rt.Advance(time.Second)
	rt.TickBackups(t)
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups", nil, "", &list)
	if len(list.Items) != 1 || list.Items[0].Kind != protocol.BackupScheduled || list.Next == nil || *list.Next != rt.Now().UnixMilli()+6*3_600_000 {
		t.Fatalf("the scheduled backup: %+v", list)
	}
	if made := auditOf(t, rt, "backup.made"); len(made) != 1 || made[0].Principal.Kind != protocol.PrincipalSystem {
		t.Fatalf("a scheduled backup is the server's own: %+v", made)
	}
	rt.Advance(6*time.Hour - time.Second)
	rt.TickBackups(t)
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups", nil, "", &list)
	if len(list.Items) != 1 {
		t.Fatalf("taken before it was due: %+v", list.Items)
	}
	rt.Advance(time.Second)
	rt.TickBackups(t)
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups", nil, "", &list)
	if len(list.Items) != 2 {
		t.Fatalf("the second scheduled backup: %+v", list.Items)
	}

	// A server started again takes the next when the newest scheduled one says it is due.
	again := t.TempDir()
	if err := os.MkdirAll(filepath.Join(again, "backups"), 0o700); err != nil {
		t.Fatal(err)
	}
	newest := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	for _, name := range []string{
		"acentric-" + newest.Format("2006-01-02T15-04-05Z") + "-scheduled-0.1.0.tar",
		"acentric-" + newest.Add(-24*time.Hour).Format("2006-01-02T15-04-05Z") + "-scheduled-0.1.0.tar",
		"acentric-" + newest.Add(time.Hour).Format("2006-01-02T15-04-05Z") + "-manual-0.1.0.tar",
	} {
		if err := os.WriteFile(filepath.Join(again, "backups", name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rt2 := harness.StartWithOptions(t, harness.RuntimeOptions{
		DBPath: filepath.Join(again, "acentric.db"), BlobDir: filepath.Join(again, "blobs"),
		Backups: &harness.BackupOptions{EveryMs: 6 * 3_600_000},
	})
	rt2.SetupOwner(t, "again@example.com", "strong-password-1")
	rt2.DoJSON(t, rt2.Client, http.MethodGet, "/v1/backups", nil, "", &list)
	if list.Next == nil || *list.Next != newest.Add(6*time.Hour).UnixMilli() || len(list.Items) != 3 {
		t.Fatalf("the next after the newest scheduled one: %+v", list)
	}

	// What the environment says is checked before anything starts.
	for _, c := range []struct {
		env  []string
		says string
	}{
		{[]string{"ACENTRIC_BACKUP_EVERY=5m"}, "ACENTRIC_BACKUP_EVERY is a time such as 30m, 24h or 7d, from 10m to a year, or off, and is 5m"},
		{[]string{"ACENTRIC_BACKUP_EVERY=2y"}, "ACENTRIC_BACKUP_EVERY is a time such as"},
		{[]string{"ACENTRIC_BACKUP_KEEP=0"}, "ACENTRIC_BACKUP_KEEP is a whole number from 1 to 1000, and is 0"},
		{[]string{"ACENTRIC_BACKUP_URL=https://bucket/x"}, "ACENTRIC_BACKUP_URL is a bucket and the folder in it, such as s3://my-bucket/acentric, and is https://bucket/x"},
		{[]string{"ACENTRIC_BACKUP_URL=s3://bucket/x", "ACENTRIC_BACKUP_EVERY=off"}, "ACENTRIC_BACKUP_EVERY=off is for a server that takes none"},
	} {
		cmd := exec.Command(harness.ServerBinaryPath(t), "serve")
		cmd.Env = append(os.Environ(), append([]string{"ACENTRIC_DATA=" + t.TempDir()}, c.env...)...)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(string(out), c.says) {
			t.Fatalf("%v: %v\n%s", c.env, err, out)
		}
	}

	// A server with a bucket in its environment copies each there, reached with AWS's own
	// credentials, and says so as it starts.
	bucket := harness.NewFakeBucket(t, "AKIAENV", "env-secret")
	adminKey := "admin-key-for-backups-0123456789"
	addr := freeAddr(t)
	envData := t.TempDir()
	p := runServerAt(t, "http://"+addr, envData, []string{
		"ACENTRIC_WORKERD_BIN=" + fakeWorkerd(t),
		"ACENTRIC_ADMIN_KEY=" + adminKey,
		"ACENTRIC_BACKUP_URL=s3://env-bucket/server",
		"ACENTRIC_BACKUP_EVERY=12h",
		"ACENTRIC_BACKUP_KEEP=4",
		"AWS_ENDPOINT_URL_S3=" + bucket.URL,
		"AWS_REGION=eu-west-1",
		"AWS_ACCESS_KEY_ID=AKIAENV",
		"AWS_SECRET_ACCESS_KEY=env-secret",
		"AWS_CONFIG_FILE=" + filepath.Join(envData, "no-aws-config"),
		"AWS_SHARED_CREDENTIALS_FILE=" + filepath.Join(envData, "no-aws-credentials"),
	}, "serve", "--addr="+addr, "--data-dir="+envData)
	p.healthy(t, 20*time.Second)
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(p.printed(), "backups are copied to s3://env-bucket/server as well") {
		if time.Now().After(deadline) {
			t.Fatalf("the server does not say where backups are copied:\n%s", p.printed())
		}
		time.Sleep(50 * time.Millisecond)
	}
	call := func(method, path string, out any) int {
		req, _ := http.NewRequest(method, p.url+path, nil)
		req.Header.Set("Authorization", "Bearer "+adminKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_ = json.NewDecoder(resp.Body).Decode(out)
		return resp.StatusCode
	}
	var settings protocol.BackupSettings
	call(http.MethodGet, "/v1/backups/settings", &settings)
	if settings.Source != "environment" || settings.EveryMs != 12*3_600_000 || settings.Keep != 4 ||
		settings.Dir != filepath.Join(envData, "backups") || settings.Bucket == nil ||
		settings.Bucket.URL != "s3://env-bucket/server" || strOf(settings.Bucket.Endpoint) != bucket.URL ||
		strOf(settings.Bucket.Region) != "eu-west-1" || settings.Bucket.AccessKeyID != nil {
		t.Fatalf("the environment's settings: %+v", settings)
	}
	var taken protocol.Backup
	if code := call(http.MethodPost, "/v1/backups", &taken); code != http.StatusCreated || !taken.InBucket {
		t.Fatalf("a backup to the environment's bucket: %d %+v\n%s", code, taken, p.printed())
	}
	if bucket.Object("env-bucket", "server/"+taken.Name) == nil {
		t.Fatalf("not in the bucket: %v", bucket.Names("env-bucket", ""))
	}
}

var backupName = regexp.MustCompile(`^acentric-\d{4}-\d\d-\d\dT\d\d-\d\d-\d\dZ-before-upgrade-` + regexp.QuoteMeta(protocol.Version) + `\.tar$`)
