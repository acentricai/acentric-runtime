package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type acentricProject struct {
	Agents map[string]string `json:"agents"`
}

var nodeBuiltinImportRe = regexp.MustCompile(`(?m)(?:from\s+['"]|import\s+['"]|require\(\s*['"])(?:node:)?(fs|path|os|child_process|net|tls|http|https|dgram|dns|cluster|worker_threads|vm|v8|inspector|module|readline|repl|stream|zlib|crypto)['"]`)

func (a *app) cmdInit(args []string) error {
	fs := parseFlags(args)
	dir := "."
	if len(fs.pos) > 0 {
		dir = fs.pos[0]
	}
	if err := os.MkdirAll(filepath.Join(dir, "agents"), 0o755); err != nil {
		return err
	}

	projPath := filepath.Join(dir, "acentric.json")
	if _, err := os.Stat(projPath); err == nil {
		return fmt.Errorf("%s already exists", projPath)
	}

	proj := acentricProject{Agents: map[string]string{"assistant": "agents/assistant.ts"}}
	projRaw, _ := json.MarshalIndent(proj, "", "  ")
	if err := os.WriteFile(projPath, append(projRaw, '\n'), 0o644); err != nil {
		return err
	}

	pkgJSON := `{
  "name": "acentric-agents",
  "private": true,
  "type": "module",
  "dependencies": {
    "@acentric/agent": "^0.1.0"
  }
}
`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		return err
	}

	tsconfig := `{
  "compilerOptions": {
    "target": "ES2022",
    "module": "ESNext",
    "moduleResolution": "Bundler",
    "strict": true,
    "noEmit": true
  },
  "include": ["agents/**/*.ts"]
}
`
	if err := os.WriteFile(filepath.Join(dir, "tsconfig.json"), []byte(tsconfig), 0o644); err != nil {
		return err
	}

	starter := starterAgentSource("assistant")
	if err := os.WriteFile(filepath.Join(dir, "agents", "assistant.ts"), []byte(starter), 0o644); err != nil {
		return err
	}

	if a.jsonOut {
		return a.printJSON(map[string]any{"ok": true, "dir": dir, "project": proj})
	}
	_, _ = fmt.Fprintf(a.stdout, "Initialized Acentric project in %s (acentric.json, agents/assistant.ts)\n", dir)
	return nil
}

func (a *app) cmdAdd(args []string) error {
	fs := parseFlags(args)
	if len(fs.pos) < 1 {
		return errors.New("usage: acentric add <agent-name> [--dir <project-dir>]")
	}
	name := strings.TrimSpace(fs.pos[0])
	dir := firstNonEmpty(fs.get("dir"), ".")
	projPath := filepath.Join(dir, "acentric.json")
	raw, err := os.ReadFile(projPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", projPath, err)
	}
	var proj acentricProject
	if err := json.Unmarshal(raw, &proj); err != nil {
		return fmt.Errorf("parse %s: %w", projPath, err)
	}
	if proj.Agents == nil {
		proj.Agents = make(map[string]string)
	}
	if _, exists := proj.Agents[name]; exists {
		return fmt.Errorf("agent %q already exists in acentric.json", name)
	}
	relPath := filepath.ToSlash(filepath.Join("agents", name+".ts"))
	fullPath := filepath.Join(dir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(fullPath, []byte(starterAgentSource(name)), 0o644); err != nil {
		return err
	}
	proj.Agents[name] = relPath
	updated, _ := json.MarshalIndent(proj, "", "  ")
	if err := os.WriteFile(projPath, append(updated, '\n'), 0o644); err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(map[string]any{"ok": true, "agent": name, "file": relPath})
	}
	_, _ = fmt.Fprintf(a.stdout, "Added agent %q -> %s\n", name, relPath)
	return nil
}

func (a *app) cmdDeploy(args []string) error {
	fs := parseFlags(args)
	dir := firstNonEmpty(fs.get("dir"), ".")
	dryRun := fs.has("dry-run")
	noActivate := fs.has("no-activate")

	projPath := filepath.Join(dir, "acentric.json")
	raw, err := os.ReadFile(projPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", projPath, err)
	}
	var proj acentricProject
	if err := json.Unmarshal(raw, &proj); err != nil {
		return fmt.Errorf("parse %s: %w", projPath, err)
	}

	targets := fs.pos
	if len(targets) == 0 {
		for k := range proj.Agents {
			targets = append(targets, k)
		}
		sort.Strings(targets)
	}
	if len(targets) == 0 {
		return errors.New("no agents defined in acentric.json")
	}

	var results []any
	for _, name := range targets {
		relFile, ok := proj.Agents[name]
		if !ok {
			return fmt.Errorf("agent %q not found in acentric.json", name)
		}
		absFile := filepath.Join(dir, filepath.FromSlash(relFile))
		code, err := bundleAgentFile(absFile)
		if err != nil {
			return fmt.Errorf("bundle %s (%s): %w", name, relFile, err)
		}
		if dryRun {
			results = append(results, map[string]any{
				"agent":  name,
				"file":   relFile,
				"bytes":  len(code),
				"dryRun": true,
			})
			if !a.jsonOut {
				_, _ = fmt.Fprintf(a.stdout, "[dry-run] %s (%s): %d bytes\n", name, relFile, len(code))
			}
			continue
		}

		activate := !noActivate
		var res protocol.DeployResponse
		if err := a.doJSON(http.MethodPost, "/v1/deployments", nil, protocol.DeployRequest{
			Agent:    name,
			Code:     code,
			Manifest: protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion},
			Activate: &activate,
		}, &res); err != nil {
			return err
		}
		results = append(results, res)
		if !a.jsonOut {
			status := "deployed"
			if !res.Created {
				status = "unchanged"
			}
			_, _ = fmt.Fprintf(a.stdout, "%s %s v%d (%s)\n", status, res.Agent.Name, res.Deployment.Version, res.Deployment.ID)
			if len(res.UnsetSecrets) > 0 {
				_, _ = fmt.Fprintf(a.stdout, "  unset secrets: %s\n", strings.Join(res.UnsetSecrets, ", "))
			}
		}
	}
	if a.jsonOut {
		return a.printJSON(map[string]any{"items": results})
	}
	return nil
}

func bundleAgentFile(absPath string) (string, error) {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return "", err
	}
	src := string(raw)
	if m := nodeBuiltinImportRe.FindStringSubmatch(src); len(m) > 1 {
		return "", fmt.Errorf("node built-in module %q is forbidden in Web-standard agent bundles", m[1])
	}
	// If esbuild is installed on PATH, bundle with Web-standard ESM settings; otherwise return source directly.
	if esbuildPath, err := exec.LookPath("esbuild"); err == nil && strings.HasSuffix(absPath, ".ts") {
		cmd := exec.Command(esbuildPath, absPath, "--bundle", "--format=esm", "--platform=browser", "--target=es2022")
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("esbuild failed: %s", strings.TrimSpace(string(out)))
		}
		return string(out), nil
	}
	return src, nil
}

func starterAgentSource(name string) string {
	return fmt.Sprintf(`import { Agent } from '@acentric/agent';

export default new Agent({
  providers: [{ id: 'anthropic' }, { id: 'openai' }],
  instructions: 'You are %s, a helpful Acentric agent.',
  inputs: {
    message: {
      schema: {
        '~standard': {
          version: 1,
          vendor: 'acentric',
          validate: (v: unknown) => ({ value: v as { text: string } }),
        },
        jsonSchema: { type: 'object', properties: { text: { type: 'string' } }, required: ['text'] },
      },
      handler: (input) => input.text,
    },
  },
});
`, name)
}
