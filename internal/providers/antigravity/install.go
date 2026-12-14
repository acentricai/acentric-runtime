// Package antigravity implements Antigravity on Google Antigravity plans: the calls of an
// account's actors are made by Google's Antigravity CLI, `agy acp`, signed in to the account's
// plan in a folder of the account's own (specs/providers/antigravity.md).
//
// The CLI is not part of the server. A server started with Antigravity downloads it the first
// time into <data>/antigravity/cli/<version>, and from then on runs it from there. What is
// downloaded is exactly what this version was built and tested with: cli/release.json holds each
// platform's file and its SHA-512, as Google's updater lists them, and a file that does not match
// is refused. A version of the server with another is what installs another; the CLI does not
// update itself.
package antigravity

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

//go:embed cli/release.json
var shippedRelease []byte

// release is the CLI this server installs: its version, and each platform's file.
type release struct {
	Version string                 `json:"version"`
	Files   map[string]releaseFile `json:"files"`
}

type releaseFile struct {
	URL    string `json:"url"`
	SHA512 string `json:"sha512"`
}

var shipped = func() release {
	var r release
	if err := json.Unmarshal(shippedRelease, &r); err != nil || r.Version == "" || len(r.Files) == 0 {
		panic("antigravity: cli/release.json names no release")
	}
	return r
}()

// CLIVersion is the version of the Antigravity CLI this server is built and tested with.
var CLIVersion = shipped.Version

// downloadWait is how long downloading the CLI may take: it is a few hundred megabytes.
const downloadWait = 15 * time.Minute

// BootstrapOptions configures where the Antigravity CLI is, and how the provider runs.
type BootstrapOptions struct {
	DataDir string
	// BinaryOverride is a CLI installed already (ACENTRIC_ANTIGRAVITY_BINARY): nothing is
	// downloaded.
	BinaryOverride string
	// DownloadBase, when set, is where the release's files are fetched from instead of Google's
	// bucket: the file's own name is put after it. The SHA-512 is checked the same.
	DownloadBase string
	// Release, when set, is the release installed in place of the shipped one, for tests.
	Release []byte
	// IdleAfter is how long a conversation's process with nothing to do is kept before it is
	// stopped (ACENTRIC_ANTIGRAVITY_IDLE). Zero is two minutes.
	IdleAfter time.Duration
	// MaxSessions is how many conversations' processes are kept at once
	// (ACENTRIC_ANTIGRAVITY_SESSIONS). Zero is one for each 300 MB of the host's memory, and two
	// at least.
	MaxSessions int
	// CallLimit is how long a call of the engine's tools may wait for its result in the CLI
	// before the turn is cancelled. Zero is 170 seconds, under the CLI's three minutes.
	CallLimit time.Duration
	// Report is where what the CLI said of a conversation that failed is written.
	Report func(line string)
	Now    func() time.Time
}

// Installation is a verified CLI, and the folder the provider keeps its accounts in.
type Installation struct {
	HomeDir    string
	BinaryPath string
	Version    string
	Downloaded bool // the CLI was downloaded during this EnsureCLI call
}

// EnsureCLI finds the Antigravity CLI, downloading it into <dataDir>/antigravity/cli/<version>
// when it is not there. It is only run for a server started with Antigravity.
func EnsureCLI(ctx context.Context, opts BootstrapOptions) (Installation, error) {
	homeDir := filepath.Join(opts.DataDir, "antigravity")
	for _, dir := range []string{"accounts", "work"} {
		if err := os.MkdirAll(filepath.Join(homeDir, dir), 0o700); err != nil {
			return Installation{}, fmt.Errorf("create antigravity %s folder: %w", dir, err)
		}
	}
	if bin := strings.TrimSpace(opts.BinaryOverride); bin != "" {
		if st, err := os.Stat(bin); err != nil || st.IsDir() {
			return Installation{}, fmt.Errorf("ACENTRIC_ANTIGRAVITY_BINARY is not a program's file: %s", bin)
		}
		return Installation{HomeDir: homeDir, BinaryPath: bin, Version: ""}, nil
	}
	rel := shipped
	if len(opts.Release) > 0 {
		if err := json.Unmarshal(opts.Release, &rel); err != nil || rel.Version == "" {
			return Installation{}, errors.New("the release to install names no version")
		}
	}
	target, err := platformTarget()
	if err != nil {
		return Installation{}, err
	}
	file, ok := rel.Files[target]
	if !ok {
		return Installation{}, fmt.Errorf("the Antigravity CLI %s has no build for %s", rel.Version, target)
	}
	dir := filepath.Join(homeDir, "cli", rel.Version)
	bin := filepath.Join(dir, executableName())
	stamp := filepath.Join(dir, "sha512")
	if had, err := os.ReadFile(stamp); err == nil && strings.TrimSpace(string(had)) == file.SHA512 {
		if st, err := os.Stat(bin); err == nil && !st.IsDir() {
			return Installation{HomeDir: homeDir, BinaryPath: bin, Version: rel.Version}, nil
		}
	}
	if err := download(ctx, file, opts.DownloadBase, dir, bin); err != nil {
		return Installation{}, err
	}
	if err := os.WriteFile(stamp, []byte(file.SHA512+"\n"), 0o600); err != nil {
		return Installation{}, fmt.Errorf("record the antigravity cli: %w", err)
	}
	return Installation{HomeDir: homeDir, BinaryPath: bin, Version: rel.Version, Downloaded: true}, nil
}

// platformTarget names this system's build as Google's updater does: such as darwin_arm64, or
// linux_amd64_musl on a Linux without glibc.
func platformTarget() (string, error) {
	arch := runtime.GOARCH
	if arch != "amd64" && arch != "arm64" {
		return "", fmt.Errorf("the Antigravity CLI is not built for %s", arch)
	}
	switch runtime.GOOS {
	case "darwin", "windows":
		return runtime.GOOS + "_" + arch, nil
	case "linux":
		if isMusl() {
			return "linux_" + arch + "_musl", nil
		}
		return "linux_" + arch, nil
	}
	return "", fmt.Errorf("the Antigravity CLI is not built for %s", runtime.GOOS)
}

func executableName() string {
	if runtime.GOOS == "windows" {
		return "agy.exe"
	}
	return "agy"
}

// download fetches the release's file, checks its SHA-512, and puts the program in it at bin.
// Nothing is left in place unless all of it is.
func download(ctx context.Context, file releaseFile, base, dir, bin string) error {
	url := file.URL
	if base != "" {
		url = strings.TrimRight(base, "/") + "/" + filepath.Base(file.URL)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create antigravity cli folder: %w", err)
	}
	dlCtx, cancel := context.WithTimeout(ctx, downloadWait)
	defer cancel()
	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download the Antigravity CLI %s: %w", CLIVersion, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download the Antigravity CLI from %s: %s", url, resp.Status)
	}
	part, err := os.CreateTemp(dir, "download-*")
	if err != nil {
		return err
	}
	defer os.Remove(part.Name())
	sum := sha512.New()
	if _, err := io.Copy(io.MultiWriter(part, sum), resp.Body); err != nil {
		part.Close()
		return fmt.Errorf("download the Antigravity CLI: %w", err)
	}
	if err := part.Close(); err != nil {
		return err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != strings.ToLower(file.SHA512) {
		return fmt.Errorf("the Antigravity CLI downloaded from %s is not the one this server installs: its SHA-512 is %s", url, got)
	}
	staged := bin + ".new"
	if strings.HasSuffix(file.URL, ".tar.gz") {
		if err := extractProgram(part.Name(), staged); err != nil {
			os.Remove(staged)
			return err
		}
	} else if err := os.Rename(part.Name(), staged); err != nil {
		return err
	}
	if err := os.Chmod(staged, 0o755); err != nil {
		return err
	}
	return os.Rename(staged, bin)
}

// extractProgram takes the CLI's program out of its archive: the one file of it named
// `antigravity` or `agy`.
func extractProgram(archive, to string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("the Antigravity CLI's archive cannot be read: %w", err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("the Antigravity CLI's archive has no program in it")
		}
		if err != nil {
			return fmt.Errorf("the Antigravity CLI's archive cannot be read: %w", err)
		}
		name := filepath.Base(h.Name)
		if h.Typeflag != tar.TypeReg || (name != "antigravity" && name != "agy") {
			continue
		}
		out, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o700)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, tr); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	}
}

// isMusl says whether this Linux's C library is musl: its dynamic loader is.
func isMusl() bool {
	if matches, _ := filepath.Glob("/lib/ld-musl-*.so.1"); len(matches) > 0 {
		return true
	}
	if glibc, _ := filepath.Glob("/lib*/ld-linux*.so*"); len(glibc) > 0 {
		return false
	}
	out, _ := exec.Command("ldd", "--version").CombinedOutput()
	return bytes.Contains(bytes.ToLower(out), []byte("musl"))
}

// ShippedRelease is the release this server installs, as it ships it.
func ShippedRelease() []byte { return append([]byte(nil), shippedRelease...) }
