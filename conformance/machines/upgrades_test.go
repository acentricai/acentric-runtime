package machines_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// The machine program is handed out, machines are upgraded to it, and templates are built again
// with it.
func TestUpgradesDownloadsAndRebuild(t *testing.T) {
	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")
	var resp *http.Response

	// The server's machine program, and its digest, for a system it hands one out for.
	goos, goarch := harness.HostPlatform()
	payload := []byte("#!/bin/sh\necho upgraded-acentric-machine-binary\n")
	wantSHA := rt.BundleMachineBinary(goos, goarch, payload)

	resp, binBytes := rt.GetRaw(t, rt.NewClient(t), "/downloads/machine/"+goos+"/"+goarch+"/acentric-machine", "")
	if resp.StatusCode != http.StatusOK || !bytes.Equal(binBytes, payload) || resp.Header.Get("X-Content-SHA256") != wantSHA {
		t.Fatalf("GET binary download: status=%d sha=%q", resp.StatusCode, resp.Header.Get("X-Content-SHA256"))
	}
	resp, shaBytes := rt.GetRaw(t, rt.NewClient(t), "/downloads/machine/"+goos+"/"+goarch+"/acentric-machine.sha256", "")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(string(shaBytes), wantSHA) {
		t.Fatalf("GET sha256 download: status=%d body=%q", resp.StatusCode, string(shaBytes))
	}
	resp, _ = rt.GetRaw(t, rt.NewClient(t), "/downloads/machine/plan9/mips/acentric-machine", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unbundled platform, got %d", resp.StatusCode)
	}

	// One machine upgraded, then every online one whose version is not the server's.
	var m1, m2, mOff protocol.MachineTokenResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "old-box-1", Agents: protocol.AllAgents()}, "", &m1)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "old-box-2", Agents: protocol.AllAgents()}, "", &m2)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "offline-box", Agents: protocol.AllAgents()}, "", &mOff)

	rt.StartOutdatedLoopbackDaemon(t, m1.Machine.ID, m1.Token, "0.0.1-old")
	rt.StartOutdatedLoopbackDaemon(t, m2.Machine.ID, m2.Token, "0.0.1-old")

	// Offline machine upgrade returns 409 machine_offline.
	var errEnv protocol.ErrorEnvelope
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/offline-box/upgrade", nil, "", &errEnv)
	if resp.StatusCode != http.StatusConflict || errEnv.Error.Code != protocol.ErrMachineOffline {
		t.Fatalf("expected 409 machine_offline upgrading offline machine, got %d %+v", resp.StatusCode, errEnv)
	}

	// Verify old-box-1 starts out with current == false.
	var mView protocol.Machine
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/machines/old-box-1", nil, "", &mView)
	if mView.Current == nil || *mView.Current {
		t.Fatalf("expected old-box-1 current:false before upgrade, got %+v", mView)
	}

	// Single upgrade old-box-1 -> status: "upgraded", current flips to true!
	var oneUpd protocol.MachineUpdate
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/old-box-1/upgrade", nil, "", &oneUpd)
	if resp.StatusCode != http.StatusOK || oneUpd.Status != "upgraded" || oneUpd.FromVersion != "0.0.1-old" || oneUpd.ToVersion != protocol.Version {
		t.Fatalf("single machine upgrade failed: %d %+v", resp.StatusCode, oneUpd)
	}
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/machines/old-box-1", nil, "", &mView)
	if mView.Current == nil || !*mView.Current {
		t.Fatalf("expected old-box-1 current:true after upgrade, got %+v", mView)
	}
	// Repeat single upgrade -> status: "current".
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/old-box-1/upgrade", nil, "", &oneUpd)
	if resp.StatusCode != http.StatusOK || oneUpd.Status != "current" {
		t.Fatalf("repeat single upgrade expected current, got %d %+v", resp.StatusCode, oneUpd)
	}

	// Bulk upgrade -> upgrades ONLY remaining outdated online daemon (old-box-2)!
	var bulkUpd protocol.BulkMachineUpgradeResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/upgrade", nil, "", &bulkUpd)
	if resp.StatusCode != http.StatusOK || len(bulkUpd.Items) != 1 || bulkUpd.Items[0].Name != "old-box-2" || bulkUpd.Items[0].Status != "upgraded" {
		t.Fatalf("bulk upgrade expected 1 upgraded (old-box-2), got %d %+v", resp.StatusCode, bulkUpd)
	}

	// A template built again: answered as it begins, with the snapshot it had until the new one is saved.
	rt.HandOutLinuxProgram()
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts", protocol.CreateSandboxAccountRequest{
		Provider: "fake-cloud", Name: "sb-rebuild-acct", APIKey: "sb-valid-key",
	}, "", nil)
	var tplBefore protocol.SandboxTemplate
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts/sb-rebuild-acct/templates", protocol.CreateSandboxTemplateRequest{
		Name: "dev-img", Script: "echo setup",
	}, "", nil)
	tplBefore = rt.WaitSandboxTemplate(t, "sb-rebuild-acct", "dev-img")

	// Answered while it rebuilds, with the snapshot it had; the new one replaces it once saved.
	var tplAfter protocol.SandboxTemplate
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts/sb-rebuild-acct/templates/dev-img/rebuild", nil, "", &tplAfter)
	if resp.StatusCode != http.StatusAccepted || tplAfter.Status != "building" || tplBefore.ProviderTemplateID == nil || tplAfter.ProviderTemplateID == nil || *tplAfter.ProviderTemplateID != *tplBefore.ProviderTemplateID {
		t.Fatalf("template rebuild failed: %d before=%+v after=%+v", resp.StatusCode, tplBefore, tplAfter)
	}
	tplAfter = rt.WaitSandboxTemplate(t, "sb-rebuild-acct", "dev-img")
	if tplAfter.Status != "ready" || tplAfter.ProviderTemplateID == nil || *tplAfter.ProviderTemplateID == *tplBefore.ProviderTemplateID {
		t.Fatalf("template rebuild did not replace the snapshot: before=%+v after=%+v", tplBefore, tplAfter)
	}
}
