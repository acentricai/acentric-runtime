// Command providers writes each provider's values, as its adapter describes it, into its page
// of specs/providers/, and each sandbox provider's into its page of specs/machines/, between
// `<!-- values -->` and `<!-- /values -->`. The pages are never behind the code: a test fails
// while one is.
//
//	go run ./tools/providers
package main

import (
	"bytes"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/machines/sandbox"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers/anthropic"
	"github.com/acentricai/acentric-runtime/internal/providers/antigravity"
	"github.com/acentricai/acentric-runtime/internal/providers/chatgpt"
	"github.com/acentricai/acentric-runtime/internal/providers/claude"
	"github.com/acentricai/acentric-runtime/internal/providers/fireworks"
	"github.com/acentricai/acentric-runtime/internal/providers/openai"
)

// Providers are every provider, as its adapter describes it.
func Providers() []protocol.Provider {
	return []protocol.Provider{
		anthropic.Description(),
		openai.Description(),
		chatgpt.Description(),
		fireworks.Description(),
		claude.Description(),
		antigravity.Description(),
	}
}

// SandboxProviders are every sandbox provider, as its adapter describes it.
func SandboxProviders() []protocol.SandboxProvider {
	return []protocol.SandboxProvider{sandbox.BoatDescription()}
}

// A page is a page of the specs and the values it is to have.
type pageValues struct {
	path   string
	values string
}

// Pages are every page that has values, with them.
func Pages(root string) []pageValues {
	var out []pageValues
	for _, p := range Providers() {
		out = append(out, pageValues{Page(root, p), Values(p)})
	}
	for _, p := range SandboxProviders() {
		out = append(out, pageValues{SandboxPage(root, p), SandboxValues(p)})
	}
	return out
}

func main() {
	root := flag.String("root", ".", "the repository's root")
	flag.Parse()
	for _, pv := range Pages(*root) {
		page, err := os.ReadFile(pv.path)
		if err != nil {
			log.Fatal(err)
		}
		updated, err := WithValues(page, pv.values)
		if err != nil {
			log.Fatalf("%s: %v", pv.path, err)
		}
		if !bytes.Equal(page, updated) {
			if err := os.WriteFile(pv.path, updated, 0o644); err != nil {
				log.Fatal(err)
			}
			fmt.Println("wrote", pv.path)
		}
	}
}

// Page is the provider's page of the specs.
func Page(root string, p protocol.Provider) string {
	return filepath.Join(root, "specs", "providers", p.ID+".md")
}

var valuesRe = regexp.MustCompile(`(?s)<!-- values -->\n.*?<!-- /values -->`)

// SandboxPage is the sandbox provider's page of the specs.
func SandboxPage(root string, p protocol.SandboxProvider) string {
	return filepath.Join(root, "specs", "machines", p.ID+".md")
}

// WithValues is a page with its values written in.
func WithValues(page []byte, values string) ([]byte, error) {
	if !valuesRe.Match(page) {
		return nil, fmt.Errorf("no <!-- values --> … <!-- /values --> on the page")
	}
	block := "<!-- values -->\n" + values + "<!-- /values -->"
	return valuesRe.ReplaceAllLiteral(page, []byte(block)), nil
}

// Values is the Markdown of a provider's values: the provider's, its models', their reasoning,
// and their prices.
func Values(p protocol.Provider) string {
	var b strings.Builder
	table(&b, []string{"Provider", "Value"}, [][]string{
		{"`id`", code(p.ID)},
		{"`auth`", auth(p.Auth)},
		{"`plan`", yes(p.Plan)},
		{"`webSearch`", yes(p.WebSearch)},
		{"`format`", code(string(p.Format))},
		{"`renewBefore`", duration(time.Duration(p.RenewBefore) * time.Millisecond)},
		{"`signedOutOnAuthFailure`", yes(p.SignedOutOnAuthFailure)},
		{"`compaction.mode`", code(string(p.Compaction.Mode))},
		{"`compaction.readable`", yes(p.Compaction.Readable)},
		{"`compaction.keptAtTurnChange`", yes(p.Compaction.KeptAtTurnChange)},
		{"`cache.marked`", yes(p.Cache.Marked)},
		{"`cache.chosen`", yes(p.Cache.Chosen)},
	})

	var models, reasoning, prices [][]string
	for _, m := range p.Models {
		maxOutput := "not said"
		if m.MaxOutput > 0 {
			maxOutput = number(m.MaxOutput)
		}
		models = append(models, []string{code(m.ID), m.Name, number(m.ContextWindow), number(m.InputLimit()), maxOutput, kinds(m.Input), levels(m.Levels)})
		r := m.Reasoning
		reads := "any"
		if r.ReadableFrom != nil {
			reads = codes(r.ReadableFrom)
		}
		bound := "nothing"
		if len(r.BoundTo) > 0 {
			bound = strings.Join(stringsOf(r.BoundTo), ", ")
		}
		mismatch := "—"
		if r.OnMismatch != "" {
			mismatch = string(r.OnMismatch)
		}
		reasoning = append(reasoning, []string{code(m.ID), yes(r.Kept), bound, mismatch, reads, yes(r.LevelInPlace), yes(r.ToolsInPlace)})
		prices = append(prices, priceRows(m)...)
	}
	b.WriteString("\n")
	table(&b, []string{"Model", "Name", "`contextWindow`", "Reads", "`maxOutput`", "`input`", "`levels`: low, medium, high, xhigh, max"}, models)
	b.WriteString("\n")
	table(&b, []string{"Model", "`kept`", "`boundTo`", "`onMismatch`", "`readableFrom`", "`levelInPlace`", "`toolsInPlace`"}, reasoning)
	b.WriteString("\n")
	for _, m := range p.Models {
		if m.Reasoning.Persistent {
			fmt.Fprintf(&b, "%s supports `reasoning.persistent`.\n\n", code(m.ID))
		}
	}
	table(&b, []string{"Model", "Prompt", "`input`", "`output`", "`cacheRead`", "`cacheWrites`"}, prices)
	multipliers := map[string][]string{}
	var order []string
	for _, m := range p.Models {
		if m.Price == nil || len(m.Price.Multipliers) == 0 {
			continue
		}
		key := multiplierText(m.Price.Multipliers)
		if _, ok := multipliers[key]; !ok {
			order = append(order, key)
		}
		multipliers[key] = append(multipliers[key], code(m.ID))
	}
	if len(order) > 0 {
		var rows [][]string
		for _, key := range order {
			rows = append(rows, []string{strings.Join(multipliers[key], ", "), key})
		}
		b.WriteString("\n")
		table(&b, []string{"Models", "`multipliers`"}, rows)
	}
	return b.String()
}

// priceRows are a model's prices: its base prices, and each dearer one for a long prompt.
func priceRows(m protocol.ProviderModel) [][]string {
	if m.Price == nil {
		return [][]string{{code(m.ID), "any", "not known", "", "", ""}}
	}
	row := func(prompt string, p protocol.Prices) []string {
		read := "—"
		if p.CacheRead != nil {
			read = usd(*p.CacheRead)
		}
		writes := "—"
		if len(p.CacheWrites) > 0 {
			var ws []string
			for _, w := range p.CacheWrites {
				ws = append(ws, fmt.Sprintf("`%s` %s", w.Retention, usd(w.Price)))
			}
			writes = strings.Join(ws, ", ")
		}
		return []string{code(m.ID), prompt, usd(p.Input), usd(p.Output), read, writes}
	}
	rows := [][]string{row("any", m.Price.Prices)}
	if len(m.Price.LongContext) > 0 {
		rows[0][1] = "up to " + number(m.Price.LongContext[0].Over)
		for i, lc := range m.Price.LongContext {
			prompt := "over " + number(lc.Over)
			if i+1 < len(m.Price.LongContext) {
				prompt += ", up to " + number(m.Price.LongContext[i+1].Over)
			}
			rows = append(rows, row(prompt, lc.Prices))
		}
	}
	return rows
}

func multiplierText(ms []protocol.PriceMultiplier) string {
	var parts []string
	for _, m := range ms {
		s := fmt.Sprintf("`%s` `%s` %s×", m.Field, m.Value, strconv.FormatFloat(m.Times, 'f', -1, 64))
		if m.From != 0 {
			s += " from " + time.UnixMilli(m.From).UTC().Format("2006-01-02 15:04 UTC")
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

func table(b *strings.Builder, head []string, rows [][]string) {
	b.WriteString("| " + strings.Join(head, " | ") + " |\n")
	b.WriteString("|" + strings.Repeat(" --- |", len(head)) + "\n")
	for _, r := range rows {
		b.WriteString("| " + strings.Join(r, " | ") + " |\n")
	}
}

func auth(a protocol.ProviderAuth) string {
	s := code(string(a.Type))
	if a.Flow != "" {
		s += ", " + code(string(a.Flow))
	}
	if a.CustomBaseURL {
		s += ", `customBaseUrl`"
	}
	return s
}

func levels(l protocol.LevelMap) string {
	var out []string
	for _, r := range []protocol.Reasoning{protocol.ReasoningLow, protocol.ReasoningMedium, protocol.ReasoningHigh, protocol.ReasoningXHigh, protocol.ReasoningMax} {
		v := l[r]
		if v == "" {
			v = "—"
		}
		out = append(out, v)
	}
	return strings.Join(out, ", ")
}

func kinds(in []protocol.InputKind) string { return strings.Join(stringsOf(in), ", ") }

func stringsOf[T ~string](xs []T) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = string(x)
	}
	return out
}

func codes(xs []string) string {
	out := slices.Clone(xs)
	for i, x := range out {
		out[i] = code(x)
	}
	return strings.Join(out, ", ")
}

func code(s string) string {
	if s == "" {
		return "—"
	}
	return "`" + s + "`"
}

func yes(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func duration(d time.Duration) string {
	if d == 0 {
		return "—"
	}
	return d.String()
}

func usd(v float64) string { return "$" + strconv.FormatFloat(v, 'f', -1, 64) }

// number is a whole number with its thousands marked: 1,050,000.
func number(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// SandboxValues is the Markdown of a sandbox provider's values: its own, and its sizes.
func SandboxValues(p protocol.SandboxProvider) string {
	var b strings.Builder
	table(&b, []string{"Field", "Value"}, [][]string{
		{"`id`", code(p.ID)},
		{"`name`", p.Name},
		{"`idle`", code(string(p.Idle))},
		{"`defaultSize`", code(p.DefaultSize)},
	})
	b.WriteString("\n")
	rows := make([][]string, 0, len(p.Sizes))
	for _, size := range p.Sizes {
		disk := "not said"
		if size.DiskGB > 0 {
			disk = strconv.Itoa(size.DiskGB) + " GB"
		}
		rows = append(rows, []string{code(size.ID), size.Name, strconv.Itoa(size.VCPU), strconv.Itoa(size.MemoryGB) + " GB", disk})
	}
	table(&b, []string{"Size", "Name", "vCPU", "Memory", "Disk"}, rows)
	return b.String()
}
