package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const reportMarker = "<!-- acentric-pr-report -->"

var clauseLineRe = regexp.MustCompile(`^(?:#{1,6}\s+|-\s+|\|\s*)` + "`?" + `\[([A-Z]{2,8}-\d{3})\]` + "`?" + `\s*(.*)$`)

type specClause struct {
	ID   string
	File string
	Text string
}

type prReportInput struct {
	Mode        string
	Base        string
	Files       []string
	Passed      bool
	FailureMsg  string
	LintSummary string
	Duration    string
}

func renderPRReport(in prReportInput) string {
	var b strings.Builder
	b.WriteString(reportMarker + "\n")
	if in.Mode != "" {
		fmt.Fprintf(&b, "## PR Report — `%s`\n\n", in.Mode)
	} else {
		b.WriteString("## PR Report\n\n")
	}

	if in.Passed {
		fmt.Fprintf(&b, "**Gate:** Passed in %s (`gofmt`, `build`, `vet`, `acentric-lint`, `test -race`)\n", in.Duration)
	} else {
		fmt.Fprintf(&b, "**Gate:** Failed\n> %s\n\n", strings.ReplaceAll(in.FailureMsg, "\n", "\n> "))
	}

	switch in.Mode {
	case "spec":
		b.WriteString("**Review Policy:** Spec change — skim the Spec Changes below (no code review required).\n\n")
	case "refactor", "fix", "chore":
		b.WriteString("**Review Policy:** Zero spec changes — auto-merge eligible once CI is green (no human review required).\n\n")
	default:
		b.WriteString("**Review Policy:** Declare `Mode: refactor | fix | spec | chore` in the PR description.\n\n")
	}

	// 1. Spec diff section
	added, modified, removed := diffSpecClauses(in.Base, in.Files)
	b.WriteString("### Spec Changes\n")
	if len(added) == 0 && len(modified) == 0 && len(removed) == 0 {
		b.WriteString("None — existing spec contracts unchanged.\n\n")
	} else {
		if len(added) > 0 {
			fmt.Fprintf(&b, "- **Added (%d):**\n", len(added))
			for _, c := range added {
				fmt.Fprintf(&b, "  - `[%s]` (%s) %s\n", c.ID, c.File, c.Text)
			}
		}
		if len(modified) > 0 {
			fmt.Fprintf(&b, "- **Modified (%d):**\n", len(modified))
			for _, c := range modified {
				fmt.Fprintf(&b, "  - `[%s]` (%s) %s\n", c.ID, c.File, c.Text)
			}
		}
		if len(removed) > 0 {
			fmt.Fprintf(&b, "- **Removed (%d):**\n", len(removed))
			for _, c := range removed {
				fmt.Fprintf(&b, "  - `[%s]` (%s) %s\n", c.ID, c.File, c.Text)
			}
		}
		b.WriteString("\n")
	}

	// 2. Conformance proofs
	b.WriteString("### Conformance & Static Laws\n")
	if in.LintSummary != "" {
		fmt.Fprintf(&b, "- %s\n", in.LintSummary)
	}
	var confFiles []string
	for _, f := range in.Files {
		if strings.HasPrefix(f, "conformance/") {
			confFiles = append(confFiles, "`"+f+"`")
		}
	}
	if len(confFiles) > 0 {
		fmt.Fprintf(&b, "- **Updated conformance files:** %s\n", strings.Join(confFiles, ", "))
	} else {
		b.WriteString("- **Updated conformance files:** None\n")
	}
	b.WriteString("\n")

	// 3. Architecture blast radius
	layers := countLayers(in.Files)
	b.WriteString("### Architecture Blast Radius\n")
	if len(layers) == 0 {
		b.WriteString("No files changed.\n")
	} else {
		b.WriteString("| Layer | Files Changed |\n| --- | ---: |\n")
		for _, l := range layers {
			fmt.Fprintf(&b, "| `%s` | %d |\n", l.name, l.count)
		}
	}

	return b.String()
}

func diffSpecClauses(base string, changedFiles []string) (added, modified, removed []specClause) {
	baseClauses := map[string]specClause{}
	headClauses := map[string]specClause{}
	baseRef := gitMergeBase(base)

	for _, f := range changedFiles {
		if !strings.HasPrefix(f, "specs/") || !strings.HasSuffix(f, ".md") || f == "specs/README.md" {
			continue
		}
		if raw, err := gitShowFile(baseRef, f); err == nil {
			for _, c := range parseClauses(f, raw) {
				baseClauses[c.ID] = c
			}
		}
		if raw, err := os.ReadFile(f); err == nil {
			for _, c := range parseClauses(f, string(raw)) {
				headClauses[c.ID] = c
			}
		}
	}

	for id, hc := range headClauses {
		bc, existed := baseClauses[id]
		switch {
		case !existed:
			added = append(added, hc)
		case bc.Text != hc.Text:
			modified = append(modified, hc)
		}
	}
	for id, bc := range baseClauses {
		if _, exists := headClauses[id]; !exists {
			removed = append(removed, bc)
		}
	}

	sortClauses := func(s []specClause) {
		sort.Slice(s, func(i, j int) bool { return s[i].ID < s[j].ID })
	}
	sortClauses(added)
	sortClauses(modified)
	sortClauses(removed)
	return added, modified, removed
}

func parseClauses(file, content string) []specClause {
	var out []specClause
	inFence := false
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if m := clauseLineRe.FindStringSubmatch(trimmed); len(m) == 3 {
			out = append(out, specClause{
				ID:   m[1],
				File: file,
				Text: strings.TrimSpace(m[2]),
			})
		}
	}
	return out
}

func gitMergeBase(base string) string {
	if strings.TrimSpace(base) == "" || strings.HasPrefix(base, "-") {
		return base
	}
	var out bytes.Buffer
	cmd := exec.Command("git", "merge-base", base, "HEAD")
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return base
	}
	if sha := strings.TrimSpace(out.String()); sha != "" {
		return sha
	}
	return base
}

func gitShowFile(ref, path string) (string, error) {
	var out bytes.Buffer
	cmd := exec.Command("git", "show", ref+":"+filepath.ToSlash(path))
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return out.String(), nil
}

type layerCount struct {
	name  string
	count int
}

func countLayers(files []string) []layerCount {
	counts := map[string]int{}
	for _, f := range files {
		counts[classifyLayer(f)]++
	}
	out := make([]layerCount, 0, len(counts))
	for k, v := range counts {
		out = append(out, layerCount{name: k, count: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func classifyLayer(f string) string {
	parts := strings.Split(filepath.ToSlash(f), "/")
	if len(parts) == 1 {
		return "root"
	}
	switch parts[0] {
	case "internal":
		if len(parts) >= 4 && parts[1] == "store" {
			return "internal/store/" + parts[2]
		}
		if len(parts) >= 3 {
			return "internal/" + parts[1]
		}
		return "internal"
	case "cmd", "tools", "sdk":
		if len(parts) >= 3 {
			return parts[0] + "/" + parts[1]
		}
		return parts[0]
	default:
		return parts[0]
	}
}
