package daemon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	maxToolsInputBytes      = 16 << 20 // 16 MiB, aligned with daemon IPC frame limit
	defaultBatchConcurrency = 8
	maxBatchConcurrency     = 16
)

type ipcRequest struct {
	Token   string                           `json:"token"`
	Op      string                           `json:"op"` // "show" | "tools"
	Paths   []string                         `json:"paths,omitempty"`
	ToolReq *protocol.DaemonToolProxyRequest `json:"toolReq,omitempty"`
}

type ipcResponse struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func writeIPCResp(w io.Writer, resp ipcResponse) {
	raw, _ := json.Marshal(resp)
	_, _ = w.Write(append(raw, '\n'))
}

func sendIPC(req ipcRequest) (ipcResponse, error) {
	sock := os.Getenv("ACENTRIC_IPC_SOCKET")
	tok := os.Getenv("ACENTRIC_CMD_TOKEN")
	if sock == "" || tok == "" {
		return ipcResponse{}, errors.New("must be run inside an acentric-machine command")
	}
	req.Token = tok

	conn, err := net.Dial("unix", sock)
	if err != nil {
		return ipcResponse{}, fmt.Errorf("connect daemon IPC: %w", err)
	}
	defer conn.Close()

	raw, err := json.Marshal(req)
	if err != nil {
		return ipcResponse{}, err
	}
	if _, err := conn.Write(append(raw, '\n')); err != nil {
		return ipcResponse{}, err
	}
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 16<<20)
	if !scanner.Scan() {
		return ipcResponse{}, errors.New("empty response from daemon IPC")
	}
	var resp ipcResponse
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		return ipcResponse{}, err
	}
	if resp.Error != "" {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

// RunShowCLI implements `show <file>...` invoked via PATH symlink inside a bash command.
func RunShowCLI(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: show <image-file>...")
	}
	absPaths := make([]string, len(args))
	for i, p := range args {
		abs, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		absPaths[i] = abs
	}
	_, err := sendIPC(ipcRequest{Op: "show", Paths: absPaths})
	return err
}

// RunToolsCLI implements `tools servers|search|describe|call|batch` invoked via PATH symlink inside bash.
func RunToolsCLI(args []string, stdout io.Writer) error {
	return runToolsCLI(args, os.Stdin, stdinIsReadable(os.Stdin), stdout, sendIPC)
}

func stdinIsReadable(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	// Pipes, redirected files, and shell heredocs (<<'EOF') are not char devices (/dev/null or TTY).
	return fi.Mode()&os.ModeCharDevice == 0
}

type ipcSender func(ipcRequest) (ipcResponse, error)

type batchCallItem struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type batchCallResult struct {
	Name   string          `json:"name"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func runToolsCLI(args []string, stdin io.Reader, stdinAuto bool, stdout io.Writer, send ipcSender) error {
	if len(args) == 0 {
		return errors.New("usage: tools <servers|search|describe|call|batch> ...")
	}
	if args[0] == "batch" {
		return runToolsBatch(args[1:], stdin, stdinAuto, stdout, send)
	}

	var toolReq protocol.DaemonToolProxyRequest
	var outPath string

	switch args[0] {
	case "servers":
		toolReq.Op = "servers"
	case "search":
		toolReq.Op = "search"
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--server":
				if i+1 < len(args) {
					i++
					toolReq.Server = args[i]
				}
			case "--limit":
				if i+1 < len(args) {
					i++
					toolReq.Limit, _ = strconv.Atoi(args[i])
				}
			default:
				if toolReq.Query == "" {
					toolReq.Query = args[i]
				} else {
					toolReq.Query += " " + args[i]
				}
			}
		}
	case "describe":
		if len(args) < 2 {
			return errors.New("usage: tools describe <name>")
		}
		toolReq.Op = "describe"
		toolReq.Name = args[1]
	case "call":
		if len(args) < 2 {
			return errors.New("usage: tools call <name> ['<json>' | - | --in <path>] [--out <path>]")
		}
		toolReq.Op = "call"
		toolReq.Name = args[1]
		var (
			inlineArg string
			hasInline bool
			useStdin  bool
			inPath    string
		)
		for i := 2; i < len(args); i++ {
			switch args[i] {
			case "--out":
				if i+1 >= len(args) {
					return errors.New("missing path after --out")
				}
				i++
				outPath = args[i]
			case "--in":
				if i+1 >= len(args) {
					return errors.New("missing path after --in")
				}
				if inPath != "" {
					return errors.New("duplicate --in flag")
				}
				i++
				inPath = args[i]
			case "-":
				if useStdin {
					return errors.New("duplicate '-' stdin argument")
				}
				useStdin = true
			default:
				if strings.HasPrefix(args[i], "--") {
					return fmt.Errorf("unknown flag %q", args[i])
				}
				if hasInline {
					return fmt.Errorf("unexpected extra argument %q", args[i])
				}
				hasInline = true
				inlineArg = args[i]
			}
		}
		sources := 0
		if inPath != "" {
			sources++
		}
		if useStdin {
			sources++
		}
		if hasInline {
			sources++
		}
		if sources > 1 {
			return errors.New("specify at most one JSON input source (inline JSON, '-', or --in)")
		}

		resolvedArgs, err := resolveToolCallArgs(inlineArg, hasInline, useStdin, inPath, stdin, stdinAuto)
		if err != nil {
			return err
		}
		toolReq.Args = resolvedArgs
	default:
		return fmt.Errorf("unknown tools subcommand %q", args[0])
	}

	resp, err := send(ipcRequest{Op: "tools", ToolReq: &toolReq})
	if err != nil {
		return err
	}
	return writeToolsOutput(stdout, outPath, resp.Result)
}

func resolveToolCallArgs(inlineArg string, hasInline, useStdin bool, inPath string, stdin io.Reader, stdinAuto bool) (json.RawMessage, error) {
	switch {
	case inPath != "":
		raw, err := readFileBounded(inPath, maxToolsInputBytes)
		if err != nil {
			return nil, fmt.Errorf("read --in %s: %w", inPath, err)
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			return nil, fmt.Errorf("invalid JSON arguments in %s", inPath)
		}
		return json.RawMessage(trimmed), nil
	case useStdin:
		if stdin == nil {
			return nil, errors.New("stdin unavailable")
		}
		raw, err := readBounded(stdin, maxToolsInputBytes)
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			return nil, errors.New("invalid JSON arguments from stdin")
		}
		return json.RawMessage(trimmed), nil
	case hasInline:
		trimmed := bytes.TrimSpace([]byte(inlineArg))
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			return nil, fmt.Errorf("invalid JSON arguments: %s", inlineArg)
		}
		return json.RawMessage(trimmed), nil
	case stdinAuto && stdin != nil:
		raw, err := readBounded(stdin, maxToolsInputBytes)
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			return json.RawMessage("{}"), nil
		}
		if !json.Valid(trimmed) {
			return nil, errors.New("invalid JSON arguments from stdin")
		}
		return json.RawMessage(trimmed), nil
	default:
		return json.RawMessage("{}"), nil
	}
}

func runToolsBatch(args []string, stdin io.Reader, stdinAuto bool, stdout io.Writer, send ipcSender) error {
	var (
		inPath      string
		outPath     string
		inlineArg   string
		hasInline   bool
		useStdin    bool
		concurrency = defaultBatchConcurrency
	)
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--out":
			if i+1 >= len(args) {
				return errors.New("missing path after --out")
			}
			i++
			outPath = args[i]
		case "--in":
			if i+1 >= len(args) {
				return errors.New("missing path after --in")
			}
			if inPath != "" {
				return errors.New("duplicate --in flag")
			}
			i++
			inPath = args[i]
		case "--concurrency", "-c":
			if i+1 >= len(args) {
				return fmt.Errorf("missing value after %s", args[i])
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				return fmt.Errorf("invalid concurrency %q (expected positive integer)", args[i])
			}
			if n > maxBatchConcurrency {
				n = maxBatchConcurrency
			}
			concurrency = n
		case "-":
			if useStdin {
				return errors.New("duplicate '-' stdin argument")
			}
			useStdin = true
		default:
			if strings.HasPrefix(args[i], "-") {
				return fmt.Errorf("unknown flag %q", args[i])
			}
			if hasInline {
				return fmt.Errorf("unexpected extra argument %q", args[i])
			}
			hasInline = true
			inlineArg = args[i]
		}
	}

	sources := 0
	if inPath != "" {
		sources++
	}
	if useStdin {
		sources++
	}
	if hasInline {
		sources++
	}
	if sources > 1 {
		return errors.New("specify at most one batch input source (inline JSON, '-', or --in)")
	}

	var raw []byte
	var err error
	switch {
	case inPath != "":
		raw, err = readFileBounded(inPath, maxToolsInputBytes)
		if err != nil {
			return fmt.Errorf("read --in %s: %w", inPath, err)
		}
	case useStdin:
		if stdin == nil {
			return errors.New("stdin unavailable")
		}
		raw, err = readBounded(stdin, maxToolsInputBytes)
		if err != nil {
			return fmt.Errorf("read stdin: %w", err)
		}
	case hasInline:
		raw = []byte(inlineArg)
	case stdinAuto && stdin != nil:
		raw, err = readBounded(stdin, maxToolsInputBytes)
		if err != nil {
			return fmt.Errorf("read stdin: %w", err)
		}
	default:
		return errors.New("usage: tools batch [- | --in <path>] [--concurrency <n>] [--out <path>]")
	}

	items, err := parseBatchCalls(raw)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return writeToolsOutput(stdout, outPath, json.RawMessage("[]"))
	}

	// Execute batch calls concurrently up to `concurrency`, preserving exact input order.
	results := make([]batchCallResult, len(items))
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for idx, item := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, call batchCallItem) {
			defer wg.Done()
			defer func() { <-sem }()
			resp, callErr := send(ipcRequest{
				Op: "tools",
				ToolReq: &protocol.DaemonToolProxyRequest{
					Op:   "call",
					Name: call.Name,
					Args: call.Args,
				},
			})
			if callErr != nil {
				results[i] = batchCallResult{Name: call.Name, OK: false, Error: callErr.Error()}
				return
			}
			results[i] = batchCallResult{Name: call.Name, OK: true, Result: resp.Result}
		}(idx, item)
	}
	wg.Wait()

	encoded, err := json.Marshal(results)
	if err != nil {
		return err
	}
	return writeToolsOutput(stdout, outPath, encoded)
}

func parseBatchCalls(raw []byte) ([]batchCallItem, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	var items []batchCallItem
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("invalid batch JSON array: %w", err)
		}
	} else {
		// Accept JSONL / NDJSON (one JSON call object per non-empty line).
		for lineNo, line := range bytes.Split(trimmed, []byte{'\n'}) {
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			var item batchCallItem
			if err := json.Unmarshal(line, &item); err != nil {
				return nil, fmt.Errorf("invalid batch JSONL at line %d: %w", lineNo+1, err)
			}
			items = append(items, item)
		}
	}

	for i := range items {
		if strings.TrimSpace(items[i].Name) == "" {
			return nil, fmt.Errorf("batch item %d: name is required", i)
		}
		trimmedArgs := bytes.TrimSpace(items[i].Args)
		if len(trimmedArgs) == 0 {
			items[i].Args = json.RawMessage("{}")
		} else if !json.Valid(trimmedArgs) {
			return nil, fmt.Errorf("batch item %d (%s): invalid JSON args", i, items[i].Name)
		} else {
			items[i].Args = json.RawMessage(trimmedArgs)
		}
	}
	return items, nil
}

func readBounded(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("input exceeds maximum size (%d bytes)", max)
	}
	return data, nil
}

func readFileBounded(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBounded(f, max)
}

func writeToolsOutput(stdout io.Writer, outPath string, payload []byte) error {
	if outPath != "" {
		if err := os.WriteFile(outPath, payload, 0o644); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "%s\n", outPath)
		return nil
	}
	_, _ = fmt.Fprintf(stdout, "%s\n", string(payload))
	return nil
}
