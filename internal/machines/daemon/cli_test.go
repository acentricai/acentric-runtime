package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunToolsCallInputModes(t *testing.T) {
	var lastArgs json.RawMessage
	mockSend := func(req ipcRequest) (ipcResponse, error) {
		if req.Op != "tools" || req.ToolReq == nil || req.ToolReq.Op != "call" {
			return ipcResponse{}, errors.New("unexpected ipc request")
		}
		lastArgs = req.ToolReq.Args
		return ipcResponse{OK: true, Result: req.ToolReq.Args}, nil
	}

	// 1. Inline JSON.
	var out bytes.Buffer
	if err := runToolsCLI([]string{"call", "echo", `{"msg":"hi"}`}, nil, false, &out, mockSend); err != nil {
		t.Fatalf("inline call: %v", err)
	}
	if strings.TrimSpace(out.String()) != `{"msg":"hi"}` {
		t.Fatalf("unexpected inline output: %q", out.String())
	}

	// 2. Implicit piped/heredoc stdin (including apostrophes, quotes, $vars).
	out.Reset()
	heredoc := "{\"text\":\"Don't break $HOME or \\\"quotes\\\"\"}\n"
	if err := runToolsCLI([]string{"call", "echo"}, strings.NewReader(heredoc), true, &out, mockSend); err != nil {
		t.Fatalf("implicit stdin call: %v", err)
	}
	if string(lastArgs) != strings.TrimSpace(heredoc) {
		t.Fatalf("unexpected stdin args: %s", string(lastArgs))
	}

	// 3. Implicit empty stdin defaults to {}.
	out.Reset()
	if err := runToolsCLI([]string{"call", "ping"}, strings.NewReader("   \n"), true, &out, mockSend); err != nil {
		t.Fatalf("empty implicit stdin call: %v", err)
	}
	if string(lastArgs) != "{}" {
		t.Fatalf("expected {}, got %s", string(lastArgs))
	}

	// 4. Explicit '-' reads stdin even when stdinAuto is false; empty explicit '-' fails.
	out.Reset()
	if err := runToolsCLI([]string{"call", "echo", "-"}, strings.NewReader(`{"from":"dash"}`), false, &out, mockSend); err != nil {
		t.Fatalf("explicit '-' call: %v", err)
	}
	if string(lastArgs) != `{"from":"dash"}` {
		t.Fatalf("unexpected '-' args: %s", string(lastArgs))
	}
	if err := runToolsCLI([]string{"call", "echo", "-"}, strings.NewReader("  "), false, &out, mockSend); err == nil {
		t.Fatal("expected error for empty explicit '-' stdin")
	}

	// 5. File input via --in and output via --out.
	dir := t.TempDir()
	inFile := filepath.Join(dir, "in.json")
	outFile := filepath.Join(dir, "out.json")
	if err := os.WriteFile(inFile, []byte(`{"via":"file","n":42}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runToolsCLI([]string{"call", "echo", "--in", inFile, "--out", outFile}, nil, false, &out, mockSend); err != nil {
		t.Fatalf("--in/--out call: %v", err)
	}
	if strings.TrimSpace(out.String()) != outFile {
		t.Fatalf("expected stdout=%q, got %q", outFile, out.String())
	}
	written, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(written) != `{"via":"file","n":42}` {
		t.Fatalf("unexpected --out content: %q", string(written))
	}

	// 6. Conflicting sources and missing flag paths fail cleanly.
	for _, bad := range [][]string{
		{"call", "echo", `{"a":1}`, "--in", inFile},
		{"call", "echo", "-", `{"a":1}`},
		{"call", "echo", "--out"},
		{"call", "echo", "--in"},
		{"call", "echo", "{not-json"},
	} {
		if err := runToolsCLI(bad, strings.NewReader(`{}`), false, &out, mockSend); err == nil {
			t.Errorf("expected error for args %v, got nil", bad)
		}
	}
}

func TestRunToolsBatchConcurrencyOrderAndPartialFailure(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var mu sync.Mutex
	seen := map[string]string{}

	mockSend := func(req ipcRequest) (ipcResponse, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		name := req.ToolReq.Name
		mu.Lock()
		seen[name] = string(req.ToolReq.Args)
		mu.Unlock()

		// Deliberately reverse sleep durations so faster calls finish first, testing order preservation.
		switch name {
		case "slow":
			time.Sleep(45 * time.Millisecond)
			return ipcResponse{OK: true, Result: json.RawMessage(`{"v":"slow"}`)}, nil
		case "fail":
			time.Sleep(15 * time.Millisecond)
			return ipcResponse{}, errors.New("boom")
		default:
			time.Sleep(25 * time.Millisecond)
			return ipcResponse{OK: true, Result: json.RawMessage(`{"v":"` + name + `"}`)}, nil
		}
	}

	// 1. JSON array input via stdin with --concurrency 3.
	input := `[
		{"name":"slow","args":{"i":0}},
		{"name":"fail","args":{"i":1}},
		{"name":"fast1"},
		{"name":"fast2","args":{"i":3}}
	]`
	var out bytes.Buffer
	if err := runToolsCLI([]string{"batch", "--concurrency", "3"}, strings.NewReader(input), true, &out, mockSend); err != nil {
		t.Fatalf("batch array: %v", err)
	}
	var got []batchCallResult
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal batch output: %v (raw=%s)", err, out.String())
	}
	if len(got) != 4 {
		t.Fatalf("expected 4 results, got %d", len(got))
	}
	// Verify exact order preserved despite out-of-order completions.
	wantOrder := []string{"slow", "fail", "fast1", "fast2"}
	for i, w := range wantOrder {
		if got[i].Name != w {
			t.Fatalf("result[%d].Name = %q, want %q", i, got[i].Name, w)
		}
	}
	if !got[0].OK || string(got[0].Result) != `{"v":"slow"}` {
		t.Fatalf("unexpected slow result: %+v", got[0])
	}
	if got[1].OK || got[1].Error != "boom" {
		t.Fatalf("unexpected fail result: %+v", got[1])
	}
	if seen["fast1"] != "{}" {
		t.Fatalf("expected omitted args to default to {}, got %q", seen["fast1"])
	}
	if maxInFlight.Load() < 2 || maxInFlight.Load() > 3 {
		t.Fatalf("expected parallel in-flight within [2..3], got %d", maxInFlight.Load())
	}

	// 2. JSONL / NDJSON input via --in and --out.
	dir := t.TempDir()
	inPath := filepath.Join(dir, "batch.jsonl")
	outPath := filepath.Join(dir, "batch_out.json")
	jsonl := "{\"name\":\"fast1\",\"args\":{\"a\":1}}\n\n{\"name\":\"fast2\",\"args\":{\"b\":2}}\n"
	if err := os.WriteFile(inPath, []byte(jsonl), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runToolsCLI([]string{"batch", "--in", inPath, "--out", outPath}, nil, false, &out, mockSend); err != nil {
		t.Fatalf("batch jsonl: %v", err)
	}
	rawOut, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var gotJSONL []batchCallResult
	if err := json.Unmarshal(rawOut, &gotJSONL); err != nil {
		t.Fatalf("unmarshal jsonl batch output: %v", err)
	}
	if len(gotJSONL) != 2 || gotJSONL[0].Name != "fast1" || gotJSONL[1].Name != "fast2" {
		t.Fatalf("unexpected jsonl results: %+v", gotJSONL)
	}

	// 3. Invalid batch items / missing name / bad concurrency fail cleanly.
	if err := runToolsCLI([]string{"batch"}, strings.NewReader(`[{"args":{}}]`), true, &out, mockSend); err == nil {
		t.Fatal("expected error for batch item without name")
	}
	if err := runToolsCLI([]string{"batch", "--concurrency", "0"}, strings.NewReader(`[]`), true, &out, mockSend); err == nil {
		t.Fatal("expected error for --concurrency 0")
	}
}
