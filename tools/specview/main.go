// Command specview serves the specs of specs/<area>/: each area's pages, its endpoints with who
// may call them and what they take, answer and refuse, its behaviours, and its types checked
// against internal/protocol, each part marked by whether a test of conformance/<area>/ proves
// it. Every page is read from the files as it is asked for, so it is never behind them.
//
//	go run ./tools/specview            # http://127.0.0.1:4555
//	go run ./tools/specview -addr :8080
package main

import (
	"bytes"
	"embed"
	"flag"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"regexp"
	"strings"

	"github.com/acentricai/acentric-runtime/tools/internal/specs"
)

//go:embed assets
var assets embed.FS

func main() {
	addr := flag.String("addr", "127.0.0.1:4555", "where to listen")
	root := flag.String("root", ".", "the repository's root")
	flag.Parse()

	static, _ := fs.Sub(assets, "assets")
	mux := http.NewServeMux()
	files := http.StripPrefix("/assets/", http.FileServerFS(static))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		for _, slug := range specs.AreaNames(*root) {
			if a, ok := specs.ReadArea(*root, slug); ok {
				if p := firstPage(a); p != "" {
					http.Redirect(w, r, "/"+slug+"/"+p, http.StatusFound)
					return
				}
			}
		}
		http.Error(w, "no spec is written yet", http.StatusNotFound)
	})
	mux.HandleFunc("GET /{area}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := specs.ReadArea(*root, r.PathValue("area"))
		if !ok || firstPage(a) == "" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/"+a.Slug+"/"+firstPage(a), http.StatusFound)
	})
	mux.HandleFunc("GET /{area}/{page}", func(w http.ResponseWriter, r *http.Request) {
		page, err := render(*root, r.PathValue("area"), r.PathValue("page"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("content-type", "text/html; charset=utf-8")
		w.Header().Set("cache-control", "no-store")
		_, _ = w.Write(page)
	})
	log.Printf("specs at http://%s", *addr)
	// The assets are kept off the mux, whose /{area}/{page} would otherwise also claim them.
	log.Fatal(http.ListenAndServe(*addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			files.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})))
}

func firstPage(a specs.Area) string {
	for _, p := range a.Pages {
		if p.Slug != "" {
			return p.Slug
		}
	}
	return ""
}

type navArea struct {
	Slug, Title string
	Written     bool
	Active      bool
	Pages       []navPage
}

type navPage struct {
	Slug, Title string
	Active      bool
}

type tocGroup struct {
	Anchor, Title string
	Links         []tocLink
}

type tocLink struct{ Anchor, Method, Text string }

// proof is whether a test proves a part, and which.
type proof struct {
	Tested bool
	Test   string
	Where  string
}

type vField struct {
	Name     string
	Optional bool
	Type     template.HTML
	Meaning  template.HTML
}

type vDrift struct {
	Checked, OK    bool
	Type           string
	Missing, Extra []string
}

type vBlock struct {
	Kind, Label, Status, Type string
	Fields                    []vField
	Shared                    bool
	Drift                     vDrift
	Proof                     proof
}

type vError struct {
	Status, Code string
	When         template.HTML
	Proof        proof
}

type vBehaviour struct {
	Anchor string
	Title  template.HTML
	Body   template.HTML
	Proof  proof
}

type vEndpoint struct {
	Anchor, Method, Path string
	Summary, WhoMay      template.HTML
	WhoMayProof          proof
	Takes                []vBlock
	Answers              []vBlock
	Errors               []vError
	Behaviours           []vBehaviour
	Orphans              []proof
}

type vShape struct {
	Anchor, Type string
	Fields       []vField
	Drift        vDrift
	UsedBy       []tocLink
}

type vGroup struct {
	Anchor, Title string
	Intro         template.HTML
	Endpoints     []vEndpoint
	Behaviours    []vBehaviour
	Shapes        []vShape
}

type vPage struct {
	Areas     []navArea
	Area      string
	AreaTitle string
	Title     string
	Intro     template.HTML
	Groups    []vGroup
	TOC       []tocGroup
	Orphans   []proof
	Untested  int
	Drifted   int
	Checked   bool
}

func render(root, areaSlug, pageSlug string) ([]byte, error) {
	area, ok := specs.ReadArea(root, areaSlug)
	if !ok {
		return nil, fmt.Errorf("there is no area %q", areaSlug)
	}
	written := false
	for _, p := range area.Pages {
		written = written || (p.Slug != "" && p.Slug == pageSlug)
	}
	if !written {
		return nil, fmt.Errorf("there is no page %q of %q", pageSlug, areaSlug)
	}
	page, err := specs.ReadPage(root, areaSlug, pageSlug)
	if err != nil {
		return nil, err
	}
	var all []specs.Page
	for _, p := range area.Pages {
		if p.Slug == pageSlug {
			all = append(all, page)
		} else if p.Slug != "" {
			if other, err := specs.ReadPage(root, areaSlug, p.Slug); err == nil {
				all = append(all, other)
			}
		}
	}
	shapes := specs.Shapes(all...)
	code, err := specs.ReadProtocolShapes(root)
	if err != nil {
		return nil, err
	}
	tests, err := specs.ReadTests(root, areaSlug)
	if err != nil {
		return nil, err
	}

	v := vPage{Area: areaSlug, AreaTitle: area.Title, Title: page.Title, Intro: markdown(page.Intro, areaSlug)}
	for _, slug := range specs.AreaNames(root) {
		a, ok := specs.ReadArea(root, slug)
		n := navArea{Slug: slug, Title: label(slug), Written: ok && firstPage(a) != "", Active: slug == areaSlug}
		if ok && a.Title != "" {
			n.Title = a.Title
		}
		if n.Active {
			for _, p := range a.Pages {
				n.Pages = append(n.Pages, navPage{Slug: p.Slug, Title: p.Title, Active: p.Slug == pageSlug})
			}
		}
		v.Areas = append(v.Areas, n)
	}

	matched := map[*specs.TestNode]bool{}
	find := func(under []*specs.TestNode, ok func(name string) bool) proof {
		var found proof
		specs.Walk(under, func(n, _ *specs.TestNode) {
			if !found.Tested && ok(n.Name) {
				matched[n] = true
				found = proof{Tested: true, Test: n.Name, Where: fmt.Sprintf("%s:%d", n.File, n.Line)}
			}
		})
		if !found.Tested {
			v.Untested++
		}
		return found
	}
	fields := func(fs []specs.Field) []vField {
		var out []vField
		for _, f := range fs {
			out = append(out, vField{Name: f.Name, Optional: f.Optional, Type: typeHTML(f.Type, shapes, areaSlug), Meaning: template.HTML(inline(f.Meaning, areaSlug))})
		}
		return out
	}
	drift := func(b specs.Block) vDrift {
		if b.Type == "" || len(b.Fields) == 0 {
			return vDrift{}
		}
		d := specs.Compare(b, code)
		if d.Found {
			v.Checked = true
			if !d.OK() {
				v.Drifted++
			}
		}
		return vDrift{Checked: d.Found, OK: d.OK(), Type: b.Type, Missing: d.Missing, Extra: d.Extra}
	}
	usedBy := map[string][]tocLink{}
	for _, p := range all {
		for _, g := range p.Groups {
			for _, e := range g.Endpoints {
				for _, b := range e.Blocks {
					if b.Type != "" && (b.Kind == "body" || b.Kind == "response") {
						usedBy[b.Type] = append(usedBy[b.Type], tocLink{Anchor: anchor(e.Method + " " + e.Path), Method: e.Method, Text: e.Path})
					}
				}
			}
		}
	}

	for _, g := range page.Groups {
		vg := vGroup{Anchor: anchor(g.Title), Title: g.Title, Intro: markdown(g.Intro, areaSlug)}
		tg := tocGroup{Anchor: vg.Anchor, Title: g.Title}
		for _, e := range g.Endpoints {
			name := e.Method + " " + e.Path
			ve := vEndpoint{Anchor: anchor(name), Method: e.Method, Path: e.Path, Summary: markdown(e.Summary, areaSlug), WhoMay: template.HTML(inline(e.WhoMay, areaSlug))}
			var mine []*specs.TestNode
			specs.Walk(tests, func(n, _ *specs.TestNode) {
				if specs.Same(n.Name, name) {
					matched[n] = true
					mine = append(mine, n.Children...)
				}
			})
			if e.WhoMay != "" {
				ve.WhoMayProof = find(mine, func(n string) bool { return specs.Same(n, "who may") })
			}
			for _, b := range e.Blocks {
				vb := vBlock{Kind: b.Kind, Status: b.Status, Type: b.Type, Fields: fields(b.Fields), Drift: drift(b)}
				if len(b.Fields) == 0 && b.Type != "" {
					if s, ok := shapes[b.Type]; ok {
						vb.Fields, vb.Shared = fields(s.Fields), true
					}
				}
				switch b.Kind {
				case "path", "query", "body":
					vb.Label = map[string]string{"path": "Path", "query": "Query", "body": "Body"}[b.Kind]
					ve.Takes = append(ve.Takes, vb)
				case "response":
					status := b.Status
					vb.Proof = find(mine, func(n string) bool { return n == status || strings.HasPrefix(n, status+" ") })
					ve.Answers = append(ve.Answers, vb)
				case "errors":
					for _, row := range b.Errors {
						short := row.Status + " " + row.Code
						long := short + ": " + row.When
						ve.Errors = append(ve.Errors, vError{
							Status: row.Status, Code: row.Code, When: template.HTML(inline(row.When, areaSlug)),
							Proof: find(mine, func(n string) bool { return specs.Same(n, long) || specs.Same(n, short) }),
						})
					}
				}
			}
			for _, bh := range e.Behaviours {
				title := bh.Title
				ve.Behaviours = append(ve.Behaviours, vBehaviour{
					Anchor: anchor(title), Title: template.HTML(inline(title, areaSlug)), Body: markdown(bh.Body, areaSlug),
					Proof: find(mine, func(n string) bool { return specs.Same(n, title) }),
				})
			}
			for _, n := range mine {
				if !matched[n] {
					ve.Orphans = append(ve.Orphans, proof{Test: n.Name, Where: fmt.Sprintf("%s:%d", n.File, n.Line)})
				}
			}
			vg.Endpoints = append(vg.Endpoints, ve)
			tg.Links = append(tg.Links, tocLink{Anchor: ve.Anchor, Method: e.Method, Text: e.Path})
		}
		for _, bh := range g.Behaviours {
			title := bh.Title
			vb := vBehaviour{
				Anchor: anchor(title), Title: template.HTML(inline(title, areaSlug)), Body: markdown(bh.Body, areaSlug),
				Proof: find(tests, func(n string) bool { return specs.Same(n, title) }),
			}
			vg.Behaviours = append(vg.Behaviours, vb)
			tg.Links = append(tg.Links, tocLink{Anchor: vb.Anchor, Text: specs.Plain(title)})
		}
		for _, b := range g.Shapes {
			vg.Shapes = append(vg.Shapes, vShape{Anchor: anchor(b.Type), Type: b.Type, Fields: fields(b.Fields), Drift: drift(b), UsedBy: usedBy[b.Type]})
			tg.Links = append(tg.Links, tocLink{Anchor: anchor(b.Type), Text: b.Type})
		}
		v.Groups = append(v.Groups, vg)
		if len(tg.Links) > 0 || len(g.Shapes) > 0 {
			v.TOC = append(v.TOC, tg)
		}
	}
	// On a page of behaviours: the area's tests, one under a test function, that match nothing.
	behaviours := false
	for _, g := range page.Groups {
		behaviours = behaviours || len(g.Behaviours) > 0
	}
	if behaviours {
		// A test of a behaviour of another page of the area, or a second test of one, is of
		// something.
		titled := func(name string) bool {
			for _, p := range all {
				for _, g := range p.Groups {
					for _, bh := range g.Behaviours {
						if specs.Same(name, bh.Title) {
							return true
						}
					}
				}
			}
			return false
		}
		for _, t := range tests {
			for _, c := range t.Children {
				if !matched[c] && !endpointNameRe.MatchString(c.Name) && !titled(c.Name) {
					v.Orphans = append(v.Orphans, proof{Test: t.Name + "/" + c.Name, Where: fmt.Sprintf("%s:%d", c.File, c.Line)})
				}
			}
		}
	}

	var buf bytes.Buffer
	if err := pageTemplate.Execute(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var (
	endpointNameRe = regexp.MustCompile(`^(GET|POST|PUT|PATCH|DELETE) /`)
	identRe        = regexp.MustCompile(`[A-Z][A-Za-z]+`)
	nonWord        = regexp.MustCompile(`[^a-z0-9]+`)
)

// typeHTML renders a field's type, each type of the area in it a link to it.
func typeHTML(t string, shapes map[string]specs.Block, area string) template.HTML {
	esc := template.HTMLEscapeString(t)
	return template.HTML(identRe.ReplaceAllStringFunc(esc, func(m string) string {
		if _, ok := shapes[m]; ok {
			return fmt.Sprintf(`<a href="/%s/types#%s">%s</a>`, area, anchor(m), m)
		}
		return m
	}))
}

func anchor(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(strings.ToLower(s), "'", ""), "`", "")
	return strings.Trim(nonWord.ReplaceAllString(s, "-"), "-")
}

// label names an area not written yet by its slug: agent-sdk is "Agent SDK".
func label(slug string) string {
	words := strings.Split(slug, "-")
	for i, w := range words {
		switch {
		case w == "sdk" || w == "api":
			words[i] = strings.ToUpper(w)
		case i == 0:
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

var pageTemplate = template.Must(template.New("page").Funcs(template.FuncMap{
	"lower": strings.ToLower,
}).Parse(pageHTML))
