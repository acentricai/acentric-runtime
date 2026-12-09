// Command providers writes each provider's values, as its adapter describes it, into its page
// of specs/providers/, between `<!-- values -->` and `<!-- /values -->`. The pages are never
// behind the code: a test fails while one is.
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

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider"
	"github.com/acentricai/acentric-runtime/internal/provider/anthropic"
	"github.com/acentricai/acentric-runtime/internal/provider/chatgpt"
	"github.com/acentricai/acentric-runtime/internal/provider/claude"
	"github.com/acentricai/acentric-runtime/internal/provider/fireworks"
	"github.com/acentricai/acentric-runtime/internal/provider/openai"
)

// Providers are every provider, as its adapter describes it.
func Providers() []provider.Provider {
	return []provider.Provider{
		anthropic.Description(),
		openai.Description(),
		chatgpt.Description(),
		fireworks.Description(),
		claude.Description(),
	}
}

func main() {
	root := flag.String("root", ".", "the repository's root")
	flag.Parse()
	for _, p := range Providers() {
		path := Page(*root, p)
		page, err := os.ReadFile(path)
		if err != nil {
			log.Fatal(err)
		}
		updated, err := WithValues(page, p)
		if err != nil {
			log.Fatalf("%s: %v", path, err)
		}
		if !bytes.Equal(page, updated) {
			if err := os.WriteFile(path, updated, 0o644); err != nil {
				log.Fatal(err)
			}
			fmt.Println("wrote", path)
		}
	}
}

// Page is the provider's page of the specs.
func Page(root string, p provider.Provider) string {
	return filepath.Join(root, "specs", "providers", p.ID+".md")
}

var valuesRe = regexp.MustCompile(`(?s)<!-- values -->\n.*?<!-- /values -->`)

// WithValues is a page with its values written as the provider's description has them.
func WithValues(page []byte, p provider.Provider) ([]byte, error) {
	if !valuesRe.Match(page) {
		return nil, fmt.Errorf("no <!-- values --> … <!-- /values --> on the page")
	}
	block := "<!-- values -->\n" + Values(p) + "<!-- /values -->"
	return valuesRe.ReplaceAllLiteral(page, []byte(block)), nil
}

// Values is the Markdown of a provider's values: the provider's, its models', their reasoning,
// and their prices.
func Values(p provider.Provider) string {
	var b strings.Builder
	callIDs := p.CallIDs
	if callIDs == nil {
		callIDs = provider.AnyCallID
	}
	table(&b, []string{"Provider", "Value"}, [][]string{
		{"`id`", code(p.ID)},
		{"`auth`", auth(p.Auth)},
		{"`plan`", yes(p.Plan)},
		{"`webSearch`", yes(p.WebSearch)},
		{"`format`", code(p.Format)},
		{"`callIDs`", code(callIDs.String())},
		{"`needsSQLite`", yes(p.NeedsSQLite)},
		{"`renewBefore`", duration(p.RenewBefore)},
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
func priceRows(m provider.Model) [][]string {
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

func levels(l provider.LevelMap) string {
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
