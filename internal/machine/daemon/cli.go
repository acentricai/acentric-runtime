package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"github.com/acentricai/acentric-runtime/internal/protocol"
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

// RunToolsCLI implements `tools servers|search|describe|call` invoked via PATH symlink inside bash.
func RunToolsCLI(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: tools <servers|search|describe|call> ...")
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
			return errors.New("usage: tools call <name> '<json>' [--out <path>]")
		}
		toolReq.Op = "call"
		toolReq.Name = args[1]
		toolReq.Args = json.RawMessage("{}")
		for i := 2; i < len(args); i++ {
			if args[i] == "--out" && i+1 < len(args) {
				i++
				outPath = args[i]
			} else if json.Valid([]byte(args[i])) {
				toolReq.Args = json.RawMessage(args[i])
			} else {
				return fmt.Errorf("invalid JSON arguments: %s", args[i])
			}
		}
	default:
		return fmt.Errorf("unknown tools subcommand %q", args[0])
	}

	resp, err := sendIPC(ipcRequest{Op: "tools", ToolReq: &toolReq})
	if err != nil {
		return err
	}
	if outPath != "" {
		if err := os.WriteFile(outPath, resp.Result, 0o644); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "%s\n", outPath)
		return nil
	}
	_, _ = fmt.Fprintf(stdout, "%s\n", string(resp.Result))
	return nil
}
