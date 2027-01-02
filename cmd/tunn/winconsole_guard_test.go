package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestBackgroundExecCallsHideWindow is an AST regression guard ensuring every
// background exec.Command / exec.CommandContext call site in covered packages
// configures winconsole.HideWindow (or detachChild) so Windows does not flash
// transient conhost.exe windows.
func TestBackgroundExecCallsHideWindow(t *testing.T) {
	t.Parallel()

	repoRoot := filepath.Join("..", "..")
	coveredDirs := []string{
		"cmd/tunn",
		"internal/sysproxy",
		"internal/device/cli",
		"cmd/tunn-app/internal/muxer",
		"cmd/tunn-app/internal/workspace",
		"internal/webproxy",
		"internal/ssh443/sshresolve",
	}

	// Explicitly allowlisted non-background/interactive/Unix-only call sites:
	// key is "<slash-relpath>:<funcName>".
	allowlist := map[string]string{
		"cmd/tunn/up_status.go:openBrowser":             "launches desktop web browser UI",
		"cmd/tunn/logs.go:defaultRunJournalctl":         "Linux-only systemd journalctl viewer",
		"cmd/tunn/ext.go:defaultRunExtSetupInteractive": "interactive foreground extension setup (inherits user TTY)",
		"cmd/tunn/ext.go:runExtRun":                     "interactive foreground `tunn extension run` (inherits user stdio)",
		"cmd/tunn/ext_proc_unix.go:startExtProcessOS":   "Unix-only extension supervisor (Windows sibling calls winconsole.HideWindow)",
	}

	fset := token.NewFileSet()
	for _, relDir := range coveredDirs {
		absDir := filepath.Join(repoRoot, filepath.FromSlash(relDir))
		entries, err := os.ReadDir(absDir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", relDir, err)
		}
		for _, ent := range entries {
			name := ent.Name()
			if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			fullPath := filepath.Join(absDir, name)
			relFile := filepath.ToSlash(filepath.Join(relDir, name))

			f, err := parser.ParseFile(fset, fullPath, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", relFile, err)
			}

			execNames := map[string]bool{}
			winconsoleNames := map[string]bool{}
			for _, imp := range f.Imports {
				val, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					continue
				}
				switch val {
				case "os/exec":
					if imp.Name != nil {
						execNames[imp.Name.Name] = true
					} else {
						execNames["exec"] = true
					}
				case "tunn.sh/internal/winconsole":
					if imp.Name != nil {
						winconsoleNames[imp.Name.Name] = true
					} else {
						winconsoleNames["winconsole"] = true
					}
				case "tunn.sh/cmd/tunn-app/internal/muxer":
					if imp.Name != nil {
						winconsoleNames[imp.Name.Name] = true
					} else {
						winconsoleNames["muxer"] = true
					}
				}
			}
			if len(execNames) == 0 {
				continue
			}

			checkBody := func(funcName string, body *ast.BlockStmt) {
				if body == nil {
					return
				}
				var execPos []token.Pos
				hidesWindow := false
				ast.Inspect(body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					switch fn := call.Fun.(type) {
					case *ast.SelectorExpr:
						if ident, ok := fn.X.(*ast.Ident); ok {
							if execNames[ident.Name] && (fn.Sel.Name == "Command" || fn.Sel.Name == "CommandContext") {
								execPos = append(execPos, call.Pos())
							}
							if winconsoleNames[ident.Name] && fn.Sel.Name == "HideWindow" {
								hidesWindow = true
							}
						}
					case *ast.Ident:
						if fn.Name == "detachChild" || fn.Name == "HideWindow" {
							hidesWindow = true
						}
					}
					return true
				})
				if len(execPos) == 0 || hidesWindow {
					return
				}
				key := relFile + ":" + funcName
				if _, ok := allowlist[key]; ok {
					return
				}
				for _, pos := range execPos {
					t.Errorf("%s (%s): exec.Command/CommandContext without winconsole.HideWindow (add winconsole.HideWindow(cmd) or justify in allowlist)", fset.Position(pos), key)
				}
			}

			for _, decl := range f.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					checkBody(d.Name.Name, d.Body)
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						for i, val := range vs.Values {
							if fl, ok := val.(*ast.FuncLit); ok {
								vname := "<anon>"
								if i < len(vs.Names) {
									vname = vs.Names[i].Name
								}
								checkBody(vname, fl.Body)
							}
						}
					}
				}
			}
		}
	}
}

// TestTransportConfigHideWindowWiring ensures background daemon callers set
// cli.TransportConfig{HideWindow: true} while interactive `tunn dial` leaves
// HideWindow unset (false) so passphrase and FIDO2 prompts keep console access.
func TestTransportConfigHideWindowWiring(t *testing.T) {
	t.Parallel()

	checkFile := func(file string, wantTrue bool) {
		t.Helper()
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		found := 0
		ast.Inspect(f, func(n ast.Node) bool {
			cl, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := cl.Type.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "TransportConfig" {
				return true
			}
			found++
			hideSetTrue := false
			for _, elt := range cl.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				k, ok := kv.Key.(*ast.Ident)
				if !ok || k.Name != "HideWindow" {
					continue
				}
				if v, ok := kv.Value.(*ast.Ident); ok && v.Name == "true" {
					hideSetTrue = true
				}
			}
			if hideSetTrue != wantTrue {
				t.Errorf("%s: cli.TransportConfig HideWindow=true is %v, want %v", fset.Position(cl.Pos()), hideSetTrue, wantTrue)
			}
			return true
		})
		if found == 0 {
			t.Fatalf("%s: no cli.TransportConfig literal found", file)
		}
	}

	checkFile("up_exit.go", true)
	checkFile("up_localapi.go", true)
	checkFile("dial.go", false)
}
