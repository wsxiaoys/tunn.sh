//go:build ignore

// gen_exports.go extracts every cgo `//export tunn_*` symbol and its C
// signature from cmd/libtunn/export.go, regenerates the derived iOS linker
// files and Dart FFI bindings:
//   - flutter/ios/Runner/tunn-exports.txt
//   - flutter/ios/Flutter/TunnExports.xcconfig
//   - flutter/lib/core/native/tunn_ffi_bindings.g.dart
//
// and validates the hand-written native FFI declarations against export.go:
//   - flutter/ios/PacketTunnel/PacketTunnelProvider.swift (@_silgen_name)
//   - flutter/android/app/src/main/cpp/tunn_vpn_jni.c (typedefs + dlsym)
//
// Run via `make ffi-exports` or `go generate ./cmd/libtunn`.
// Pass `-check` to verify all generated files and native Swift/JNI bindings
// match export.go without modifying any files.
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
	Kind   string
	Native string
	Dart   string
}

type exportedFunc struct {
	Name   string
	Params []cgoType
	Return cgoType
}

func main() {
	check := flag.Bool("check", false, "verify generated files and native Swift/JNI bindings match export.go without modifying them")
	selftest := flag.Bool("selftest", false, "run gen_exports' own unit checks (build-tag predicate and native binding validators) and exit")
	swiftPath := flag.String("swift", "", "override path to PacketTunnelProvider.swift for native binding validation")
	jniPath := flag.String("jni", "", "override path to tunn_vpn_jni.c for native binding validation")
	flag.Parse()

	if *selftest {
		if err := runBuildTagPredicateSelftest(os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "gen_exports: %v\n", err)
			os.Exit(1)
		}
		if err := runNativeBindingsSelftest(os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "gen_exports: %v\n", err)
			os.Exit(1)
		}
		return
	}

	exports, err := extractExports(".")
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen_exports: %v\n", err)
		os.Exit(1)
	}

	syms := make([]string, len(exports))
	for i, exp := range exports {
		syms[i] = exp.Name
	}

	repoRoot := filepath.Join("..", "..")
	swiftFile := *swiftPath
	if swiftFile == "" {
		swiftFile = filepath.Join(repoRoot, "flutter", "ios", "PacketTunnel", "PacketTunnelProvider.swift")
	}
	jniFile := *jniPath
	if jniFile == "" {
		jniFile = filepath.Join(repoRoot, "flutter", "android", "app", "src", "main", "cpp", "tunn_vpn_jni.c")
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
		nativeDrifts := validateNativeBindingFiles(exports, swiftFile, jniFile)

		if len(drifted) > 0 {
			fmt.Fprintln(os.Stderr, "gen_exports: generated files are out of date (run `make ffi-exports`):")
			for _, msg := range drifted {
				fmt.Fprintf(os.Stderr, "  - %s\n", msg)
			}
		}
		if len(nativeDrifts) > 0 {
			fmt.Fprintln(os.Stderr, "gen_exports: native FFI bindings drifted from cmd/libtunn/export.go (update the native declarations to match export.go):")
			for _, msg := range nativeDrifts {
				fmt.Fprintf(os.Stderr, "  - %s\n", msg)
			}
		}
		if len(drifted) > 0 || len(nativeDrifts) > 0 {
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
	if nativeDrifts := validateNativeBindingFiles(exports, swiftFile, jniFile); len(nativeDrifts) > 0 {
		fmt.Fprintln(os.Stderr, "gen_exports: native FFI bindings drifted from cmd/libtunn/export.go (update the native declarations to match export.go):")
		for _, msg := range nativeDrifts {
			fmt.Fprintf(os.Stderr, "  - %s\n", msg)
		}
		os.Exit(1)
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
		// A file that requires a build tag no shipped build enables (e.g. the
		// test-only tunn_dart_selftest seam, or `ignore`) cannot contribute a
		// shipped export — its //export directives are deliberately not part
		// of export.go's SSOT surface. Files gated only on tags a shipped
		// build *does* enable (cgo, GOOS/GOARCH such as darwin/ios/android,
		// release tags) stay in scope, so a stray //export in one still trips
		// the guard below.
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
//
// The shipped libtunn builds (the macOS dylib, iOS, Android and the desktop
// shared libraries) all enable cgo and never enable the explicit opt-in tags
// tunn_dart_selftest or ignore, but they may enable any GOOS/GOARCH/release
// tag. A file is therefore out of scope only when its constraint is
// unsatisfiable with cgo fixed true and those opt-in tags fixed false — the
// remaining tags are left free, and if any assignment to them satisfies the
// constraint the file is a shipped candidate that stays under the caller's
// SSOT guard. A stray //export in a file gated on cgo or a platform tag
// (darwin, ios, android, linux, arm64, …) is thus still rejected.
func excludedFromShippedBuilds(f *ast.File) bool {
	// Build constraints are only valid before the package clause; a later
	// //go:build line is an ordinary comment and must not be honoured.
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
				// Unparsable constraint: keep the file in scope (guard fires).
				return false
			}
			return !couldBeShipped(expr)
		}
	}
	return false
}

// shrunkBuildTags are the tags whose value is fixed when deciding whether a
// constraint can be met by a shipped build: a shipped build always sets cgo and
// never sets the explicit non-shipped opt-ins.
var shrunkBuildTags = map[string]bool{
	"cgo":                true,
	"tunn_dart_selftest": false,
	"ignore":             false,
}

// maxFreeBuildTags bounds the brute-force satisfiability search. Real build
// constraints name only a handful of tags; past this bound the generator fails
// closed and leaves the file in scope so a stray //export still errors.
const maxFreeBuildTags = 12

// couldBeShipped reports whether some assignment to expr's free tags satisfies
// it while cgo stays true and tunn_dart_selftest/ignore stay false. It is a
// deliberate over-approximation: the free GOOS/GOARCH tags are treated as
// independently assignable, so a constraint that no real build can satisfy
// (e.g. darwin && linux) still counts as "could be shipped" and the file stays
// under the guard.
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
		// Too many free tags to decide cheaply: fail closed, keep in scope.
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

// runBuildTagPredicateSelftest exercises excludedFromShippedBuilds against a
// table of //go:build constraints, reporting every mismatch. It is driven by
// `go run gen_exports.go -selftest`, which TestGenExportsBuildTagPredicate
// invokes: the predicate lives behind //go:build ignore, so it cannot be unit
// tested in-process.
func runBuildTagPredicateSelftest(w io.Writer) error {
	cases := []struct {
		constraint string
		excluded   bool
	}{
		// Constraints a shipped libtunn build does satisfy stay in scope
		// (excluded=false), so a stray //export in such a file trips the guard.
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

		// Constraints no shipped build can satisfy are out of scope
		// (excluded=true): the shipped builds always set cgo and never the
		// explicit non-shipped opt-ins.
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
	var params []cgoType
	if fn.Type.Params != nil {
		for _, field := range fn.Type.Params.List {
			ct, err := mapCgoType(field.Type)
			if err != nil {
				return exportedFunc{}, fmt.Errorf("%s: //export %s parameter: %w", fset.Position(field.Type.Pos()), sym, err)
			}
			count := len(field.Names)
			if count == 0 {
				count = 1
			}
			for range count {
				params = append(params, ct)
			}
		}
	}

	ret := cgoType{Kind: "void", Native: "Void", Dart: "void"}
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
				return cgoType{Kind: "char*", Native: "Pointer<Utf8>", Dart: "Pointer<Utf8>"}, nil
			case "uint8_t":
				return cgoType{Kind: "uint8_t*", Native: "Pointer<Uint8>", Dart: "Pointer<Uint8>"}, nil
			}
		}
	case *ast.SelectorExpr:
		if pkg, sel, ok := selectorName(t); ok {
			switch pkg {
			case "C":
				switch sel {
				case "int":
					return cgoType{Kind: "int", Native: "Int", Dart: "int"}, nil
				case "uint":
					return cgoType{Kind: "uint", Native: "UnsignedInt", Dart: "int"}, nil
				case "int32_t":
					return cgoType{Kind: "int32_t", Native: "Int32", Dart: "int"}, nil
				case "int64_t":
					return cgoType{Kind: "int64_t", Native: "Int64", Dart: "int"}, nil
				case "uint64_t":
					return cgoType{Kind: "uint64_t", Native: "Uint64", Dart: "int"}, nil
				case "tunn_protect_fd_fn":
					return cgoType{
						Kind:   "fn(int)->int",
						Native: "Pointer<NativeFunction<Int Function(Int)>>",
						Dart:   "Pointer<NativeFunction<Int Function(Int)>>",
					}, nil
				case "tunn_tun_status_fn":
					return cgoType{
						Kind:   "fn(char*,char*,char*)->void",
						Native: "Pointer<NativeFunction<Void Function(Pointer<Utf8>, Pointer<Utf8>, Pointer<Utf8>)>>",
						Dart:   "Pointer<NativeFunction<Void Function(Pointer<Utf8>, Pointer<Utf8>, Pointer<Utf8>)>>",
					}, nil
				}
			case "unsafe":
				if sel == "Pointer" {
					return cgoType{Kind: "void*", Native: "Pointer<Void>", Dart: "Pointer<Void>"}, nil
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
			if p.Native == "Pointer<Utf8>" || p.Dart == "Pointer<Utf8>" {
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
			nativeParams[i] = p.Native
			dartParams[i] = p.Dart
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

func writeFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// --- Native FFI binding validation (iOS Swift & Android JNI C) ---

func validateNativeBindingFiles(exports []exportedFunc, swiftPath, jniPath string) []string {
	var errs []string
	if swiftData, err := os.ReadFile(swiftPath); err != nil {
		errs = append(errs, fmt.Sprintf("%s: %v", swiftPath, err))
	} else {
		errs = append(errs, validateSwiftBindings(swiftPath, string(swiftData), exports)...)
	}
	if jniData, err := os.ReadFile(jniPath); err != nil {
		errs = append(errs, fmt.Sprintf("%s: %v", jniPath, err))
	} else {
		errs = append(errs, validateJniCBindings(jniPath, string(jniData), exports)...)
	}
	return errs
}

func exportsByName(exports []exportedFunc) map[string]exportedFunc {
	m := make(map[string]exportedFunc, len(exports))
	for _, exp := range exports {
		m[exp.Name] = exp
	}
	return m
}

func lineAt(src string, offset int) int {
	if offset < 0 {
		return 1
	}
	if offset > len(src) {
		offset = len(src)
	}
	return 1 + strings.Count(src[:offset], "\n")
}

// stripComments replaces // and /* ... */ comments with spaces while preserving
// newlines (so byte offsets map to exact original line numbers) and string
// literals. When nestedBlock is true (Swift), nested /* ... */ comments are
// tracked; when false (C), single-quoted character literals are also preserved.
func stripComments(src string, nestedBlock bool) string {
	out := make([]byte, len(src))
	i := 0
	for i < len(src) {
		ch := src[i]
		if ch == '"' {
			out[i] = ch
			i++
			for i < len(src) {
				c := src[i]
				out[i] = c
				i++
				if c == '\\' && i < len(src) {
					out[i] = src[i]
					i++
					continue
				}
				if c == '"' {
					break
				}
			}
			continue
		}
		if !nestedBlock && ch == '\'' {
			out[i] = ch
			i++
			for i < len(src) {
				c := src[i]
				out[i] = c
				i++
				if c == '\\' && i < len(src) {
					out[i] = src[i]
					i++
					continue
				}
				if c == '\'' {
					break
				}
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				out[i] = ' '
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
			out[i] = ' '
			out[i+1] = ' '
			i += 2
			depth := 1
			for i < len(src) && depth > 0 {
				if nestedBlock && src[i] == '/' && i+1 < len(src) && src[i+1] == '*' {
					out[i] = ' '
					out[i+1] = ' '
					i += 2
					depth++
					continue
				}
				if src[i] == '*' && i+1 < len(src) && src[i+1] == '/' {
					out[i] = ' '
					out[i+1] = ' '
					i += 2
					depth--
					continue
				}
				if src[i] == '\n' {
					out[i] = '\n'
				} else {
					out[i] = ' '
				}
				i++
			}
			continue
		}
		out[i] = ch
		i++
	}
	return string(out)
}

func splitTopLevel(s string, sep byte) []string {
	var parts []string
	paren, angle, bracket := 0, 0, 0
	start := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '-' && i+1 < len(s) && s[i+1] == '>' {
			i++
			continue
		}
		switch ch {
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		case '<':
			angle++
		case '>':
			if angle > 0 {
				angle--
			}
		case '[':
			bracket++
		case ']':
			if bracket > 0 {
				bracket--
			}
		default:
			if ch == sep && paren == 0 && angle == 0 && bracket == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func findMatchingParen(s string, openIdx int) int {
	if openIdx < 0 || openIdx >= len(s) || s[openIdx] != '(' {
		return -1
	}
	depth := 0
	for i := openIdx; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func indexTopLevel(s string, needle string) int {
	paren, angle, bracket := 0, 0, 0
	for i := 0; i <= len(s)-len(needle); i++ {
		if paren == 0 && angle == 0 && bracket == 0 && strings.HasPrefix(s[i:], needle) {
			return i
		}
		ch := s[i]
		if ch == '-' && i+1 < len(s) && s[i+1] == '>' {
			i++
			continue
		}
		switch ch {
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		case '<':
			angle++
		case '>':
			if angle > 0 {
				angle--
			}
		case '[':
			bracket++
		case ']':
			if bracket > 0 {
				bracket--
			}
		}
	}
	return -1
}

// --- iOS Swift (@_silgen_name) validation ---

type swiftSilgenDecl struct {
	Symbol    string
	Line      int
	ParamsRaw []string
	ReturnRaw string
}

var (
	reSwiftTypealias = regexp.MustCompile(`\btypealias\s+([A-Za-z_][A-Za-z0-9_]*)\s*=`)
	reSwiftSilgen    = regexp.MustCompile(`@_silgen_name\s*\(\s*"([^"]+)"\s*\)`)
	reSwiftFuncHead  = regexp.MustCompile(`^(?:(?:private|fileprivate|internal|public|open|static|nonisolated|@discardableResult)\s+)*func\s+[A-Za-z_][A-Za-z0-9_]*\s*\(`)
)

func parseSwiftTypealiases(clean string) map[string]string {
	aliases := make(map[string]string)
	matches := reSwiftTypealias.FindAllStringSubmatchIndex(clean, -1)
	for _, m := range matches {
		name := clean[m[2]:m[3]]
		rhs := scanSwiftTypeExpr(clean, m[1])
		if rhs != "" {
			aliases[name] = rhs
		}
	}
	return aliases
}

func scanSwiftTypeExpr(s string, start int) string {
	i := start
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	exprStart := i
	paren, angle, bracket := 0, 0, 0
	for i < len(s) {
		ch := s[i]
		if ch == '-' && i+1 < len(s) && s[i+1] == '>' {
			i += 2
			continue
		}
		switch ch {
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		case '<':
			angle++
		case '>':
			if angle > 0 {
				angle--
			}
		case '[':
			bracket++
		case ']':
			if bracket > 0 {
				bracket--
			}
		case ';', '{':
			if paren == 0 && angle == 0 && bracket == 0 {
				return strings.TrimSpace(s[exprStart:i])
			}
		case '\n':
			if paren == 0 && angle == 0 && bracket == 0 {
				cur := strings.TrimSpace(s[exprStart:i])
				if cur == "" || strings.HasSuffix(cur, "->") || strings.HasSuffix(cur, "=") || strings.HasSuffix(cur, "@convention(c)") {
					i++
					continue
				}
				j := i + 1
				for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
					j++
				}
				if j+1 < len(s) && s[j] == '-' && s[j+1] == '>' {
					i++
					continue
				}
				return cur
			}
		}
		i++
	}
	return strings.TrimSpace(s[exprStart:])
}

func parseSwiftSilgenDecls(clean string) ([]swiftSilgenDecl, []string) {
	var decls []swiftSilgenDecl
	var errs []string

	matches := reSwiftSilgen.FindAllStringSubmatchIndex(clean, -1)
	for _, m := range matches {
		sym := clean[m[2]:m[3]]
		line := lineAt(clean, m[0])
		rest := clean[m[1]:]
		trimLead := len(rest) - len(strings.TrimLeft(rest, " \t\r\n"))
		headStart := m[1] + trimLead
		loc := reSwiftFuncHead.FindStringIndex(clean[headStart:])
		if loc == nil {
			errs = append(errs, fmt.Sprintf("line %d: @_silgen_name(%q) is not followed by a Swift func declaration", line, sym))
			continue
		}
		openParen := headStart + loc[1] - 1
		closeParen := findMatchingParen(clean, openParen)
		if closeParen < 0 {
			errs = append(errs, fmt.Sprintf("line %d: @_silgen_name(%q): unterminated parameter list", line, sym))
			continue
		}

		paramsBody := strings.TrimSpace(clean[openParen+1 : closeParen])
		var paramsRaw []string
		if paramsBody != "" {
			for _, rawParam := range splitTopLevel(paramsBody, ',') {
				p := strings.TrimSpace(rawParam)
				if p == "" {
					continue
				}
				colon := indexTopLevel(p, ":")
				if colon < 0 {
					errs = append(errs, fmt.Sprintf("line %d: %s: malformed Swift parameter %q (missing ':')", line, sym, p))
					continue
				}
				typePart := strings.TrimSpace(p[colon+1:])
				if eq := indexTopLevel(typePart, "="); eq >= 0 {
					typePart = strings.TrimSpace(typePart[:eq])
				}
				paramsRaw = append(paramsRaw, typePart)
			}
		}

		retRaw := "Void"
		afterParen := closeParen + 1
		for afterParen < len(clean) && (clean[afterParen] == ' ' || clean[afterParen] == '\t') {
			afterParen++
		}
		if afterParen+1 < len(clean) && clean[afterParen] == '-' && clean[afterParen+1] == '>' {
			retRaw = scanSwiftTypeExpr(clean, afterParen+2)
		}

		decls = append(decls, swiftSilgenDecl{
			Symbol:    sym,
			Line:      line,
			ParamsRaw: paramsRaw,
			ReturnRaw: retRaw,
		})
	}
	return decls, errs
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func swiftKindAllowsOptional(kind string) bool {
	switch kind {
	case "char*", "uint8_t*", "void*":
		return true
	default:
		return strings.HasPrefix(kind, "fn(")
	}
}

func normalizeSwiftType(raw string, aliases map[string]string, visiting map[string]bool) (string, error) {
	return normalizeSwiftTypeInner(raw, aliases, visiting, 0)
}

func normalizeSwiftTypeInner(raw string, aliases map[string]string, visiting map[string]bool, outerOptionalDepth int) (string, error) {
	s := collapseWhitespace(raw)
	if s == "" {
		return "", fmt.Errorf("empty Swift type")
	}

	// Unwrap optional/IUO suffix and matching outer parentheses (keeping "()" as Void),
	// tracking optional depth so nested optionals and optional scalars/Void are rejected.
	// Stop before stripping '?'/'!' on an unparenthesized @convention(c) type, where a
	// trailing '?'/'!' belongs to the return type rather than the function type itself.
	optionalDepth := 0
	for {
		if strings.HasPrefix(s, "@convention") {
			break
		}
		if strings.HasSuffix(s, "?") || strings.HasSuffix(s, "!") {
			optionalDepth++
			s = strings.TrimSpace(s[:len(s)-1])
			continue
		}
		if len(s) > 2 && s[0] == '(' && findMatchingParen(s, 0) == len(s)-1 {
			s = strings.TrimSpace(s[1 : len(s)-1])
			continue
		}
		break
	}

	totalOptional := outerOptionalDepth + optionalDepth
	if totalOptional > 1 {
		return "", fmt.Errorf("nested optional Swift FFI type %q is not C ABI-compatible", raw)
	}

	checkOptional := func(kind string) (string, error) {
		if totalOptional > 0 && !swiftKindAllowsOptional(kind) {
			return "", fmt.Errorf("optional non-pointer Swift FFI type %q (%s) is not C ABI-compatible", raw, kind)
		}
		return kind, nil
	}

	if s == "Void" || s == "()" {
		return checkOptional("void")
	}

	if strings.HasPrefix(s, "@convention") {
		openConv := strings.IndexByte(s, '(')
		closeConv := findMatchingParen(s, openConv)
		if openConv < 0 || closeConv < 0 || strings.TrimSpace(s[openConv+1:closeConv]) != "c" {
			return "", fmt.Errorf("unsupported Swift calling convention in %q (expected @convention(c))", raw)
		}
		rest := strings.TrimSpace(s[closeConv+1:])
		if !strings.HasPrefix(rest, "(") {
			return "", fmt.Errorf("malformed Swift @convention(c) function type %q", raw)
		}
		closeParams := findMatchingParen(rest, 0)
		if closeParams < 0 {
			return "", fmt.Errorf("malformed Swift @convention(c) parameter list in %q", raw)
		}
		paramsBody := strings.TrimSpace(rest[1:closeParams])
		afterParams := strings.TrimSpace(rest[closeParams+1:])
		if !strings.HasPrefix(afterParams, "->") {
			return "", fmt.Errorf("missing '->' return type in Swift @convention(c) type %q", raw)
		}
		retStr := strings.TrimSpace(afterParams[2:])
		retKind, err := normalizeSwiftTypeInner(retStr, aliases, visiting, 0)
		if err != nil {
			return "", err
		}
		var paramKinds []string
		if paramsBody != "" {
			for _, p := range splitTopLevel(paramsBody, ',') {
				p = strings.TrimSpace(p)
				if p == "" {
					continue
				}
				if colon := indexTopLevel(p, ":"); colon >= 0 {
					p = strings.TrimSpace(p[colon+1:])
				}
				pk, err := normalizeSwiftTypeInner(p, aliases, visiting, 0)
				if err != nil {
					return "", err
				}
				paramKinds = append(paramKinds, pk)
			}
		}
		return checkOptional(fmt.Sprintf("fn(%s)->%s", strings.Join(paramKinds, ","), retKind))
	}

	if target, ok := aliases[s]; ok {
		if visiting[s] {
			return "", fmt.Errorf("cyclic Swift typealias %q", s)
		}
		visiting[s] = true
		defer delete(visiting, s)
		return normalizeSwiftTypeInner(target, aliases, visiting, totalOptional)
	}

	compact := strings.ReplaceAll(s, " ", "")
	switch compact {
	case "UnsafePointer<CChar>", "UnsafeMutablePointer<CChar>",
		"UnsafePointer<Int8>", "UnsafeMutablePointer<Int8>":
		return checkOptional("char*")
	case "UnsafePointer<UInt8>", "UnsafeMutablePointer<UInt8>",
		"UnsafePointer<CUnsignedChar>", "UnsafeMutablePointer<CUnsignedChar>":
		return checkOptional("uint8_t*")
	case "UnsafeRawPointer", "UnsafeMutableRawPointer":
		return checkOptional("void*")
	case "Int32":
		return checkOptional("int32_t")
	case "CInt":
		return checkOptional("int")
	case "UInt32":
		return checkOptional("uint32_t")
	case "CUnsignedInt":
		return checkOptional("uint")
	case "Int64":
		return checkOptional("int64_t")
	case "UInt64":
		return checkOptional("uint64_t")
	}

	return "", fmt.Errorf("unsupported Swift FFI type %q", raw)
}

func swiftTypeMatches(gotKind, wantKind string) bool {
	if gotKind == wantKind {
		return true
	}
	if (gotKind == "int32_t" && wantKind == "int") || (gotKind == "int" && wantKind == "int32_t") {
		return true
	}
	if (gotKind == "uint32_t" && wantKind == "uint") || (gotKind == "uint" && wantKind == "uint32_t") {
		return true
	}
	if strings.HasPrefix(gotKind, "fn(") && strings.HasPrefix(wantKind, "fn(") {
		gotParams, gotRet, ok1 := splitFnKind(gotKind)
		wantParams, wantRet, ok2 := splitFnKind(wantKind)
		if !ok1 || !ok2 || len(gotParams) != len(wantParams) {
			return false
		}
		if !swiftTypeMatches(gotRet, wantRet) {
			return false
		}
		for i := range gotParams {
			if !swiftTypeMatches(gotParams[i], wantParams[i]) {
				return false
			}
		}
		return true
	}
	return false
}

func splitFnKind(kind string) (params []string, ret string, ok bool) {
	if !strings.HasPrefix(kind, "fn(") {
		return nil, "", false
	}
	closeIdx := findMatchingParen(kind, 2)
	if closeIdx < 0 || !strings.HasPrefix(kind[closeIdx+1:], "->") {
		return nil, "", false
	}
	pStr := kind[3:closeIdx]
	ret = kind[closeIdx+3:]
	if pStr != "" {
		params = splitTopLevel(pStr, ',')
	}
	return params, ret, true
}

func validateSwiftBindings(path, src string, exports []exportedFunc) []string {
	clean := stripComments(src, true)
	aliases := parseSwiftTypealiases(clean)
	decls, parseErrs := parseSwiftSilgenDecls(clean)

	var errs []string
	for _, pe := range parseErrs {
		errs = append(errs, fmt.Sprintf("%s: %s", path, pe))
	}
	if len(decls) == 0 && len(errs) == 0 {
		return []string{fmt.Sprintf("%s: no @_silgen_name declarations found", path)}
	}

	byName := exportsByName(exports)
	for _, d := range decls {
		exp, ok := byName[d.Symbol]
		if !ok {
			errs = append(errs, fmt.Sprintf("%s:%d: @_silgen_name(%q) does not match any //export symbol in cmd/libtunn/export.go", path, d.Line, d.Symbol))
			continue
		}
		if len(d.ParamsRaw) != len(exp.Params) {
			errs = append(errs, fmt.Sprintf("%s:%d: %s: parameter count mismatch: got %d, want %d", path, d.Line, d.Symbol, len(d.ParamsRaw), len(exp.Params)))
		} else {
			for i, rawParam := range d.ParamsRaw {
				gotKind, err := normalizeSwiftType(rawParam, aliases, map[string]bool{})
				if err != nil {
					errs = append(errs, fmt.Sprintf("%s:%d: %s: parameter %d (%s): %v (export.go expects %s)", path, d.Line, d.Symbol, i+1, rawParam, err, exp.Params[i].Kind))
					continue
				}
				if !swiftTypeMatches(gotKind, exp.Params[i].Kind) {
					errs = append(errs, fmt.Sprintf("%s:%d: %s: parameter %d type mismatch: got %q (%s), want %s", path, d.Line, d.Symbol, i+1, rawParam, gotKind, exp.Params[i].Kind))
				}
			}
		}

		gotRet, err := normalizeSwiftType(d.ReturnRaw, aliases, map[string]bool{})
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s:%d: %s: return type (%s): %v (export.go expects %s)", path, d.Line, d.Symbol, d.ReturnRaw, err, exp.Return.Kind))
		} else if !swiftTypeMatches(gotRet, exp.Return.Kind) {
			errs = append(errs, fmt.Sprintf("%s:%d: %s: return type mismatch: got %q (%s), want %s", path, d.Line, d.Symbol, d.ReturnRaw, gotRet, exp.Return.Kind))
		}
	}
	return errs
}

// --- Android JNI C (typedefs + dlsym) validation ---

type cFuncTypedef struct {
	Name      string
	RetRaw    string
	ParamsRaw []string
	Line      int
}

type cDlsymBinding struct {
	Symbol      string
	TypedefName string
	Line        int
}

var (
	reCTypedef    = regexp.MustCompile(`\btypedef\b`)
	reCStaticVar  = regexp.MustCompile(`\bstatic\s+([A-Za-z_][A-Za-z0-9_]*)\s+([A-Za-z_][A-Za-z0-9_]*)\s*(?:=|;)`)
	reCDlsym      = regexp.MustCompile(`\bdlsym\s*\(\s*[^,]+,\s*"([^"]+)"\s*\)`)
	reCCastSuffix = regexp.MustCompile(`\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*\)\s*$`)
	reCAssignLHS  = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*=\s*$`)
)

func parseCTypedefs(clean string) map[string]cFuncTypedef {
	typedefs := make(map[string]cFuncTypedef)
	locs := reCTypedef.FindAllStringIndex(clean, -1)
	for _, loc := range locs {
		semi := strings.IndexByte(clean[loc[1]:], ';')
		if semi < 0 {
			continue
		}
		stmt := clean[loc[1] : loc[1]+semi]
		ptrOpen := strings.Index(stmt, "(*")
		if ptrOpen < 0 {
			continue
		}
		ptrClose := findMatchingParen(stmt, ptrOpen)
		if ptrClose < 0 {
			continue
		}
		name := strings.TrimSpace(stmt[ptrOpen+2 : ptrClose])
		if name == "" {
			continue
		}
		afterPtr := strings.TrimSpace(stmt[ptrClose+1:])
		if !strings.HasPrefix(afterPtr, "(") {
			continue
		}
		paramsClose := findMatchingParen(afterPtr, 0)
		if paramsClose < 0 {
			continue
		}
		paramsBody := strings.TrimSpace(afterPtr[1:paramsClose])
		var paramsRaw []string
		if paramsBody != "" && paramsBody != "void" {
			for _, p := range splitTopLevel(paramsBody, ',') {
				p = strings.TrimSpace(p)
				if p != "" {
					paramsRaw = append(paramsRaw, p)
				}
			}
		}
		typedefs[name] = cFuncTypedef{
			Name:      name,
			RetRaw:    strings.TrimSpace(stmt[:ptrOpen]),
			ParamsRaw: paramsRaw,
			Line:      lineAt(clean, loc[0]),
		}
	}
	return typedefs
}

func parseCStaticVars(clean string) map[string]string {
	vars := make(map[string]string)
	for _, m := range reCStaticVar.FindAllStringSubmatch(clean, -1) {
		vars[m[2]] = m[1]
	}
	return vars
}

func parseCDlsymBindings(clean string, varTypes map[string]string) ([]cDlsymBinding, []string) {
	var bindings []cDlsymBinding
	var errs []string

	matches := reCDlsym.FindAllStringSubmatchIndex(clean, -1)
	for _, m := range matches {
		sym := clean[m[2]:m[3]]
		line := lineAt(clean, m[0])

		// Inspect the current statement before `dlsym(...)`.
		stmtStart := strings.LastIndexAny(clean[:m[0]], ";{}")
		prefix := clean[stmtStart+1 : m[0]]

		var castType string
		beforeCast := prefix
		if cm := reCCastSuffix.FindStringSubmatchIndex(prefix); cm != nil {
			castType = prefix[cm[2]:cm[3]]
			beforeCast = prefix[:cm[0]]
		}

		var varName, varType string
		if am := reCAssignLHS.FindStringSubmatch(beforeCast); am != nil {
			varName = am[1]
			varType = varTypes[varName]
		}

		var tdName string
		switch {
		case castType != "":
			if varType != "" && varType != castType {
				errs = append(errs, fmt.Sprintf("line %d: dlsym(%q): cast typedef %q does not match variable %s declared type %q", line, sym, castType, varName, varType))
				continue
			}
			tdName = castType
		case varType != "":
			tdName = varType
		default:
			errs = append(errs, fmt.Sprintf("line %d: dlsym(%q): missing function pointer typedef cast or typed variable", line, sym))
			continue
		}

		bindings = append(bindings, cDlsymBinding{
			Symbol:      sym,
			TypedefName: tdName,
			Line:        line,
		})
	}
	return bindings, errs
}

var cTypeKeywords = map[string]bool{
	"const": true, "volatile": true, "restrict": true,
	"signed": true, "unsigned": true,
	"char": true, "short": true, "int": true, "long": true, "void": true,
	"int8_t": true, "uint8_t": true, "int16_t": true, "uint16_t": true,
	"int32_t": true, "uint32_t": true, "int64_t": true, "uint64_t": true,
	"size_t": true, "ssize_t": true, "bool": true, "_Bool": true,
	"float": true, "double": true,
}

func tokenizeCType(s string) ([]string, error) {
	var tokens []string
	i := 0
	for i < len(s) {
		ch := s[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			i++
			continue
		}
		if ch == '*' {
			tokens = append(tokens, "*")
			i++
			continue
		}
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' {
			start := i
			for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= '0' && s[i] <= '9') || s[i] == '_') {
				i++
			}
			tokens = append(tokens, s[start:i])
			continue
		}
		return nil, fmt.Errorf("unexpected token %q in C type %q", string(ch), s)
	}
	return tokens, nil
}

func normalizeCType(raw string, typedefs map[string]cFuncTypedef, visiting map[string]bool) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty C type")
	}

	// Inline function pointer parameter: `Ret (*optName)(Params)`.
	if ptrOpen := strings.Index(s, "(*"); ptrOpen >= 0 {
		ptrClose := findMatchingParen(s, ptrOpen)
		if ptrClose < 0 {
			return "", fmt.Errorf("malformed C function pointer type %q", raw)
		}
		afterPtr := strings.TrimSpace(s[ptrClose+1:])
		if !strings.HasPrefix(afterPtr, "(") {
			return "", fmt.Errorf("malformed C function pointer params in %q", raw)
		}
		paramsClose := findMatchingParen(afterPtr, 0)
		if paramsClose < 0 {
			return "", fmt.Errorf("unterminated C function pointer params in %q", raw)
		}
		retKind, err := normalizeCType(s[:ptrOpen], typedefs, visiting)
		if err != nil {
			return "", err
		}
		paramsBody := strings.TrimSpace(afterPtr[1:paramsClose])
		var paramKinds []string
		if paramsBody != "" && paramsBody != "void" {
			for _, p := range splitTopLevel(paramsBody, ',') {
				pk, err := normalizeCType(p, typedefs, visiting)
				if err != nil {
					return "", err
				}
				paramKinds = append(paramKinds, pk)
			}
		}
		return fmt.Sprintf("fn(%s)->%s", strings.Join(paramKinds, ","), retKind), nil
	}

	tokens, err := tokenizeCType(s)
	if err != nil {
		return "", err
	}
	if len(tokens) == 0 {
		return "", fmt.Errorf("empty C type %q", raw)
	}

	// Strip optional trailing parameter identifier (e.g. `const char *relay` -> `const char *`,
	// `tunn_protect_fd_fn fn` -> `tunn_protect_fd_fn`), while keeping single-token typedef names
	// and built-in type keywords (e.g. `unsigned int`).
	if len(tokens) >= 2 {
		last := tokens[len(tokens)-1]
		if last != "*" && !cTypeKeywords[last] {
			tokens = tokens[:len(tokens)-1]
		}
	}

	var core []string
	for _, tok := range tokens {
		if tok == "const" || tok == "volatile" || tok == "restrict" {
			continue
		}
		core = append(core, tok)
	}
	if len(core) == 0 {
		return "", fmt.Errorf("unsupported C FFI type %q", raw)
	}

	joined := strings.Join(core, " ")
	switch joined {
	case "void":
		return "void", nil
	case "char *":
		return "char*", nil
	case "uint8_t *", "unsigned char *":
		return "uint8_t*", nil
	case "void *":
		return "void*", nil
	case "int", "signed int":
		return "int", nil
	case "unsigned int", "unsigned":
		return "uint", nil
	case "int32_t":
		return "int32_t", nil
	case "uint32_t":
		return "uint32_t", nil
	case "int64_t":
		return "int64_t", nil
	case "uint64_t":
		return "uint64_t", nil
	}

	if len(core) == 1 {
		if td, ok := typedefs[core[0]]; ok {
			if visiting[td.Name] {
				return "", fmt.Errorf("cyclic C typedef %q", td.Name)
			}
			visiting[td.Name] = true
			defer delete(visiting, td.Name)
			retKind, err := normalizeCType(td.RetRaw, typedefs, visiting)
			if err != nil {
				return "", err
			}
			paramKinds := make([]string, len(td.ParamsRaw))
			for i, p := range td.ParamsRaw {
				pk, err := normalizeCType(p, typedefs, visiting)
				if err != nil {
					return "", err
				}
				paramKinds[i] = pk
			}
			return fmt.Sprintf("fn(%s)->%s", strings.Join(paramKinds, ","), retKind), nil
		}
	}

	return "", fmt.Errorf("unsupported C FFI type %q", raw)
}

func validateJniCBindings(path, src string, exports []exportedFunc) []string {
	clean := stripComments(src, false)
	typedefs := parseCTypedefs(clean)
	varTypes := parseCStaticVars(clean)
	bindings, parseErrs := parseCDlsymBindings(clean, varTypes)

	var errs []string
	for _, pe := range parseErrs {
		errs = append(errs, fmt.Sprintf("%s: %s", path, pe))
	}
	if len(bindings) == 0 && len(errs) == 0 {
		return []string{fmt.Sprintf("%s: no dlsym bindings found", path)}
	}

	byName := exportsByName(exports)
	for _, b := range bindings {
		exp, ok := byName[b.Symbol]
		if !ok {
			errs = append(errs, fmt.Sprintf("%s:%d: dlsym(%q) does not match any //export symbol in cmd/libtunn/export.go", path, b.Line, b.Symbol))
			continue
		}
		td, ok := typedefs[b.TypedefName]
		if !ok {
			errs = append(errs, fmt.Sprintf("%s:%d: %s: function pointer typedef %q not found", path, b.Line, b.Symbol, b.TypedefName))
			continue
		}
		if len(td.ParamsRaw) != len(exp.Params) {
			errs = append(errs, fmt.Sprintf("%s:%d: %s (via typedef %s at line %d): parameter count mismatch: got %d, want %d", path, b.Line, b.Symbol, td.Name, td.Line, len(td.ParamsRaw), len(exp.Params)))
		} else {
			for i, rawParam := range td.ParamsRaw {
				gotKind, err := normalizeCType(rawParam, typedefs, map[string]bool{})
				if err != nil {
					errs = append(errs, fmt.Sprintf("%s:%d: %s (via typedef %s at line %d): parameter %d (%s): %v (export.go expects %s)", path, b.Line, b.Symbol, td.Name, td.Line, i+1, rawParam, err, exp.Params[i].Kind))
					continue
				}
				if gotKind != exp.Params[i].Kind {
					errs = append(errs, fmt.Sprintf("%s:%d: %s (via typedef %s at line %d): parameter %d type mismatch: got %q (%s), want %s", path, b.Line, b.Symbol, td.Name, td.Line, i+1, rawParam, gotKind, exp.Params[i].Kind))
				}
			}
		}

		gotRet, err := normalizeCType(td.RetRaw, typedefs, map[string]bool{})
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s:%d: %s (via typedef %s at line %d): return type (%s): %v (export.go expects %s)", path, b.Line, b.Symbol, td.Name, td.Line, td.RetRaw, err, exp.Return.Kind))
		} else if gotRet != exp.Return.Kind {
			errs = append(errs, fmt.Sprintf("%s:%d: %s (via typedef %s at line %d): return type mismatch: got %q (%s), want %s", path, b.Line, b.Symbol, td.Name, td.Line, td.RetRaw, gotRet, exp.Return.Kind))
		}
	}
	return errs
}

// runNativeBindingsSelftest verifies the Swift and JNI C binding parsers and
// drift detectors against valid and synthetic drifted inputs.
func runNativeBindingsSelftest(w io.Writer) error {
	sampleExports := []exportedFunc{
		{
			Name:   "tunn_dial_free",
			Params: []cgoType{{Kind: "char*"}},
			Return: cgoType{Kind: "void"},
		},
		{
			Name:   "tunn_debug_log_clear",
			Params: nil,
			Return: cgoType{Kind: "char*"},
		},
		{
			Name:   "tunn_tun_set_protect_callback",
			Params: []cgoType{{Kind: "fn(int)->int"}},
			Return: cgoType{Kind: "void"},
		},
		{
			Name:   "tunn_tun_set_status_callback",
			Params: []cgoType{{Kind: "fn(char*,char*,char*)->void"}},
			Return: cgoType{Kind: "void"},
		},
		{
			Name:   "tunn_tun_set_transform_callback",
			Params: []cgoType{{Kind: "fn(char*)->char*"}},
			Return: cgoType{Kind: "void"},
		},
		{
			Name:   "tunn_tun_set_default_interface",
			Params: []cgoType{{Kind: "char*"}, {Kind: "uint"}},
			Return: cgoType{Kind: "char*"},
		},
		{
			Name:   "tunn_tun_start",
			Params: []cgoType{{Kind: "int"}, {Kind: "int"}, {Kind: "char*"}},
			Return: cgoType{Kind: "char*"},
		},
	}

	type testCase struct {
		name    string
		kind    string // "swift" or "jni"
		src     string
		wantErr string // empty means expect pass
	}

	cases := []testCase{
		{
			name: "swift/valid",
			kind: "swift",
			src: `
// comment with @_silgen_name("tunn_commented_out")
private typealias TunnTunStatusCallback = @convention(c) (
  UnsafePointer<CChar>?,
  UnsafePointer<CChar>?,
  UnsafePointer<CChar>?
) -> Void

@_silgen_name("tunn_tun_set_status_callback")
private func c_status(_ fn: TunnTunStatusCallback?)

@_silgen_name("tunn_tun_start")
private func c_start(_ fd: Int32, _ mtu: CInt, _ relay: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_tun_set_default_interface")
private func c_iface(_ id: UnsafePointer<CChar>?, _ ifIndex: UInt32) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_debug_log_clear")
private func c_clear() -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_dial_free")
private func c_free(_ ptr: UnsafeMutablePointer<CChar>?)
`,
		},
		{
			name: "swift/unknown-symbol",
			kind: "swift",
			src: `
@_silgen_name("tunn_nonexistent")
private func c_nonexistent()
`,
			wantErr: `does not match any //export symbol`,
		},
		{
			name: "swift/wrong-arg-count",
			kind: "swift",
			src: `
@_silgen_name("tunn_tun_start")
private func c_start(_ fd: Int32, _ mtu: Int32) -> UnsafeMutablePointer<CChar>?
`,
			wantErr: `parameter count mismatch: got 2, want 3`,
		},
		{
			name: "swift/wrong-arg-type-Int-vs-Int32",
			kind: "swift",
			src: `
@_silgen_name("tunn_tun_start")
private func c_start(_ fd: Int, _ mtu: Int32, _ relay: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?
`,
			wantErr: `unsupported Swift FFI type "Int"`,
		},
		{
			name: "swift/wrong-arg-type-Int64-vs-Int32",
			kind: "swift",
			src: `
@_silgen_name("tunn_tun_start")
private func c_start(_ fd: Int64, _ mtu: Int32, _ relay: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?
`,
			wantErr: `parameter 1 type mismatch`,
		},
		{
			name: "swift/wrong-return-type",
			kind: "swift",
			src: `
@_silgen_name("tunn_debug_log_clear")
private func c_clear()
`,
			wantErr: `return type mismatch`,
		},
		{
			name: "swift/wrong-callback-typealias",
			kind: "swift",
			src: `
private typealias BadCallback = @convention(c) (UnsafePointer<CChar>?, Int32) -> Void
@_silgen_name("tunn_tun_set_status_callback")
private func c_status(_ fn: BadCallback?)
`,
			wantErr: `parameter 1 type mismatch`,
		},
		{
			name: "swift/optional-scalar-rejected",
			kind: "swift",
			src: `
@_silgen_name("tunn_tun_start")
private func c_start(_ fd: Int32?, _ mtu: Int32, _ relay: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?
`,
			wantErr: `optional non-pointer Swift FFI type`,
		},
		{
			name: "swift/optional-void-rejected",
			kind: "swift",
			src: `
@_silgen_name("tunn_dial_free")
private func c_free(_ ptr: UnsafeMutablePointer<CChar>?) -> Void?
`,
			wantErr: `optional non-pointer Swift FFI type`,
		},
		{
			name: "swift/double-optional-pointer-rejected",
			kind: "swift",
			src: `
@_silgen_name("tunn_dial_free")
private func c_free(_ ptr: UnsafeMutablePointer<CChar>??)
`,
			wantErr: `nested optional Swift FFI type`,
		},
		{
			name: "swift/double-optional-typealias-rejected",
			kind: "swift",
			src: `
private typealias OptStatusCb = (@convention(c) (UnsafePointer<CChar>?, UnsafePointer<CChar>?, UnsafePointer<CChar>?) -> Void)?
@_silgen_name("tunn_tun_set_status_callback")
private func c_status(_ fn: OptStatusCb?)
`,
			wantErr: `nested optional Swift FFI type`,
		},
		{
			name: "swift/optional-scalar-typealias-rejected",
			kind: "swift",
			src: `
private typealias MyInt32 = Int32
@_silgen_name("tunn_tun_start")
private func c_start(_ fd: MyInt32?, _ mtu: Int32, _ relay: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?
`,
			wantErr: `optional non-pointer Swift FFI type`,
		},
		{
			name: "swift/callback-optional-scalar-return-rejected",
			kind: "swift",
			src: `
@_silgen_name("tunn_tun_set_protect_callback")
private func c_protect(_ fn: @convention(c) (Int32) -> Int32?)
`,
			wantErr: `optional non-pointer Swift FFI type`,
		},
		{
			name: "swift/optional-callback-with-optional-ptr-return-valid",
			kind: "swift",
			src: `
private typealias TransformCb = @convention(c) (UnsafePointer<CChar>?) -> UnsafePointer<CChar>?
@_silgen_name("tunn_tun_set_transform_callback")
private func c_transform_alias(_ fn: TransformCb?)

@_silgen_name("tunn_tun_set_transform_callback")
private func c_transform_inline(_ fn: (@convention(c) (UnsafePointer<CChar>?) -> UnsafePointer<CChar>?)?)
`,
		},
		{
			name:    "swift/empty-file",
			kind:    "swift",
			src:     `// nothing here`,
			wantErr: `no @_silgen_name declarations found`,
		},
		{
			name: "jni/valid",
			kind: "jni",
			src: `
/* commented out dlsym(h, "tunn_commented_out"); */
typedef int (*tunn_protect_fd_fn)(int fd);
typedef void (*tunn_tun_set_protect_callback_fn)(tunn_protect_fd_fn fn);
typedef void (*tunn_tun_status_cb_fn)(const char *id, const char *node, const char *status);
typedef void (*tunn_tun_set_status_callback_fn)(tunn_tun_status_cb_fn fn);
typedef char *(*tunn_tun_start_fn)(int fd, int mtu, const char *relay);
typedef char *(*tunn_debug_log_clear_fn)(void);
typedef void (*tunn_dial_free_fn)(char *c);

static tunn_tun_set_protect_callback_fn g_protect = NULL;
static tunn_tun_set_status_callback_fn g_status = NULL;
static tunn_tun_start_fn g_start = NULL;
static tunn_debug_log_clear_fn g_clear = NULL;
static tunn_dial_free_fn g_free = NULL;

void init(void *h) {
    g_protect = (tunn_tun_set_protect_callback_fn)dlsym(h, "tunn_tun_set_protect_callback");
    g_status = (tunn_tun_set_status_callback_fn)dlsym(h, "tunn_tun_set_status_callback");
    g_start = (tunn_tun_start_fn)dlsym(h, "tunn_tun_start");
    g_clear = (tunn_debug_log_clear_fn)dlsym(h, "tunn_debug_log_clear");
    g_free = (tunn_dial_free_fn)dlsym(h, "tunn_dial_free");
}
`,
		},
		{
			name: "jni/unknown-symbol",
			kind: "jni",
			src: `
typedef void (*tunn_ghost_fn)(void);
void init(void *h) {
    tunn_ghost_fn f = (tunn_ghost_fn)dlsym(h, "tunn_ghost");
}
`,
			wantErr: `does not match any //export symbol`,
		},
		{
			name: "jni/wrong-arg-count",
			kind: "jni",
			src: `
typedef char *(*tunn_tun_start_fn)(int fd, int mtu);
void init(void *h) {
    g_start = (tunn_tun_start_fn)dlsym(h, "tunn_tun_start");
}
`,
			wantErr: `parameter count mismatch: got 2, want 3`,
		},
		{
			name: "jni/wrong-arg-type",
			kind: "jni",
			src: `
typedef char *(*tunn_tun_start_fn)(int64_t fd, int mtu, const char *relay);
void init(void *h) {
    g_start = (tunn_tun_start_fn)dlsym(h, "tunn_tun_start");
}
`,
			wantErr: `parameter 1 type mismatch`,
		},
		{
			name: "jni/wrong-return-type",
			kind: "jni",
			src: `
typedef void (*tunn_tun_start_fn)(int fd, int mtu, const char *relay);
void init(void *h) {
    g_start = (tunn_tun_start_fn)dlsym(h, "tunn_tun_start");
}
`,
			wantErr: `return type mismatch`,
		},
		{
			name: "jni/wrong-callback-typedef",
			kind: "jni",
			src: `
typedef void (*bad_protect_fn)(int fd);
typedef void (*tunn_tun_set_protect_callback_fn)(bad_protect_fn fn);
void init(void *h) {
    g_p = (tunn_tun_set_protect_callback_fn)dlsym(h, "tunn_tun_set_protect_callback");
}
`,
			wantErr: `parameter 1 type mismatch`,
		},
		{
			name: "jni/missing-typedef",
			kind: "jni",
			src: `
void init(void *h) {
    g_free = (missing_typedef_fn)dlsym(h, "tunn_dial_free");
}
`,
			wantErr: `typedef "missing_typedef_fn" not found`,
		},
		{
			name: "jni/cast-var-mismatch",
			kind: "jni",
			src: `
typedef void (*tunn_dial_free_fn)(char *c);
typedef char *(*tunn_debug_log_clear_fn)(void);
static tunn_debug_log_clear_fn g_free = NULL;
void init(void *h) {
    g_free = (tunn_dial_free_fn)dlsym(h, "tunn_dial_free");
}
`,
			wantErr: `does not match variable g_free declared type`,
		},
		{
			name:    "jni/empty-file",
			kind:    "jni",
			src:     `// nothing here`,
			wantErr: `no dlsym bindings found`,
		},
	}

	var failed int
	for _, tc := range cases {
		var errs []string
		switch tc.kind {
		case "swift":
			errs = validateSwiftBindings("synthetic.swift", tc.src, sampleExports)
		case "jni":
			errs = validateJniCBindings("synthetic.c", tc.src, sampleExports)
		default:
			return fmt.Errorf("selftest: unknown kind %q", tc.kind)
		}

		joined := strings.Join(errs, "; ")
		ok := false
		if tc.wantErr == "" {
			ok = len(errs) == 0
		} else {
			ok = strings.Contains(joined, tc.wantErr)
		}
		status := "ok"
		if !ok {
			status = "MISMATCH"
			failed++
		}
		fmt.Fprintf(w, "%-40s %s", tc.name, status)
		if !ok {
			fmt.Fprintf(w, " (got=%q wantErr=%q)", joined, tc.wantErr)
		}
		fmt.Fprintln(w)
	}
	if failed > 0 {
		return fmt.Errorf("native bindings selftest: %d/%d cases failed", failed, len(cases))
	}
	fmt.Fprintf(w, "native bindings selftest: %d/%d cases pass\n", len(cases), len(cases))
	return nil
}
