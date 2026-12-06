package proto

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/nacl/box"
	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/stun"
)

// A punch probe must survive the rung-2 demux quic.Transport performs: its
// first byte has the two leading bits clear (so ReadNonQUICPacket routes it to
// us, not to the QUIC decoder), and it is not a STUN message (bytes 4..8 are
// not STUN's magic cookie).
func TestPunchProbeIsNonQUIC(t *testing.T) {
	if PunchMagic[0]&0xc0 != 0 {
		t.Fatalf("PunchMagic starts 0x%02x; quic.Transport.ReadNonQUICPacket needs b[0]&0xc0 == 0", PunchMagic[0])
	}
	for _, tok := range []string{"", "tok", strings.Repeat("t", MaxPunchToken)} {
		for _, kind := range []byte{PunchKindPing, PunchKindPong} {
			p := EncodePunchProbe(kind, tok)
			if !IsPunchProbe(p) {
				t.Fatalf("EncodePunchProbe(%q, %d-byte token) is not a probe: %x", kind, len(tok), p)
			}
			if stun.IsPacket(p) {
				t.Fatalf("a punch probe (kind %q, %d-byte token) is misread as STUN: %x", kind, len(tok), p)
			}
		}
	}
}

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

// A "candidates" control message and both punch signaling lines survive a JSON
// round-trip; the punch codec is one newline-delimited line each.
func TestPunchSignalingJSON(t *testing.T) {
	// A live candidates refresh reuses the hello's Candidates field.
	b, err := json.Marshal(Msg{Type: TypeCandidates, Candidates: []Candidate{
		{Type: "srflx", Host: "203.0.113.7", Port: 40000},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var gotMsg Msg
	if err := json.Unmarshal(b, &gotMsg); err != nil {
		t.Fatal(err)
	}
	if gotMsg.Type != TypeCandidates || len(gotMsg.Candidates) != 1 || gotMsg.Candidates[0].Type != "srflx" {
		t.Fatalf("candidates refresh round-trip: %+v", gotMsg)
	}

	req := PunchReq{Token: "AQIDBA", Version: 1, Candidates: []Candidate{
		{Type: "host", Host: "10.0.0.5", Port: 2222},
		{Type: "srflx", Host: "198.51.100.9", Port: 5000},
	}}
	var buf bytes.Buffer
	if err := WritePunchLine(&buf, req); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(buf.String(), "\n") {
		t.Fatalf("punch line is not newline-delimited: %q", buf.String())
	}
	var gotReq PunchReq
	if err := ReadPunchLine(&buf, &gotReq); err != nil {
		t.Fatal(err)
	}
	if gotReq.Token != "AQIDBA" || gotReq.Version != 1 || len(gotReq.Candidates) != 2 ||
		gotReq.Candidates[0].Host != "10.0.0.5" || gotReq.Candidates[1].Type != "srflx" {
		t.Fatalf("PunchReq round-trip: %+v", gotReq)
	}

	resp := PunchResp{OK: true, HostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI", Candidates: []Candidate{
		{Type: "srflx", Host: "203.0.113.7", Port: 40000},
	}}
	buf.Reset()
	if err := WritePunchLine(&buf, resp); err != nil {
		t.Fatal(err)
	}
	var gotResp PunchResp
	if err := ReadPunchLine(&buf, &gotResp); err != nil {
		t.Fatal(err)
	}
	if !gotResp.OK || gotResp.HostKey != resp.HostKey || len(gotResp.Candidates) != 1 {
		t.Fatalf("PunchResp round-trip: %+v", gotResp)
	}

	// An error response round-trips too.
	buf.Reset()
	if err := WritePunchLine(&buf, PunchResp{OK: false, Error: "no punch"}); err != nil {
		t.Fatal(err)
	}
	var gotErr PunchResp
	if err := ReadPunchLine(&buf, &gotErr); err != nil {
		t.Fatal(err)
	}
	if gotErr.OK || gotErr.Error != "no punch" {
		t.Fatalf("error PunchResp round-trip: %+v", gotErr)
	}
}

// DirectAck carries version 3 and a flags byte; bad magic or non-v3 versions
// (including the removed version 2) are rejected with ErrDirectPreface.
func TestDirectPrefaceRoundTrip(t *testing.T) {
	flagSets := []byte{0, DirectFlagResume, DirectFlagDiag, DirectFlagResume | DirectFlagDiag}
	for _, flags := range flagSets {
		var buf bytes.Buffer
		if err := WriteDirectAck(&buf, flags); err != nil {
			t.Fatal(err)
		}
		if buf.Len() != len(DirectMagic)+2 || buf.Bytes()[len(DirectMagic)] != DirectVersion3 {
			t.Fatalf("ack wire = %q", buf.Bytes())
		}
		gotFlags, err := ReadDirectAck(&buf)
		if err != nil || gotFlags != flags {
			t.Fatalf("ReadDirectAck = %d,%v; want %d", gotFlags, err, flags)
		}
	}

	var legBuf bytes.Buffer
	if err := WriteRelayLegOpen(&legBuf); err != nil {
		t.Fatal(err)
	}
	if err := ReadRelayLegOpen(&legBuf); err != nil {
		t.Fatalf("ReadRelayLegOpen: %v", err)
	}
	if err := ReadRelayLegOpen(bytes.NewReader([]byte{0x01})); !errors.Is(err, ErrDirectPreface) {
		t.Errorf("bad RelayLegOpen: err = %v; want ErrDirectPreface", err)
	}

	for _, c := range []string{
		strings.Repeat("x", len(DirectMagic)) + "\x03\x00", // wrong magic
		DirectMagic + "\x02\x00",                           // removed version 2
		DirectMagic + "\x09\x00",                           // wrong version
	} {
		if _, err := ReadDirectAck(strings.NewReader(c)); !errors.Is(err, ErrDirectPreface) {
			t.Errorf("%q (ack): err = %v; want ErrDirectPreface", c, err)
		}
	}
}

// The relay signaling structs survive a JSON line round-trip in both
// directions, and the line reader is bounded.
func TestRelayLineRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	req := RelayReq{Version: 1, Candidates: []Candidate{{Type: "srflx", Host: "198.51.100.9", Port: 5000}}}
	if err := WriteRelayLine(&buf, req); err != nil {
		t.Fatal(err)
	}
	var gotReq RelayReq
	if err := ReadRelayLine(&buf, &gotReq); err != nil || gotReq.Version != 1 || len(gotReq.Candidates) != 1 {
		t.Fatalf("RelayReq round-trip = %+v, %v", gotReq, err)
	}

	resp := RelayResp{OK: true, Relays: []RelayOffer{{
		Name: "relay", HostKey: "ssh-ed25519 AAAA", Token: "tok_a",
		Candidates: []Candidate{{Type: "host", Host: "10.0.0.4", Port: 2222}},
	}}}
	buf.Reset()
	if err := WriteRelayLine(&buf, resp); err != nil {
		t.Fatal(err)
	}
	var gotResp RelayResp
	if err := ReadRelayLine(&buf, &gotResp); err != nil || !gotResp.OK || len(gotResp.Relays) != 1 || gotResp.Relays[0].Token != "tok_a" {
		t.Fatalf("RelayResp round-trip = %+v, %v", gotResp, err)
	}

	ctrl := RelayControl{Role: "relay", TokenA: "a", TokenB: "b", PeerBCands: []Candidate{{Type: "srflx", Host: "203.0.113.1", Port: 9}}}
	buf.Reset()
	if err := WriteRelayLine(&buf, ctrl); err != nil {
		t.Fatal(err)
	}
	var gotCtrl RelayControl
	if err := ReadRelayLine(&buf, &gotCtrl); err != nil || gotCtrl.Role != "relay" || gotCtrl.TokenA != "a" || gotCtrl.TokenB != "b" {
		t.Fatalf("RelayControl round-trip = %+v, %v", gotCtrl, err)
	}
	var ack RelayControlResp
	buf.Reset()
	if err := WriteRelayLine(&buf, RelayControlResp{OK: true}); err != nil {
		t.Fatal(err)
	}
	if err := ReadRelayLine(&buf, &ack); err != nil || !ack.OK {
		t.Fatalf("RelayControlResp round-trip = %+v, %v", ack, err)
	}

	// A line over the bound is refused rather than buffered without limit.
	big := RelayResp{Relays: []RelayOffer{{Name: strings.Repeat("x", maxPunchLine)}}}
	if err := WriteRelayLine(&bytes.Buffer{}, big); err == nil {
		t.Error("over-long relay line was written; want an error")
	}
}

// The rung-3 ServerName carries the punch token and the hello flags as three
// DNS labels; a full round-trip must reproduce both, every flag combination
// included, and each label must stay within the 63-character DNS limit.
func TestDirectSNIRoundTrip(t *testing.T) {
	tokens := []string{
		"t",
		"0123456789abcdef0123456789abcdef", // 16 bytes, 32 hex chars
		strings.Repeat("a", MaxDirectSNIToken),
	}
	flags := []byte{0, DirectFlagResume, DirectFlagDiag, DirectFlagResume | DirectFlagDiag, 0xff}
	for _, tok := range tokens {
		for _, f := range flags {
			sni := EncodeDirectSNI(tok, f)
			if sni == "" {
				t.Fatalf("EncodeDirectSNI(%q, %d) = \"\"; want a ServerName", tok, f)
			}
			for _, label := range strings.Split(sni, ".") {
				if len(label) > 63 {
					t.Fatalf("EncodeDirectSNI(%q, %d) = %q; label %q exceeds 63 chars", tok, f, sni, label)
				}
			}
			gotTok, gotFlags, ok := ParseDirectSNI(sni)
			if !ok || gotTok != tok || gotFlags != f {
				t.Fatalf("ParseDirectSNI(%q) = (%q, %d, %v); want (%q, %d, true)", sni, gotTok, gotFlags, ok, tok, f)
			}
		}
	}
}

// A token that cannot fit a single DNS label (empty or over MaxDirectSNIToken)
// yields no ServerName, so the caller falls back to the rung-2 stream preface.
func TestDirectSNIEncodeRejectsUntransportable(t *testing.T) {
	if got := EncodeDirectSNI("", 0); got != "" {
		t.Errorf("EncodeDirectSNI(\"\", 0) = %q; want \"\"", got)
	}
	if got := EncodeDirectSNI(strings.Repeat("z", MaxDirectSNIToken+1), 0); got != "" {
		t.Errorf("EncodeDirectSNI(oversized) = %q; want \"\"", got)
	}
}

// Any ServerName that is not exactly <hex-token>.<2-hex-flags>.tunn is refused,
// so a foreign SNI is never mistaken for a tunn handshake token.
func TestDirectSNIParseRejectsMalformed(t *testing.T) {
	oversized := strings.Repeat("ab", MaxDirectSNIToken+1) + ".00.tunn"
	bad := []string{
		"",
		"tunn",
		"72.01",            // two labels (no suffix)
		"72.01.tunn.extra", // four labels, wrong suffix
		".01.tunn",         // empty token label
		"72..tunn",         // empty token label in the middle
		"7.01.tunn",        // odd-length token hex
		"7g.01.tunn",       // non-hex token
		"AB.01.tunn",       // uppercase token hex
		"72.1.tunn",        // short flags
		"72.012.tunn",      // long flags
		"72.zz.tunn",       // non-hex flags
		"72.01.nope",       // wrong suffix
		"72.01.tunn.",      // trailing empty label
		oversized,          // token hex too long
	}
	for _, sni := range bad {
		if tok, f, ok := ParseDirectSNI(sni); ok {
			t.Errorf("ParseDirectSNI(%q) = (%q, %d, true); want ok=false", sni, tok, f)
		}
	}
}

// A parsed ServerName preserves an arbitrary binary token byte-for-byte, so a
// token is never silently altered on the wire.
func TestDirectSNIBinaryTokenRoundTrip(t *testing.T) {
	tok := string([]byte{0x00, 0xff, 0x10, 0xab, 0x7f, 0x01})
	sni := EncodeDirectSNI(tok, DirectFlagDiag)
	gotTok, gotFlags, ok := ParseDirectSNI(sni)
	if !ok || gotTok != tok || gotFlags != DirectFlagDiag {
		t.Fatalf("binary token round-trip = (%q, %d, %v); want (%q, %d, true)", gotTok, gotFlags, ok, tok, DirectFlagDiag)
	}
}

// A ticket-only ServerName ("t.<hex(flags)>.tunn") round-trips its flags, and
// the two SNI forms never collide: ParseDirectSNI rejects a ticket name and
// ParseDirectTicketSNI rejects a token name (including a token whose hex is
// literally "74", the encoding of the "t" label).
func TestDirectTicketSNIRoundTripAndNonCollision(t *testing.T) {
	flags := []byte{0, DirectFlagResume, DirectFlagDiag, DirectFlagResume | DirectFlagDiag, 0xff}
	for _, f := range flags {
		sni := EncodeDirectTicketSNI(f)
		gotFlags, ok := ParseDirectTicketSNI(sni)
		if !ok || gotFlags != f {
			t.Fatalf("ParseDirectTicketSNI(%q) = (%d, %v); want (%d, true)", sni, gotFlags, ok, f)
		}
		// A ticket name is never a token name.
		if tok, ff, ok := ParseDirectSNI(sni); ok {
			t.Fatalf("ParseDirectSNI(%q) = (%q, %d, true); a ticket SNI must not parse as a token", sni, tok, ff)
		}
	}

	// A token SNI is never a ticket name — even the "t" token, whose hex is 74.
	for _, tok := range []string{"t", "0123456789abcdef0123456789abcdef"} {
		sni := EncodeDirectSNI(tok, DirectFlagDiag)
		if f, ok := ParseDirectTicketSNI(sni); ok {
			t.Fatalf("ParseDirectTicketSNI(%q, from token %q) = (%d, true); want ok=false", sni, tok, f)
		}
	}

	// Malformed ticket names are refused.
	bad := []string{
		"",
		"t.tunn",
		"t.0.tunn",
		"t.000.tunn",
		"t.zz.tunn",
		"t.0g.tunn",
		"T.00.tunn",
		"tt.00.tunn",
		"t.00.tunn.extra",
		"t.00.nope",
		"x.00.tunn",
	}
	for _, sni := range bad {
		if f, ok := ParseDirectTicketSNI(sni); ok {
			t.Errorf("ParseDirectTicketSNI(%q) = (%d, true); want ok=false", sni, f)
		}
	}
}

func TestTypeAgentsJSONAndSanitize(t *testing.T) {
	msg := Msg{
		Type: TypeAgents,
		Seq:  7,
		Blob: &AgentsBlob{
			CT:  "Y2lwaGVydGV4dA==",
			Sig: "c2lnbmF0dXJl",
			Keys: map[string]string{
				"SHA256:testfp": "c2VhbGVkZGVr",
			},
		},
	}
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(b)
	for _, want := range []string{
		`"type":"agents"`,
		`"seq":7`,
		`"blob":{`,
		`"ct":"Y2lwaGVydGV4dA=="`,
		`"sig":"c2lnbmF0dXJl"`,
		`"keys":{"SHA256:testfp":"c2VhbGVkZGVr"}`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("JSON missing %s: %s", want, raw)
		}
	}
	var got Msg
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != TypeAgents || got.Seq != 7 || got.Blob == nil ||
		got.Blob.CT != msg.Blob.CT || got.Blob.Sig != msg.Blob.Sig ||
		len(got.Blob.Keys) != 1 || got.Blob.Keys["SHA256:testfp"] != "c2VhbGVkZGVr" {
		t.Fatalf("round-trip = %+v, want %+v", got, msg)
	}

	// Cap at MaxAgentsPerNode (32).
	many := make([]Agent, 40)
	for i := range many {
		many[i] = Agent{Tab: "t", State: "working"}
	}
	san, ok := SanitizeAgents(many)
	if !ok || len(san) != MaxAgentsPerNode {
		t.Fatalf("cap = (%d, %v), want (%d, true)", len(san), ok, MaxAgentsPerNode)
	}

	// Truncate tab/title/workspace/workspace_label to 120 bytes (UTF-8 safe).
	longASCII := strings.Repeat("a", 200)
	// 41 3-byte runes = 123 bytes -> must truncate to 40 runes = 120 bytes.
	longUTF8 := strings.Repeat("中", 41)
	san, ok = SanitizeAgents([]Agent{{
		Tab:            longASCII,
		Title:          longUTF8,
		Workspace:      longASCII,
		WorkspaceLabel: longUTF8,
		State:          "idle",
	}})
	if !ok || len(san) != 1 {
		t.Fatalf("truncate failed: (%+v, %v)", san, ok)
	}
	if len(san[0].Tab) != 120 || len(san[0].Workspace) != 120 {
		t.Errorf("ASCII field lengths = %d, %d; want 120", len(san[0].Tab), len(san[0].Workspace))
	}
	if len(san[0].Title) != 120 || san[0].Title != strings.Repeat("中", 40) {
		t.Errorf("UTF-8 title = %q (%d B), want 40 runes (120 B)", san[0].Title, len(san[0].Title))
	}
	if len(san[0].WorkspaceLabel) != 120 || san[0].WorkspaceLabel != strings.Repeat("中", 40) {
		t.Errorf("UTF-8 workspace_label = %q (%d B), want 40 runes (120 B)", san[0].WorkspaceLabel, len(san[0].WorkspaceLabel))
	}

	// Invalid states and kinds drop the whole message.
	badCases := [][]Agent{
		{{Tab: "t1", State: "running"}},
		{{Tab: "t1", State: ""}},
		{{Tab: "t1", State: "working", Kind: "permission"}},
		{{Tab: "t1", State: "blocked", Kind: "bogus"}},
		{{Tab: "t1", State: "idle"}, {Tab: "t2", State: "invalid"}},
	}
	for _, tc := range badCases {
		if _, ok := SanitizeAgents(tc); ok {
			t.Errorf("SanitizeAgents(%+v) = ok, want drop", tc)
		}
	}

	// Empty input returns a non-nil empty slice.
	empty, ok := SanitizeAgents(nil)
	if !ok || empty == nil || len(empty) != 0 {
		t.Fatalf("empty = (%#v, %v), want non-nil empty slice", empty, ok)
	}
}

func TestSanitizeAgentsStripsControlBytes(t *testing.T) {
	in := []Agent{
		{
			Tab:            "pane\x00-1\n",
			Title:          "build\nforged\x1b[31mred\x00\x7f!",
			Workspace:      "ws\x1b-1\x7f",
			WorkspaceLabel: "api\n\x00label",
			State:          "working",
		},
		{
			Tab:   "pane-2",
			Title: "fix: build error",
			State: "idle",
		},
	}

	got, ok := SanitizeAgents(in)
	if !ok || len(got) != 2 {
		t.Fatalf("SanitizeAgents = (%+v, %v), want 2 entries and ok=true", got, ok)
	}

	a := got[0]
	if a.Tab != "pane-1" {
		t.Errorf("Tab = %q, want %q", a.Tab, "pane-1")
	}
	if a.Title != "buildforged[31mred!" {
		t.Errorf("Title = %q, want %q", a.Title, "buildforged[31mred!")
	}
	if a.Workspace != "ws-1" {
		t.Errorf("Workspace = %q, want %q", a.Workspace, "ws-1")
	}
	if a.WorkspaceLabel != "apilabel" {
		t.Errorf("WorkspaceLabel = %q, want %q", a.WorkspaceLabel, "apilabel")
	}
	for _, field := range []string{a.Tab, a.Title, a.Workspace, a.WorkspaceLabel} {
		if strings.ContainsAny(field, "\n\x1b\x00\x7f") {
			t.Errorf("field %q still contains control bytes", field)
		}
	}

	if got[1].Title != "fix: build error" {
		t.Errorf("normal Title = %q, want %q", got[1].Title, "fix: build error")
	}
}

func TestSanitizeAgentsValidatesPastCapAndSinceRFC3339(t *testing.T) {
	// An invalid state at index >= MaxAgentsPerNode must drop the entire
	// message rather than being silently sliced off by the 32-agent cap.
	badStatePastCap := make([]Agent, MaxAgentsPerNode+1)
	for i := 0; i < MaxAgentsPerNode; i++ {
		badStatePastCap[i] = Agent{Tab: "t", State: "working"}
	}
	badStatePastCap[MaxAgentsPerNode] = Agent{Tab: "t-bad", State: "bogus"}
	if _, ok := SanitizeAgents(badStatePastCap); ok {
		t.Fatal("invalid state at index 32 was sliced off instead of dropping the message")
	}

	// Same for an invalid kind at index >= MaxAgentsPerNode.
	badKindPastCap := make([]Agent, MaxAgentsPerNode+1)
	for i := 0; i < MaxAgentsPerNode; i++ {
		badKindPastCap[i] = Agent{Tab: "t", State: "idle"}
	}
	badKindPastCap[MaxAgentsPerNode] = Agent{Tab: "t-bad", State: "working", Kind: "permission"}
	if _, ok := SanitizeAgents(badKindPastCap); ok {
		t.Fatal("invalid kind at index 32 was sliced off instead of dropping the message")
	}

	// Valid RFC3339 Since values (and empty) pass; malformed Since drops the message.
	for _, good := range []string{"", "2026-12-04T12:00:00Z", "2026-12-04T12:00:00+02:00", "2026-12-04T12:00:00.123Z"} {
		got, ok := SanitizeAgents([]Agent{{Tab: "t1", State: "working", Since: good}})
		if !ok || len(got) != 1 || got[0].Since != good {
			t.Fatalf("SanitizeAgents(since=%q) = (%+v, %v), want preserved", good, got, ok)
		}
	}
	for _, bad := range []string{
		"not-a-timestamp",
		"2026-12-04 12:00:00",
		"2026-12-04T12:00:00Z\x1b[31m",
		"2026-12-04T12:00:00Z\n",
	} {
		if got, ok := SanitizeAgents([]Agent{{Tab: "t1", State: "working", Since: bad}}); ok {
			t.Fatalf("SanitizeAgents(bad since=%q) = (%+v, true), want drop", bad, got)
		}
	}

	// CR (\r) and C1 CSI (\u009b) are also stripped from all text fields.
	got, ok := SanitizeAgents([]Agent{{
		Tab:            "p\r1\u009b",
		Title:          "a\rb\u009bc",
		Workspace:      "w\rs",
		WorkspaceLabel: "l\rbl",
		State:          "idle",
	}})
	if !ok || len(got) != 1 {
		t.Fatalf("SanitizeAgents(CR/C1) = (%+v, %v)", got, ok)
	}
	if got[0].Tab != "p1" || got[0].Title != "abc" || got[0].Workspace != "ws" ||
		got[0].WorkspaceLabel != "lbl" {
		t.Fatalf("CR/C1 not stripped cleanly: %+v", got[0])
	}
}

func TestSanitizeAgentsSortsByUrgencyBeforeCap(t *testing.T) {
	// 32 idle tabs at the front, followed by urgent tabs at the tail (past the
	// MaxAgentsPerNode=32 cutoff). All urgent tabs must survive the cap ahead
	// of idle tabs, and the caller's input slice must not be mutated.
	in := make([]Agent, 0, MaxAgentsPerNode+4)
	for i := range MaxAgentsPerNode {
		in = append(in, Agent{
			Tab:   fmt.Sprintf("idle-%02d", i),
			State: "idle",
			Since: "2026-12-05T10:00:00Z",
		})
	}
	in = append(in,
		Agent{Tab: "work-1", State: "working", Since: "2026-12-05T10:01:00Z"},
		Agent{Tab: "done-1", State: "done", Since: "2026-12-05T10:02:00Z"},
		Agent{Tab: "err-1", State: "error", Since: "2026-12-05T10:03:00Z"},
		Agent{Tab: "blk-1", State: "blocked", Kind: "permission", Since: "2026-12-05T10:04:00Z"},
	)
	orig := slices.Clone(in)

	got, ok := SanitizeAgents(in)
	if !ok {
		t.Fatal("SanitizeAgents returned ok=false")
	}
	if !slices.Equal(in, orig) {
		t.Fatal("SanitizeAgents mutated the caller's input slice")
	}
	if len(got) != MaxAgentsPerNode {
		t.Fatalf("len(got) = %d, want %d", len(got), MaxAgentsPerNode)
	}

	wantFront := []string{"blk-1", "err-1", "done-1", "work-1"}
	for i, wantTab := range wantFront {
		if got[i].Tab != wantTab {
			t.Fatalf("got[%d].Tab = %q (state=%s), want %q", i, got[i].Tab, got[i].State, wantTab)
		}
	}
	// Remaining 28 slots are filled by idle-00..idle-27 (Tab ascending).
	for i := len(wantFront); i < len(got); i++ {
		wantTab := fmt.Sprintf("idle-%02d", i-len(wantFront))
		if got[i].Tab != wantTab || got[i].State != "idle" {
			t.Fatalf("got[%d] = %+v, want Tab=%q State=idle", i, got[i], wantTab)
		}
	}
}

func TestSanitizeAgentsUrgencyTieBreakers(t *testing.T) {
	in := []Agent{
		// idle: newest first, empty Since last
		{Tab: "idle-empty", State: "idle"},
		{Tab: "idle-old", State: "idle", Since: "2026-12-05T08:00:00Z"},
		{Tab: "idle-new", State: "idle", Since: "2026-12-05T09:00:00Z"},

		// working: newest first, empty Since last
		{Tab: "work-empty", State: "working"},
		{Tab: "work-old", State: "working", Since: "2026-12-05T08:00:00Z"},
		{Tab: "work-new", State: "working", Since: "2026-12-05T09:00:00Z"},

		// done: newest first, empty Since last, then Tab/Title ascending
		{Tab: "done-empty", State: "done"},
		{Tab: "done-old", State: "done", Since: "2026-12-05T08:00:00Z"},
		{Tab: "done-tie", Title: "b", State: "done", Since: "2026-12-05T09:00:00Z"},
		{Tab: "done-tie", Title: "a", State: "done", Since: "2026-12-05T09:00:00Z"},
		{Tab: "done-new", State: "done", Since: "2026-12-05T10:00:00Z"},

		// error: newest first, empty Since last
		{Tab: "err-empty", State: "error"},
		{Tab: "err-old", State: "error", Since: "2026-12-05T08:00:00Z"},
		{Tab: "err-new", State: "error", Since: "2026-12-05T09:30:00Z"},

		// blocked: oldest first (timezone-aware), empty Since last, then Tab ascending
		{Tab: "blk-empty", State: "blocked", Kind: "question"},
		{Tab: "blk-new", State: "blocked", Kind: "permission", Since: "2026-12-05T11:00:00Z"},
		{Tab: "blk-tz-oldest", State: "blocked", Kind: "auth", Since: "2026-12-05T11:30:00+02:00"}, // 09:30:00Z
		{Tab: "blk-mid-b", State: "blocked", Kind: "permission", Since: "2026-12-05T10:00:00Z"},
		{Tab: "blk-mid-a", State: "blocked", Kind: "permission", Since: "2026-12-05T10:00:00Z"},
	}

	got, ok := SanitizeAgents(in)
	if !ok {
		t.Fatal("SanitizeAgents returned ok=false")
	}

	wantOrder := []struct {
		tab   string
		title string
	}{
		{"blk-tz-oldest", ""},
		{"blk-mid-a", ""},
		{"blk-mid-b", ""},
		{"blk-new", ""},
		{"blk-empty", ""},
		{"err-new", ""},
		{"err-old", ""},
		{"err-empty", ""},
		{"done-new", ""},
		{"done-tie", "a"},
		{"done-tie", "b"},
		{"done-old", ""},
		{"done-empty", ""},
		{"work-new", ""},
		{"work-old", ""},
		{"work-empty", ""},
		{"idle-new", ""},
		{"idle-old", ""},
		{"idle-empty", ""},
	}
	if len(got) != len(wantOrder) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(wantOrder))
	}
	for i, w := range wantOrder {
		if got[i].Tab != w.tab || got[i].Title != w.title {
			t.Errorf("pos %d: got (%q, %q, state=%s, since=%q), want (%q, %q)",
				i, got[i].Tab, got[i].Title, got[i].State, got[i].Since, w.tab, w.title)
		}
	}
}

func TestAgentsEnvelopeGoldenVector(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "agents_envelope.json"))
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}
	var vec struct {
		HostSeed      string            `json:"host_seed"`
		RecipientSeed string            `json:"recipient_seed"`
		RoomID        string            `json:"room_id"`
		Plaintext     string            `json:"plaintext"`
		DEK           string            `json:"dek"`
		Nonce         string            `json:"nonce"`
		CT            string            `json:"ct"`
		Sig           string            `json:"sig"`
		Keys          map[string]string `json:"keys"`
	}
	if err := json.Unmarshal(raw, &vec); err != nil {
		t.Fatalf("unmarshal golden fixture: %v", err)
	}

	hostSeed, err := hex.DecodeString(vec.HostSeed)
	if err != nil || len(hostSeed) != ed25519.SeedSize {
		t.Fatalf("bad host_seed: %v (len %d)", err, len(hostSeed))
	}
	recipSeed, err := hex.DecodeString(vec.RecipientSeed)
	if err != nil || len(recipSeed) != ed25519.SeedSize {
		t.Fatalf("bad recipient_seed: %v (len %d)", err, len(recipSeed))
	}
	dekSlice, err := hex.DecodeString(vec.DEK)
	if err != nil || len(dekSlice) != 32 {
		t.Fatalf("bad dek: %v (len %d)", err, len(dekSlice))
	}
	nonceSlice, err := hex.DecodeString(vec.Nonce)
	if err != nil || len(nonceSlice) != 24 {
		t.Fatalf("bad nonce: %v (len %d)", err, len(nonceSlice))
	}
	var dek [32]byte
	copy(dek[:], dekSlice)
	var nonce [24]byte
	copy(nonce[:], nonceSlice)

	// 1) Plaintext must parse as a valid {"agents":[...]} payload.
	var payload struct {
		Items []Agent `json:"agents"`
	}
	if err := json.Unmarshal([]byte(vec.Plaintext), &payload); err != nil {
		t.Fatalf("plaintext is not valid agents payload: %v", err)
	}
	if len(payload.Items) != 1 || payload.Items[0].Tab != "pane-1" {
		t.Fatalf("unexpected golden plaintext payload: %+v", payload)
	}

	// 2) Reproduce ct byte-for-byte from nonce || secretbox.Seal(plaintext, nonce, dek).
	ctRaw := make([]byte, len(nonce), len(nonce)+len(vec.Plaintext)+secretbox.Overhead)
	copy(ctRaw, nonce[:])
	ctRaw = secretbox.Seal(ctRaw, []byte(vec.Plaintext), &nonce, &dek)
	wantCT := base64.StdEncoding.EncodeToString(ctRaw)
	if vec.CT != wantCT {
		t.Fatalf("pinned ct mismatch:\ngot:  %s\nwant: %s", vec.CT, wantCT)
	}

	// 3) Reproduce sig byte-for-byte over room_id + ":" + ct.
	hostPriv := ed25519.NewKeyFromSeed(hostSeed)
	hostPub := hostPriv.Public().(ed25519.PublicKey)
	sigRaw := ed25519.Sign(hostPriv, []byte(vec.RoomID+":"+vec.CT))
	wantSig := base64.StdEncoding.EncodeToString(sigRaw)
	if vec.Sig != wantSig {
		t.Fatalf("pinned sig mismatch:\ngot:  %s\nwant: %s", vec.Sig, wantSig)
	}
	if !ed25519.Verify(hostPub, []byte(vec.RoomID+":"+vec.CT), sigRaw) {
		t.Fatal("ed25519.Verify failed on golden sig")
	}

	// 4) Derive recipient fingerprint and X25519 keypair, open keys[fp] -> dek.
	recipPriv := ed25519.NewKeyFromSeed(recipSeed)
	recipPub := recipPriv.Public().(ed25519.PublicKey)
	sshPub, err := ssh.NewPublicKey(recipPub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	fp := ssh.FingerprintSHA256(sshPub)
	sealedB64, ok := vec.Keys[fp]
	if !ok {
		t.Fatalf("golden keys missing recipient fp %q (have %v)", fp, vec.Keys)
	}
	sealed, err := base64.StdEncoding.DecodeString(sealedB64)
	if err != nil {
		t.Fatalf("base64 decode keys[%s]: %v", fp, err)
	}
	if len(sealed) != 80 {
		t.Fatalf("sealed box length = %d, want 80", len(sealed))
	}
	h := sha512.Sum512(recipSeed)
	var xPriv [32]byte
	copy(xPriv[:], h[:32])
	xPriv[0] &= 248
	xPriv[31] &= 127
	xPriv[31] |= 64
	xPubSlice, err := curve25519.X25519(xPriv[:], curve25519.Basepoint)
	if err != nil {
		t.Fatalf("curve25519.X25519: %v", err)
	}
	var xPub [32]byte
	copy(xPub[:], xPubSlice)

	gotDEK, ok := box.OpenAnonymous(nil, sealed, &xPub, &xPriv)
	if !ok {
		t.Fatal("box.OpenAnonymous failed on golden keys entry")
	}
	if !bytes.Equal(gotDEK, dek[:]) {
		t.Fatalf("opened DEK = %x, want %x", gotDEK, dek)
	}

	// 5) Open ct using the recovered DEK and verify plaintext byte-for-byte.
	ctBytes, err := base64.StdEncoding.DecodeString(vec.CT)
	if err != nil || len(ctBytes) < 24+secretbox.Overhead {
		t.Fatalf("decode ct: %v (len %d)", err, len(ctBytes))
	}
	var gotNonce [24]byte
	copy(gotNonce[:], ctBytes[:24])
	var recoveredDEK [32]byte
	copy(recoveredDEK[:], gotDEK)
	plain, ok := secretbox.Open(nil, ctBytes[24:], &gotNonce, &recoveredDEK)
	if !ok {
		t.Fatal("secretbox.Open failed on golden ct")
	}
	if string(plain) != vec.Plaintext {
		t.Fatalf("opened plaintext = %q, want %q", string(plain), vec.Plaintext)
	}

	// 6) Tampering with any pinned output must fail verification.
	badSig := append([]byte(nil), sigRaw...)
	badSig[0] ^= 0xff
	if ed25519.Verify(hostPub, []byte(vec.RoomID+":"+vec.CT), badSig) {
		t.Fatal("tampered sig unexpectedly verified")
	}
	badSealed := append([]byte(nil), sealed...)
	badSealed[len(badSealed)-1] ^= 0xff
	if _, ok := box.OpenAnonymous(nil, badSealed, &xPub, &xPriv); ok {
		t.Fatal("tampered sealed box unexpectedly opened")
	}
	badCT := append([]byte(nil), ctBytes...)
	badCT[len(badCT)-1] ^= 0xff
	if _, ok := secretbox.Open(nil, badCT[24:], &gotNonce, &recoveredDEK); ok {
		t.Fatal("tampered ct unexpectedly opened")
	}
}

func TestSanitizeAgentsRichFieldsAndProgress(t *testing.T) {
	u8 := func(v uint8) *uint8 { return &v }

	longUTF8 := strings.Repeat("中", 41) // 123 B -> 120 B (40 runes)
	prog := u8(42)
	in := []Agent{
		{
			Tab:      "t1",
			Title:    "Fix auth",
			App:      "claude\x1b[31m\n",
			CwdLabel: "api\x00\x7f" + longUTF8,
			State:    "working",
			Msg:      "Running\ntests\x00 " + longUTF8,
			PrevMsg:  true,
			Progress: prog,
			Since:    "2026-12-06T08:00:00Z",
		},
		{
			// Msg becomes empty after control-byte stripping -> PrevMsg must be forced false.
			Tab:      "t2",
			State:    "working",
			Msg:      "\n\r\x00\x1b",
			PrevMsg:  true,
			Progress: u8(0),
		},
		{
			// Progress 100 is valid; empty Msg forces PrevMsg false.
			Tab:      "t3",
			State:    "done",
			PrevMsg:  true,
			Progress: u8(100),
		},
	}

	got, ok := SanitizeAgents(in)
	if !ok || len(got) != 3 {
		t.Fatalf("SanitizeAgents = (%+v, %v), want 3 entries, ok=true", got, ok)
	}

	// Mutating caller's Progress pointer must not alias sanitized output.
	*prog = 99

	// Order by urgency: done (t3), working with Since (t1), working without Since (t2).
	if got[0].Tab != "t3" || got[0].PrevMsg || got[0].Progress == nil || *got[0].Progress != 100 {
		t.Errorf("got[0] = %+v, want t3 PrevMsg=false Progress=100", got[0])
	}
	if got[1].Tab != "t1" || got[1].App != "claude[31m" || !got[1].PrevMsg || got[1].Progress == nil || *got[1].Progress != 42 {
		t.Errorf("got[1] = %+v, want t1 App=claude[31m PrevMsg=true Progress=42 (no aliasing)", got[1])
	}
	if len(got[1].Msg) > MaxAgentFieldBytes || !strings.HasPrefix(got[1].Msg, "Runningtests ") {
		t.Errorf("got[1].Msg = %q (%d B), want cleaned & truncated", got[1].Msg, len(got[1].Msg))
	}
	if len(got[1].CwdLabel) > MaxAgentFieldBytes || !strings.HasPrefix(got[1].CwdLabel, "api") {
		t.Errorf("got[1].CwdLabel = %q (%d B), want cleaned & truncated", got[1].CwdLabel, len(got[1].CwdLabel))
	}
	if got[2].Tab != "t2" || got[2].Msg != "" || got[2].PrevMsg || got[2].Progress == nil || *got[2].Progress != 0 {
		t.Errorf("got[2] = %+v, want t2 Msg=\"\" PrevMsg=false Progress=0", got[2])
	}

	// Progress > 100 drops the message, even past MaxAgentsPerNode cap.
	for _, bad := range []uint8{101, 255} {
		if _, ok := SanitizeAgents([]Agent{{Tab: "t1", State: "working", Progress: u8(bad)}}); ok {
			t.Errorf("SanitizeAgents(progress=%d) = ok, want drop", bad)
		}
	}
	badPastCap := make([]Agent, MaxAgentsPerNode+1)
	for i := 0; i < MaxAgentsPerNode; i++ {
		badPastCap[i] = Agent{Tab: "t", State: "idle"}
	}
	badPastCap[MaxAgentsPerNode] = Agent{Tab: "t-bad", State: "working", Progress: u8(101)}
	if _, ok := SanitizeAgents(badPastCap); ok {
		t.Fatal("invalid progress past MaxAgentsPerNode cap was not rejected")
	}
}

func TestAgentsEqual(t *testing.T) {
	u8 := func(v uint8) *uint8 { return &v }

	base := []Agent{{
		Tab:            "t1",
		Title:          "Fix auth",
		App:            "claude",
		Workspace:      "ws-1",
		WorkspaceLabel: "api",
		CwdLabel:       "sub",
		State:          "working",
		Msg:            "Building",
		PrevMsg:        true,
		Progress:       u8(50),
		Since:          "2026-12-06T08:00:00Z",
	}}
	same := []Agent{{
		Tab:            "t1",
		Title:          "Fix auth",
		App:            "claude",
		Workspace:      "ws-1",
		WorkspaceLabel: "api",
		CwdLabel:       "sub",
		State:          "working",
		Msg:            "Building",
		PrevMsg:        true,
		Progress:       u8(50), // distinct pointer, same value
		Since:          "2026-12-06T08:00:00Z",
	}}
	if !AgentsEqual(base, same) {
		t.Fatal("AgentsEqual returned false for equal values with distinct Progress pointers")
	}

	diffProgress := slices.Clone(same)
	diffProgress[0].Progress = u8(51)
	if AgentsEqual(base, diffProgress) {
		t.Fatal("AgentsEqual returned true for different Progress values")
	}

	nilProgress := slices.Clone(same)
	nilProgress[0].Progress = nil
	if AgentsEqual(base, nilProgress) {
		t.Fatal("AgentsEqual returned true for non-nil vs nil Progress")
	}

	for name, mutate := range map[string]func(*Agent){
		"app":       func(a *Agent) { a.App = "codex" },
		"msg":       func(a *Agent) { a.Msg = "Other" },
		"prev_msg":  func(a *Agent) { a.PrevMsg = false },
		"cwd_label": func(a *Agent) { a.CwdLabel = "other" },
	} {
		cp := slices.Clone(same)
		mutate(&cp[0])
		if AgentsEqual(base, cp) {
			t.Errorf("AgentsEqual ignored %s difference", name)
		}
	}
}

func TestTypeAlertJSONAndHelpers(t *testing.T) {
	msg := Msg{
		Type: TypeAlert,
		Alert: &AlertEnvelope{
			ID:  "7db1c69df44fe30c6bfc54b6e4ad6da4",
			CT:  "Y2lwaGVydGV4dA==",
			Sig: "c2lnbmF0dXJl",
			Keys: map[string]string{
				"SHA256:testfp": "d3JhcHBlZGRlaw==",
			},
		},
	}
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(b)
	for _, want := range []string{
		`"type":"alert"`,
		`"alert":{`,
		`"id":"7db1c69df44fe30c6bfc54b6e4ad6da4"`,
		`"ct":"Y2lwaGVydGV4dA=="`,
		`"sig":"c2lnbmF0dXJl"`,
		`"keys":{"SHA256:testfp":"d3JhcHBlZGRlaw=="}`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("JSON missing %s: %s", want, raw)
		}
	}
	var got Msg
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != TypeAlert || got.Alert == nil ||
		got.Alert.ID != msg.Alert.ID || got.Alert.CT != msg.Alert.CT || got.Alert.Sig != msg.Alert.Sig ||
		len(got.Alert.Keys) != 1 || got.Alert.Keys["SHA256:testfp"] != "d3JhcHBlZGRlaw==" {
		t.Fatalf("round-trip = %+v, want %+v", got, msg)
	}

	// SanitizeAlertPayload validates version and delegates agent bounds to SanitizeAgents.
	u8 := func(v uint8) *uint8 { return &v }
	prog := u8(50)
	san, ok := SanitizeAlertPayload(AlertPayload{
		V: AlertPayloadVersion,
		Agent: Agent{
			Tab:      "pane\x00-1",
			Title:    strings.Repeat("中", 41),
			State:    "blocked",
			Kind:     "permission",
			Msg:      "\n\r",
			PrevMsg:  true,
			Progress: prog,
			Since:    "2026-12-04T12:00:00Z",
		},
	})
	if !ok {
		t.Fatal("SanitizeAlertPayload rejected valid payload")
	}
	*prog = 99
	if san.V != AlertPayloadVersion || san.Agent.Tab != "pane-1" ||
		len(san.Agent.Title) != MaxAgentFieldBytes || san.Agent.PrevMsg ||
		san.Agent.Progress == nil || *san.Agent.Progress != 50 {
		t.Fatalf("unexpected sanitized alert payload: %+v", san)
	}

	for _, bad := range []AlertPayload{
		{V: 0, Agent: Agent{Tab: "t1", State: "blocked"}},
		{V: 2, Agent: Agent{Tab: "t1", State: "blocked"}},
		{V: 1, Agent: Agent{Tab: "t1", State: "bogus"}},
		{V: 1, Agent: Agent{Tab: "t1", State: "working", Kind: "permission"}},
		{V: 1, Agent: Agent{Tab: "t1", State: "blocked", Since: "not-rfc3339"}},
		{V: 1, Agent: Agent{Tab: "t1", State: "working", Progress: u8(101)}},
	} {
		if _, ok := SanitizeAlertPayload(bad); ok {
			t.Errorf("SanitizeAlertPayload(%+v) = ok, want false", bad)
		}
	}

	// AlertID is 32 lowercase hex chars and NUL-delimited to prevent ambiguity.
	id1 := AlertID("room", "node", "tab", "blocked", "2026-12-04T12:00:00Z")
	if len(id1) != 32 {
		t.Fatalf("AlertID len = %d, want 32", len(id1))
	}
	if _, err := hex.DecodeString(id1); err != nil {
		t.Fatalf("AlertID not valid hex: %q (%v)", id1, err)
	}
	id2 := AlertID("roo", "mnode", "tab", "blocked", "2026-12-04T12:00:00Z")
	if id1 == id2 {
		t.Fatalf("AlertID collided across boundary: %q", id1)
	}

	// AlertEnvelopeWithinCap bounds checks.
	if AlertEnvelopeWithinCap(nil) {
		t.Error("AlertEnvelopeWithinCap(nil) = true, want false")
	}
	if AlertEnvelopeWithinCap(&AlertEnvelope{ID: "", CT: "a", Sig: "b"}) {
		t.Error("AlertEnvelopeWithinCap(empty ID) = true, want false")
	}
	if !AlertEnvelopeWithinCap(&AlertEnvelope{ID: strings.Repeat("a", MaxAlertIDBytes), CT: "a", Sig: "b"}) {
		t.Error("AlertEnvelopeWithinCap(64-byte ID) = false, want true")
	}
	if AlertEnvelopeWithinCap(&AlertEnvelope{ID: strings.Repeat("a", MaxAlertIDBytes+1), CT: "a", Sig: "b"}) {
		t.Error("AlertEnvelopeWithinCap(65-byte ID) = true, want false")
	}
	if AlertEnvelopeWithinCap(&AlertEnvelope{ID: id1, CT: strings.Repeat("A", MaxAlertEnvelopeBytes+1), Sig: "b"}) {
		t.Error("AlertEnvelopeWithinCap(oversized) = true, want false")
	}

	// Ed25519PubToX25519 rejects bad length and degenerate y = 1.
	if _, ok := Ed25519PubToX25519([]byte{1, 2, 3}); ok {
		t.Error("Ed25519PubToX25519 accepted short key")
	}
	var yOne [32]byte
	yOne[0] = 1
	if _, ok := Ed25519PubToX25519(yOne[:]); ok {
		t.Error("Ed25519PubToX25519 accepted degenerate y=1 key")
	}
}

func TestAlertEnvelopeGoldenVector(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "alert_envelope.json"))
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}
	var vec struct {
		HostSeed      string            `json:"host_seed"`
		RecipientSeed string            `json:"recipient_seed"`
		EphSeed       string            `json:"eph_seed"`
		RoomID        string            `json:"room_id"`
		NodeName      string            `json:"node_name"`
		ID            string            `json:"id"`
		Plaintext     string            `json:"plaintext"`
		DEK           string            `json:"dek"`
		Nonce         string            `json:"nonce"`
		WrapNonce     string            `json:"wrap_nonce"`
		CT            string            `json:"ct"`
		Sig           string            `json:"sig"`
		Keys          map[string]string `json:"keys"`
	}
	if err := json.Unmarshal(raw, &vec); err != nil {
		t.Fatalf("unmarshal golden fixture: %v", err)
	}

	decodeHex := func(name, s string, wantLen int) []byte {
		t.Helper()
		b, err := hex.DecodeString(s)
		if err != nil || len(b) != wantLen {
			t.Fatalf("bad %s: %v (len %d, want %d)", name, err, len(b), wantLen)
		}
		return b
	}
	hostSeed := decodeHex("host_seed", vec.HostSeed, ed25519.SeedSize)
	recipSeed := decodeHex("recipient_seed", vec.RecipientSeed, ed25519.SeedSize)
	ephSeed := decodeHex("eph_seed", vec.EphSeed, 32)
	dek := decodeHex("dek", vec.DEK, chacha20poly1305.KeySize)
	nonce := decodeHex("nonce", vec.Nonce, chacha20poly1305.NonceSize)
	wrapNonce := decodeHex("wrap_nonce", vec.WrapNonce, chacha20poly1305.NonceSize)

	// 1) Plaintext must parse as a valid {"v":1,"agent":{...}} AlertPayload.
	var payload AlertPayload
	if err := json.Unmarshal([]byte(vec.Plaintext), &payload); err != nil {
		t.Fatalf("plaintext is not valid AlertPayload: %v", err)
	}
	if _, ok := SanitizeAlertPayload(payload); !ok {
		t.Fatalf("SanitizeAlertPayload rejected golden plaintext: %+v", payload)
	}
	if payload.V != AlertPayloadVersion || payload.Agent.Tab != "pane-1" {
		t.Fatalf("unexpected golden plaintext payload: %+v", payload)
	}

	// 2) Reproduce id byte-for-byte via AlertID.
	wantID := AlertID(vec.RoomID, vec.NodeName, payload.Agent.Tab, payload.Agent.State, payload.Agent.Since)
	if vec.ID != wantID {
		t.Fatalf("pinned id mismatch:\ngot:  %s\nwant: %s", vec.ID, wantID)
	}

	// 3) Reproduce ct byte-for-byte via ChaCha20-Poly1305 with AAD "tunn-alert-v1:"+roomID+":"+id.
	payloadAEAD, err := chacha20poly1305.New(dek)
	if err != nil {
		t.Fatalf("chacha20poly1305.New(dek): %v", err)
	}
	aad := []byte("tunn-alert-v1:" + vec.RoomID + ":" + vec.ID)
	ctRaw := make([]byte, len(nonce), len(nonce)+len(vec.Plaintext)+payloadAEAD.Overhead())
	copy(ctRaw, nonce)
	ctRaw = payloadAEAD.Seal(ctRaw, nonce, []byte(vec.Plaintext), aad)
	wantCT := base64.StdEncoding.EncodeToString(ctRaw)
	if vec.CT != wantCT {
		t.Fatalf("pinned ct mismatch:\ngot:  %s\nwant: %s", vec.CT, wantCT)
	}

	// 4) Reproduce sig byte-for-byte over "tunn-alert-v1:"+roomID+":"+id+":"+ct.
	hostPriv := ed25519.NewKeyFromSeed(hostSeed)
	hostPub := hostPriv.Public().(ed25519.PublicKey)
	sigMsg := []byte("tunn-alert-v1:" + vec.RoomID + ":" + vec.ID + ":" + vec.CT)
	sigRaw := ed25519.Sign(hostPriv, sigMsg)
	wantSig := base64.StdEncoding.EncodeToString(sigRaw)
	if vec.Sig != wantSig {
		t.Fatalf("pinned sig mismatch:\ngot:  %s\nwant: %s", vec.Sig, wantSig)
	}
	if !ed25519.Verify(hostPub, sigMsg, sigRaw) {
		t.Fatal("ed25519.Verify failed on golden sig")
	}

	// 5) Derive recipient fingerprint and X25519 keys, reproduce keys[fp] byte-for-byte,
	//    and check unclamped SHA512(recipient_seed)[0:32] scalar derivation.
	recipPriv := ed25519.NewKeyFromSeed(recipSeed)
	recipEdPub := recipPriv.Public().(ed25519.PublicKey)
	sshPub, err := ssh.NewPublicKey(recipEdPub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	fp := ssh.FingerprintSHA256(sshPub)
	wrappedB64, ok := vec.Keys[fp]
	if !ok {
		t.Fatalf("golden keys missing recipient fp %q (have %v)", fp, vec.Keys)
	}
	if len(vec.Keys) != 1 {
		t.Fatalf("unexpected number of golden keys entries: %d", len(vec.Keys))
	}

	recipXPub, ok := Ed25519PubToX25519(recipEdPub)
	if !ok {
		t.Fatal("Ed25519PubToX25519 failed on golden recipient key")
	}

	// Recipient X25519 private scalar = SHA512(recipient_seed)[0:32], fed UNCLAMPED.
	h := sha512.Sum512(recipSeed)
	recipXPrivUnclamped := h[:32]
	derivedRecipXPub, err := curve25519.X25519(recipXPrivUnclamped, curve25519.Basepoint)
	if err != nil {
		t.Fatalf("curve25519.X25519(unclamped, Basepoint): %v", err)
	}
	if !bytes.Equal(derivedRecipXPub, recipXPub[:]) {
		t.Fatalf("unclamped scalar X25519 pub mismatch:\ngot:  %x\nwant: %x", derivedRecipXPub, recipXPub)
	}

	// Re-derive wrapped DEK entry from eph_seed + wrap_nonce.
	ephPub, err := curve25519.X25519(ephSeed, curve25519.Basepoint)
	if err != nil {
		t.Fatalf("curve25519.X25519(ephSeed, Basepoint): %v", err)
	}
	sharedEnc, err := curve25519.X25519(ephSeed, recipXPub[:])
	if err != nil {
		t.Fatalf("curve25519.X25519(ephSeed, recipXPub): %v", err)
	}
	salt := make([]byte, 0, 64)
	salt = append(salt, ephPub...)
	salt = append(salt, recipXPub[:]...)
	wrapKey := make([]byte, chacha20poly1305.KeySize)
	if _, err := io.ReadFull(hkdf.New(sha256.New, sharedEnc, salt, []byte("tunn-alert-dek-v1")), wrapKey); err != nil {
		t.Fatalf("hkdf: %v", err)
	}
	wrapAEAD, err := chacha20poly1305.New(wrapKey)
	if err != nil {
		t.Fatalf("chacha20poly1305.New(wrapKey): %v", err)
	}
	wantWrapped := make([]byte, 0, 32+chacha20poly1305.NonceSize+32+wrapAEAD.Overhead())
	wantWrapped = append(wantWrapped, ephPub...)
	wantWrapped = append(wantWrapped, wrapNonce...)
	wantWrapped = wrapAEAD.Seal(wantWrapped, wrapNonce, dek, nil)
	wantWrappedB64 := base64.StdEncoding.EncodeToString(wantWrapped)
	if wrappedB64 != wantWrappedB64 {
		t.Fatalf("pinned keys[%s] mismatch:\ngot:  %s\nwant: %s", fp, wrappedB64, wantWrappedB64)
	}

	// 6) Recipient decrypt path using unclamped SHA512(recipient_seed)[0:32].
	wrapped, err := base64.StdEncoding.DecodeString(wrappedB64)
	if err != nil {
		t.Fatalf("base64 decode keys[%s]: %v", fp, err)
	}
	if len(wrapped) != 92 {
		t.Fatalf("wrapped DEK length = %d, want 92", len(wrapped))
	}
	gotEphPub := wrapped[:32]
	gotWrapNonce := wrapped[32 : 32+chacha20poly1305.NonceSize]
	gotWrapCT := wrapped[32+chacha20poly1305.NonceSize:]

	sharedDec, err := curve25519.X25519(recipXPrivUnclamped, gotEphPub)
	if err != nil {
		t.Fatalf("curve25519.X25519(recipXPrivUnclamped, ephPub): %v", err)
	}
	decSalt := make([]byte, 0, 64)
	decSalt = append(decSalt, gotEphPub...)
	decSalt = append(decSalt, derivedRecipXPub...)
	decWrapKey := make([]byte, chacha20poly1305.KeySize)
	if _, err := io.ReadFull(hkdf.New(sha256.New, sharedDec, decSalt, []byte("tunn-alert-dek-v1")), decWrapKey); err != nil {
		t.Fatalf("hkdf dec: %v", err)
	}
	decWrapAEAD, err := chacha20poly1305.New(decWrapKey)
	if err != nil {
		t.Fatalf("chacha20poly1305.New(decWrapKey): %v", err)
	}
	recoveredDEK, err := decWrapAEAD.Open(nil, gotWrapNonce, gotWrapCT, nil)
	if err != nil {
		t.Fatalf("unwrap DEK failed: %v", err)
	}
	if !bytes.Equal(recoveredDEK, dek) {
		t.Fatalf("recovered DEK = %x, want %x", recoveredDEK, dek)
	}

	// 7) Open ct using the recovered DEK and verify plaintext byte-for-byte.
	ctBytes, err := base64.StdEncoding.DecodeString(vec.CT)
	if err != nil || len(ctBytes) < chacha20poly1305.NonceSize+chacha20poly1305.Overhead {
		t.Fatalf("decode ct: %v (len %d)", err, len(ctBytes))
	}
	decPayloadAEAD, err := chacha20poly1305.New(recoveredDEK)
	if err != nil {
		t.Fatalf("chacha20poly1305.New(recoveredDEK): %v", err)
	}
	plain, err := decPayloadAEAD.Open(nil, ctBytes[:chacha20poly1305.NonceSize], ctBytes[chacha20poly1305.NonceSize:], aad)
	if err != nil {
		t.Fatalf("open ct failed: %v", err)
	}
	if string(plain) != vec.Plaintext {
		t.Fatalf("opened plaintext = %q, want %q", string(plain), vec.Plaintext)
	}

	// 8) Envelope cap check: golden envelope fits; oversized envelope is rejected.
	env := &AlertEnvelope{ID: vec.ID, CT: vec.CT, Sig: vec.Sig, Keys: vec.Keys}
	if !AlertEnvelopeWithinCap(env) {
		t.Fatal("AlertEnvelopeWithinCap rejected golden envelope")
	}
	oversized := &AlertEnvelope{
		ID:   vec.ID,
		CT:   strings.Repeat("A", MaxAlertEnvelopeBytes+1),
		Sig:  vec.Sig,
		Keys: vec.Keys,
	}
	if AlertEnvelopeWithinCap(oversized) {
		t.Fatal("AlertEnvelopeWithinCap accepted frame past MaxAlertEnvelopeBytes")
	}

	// 9) Tampering checks: tampered ct rejected by signature AND AEAD; tampered sig/AAD/wrap rejected.
	tamperedCTBytes := append([]byte(nil), ctBytes...)
	tamperedCTBytes[len(tamperedCTBytes)-1] ^= 0xff
	tamperedCT := base64.StdEncoding.EncodeToString(tamperedCTBytes)
	if ed25519.Verify(hostPub, []byte("tunn-alert-v1:"+vec.RoomID+":"+vec.ID+":"+tamperedCT), sigRaw) {
		t.Fatal("signature unexpectedly verified over tampered ct")
	}
	if _, err := decPayloadAEAD.Open(nil, tamperedCTBytes[:chacha20poly1305.NonceSize], tamperedCTBytes[chacha20poly1305.NonceSize:], aad); err == nil {
		t.Fatal("tampered ct unexpectedly decrypted")
	}
	if _, err := decPayloadAEAD.Open(nil, ctBytes[:chacha20poly1305.NonceSize], ctBytes[chacha20poly1305.NonceSize:], []byte("tunn-alert-v1:wrong-room:"+vec.ID)); err == nil {
		t.Fatal("wrong AAD unexpectedly decrypted")
	}
	badSig := append([]byte(nil), sigRaw...)
	badSig[0] ^= 0xff
	if ed25519.Verify(hostPub, sigMsg, badSig) {
		t.Fatal("tampered sig unexpectedly verified")
	}
	badWrapped := append([]byte(nil), wrapped...)
	badWrapped[len(badWrapped)-1] ^= 0xff
	if _, err := decWrapAEAD.Open(nil, badWrapped[32:32+chacha20poly1305.NonceSize], badWrapped[32+chacha20poly1305.NonceSize:], nil); err == nil {
		t.Fatal("tampered wrapped DEK unexpectedly opened")
	}
}
