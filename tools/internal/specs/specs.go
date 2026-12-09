// Package specs reads the specs of specs/<area>/ and the conformance tests of
// conformance/<area>/ that prove them, for the tools that check and show them.
//
// An area is a folder: its README.md names it, says what it is, and lists its pages. A page is
// Markdown of one shape:
//
//	# API                                  the page
//	What it is.
//
//	## Accounts                            a group
//
//	### POST /v1/accounts                  an endpoint
//	What it does.
//
//	Who may: the owner.                    who may call it
//
//	```body CreateAccountRequest           what it takes: field, type, meaning
//	name      string    Unique among accounts
//	default?  boolean   Left out, it is not
//	```                                    (also `path` and `query`)
//
//	```response 201 Account                what it answers: a status and a shape
//	```
//
//	```errors                              status, code, when
//	409  name_taken  Another account has the name
//	```
//
//	#### Nothing is kept unless …          a behaviour of the endpoint
//
//	### A provider's first account …       a behaviour of the group, on a page of behaviours
//
//	```shape Account                       a type (on a page of types)
//	id  string  `acc_…`
//	```
//
// A test proves what it is named after: a `t.Run` named `POST /v1/accounts`, and within it
// `who may`, `201`, `409 name_taken` (or `409 name_taken: <when>`), or a behaviour's title.
// A behaviour of a group is proven by a test of its title anywhere in the area's tests.
package specs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Area is a folder of specs/.
type Area struct {
	Slug  string // providers
	Title string
	Intro string // Markdown
	Pages []PageRef
}

// PageRef is a page an area lists: written, or only named.
type PageRef struct {
	Title string
	Slug  string // api; "" for a page not written yet
}

// Page is one file of an area.
type Page struct {
	Title  string
	Intro  string
	Groups []Group
}

// Group is a `##` part of a page.
type Group struct {
	Title      string
	Intro      string
	Endpoints  []Endpoint
	Behaviours []Behaviour
	Shapes     []Block
}

// Endpoint is one route.
type Endpoint struct {
	Method, Path string
	Summary      string // Markdown
	WhoMay       string // Markdown
	Blocks       []Block
	Behaviours   []Behaviour
}

// Behaviour is one thing that must hold.
type Behaviour struct {
	Title string
	Body  string // Markdown
}

// Block is a fenced block of a kind the specs give meaning to.
type Block struct {
	Kind   string // path, query, body, response, errors, shape
	Status string // a response's
	Type   string // the shape it is, as internal/protocol names it
	Fields []Field
	Errors []ErrorRow
}

// Field is one line of a shape: `name?  type  meaning`.
type Field struct {
	Name     string
	Optional bool
	Type     string
	Meaning  string
}

// ErrorRow is one line of an `errors` block.
type ErrorRow struct{ Status, Code, When string }

var (
	endpointRe   = regexp.MustCompile("^`?(GET|POST|PUT|PATCH|DELETE)\\s+(\\S+?)`?$")
	columnsRe    = regexp.MustCompile(`\s{2,}`)
	linkRe       = regexp.MustCompile(`^\s*-\s+(?:\[([^\]]+)\]\(([a-z0-9-]+)\.md\)|(.+))\s*$`)
	readmeAreaRe = regexp.MustCompile(`\]\(\./([a-z0-9-]+)(?:\.md|/README\.md|/)\)`)
	blockKinds   = map[string]bool{"path": true, "query": true, "body": true, "request": true, "response": true, "errors": true, "shape": true}
)

// AreaNames lists every area specs/README.md names, in its order, by slug: a link to
// `./<area>.md`, `./<area>/` or `./<area>/README.md`.
func AreaNames(root string) []string {
	raw, _ := os.ReadFile(filepath.Join(root, "specs", "README.md"))
	var out []string
	seen := map[string]bool{}
	for _, m := range readmeAreaRe.FindAllStringSubmatch(string(raw), -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// ReadArea reads an area's README, or says there is none yet.
func ReadArea(root, slug string) (Area, bool) {
	raw, err := os.ReadFile(filepath.Join(root, "specs", slug, "README.md"))
	if err != nil {
		return Area{Slug: slug}, false
	}
	a := Area{Slug: slug}
	var intro []string
	for _, line := range strings.Split(string(raw), "\n") {
		switch {
		case strings.HasPrefix(line, "# ") && a.Title == "":
			a.Title = strings.TrimSpace(line[2:])
		case linkRe.MatchString(line):
			m := linkRe.FindStringSubmatch(line)
			if m[2] != "" {
				a.Pages = append(a.Pages, PageRef{Title: m[1], Slug: m[2]})
			} else {
				a.Pages = append(a.Pages, PageRef{Title: strings.TrimSpace(m[3])})
			}
		default:
			intro = append(intro, line)
		}
	}
	a.Intro = strings.TrimSpace(strings.Join(intro, "\n"))
	return a, true
}

// ReadPage reads one page of an area.
func ReadPage(root, area, slug string) (Page, error) {
	raw, err := os.ReadFile(filepath.Join(root, "specs", area, slug+".md"))
	if err != nil {
		return Page{}, err
	}
	return ParsePage(string(raw)), nil
}

// ParsePage reads a page's Markdown.
func ParsePage(content string) Page {
	var (
		pg    Page
		intro []string
		group *Group
		gText []string
		ep    *Endpoint
		eText []string
		bh    *Behaviour // a behaviour being read, of the endpoint or the group
		bhOfE bool
	)
	endBehaviour := func() {
		if bh == nil {
			return
		}
		bh.Body = strings.TrimSpace(bh.Body)
		if bhOfE && ep != nil {
			ep.Behaviours = append(ep.Behaviours, *bh)
		} else if group != nil {
			group.Behaviours = append(group.Behaviours, *bh)
		}
		bh = nil
	}
	endEndpoint := func() {
		endBehaviour()
		if ep == nil {
			return
		}
		var sum []string
		for _, l := range eText {
			if t := strings.TrimSpace(l); strings.HasPrefix(t, "Who may:") {
				ep.WhoMay = strings.TrimSpace(strings.TrimPrefix(t, "Who may:"))
				continue
			}
			sum = append(sum, l)
		}
		ep.Summary = strings.TrimSpace(strings.Join(sum, "\n"))
		group.Endpoints = append(group.Endpoints, *ep)
		ep, eText = nil, nil
	}
	endGroup := func() {
		endEndpoint()
		if group == nil {
			return
		}
		group.Intro = strings.TrimSpace(strings.Join(gText, "\n"))
		pg.Groups = append(pg.Groups, *group)
		group, gText = nil, nil
	}
	ensureGroup := func() {
		if group == nil {
			group = &Group{}
		}
	}
	text := func(lines ...string) {
		switch {
		case bh != nil:
			bh.Body += "\n" + strings.Join(lines, "\n")
		case ep != nil:
			eText = append(eText, lines...)
		case group != nil:
			gText = append(gText, lines...)
		default:
			intro = append(intro, lines...)
		}
	}

	lines := strings.Split(content, "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			info := strings.Fields(strings.TrimPrefix(trimmed, "```"))
			j := i + 1
			for j < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[j]), "```") {
				j++
			}
			body := lines[i+1 : min(j, len(lines))]
			if len(info) > 0 && blockKinds[info[0]] && bh == nil {
				b := parseBlock(info, body)
				if ep != nil {
					ep.Blocks = append(ep.Blocks, b)
				} else {
					ensureGroup()
					group.Shapes = append(group.Shapes, b)
				}
			} else {
				text(lines[i:min(j+1, len(lines))]...)
			}
			i = j
			continue
		}
		switch {
		case strings.HasPrefix(line, "# ") && pg.Title == "":
			pg.Title = strings.TrimSpace(line[2:])
			continue
		case strings.HasPrefix(line, "## "):
			endGroup()
			group = &Group{Title: strings.TrimSpace(line[3:])}
			continue
		case strings.HasPrefix(line, "### "):
			endEndpoint()
			ensureGroup()
			title := strings.TrimSpace(line[4:])
			if m := endpointRe.FindStringSubmatch(title); m != nil {
				ep = &Endpoint{Method: m[1], Path: m[2]}
			} else {
				bh, bhOfE = &Behaviour{Title: title}, false
			}
			continue
		case strings.HasPrefix(line, "#### "):
			endBehaviour()
			ensureGroup()
			bh, bhOfE = &Behaviour{Title: strings.TrimSpace(line[5:])}, ep != nil
			continue
		}
		text(line)
	}
	endGroup()
	pg.Intro = strings.TrimSpace(strings.Join(intro, "\n"))
	return pg
}

func parseBlock(info, body []string) Block {
	b := Block{Kind: info[0]}
	if b.Kind == "request" {
		b.Kind = "body"
	}
	rest := info[1:]
	if b.Kind == "response" && len(rest) > 0 {
		b.Status, rest = rest[0], rest[1:]
	}
	if len(rest) > 0 {
		b.Type = rest[0]
	}
	for _, l := range body {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "//") {
			continue
		}
		cols := columnsRe.Split(t, 3)
		at := func(i int) string {
			if i < len(cols) {
				return cols[i]
			}
			return ""
		}
		if b.Kind == "errors" {
			b.Errors = append(b.Errors, ErrorRow{Status: at(0), Code: at(1), When: at(2)})
			continue
		}
		f := Field{Name: at(0), Type: at(1), Meaning: at(2)}
		if strings.HasSuffix(f.Name, "?") {
			f.Name, f.Optional = strings.TrimSuffix(f.Name, "?"), true
		}
		b.Fields = append(b.Fields, f)
	}
	return b
}

// Shapes lists the shapes of pages by their type.
func Shapes(pages ...Page) map[string]Block {
	out := map[string]Block{}
	for _, p := range pages {
		for _, g := range p.Groups {
			for _, b := range g.Shapes {
				if b.Kind == "shape" && b.Type != "" {
					out[b.Type] = b
				}
			}
		}
	}
	return out
}

// Plain is a title as a test names it: without Markdown's backticks.
func Plain(s string) string {
	return strings.TrimSuffix(strings.TrimSpace(strings.ReplaceAll(s, "`", "")), ".")
}

// TestNode is a test, or a `t.Run` in one, by name.
type TestNode struct {
	Name     string
	File     string
	Line     int
	Children []*TestNode
}

// ReadTests reads the tests of conformance/<area>/: each test function with its subtests.
func ReadTests(root, area string) ([]*TestNode, error) {
	dir := filepath.Join(root, "conformance", area)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	var out []*TestNode
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			return nil, err
		}
		rel := "conformance/" + area + "/" + e.Name()
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			node := &TestNode{Name: fn.Name.Name, File: rel, Line: fset.Position(fn.Pos()).Line}
			collectRuns(fset, rel, fn.Body, node)
			out = append(out, node)
		}
	}
	return out, nil
}

func collectRuns(fset *token.FileSet, file string, n ast.Node, parent *TestNode) {
	ast.Inspect(n, func(x ast.Node) bool {
		call, ok := x.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Run" || len(call.Args) != 2 {
			return true
		}
		body, ok := call.Args[1].(*ast.FuncLit)
		if !ok {
			return true
		}
		name := "…"
		if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if s, err := strconv.Unquote(lit.Value); err == nil {
				name = s
			}
		}
		child := &TestNode{Name: name, File: file, Line: fset.Position(call.Pos()).Line}
		parent.Children = append(parent.Children, child)
		collectRuns(fset, file, body.Body, child)
		return false
	})
}

// Walk visits every node of the trees, with its parent (nil at the top).
func Walk(nodes []*TestNode, fn func(n, parent *TestNode)) {
	var visit func(n, parent *TestNode)
	visit = func(n, parent *TestNode) {
		fn(n, parent)
		for _, c := range n.Children {
			visit(c, n)
		}
	}
	for _, n := range nodes {
		visit(n, nil)
	}
}

// Same says a test's name is a title's.
func Same(test, title string) bool { return strings.EqualFold(Plain(test), Plain(title)) }
