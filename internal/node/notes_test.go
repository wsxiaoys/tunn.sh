package node

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

func TestParseNotesDescription(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "basic unquoted",
			in:   "---\ndescription: Linux x86_64 build box\n---\n# Body\nNever leak this\n",
			want: "Linux x86_64 build box",
		},
		{
			name: "unquoted with colons",
			in:   "---\ndescription: gpu: training box: RTX 4090\n---\nbody\n",
			want: "gpu: training box: RTX 4090",
		},
		{
			name: "double quoted",
			in:   "---\ndescription: \"gpu: \\\"fast\\\" training\\nbox\"\n---\nbody\n",
			want: `gpu: "fast" training box`,
		},
		{
			name: "single quoted with escaped quote",
			in:   "---\ndescription: 'alice''s mac: build host'\n---\nbody\n",
			want: "alice's mac: build host",
		},
		{
			name: "utf8 bom and crlf",
			in:   "\xef\xbb\xbf---\r\ndescription:   Windows\tbuild box  \r\n---\r\nbody\r\n",
			want: "Windows build box",
		},
		{
			name: "no frontmatter never leaks body",
			in:   "# Machine notes\ndescription: should not leak\n",
			want: "",
		},
		{
			name: "unterminated frontmatter never leaks",
			in:   "---\ndescription: leaked?\n# Body without closing delimiter\n",
			want: "",
		},
		{
			name: "missing description key",
			in:   "---\ntitle: gpu\n---\ndescription: in body must not leak\n",
			want: "",
		},
		{
			name: "empty description",
			in:   "---\ndescription:   \n---\nbody\n",
			want: "",
		},
		{
			name: "indented description ignored",
			in:   "---\nmeta:\n  description: nested\n---\n",
			want: "",
		},
		{
			name: "capped at MaxNote runes",
			in:   "---\ndescription: " + strings.Repeat("é", proto.MaxNote+20) + "\n---\n",
			want: strings.Repeat("é", proto.MaxNote),
		},
		{
			name: "frontmatter not on line 1",
			in:   "\n---\ndescription: late\n---\n",
			want: "",
		},
		{
			name: "folded block scalar",
			in:   "---\ndescription: >-\n  2x4090 Linux\n  training box\nother: ignored\n---\nbody\n",
			want: "2x4090 Linux training box",
		},
		{
			name: "bare block scalar indicator without content",
			in:   "---\ndescription: >\n---\nbody\n",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := parseNotesDescription([]byte(tc.in)); got != tc.want {
				t.Errorf("parseNotesDescription = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReadNoteFromFileCapAndMissing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Missing file returns "".
	if got := readNoteFromFile(filepath.Join(dir, "NOTES.md")); got != "" {
		t.Fatalf("missing file = %q, want empty", got)
	}

	// Empty path returns "".
	if got := readNoteFromFile(""); got != "" {
		t.Fatalf("empty path = %q, want empty", got)
	}

	// Frontmatter closing past 8 KiB returns "" (never reads unbounded file).
	huge := "---\n# " + strings.Repeat("a", maxNotesReadBytes) + "\ndescription: late\n---\n"
	p := filepath.Join(dir, "NOTES.md")
	if err := os.WriteFile(p, []byte(huge), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readNoteFromFile(p); got != "" {
		t.Fatalf("huge frontmatter = %q, want empty", got)
	}
}

func TestWatchNotesLifecycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Start with config dir absent to verify initially-absent directory handling.
	cfgDir := filepath.Join(dir, "config")
	path := notesPath(cfgDir)

	var (
		mu   sync.Mutex
		sent []string
		ch   = make(chan string, 8)
	)
	done := make(chan struct{})
	defer close(done)

	go watchNotes(path, statNoteFile(path), "", 15*time.Millisecond, func(note string) error {
		mu.Lock()
		sent = append(sent, note)
		mu.Unlock()
		ch <- note
		return nil
	}, done)

	waitNote := func(want string) {
		t.Helper()
		select {
		case got := <-ch:
			if got != want {
				t.Fatalf("got note %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for note %q", want)
		}
	}

	// 1. Create dir + NOTES.md.
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("---\ndescription: gpu: training box\n---\nbody 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitNote("gpu: training box")

	// 2. Body-only edit must NOT trigger a send.
	if err := os.WriteFile(path, []byte("---\ndescription: gpu: training box\n---\nbody 2 updated with more text\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		t.Fatalf("unexpected note send on body-only edit: %q", got)
	case <-time.After(80 * time.Millisecond):
	}

	// 3. Atomic editor rename updating description.
	tmp := filepath.Join(cfgDir, "NOTES.md.tmp")
	if err := os.WriteFile(tmp, []byte("---\ndescription: updated description\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	waitNote("updated description")

	// 4. Delete NOTES.md -> sends "".
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	waitNote("")
}
