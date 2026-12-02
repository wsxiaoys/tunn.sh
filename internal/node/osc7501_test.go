package node

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// esc is the OSC 7501 introducer, st the string terminator.
const (
	esc = "\x1b]7501;"
	st  = "\x1b\\"
	bel = "\a"
)

// b64 is the base64 encoding a report's msg field carries.
func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// wantStatus fails unless the sniffer reports exactly state/kind/msg.
func wantStatus(t *testing.T, s *oscSniffer, state, kind, msg string) *AgentStatus {
	t.Helper()
	got := s.Status()
	if got == nil {
		t.Fatalf("Status() = nil, want {%s %s %s}", state, kind, msg)
	}
	if got.State != state || got.Kind != kind || got.Msg != msg {
		t.Fatalf("Status() = %+v, want {%s %s %s}", got, state, kind, msg)
	}
	return got
}

func wantNoStatus(t *testing.T, s *oscSniffer) {
	t.Helper()
	if got := s.Status(); got != nil {
		t.Fatalf("Status() = %+v, want none", got)
	}
}

// TestOsc7501Acceptance is the contract's worked example: the exact sequence a
// plain shell prints, and clear taking it back to no status.
func TestOsc7501Acceptance(t *testing.T) {
	s := newOscSniffer()
	s.Write([]byte(esc + "state=blocked:kind=permission:msg=QWxsb3cgZ2l0IHB1c2g/" + st))
	got := s.Status()
	if got == nil {
		t.Fatal("Status() = nil after a blocked report")
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"state":"blocked","kind":"permission","msg":"Allow git push?"}` {
		t.Fatalf("report = %s", b)
	}
	s.Write([]byte(esc + "state=clear" + st))
	wantNoStatus(t, s)
}

// TestOsc7501Terminators checks both terminators, with ordinary output around
// the escape ignored.
func TestOsc7501Terminators(t *testing.T) {
	for _, term := range []string{bel, st} {
		s := newOscSniffer()
		s.Write([]byte("$ go test\r\n" + esc + "state=working" + term + "...\r\n"))
		wantStatus(t, s, "working", "", "")
	}
}

// TestOsc7501Chunked splits every report across two Read calls at each byte
// boundary, and once byte-by-byte, so no chunking breaks reassembly.
func TestOsc7501Chunked(t *testing.T) {
	for _, term := range []string{bel, st} {
		seq := esc + "state=done:msg=" + b64("hello") + term
		for split := 0; split <= len(seq); split++ {
			s := newOscSniffer()
			s.Write([]byte(seq[:split]))
			s.Write([]byte(seq[split:]))
			if got := s.Status(); got == nil || got.State != "done" || got.Msg != "hello" {
				t.Fatalf("split %d: Status() = %+v, want done/hello", split, got)
			}
		}
		s := newOscSniffer()
		for i := 0; i < len(seq); i++ {
			s.Write([]byte{seq[i]})
		}
		if got := s.Status(); got == nil || got.State != "done" || got.Msg != "hello" {
			t.Fatalf("byte-wise: Status() = %+v, want done/hello", got)
		}
	}
}

// TestOsc7501MsgDecoding covers invalid, empty, multi-line and oversized
// messages.
func TestOsc7501MsgDecoding(t *testing.T) {
	s := newOscSniffer()
	s.Write([]byte(esc + "state=done:msg=bm90IGJhc2U2NA!!" + st))
	wantStatus(t, s, "done", "", "")

	s = newOscSniffer()
	s.Write([]byte(esc + "state=done:msg=" + st))
	wantStatus(t, s, "done", "", "")

	s = newOscSniffer()
	s.Write([]byte(esc + "state=done:msg=" + b64("line one\nline two") + st))
	wantStatus(t, s, "done", "", "line one line two")

	s = newOscSniffer()
	s.Write([]byte(esc + "state=done:msg=" + b64(strings.Repeat("x", 300)) + st))
	if st0 := s.Status(); st0 == nil || len([]rune(st0.Msg)) != oscMaxMsgRunes {
		t.Fatalf("long msg = %+v, want %d runes", st0, oscMaxMsgRunes)
	}
}

// TestOsc7501KindOnlyWhenBlocked: kind is honored for blocked only.
func TestOsc7501KindOnlyWhenBlocked(t *testing.T) {
	s := newOscSniffer()
	s.Write([]byte(esc + "state=working:kind=permission" + st))
	wantStatus(t, s, "working", "", "")

	s.Write([]byte(esc + "state=blocked:kind=question" + st))
	wantStatus(t, s, "blocked", "question", "")

	// An unknown kind on a blocked report keeps the state, drops the kind.
	s.Write([]byte(esc + "state=blocked:kind=nonsense" + st))
	wantStatus(t, s, "blocked", "", "")
}

// TestOsc7501InvalidStateIgnored: a report with an unrecognized state (or no
// state at all) changes nothing.
func TestOsc7501InvalidStateIgnored(t *testing.T) {
	s := newOscSniffer()
	s.Write([]byte(esc + "state=blocked:id=agent" + st))
	wantStatus(t, s, "blocked", "", "")

	s.Write([]byte(esc + "state=thinking:id=agent" + st))
	wantStatus(t, s, "blocked", "", "")

	s.Write([]byte(esc + "kind=permission:id=agent" + st))
	wantStatus(t, s, "blocked", "", "")
}

// TestOsc7501HierarchyAndClear: records are addressed by id, and clear drops
// the addressed id with its descendants (or everything when id is empty).
func TestOsc7501HierarchyAndClear(t *testing.T) {
	s := newOscSniffer()
	s.Write([]byte(esc + "state=working:id=tasks" + st))
	s.Write([]byte(esc + "state=blocked:id=tasks/review" + st))
	s.Write([]byte(esc + "state=done:id=other" + st))
	wantStatus(t, s, "blocked", "", "")

	s.Write([]byte(esc + "state=clear:id=tasks/review" + st))
	wantStatus(t, s, "working", "", "")

	s.Write([]byte(esc + "state=blocked:id=tasks/child" + st))
	wantStatus(t, s, "blocked", "", "")
	s.Write([]byte(esc + "state=clear:id=tasks" + st))
	wantStatus(t, s, "done", "", "")

	s.Write([]byte(esc + "state=clear" + st))
	wantNoStatus(t, s)

	s.Write([]byte(esc + "state=clear:id=gone" + st))
	wantNoStatus(t, s)
}

// TestOsc7501RollupPriority pins the precedence order.
func TestOsc7501RollupPriority(t *testing.T) {
	order := []string{"idle", "done", "working", "error", "blocked"}
	for i := range order {
		s := newOscSniffer()
		for j := 0; j <= i; j++ {
			s.Write([]byte(esc + "state=" + order[j] + ":id=" + order[j] + st))
		}
		if got := s.Status(); got == nil || got.State != order[i] {
			t.Fatalf("records %v: Status() = %+v, want %s", order[:i+1], got, order[i])
		}
	}
}

// TestOsc7501IgnoreForeignOsc: unrelated OSC sequences and stray escapes leave
// status alone, and a longer number is not read as 7501.
func TestOsc7501IgnoreForeignOsc(t *testing.T) {
	s := newOscSniffer()
	s.Write([]byte(esc + "state=working" + st))
	for _, noise := range []string{
		"\x1b]0;title\a",
		"\x1b]7502;state=blocked\a",
		"\x1b]75010;state=blocked\a",
		"\x1b[31mred\x1b[0m",
		"\x1b]7501;state=blocked\x1bnot-a-terminator\a",
	} {
		s.Write([]byte(noise))
	}
	wantStatus(t, s, "working", "", "")

	s = newOscSniffer()
	s.Write([]byte("\x1b]75010;state=blocked\a"))
	wantNoStatus(t, s)
}

// TestTapReaderPassThrough: tapping the PTY output does not alter the bytes.
func TestTapReaderPassThrough(t *testing.T) {
	in := "hello\r\n" + esc + "state=done" + st + "bye\r\n"
	s := newOscSniffer()
	var got []byte
	buf := make([]byte, 3) // force many small reads
	r := tapReader{r: strings.NewReader(in), s: s}
	for {
		n, err := r.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			break
		}
	}
	if string(got) != in {
		t.Fatalf("tapReader output = %q, want %q", got, in)
	}
	if st0 := s.Status(); st0 == nil || st0.State != "done" {
		t.Fatalf("Status() = %+v, want done", st0)
	}
}
