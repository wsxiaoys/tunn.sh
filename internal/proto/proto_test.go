package proto

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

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

// The direct-link preface carries a token and a flags byte (version 3) and its
// ack echoes the flags; an empty token (a LAN dial) is unambiguous, a version-2
// preface (an old caller) is still read with flags 0, and a bad
// magic/version/over-long token is rejected.
func TestDirectPrefaceRoundTrip(t *testing.T) {
	flagSets := []byte{0, DirectFlagResume, DirectFlagDiag, DirectFlagResume | DirectFlagDiag}
	for _, tok := range []string{"", "abc123", strings.Repeat("t", MaxDirectToken)} {
		for _, flags := range flagSets {
			var buf bytes.Buffer
			if err := WriteDirectHello(&buf, tok, flags); err != nil {
				t.Fatalf("token %q flags %d: write: %v", tok, flags, err)
			}
			got, gotFlags, err := ReadDirectHello(&buf)
			if err != nil || got != tok || gotFlags != flags {
				t.Fatalf("ReadDirectHello = %q,%d,%v; want %q,%d", got, gotFlags, err, tok, flags)
			}
		}
	}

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

	// A legacy version-2 hello and ack (no flags byte) are read with flags 0,
	// so an old caller is served unchanged.
	legacy := append([]byte(DirectMagic), DirectVersion2, 0x00, 0x03)
	legacy = append(legacy, "tok"...)
	if got, flags, err := ReadDirectHello(bytes.NewReader(legacy)); err != nil || got != "tok" || flags != 0 {
		t.Fatalf("legacy hello = %q,%d,%v; want tok,0,nil", got, flags, err)
	}
	if flags, err := ReadDirectAck(bytes.NewReader(append([]byte(DirectMagic), DirectVersion2))); err != nil || flags != 0 {
		t.Fatalf("legacy ack = %d,%v; want 0,nil", flags, err)
	}

	if err := WriteDirectHello(&bytes.Buffer{}, strings.Repeat("t", MaxDirectToken+1), 0); !errors.Is(err, ErrDirectPreface) {
		t.Errorf("over-long token: err = %v; want ErrDirectPreface", err)
	}
	for _, c := range []string{
		strings.Repeat("x", len(DirectMagic)) + "\x02\x00\x00", // wrong magic
		DirectMagic + "\x09\x00\x00",                           // wrong version
	} {
		if _, _, err := ReadDirectHello(strings.NewReader(c)); !errors.Is(err, ErrDirectPreface) {
			t.Errorf("%q: err = %v; want ErrDirectPreface", c, err)
		}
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
		Agents: []Agent{{
			Tab:            "pane-1",
			Title:          "fix bug",
			Workspace:      "ws-1",
			WorkspaceLabel: "api",
			Harness:        "claude",
			State:          "blocked",
			Kind:           "permission",
			Since:          "2026-12-04T12:00:00Z",
		}},
	}
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(b)
	for _, want := range []string{
		`"type":"agents"`,
		`"seq":7`,
		`"tab":"pane-1"`,
		`"title":"fix bug"`,
		`"workspace":"ws-1"`,
		`"workspace_label":"api"`,
		`"harness":"claude"`,
		`"state":"blocked"`,
		`"kind":"permission"`,
		`"since":"2026-12-04T12:00:00Z"`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("JSON missing %s: %s", want, raw)
		}
	}
	var got Msg
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != TypeAgents || got.Seq != 7 || len(got.Agents) != 1 || got.Agents[0] != msg.Agents[0] {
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
			Harness:        "clau\x1b[0mde\n\x00\x7f",
			State:          "working",
		},
		{
			Tab:     "pane-2",
			Title:   "fix: build error",
			Harness: "claude",
			State:   "idle",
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
	if a.Harness != "clau[0mde" {
		t.Errorf("Harness = %q, want %q", a.Harness, "clau[0mde")
	}
	for _, field := range []string{a.Tab, a.Title, a.Workspace, a.WorkspaceLabel, a.Harness} {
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
		Harness:        "cl\raude",
		State:          "idle",
	}})
	if !ok || len(got) != 1 {
		t.Fatalf("SanitizeAgents(CR/C1) = (%+v, %v)", got, ok)
	}
	if got[0].Tab != "p1" || got[0].Title != "abc" || got[0].Workspace != "ws" ||
		got[0].WorkspaceLabel != "lbl" || got[0].Harness != "claude" {
		t.Fatalf("CR/C1 not stripped cleanly: %+v", got[0])
	}
}
