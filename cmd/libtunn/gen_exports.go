//go:build ignore

// gen_exports.go extracts every cgo `//export tunn_*` symbol from
// cmd/libtunn/export.go and regenerates the derived iOS linker files:
//   - flutter/ios/Runner/tunn-exports.txt
//   - flutter/ios/Flutter/TunnExports.xcconfig
//
// Run via `make ffi-exports` or `go generate ./cmd/libtunn`.
package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func main() {
	syms, err := extractExports(".")
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen_exports: %v\n", err)
		os.Exit(1)
	}

	repoRoot := filepath.Join("..", "..")
	exportsTxtPath := filepath.Join(repoRoot, "flutter", "ios", "Runner", "tunn-exports.txt")
	xcconfigPath := filepath.Join(repoRoot, "flutter", "ios", "Flutter", "TunnExports.xcconfig")

	if err := writeFile(exportsTxtPath, renderExportsTxt(syms)); err != nil {
		fmt.Fprintf(os.Stderr, "gen_exports: %v\n", err)
		os.Exit(1)
	}
	if err := writeFile(xcconfigPath, renderXcconfig(syms)); err != nil {
		fmt.Fprintf(os.Stderr, "gen_exports: %v\n", err)
		os.Exit(1)
	}
}

func extractExports(dir string) ([]string, error) {
	exportPath := filepath.Join(dir, "export.go")
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, exportPath, nil, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", exportPath, err)
	}

	funcDocs := make(map[*ast.CommentGroup]*ast.FuncDecl)
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Doc != nil {
			funcDocs[fn.Doc] = fn
		}
	}

	seen := make(map[string]token.Pos)
	var syms []string
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			sym, isDir, err := parseExportComment(c.Text)
			if !isDir {
				continue
			}
			pos := fset.Position(c.Pos())
			if err != nil {
				return nil, fmt.Errorf("%s: %w", pos, err)
			}
			fn, ok := funcDocs[cg]
			if !ok {
				return nil, fmt.Errorf("%s: //export %s must be attached to a function declaration", pos, sym)
			}
			if fn.Recv != nil {
				return nil, fmt.Errorf("%s: //export %s cannot be attached to a method", pos, sym)
			}
			if fn.Name.Name != sym {
				return nil, fmt.Errorf("%s: //export %s does not match function name %s", pos, sym, fn.Name.Name)
			}
			if prev, dup := seen[sym]; dup {
				return nil, fmt.Errorf("%s: duplicate //export %s (previous at %s)", pos, sym, fset.Position(prev))
			}
			seen[sym] = c.Pos()
			syms = append(syms, sym)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == "export.go" || name == "gen_exports.go" {
			continue
		}
		otherFset := token.NewFileSet()
		otherPath := filepath.Join(dir, name)
		other, err := parser.ParseFile(otherFset, otherPath, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", otherPath, err)
		}
		for _, cg := range other.Comments {
			for _, c := range cg.List {
				if _, isDir, _ := parseExportComment(c.Text); isDir {
					return nil, fmt.Errorf("%s: unexpected //export directive outside export.go", otherFset.Position(c.Pos()))
				}
			}
		}
	}

	if len(syms) == 0 {
		return nil, fmt.Errorf("no //export symbols found in %s", exportPath)
	}
	slices.Sort(syms)
	return syms, nil
}

func parseExportComment(text string) (sym string, isDirective bool, err error) {
	if text == "//export" {
		return "", true, fmt.Errorf("empty //export directive")
	}
	if !strings.HasPrefix(text, "//export ") && !strings.HasPrefix(text, "//export\t") {
		return "", false, nil
	}
	rest := strings.TrimSpace(strings.TrimPrefix(text, "//export"))
	if rest == "" {
		return "", true, fmt.Errorf("empty //export directive")
	}
	fields := strings.Fields(rest)
	if len(fields) != 1 {
		return "", true, fmt.Errorf("malformed //export directive %q: expected a single symbol name", text)
	}
	sym = fields[0]
	if !isValidTunnSymbol(sym) {
		return "", true, fmt.Errorf("invalid //export symbol %q: must be a valid identifier starting with tunn_", sym)
	}
	return sym, true, nil
}

func isValidTunnSymbol(s string) bool {
	if !strings.HasPrefix(s, "tunn_") || len(s) <= len("tunn_") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func renderExportsTxt(syms []string) []byte {
	var b bytes.Buffer
	b.WriteString(`# Code generated from cmd/libtunn/export.go by ` + "`make ffi-exports`" + `
# (` + "`go generate ./cmd/libtunn`" + `). DO NOT EDIT BY HAND.
#
# Linker symbols the iOS Runner binary must EXPORT — not merely link — so the
# embedded dial engine resolves at runtime.
#
# iOS loads the engine through DynamicLibrary.process(): dlsym against the
# *process image*'s export trie, never a dlopen'd library (macOS side-loads
# libtunn.dylib instead). Two separate things are needed for that to work in the
# artifact that actually ships, and both are easy to get wrong:
#
#   * the symbols must be in the export trie, and still be there in the artifact
#     that ships. ` + "`-force_load`" + ` (see the Runner target's OTHER_LDFLAGS) pulls the
#     archive in and ` + "`$(TUNN_EXPORT_LDFLAGS)`" + ` (from Flutter/TunnExports.xcconfig,
#     passing ` + "`-Wl,-u,<sym>`" + `) roots each function so the linker keeps it; this
#     file pins the set the finished binary exports
#     (` + "`-Wl,-exported_symbols_list,$(PROJECT_DIR)/Runner/tunn-exports.txt`" + `), so a
#     future link or strip configuration cannot silently drop one.
#   * the ARCHIVE must not strip them away again — this is the half that actually
#     bit the shipped build. Xcode's Release strip style is ` + "`all`" + `, and the
#     archive/Install step then runs a full ` + "`strip`" + ` on the main executable *after*
#     linking, which empties its symbol table and its export trie no matter what
#     the linker was told: measured on this tree, an unstripped
#     ` + "`flutter build ios --release`" + ` binary exports the engine symbols, while the
#     archive of the same commit exports none. ` + "`flutter build ios --release`" + ` never
#     strips, which is why a device or simulator run looks fine while the
#     TestFlight build cannot resolve the engine and the Browser shows "Browsing
#     is unavailable". The Runner target therefore sets ` + "`STRIP_STYLE = non-global`" + `
#     (strips local symbols, keeps the exported globals). What was *not* isolated
#     is whether this list is still needed on top of ` + "`non-global`" + ` — it is kept
#     because it states the contract in one place, not because that was measured.
#
# One symbol per line, in ld64's ` + "`-exported_symbols_list`" + ` format (the linker
# name carries a leading underscore). Regenerate with ` + "`make ffi-exports`" + ` after
# changing ` + "`//export`" + ` declarations in cmd/libtunn/export.go;
# scripts/release-ios.sh fails the upload when the finished binary is missing
# any of them, and flutter/tool/build_tunn_dial_ios.sh checks the archive
# defines them.
`)
	for _, sym := range syms {
		b.WriteByte('_')
		b.WriteString(sym)
		b.WriteByte('\n')
	}
	return b.Bytes()
}

func renderXcconfig(syms []string) []byte {
	var b bytes.Buffer
	b.WriteString(`// Code generated from cmd/libtunn/export.go by ` + "`make ffi-exports`" + `
// (` + "`go generate ./cmd/libtunn`" + `). DO NOT EDIT BY HAND.
//
// Linker -Wl,-u,_<sym> flags that root every exported libtunn C symbol in the
// iOS Runner binary so dead-stripping cannot drop them from libtunn.a.
//
// This file defines TUNN_EXPORT_LDFLAGS instead of OTHER_LDFLAGS directly
// because Debug.xcconfig and Release.xcconfig are also included by the
// NotificationService and TunnLiveActivity app extensions, which do not link
// libtunn.a. Only the Runner target's OTHER_LDFLAGS[sdk=...] blocks reference
// $(TUNN_EXPORT_LDFLAGS).
TUNN_EXPORT_LDFLAGS =`)
	for _, sym := range syms {
		b.WriteString(" -Wl,-u,_")
		b.WriteString(sym)
	}
	b.WriteByte('\n')
	return b.Bytes()
}

func writeFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
