package sshconfig

import (
	"bytes"
	"os"
	stdpath "path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func FuzzDecodeConfigBytes(f *testing.F) {
	sample := "Host mybox\r\n  # user comment\r\n  HostName 10.0.0.1\r\n"
	f.Add([]byte{})
	f.Add([]byte(sample))
	f.Add(append([]byte{0xEF, 0xBB, 0xBF}, []byte(sample)...))
	f.Add(encodeUTF16(sample, true))
	f.Add(encodeUTF16(sample, false))
	// Invalid / hostile inputs (must fail closed).
	f.Add([]byte{0xFF, 0xFE, 'H'})                               // odd-length UTF-16LE
	f.Add([]byte{0xFE, 0xFF, 0x00, 'H', 0x00})                   // odd-length UTF-16BE
	f.Add([]byte{0xFF, 0xFE, 0x00, 0x00, 'H', 0x00, 0x00, 0x00}) // UTF-32LE / NUL code unit
	f.Add([]byte{0xFE, 0xFF, 0x00, 0x00, 0x00, 'H'})             // UTF-16BE NUL code unit
	f.Add([]byte{'H', 0x00, 'o', 0x00})                          // raw NUL without BOM
	f.Add([]byte{0xEF, 0xBB, 0xBF, 'H', 0x00})                   // UTF-8 BOM + raw NUL
	f.Add([]byte{0xFF, 0xFE, 0x00, 0xD8})                        // unpaired high surrogate

	f.Fuzz(func(t *testing.T, raw []byte) {
		text, transcoded, err := decodeConfigBytes(raw)

		// Check fail-closed invariants for odd-length UTF-16 BOM and raw NUL bytes.
		isUTF16 := bytes.HasPrefix(raw, utf16LEBOM) || bytes.HasPrefix(raw, utf16BEBOM)
		if isUTF16 && len(raw)%2 != 0 && err == nil {
			t.Fatalf("decodeConfigBytes accepted odd-length UTF-16 input len=%d", len(raw))
		}
		if !isUTF16 && bytes.IndexByte(raw, 0) >= 0 && err == nil {
			t.Fatalf("decodeConfigBytes accepted raw NUL byte without UTF-16 BOM")
		}
		if err != nil {
			return
		}

		// Valid decoded text must never contain NUL bytes.
		if strings.IndexByte(text, 0) >= 0 {
			t.Fatalf("decoded config text contains NUL byte: %q", text)
		}
		if isUTF16 && !transcoded {
			t.Fatalf("UTF-16 BOM input did not set transcoded=true")
		}
		if !isUTF16 && transcoded {
			t.Fatalf("non-UTF-16 input set transcoded=true")
		}
		// Re-decoding non-BOM UTF-8 output must round-trip identically without transcoding.
		if !hasBOM([]byte(text)) {
			text2, tr2, err2 := decodeConfigBytes([]byte(text))
			if err2 != nil || tr2 || text2 != text {
				t.Fatalf("re-decode mismatch: (%q, %v, %v) vs %q", text2, tr2, err2, text)
			}
		}
	})
}

func FuzzParseIncludeLine(f *testing.F) {
	seeds := []string{
		"",
		"Include config.d/tunn.conf",
		"  include = \"config.d/tunn.conf\" # trailing comment\r",
		"\tINCLUDE=config.d/*.conf config.d/tunn.conf",
		"Include \"path with spaces/tunn.conf\" other.conf",
		"Include \"a#b/tunn.conf\" # comment",
		"Include \"unclosed quote",
		"Include # only comment",
		"Include",
		"IncludeFoo bar",
		"Host mybox",
		"Include config.d\\tunn.conf",
		"/tmp/dir#1/.ssh/config.d/tunn.conf",
		"=config.d/tunn.conf",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, line string) {
		parsed, ok := parseIncludeLine(line)
		if ok {
			if len(parsed.tokens) == 0 {
				t.Fatalf("parseIncludeLine(%q) returned ok with 0 tokens", line)
			}
			for i := 0; i < len(parsed.indent); i++ {
				if parsed.indent[i] != ' ' && parsed.indent[i] != '\t' {
					t.Fatalf("parseIncludeLine(%q) returned non-whitespace indent %q", line, parsed.indent)
				}
			}
			for _, tok := range parsed.tokens {
				if tok.raw == "" {
					t.Fatalf("parseIncludeLine(%q) returned empty raw token", line)
				}
			}
		}

		// EnsureIncludeFor idempotency on normalized single/multi-line inputs.
		if strings.IndexByte(line, 0) < 0 {
			once := EnsureIncludeFor(line, IncludeLine)
			twice := EnsureIncludeFor(once, IncludeLine)
			if twice != once {
				t.Fatalf("EnsureIncludeFor not idempotent:\ninput: %q\nonce:  %q\ntwice: %q", line, once, twice)
			}
			_, _ = stripIncludeLinesFor("linux", once, IncludeRel)
			_, _ = stripIncludeLinesFor("windows", once, IncludeRel)
		}

		// formatIncludeLine -> parseIncludeLine must round-trip any path without quotes/newlines.
		if !strings.ContainsAny(line, "\r\n\"") {
			clean := stdpath.Clean(strings.ReplaceAll(line, `\`, "/"))
			inc := formatIncludeLine(line)
			p, ok := parseIncludeLine(inc)
			if !ok || len(p.tokens) != 1 || p.tokens[0].value != clean {
				t.Fatalf("formatIncludeLine(%q) = %q did not round-trip (ok=%v tokens=%+v want=%q)",
					line, inc, ok, p.tokens, clean)
			}
		}
	})
}

func FuzzStripBlock(f *testing.F) {
	f.Add("Host alpha\n  HostName 10.0.0.1\n", "Host *.tunn\n  ProxyJump tunn.sh\n", "Host beta\n  HostName 10.0.0.2\n")
	f.Add("Host alpha # "+BlockStart+"\n  HostName 10.0.0.1\n", "", "Host beta\n  HostName 10.0.0.2\n")
	f.Add(BlockStart+"\nHost keepme\n  HostName 1.2.3.4\n", "Host *.tunn\n", "")
	f.Add("", "", BlockEnd+"\nHost afterend\n")
	f.Add("Host a\r\n  User u\r\n", "Host *.tunn\r\n", "Host b\r\n")

	hasAnchorLine := func(s string) bool {
		for _, ln := range strings.Split(s, "\n") {
			tr := strings.TrimSpace(ln)
			if tr == BlockStart || tr == BlockEnd {
				return true
			}
		}
		return false
	}

	f.Fuzz(func(t *testing.T, before, inside, after string) {
		// 1. Arbitrary raw text must never panic or loop forever.
		raw := before + "\n" + inside + "\n" + after
		_, _ = stripAllBlocks(raw)
		_, _ = extractBlock(raw)

		// 2. Sentinel user Host stanzas outside line-anchored BlockStart/BlockEnd
		// must survive stripBlock/stripAllBlocks intact.
		const (
			userBefore = "Host fuzz-keep-before\n  HostName before.example"
			userAfter  = "Host fuzz-keep-after\n  HostName after.example"
		)
		if !hasAnchorLine(before) && !hasAnchorLine(after) && !hasAnchorLine(inside) {
			doc := userBefore + "\n" + before + "\n" +
				BlockStart + "\n" + inside + "\n" + BlockEnd + "\n" +
				after + "\n" + userAfter + "\n"
			stripped, removed := stripAllBlocks(doc)
			if !removed {
				t.Fatalf("stripAllBlocks failed to remove valid managed block")
			}
			if !strings.Contains(stripped, userBefore) || !strings.Contains(stripped, userAfter) {
				t.Fatalf("stripAllBlocks ate user Host stanza:\ngot:\n%q", stripped)
			}
			if _, stillHas := stripBlock(stripped); stillHas {
				t.Fatalf("stripAllBlocks left a managed block behind")
			}
		}

		// 3. Non-line-anchored markers (inline in a comment on a Host line) and
		// unclosed BlockStart must never eat user Host stanzas.
		unclosed := userBefore + "\n" + BlockStart + "\n" + userAfter + "\n"
		if got, removed := stripBlock(unclosed); removed || got != unclosed {
			t.Fatalf("stripBlock mutated unclosed BlockStart: removed=%v", removed)
		}
		inlineComment := "Host fuzz-inline # " + BlockStart + "\n  HostName 10.0.0.9\n" + BlockEnd + "\n" + userAfter + "\n"
		if got, removed := stripBlock(inlineComment); removed || got != inlineComment {
			t.Fatalf("stripBlock treated inline comment marker as block anchor: removed=%v", removed)
		}
	})
}

func FuzzSSHConfigInstallRefreshRemove(f *testing.F) {
	userCfg := "Host myserver\n  HostName example.com\n  User alice\n"
	f.Add(uint8(0), []byte{})
	f.Add(uint8(0), []byte("\r"))
	f.Add(uint8(1), []byte(userCfg))
	f.Add(uint8(2), []byte(strings.ReplaceAll(userCfg, "\n", "\r\n")))
	f.Add(uint8(3), append([]byte{0xEF, 0xBB, 0xBF}, []byte(userCfg)...))
	f.Add(uint8(0), encodeUTF16(userCfg, true))
	f.Add(uint8(1), encodeUTF16(userCfg, false))
	f.Add(uint8(0), []byte(userCfg+"\n"+Block("tunn.sh", "22", "~/.ssh/id")))
	f.Add(uint8(1), []byte("Include config.d/tunn.conf other.conf\n\n"+userCfg))
	// Hostile / invalid encodings (must fail closed without mutating disk).
	f.Add(uint8(0), []byte{'H', 'o', 's', 't', 0x00, 'x'})
	f.Add(uint8(1), []byte{0xFF, 0xFE, 'H'})
	f.Add(uint8(2), []byte{0xFE, 0xFF, 0x00, 0x00})
	f.Add(uint8(3), []byte{0xEF, 0xBB, 0xBF, 0x00})

	f.Fuzz(func(t *testing.T, mode uint8, raw []byte) {
		// Keep disk fuzz iterations fast and bounded.
		if len(raw) > 8192 {
			raw = raw[:8192]
		}
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, ".ssh", "config")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		dialMode := (mode & 1) != 0
		idFile := ""
		if (mode & 2) != 0 {
			idFile = "~/.ssh/id_tunn"
		}

		decoded, _, decodeErr := decodeConfigBytes(raw)
		if decodeErr != nil {
			// Invariant: invalid/NUL/odd-UTF-16 files must fail closed without mutating disk.
			if changed, err := Install(cfgPath, "tunn.sh", "22", idFile, dialMode, ""); err == nil || changed {
				t.Fatalf("Install succeeded on invalid config bytes: changed=%v err=%v", changed, err)
			}
			if changed, err := Refresh(cfgPath, "tunn.sh"); err == nil || changed {
				t.Fatalf("Refresh succeeded on invalid config bytes: changed=%v err=%v", changed, err)
			}
			if removed, err := Remove(cfgPath); err == nil || removed {
				t.Fatalf("Remove succeeded on invalid config bytes: removed=%v err=%v", removed, err)
			}
			after, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatalf("ReadFile after failed ops: %v", err)
			}
			if !bytes.Equal(after, raw) {
				t.Fatalf("failed Install/Refresh/Remove mutated disk bytes")
			}
			if _, err := os.Stat(IncludePath(cfgPath)); !os.IsNotExist(err) {
				t.Fatalf("failed Install created managed include file")
			}
			return
		}

		// Valid config bytes: Install -> Install (idempotent) -> Refresh -> Refresh (idempotent) -> Remove -> Remove.
		if _, err := Install(cfgPath, "tunn.sh", "22", idFile, dialMode, ""); err != nil {
			t.Fatalf("Install #1: %v", err)
		}
		cfgAfter1, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("ReadFile after Install #1: %v", err)
		}
		incAfter1, err := os.ReadFile(IncludePath(cfgPath))
		if err != nil {
			t.Fatalf("ReadFile include after Install #1: %v", err)
		}

		changed2, err := Install(cfgPath, "tunn.sh", "22", idFile, dialMode, "")
		if err != nil {
			t.Fatalf("Install #2: %v", err)
		}
		if changed2 {
			cfgAfter2, _ := os.ReadFile(cfgPath)
			t.Fatalf("Install #2 was not idempotent:\nafter #1: %q\nafter #2: %q", string(cfgAfter1), string(cfgAfter2))
		}
		cfgAfter2, _ := os.ReadFile(cfgPath)
		incAfter2, _ := os.ReadFile(IncludePath(cfgPath))
		if !bytes.Equal(cfgAfter1, cfgAfter2) || !bytes.Equal(incAfter1, incAfter2) {
			t.Fatalf("Install #2 altered files despite reporting changed=false")
		}

		if _, err := Refresh(cfgPath, "tunn.sh"); err != nil {
			t.Fatalf("Refresh #1: %v", err)
		}
		refChanged2, err := Refresh(cfgPath, "tunn.sh")
		if err != nil {
			t.Fatalf("Refresh #2: %v", err)
		}
		if refChanged2 {
			t.Fatalf("Refresh #2 was not idempotent")
		}

		removed1, err := Remove(cfgPath)
		if err != nil {
			t.Fatalf("Remove #1: %v", err)
		}
		if !removed1 {
			t.Fatalf("Remove #1 reported removed=false after Install")
		}
		if _, err := os.Stat(IncludePath(cfgPath)); !os.IsNotExist(err) {
			t.Fatalf("Remove #1 left managed include file behind")
		}
		removed2, err := Remove(cfgPath)
		if err != nil || removed2 {
			t.Fatalf("Remove #2 = (%v, %v), want (false, nil)", removed2, err)
		}

		// Clean user config round-trip check: if input had no managed markers or
		// managed Include directives, Install -> Remove must preserve non-empty
		// user content lines.
		normOrig := normalizeConfigText(decoded)
		_, hadBlock := stripAllBlocks(normOrig)
		_, hadInc := stripIncludeLinesFor(runtime.GOOS, normOrig, IncludePath(cfgPath))
		if !hadBlock && !hadInc {
			restored, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatalf("ReadFile after Remove: %v", err)
			}
			want := strings.Trim(normOrig, "\n")
			if want != "" {
				// Install ensures a trailing LF; if normOrig ended with a bare CR,
				// the appended LF forms CRLF which Remove normalizes back to LF.
				want = strings.Trim(normalizeConfigText(want+"\n"), "\n")
				if want != "" {
					want += "\n"
				}
			}
			if string(restored) != want {
				t.Fatalf("Install -> Remove altered clean user config:\norig:     %q\nrestored: %q\nwant:     %q",
					normOrig, string(restored), want)
			}
		}
	})
}
