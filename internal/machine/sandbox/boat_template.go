package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/machine/daemon"
)

const (
	boatTemplateDir            = "/tmp/acentric-template"
	boatTemplateOutputMaxBytes = 64 * 1024
)

// BoatBootScript is installed at /usr/local/lib/acentric/boot inside every Boat template
// snapshot, and run as the user `user` every time a sandbox made from it starts, the first time
// and each time it is started again after it slept. The server that made the sandbox put what
// its daemon enrols with in $provision: the daemon enrols once, keeps what it enrolled as in
// $identity, and from then on only connects. A sandbox made by hand from the same snapshot is
// given nothing to enrol with, and this ends after a minute.
const BoatBootScript = `#!/bin/sh
set -u
identity="$HOME/` + daemon.StateDirName + `/` + daemon.IdentityFileName + `"
provision="$HOME/` + daemon.ProvisionFileName + `"
waited=0
while [ ! -e "$identity" ] && [ ! -e "$provision" ]; do
  waited=$((waited + 1))
  [ "$waited" -ge 1200 ] && exit 0
  sleep 0.05
done
if [ ! -e "$identity" ]; then
  acentric-machine provision "$provision" || exit 1
fi
exec acentric-machine connect --foreground
`

// BoatSystemdUnit is installed at /etc/systemd/system/acentric-machine.service inside every
// Boat template snapshot. A daemon that fails, as one that could not reach the engine to enrol
// does, is started again.
const BoatSystemdUnit = `[Unit]
Description=The machine program of a sandbox an Acentric server made
Wants=network-online.target
After=network-online.target
StartLimitIntervalSec=0

[Service]
User=user
Environment=HOME=/home/user
ExecStart=/usr/local/lib/acentric/boot
Restart=on-failure
RestartSec=1

[Install]
WantedBy=multi-user.target
`

// BoatInstallCheckScript runs last in a template's builder, as `user`: the daemon runs, and
// nothing in the disk has enrolled, so that each sandbox made from it enrols as itself.
const BoatInstallCheckScript = `set -eu
if [ -e ~/` + daemon.StateDirName + ` ]; then
  echo "~/` + daemon.StateDirName + ` is there: a sandbox made from this one would not enrol as itself" >&2
  exit 1
fi
rm -f ~/` + daemon.ProvisionFileName + `
acentric-machine --version
sync`

const boatInstallScript = `set -eu
sudo install -D -m 755 ` + boatTemplateDir + `/acentric-machine /usr/local/bin/acentric-machine
sudo install -D -m 755 ` + boatTemplateDir + `/boot /usr/local/lib/acentric/boot
sudo install -D -m 644 ` + boatTemplateDir + `/acentric-machine.service /etc/systemd/system/acentric-machine.service
rm -rf ` + boatTemplateDir + `
sudo systemctl daemon-reload
sudo systemctl enable acentric-machine.service 2>&1
` + BoatInstallCheckScript

var boatArchMap = map[string]string{
	"x86_64":  "amd64",
	"amd64":   "amd64",
	"aarch64": "arm64",
	"arm64":   "arm64",
}

type boatCmdResp struct {
	ExitCode *int   `json:"exitCode"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	TimedOut bool   `json:"timedOut"`
}

// BuildTemplateWithParams builds a Boat saved-snapshot template from Boat's base image:
// 1. Boots a temporary `small` builder sandbox (`noEnv: true`),
// 2. Runs optional custom setup script detached while tailing its log,
// 3. Detects CPU arch via `uname -m`, uploads the Linux acentric-machine binary to a signed URL,
// 4. Installs acentric-machine, boot script, and systemd service, verifying clean un-enrolled disk,
// 5. Saves snapshot via POST /saved-snapshots and polls until ready,
// 6. Always deletes the temporary builder sandbox.
func (b *BoatProvider) BuildTemplateWithParams(ctx context.Context, params core.TemplateBuildParams) (string, string, error) {
	if params.Source.Type != "" && params.Source.Type != "script" {
		return "", "", fmt.Errorf("Boat snapshot templates only support script sources, not %q", params.Source.Type)
	}
	snapName := params.SnapshotName
	if snapName == "" {
		snapName = "acentric-" + params.Name
	}

	var output string
	appendOut := func(s string) {
		if s == "" {
			return
		}
		output = trimUTF8Tail(output+s, boatTemplateOutputMaxBytes)
		if params.OnOutput != nil {
			params.OnOutput(output)
		}
	}

	ttlSeconds := int((b.scriptTimeout+b.startTimeout+b.saveTimeout)/time.Second) + 600
	headers := map[string]string{}
	if params.IdempotencyKey != "" {
		headers["idempotency-key"] = params.IdempotencyKey
	}
	var made struct {
		Sandbox struct {
			ID string `json:"id"`
		} `json:"sandbox"`
	}
	err := b.call(ctx, params.APIKey, params.Config, http.MethodPost, "/sandboxes", map[string]any{
		"type":       "small",
		"noEnv":      true,
		"name":       "acentric template " + params.Name,
		"ttlSeconds": ttlSeconds,
		"labels":     params.Labels,
	}, headers, &made)
	if err != nil {
		return "", output, err
	}
	sbID := made.Sandbox.ID
	if sbID == "" {
		return "", output, errors.New("Boat answered without a builder sandbox")
	}
	one := "/sandboxes/" + url.PathEscape(sbID)

	// Always clean up the temporary builder sandbox regardless of success, failure, or cancellation.
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = b.Delete(cleanCtx, params.APIKey, params.Config, sbID)
	}()

	runCmd := func(command string, timeoutSec int) (boatCmdResp, error) {
		var r boatCmdResp
		err := b.call(ctx, params.APIKey, params.Config, http.MethodPost, one+"/commands", map[string]any{
			"command":        command,
			"timeoutSeconds": timeoutSec,
		}, nil, &r)
		return r, err
	}
	writeFile := func(path, content string) error {
		return b.call(ctx, params.APIKey, params.Config, http.MethodPut, one+"/files", map[string]any{
			"path":    path,
			"content": content,
		}, nil, nil)
	}

	// 0. Wait for builder sandbox to reach ready/idle/running.
	startDeadline := time.Now().Add(b.startTimeout)
	for {
		if err := ctx.Err(); err != nil {
			return "", output, errors.New("template build stopped")
		}
		var st struct {
			Sandbox struct {
				State string `json:"state"`
			} `json:"sandbox"`
		}
		if err := b.call(ctx, params.APIKey, params.Config, http.MethodGet, one, nil, nil, &st); err != nil {
			return "", output, err
		}
		switch st.Sandbox.State {
		case "ready", "idle", "running":
			goto builderReady
		case "error", "cancelled":
			return "", output, fmt.Errorf("builder sandbox failed to start (%s)", st.Sandbox.State)
		}
		if time.Now().After(startDeadline) {
			return "", output, errors.New("builder sandbox did not start in time")
		}
		if err := sleepCtx(ctx, b.pollInterval); err != nil {
			return "", output, errors.New("template build stopped")
		}
	}

builderReady:
	// 1. Run optional user setup script detached while tailing its log.
	if strings.TrimSpace(params.Source.Script) != "" {
		if err := writeFile(boatTemplateDir+"/script.sh", params.Source.Script); err != nil {
			return "", output, err
		}
		logPath := boatTemplateDir + "/output.log"
		var started struct {
			ProcessID any `json:"processId"`
		}
		if err := b.call(ctx, params.APIKey, params.Config, http.MethodPost, one+"/commands", map[string]any{
			"command":  fmt.Sprintf("cd ~ && exec bash %s/script.sh > %s 2>&1 < /dev/null", boatTemplateDir, logPath),
			"detached": true,
		}, nil, &started); err != nil {
			return "", output, err
		}
		pid := fmt.Sprintf("%v", started.ProcessID)
		if started.ProcessID == nil || pid == "" {
			return "", output, errors.New("Boat answered without processId for template script")
		}
		procPath := one + "/commands/" + url.PathEscape(pid)
		scriptDeadline := time.Now().Add(b.scriptTimeout)
		var procStatus struct {
			Running  bool `json:"running"`
			ExitCode *int `json:"exitCode"`
		}
		for {
			if ctx.Err() != nil || time.Now().After(scriptDeadline) {
				killCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				_ = b.call(killCtx, params.APIKey, params.Config, http.MethodDelete, procPath, nil, nil, nil)
				cancel()
				if ctx.Err() != nil {
					return "", output, errors.New("template build stopped")
				}
				return "", output, fmt.Errorf("template script exceeded %s timeout", b.scriptTimeout)
			}
			if err := sleepCtx(ctx, b.pollInterval); err != nil {
				continue
			}
			if err := b.call(ctx, params.APIKey, params.Config, http.MethodGet, procPath, nil, nil, &procStatus); err != nil {
				return "", output, err
			}
			if tail, tErr := runCmd(fmt.Sprintf("tail -c %d %s", boatTemplateOutputMaxBytes, logPath), 60); tErr == nil {
				output = ""
				appendOut(tail.Stdout)
			}
			if !procStatus.Running {
				break
			}
		}
		if procStatus.ExitCode == nil || *procStatus.ExitCode != 0 {
			if procStatus.ExitCode == nil {
				return "", output, errors.New("template script ended before finishing")
			}
			return "", output, fmt.Errorf("template script exited with code %d", *procStatus.ExitCode)
		}
	}

	// 2. Detect CPU arch & upload Linux acentric-machine binary via signed upload URL.
	unameRes, err := runCmd("uname -m", 60)
	if err != nil {
		return "", output, err
	}
	rawArch := strings.TrimSpace(unameRes.Stdout)
	goArch, ok := boatArchMap[rawArch]
	if !ok {
		return "", output, fmt.Errorf("unsupported Boat sandbox architecture %q", rawArch)
	}
	if params.Binaries == nil {
		return "", output, fmt.Errorf("server has no machine binary provider configured for linux/%s", goArch)
	}
	binBytes, _, err := params.Binaries.GetBinary("linux", goArch)
	if err != nil || len(binBytes) == 0 {
		return "", output, fmt.Errorf("server has no linux/%s acentric-machine binary for Boat template: %v", goArch, err)
	}

	var upload struct {
		URL string `json:"url"`
	}
	if err := b.call(ctx, params.APIKey, params.Config, http.MethodPost, one+"/files/upload-url", map[string]any{
		"path":       boatTemplateDir + "/acentric-machine",
		"ttlSeconds": 900,
	}, nil, &upload); err != nil {
		return "", output, err
	}
	if upload.URL == "" {
		return "", output, errors.New("Boat answered without upload URL for machine binary")
	}
	if err := b.putSignedBytes(ctx, upload.URL, binBytes); err != nil {
		return "", output, err
	}
	if err := writeFile(boatTemplateDir+"/boot", BoatBootScript); err != nil {
		return "", output, err
	}
	if err := writeFile(boatTemplateDir+"/acentric-machine.service", BoatSystemdUnit); err != nil {
		return "", output, err
	}

	// 3. Install & verify daemon + systemd unit on builder disk.
	appendOut("\n--- installing acentric-machine daemon ---\n")
	instRes, err := runCmd(boatInstallScript, 300)
	if err != nil {
		return "", output, err
	}
	appendOut(instRes.Stdout + instRes.Stderr)
	if instRes.ExitCode == nil || *instRes.ExitCode != 0 {
		if instRes.TimedOut {
			return "", output, errors.New("installing acentric-machine timed out")
		}
		return "", output, errors.New("failed to install acentric-machine inside Boat template")
	}

	// 4. Save snapshot and poll until ready.
	if err := b.call(ctx, params.APIKey, params.Config, http.MethodPost, "/saved-snapshots", map[string]any{
		"sandboxId": sbID,
		"name":      snapName,
	}, nil, nil); err != nil {
		return "", output, err
	}
	snapPath := "/saved-snapshots/" + url.PathEscape(snapName)
	saveDeadline := time.Now().Add(b.saveTimeout)
	for {
		if err := sleepCtx(ctx, b.pollInterval); err != nil {
			return "", output, errors.New("template build stopped")
		}
		var saved struct {
			Snapshot struct {
				Status string `json:"status"`
				Error  string `json:"error"`
			} `json:"snapshot"`
		}
		if err := b.call(ctx, params.APIKey, params.Config, http.MethodGet, snapPath, nil, nil, &saved); err != nil {
			return "", output, err
		}
		switch saved.Snapshot.Status {
		case "ready":
			return snapName, output, nil
		case "failed":
			if saved.Snapshot.Error != "" {
				return "", output, fmt.Errorf("Boat could not save snapshot: %s", saved.Snapshot.Error)
			}
			return "", output, errors.New("Boat could not save snapshot")
		}
		if time.Now().After(saveDeadline) {
			return "", output, errors.New("Boat took too long to save snapshot")
		}
	}
}

func (b *BoatProvider) putSignedBytes(ctx context.Context, signedURL string, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, signedURL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := b.uploadClient.Do(req)
	if err != nil {
		return fmt.Errorf("upload machine binary to Boat: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("upload machine binary to Boat failed with status %d", resp.StatusCode)
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func trimUTF8Tail(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
