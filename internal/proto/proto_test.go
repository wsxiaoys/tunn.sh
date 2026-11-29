package proto

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

// A hello's candidates survive a JSON round-trip, and a node reporting none
// omits the field entirely (so an old edge's lease is unchanged).
func TestCandidateJSON(t *testing.T) {
	m := Msg{Type: TypeHello, Version: 1, Candidates: []Candidate{
		{Type: "host", Host: "192.168.1.20", Port: 2222},
		{Type: "host", Host: "10.8.0.3", Port: 2222},
	}}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"candidates":[{"type":"host","host":"192.168.1.20","port":2222}`) {
		t.Fatalf("hello JSON: %s", b)
	}
	var got Msg
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Candidates) != 2 || got.Candidates[1].Host != "10.8.0.3" || got.Candidates[1].Port != 2222 {
		t.Fatalf("round-trip candidates: %+v", got.Candidates)
	}

	b, err = json.Marshal(Msg{Type: TypeHello, Version: 1})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "candidates") {
		t.Fatalf("a node with no candidates must omit the field: %s", b)
	}
}

// The caller's hello and the node's ack round-trip over a byte stream.
func TestDirectPrefaceRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteDirectHello(&buf, DirectVersion); err != nil {
		t.Fatal(err)
	}
	if buf.String() != DirectMagic+"\x01" {
		t.Fatalf("hello wire = %q", buf.String())
	}
	v, err := ReadDirectHello(&buf)
	if err != nil || v != DirectVersion {
		t.Fatalf("ReadDirectHello = %d, %v", v, err)
	}

	buf.Reset()
	if err := WriteDirectAck(&buf, DirectVersion); err != nil {
		t.Fatal(err)
	}
	if v, err := ReadDirectAck(&buf); err != nil || v != DirectVersion {
		t.Fatalf("ReadDirectAck = %d, %v", v, err)
	}
}

// The preface reports a non-tunn peer, an unsupported version, a truncated
// preface and a closed link distinctly, so a dialer can tell them apart.
func TestDirectPrefaceRejects(t *testing.T) {
	for _, c := range []struct {
		name string
		in   string
	}{
		{"wrong magic", strings.Repeat("x", len(DirectMagic)) + "\x01"},
		{"unsupported version", DirectMagic + "\x09"},
	} {
		if _, err := ReadDirectHello(strings.NewReader(c.in)); !errors.Is(err, ErrDirectPreface) {
			t.Errorf("%s: err = %v; want ErrDirectPreface", c.name, err)
		}
		if _, err := ReadDirectAck(strings.NewReader(c.in)); !errors.Is(err, ErrDirectPreface) {
			t.Errorf("%s (ack): err = %v; want ErrDirectPreface", c.name, err)
		}
	}
	if _, err := ReadDirectHello(strings.NewReader(DirectMagic)); err != io.ErrUnexpectedEOF {
		t.Errorf("truncated: err = %v; want io.ErrUnexpectedEOF", err)
	}
	if _, err := ReadDirectHello(strings.NewReader("")); err != io.EOF {
		t.Errorf("empty: err = %v; want io.EOF", err)
	}
}
