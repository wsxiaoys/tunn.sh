package ext

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"testing"
)

type apiLeak struct {
	Symbol     string
	TypeRef    string
	ImportPath string
}

// TestPublicAPISurface verifies that pkg/ext has zero imports of any
// internal/* package and zero exported symbols leaking internal/* types.
func TestPublicAPISurface(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse package ext: %v", err)
	}
	pkg, ok := pkgs["ext"]
	if !ok {
		t.Fatalf("package ext not found in parsed directory")
	}

	files := make([]*ast.File, 0, len(pkg.Files))
	for _, f := range pkg.Files {
		files = append(files, f)
		for _, spec := range f.Imports {
			impPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			if isInternalImport(impPath) {
				t.Errorf("non-test file imports forbidden internal package %q", impPath)
			}
		}
	}

	for _, leak := range checkAPISurface(files) {
		t.Errorf("exported symbol %s leaks internal type %s (%s)", leak.Symbol, leak.TypeRef, leak.ImportPath)
	}
}

func checkAPISurface(files []*ast.File) []apiLeak {
	var leaks []apiLeak
	record := func(symbol, typeRef, importPath string) {
		leaks = append(leaks, apiLeak{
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
	return leaks
}

func collectInternalImports(f *ast.File) map[string]string {
	out := make(map[string]string)
	for _, spec := range f.Imports {
		impPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil || !isInternalImport(impPath) {
			continue
		}
		localName := ""
		if spec.Name != nil {
			if spec.Name.Name == "_" {
				continue
			}
			localName = spec.Name.Name
		} else {
			localName = path.Base(impPath)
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
				inspectExpr(field.Type, internalImports, func(ref, imp string) { record(typeName, ref, imp) })
				continue
			}
			for _, name := range field.Names {
				if !ast.IsExported(name.Name) {
					continue
				}
				sym := typeName + "." + name.Name
				inspectExpr(field.Type, internalImports, func(ref, imp string) { record(sym, ref, imp) })
			}
		}
	case *ast.InterfaceType:
		if t.Methods == nil {
			return
		}
		for _, m := range t.Methods.List {
			if len(m.Names) == 0 {
				inspectExpr(m.Type, internalImports, func(ref, imp string) { record(typeName, ref, imp) })
				continue
			}
			for _, name := range m.Names {
				sym := typeName + "." + name.Name
				inspectExpr(m.Type, internalImports, func(ref, imp string) { record(sym, ref, imp) })
			}
		}
	default:
		inspectExpr(expr, internalImports, func(ref, imp string) { record(typeName, ref, imp) })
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
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if ident, ok := sel.X.(*ast.Ident); ok {
				if impPath, isInternal := internalImports[ident.Name]; isInternal {
					onLeak(fmt.Sprintf("%s.%s", ident.Name, sel.Sel.Name), impPath)
					return false
				}
			}
		}
		return true
	})
}
