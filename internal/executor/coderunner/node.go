// Package coderunner implements core.CodeRunner to execute `code` mode JavaScript scripts
// with tools.*, listServers(), searchTools(), describeTool(), store.*, resultOf(), and logsOf().
package coderunner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	"github.com/acentricai/acentric-runtime/internal/core"
)

// NodeRunner executes isolated `code` mode JS via Node's vm module with NDJSON host RPC.
type NodeRunner struct {
	Binary string
}

var _ core.CodeRunner = (*NodeRunner)(nil)

// NewNodeRunner constructs a Node-backed CodeRunner (defaults to "node" on PATH).
func NewNodeRunner() *NodeRunner {
	return &NodeRunner{Binary: "node"}
}

const runnerScript = `
const readline = require('node:readline');
const vm = require('node:vm');

let nextId = 1;
const pending = new Map();
const logs = [];

const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });

function send(msg) {
  process.stdout.write(JSON.stringify(msg) + '\n');
}

function ask(op, payload) {
  const id = nextId++;
  return new Promise((resolve, reject) => {
    pending.set(id, { resolve, reject });
    send({ t: 'rpc', id, op, ...payload });
  });
}

rl.on('line', async (line) => {
  if (!line.trim()) return;
  const msg = JSON.parse(line);
  if (msg.t === 'resp') {
    const p = pending.get(msg.id);
    pending.delete(msg.id);
    if (!p) return;
    if (msg.error) p.reject(new Error(msg.error));
    else p.resolve(msg.value);
    return;
  }
  if (msg.t === 'run') {
    try {
      const tools = new Proxy({}, {
        get(_t, prop) {
          return (args) => ask('tool', { name: String(prop), args: args ?? {} });
        },
      });
      const store = {
        get: (key) => ask('store.get', { key: String(key) }),
        set: (key, value) => ask('store.set', { key: String(key), value }),
        delete: (key) => ask('store.delete', { key: String(key) }),
        list: () => ask('store.list', {}),
      };
      const sandbox = {
        tools,
        store,
        listServers: () => ask('listServers', {}),
        searchTools: (query, opts) => ask('searchTools', { query: String(query ?? ''), server: opts?.server ?? '', limit: opts?.limit ?? 20 }),
        describeTool: (name) => ask('describeTool', { name: String(name) }),
        resultOf: (id) => ask('resultOf', { name: String(id) }),
        logsOf: (id) => ask('logsOf', { name: String(id) }),
        setTimeout,
        clearTimeout,
        console: {
          log: (...xs) => logs.push(xs.map((x) => (typeof x === 'string' ? x : JSON.stringify(x))).join(' ')),
          error: (...xs) => logs.push(xs.map((x) => (typeof x === 'string' ? x : JSON.stringify(x))).join(' ')),
        },
      };
      const ctx = vm.createContext(sandbox);
      const wrapped = '(async () => {\n' + msg.script + '\n})()';
      const val = await vm.runInContext(wrapped, ctx, { timeout: 30000 });
      const hasVal = val !== undefined;
      const isFalsy = val === null || val === undefined || val === false;
      send({ t: 'done', hasVal, isFalsy, value: hasVal ? val : null, logs: logs.join('\n') });
    } catch (err) {
      send({ t: 'err', message: err instanceof Error ? err.message : String(err), logs: logs.join('\n') });
    } finally {
      rl.close();
    }
  }
});
`

func (r *NodeRunner) Run(ctx context.Context, script string, host core.CodeHost) (core.CodeResult, error) {
	bin := r.Binary
	if bin == "" {
		bin = "node"
	}
	cmd := exec.CommandContext(ctx, bin, "-e", runnerScript)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return core.CodeResult{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return core.CodeResult{}, err
	}
	if err := cmd.Start(); err != nil {
		return core.CodeResult{}, fmt.Errorf("start code runner: %w", err)
	}

	var writeMu sync.Mutex
	writeLine := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err = stdin.Write(append(b, '\n'))
		return err
	}

	if err := writeLine(map[string]any{"t": "run", "script": script}); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return core.CodeResult{}, err
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 16<<20)

	var (
		finalRes core.CodeResult
		finalErr error
		gotFinal bool
	)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg struct {
			T       string          `json:"t"`
			ID      int             `json:"id"`
			Op      string          `json:"op"`
			Name    string          `json:"name"`
			Args    json.RawMessage `json:"args"`
			Key     string          `json:"key"`
			Value   json.RawMessage `json:"value"`
			Query   string          `json:"query"`
			Server  string          `json:"server"`
			Limit   int             `json:"limit"`
			TaskID  string          `json:"id_ref"`
			HasVal  bool            `json:"hasVal"`
			IsFalsy bool            `json:"isFalsy"`
			Logs    string          `json:"logs"`
			Message string          `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		switch msg.T {
		case "rpc":
			go func() {
				val, rpcErr := handleRPC(ctx, host, line)
				resp := map[string]any{"t": "resp", "id": msg.ID}
				if rpcErr != nil {
					resp["error"] = rpcErr.Error()
				} else {
					resp["value"] = val
				}
				_ = writeLine(resp)
			}()
		case "done":
			gotFinal = true
			finalRes = core.CodeResult{
				Value:   msg.Value,
				HasVal:  msg.HasVal,
				IsFalsy: msg.IsFalsy,
				Logs:    msg.Logs,
			}
		case "err":
			gotFinal = true
			finalRes.Logs = msg.Logs
			finalErr = errors.New(msg.Message)
		}
	}

	_ = stdin.Close()
	_ = cmd.Wait()
	if !gotFinal && finalErr == nil {
		if ctx.Err() != nil {
			return finalRes, ctx.Err()
		}
		return finalRes, errors.New("code runner exited without result")
	}
	return finalRes, finalErr
}

func handleRPC(ctx context.Context, host core.CodeHost, rawLine string) (any, error) {
	var req struct {
		Op     string          `json:"op"`
		Name   string          `json:"name"`
		Args   json.RawMessage `json:"args"`
		Key    string          `json:"key"`
		Value  json.RawMessage `json:"value"`
		Query  string          `json:"query"`
		Server string          `json:"server"`
		Limit  int             `json:"limit"`
	}
	var taskRef struct {
		ID any `json:"id"`
	}
	_ = json.Unmarshal([]byte(rawLine), &req)
	_ = json.Unmarshal([]byte(rawLine), &taskRef)

	switch req.Op {
	case "tool":
		raw, err := host.CallTool(ctx, req.Name, req.Args)
		if err != nil {
			return nil, err
		}
		var out any
		if err := json.Unmarshal(raw, &out); err != nil {
			return string(raw), nil
		}
		return out, nil
	case "listServers":
		return host.ListServers(ctx)
	case "searchTools":
		return host.SearchTools(ctx, req.Query, req.Server, req.Limit)
	case "describeTool":
		return host.DescribeTool(ctx, req.Name)
	case "store.get":
		raw, ok, err := host.StoreGet(ctx, req.Key)
		if err != nil || !ok {
			return nil, err
		}
		var out any
		_ = json.Unmarshal(raw, &out)
		return out, nil
	case "store.set":
		return nil, host.StoreSet(ctx, req.Key, req.Value)
	case "store.delete":
		return nil, host.StoreDelete(ctx, req.Key)
	case "store.list":
		return host.StoreList(ctx)
	case "resultOf":
		raw, err := host.ResultOf(ctx, req.Name)
		if err != nil {
			return nil, err
		}
		var out any
		_ = json.Unmarshal(raw, &out)
		return out, nil
	case "logsOf":
		return host.LogsOf(ctx, req.Name)
	default:
		return nil, fmt.Errorf("unknown code RPC op %q", req.Op)
	}
}
