package proto

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/stun"
)

// A punch probe must survive the rung-2 demux quic.Transport performs: its
// first byte has the two leading bits clear (so ReadNonQUICPacket routes it to
// us, not to the QUIC decoder), and it is not a STUN message (bytes 4..8 are
// not STUN's magic cookie).
func TestPunchProbeIsNonQUIC(t *testing.T) {
	t.Parallel()
	if link.PunchMagic[0]&0xc0 != 0 {
		t.Fatalf("PunchMagic starts 0x%02x; quic.Transport.ReadNonQUICPacket needs b[0]&0xc0 == 0", link.PunchMagic[0])
	}
	for _, tok := range []string{"", "tok", strings.Repeat("t", link.MaxPunchToken)} {
		for _, kind := range []byte{link.PunchKindPing, link.PunchKindPong} {
			p := link.EncodePunchProbe(kind, tok)
			if !link.IsPunchProbe(p) {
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
	t.Parallel()
	m := Msg{Type: TypeHello, Version: 1, Candidates: []link.Candidate{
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
	t.Parallel()
	// A live candidates refresh reuses the hello's Candidates field.
	b, err := json.Marshal(Msg{Type: TypeCandidates, Candidates: []link.Candidate{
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

	req := link.PunchReq{Token: "AQIDBA", Version: 1, Candidates: []link.Candidate{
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
	var gotReq link.PunchReq
	if err := ReadPunchLine(&buf, &gotReq); err != nil {
		t.Fatal(err)
	}
	if gotReq.Token != "AQIDBA" || gotReq.Version != 1 || len(gotReq.Candidates) != 2 ||
		gotReq.Candidates[0].Host != "10.0.0.5" || gotReq.Candidates[1].Type != "srflx" {
		t.Fatalf("PunchReq round-trip: %+v", gotReq)
	}

	resp := link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI", Candidates: []link.Candidate{
		{Type: "srflx", Host: "203.0.113.7", Port: 40000},
	}}
	buf.Reset()
	if err := WritePunchLine(&buf, resp); err != nil {
		t.Fatal(err)
	}
	var gotResp link.PunchResp
	if err := ReadPunchLine(&buf, &gotResp); err != nil {
		t.Fatal(err)
	}
	if !gotResp.OK || gotResp.HostKey != resp.HostKey || len(gotResp.Candidates) != 1 {
		t.Fatalf("PunchResp round-trip: %+v", gotResp)
	}

	// An error response round-trips too.
	buf.Reset()
	if err := WritePunchLine(&buf, link.PunchResp{OK: false, Error: "no punch"}); err != nil {
		t.Fatal(err)
	}
	var gotErr link.PunchResp
	if err := ReadPunchLine(&buf, &gotErr); err != nil {
		t.Fatal(err)
	}
	if gotErr.OK || gotErr.Error != "no punch" {
		t.Fatalf("error PunchResp round-trip: %+v", gotErr)
	}
}

// The relay signaling structs survive a JSON line round-trip in both
// directions, and the line reader is bounded.
func TestRelayLineRoundTrip(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	req := link.RelayReq{Version: 1, Candidates: []link.Candidate{{Type: "srflx", Host: "198.51.100.9", Port: 5000}}}
	if err := WriteRelayLine(&buf, req); err != nil {
		t.Fatal(err)
	}
	var gotReq link.RelayReq
	if err := ReadRelayLine(&buf, &gotReq); err != nil || gotReq.Version != 1 || len(gotReq.Candidates) != 1 {
		t.Fatalf("RelayReq round-trip = %+v, %v", gotReq, err)
	}

	resp := link.RelayResp{OK: true, Relays: []link.RelayOffer{{
		Name: "relay", VNI: 0x123456, Token: "tok_a",
		TargetHostKey: "ssh-ed25519 AAAA", PunchToken: "punch_1",
		Candidates: []link.Candidate{{Type: "host", Host: "10.0.0.4", Port: 2222}},
	}}}
	buf.Reset()
	if err := WriteRelayLine(&buf, resp); err != nil {
		t.Fatal(err)
	}
	var gotResp link.RelayResp
	if err := ReadRelayLine(&buf, &gotResp); err != nil || !gotResp.OK || len(gotResp.Relays) != 1 ||
		gotResp.Relays[0].Token != "tok_a" || gotResp.Relays[0].VNI != 0x123456 ||
		gotResp.Relays[0].TargetHostKey != "ssh-ed25519 AAAA" || gotResp.Relays[0].PunchToken != "punch_1" {
		t.Fatalf("RelayResp round-trip = %+v, %v", gotResp, err)
	}

	ctrl := link.RelayControl{
		Role: "relay", VNI: 0x123456, TokenA: "a", TokenB: "b",
		PeerBCands:            []link.Candidate{{Type: "srflx", Host: "203.0.113.1", Port: 9}},
		BindLifetimeMs:        15000,
		SteadyStateLifetimeMs: 600000,
	}
	buf.Reset()
	if err := WriteRelayLine(&buf, ctrl); err != nil {
		t.Fatal(err)
	}
	var gotCtrl link.RelayControl
	if err := ReadRelayLine(&buf, &gotCtrl); err != nil || gotCtrl.Role != "relay" ||
		gotCtrl.VNI != 0x123456 || gotCtrl.TokenA != "a" || gotCtrl.TokenB != "b" ||
		gotCtrl.BindLifetimeMs != 15000 || gotCtrl.SteadyStateLifetimeMs != 600000 {
		t.Fatalf("RelayControl round-trip = %+v, %v", gotCtrl, err)
	}
	var ack link.RelayControlResp
	buf.Reset()
	if err := WriteRelayLine(&buf, link.RelayControlResp{OK: true}); err != nil {
		t.Fatal(err)
	}
	if err := ReadRelayLine(&buf, &ack); err != nil || !ack.OK {
		t.Fatalf("RelayControlResp round-trip = %+v, %v", ack, err)
	}

	// A line over the bound is refused rather than buffered without limit.
	big := link.RelayResp{Relays: []link.RelayOffer{{Name: strings.Repeat("x", maxPunchLine)}}}
	if err := WriteRelayLine(&bytes.Buffer{}, big); err == nil {
		t.Error("over-long relay line was written; want an error")
	}
}

// The rung-3 ServerName carries the punch token and the hello flags as three
// DNS labels; a full round-trip must reproduce both, every flag combination
// included, and each label must stay within the 63-character DNS limit.
func TestDirectSNIRoundTrip(t *testing.T) {
	t.Parallel()
	tokens := []string{
		"t",
		"0123456789abcdef0123456789abcdef", // 16 bytes, 32 hex chars
		strings.Repeat("a", link.MaxDirectSNIToken),
	}
	flags := []byte{0, link.DirectFlagResume, link.DirectFlagDiag, link.DirectFlagResume | link.DirectFlagDiag, 0xff}
	for _, tok := range tokens {
		for _, f := range flags {
			sni := link.EncodeDirectSNI(tok, f)
			if sni == "" {
				t.Fatalf("EncodeDirectSNI(%q, %d) = \"\"; want a ServerName", tok, f)
			}
			for _, label := range strings.Split(sni, ".") {
				if len(label) > 63 {
					t.Fatalf("EncodeDirectSNI(%q, %d) = %q; label %q exceeds 63 chars", tok, f, sni, label)
				}
			}
			gotTok, gotFlags, ok := link.ParseDirectSNI(sni)
			if !ok || gotTok != tok || gotFlags != f {
				t.Fatalf("ParseDirectSNI(%q) = (%q, %d, %v); want (%q, %d, true)", sni, gotTok, gotFlags, ok, tok, f)
			}
		}
	}
}

// A token that cannot fit a single DNS label (empty or over MaxDirectSNIToken)
// yields no ServerName, so the caller falls back to the rung-2 stream preface.
func TestDirectSNIEncodeRejectsUntransportable(t *testing.T) {
	t.Parallel()
	if got := link.EncodeDirectSNI("", 0); got != "" {
		t.Errorf("EncodeDirectSNI(\"\", 0) = %q; want \"\"", got)
	}
	if got := link.EncodeDirectSNI(strings.Repeat("z", link.MaxDirectSNIToken+1), 0); got != "" {
		t.Errorf("EncodeDirectSNI(oversized) = %q; want \"\"", got)
	}
}

// Any ServerName that is not exactly <hex-token>.<2-hex-flags>.tunn is refused,
// so a foreign SNI is never mistaken for a tunn handshake token.
func TestDirectSNIParseRejectsMalformed(t *testing.T) {
	t.Parallel()
	oversized := strings.Repeat("ab", link.MaxDirectSNIToken+1) + ".00.tunn"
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
		if tok, f, ok := link.ParseDirectSNI(sni); ok {
			t.Errorf("ParseDirectSNI(%q) = (%q, %d, true); want ok=false", sni, tok, f)
		}
	}
}

// A parsed ServerName preserves an arbitrary binary token byte-for-byte, so a
// token is never silently altered on the wire.
func TestDirectSNIBinaryTokenRoundTrip(t *testing.T) {
	t.Parallel()
	tok := string([]byte{0x00, 0xff, 0x10, 0xab, 0x7f, 0x01})
	sni := link.EncodeDirectSNI(tok, link.DirectFlagDiag)
	gotTok, gotFlags, ok := link.ParseDirectSNI(sni)
	if !ok || gotTok != tok || gotFlags != link.DirectFlagDiag {
		t.Fatalf("binary token round-trip = (%q, %d, %v); want (%q, %d, true)", gotTok, gotFlags, ok, tok, link.DirectFlagDiag)
	}
}

// A ticket-only ServerName ("t.<hex(flags)>.tunn") round-trips its flags, and
// the two SNI forms never collide: ParseDirectSNI rejects a ticket name and
// ParseDirectTicketSNI rejects a token name (including a token whose hex is
// literally "74", the encoding of the "t" label).
func TestDirectTicketSNIRoundTripAndNonCollision(t *testing.T) {
	t.Parallel()
	flags := []byte{0, link.DirectFlagResume, link.DirectFlagDiag, link.DirectFlagResume | link.DirectFlagDiag, 0xff}
	for _, f := range flags {
		sni := link.EncodeDirectTicketSNI(f)
		gotFlags, ok := link.ParseDirectTicketSNI(sni)
		if !ok || gotFlags != f {
			t.Fatalf("ParseDirectTicketSNI(%q) = (%d, %v); want (%d, true)", sni, gotFlags, ok, f)
		}
		// A ticket name is never a token name.
		if tok, ff, ok := link.ParseDirectSNI(sni); ok {
			t.Fatalf("ParseDirectSNI(%q) = (%q, %d, true); a ticket SNI must not parse as a token", sni, tok, ff)
		}
	}

	// A token SNI is never a ticket name — even the "t" token, whose hex is 74.
	for _, tok := range []string{"t", "0123456789abcdef0123456789abcdef"} {
		sni := link.EncodeDirectSNI(tok, link.DirectFlagDiag)
		if f, ok := link.ParseDirectTicketSNI(sni); ok {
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
		if f, ok := link.ParseDirectTicketSNI(sni); ok {
			t.Errorf("ParseDirectTicketSNI(%q) = (%d, true); want ok=false", sni, f)
		}
	}
}

func TestTypePresenceJSONAndSanitize(t *testing.T) {
	t.Parallel()
	msg := Msg{
		Type: TypePresence,
		Seq:  7,
		Blob: &PresenceBlob{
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
		`"type":"presence"`,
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
	if got.Type != TypePresence || got.Seq != 7 || got.Blob == nil ||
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestSanitizeAgentsRichFieldsAndProgress(t *testing.T) {
	t.Parallel()
	u8 := func(v uint8) *uint8 { return &v }

	longUTF8 := strings.Repeat("中", 41) // 123 B -> 120 B (40 runes)
	prog := u8(42)
	in := []Agent{
		{
			Tab:      "t1",
			Title:    "Fix auth",
			App:      "claude\x1b[31m\n",
			Cwd:      "~/Projects/\x00api\x7f/" + longUTF8,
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
	if len(got[1].Cwd) > MaxAgentFieldBytes || !strings.HasPrefix(got[1].Cwd, "~/Projects/api/") {
		t.Errorf("got[1].Cwd = %q (%d B), want cleaned & truncated", got[1].Cwd, len(got[1].Cwd))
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
	t.Parallel()
	u8 := func(v uint8) *uint8 { return &v }

	base := []Agent{{
		Tab:            "t1",
		Title:          "Fix auth",
		App:            "claude",
		Workspace:      "ws-1",
		WorkspaceLabel: "api",
		Cwd:            "~/Projects/sub",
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
		Cwd:            "~/Projects/sub",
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
		"cwd":       func(a *Agent) { a.Cwd = "~/Projects/other" },
		"cwd_label": func(a *Agent) { a.CwdLabel = "other" },
		"snippet":   func(a *Agent) { a.Snippet = "line1\nline2" },
	} {
		cp := slices.Clone(same)
		mutate(&cp[0])
		if AgentsEqual(base, cp) {
			t.Errorf("AgentsEqual ignored %s difference", name)
		}
	}
}

func TestTypePushJSONAndHelpers(t *testing.T) {
	t.Parallel()
	msg := Msg{
		Type: TypePush,
		Push: &PushEnvelope{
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
		`"type":"push"`,
		`"push":{`,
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
	if got.Type != TypePush || got.Push == nil ||
		got.Push.ID != msg.Push.ID || got.Push.CT != msg.Push.CT || got.Push.Sig != msg.Push.Sig ||
		len(got.Push.Keys) != 1 || got.Push.Keys["SHA256:testfp"] != "d3JhcHBlZGRlaw==" {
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

	// PushEnvelopeWithinCap bounds checks.
	if PushEnvelopeWithinCap(nil) {
		t.Error("PushEnvelopeWithinCap(nil) = true, want false")
	}
	if PushEnvelopeWithinCap(&PushEnvelope{ID: "", CT: "a", Sig: "b"}) {
		t.Error("PushEnvelopeWithinCap(empty ID) = true, want false")
	}
	if !PushEnvelopeWithinCap(&PushEnvelope{ID: strings.Repeat("a", MaxPushIDBytes), CT: "a", Sig: "b"}) {
		t.Error("PushEnvelopeWithinCap(64-byte ID) = false, want true")
	}
	if PushEnvelopeWithinCap(&PushEnvelope{ID: strings.Repeat("a", MaxPushIDBytes+1), CT: "a", Sig: "b"}) {
		t.Error("PushEnvelopeWithinCap(65-byte ID) = true, want false")
	}
	if PushEnvelopeWithinCap(&PushEnvelope{ID: id1, CT: strings.Repeat("A", MaxPushEnvelopeBytes+1), Sig: "b"}) {
		t.Error("PushEnvelopeWithinCap(oversized) = true, want false")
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

func TestSanitizeAlertPayloadSnippet(t *testing.T) {
	t.Parallel()
	// Preserves up to MaxAlertSnippetLines lines, strips C0/DEL/C1 controls,
	// normalizes CRLF, and drops blank lines.
	raw := "line0-dropped\r\n\r\n  line1\x00\x07  \n\tline2\x7f\nline3\u0085\nline4\nline5\n\n"
	san, ok := SanitizeAlertPayload(AlertPayload{
		V:       AlertPayloadVersion,
		Agent:   Agent{Tab: "t1", State: "blocked", Kind: "permission"},
		Snippet: raw,
	})
	if !ok {
		t.Fatal("SanitizeAlertPayload rejected valid payload with snippet")
	}
	want := "line1\nline2\nline3\nline4\nline5"
	if san.Snippet != want {
		t.Fatalf("Snippet = %q, want %q", san.Snippet, want)
	}

	// UTF-8 byte cap never splits multi-byte runes.
	cjk := strings.Repeat("中", 120) // 360 bytes > 300
	sanCJK, ok := SanitizeAlertPayload(AlertPayload{
		V:       AlertPayloadVersion,
		Agent:   Agent{Tab: "t1", State: "blocked"},
		Snippet: cjk,
	})
	if !ok {
		t.Fatal("SanitizeAlertPayload rejected CJK snippet")
	}
	if len(sanCJK.Snippet) != MaxAlertSnippetBytes {
		t.Fatalf("len(sanCJK.Snippet) = %d, want %d", len(sanCJK.Snippet), MaxAlertSnippetBytes)
	}

	// SanitizeAgents sanitizes Agent.Snippet with CleanAlertSnippet (preserving
	// newlines, stripping control bytes, bounding lines and UTF-8 bytes).
	sanSnip, ok := SanitizeAgents([]Agent{{
		Tab:     "t1",
		State:   "blocked",
		Kind:    "permission",
		Snippet: "drop0\r\n\r\n  l1\x00  \n\tl2\x7f\nl3\nl4\nl5\n",
	}})
	if !ok || len(sanSnip) != 1 || sanSnip[0].Snippet != "l1\nl2\nl3\nl4\nl5" {
		t.Fatalf("SanitizeAgents(snippet) = (%+v, %v), want l1..l5", sanSnip, ok)
	}

	// SanitizeAlertPayload clears Agent.Snippet so push envelopes never
	// duplicate the snippet inside agent.snippet.
	sanDedup, ok := SanitizeAlertPayload(AlertPayload{
		V: AlertPayloadVersion,
		Agent: Agent{
			Tab:     "t1",
			State:   "blocked",
			Kind:    "permission",
			Snippet: "line1\nline2",
		},
		Snippet: "line1\nline2",
	})
	if !ok {
		t.Fatal("SanitizeAlertPayload rejected payload with Agent.Snippet")
	}
	if sanDedup.Agent.Snippet != "" {
		t.Fatalf("sanDedup.Agent.Snippet = %q, want empty", sanDedup.Agent.Snippet)
	}
	if sanDedup.Snippet != "line1\nline2" {
		t.Fatalf("sanDedup.Snippet = %q, want line1\\nline2", sanDedup.Snippet)
	}

	// Empty / control-only snippet omits "snippet" from marshaled JSON.
	sanEmpty, ok := SanitizeAlertPayload(AlertPayload{
		V:       AlertPayloadVersion,
		Agent:   Agent{Tab: "t1", State: "error"},
		Snippet: "  \x00\r\n\t  ",
	})
	if !ok {
		t.Fatal("SanitizeAlertPayload rejected empty snippet")
	}
	if sanEmpty.Snippet != "" {
		t.Fatalf("sanEmpty.Snippet = %q, want empty", sanEmpty.Snippet)
	}
	b, err := json.Marshal(sanEmpty)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"snippet"`) {
		t.Fatalf("empty snippet was not omitted from JSON: %s", b)
	}
}

func TestTypePushDismissJSONAndCap(t *testing.T) {
	t.Parallel()
	msg := Msg{
		Type: TypePushDismiss,
		Dismiss: &PushDismiss{
			ID:  "7db1c69df44fe30c6bfc54b6e4ad6da4",
			Sig: "c2lnbmF0dXJl",
		},
	}
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(b)
	for _, want := range []string{
		`"type":"push_dismiss"`,
		`"dismiss":{`,
		`"id":"7db1c69df44fe30c6bfc54b6e4ad6da4"`,
		`"sig":"c2lnbmF0dXJl"`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("JSON missing %s: %s", want, raw)
		}
	}
	var got Msg
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != TypePushDismiss || got.Dismiss == nil ||
		got.Dismiss.ID != msg.Dismiss.ID || got.Dismiss.Sig != msg.Dismiss.Sig {
		t.Fatalf("round-trip = %+v, want %+v", got, msg)
	}

	if PushDismissWithinCap(nil) {
		t.Error("PushDismissWithinCap(nil) = true, want false")
	}
	if PushDismissWithinCap(&PushDismiss{ID: "", Sig: "sig"}) {
		t.Error("PushDismissWithinCap(empty ID) = true, want false")
	}
	if PushDismissWithinCap(&PushDismiss{ID: strings.Repeat("a", MaxPushIDBytes+1), Sig: "sig"}) {
		t.Error("PushDismissWithinCap(65-byte ID) = true, want false")
	}
	if !PushDismissWithinCap(&PushDismiss{ID: strings.Repeat("a", MaxPushIDBytes), Sig: "sig"}) {
		t.Error("PushDismissWithinCap(64-byte ID) = false, want true")
	}
	if PushDismissWithinCap(&PushDismiss{ID: "id-1", Sig: ""}) {
		t.Error("PushDismissWithinCap(empty Sig) = true, want false")
	}
	if PushDismissWithinCap(&PushDismiss{ID: "id-1", Sig: strings.Repeat("A", MaxPushDismissBytes)}) {
		t.Error("PushDismissWithinCap(oversized Sig) = true, want false")
	}
	if !PushDismissWithinCap(msg.Dismiss) {
		t.Error("PushDismissWithinCap(valid) = false, want true")
	}
}

func TestPresenceCountersAndLiveFieldsJSON(t *testing.T) {
	t.Parallel()
	if got := CountAgents(nil); !got.Equal(PresenceCounters{}) || !got.Valid() {
		t.Fatalf("CountAgents(nil) = %+v", got)
	}

	agents := []Agent{
		{Tab: "1", State: "working"},
		{Tab: "2", State: "working"},
		{Tab: "3", State: "blocked", Kind: "permission"},
		{Tab: "4", State: "error"},
		{Tab: "5", State: "done"},
		{Tab: "6", State: "idle"},
		{Tab: "7", State: "unknown"},
	}
	got := CountAgents(agents)
	want := PresenceCounters{"working": 2, "blocked": 1, "error": 1, "done": 1}
	if !got.Equal(want) || !got.Valid() {
		t.Fatalf("CountAgents = %+v, want %+v", got, want)
	}

	many := make([]Agent, MaxAgentsPerNode+10)
	for i := range many {
		many[i] = Agent{Tab: fmt.Sprintf("t%d", i), State: "working"}
	}
	capped := CountAgents(many)
	if capped["working"] != MaxAgentsPerNode || !capped.Valid() {
		t.Fatalf("capped CountAgents = %+v, want working=%d", capped, MaxAgentsPerNode)
	}

	// Valid() enforces sum <= 32, len <= 8, key ^[a-z0-9_-]{1,24}$.
	if (PresenceCounters{"working": 20, "blocked": 10, "error": 2, "done": 1}).Valid() {
		t.Fatal("Valid() = true for sum 33, want false")
	}
	if !(PresenceCounters{"working": 20, "blocked": 10, "error": 1, "done": 1}).Valid() {
		t.Fatal("Valid() = false for sum 32, want true")
	}
	if (PresenceCounters{"a": 1, "b": 1, "c": 1, "d": 1, "e": 1, "f": 1, "g": 1, "h": 1, "i": 1}).Valid() {
		t.Fatal("Valid() = true for 9 keys, want false")
	}
	for _, badKey := range []string{"", "BadKey", "bad key", "a:b", strings.Repeat("a", 25)} {
		if (PresenceCounters{badKey: 1}).Valid() {
			t.Errorf("Valid() = true for bad key %q, want false", badKey)
		}
	}
	for _, goodKey := range []string{"agents", "app-1", "my_topic_2"} {
		if !ValidPresenceKey(goodKey) {
			t.Errorf("ValidPresenceKey(%q) = false", goodKey)
		}
	}
	for _, badKey := range []string{"", "-bad", "_bad", "Bad", "a:b", strings.Repeat("a", 33)} {
		if ValidPresenceKey(badKey) {
			t.Errorf("ValidPresenceKey(%q) = true", badKey)
		}
	}

	var nilCounters *PresenceCounters
	if nilCounters.Clone() != nil {
		t.Fatal("nil.Clone() != nil")
	}
	cp := (&got).Clone()
	if cp == nil || !cp.Equal(got) {
		t.Fatalf("Clone() = %+v, want %+v", cp, got)
	}
	(*cp)["working"] = 99
	if got["working"] != 2 {
		t.Fatal("mutating Clone() mutated original")
	}

	// JSON round-trip for Key, Counters, and LiveCounts on Msg.
	welcome := Msg{Type: TypeWelcome, Room: "r1", Name: "gpu", LiveCounts: true}
	b, err := json.Marshal(welcome)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"live_counts":true`) {
		t.Fatalf("welcome JSON missing live_counts: %s", b)
	}

	presenceMsg := Msg{
		Type:     TypePresence,
		Key:      "agents",
		Seq:      3,
		Blob:     &PresenceBlob{CT: "ct", Sig: "sig"},
		Counters: &want,
	}
	b, err = json.Marshal(presenceMsg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"key":"agents"`) || !strings.Contains(string(b), `"counters":{`) {
		t.Fatalf("presence JSON missing key/counters: %s", b)
	}
	var gotPresence Msg
	if err := json.Unmarshal(b, &gotPresence); err != nil {
		t.Fatal(err)
	}
	if gotPresence.Key != "agents" || gotPresence.Counters == nil || !gotPresence.Counters.Equal(want) {
		t.Fatalf("round-trip Presence = %+v, want key=agents counters=%+v", gotPresence, want)
	}

	noCounters, err := json.Marshal(Msg{Type: TypePresence, Key: "agents", Seq: 4, Blob: &PresenceBlob{CT: "ct", Sig: "sig"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(noCounters), "counters") {
		t.Fatalf("nil Counters must be omitted: %s", noCounters)
	}
}

func TestAgentSinceTime(t *testing.T) {
	t.Parallel()

	wantUTC := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	if got, ok := AgentSinceTime("2026-12-04T12:00:00Z"); !ok || !got.Equal(wantUTC) {
		t.Fatalf("AgentSinceTime(UTC) = (%v, %v), want (%v, true)", got, ok, wantUTC)
	}
	if got, ok := AgentSinceTime("2026-12-04T14:00:00+02:00"); !ok || !got.Equal(wantUTC) {
		t.Fatalf("AgentSinceTime(offset) = (%v, %v), want (%v, true)", got, ok, wantUTC)
	}

	for _, bad := range []string{
		"",
		"not-a-timestamp",
		"2026-12-04 12:00:00",
		"2026-12-04T12:00:00." + strings.Repeat("0", 50) + "Z",
	} {
		if got, ok := AgentSinceTime(bad); ok || !got.IsZero() {
			t.Fatalf("AgentSinceTime(%q) = (%v, %v), want (zero, false)", bad, got, ok)
		}
	}
}

// A hello carrying Client round-trips through JSON with all three sub-fields
// intact, and a Msg with no Client marshals with no "client" key.
func TestClientBuildJSON(t *testing.T) {
	t.Parallel()
	want := &ClientBuild{
		Version: "v1.2.3",
		Commit:  "9bc0aad12083",
		SHA256:  "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
	}
	m := Msg{
		Type:     TypeHello,
		Version:  Version,
		Platform: "linux/amd64",
		Client:   want,
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(m); err != nil {
		t.Fatal(err)
	}
	raw := buf.String()
	for _, sub := range []string{
		`"client":{`,
		`"version":"v1.2.3"`,
		`"commit":"9bc0aad12083"`,
		`"sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"`,
	} {
		if !strings.Contains(raw, sub) {
			t.Errorf("hello JSON missing %s: %s", sub, raw)
		}
	}
	var got Msg
	if err := json.NewDecoder(&buf).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Client == nil || *got.Client != *want {
		t.Fatalf("round-trip Client = %+v, want %+v", got.Client, want)
	}

	b, err := json.Marshal(Msg{Type: TypeHello, Version: Version})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"client"`) {
		t.Fatalf("a hello with nil Client must omit the client key: %s", b)
	}
}

func TestReadRawLineBufio(t *testing.T) {
	t.Parallel()

	t.Run("normal_and_multiline", func(t *testing.T) {
		br := bufio.NewReader(strings.NewReader("first\nsecond\nthird\n"))
		for _, want := range []string{"first", "second", "third"} {
			got, err := ReadRawLine(br)
			if err != nil || string(got) != want {
				t.Fatalf("ReadRawLine = (%q, %v), want (%q, nil)", got, err, want)
			}
		}
		if _, err := ReadRawLine(br); !errors.Is(err, io.EOF) {
			t.Fatalf("after last line: err = %v, want io.EOF", err)
		}
	})

	t.Run("empty_line", func(t *testing.T) {
		got, err := ReadRawLine(bufio.NewReader(strings.NewReader("\n")))
		if err != nil || got != nil {
			t.Fatalf("ReadRawLine(\\n) = (%#v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("exact_max_length", func(t *testing.T) {
		want := strings.Repeat("a", maxPunchLine)
		got, err := ReadRawLine(bufio.NewReader(strings.NewReader(want + "\n")))
		if err != nil || string(got) != want {
			t.Fatalf("ReadRawLine(maxPunchLine) = (len %d, %v), want (len %d, nil)", len(got), err, len(want))
		}
	})

	t.Run("exceeds_max_length_with_newline", func(t *testing.T) {
		big := strings.Repeat("a", maxPunchLine+1) + "\n"
		if _, err := ReadRawLine(bufio.NewReader(strings.NewReader(big))); err == nil || err.Error() != "signaling: line too long" {
			t.Fatalf("ReadRawLine(max+1 + \\n) err = %v, want signaling: line too long", err)
		}
	})

	t.Run("exceeds_max_length_eof", func(t *testing.T) {
		big := strings.Repeat("a", maxPunchLine+1)
		if _, err := ReadRawLine(bufio.NewReader(strings.NewReader(big))); err == nil || err.Error() != "signaling: line too long" {
			t.Fatalf("ReadRawLine(max+1 EOF) err = %v, want signaling: line too long", err)
		}
	})

	t.Run("exceeds_bufio_buffer_size", func(t *testing.T) {
		want := strings.Repeat("xy", 40) // 80 bytes > 16-byte buffer
		br := bufio.NewReaderSize(strings.NewReader(want+"\nnext\n"), 16)
		got, err := ReadRawLine(br)
		if err != nil || string(got) != want {
			t.Fatalf("ReadRawLine(small buf) = (%q, %v), want (%q, nil)", got, err, want)
		}
		got2, err := ReadRawLine(br)
		if err != nil || string(got2) != "next" {
			t.Fatalf("second line = (%q, %v), want (%q, nil)", got2, err, "next")
		}
	})

	t.Run("eof_without_newline", func(t *testing.T) {
		if _, err := ReadRawLine(bufio.NewReader(strings.NewReader("partial"))); !errors.Is(err, io.EOF) {
			t.Fatalf("ReadRawLine(partial) err = %v, want io.EOF", err)
		}
	})

	t.Run("no_slice_aliasing", func(t *testing.T) {
		br := bufio.NewReader(strings.NewReader("aaaa\nbbbb\n"))
		l1, err := ReadRawLine(br)
		if err != nil {
			t.Fatal(err)
		}
		l2, err := ReadRawLine(br)
		if err != nil {
			t.Fatal(err)
		}
		l2[0] = 'Z'
		if string(l1) != "aaaa" {
			t.Fatalf("l1 mutated to %q after modifying l2", l1)
		}
	})

	t.Run("unbuffered_no_overread", func(t *testing.T) {
		r := strings.NewReader("hello\nremaining")
		got, err := ReadRawLine(r)
		if err != nil || string(got) != "hello" {
			t.Fatalf("ReadRawLine(unbuffered) = (%q, %v), want (hello, nil)", got, err)
		}
		rest, _ := io.ReadAll(r)
		if string(rest) != "remaining" {
			t.Fatalf("unbuffered over-read: remaining = %q, want %q", rest, "remaining")
		}
	})
}

func TestWelcomeDownloadURLJSON(t *testing.T) {
	t.Parallel()
	const dlURL = "https://github.com/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64"
	m := Msg{Type: TypeWelcome, Version: Version, Room: "r1", Name: "n1", Build: "abcd", DownloadURL: dlURL}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"download_url":"`+dlURL+`"`) {
		t.Fatalf("welcome JSON missing download_url: %s", b)
	}
	var got Msg
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.DownloadURL != dlURL {
		t.Fatalf("DownloadURL = %q, want %q", got.DownloadURL, dlURL)
	}

	b, err = json.Marshal(Msg{Type: TypeWelcome, Version: Version, Room: "r1", Name: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "download_url") {
		t.Fatalf("empty DownloadURL must be omitted: %s", b)
	}
}

type bufReadWriteCloser struct {
	*bytes.Reader
}

func (bufReadWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (bufReadWriteCloser) Close() error                { return nil }

func TestConnRecvBoundsLine(t *testing.T) {
	t.Parallel()

	t.Run("normal_and_eof_partial_line", func(t *testing.T) {
		raw := "{\"type\":\"hello\",\"version\":1}\n{\"type\":\"welcome\",\"room\":\"r1\"}"
		c := NewConn(bufReadWriteCloser{bytes.NewReader([]byte(raw))})
		m1, err := c.Recv()
		if err != nil || m1.Type != TypeHello || m1.Version != 1 {
			t.Fatalf("Recv 1 = (%+v, %v), want hello v1", m1, err)
		}
		m2, err := c.Recv()
		if err != nil || m2.Type != TypeWelcome || m2.Room != "r1" {
			t.Fatalf("Recv 2 (EOF without trailing newline) = (%+v, %v), want welcome r1", m2, err)
		}
		if _, err := c.Recv(); !errors.Is(err, io.EOF) {
			t.Fatalf("Recv 3 = %v, want io.EOF", err)
		}
	})

	t.Run("oversized_with_newline", func(t *testing.T) {
		big := `{"type":"hello","host_key":"` + strings.Repeat("a", maxControlLine) + "\"}\n"
		c := NewConn(bufReadWriteCloser{bytes.NewReader([]byte(big))})
		if _, err := c.Recv(); err == nil || !strings.Contains(err.Error(), "line too long") {
			t.Fatalf("Recv(oversized) = %v, want line too long", err)
		}
	})

	t.Run("oversized_without_newline", func(t *testing.T) {
		big := strings.Repeat("x", maxControlLine+1024)
		c := NewConn(bufReadWriteCloser{bytes.NewReader([]byte(big))})
		if _, err := c.Recv(); err == nil || !strings.Contains(err.Error(), "line too long") {
			t.Fatalf("Recv(oversized no newline) = %v, want line too long", err)
		}
	})
}

func TestRotateKeyMessagesAndTranscript(t *testing.T) {
	t.Parallel()
	// TypeWelcome with NodeKey and RotateChallenge round-trips; empty values are omitted.
	w := Msg{Type: TypeWelcome, Version: Version, Room: "r1", Name: "n1", NodeKey: "ssh-ed25519 AAAA", RotateChallenge: "nonce123"}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"node_key":"ssh-ed25519 AAAA"`) {
		t.Fatalf("welcome JSON missing node_key: %s", b)
	}
	if !strings.Contains(string(b), `"rotate_challenge":"nonce123"`) {
		t.Fatalf("welcome JSON missing rotate_challenge: %s", b)
	}
	var gotW Msg
	if err := json.Unmarshal(b, &gotW); err != nil || gotW.NodeKey != w.NodeKey || gotW.RotateChallenge != "nonce123" {
		t.Fatalf("unmarshal welcome = (%+v, %v)", gotW, err)
	}
	bEmpty, err := json.Marshal(Msg{Type: TypeWelcome, Version: Version, Room: "r1", Name: "n1"})
	if err != nil || strings.Contains(string(bEmpty), "rotate_challenge") || strings.Contains(string(bEmpty), "node_key") {
		t.Fatalf("empty NodeKey/RotateChallenge must be omitted: %s (%v)", bEmpty, err)
	}

	// TypeRotateKey & TypeRotateKeyAck round-trip cleanly.
	req := Msg{Type: TypeRotateKey, NewKey: "ssh-ed25519 AAAA", Sig: "c2ln", Challenge: "nonce123"}
	bReq, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var gotReq Msg
	if err := json.Unmarshal(bReq, &gotReq); err != nil || gotReq.Type != TypeRotateKey ||
		gotReq.NewKey != req.NewKey || gotReq.Sig != req.Sig || gotReq.Challenge != req.Challenge {
		t.Fatalf("rotate_key round-trip = (%+v, %v)", gotReq, err)
	}

	ack := Msg{Type: TypeRotateKeyAck, OK: true, IsDevice: true, Restricted: true, NodeName: "macbook"}
	bAck, err := json.Marshal(ack)
	if err != nil {
		t.Fatal(err)
	}
	var gotAck Msg
	if err := json.Unmarshal(bAck, &gotAck); err != nil || gotAck.Type != TypeRotateKeyAck ||
		!gotAck.OK || !gotAck.IsDevice || !gotAck.Restricted || gotAck.NodeName != "macbook" || gotAck.Error != "" {
		t.Fatalf("rotate_key_ack round-trip = (%+v, %v)", gotAck, err)
	}

	// Transcript is domain-separated and newline-delimited.
	tr := string(RotateKeyTranscript("room-1", "ssh-ed25519 OLD", "ssh-ed25519 NEW", "chal"))
	want := "tunn.sh/node-rotate-key/v1\nroom-1\nssh-ed25519 OLD\nssh-ed25519 NEW\nchal"
	if tr != want {
		t.Fatalf("RotateKeyTranscript = %q, want %q", tr, want)
	}
}

func TestSelfRestrictedAndSelfIsDeviceJSON(t *testing.T) {
	// Omitted when nil (backward-compatible with old servers/nodes).
	bNil, err := json.Marshal(Msg{Type: TypeKeys})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(bNil), "self_restricted") || strings.Contains(string(bNil), "self_is_device") {
		t.Fatalf("nil pointers should be omitted: %s", bNil)
	}
	var gotNil Msg
	if err := json.Unmarshal(bNil, &gotNil); err != nil {
		t.Fatal(err)
	}
	if gotNil.SelfRestricted != nil || gotNil.SelfIsDevice != nil {
		t.Fatalf("got non-nil pointers from omitted JSON: %+v", gotNil)
	}

	// Explicit false and true round-trip distinctly from nil.
	tr, fl := true, false
	for _, tc := range []struct {
		typeName string
		r, d     bool
	}{
		{TypeWelcome, true, true},
		{TypeKeys, false, true},
		{TypeKeys, false, false},
	} {
		rVal, dVal := tc.r, tc.d
		msg := Msg{Type: tc.typeName, SelfRestricted: &rVal, SelfIsDevice: &dVal}
		b, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		var got Msg
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		if got.SelfRestricted == nil || *got.SelfRestricted != tc.r ||
			got.SelfIsDevice == nil || *got.SelfIsDevice != tc.d {
			t.Fatalf("round-trip %s (%v,%v) got (%v,%v) from %s",
				tc.typeName, tc.r, tc.d, got.SelfRestricted, got.SelfIsDevice, b)
		}
	}
	_, _ = tr, fl
}
