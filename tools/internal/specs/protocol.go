package specs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// GoField is a field of a struct of internal/protocol as it is on the wire, or of
// internal/provider by its name.
type GoField struct {
	Name     string // its JSON name
	Optional bool   // omitempty, or a field that decodes from nothing
}

// ReadProtocolShapes reads the structs of internal/protocol by name, each with its JSON fields
// (embedded structs' fields among them, `json:"-"` left out), and those of internal/provider,
// the engine's own, as `provider.<Name>`, each field by its name with its first letters small.
func ReadProtocolShapes(root string) (map[string][]GoField, error) {
	out, err := readShapes(filepath.Join(root, "internal", "protocol"), "")
	if err != nil {
		return nil, err
	}
	engine, err := readShapes(filepath.Join(root, "internal", "provider"), "provider.")
	if err != nil {
		return nil, err
	}
	for name, fs := range engine {
		out[name] = fs
	}
	return out, nil
}

// lowerFirst is a Go name with its first letters small: ID is id, CallIDs is callIDs.
func lowerFirst(name string) string {
	r := []rune(name)
	n := 0
	for n < len(r) && r[n] >= 'A' && r[n] <= 'Z' {
		n++
	}
	if n > 1 && n < len(r) {
		n-- // the last capital starts the next word
	}
	return strings.ToLower(string(r[:n])) + string(r[n:])
}

func readShapes(dir, prefix string) (map[string][]GoField, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	structs := map[string]*ast.StructType{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			return nil, err
		}
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, s := range gd.Specs {
				ts := s.(*ast.TypeSpec)
				if st, ok := ts.Type.(*ast.StructType); ok {
					structs[ts.Name.Name] = st
				}
			}
		}
	}
	var fields func(st *ast.StructType, depth int) []GoField
	fields = func(st *ast.StructType, depth int) []GoField {
		var fs []GoField
		for _, f := range st.Fields.List {
			tag := ""
			if f.Tag != nil {
				if raw, err := strconv.Unquote(f.Tag.Value); err == nil {
					tag = reflect.StructTag(raw).Get("json")
				}
			}
			if len(f.Names) == 0 { // embedded
				if id, ok := f.Type.(*ast.Ident); ok && tag == "" && depth < 4 {
					if inner, ok := structs[id.Name]; ok {
						fs = append(fs, fields(inner, depth+1)...)
					}
				}
				continue
			}
			if tag == "-" || !f.Names[0].IsExported() {
				continue
			}
			parts := strings.Split(tag, ",")
			name := parts[0]
			if name == "" {
				name = f.Names[0].Name
				if prefix != "" {
					name = lowerFirst(name)
				}
			}
			opt := false
			for _, p := range parts[1:] {
				if p == "omitempty" || p == "omitzero" {
					opt = true
				}
			}
			fs = append(fs, GoField{Name: name, Optional: opt})
		}
		return fs
	}
	out := map[string][]GoField{}
	for name, st := range structs {
		out[prefix+name] = fields(st, 0)
	}
	return out, nil
}

// Drift is how a shape of the spec differs from the struct of internal/protocol it names.
type Drift struct {
	Found   bool     // there is a struct of that name
	Missing []string // in the code, not in the spec
	Extra   []string // in the spec, not in the code
}

// OK says the spec and the code have the same fields.
func (d Drift) OK() bool { return d.Found && len(d.Missing) == 0 && len(d.Extra) == 0 }

// Compare checks a block's fields against the struct it names.
func Compare(b Block, code map[string][]GoField) Drift {
	gf, ok := code[b.Type]
	if !ok {
		return Drift{}
	}
	d := Drift{Found: true}
	inSpec := map[string]bool{}
	for _, f := range b.Fields {
		inSpec[f.Name] = true
	}
	inCode := map[string]bool{}
	for _, f := range gf {
		inCode[f.Name] = true
		if !inSpec[f.Name] {
			d.Missing = append(d.Missing, f.Name)
		}
	}
	for _, f := range b.Fields {
		if !inCode[f.Name] {
			d.Extra = append(d.Extra, f.Name)
		}
	}
	sort.Strings(d.Missing)
	sort.Strings(d.Extra)
	return d
}
