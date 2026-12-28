package tnet

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// allowedInternalSeams is the exact set of exported symbols in package tnet
// that are temporarily permitted to reference internal/* types (see seams.go).
// Every entry MUST be observed leaking an internal/* type; removing a seam
// requires shrinking this allowlist.
var allowedInternalSeams = map[string]bool{
	"Client.RelayPool":          true,
	"Client.RelayTransport":     true,
	"Client.DialExit":           true,
	"Client.DialExitDirect":     true,
	"Client.DialExitPeerRelay":  true,
	"Client.ExitDegradedRelays": true,
	"Client.ExitClientConfig":   true,
}

type apiLeak struct {
	Symbol     string
	TypeRef    string
	ImportPath string
}

func TestPublicAPISurface(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse package tnet: %v", err)
	}
	pkg, ok := pkgs["tnet"]
	if !ok {
		t.Fatalf("package tnet not found in parsed directory")
	}

	files := make([]*ast.File, 0, len(pkg.Files))
	for _, f := range pkg.Files {
		files = append(files, f)
	}

	unallowed, stale := checkAPISurface(files, allowedInternalSeams)
	for _, leak := range unallowed {
		t.Errorf("exported symbol %s leaks internal type %s (%s)", leak.Symbol, leak.TypeRef, leak.ImportPath)
	}
	for _, sym := range stale {
		t.Errorf("stale allowedInternalSeams entry %q: no longer references any internal/* type; remove it from the allowlist", sym)
	}
}

func TestCheckAPISurfaceHelper(t *testing.T) {
	t.Run("catches unallowed leaks across decl kinds", func(t *testing.T) {
		src := `package sample

import (
	"context"
	"tunn.sh/internal/exit"
	alias "tunn.sh/internal/x/link"
	"tunn.sh/internal/device/relayssh"
)

type PublicStruct struct {
	Ok       string
	BadField alias.CacheStore
	unexp    exit.ExitNode
	exit.ExitNode
}

type PublicIface interface {
	Good(context.Context) error
	Bad() relayssh.RelayPool
}

type PublicAlias = *alias.RelayTransport

func ExportedFunc(ctx context.Context, n exit.ExitNode) error { return nil }

func unexportedFunc(n exit.ExitNode) {}

type ExportedType struct{}

func (e *ExportedType) AllowedMethod() *relayssh.RelayPool { return nil }
func (e *ExportedType) UnallowedMethod() exit.DialResult   { return exit.DialResult{} }
func (e *ExportedType) unexportedMethod() exit.DialResult  { return exit.DialResult{} }

type unexportedType struct{}

func (u *unexportedType) ExportedOnUnexported() exit.DialResult { return exit.DialResult{} }

var ExportedVar = exit.ExitNode{}
var ExportedTypedVar alias.CacheStore
var unexportedVar = exit.ExitNode{}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "sample.go", src, 0)
		if err != nil {
			t.Fatalf("parse sample: %v", err)
		}

		allow := map[string]bool{
			"ExportedType.AllowedMethod": true,
		}
		unallowed, stale := checkAPISurface([]*ast.File{f}, allow)
		if len(stale) != 0 {
			t.Errorf("unexpected stale allowlist entries: %v", stale)
		}

		gotSymbols := make([]string, 0, len(unallowed))
		for _, l := range unallowed {
			gotSymbols = append(gotSymbols, l.Symbol)
		}
		slices.Sort(gotSymbols)

		wantSymbols := []string{
			"ExportedFunc",
			"ExportedType.UnallowedMethod",
			"ExportedTypedVar",
			"ExportedVar",
			"PublicAlias",
			"PublicIface.Bad",
			"PublicStruct",
			"PublicStruct.BadField",
		}
		if !slices.Equal(gotSymbols, wantSymbols) {
			t.Errorf("leaked symbols = %v, want %v (details: %+v)", gotSymbols, wantSymbols, unallowed)
		}
	})

	t.Run("catches stale allowlist entry", func(t *testing.T) {
		src := `package sample

type Client struct{}

func (c *Client) CleanMethod() error { return nil }
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "clean.go", src, 0)
		if err != nil {
			t.Fatalf("parse clean: %v", err)
		}

		allow := map[string]bool{
			"Client.CleanMethod": true,
			"Client.Removed":     true,
		}
		unallowed, stale := checkAPISurface([]*ast.File{f}, allow)
		if len(unallowed) != 0 {
			t.Errorf("unexpected unallowed leaks: %+v", unallowed)
		}
		wantStale := []string{"Client.CleanMethod", "Client.Removed"}
		if !slices.Equal(stale, wantStale) {
			t.Errorf("stale = %v, want %v", stale, wantStale)
		}
	})
}

// checkAPISurface inspects all exported declarations across files and returns
// (unallowed leaks, stale allowlist entries).
func checkAPISurface(files []*ast.File, allowlist map[string]bool) (unallowed []apiLeak, stale []string) {
	seenAllowed := make(map[string]bool, len(allowlist))
	record := func(symbol, typeRef, importPath string) {
		if allowlist[symbol] {
			seenAllowed[symbol] = true
			return
		}
		unallowed = append(unallowed, apiLeak{
			Symbol:     symbol,
			TypeRef:    typeRef,
			ImportPath: importPath,
		})
	}

	for _, f := range files {
		internalImports := collectInternalImports(f)
		if len(internalImports) == 0 {
			continue
		}

		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !ast.IsExported(d.Name.Name) {
					continue
				}
				symbol := d.Name.Name
				if d.Recv != nil && len(d.Recv.List) > 0 {
					recvName := receiverTypeName(d.Recv.List[0].Type)
					if recvName == "" || !ast.IsExported(recvName) {
						continue
					}
					symbol = recvName + "." + d.Name.Name
				}
				inspectFuncType(d.Type, internalImports, func(ref, imp string) {
					record(symbol, ref, imp)
				})

			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if !ast.IsExported(s.Name.Name) {
							continue
						}
						inspectFieldList(s.TypeParams, internalImports, func(ref, imp string) {
							record(s.Name.Name, ref, imp)
						})
						inspectExportedType(s.Name.Name, s.Type, internalImports, record)

					case *ast.ValueSpec:
						for i, name := range s.Names {
							if !ast.IsExported(name.Name) {
								continue
							}
							if s.Type != nil {
								inspectExpr(s.Type, internalImports, func(ref, imp string) {
									record(name.Name, ref, imp)
								})
							} else if i < len(s.Values) {
								inspectExpr(s.Values[i], internalImports, func(ref, imp string) {
									record(name.Name, ref, imp)
								})
							}
						}
					}
				}
			}
		}
	}

	for sym := range allowlist {
		if !seenAllowed[sym] {
			stale = append(stale, sym)
		}
	}
	slices.Sort(stale)
	return unallowed, stale
}

func collectInternalImports(f *ast.File) map[string]string {
	out := make(map[string]string)
	for _, spec := range f.Imports {
		impPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		if !isInternalImport(impPath) {
			continue
		}
		localName := ""
		if spec.Name != nil {
			if spec.Name.Name == "_" {
				continue
			}
			localName = spec.Name.Name
		} else {
			localName = defaultImportIdent(impPath)
		}
		if localName != "" {
			out[localName] = impPath
		}
	}
	return out
}

func isInternalImport(impPath string) bool {
	return strings.HasPrefix(impPath, "tunn.sh/internal/") ||
		strings.Contains(impPath, "/internal/") ||
		strings.HasSuffix(impPath, "/internal")
}

func defaultImportIdent(impPath string) string {
	base := path.Base(impPath)
	if isMajorVersionSegment(base) {
		parent := path.Dir(impPath)
		if parent != "." && parent != "/" {
			return path.Base(parent)
		}
	}
	return base
}

func isMajorVersionSegment(seg string) bool {
	if len(seg) < 2 || seg[0] != 'v' {
		return false
	}
	for i := 1; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

func receiverTypeName(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.Ident:
			return e.Name
		default:
			return ""
		}
	}
}

func inspectExportedType(typeName string, expr ast.Expr, internalImports map[string]string, record func(symbol, ref, imp string)) {
	switch t := expr.(type) {
	case *ast.StructType:
		if t.Fields == nil {
			return
		}
		for _, field := range t.Fields.List {
			if len(field.Names) == 0 {
				// Embedded field (exported or unexported) can promote symbols
				// or expose the embedded type in the struct's public layout.
				inspectExpr(field.Type, internalImports, func(ref, imp string) {
					record(typeName, ref, imp)
				})
				continue
			}
			for _, name := range field.Names {
				if !ast.IsExported(name.Name) {
					continue
				}
				sym := typeName + "." + name.Name
				inspectExpr(field.Type, internalImports, func(ref, imp string) {
					record(sym, ref, imp)
				})
			}
		}

	case *ast.InterfaceType:
		if t.Methods == nil {
			return
		}
		for _, m := range t.Methods.List {
			if len(m.Names) == 0 {
				inspectExpr(m.Type, internalImports, func(ref, imp string) {
					record(typeName, ref, imp)
				})
				continue
			}
			for _, name := range m.Names {
				sym := typeName + "." + name.Name
				inspectExpr(m.Type, internalImports, func(ref, imp string) {
					record(sym, ref, imp)
				})
			}
		}

	default:
		inspectExpr(expr, internalImports, func(ref, imp string) {
			record(typeName, ref, imp)
		})
	}
}

func inspectFuncType(ft *ast.FuncType, internalImports map[string]string, onLeak func(ref, imp string)) {
	if ft == nil {
		return
	}
	inspectFieldList(ft.TypeParams, internalImports, onLeak)
	inspectFieldList(ft.Params, internalImports, onLeak)
	inspectFieldList(ft.Results, internalImports, onLeak)
}

func inspectFieldList(fl *ast.FieldList, internalImports map[string]string, onLeak func(ref, imp string)) {
	if fl == nil {
		return
	}
	for _, field := range fl.List {
		inspectExpr(field.Type, internalImports, onLeak)
	}
}

func inspectExpr(expr ast.Expr, internalImports map[string]string, onLeak func(ref, imp string)) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if ident, ok := node.X.(*ast.Ident); ok {
				if impPath, isInternal := internalImports[ident.Name]; isInternal {
					onLeak(fmt.Sprintf("%s.%s", ident.Name, node.Sel.Name), impPath)
					return false
				}
			}
		case *ast.StructType:
			// Anonymous nested struct inside a field/param/return: inspect only
			// exported or embedded fields.
			if node.Fields != nil {
				for _, field := range node.Fields.List {
					if len(field.Names) == 0 {
						inspectExpr(field.Type, internalImports, onLeak)
						continue
					}
					for _, name := range field.Names {
						if ast.IsExported(name.Name) {
							inspectExpr(field.Type, internalImports, onLeak)
							break
						}
					}
				}
			}
			return false
		}
		return true
	})
}
