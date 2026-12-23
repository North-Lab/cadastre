package wire_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const library = "codeberg.org/miekg/dns"

func isLibrary(importPath string) bool {
	return importPath == library || strings.HasPrefix(importPath, library+"/")
}

// The test reads the files itself, instead of asking the go command, so that
// Go's test cache notices when they change.
func TestOnlyThisPackageImportsTheDNSLibrary(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	allowed := filepath.Join(root, "internal", "wire")
	found := false
	err := filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && file != root && strings.HasPrefix(entry.Name(), ".") {
			return filepath.SkipDir
		}
		if entry.IsDir() || filepath.Ext(file) != ".go" {
			return nil
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range parsed.Imports {
			imported, _ := strconv.Unquote(spec.Path.Value)
			if !isLibrary(imported) {
				continue
			}
			if found = true; filepath.Dir(file) != allowed {
				t.Errorf("%s imports %s; use internal/wire instead (ADR 0001)", file, imported)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Error("nothing imports the library, so this test checks nothing")
	}
}

func TestNoLibraryTypeIsExported(t *testing.T) {
	t.Parallel()
	files := token.NewFileSet()
	packages, err := parser.ParseDir(files, ".", func(file fs.FileInfo) bool { return !strings.HasSuffix(file.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range packages["wire"].Files {
		for _, use := range exportedUses(file) {
			t.Errorf("%s: an exported declaration uses a type of %s (ADR 0001)", files.Position(use), library)
		}
	}
}

func TestExportedUsesAreFound(t *testing.T) {
	t.Parallel()
	const header = `package p
import ("codeberg.org/miekg/dns"; data "codeberg.org/miekg/dns/rdata")
`
	for source, want := range map[string]int{
		`func F(m *dns.Msg) {}`:                     1,
		`func F() (a data.A, err error) { return }`: 1,
		`func (t T) M() []dns.RR { return nil }`:    1,
		`func (t t) M() []dns.RR { return nil }`:    0,
		`type T struct { A, b int; RR dns.RR }`:     1,
		`type T struct { dns.RR }`:                  1,
		`type T struct { rr dns.RR }`:               0,
		`type T = dns.Msg`:                          1,
		`type T interface { M(dns.RR); n(dns.RR) }`: 1,
		`var V = dns.TypeA`:                         1,
		`const C = uint16(dns.TypeA)`:               0,
		`var v = dns.TypeA`:                         0,
		`func F() { var m dns.Msg; _ = m }`:         0,
		`func f(m *dns.Msg) {}`:                     0,
		`func F(f func(map[string]dns.RR)) {}`:      1,
		`func F[T dns.RR](x T) {}`:                  1,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "p.go", header+source, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(exportedUses(file)); got != want {
			t.Errorf("%s: %d uses, want %d", source, got, want)
		}
	}
}

// exportedUses finds where the exported declarations of a file name something
// from the library, leaving out function bodies, unexported fields and
// conversions to other types.
func exportedUses(file *ast.File) []token.Pos {
	names := map[string]bool{}
	for _, spec := range file.Imports {
		importPath, _ := strconv.Unquote(spec.Path.Value)
		if !isLibrary(importPath) {
			continue
		}
		name := path.Base(importPath)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		names[name] = true
	}
	var uses []token.Pos
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Field:
			exported := len(n.Names) == 0
			for _, name := range n.Names {
				exported = exported || name.IsExported()
			}
			return exported
		case *ast.FuncType:
			for _, list := range []*ast.FieldList{n.TypeParams, n.Params, n.Results} {
				if list == nil {
					continue
				}
				for _, field := range list.List {
					ast.Inspect(field.Type, visit)
				}
			}
			return false
		case *ast.CallExpr:
			ast.Inspect(n.Fun, visit)
			return false
		case *ast.SelectorExpr:
			if from, ok := n.X.(*ast.Ident); ok && names[from.Name] {
				uses = append(uses, n.Pos())
			}
		}
		return true
	}
	for _, declaration := range file.Decls {
		switch d := declaration.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() && (d.Recv == nil || receiverIsExported(d.Recv.List[0].Type)) {
				ast.Inspect(d.Type, visit)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if spec.Name.IsExported() {
						if spec.TypeParams != nil {
							for _, field := range spec.TypeParams.List {
								ast.Inspect(field.Type, visit)
							}
						}
						ast.Inspect(spec.Type, visit)
					}
				case *ast.ValueSpec:
					for _, name := range spec.Names {
						if name.IsExported() {
							ast.Inspect(spec, visit)
							break
						}
					}
				}
			}
		}
	}
	return uses
}

func receiverIsExported(receiver ast.Expr) bool {
	for {
		switch r := receiver.(type) {
		case *ast.StarExpr:
			receiver = r.X
		case *ast.IndexExpr:
			receiver = r.X
		case *ast.Ident:
			return r.IsExported()
		default:
			return true
		}
	}
}
