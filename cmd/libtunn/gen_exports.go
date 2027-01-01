//go:build ignore

// gen_exports.go extracts every cgo `//export tunn_*` symbol and its C
// signature from cmd/libtunn/export.go and regenerates all derived FFI files:
//   - flutter/ios/Runner/tunn-exports.txt
//   - flutter/ios/Flutter/TunnExports.xcconfig
//   - flutter/lib/core/native/tunn_ffi_bindings.g.dart
//   - flutter/ios/PacketTunnel/TunnFfiBindings.g.swift
//   - flutter/shared/TunnHardwareFfiBindings.g.swift
//   - flutter/android/app/src/main/cpp/tunn_ffi_bindings.g.h
//
// Run via `make ffi-exports` or `go generate ./cmd/libtunn`.
// Pass `-check` to verify all generated files match export.go without modifying
// them, or `-list` to print sorted exported C symbol names one per line.
package main

import (
	"bytes"
	"cmp"
	"flag"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type cgoType struct {
	Kind        string
	Native      string
	Dart        string
	SwiftParam  string
	SwiftReturn string
	CParam      string
	CReturn     string
}

type exportedParam struct {
	Name string
	Type cgoType
}

type exportedFunc struct {
	Name   string
	Params []exportedParam
	Return cgoType
}

func resolvePaths(repoRootFlag string) (exportDir, repoRoot string) {
	if _, err := os.Stat("export.go"); err == nil {
		if repoRootFlag != "" {
			return ".", repoRootFlag
		}
		return ".", filepath.Join("..", "..")
	}
	if repoRootFlag != "" {
		return filepath.Join(repoRootFlag, "cmd", "libtunn"), repoRootFlag
	}
	return filepath.Join("cmd", "libtunn"), "."
}

func main() {
	check := flag.Bool("check", false, "verify generated files match export.go without modifying them")
	list := flag.Bool("list", false, "print sorted exported C symbol names one per line and exit")
	selftest := flag.Bool("selftest", false, "run gen_exports build-tag predicate and Android JNI verifier selftests and exit")
	repoRootFlag := flag.String("repo-root", "", "repository root containing flutter/ (auto-detected when empty)")
	flag.Parse()

	if *selftest {
		if err := runBuildTagPredicateSelftest(os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "gen_exports: %v\n", err)
			os.Exit(1)
		}
		if err := runAndroidVpnJniSelftest(os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "gen_exports: %v\n", err)
			os.Exit(1)
		}
		return
	}

	exportDir, repoRoot := resolvePaths(*repoRootFlag)
	exports, err := extractExports(exportDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen_exports: %v\n", err)
		os.Exit(1)
	}

	syms := make([]string, len(exports))
	for i, exp := range exports {
		syms[i] = exp.Name
	}

	if *list {
		for _, sym := range syms {
			fmt.Println(sym)
		}
		return
	}
	targets := []struct {
		path string
		want []byte
	}{
		{
			path: filepath.Join(repoRoot, "flutter", "ios", "Runner", "tunn-exports.txt"),
			want: renderExportsTxt(syms),
		},
		{
			path: filepath.Join(repoRoot, "flutter", "ios", "Flutter", "TunnExports.xcconfig"),
			want: renderXcconfig(syms),
		},
		{
			path: filepath.Join(repoRoot, "flutter", "lib", "core", "native", "tunn_ffi_bindings.g.dart"),
			want: renderDartBindings(exports),
		},
		{
			path: filepath.Join(repoRoot, "flutter", "ios", "PacketTunnel", "TunnFfiBindings.g.swift"),
			want: renderSwiftBindings(exports),
		},
		{
			path: filepath.Join(repoRoot, "flutter", "shared", "TunnHardwareFfiBindings.g.swift"),
			want: renderSharedHardwareSwiftBindings(exports),
		},
		{
			path: filepath.Join(repoRoot, "flutter", "android", "app", "src", "main", "cpp", "tunn_ffi_bindings.g.h"),
			want: renderCBindingsHeader(exports),
		},
	}

	if *check {
		var drifted []string
		for _, target := range targets {
			got, err := os.ReadFile(target.path)
			if err != nil {
				drifted = append(drifted, fmt.Sprintf("%s: %v", target.path, err))
				continue
			}
			if !bytes.Equal(got, target.want) {
				drifted = append(drifted, fmt.Sprintf("%s: %s", target.path, firstDiffLine(got, target.want)))
			}
		}
		if len(drifted) > 0 {
			fmt.Fprintln(os.Stderr, "gen_exports: generated files are out of date (run `make ffi-exports`):")
			for _, msg := range drifted {
				fmt.Fprintf(os.Stderr, "  - %s\n", msg)
			}
			os.Exit(1)
		}
		if err := verifyAndroidVpnJni(repoRoot); err != nil {
			fmt.Fprintf(os.Stderr, "gen_exports: android JNI check failed:\n%v\n", err)
			os.Exit(1)
		}
		return
	}

	for _, target := range targets {
		if err := writeFile(target.path, target.want); err != nil {
			fmt.Fprintf(os.Stderr, "gen_exports: %v\n", err)
			os.Exit(1)
		}
	}
}

func firstDiffLine(got, want []byte) string {
	gotLines := strings.Split(string(got), "\n")
	wantLines := strings.Split(string(want), "\n")
	n := min(len(gotLines), len(wantLines))
	for i := 0; i < n; i++ {
		if gotLines[i] != wantLines[i] {
			return fmt.Sprintf("differs at line %d\n    got:  %q\n    want: %q", i+1, gotLines[i], wantLines[i])
		}
	}
	return fmt.Sprintf("line count differs (got %d, want %d)", len(gotLines), len(wantLines))
}

func extractExports(dir string) ([]exportedFunc, error) {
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
	var exports []exportedFunc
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

			exp, err := extractSignature(fset, sym, fn)
			if err != nil {
				return nil, err
			}
			exports = append(exports, exp)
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
		if excludedFromShippedBuilds(other) {
			continue
		}
		for _, cg := range other.Comments {
			for _, c := range cg.List {
				if _, isDir, _ := parseExportComment(c.Text); isDir {
					return nil, fmt.Errorf("%s: unexpected //export directive outside export.go", otherFset.Position(c.Pos()))
				}
			}
		}
	}

	if len(exports) == 0 {
		return nil, fmt.Errorf("no //export symbols found in %s", exportPath)
	}
	slices.SortFunc(exports, func(a, b exportedFunc) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return exports, nil
}

// excludedFromShippedBuilds reports whether f carries a //go:build constraint
// that no shipped build can satisfy, so its //export directives cannot be part
// of the shipped export surface.
func excludedFromShippedBuilds(f *ast.File) bool {
	for _, cg := range f.Comments {
		if cg.Pos() >= f.Package {
			break
		}
		for _, c := range cg.List {
			if !constraint.IsGoBuild(c.Text) {
				continue
			}
			expr, err := constraint.Parse(c.Text)
			if err != nil {
				return false
			}
			return !couldBeShipped(expr)
		}
	}
	return false
}

var shrunkBuildTags = map[string]bool{
	"cgo":                true,
	"tunn_dart_selftest": false,
	"ignore":             false,
}

const maxFreeBuildTags = 12

func couldBeShipped(expr constraint.Expr) bool {
	free := map[string]bool{}
	var walk func(constraint.Expr)
	walk = func(e constraint.Expr) {
		switch e := e.(type) {
		case *constraint.TagExpr:
			if _, fixed := shrunkBuildTags[e.Tag]; !fixed {
				free[e.Tag] = true
			}
		case *constraint.NotExpr:
			walk(e.X)
		case *constraint.AndExpr:
			walk(e.X)
			walk(e.Y)
		case *constraint.OrExpr:
			walk(e.X)
			walk(e.Y)
		}
	}
	walk(expr)

	tags := make([]string, 0, len(free))
	for t := range free {
		tags = append(tags, t)
	}
	if len(tags) > maxFreeBuildTags {
		return true
	}

	assign := make(map[string]bool, len(tags))
	for mask := 0; mask < 1<<len(tags); mask++ {
		for i, t := range tags {
			assign[t] = mask&(1<<i) != 0
		}
		if expr.Eval(func(tag string) bool {
			if v, fixed := shrunkBuildTags[tag]; fixed {
				return v
			}
			return assign[tag]
		}) {
			return true
		}
	}
	return false
}

func runBuildTagPredicateSelftest(w io.Writer) error {
	cases := []struct {
		constraint string
		excluded   bool
	}{
		{"cgo", false},
		{"darwin", false},
		{"linux", false},
		{"ios", false},
		{"android", false},
		{"amd64", false},
		{"arm64", false},
		{"darwin && cgo", false},
		{"darwin && !ios", false},
		{"linux && !android", false},
		{"!windows", false},
		{"!ios", false},
		{"cgo && !windows", false},
		{"darwin || linux", false},
		{"darwin && linux", false},
		{"!darwin", false},
		{"!cgo", true},
		{"ignore", true},
		{"tunn_dart_selftest", true},
		{"tunn_dart_selftest && cgo", true},
		{"ignore || tunn_dart_selftest", true},
		{"!cgo && darwin", true},
	}

	var failed int
	for _, tc := range cases {
		expr, err := constraint.Parse("//go:build " + tc.constraint)
		if err != nil {
			return fmt.Errorf("selftest: parse %q: %w", tc.constraint, err)
		}
		got := !couldBeShipped(expr)
		status := "ok"
		if got != tc.excluded {
			status = "MISMATCH"
			failed++
		}
		fmt.Fprintf(w, "%-40s excluded=%-5t want=%-5t %s\n", tc.constraint, got, tc.excluded, status)
	}
	if failed > 0 {
		return fmt.Errorf("build-tag predicate selftest: %d/%d cases failed", failed, len(cases))
	}
	fmt.Fprintf(w, "build-tag predicate selftest: %d/%d cases pass\n", len(cases), len(cases))
	return nil
}

func extractSignature(fset *token.FileSet, sym string, fn *ast.FuncDecl) (exportedFunc, error) {
	var params []exportedParam
	if fn.Type.Params != nil {
		for _, field := range fn.Type.Params.List {
			ct, err := mapCgoType(field.Type)
			if err != nil {
				return exportedFunc{}, fmt.Errorf("%s: //export %s parameter: %w", fset.Position(field.Type.Pos()), sym, err)
			}
			if len(field.Names) == 0 {
				params = append(params, exportedParam{
					Name: fmt.Sprintf("p%d", len(params)),
					Type: ct,
				})
				continue
			}
			for _, ident := range field.Names {
				params = append(params, exportedParam{
					Name: ident.Name,
					Type: ct,
				})
			}
		}
	}

	ret := cgoType{
		Kind:        "void",
		Native:      "Void",
		Dart:        "void",
		SwiftReturn: "",
		CReturn:     "void",
	}
	if fn.Type.Results != nil && len(fn.Type.Results.List) > 0 {
		resultCount := 0
		for _, field := range fn.Type.Results.List {
			if len(field.Names) == 0 {
				resultCount++
			} else {
				resultCount += len(field.Names)
			}
		}
		if resultCount > 1 {
			return exportedFunc{}, fmt.Errorf("%s: //export %s has %d return values; C exports support at most 1", fset.Position(fn.Type.Results.Pos()), sym, resultCount)
		}
		ct, err := mapCgoType(fn.Type.Results.List[0].Type)
		if err != nil {
			return exportedFunc{}, fmt.Errorf("%s: //export %s return type: %w", fset.Position(fn.Type.Results.List[0].Type.Pos()), sym, err)
		}
		ret = ct
	}

	return exportedFunc{
		Name:   sym,
		Params: params,
		Return: ret,
	}, nil
}

func mapCgoType(expr ast.Expr) (cgoType, error) {
	switch t := expr.(type) {
	case *ast.StarExpr:
		if pkg, sel, ok := selectorName(t.X); ok && pkg == "C" {
			switch sel {
			case "char":
				return cgoType{
					Kind:        "char*",
					Native:      "Pointer<Utf8>",
					Dart:        "Pointer<Utf8>",
					SwiftParam:  "UnsafePointer<CChar>?",
					SwiftReturn: "UnsafeMutablePointer<CChar>?",
					CParam:      "const char *",
					CReturn:     "char *",
				}, nil
			case "uint8_t":
				return cgoType{
					Kind:        "uint8_t*",
					Native:      "Pointer<Uint8>",
					Dart:        "Pointer<Uint8>",
					SwiftParam:  "UnsafePointer<UInt8>?",
					SwiftReturn: "UnsafeMutablePointer<UInt8>?",
					CParam:      "const uint8_t *",
					CReturn:     "uint8_t *",
				}, nil
			}
		}
	case *ast.SelectorExpr:
		if pkg, sel, ok := selectorName(t); ok {
			switch pkg {
			case "C":
				switch sel {
				case "int":
					return cgoType{
						Kind:        "int",
						Native:      "Int",
						Dart:        "int",
						SwiftParam:  "Int32",
						SwiftReturn: "Int32",
						CParam:      "int",
						CReturn:     "int",
					}, nil
				case "uint":
					return cgoType{
						Kind:        "uint",
						Native:      "UnsignedInt",
						Dart:        "int",
						SwiftParam:  "UInt32",
						SwiftReturn: "UInt32",
						CParam:      "unsigned int",
						CReturn:     "unsigned int",
					}, nil
				case "int32_t":
					return cgoType{
						Kind:        "int32_t",
						Native:      "Int32",
						Dart:        "int",
						SwiftParam:  "Int32",
						SwiftReturn: "Int32",
						CParam:      "int32_t",
						CReturn:     "int32_t",
					}, nil
				case "int64_t":
					return cgoType{
						Kind:        "int64_t",
						Native:      "Int64",
						Dart:        "int",
						SwiftParam:  "Int64",
						SwiftReturn: "Int64",
						CParam:      "int64_t",
						CReturn:     "int64_t",
					}, nil
				case "uint64_t":
					return cgoType{
						Kind:        "uint64_t",
						Native:      "Uint64",
						Dart:        "int",
						SwiftParam:  "UInt64",
						SwiftReturn: "UInt64",
						CParam:      "uint64_t",
						CReturn:     "uint64_t",
					}, nil
				case "tunn_protect_fd_fn":
					return cgoType{
						Kind:        "fn(int)->int",
						Native:      "Pointer<NativeFunction<Int Function(Int)>>",
						Dart:        "Pointer<NativeFunction<Int Function(Int)>>",
						SwiftParam:  "TunnProtectFdCallback?",
						SwiftReturn: "TunnProtectFdCallback?",
						CParam:      "tunn_protect_fd_fn",
						CReturn:     "tunn_protect_fd_fn",
					}, nil
				case "tunn_tun_status_fn":
					return cgoType{
						Kind:        "fn(char*,char*,char*)->void",
						Native:      "Pointer<NativeFunction<Void Function(Pointer<Utf8>, Pointer<Utf8>, Pointer<Utf8>)>>",
						Dart:        "Pointer<NativeFunction<Void Function(Pointer<Utf8>, Pointer<Utf8>, Pointer<Utf8>)>>",
						SwiftParam:  "TunnTunStatusCallback?",
						SwiftReturn: "TunnTunStatusCallback?",
						CParam:      "tunn_tun_status_cb_fn",
						CReturn:     "tunn_tun_status_cb_fn",
					}, nil
				case "tunn_hardware_sign_fn":
					return cgoType{
						Kind:        "fn(char*,uint8_t*,size_t,uint8_t*,size_t,size_t*)->int",
						Native:      "Pointer<NativeFunction<Int Function(Pointer<Utf8>, Pointer<Uint8>, Size, Pointer<Uint8>, Size, Pointer<Size>)>>",
						Dart:        "Pointer<NativeFunction<Int Function(Pointer<Utf8>, Pointer<Uint8>, Size, Pointer<Uint8>, Size, Pointer<Size>)>>",
						SwiftParam:  "TunnHardwareSignCallback?",
						SwiftReturn: "TunnHardwareSignCallback?",
						CParam:      "tunn_hardware_sign_fn",
						CReturn:     "tunn_hardware_sign_fn",
					}, nil
				case "tunn_hardware_ecdh_fn":
					return cgoType{
						Kind:        "fn(char*,uint8_t*,size_t,uint8_t*,size_t,size_t*)->int",
						Native:      "Pointer<NativeFunction<Int Function(Pointer<Utf8>, Pointer<Uint8>, Size, Pointer<Uint8>, Size, Pointer<Size>)>>",
						Dart:        "Pointer<NativeFunction<Int Function(Pointer<Utf8>, Pointer<Uint8>, Size, Pointer<Uint8>, Size, Pointer<Size>)>>",
						SwiftParam:  "TunnHardwareECDHCallback?",
						SwiftReturn: "TunnHardwareECDHCallback?",
						CParam:      "tunn_hardware_ecdh_fn",
						CReturn:     "tunn_hardware_ecdh_fn",
					}, nil
				}
			case "unsafe":
				if sel == "Pointer" {
					return cgoType{
						Kind:        "void*",
						Native:      "Pointer<Void>",
						Dart:        "Pointer<Void>",
						SwiftParam:  "UnsafeMutableRawPointer?",
						SwiftReturn: "UnsafeMutableRawPointer?",
						CParam:      "void *",
						CReturn:     "void *",
					}, nil
				}
			}
		}
	}
	return cgoType{}, fmt.Errorf("unsupported cgo type %q (update mapCgoType in cmd/libtunn/gen_exports.go)", types.ExprString(expr))
}

func selectorName(expr ast.Expr) (pkg, sel string, ok bool) {
	se, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return "", "", false
	}
	id, ok := se.X.(*ast.Ident)
	if !ok {
		return "", "", false
	}
	return id.Name, se.Sel.Name, true
}

func snakeToPascal(s string) string {
	var b strings.Builder
	for _, part := range strings.Split(s, "_") {
		if part == "" {
			continue
		}
		b.WriteString(strings.ToUpper(part[:1]))
		b.WriteString(part[1:])
	}
	return b.String()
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

func renderDartBindings(exports []exportedFunc) []byte {
	usesUtf8 := false
	for _, exp := range exports {
		if exp.Return.Native == "Pointer<Utf8>" || exp.Return.Dart == "Pointer<Utf8>" {
			usesUtf8 = true
			break
		}
		for _, p := range exp.Params {
			if p.Type.Native == "Pointer<Utf8>" || p.Type.Dart == "Pointer<Utf8>" {
				usesUtf8 = true
				break
			}
		}
		if usesUtf8 {
			break
		}
	}

	var b bytes.Buffer
	b.WriteString("// GENERATED CODE - DO NOT MODIFY BY HAND\n")
	b.WriteString("//\n")
	b.WriteString("// Generated from cmd/libtunn/export.go by `make ffi-exports`\n")
	b.WriteString("// (`go generate ./cmd/libtunn`).\n\n")
	b.WriteString("import 'dart:ffi';\n")
	if usesUtf8 {
		b.WriteString("\nimport 'package:ffi/ffi.dart';\n")
	}
	b.WriteByte('\n')

	for _, exp := range exports {
		pascal := snakeToPascal(exp.Name)
		nativeParams := make([]string, len(exp.Params))
		dartParams := make([]string, len(exp.Params))
		for i, p := range exp.Params {
			nativeParams[i] = p.Type.Native
			dartParams[i] = p.Type.Dart
		}
		writeDartTypedef(&b, pascal+"Native", exp.Return.Native, nativeParams)
		writeDartTypedef(&b, pascal+"Dart", exp.Return.Dart, dartParams)
	}

	b.WriteString("\nclass TunnFfiBindings {\n")
	b.WriteString("  const TunnFfiBindings(this._lib);\n\n")
	b.WriteString("  final DynamicLibrary _lib;\n")

	for _, exp := range exports {
		pascal := snakeToPascal(exp.Name)
		nativeType := pascal + "Native"
		dartType := pascal + "Dart"
		fmt.Fprintf(&b, "\n  %s lookup%s() =>\n", dartType, pascal)
		fmt.Fprintf(&b, "      _lib.lookupFunction<%s, %s>('%s');\n", nativeType, dartType, exp.Name)
		fmt.Fprintf(&b, "\n  %s? tryLookup%s() => _tryLookup(lookup%s);\n", dartType, pascal, pascal)
	}

	b.WriteString("\n  T? _tryLookup<T>(T Function() lookup) {\n")
	b.WriteString("    try {\n")
	b.WriteString("      return lookup();\n")
	b.WriteString("    } catch (_) {\n")
	b.WriteString("      return null;\n")
	b.WriteString("    }\n")
	b.WriteString("  }\n")
	b.WriteString("}\n")

	return b.Bytes()
}

func writeDartTypedef(b *bytes.Buffer, name, ret string, params []string) {
	singleLine := fmt.Sprintf("typedef %s = %s Function(%s);", name, ret, strings.Join(params, ", "))
	if len(singleLine) <= 80 || len(params) == 0 {
		b.WriteString(singleLine)
		b.WriteByte('\n')
		return
	}
	fmt.Fprintf(b, "typedef %s =\n    %s Function(\n", name, ret)
	for _, p := range params {
		fmt.Fprintf(b, "      %s,\n", p)
	}
	b.WriteString("    );\n")
}

func swiftParamType(fnName string, p exportedParam) string {
	// tunn_dial_free frees a Go-allocated C string; taking UnsafeMutablePointer
	// prevents accidentally passing a Swift String literal to free().
	if fnName == "tunn_dial_free" && p.Type.Kind == "char*" {
		return "UnsafeMutablePointer<CChar>?"
	}
	return p.Type.SwiftParam
}

func isHardwareCallbackExport(name string) bool {
	return name == "tunn_set_hardware_signer_callback" ||
		name == "tunn_set_hardware_ecdh_callback"
}

func writeSwiftSilgenDecl(b *bytes.Buffer, exp exportedFunc, indent string) {
	fmt.Fprintf(b, "%s@_silgen_name(%q)\n", indent, exp.Name)
	retSuffix := ""
	if exp.Return.SwiftReturn != "" {
		retSuffix = " -> " + exp.Return.SwiftReturn
	}
	paramDecls := make([]string, len(exp.Params))
	for i, p := range exp.Params {
		paramDecls[i] = fmt.Sprintf("_ %s: %s", p.Name, swiftParamType(exp.Name, p))
	}
	singleLine := fmt.Sprintf("%sfunc c_%s(%s)%s", indent, exp.Name, strings.Join(paramDecls, ", "), retSuffix)
	if len(singleLine) <= 100 || len(paramDecls) <= 1 {
		b.WriteString(singleLine)
		b.WriteByte('\n')
		return
	}
	fmt.Fprintf(b, "%sfunc c_%s(\n", indent, exp.Name)
	for i, decl := range paramDecls {
		comma := ","
		if i == len(paramDecls)-1 {
			comma = ""
		}
		fmt.Fprintf(b, "%s  %s%s\n", indent, decl, comma)
	}
	fmt.Fprintf(b, "%s)%s\n", indent, retSuffix)
}

func renderSwiftBindings(exports []exportedFunc) []byte {
	var b bytes.Buffer
	b.WriteString("// GENERATED CODE - DO NOT MODIFY BY HAND\n")
	b.WriteString("//\n")
	b.WriteString("// Generated from cmd/libtunn/export.go by `make ffi-exports`\n")
	b.WriteString("// (`go generate ./cmd/libtunn`).\n")
	b.WriteString("//\n")
	b.WriteString("// Hardware callback bindings (`tunn_set_hardware_*_callback`) are emitted in\n")
	b.WriteString("// `flutter/shared/TunnHardwareFfiBindings.g.swift` so iOS `Runner`,\n")
	b.WriteString("// `PacketTunnel`, and macOS `Runner` share a single generated declaration.\n\n")
	b.WriteString("import Darwin\n\n")
	b.WriteString("typealias TunnProtectFdCallback = @convention(c) (Int32) -> Int32\n\n")
	b.WriteString("typealias TunnTunStatusCallback = @convention(c) (\n")
	b.WriteString("  UnsafePointer<CChar>?,\n")
	b.WriteString("  UnsafePointer<CChar>?,\n")
	b.WriteString("  UnsafePointer<CChar>?\n")
	b.WriteString(") -> Void\n")

	for _, exp := range exports {
		if isHardwareCallbackExport(exp.Name) {
			continue
		}
		b.WriteByte('\n')
		writeSwiftSilgenDecl(&b, exp, "")
	}
	return b.Bytes()
}

func renderSharedHardwareSwiftBindings(exports []exportedFunc) []byte {
	var hwExports []exportedFunc
	for _, exp := range exports {
		if isHardwareCallbackExport(exp.Name) {
			hwExports = append(hwExports, exp)
		}
	}

	var b bytes.Buffer
	b.WriteString("// GENERATED CODE - DO NOT MODIFY BY HAND\n")
	b.WriteString("//\n")
	b.WriteString("// Generated from cmd/libtunn/export.go by `make ffi-exports`\n")
	b.WriteString("// (`go generate ./cmd/libtunn`).\n\n")
	b.WriteString("import Darwin\n\n")
	b.WriteString("typealias TunnHardwareSignCallback = @convention(c) (\n")
	b.WriteString("  UnsafePointer<CChar>?,\n")
	b.WriteString("  UnsafePointer<UInt8>?,\n")
	b.WriteString("  size_t,\n")
	b.WriteString("  UnsafeMutablePointer<UInt8>?,\n")
	b.WriteString("  size_t,\n")
	b.WriteString("  UnsafeMutablePointer<size_t>?\n")
	b.WriteString(") -> Int32\n\n")
	b.WriteString("typealias TunnHardwareECDHCallback = @convention(c) (\n")
	b.WriteString("  UnsafePointer<CChar>?,\n")
	b.WriteString("  UnsafePointer<UInt8>?,\n")
	b.WriteString("  size_t,\n")
	b.WriteString("  UnsafeMutablePointer<UInt8>?,\n")
	b.WriteString("  size_t,\n")
	b.WriteString("  UnsafeMutablePointer<size_t>?\n")
	b.WriteString(") -> Int32\n\n")
	b.WriteString("#if os(iOS)\n")
	for i, exp := range hwExports {
		if i > 0 {
			b.WriteByte('\n')
		}
		writeSwiftSilgenDecl(&b, exp, "  ")
	}
	b.WriteString("#elseif os(macOS)\n")
	for i, exp := range hwExports {
		if i > 0 {
			b.WriteByte('\n')
		}
		pascal := snakeToPascal(exp.Name)
		camel := strings.ToLower(pascal[:1]) + pascal[1:]
		retType := "Void"
		if exp.Return.SwiftReturn != "" {
			retType = exp.Return.SwiftReturn
		}
		paramTypes := make([]string, len(exp.Params))
		for j, p := range exp.Params {
			paramTypes[j] = swiftParamType(exp.Name, p)
		}
		fmt.Fprintf(&b, "  let %sSymbol = %q\n", camel, exp.Name)
		fmt.Fprintf(&b, "  typealias %sFn = @convention(c) (%s) -> %s\n", pascal, strings.Join(paramTypes, ", "), retType)
	}
	b.WriteString("#endif\n")
	return b.Bytes()
}

func formatCParam(fnName string, p exportedParam) string {
	cType := p.Type.CParam
	if fnName == "tunn_dial_free" && p.Type.Kind == "char*" {
		cType = "char *"
	}
	if strings.HasSuffix(cType, "*") {
		return cType + p.Name
	}
	return cType + " " + p.Name
}

func formatCReturnPrefix(ret cgoType) string {
	if strings.HasSuffix(ret.CReturn, "*") {
		return ret.CReturn
	}
	return ret.CReturn + " "
}

func renderCBindingsHeader(exports []exportedFunc) []byte {
	var b bytes.Buffer
	b.WriteString("/* GENERATED CODE - DO NOT MODIFY BY HAND\n")
	b.WriteString(" *\n")
	b.WriteString(" * Generated from cmd/libtunn/export.go by `make ffi-exports`\n")
	b.WriteString(" * (`go generate ./cmd/libtunn`).\n")
	b.WriteString(" */\n")
	b.WriteString("#ifndef TUNN_FFI_BINDINGS_G_H\n")
	b.WriteString("#define TUNN_FFI_BINDINGS_G_H\n\n")
	b.WriteString("#include <dlfcn.h>\n")
	b.WriteString("#include <stdbool.h>\n")
	b.WriteString("#include <stddef.h>\n")
	b.WriteString("#include <stdint.h>\n\n")
	b.WriteString("typedef int (*tunn_protect_fd_fn)(int fd);\n")
	b.WriteString("typedef void (*tunn_tun_status_cb_fn)(const char *id, const char *node, const char *status);\n")
	b.WriteString("typedef int (*tunn_hardware_sign_fn)(\n")
	b.WriteString("    const char *key_id,\n")
	b.WriteString("    const uint8_t *payload,\n")
	b.WriteString("    size_t payload_len,\n")
	b.WriteString("    uint8_t *out_sig,\n")
	b.WriteString("    size_t out_sig_cap,\n")
	b.WriteString("    size_t *out_sig_len);\n")
	b.WriteString("typedef int (*tunn_hardware_ecdh_fn)(\n")
	b.WriteString("    const char *key_id,\n")
	b.WriteString("    const uint8_t *peer_pub,\n")
	b.WriteString("    size_t peer_pub_len,\n")
	b.WriteString("    uint8_t *out_secret,\n")
	b.WriteString("    size_t out_secret_cap,\n")
	b.WriteString("    size_t *out_secret_len);\n\n")

	for _, exp := range exports {
		retPrefix := formatCReturnPrefix(exp.Return)
		if len(exp.Params) == 0 {
			fmt.Fprintf(&b, "typedef %s(*%s_fn)(void);\n", retPrefix, exp.Name)
			continue
		}
		cParams := make([]string, len(exp.Params))
		for i, p := range exp.Params {
			cParams[i] = formatCParam(exp.Name, p)
		}
		singleLine := fmt.Sprintf("typedef %s(*%s_fn)(%s);", retPrefix, exp.Name, strings.Join(cParams, ", "))
		if len(singleLine) <= 100 || len(cParams) == 1 {
			b.WriteString(singleLine)
			b.WriteByte('\n')
			continue
		}
		fmt.Fprintf(&b, "typedef %s(*%s_fn)(\n", retPrefix, exp.Name)
		for i, decl := range cParams {
			suffix := ","
			if i == len(cParams)-1 {
				suffix = ");"
			}
			fmt.Fprintf(&b, "    %s%s\n", decl, suffix)
		}
	}

	b.WriteString("\ntypedef struct {\n")
	for _, exp := range exports {
		fmt.Fprintf(&b, "    %s_fn %s;\n", exp.Name, exp.Name)
	}
	b.WriteString("} tunn_ffi_bindings_t;\n\n")

	b.WriteString("static inline bool tunn_ffi_resolve_all(void *handle, tunn_ffi_bindings_t *out) {\n")
	b.WriteString("    if (handle == NULL || out == NULL) {\n")
	b.WriteString("        return false;\n")
	b.WriteString("    }\n")
	for _, exp := range exports {
		fmt.Fprintf(&b, "    out->%s = (%s_fn)dlsym(handle, %q);\n", exp.Name, exp.Name, exp.Name)
	}
	b.WriteString("    return\n")
	for i, exp := range exports {
		op := " &&"
		if i == len(exports)-1 {
			op = ";"
		}
		fmt.Fprintf(&b, "        out->%s != NULL%s\n", exp.Name, op)
	}
	b.WriteString("}\n\n")

	var tunExports []exportedFunc
	for _, exp := range exports {
		if exp.Name == "tunn_dial_free" ||
			exp.Name == "tunn_netiface_set" ||
			exp.Name == "tunn_netiface_set_nat64_prefix" ||
			exp.Name == "tunn_set_hardware_signer_callback" ||
			exp.Name == "tunn_set_hardware_ecdh_callback" ||
			strings.HasPrefix(exp.Name, "tunn_tun_") {
			tunExports = append(tunExports, exp)
		}
	}
	b.WriteString("typedef struct {\n")
	for _, exp := range tunExports {
		fmt.Fprintf(&b, "    %s_fn %s;\n", exp.Name, exp.Name)
	}
	b.WriteString("} tunn_tun_ffi_bindings_t;\n\n")

	b.WriteString("static inline bool tunn_ffi_resolve_tun(void *handle, tunn_tun_ffi_bindings_t *out) {\n")
	b.WriteString("    if (handle == NULL || out == NULL) {\n")
	b.WriteString("        return false;\n")
	b.WriteString("    }\n")
	for _, exp := range tunExports {
		fmt.Fprintf(&b, "    out->%s = (%s_fn)dlsym(handle, %q);\n", exp.Name, exp.Name, exp.Name)
	}
	b.WriteString("    return\n")
	for i, exp := range tunExports {
		op := " &&"
		if i == len(tunExports)-1 {
			op = ";"
		}
		fmt.Fprintf(&b, "        out->%s != NULL%s\n", exp.Name, op)
	}
	b.WriteString("}\n\n")
	b.WriteString("#endif /* TUNN_FFI_BINDINGS_G_H */\n")
	return b.Bytes()
}

type jniMethodSig struct {
	Name       string
	ParamTypes []string // canonical JNI types: jint, jlong, jboolean, jstring, jobject
	ReturnType string   // canonical JNI type or void
}

func stripCLikeComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	for i := 0; i < len(src); {
		if i+1 < len(src) && src[i] == '/' && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if i+1 < len(src) && src[i] == '/' && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			if i+1 < len(src) {
				i += 2
			}
			continue
		}
		b.WriteByte(src[i])
		i++
	}
	return b.String()
}

func kotlinTypeToJni(kt string) string {
	t := strings.TrimSpace(kt)
	t = strings.TrimSuffix(t, "?")
	if idx := strings.Index(t, "<"); idx >= 0 {
		t = strings.TrimSpace(t[:idx])
	}
	switch t {
	case "", "Unit":
		return "void"
	case "Boolean":
		return "jboolean"
	case "Byte":
		return "jbyte"
	case "Short":
		return "jshort"
	case "Int":
		return "jint"
	case "Long":
		return "jlong"
	case "Float":
		return "jfloat"
	case "Double":
		return "jdouble"
	case "String":
		return "jstring"
	case "ByteArray":
		return "jbyteArray"
	default:
		return "jobject"
	}
}

var kotlinExternalFunRe = regexp.MustCompile(`(?s)\bexternal\s+fun\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(([^)]*)\)(?:\s*:\s*([A-Za-z0-9_<?>]+))?`)

func parseKotlinExternalFuns(src string) (map[string]jniMethodSig, error) {
	clean := stripCLikeComments(src)
	matches := kotlinExternalFunRe.FindAllStringSubmatch(clean, -1)
	if len(matches) == 0 {
		return nil, fmt.Errorf("no external fun declarations found")
	}
	out := make(map[string]jniMethodSig, len(matches))
	for _, m := range matches {
		name := m[1]
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("duplicate Kotlin external fun %q", name)
		}
		var paramTypes []string
		rawParams := strings.TrimSpace(m[2])
		if rawParams != "" {
			for _, part := range strings.Split(rawParams, ",") {
				p := strings.TrimSpace(part)
				if p == "" {
					continue
				}
				colon := strings.Index(p, ":")
				if colon < 0 {
					return nil, fmt.Errorf("Kotlin external fun %s: malformed parameter %q", name, p)
				}
				typePart := strings.TrimSpace(p[colon+1:])
				if eq := strings.Index(typePart, "="); eq >= 0 {
					typePart = strings.TrimSpace(typePart[:eq])
				}
				paramTypes = append(paramTypes, kotlinTypeToJni(typePart))
			}
		}
		out[name] = jniMethodSig{
			Name:       name,
			ParamTypes: paramTypes,
			ReturnType: kotlinTypeToJni(m[3]),
		}
	}
	return out, nil
}

var jniExportFuncRe = regexp.MustCompile(`(?s)\bJNIEXPORT\s+([A-Za-z_][A-Za-z0-9_]*)\s+JNICALL\s+Java_sh_tunn_app_TunnVpnNative_([A-Za-z0-9_]+)\s*\(([^)]*)\)`)

func normalizeCParamType(param string) (string, error) {
	p := strings.TrimSpace(param)
	if p == "" {
		return "", fmt.Errorf("empty C parameter")
	}
	// Split off trailing identifier while keeping pointer stars with the type.
	fields := strings.Fields(p)
	if len(fields) < 2 {
		return p, nil
	}
	last := fields[len(fields)-1]
	// Handle "*name" attached to the parameter name.
	stars := ""
	for strings.HasPrefix(last, "*") {
		stars += "*"
		last = last[1:]
	}
	base := strings.Join(fields[:len(fields)-1], " ")
	base = strings.TrimPrefix(base, "const ")
	if stars != "" {
		base = strings.TrimSpace(base) + " " + stars
	}
	return strings.TrimSpace(base), nil
}

func parseCJniExports(src string) (map[string]jniMethodSig, error) {
	clean := stripCLikeComments(src)
	matches := jniExportFuncRe.FindAllStringSubmatch(clean, -1)
	if len(matches) == 0 {
		return nil, fmt.Errorf("no Java_sh_tunn_app_TunnVpnNative_* exports found")
	}
	out := make(map[string]jniMethodSig, len(matches))
	for _, m := range matches {
		retType := strings.TrimSpace(m[1])
		name := m[2]
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("duplicate JNI export Java_sh_tunn_app_TunnVpnNative_%s", name)
		}
		rawParams := strings.TrimSpace(m[3])
		parts := strings.Split(rawParams, ",")
		if len(parts) < 2 {
			return nil, fmt.Errorf("JNI export %s: expected at least (JNIEnv*, jobject/jclass), got %q", name, rawParams)
		}
		p0, err := normalizeCParamType(parts[0])
		if err != nil || p0 != "JNIEnv *" {
			return nil, fmt.Errorf("JNI export %s: first param = %q, want JNIEnv *", name, p0)
		}
		p1, err := normalizeCParamType(parts[1])
		if err != nil || (p1 != "jobject" && p1 != "jclass") {
			return nil, fmt.Errorf("JNI export %s: second param = %q, want jobject or jclass", name, p1)
		}
		var paramTypes []string
		for _, part := range parts[2:] {
			pt, err := normalizeCParamType(part)
			if err != nil {
				return nil, fmt.Errorf("JNI export %s: %w", name, err)
			}
			paramTypes = append(paramTypes, pt)
		}
		out[name] = jniMethodSig{
			Name:       name,
			ParamTypes: paramTypes,
			ReturnType: retType,
		}
	}
	return out, nil
}

func checkAndroidVpnJniSources(ktSrc, cSrc string) error {
	ktFuncs, err := parseKotlinExternalFuns(ktSrc)
	if err != nil {
		return fmt.Errorf("parse TunnVpnNative.kt: %w", err)
	}
	cFuncs, err := parseCJniExports(cSrc)
	if err != nil {
		return fmt.Errorf("parse tunn_vpn_jni.c: %w", err)
	}
	var errs []string
	cleanC := stripCLikeComments(cSrc)
	if strings.Contains(cleanC, "tunn_ffi_resolve_all(") {
		errs = append(errs, "tunn_vpn_jni.c must use scoped tunn_ffi_resolve_tun(), not tunn_ffi_resolve_all()")
	}
	if !strings.Contains(cleanC, "tunn_ffi_resolve_tun(") {
		errs = append(errs, "tunn_vpn_jni.c must resolve TUN symbols via tunn_ffi_resolve_tun()")
	}

	ktNames := make([]string, 0, len(ktFuncs))
	for name := range ktFuncs {
		ktNames = append(ktNames, name)
	}
	slices.Sort(ktNames)
	for _, name := range ktNames {
		kt := ktFuncs[name]
		c, ok := cFuncs[name]
		if !ok {
			errs = append(errs, fmt.Sprintf("missing JNI export Java_sh_tunn_app_TunnVpnNative_%s for Kotlin external fun %s", name, name))
			continue
		}
		if kt.ReturnType != c.ReturnType {
			errs = append(errs, fmt.Sprintf("%s: return type mismatch (Kotlin -> %s, C -> %s)", name, kt.ReturnType, c.ReturnType))
		}
		if len(kt.ParamTypes) != len(c.ParamTypes) {
			errs = append(errs, fmt.Sprintf("%s: parameter count mismatch (Kotlin has %d, C has %d)", name, len(kt.ParamTypes), len(c.ParamTypes)))
			continue
		}
		for i := range kt.ParamTypes {
			if kt.ParamTypes[i] != c.ParamTypes[i] {
				errs = append(errs, fmt.Sprintf("%s: param %d type mismatch (Kotlin -> %s, C -> %s)", name, i+1, kt.ParamTypes[i], c.ParamTypes[i]))
			}
		}
	}

	cNames := make([]string, 0, len(cFuncs))
	for name := range cFuncs {
		cNames = append(cNames, name)
	}
	slices.Sort(cNames)
	for _, name := range cNames {
		if _, ok := ktFuncs[name]; !ok {
			errs = append(errs, fmt.Sprintf("orphan JNI export Java_sh_tunn_app_TunnVpnNative_%s has no matching Kotlin external fun", name))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

func verifyAndroidVpnJni(repoRoot string) error {
	ktPath := filepath.Join(repoRoot, "flutter", "android", "app", "src", "main", "kotlin", "sh", "tunn", "app", "TunnVpnNative.kt")
	cPath := filepath.Join(repoRoot, "flutter", "android", "app", "src", "main", "cpp", "tunn_vpn_jni.c")
	ktBytes, err := os.ReadFile(ktPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", ktPath, err)
	}
	cBytes, err := os.ReadFile(cPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", cPath, err)
	}
	return checkAndroidVpnJniSources(string(ktBytes), string(cBytes))
}

func runAndroidVpnJniSelftest(w io.Writer) error {
	validKt := `
package sh.tunn.app
object TunnVpnNative {
    private external fun nativeStop(id: String): String
    private external fun nativeClearProtect()
    private external fun nativeRegisterProtect(vpnService: VpnService): Boolean
}
`
	validC := `
static bool init(void *h, tunn_tun_ffi_bindings_t *out) { return tunn_ffi_resolve_tun(h, out); }
JNIEXPORT jstring JNICALL Java_sh_tunn_app_TunnVpnNative_nativeStop(JNIEnv *env, jobject thiz, jstring j_id) { return NULL; }
JNIEXPORT void JNICALL Java_sh_tunn_app_TunnVpnNative_nativeClearProtect(JNIEnv *env, jobject thiz) {}
JNIEXPORT jboolean JNICALL Java_sh_tunn_app_TunnVpnNative_nativeRegisterProtect(JNIEnv *env, jobject thiz, jobject svc) { return JNI_TRUE; }
`
	cases := []struct {
		name    string
		kt      string
		c       string
		wantErr bool
	}{
		{"valid_match", validKt, validC, false},
		{"missing_c_export", validKt + "\nprivate external fun nativeRoam(id: String): String\n", validC, true},
		{"orphan_c_export", validKt, validC + "\nJNIEXPORT jstring JNICALL Java_sh_tunn_app_TunnVpnNative_nativeExtra(JNIEnv *env, jobject thiz) { return NULL; }\n", true},
		{"param_count_mismatch", validKt, strings.Replace(validC, "jstring j_id", "jstring j_id, jint extra", 1), true},
		{"param_type_mismatch", validKt, strings.Replace(validC, "jstring j_id", "jint j_id", 1), true},
		{"return_type_mismatch", validKt, strings.Replace(validC, "JNIEXPORT jboolean", "JNIEXPORT jint", 1), true},
		{"disallowed_resolve_all", validKt, strings.Replace(validC, "tunn_ffi_resolve_tun", "tunn_ffi_resolve_all", 1), true},
	}
	for _, tc := range cases {
		err := checkAndroidVpnJniSources(tc.kt, tc.c)
		gotErr := err != nil
		if gotErr != tc.wantErr {
			return fmt.Errorf("android JNI selftest %s: gotErr=%t wantErr=%t (err=%v)", tc.name, gotErr, tc.wantErr, err)
		}
		fmt.Fprintf(w, "%-30s err=%-5t want=%-5t ok\n", tc.name, gotErr, tc.wantErr)
	}
	fmt.Fprintf(w, "android JNI selftest: %d/%d cases pass\n", len(cases), len(cases))
	return nil
}

func writeFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
