package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	RuleWallclockSleep = "wallclock_sleep"
	RuleExecNoCtx      = "exec_no_ctx"

	exemptWallclockSleep = "wallclock-sleep"
	exemptExecDetached   = "exec-detached"
)

var (
	// globalSkipDirs are skipped across all rules when encountered under root.
	globalSkipDirs = map[string]bool{
		".git":         true,
		"vendor":       true,
		"testdata":     true,
		"node_modules": true,
		"build":        true,
		".dart_tool":   true,
		"dist":         true,
	}

	sunsetExts = map[string]bool{
		".go":    true,
		".dart":  true,
		".swift": true,
		".kt":    true,
		".ts":    true,
		".tsx":   true,
		".sh":    true,
	}

	sunsetRe = regexp.MustCompile(`(?i)\bsunset\(([^)]*)\)`)
)

// SunsetError describes an expired or malformed dated expiry comment.
type SunsetError struct {
	File    string
	Line    int
	Message string
}

// ScanResult holds all unexempt rule hits and expiry errors discovered in a repo.
type ScanResult struct {
	// Violations[rule][relPath] holds sorted line numbers of unexempt calls.
	Violations   map[string]map[string][]int
	SunsetErrors []SunsetError
}

func scanRepo(root string, asOfUTC time.Time) (*ScanResult, error) {
	res := &ScanResult{
		Violations: map[string]map[string][]int{
			RuleWallclockSleep: {},
			RuleExecNoCtx:      {},
		},
	}

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		if d.IsDir() {
			if globalSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}

		relOS, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)

		checkWallclock := shouldCheckWallclockSleep(rel)
		checkExec := shouldCheckExecNoCtx(rel)
		checkSunset := shouldCheckSunset(rel)
		if !checkWallclock && !checkExec && !checkSunset {
			return nil
		}

		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		var (
			fset  *token.FileSet
			file  *ast.File
			lines []string
		)
		parseGo := func() error {
			if file != nil {
				return nil
			}
			fset = token.NewFileSet()
			var perr error
			file, perr = parser.ParseFile(fset, rel, src, parser.ParseComments)
			if perr != nil {
				return fmt.Errorf("parse %s: %w", rel, perr)
			}
			lines = strings.Split(string(src), "\n")
			return nil
		}

		if checkWallclock && bytes.Contains(src, []byte("Sleep")) {
			if err := parseGo(); err != nil {
				return err
			}
			if hits := findWallclockSleeps(fset, file, lines); len(hits) > 0 {
				res.Violations[RuleWallclockSleep][rel] = hits
			}
		}

		if checkExec && bytes.Contains(src, []byte("Command")) {
			if err := parseGo(); err != nil {
				return err
			}
			if hits := findExecNoCtx(fset, file, lines); len(hits) > 0 {
				res.Violations[RuleExecNoCtx][rel] = hits
			}
		}

		if checkSunset && containsASCIICaseInsensitive(src, "sunset(") {
			errs := scanSunsetFile(rel, src, asOfUTC)
			res.SunsetErrors = append(res.SunsetErrors, errs...)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(res.SunsetErrors, func(i, j int) bool {
		if res.SunsetErrors[i].File != res.SunsetErrors[j].File {
			return res.SunsetErrors[i].File < res.SunsetErrors[j].File
		}
		if res.SunsetErrors[i].Line != res.SunsetErrors[j].Line {
			return res.SunsetErrors[i].Line < res.SunsetErrors[j].Line
		}
		return res.SunsetErrors[i].Message < res.SunsetErrors[j].Message
	})

	return res, nil
}

func shouldCheckWallclockSleep(rel string) bool {
	if !strings.HasSuffix(rel, "_test.go") {
		return false
	}
	if strings.HasPrefix(rel, "flutter/") {
		return false
	}
	return true
}

func shouldCheckExecNoCtx(rel string) bool {
	if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
		return false
	}
	return strings.HasPrefix(rel, "cmd/") || strings.HasPrefix(rel, "internal/")
}

func shouldCheckSunset(rel string) bool {
	if strings.HasSuffix(rel, ".g.dart") {
		return false
	}
	if strings.HasPrefix(rel, "scripts/checkratchets/") && strings.HasSuffix(rel, "_test.go") {
		return false
	}
	return sunsetExts[filepath.Ext(rel)]
}

func importNames(file *ast.File, targetPath, defaultName string) (aliases map[string]bool, dot bool) {
	aliases = make(map[string]bool)
	for _, imp := range file.Imports {
		val, err := strconv.Unquote(imp.Path.Value)
		if err != nil || val != targetPath {
			continue
		}
		if imp.Name == nil {
			aliases[defaultName] = true
			continue
		}
		switch imp.Name.Name {
		case "_":
			// blank import does not expose symbols
		case ".":
			dot = true
		default:
			aliases[imp.Name.Name] = true
		}
	}
	return aliases, dot
}

func isCallTo(call *ast.CallExpr, aliases map[string]bool, dot bool, fnNames ...string) bool {
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		ident, ok := fun.X.(*ast.Ident)
		if !ok || !aliases[ident.Name] {
			return false
		}
		for _, name := range fnNames {
			if fun.Sel.Name == name {
				return true
			}
		}
	case *ast.Ident:
		if !dot {
			return false
		}
		for _, name := range fnNames {
			if fun.Name == name {
				return true
			}
		}
	}
	return false
}

// findWallclockSleeps finds unexempt time.Sleep calls outside synctest.Run and
// synctest.Test lexical closures.
func findWallclockSleeps(fset *token.FileSet, file *ast.File, lines []string) []int {
	timeAliases, timeDot := importNames(file, "time", "time")
	if len(timeAliases) == 0 && !timeDot {
		return nil
	}
	synctestAliases, synctestDot := importNames(file, "testing/synctest", "synctest")
	hasSynctest := len(synctestAliases) > 0 || synctestDot

	var (
		hits          []int
		synctestDepth int
		stack         []bool
	)
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			if len(stack) > 0 {
				if stack[len(stack)-1] {
					synctestDepth--
				}
				stack = stack[:len(stack)-1]
			}
			return false
		}

		enters := false
		if call, ok := n.(*ast.CallExpr); ok {
			if hasSynctest && isCallTo(call, synctestAliases, synctestDot, "Run", "Test") {
				enters = true
				synctestDepth++
			} else if synctestDepth == 0 && isCallTo(call, timeAliases, timeDot, "Sleep") {
				startLine := fset.Position(call.Pos()).Line
				endLine := fset.Position(call.End()).Line
				if !isExemptByComment(fset, file, lines, startLine, endLine, exemptWallclockSleep) {
					hits = append(hits, startLine)
				}
			}
		}
		stack = append(stack, enters)
		return true
	})

	sort.Ints(hits)
	return hits
}

// isBuildIgnore reports whether file carries a standalone //go:build ignore
// (or legacy // +build ignore) directive before its package clause.
// Standalone codegen tools marked ignore are excluded from exec_no_ctx.
func isBuildIgnore(file *ast.File) bool {
	for _, cg := range file.Comments {
		if cg.Pos() >= file.Package {
			break
		}
		for _, c := range cg.List {
			trimmed := strings.TrimSpace(c.Text)
			if trimmed == "//go:build ignore" || trimmed == "// +build ignore" {
				return true
			}
		}
	}
	return false
}

// findExecNoCtx finds unexempt exec.Command calls in production Go files.
// Standalone //go:build ignore codegen tools are skipped.
func findExecNoCtx(fset *token.FileSet, file *ast.File, lines []string) []int {
	if isBuildIgnore(file) {
		return nil
	}
	execAliases, execDot := importNames(file, "os/exec", "exec")
	if len(execAliases) == 0 && !execDot {
		return nil
	}

	var hits []int
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if isCallTo(call, execAliases, execDot, "Command") {
			startLine := fset.Position(call.Pos()).Line
			endLine := fset.Position(call.End()).Line
			if !isExemptByComment(fset, file, lines, startLine, endLine, exemptExecDetached) {
				hits = append(hits, startLine)
			}
		}
		return true
	})

	sort.Ints(hits)
	return hits
}

func isExemptByComment(fset *token.FileSet, file *ast.File, lines []string, startLine, endLine int, directive string) bool {
	for _, cg := range file.Comments {
		cgEndLine := fset.Position(cg.End()).Line
		if cgEndLine < startLine-1 {
			continue
		}
		cgStartLine := fset.Position(cg.Pos()).Line
		if cgStartLine > endLine {
			break
		}

		// Inline comment on the call line(s).
		for _, c := range cg.List {
			cLine := fset.Position(c.Pos()).Line
			if cLine >= startLine && cLine <= endLine && hasExemptionDirective(c.Text, directive) {
				return true
			}
		}

		// Immediately preceding comment-only line (or contiguous comment block
		// ending directly on startLine - 1).
		if cgEndLine == startLine-1 {
			for _, c := range cg.List {
				cLine := fset.Position(c.Pos()).Line
				if isCommentOnlyLine(lines, cLine) && hasExemptionDirective(c.Text, directive) {
					return true
				}
			}
		}
	}
	return false
}

func isCommentOnlyLine(lines []string, lineNum int) bool {
	if lineNum < 1 || lineNum > len(lines) {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(lines[lineNum-1]), "//")
}

func hasExemptionDirective(commentText, directive string) bool {
	if !strings.HasPrefix(commentText, "//") {
		return false
	}
	body := strings.TrimSpace(strings.TrimPrefix(commentText, "//"))
	prefix := directive + ":"
	if !strings.HasPrefix(body, prefix) {
		return false
	}
	return strings.TrimSpace(strings.TrimPrefix(body, prefix)) != ""
}

type commentLine struct {
	line int
	text string
}

func scanSunsetFile(rel string, src []byte, asOfUTC time.Time) []SunsetError {
	var comments []commentLine
	ext := filepath.Ext(rel)
	switch ext {
	case ".go":
		comments = extractGoComments(rel, src)
	case ".sh":
		comments = extractShellComments(src)
	default:
		comments = extractCStyleComments(src, ext)
	}

	var errs []SunsetError
	for _, cl := range comments {
		matches := sunsetRe.FindAllStringSubmatch(cl.text, -1)
		for _, m := range matches {
			arg := m[1]
			date, ok := parseStrictDate(arg)
			if !ok {
				errs = append(errs, SunsetError{
					File:    rel,
					Line:    cl.line,
					Message: fmt.Sprintf("invalid sunset date %q (expected YYYY-MM-DD)", arg),
				})
				continue
			}
			if date.Before(asOfUTC) {
				snippet := cleanCommentSnippet(cl.text)
				errs = append(errs, SunsetError{
					File:    rel,
					Line:    cl.line,
					Message: fmt.Sprintf("sunset expired on %s: %s", arg, snippet),
				})
			}
		}
	}
	return errs
}

func cleanCommentSnippet(text string) string {
	s := strings.TrimSpace(text)
	for _, p := range []string{"///", "//", "/*", "*/", "#", "*"} {
		if strings.HasPrefix(s, p) {
			s = strings.TrimSpace(strings.TrimPrefix(s, p))
		}
	}
	s = strings.TrimSpace(strings.TrimSuffix(s, "*/"))
	return s
}

func parseStrictDate(s string) (time.Time, bool) {
	if len(s) != 10 {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, false
	}
	if t.Format("2006-01-02") != s {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func extractGoComments(rel string, src []byte) []commentLine {
	fset := token.NewFileSet()
	tf := fset.AddFile(rel, fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(tf, src, nil, scanner.ScanComments)

	var out []commentLine
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok != token.COMMENT {
			continue
		}
		baseLine := tf.Line(pos)
		if !strings.Contains(lit, "\n") {
			out = append(out, commentLine{line: baseLine, text: lit})
			continue
		}
		for i, part := range strings.Split(lit, "\n") {
			out = append(out, commentLine{line: baseLine + i, text: part})
		}
	}
	return out
}

func extractCStyleComments(src []byte, ext string) []commentLine {
	nestedBlock := ext == ".swift" || ext == ".kt"
	allowBacktick := ext == ".ts" || ext == ".tsx"
	allowTripleDouble := ext == ".dart" || ext == ".swift" || ext == ".kt"
	allowTripleSingle := ext == ".dart"
	allowDartRaw := ext == ".dart"

	var out []commentLine
	n := len(src)
	line := 1

	for i := 0; i < n; {
		c := src[i]
		if c == '\n' {
			line++
			i++
			continue
		}

		// Line comment: // ...
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			for i < n && src[i] != '\n' {
				i++
			}
			out = append(out, commentLine{line: line, text: string(src[start:i])})
			continue
		}

		// Block comment: /* ... */
		if c == '/' && i+1 < n && src[i+1] == '*' {
			depth := 1
			lineStart := i
			i += 2
			for i < n && depth > 0 {
				if src[i] == '\n' {
					out = append(out, commentLine{line: line, text: string(src[lineStart:i])})
					line++
					i++
					lineStart = i
					continue
				}
				if nestedBlock && src[i] == '/' && i+1 < n && src[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			if lineStart < i {
				out = append(out, commentLine{line: line, text: string(src[lineStart:i])})
			}
			continue
		}

		// Dart raw strings: r"...", r'...', r"""...""", r'''...'''
		if allowDartRaw && c == 'r' && i+1 < n && (src[i+1] == '"' || src[i+1] == '\'') &&
			(i == 0 || !isIdentByte(src[i-1])) {
			q := src[i+1]
			i += 2
			if i+1 < n && src[i] == q && src[i+1] == q {
				i += 2
				for i < n {
					if src[i] == '\n' {
						line++
						i++
						continue
					}
					if src[i] == q && i+2 < n && src[i+1] == q && src[i+2] == q {
						i += 3
						break
					}
					i++
				}
			} else {
				for i < n && src[i] != q && src[i] != '\n' {
					i++
				}
				if i < n && src[i] == q {
					i++
				}
			}
			continue
		}

		// Triple-quoted strings: """...""" or '''...'''
		if (c == '"' && allowTripleDouble || c == '\'' && allowTripleSingle) &&
			i+2 < n && src[i+1] == c && src[i+2] == c {
			q := c
			i += 3
			for i < n {
				if src[i] == '\n' {
					line++
					i++
					continue
				}
				if src[i] == '\\' && i+1 < n {
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if src[i] == q && i+2 < n && src[i+1] == q && src[i+2] == q {
					i += 3
					break
				}
				i++
			}
			continue
		}

		// Single-line double or single quoted strings (reset on \n).
		if c == '"' || c == '\'' {
			q := c
			i++
			for i < n && src[i] != '\n' {
				if src[i] == '\\' && i+1 < n {
					if src[i+1] == '\n' {
						break
					}
					i += 2
					continue
				}
				if src[i] == q {
					i++
					break
				}
				i++
			}
			continue
		}

		// Backtick template literal in TS/TSX.
		if allowBacktick && c == '`' {
			i++
			for i < n {
				if src[i] == '\n' {
					line++
					i++
					continue
				}
				if src[i] == '\\' && i+1 < n {
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if src[i] == '`' {
					i++
					break
				}
				i++
			}
			continue
		}

		i++
	}
	return out
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func extractShellComments(src []byte) []commentLine {
	var out []commentLine
	n := len(src)
	line := 1
	atWordStart := true

	for i := 0; i < n; {
		c := src[i]
		switch c {
		case '\n':
			line++
			atWordStart = true
			i++
		case ' ', '\t', '\r', ';', '&', '|', '(':
			atWordStart = true
			i++
		case '\\':
			i++
			if i < n {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			atWordStart = false
		case '\'':
			i++
			for i < n && src[i] != '\'' {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if i < n {
				i++
			}
			atWordStart = false
		case '"':
			i++
			for i < n && src[i] != '"' {
				if src[i] == '\\' && i+1 < n {
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if i < n {
				i++
			}
			atWordStart = false
		case '#':
			if atWordStart {
				start := i
				for i < n && src[i] != '\n' {
					i++
				}
				out = append(out, commentLine{line: line, text: string(src[start:i])})
				continue
			}
			atWordStart = false
			i++
		default:
			atWordStart = false
			i++
		}
	}
	return out
}

func containsASCIICaseInsensitive(haystack []byte, needleLower string) bool {
	nlen := len(needleLower)
	if nlen == 0 {
		return true
	}
	if len(haystack) < nlen {
		return false
	}
	limit := len(haystack) - nlen
	first := needleLower[0]
	for i := 0; i <= limit; i++ {
		b := haystack[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != first {
			continue
		}
		match := true
		for j := 1; j < nlen; j++ {
			c := haystack[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != needleLower[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
