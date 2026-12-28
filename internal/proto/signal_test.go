package proto

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"tunn.sh/internal/x/link"
)

// The signal envelope round-trips as one bounded newline-delimited JSON line,
// keeping a punch payload opaque (raw bytes, never parsed here), and leaves the
// bytes after the line unconsumed so a stream of requests reads back in order.
func TestSignalLineRoundTrip(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	payload := json.RawMessage(`{"token":"tok","candidates":[]}`)
	reqs := []SignalReq{
		{ID: 1, Op: SignalOpPunch, Target: "gpu.tunn", Payload: payload},
		{ID: 2, Op: SignalOpResolve, Target: "gpu"},
	}
	for _, r := range reqs {
		if err := WriteSignalReq(&buf, r); err != nil {
			t.Fatal(err)
		}
	}
	if b := buf.Bytes(); b[len(b)-1] != '\n' {
		t.Fatalf("request not newline-terminated: %q", b)
	}
	for i, want := range reqs {
		var got SignalReq
		if err := ReadSignalReq(&buf, &got); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if got.ID != want.ID || got.Op != want.Op || got.Target != want.Target || string(got.Payload) != string(want.Payload) {
			t.Fatalf("read %d = %+v, want %+v", i, got, want)
		}
	}

	resp := SignalResp{ID: 1, OK: true, Payload: json.RawMessage(`{"ok":true}`)}
	var rb bytes.Buffer
	if err := WriteSignalResp(&rb, resp); err != nil {
		t.Fatal(err)
	}
	var gotResp SignalResp
	if err := ReadSignalResp(&rb, &gotResp); err != nil {
		t.Fatal(err)
	}
	if gotResp.ID != 1 || !gotResp.OK || string(gotResp.Payload) != string(resp.Payload) {
		t.Fatalf("SignalResp round trip = %+v", gotResp)
	}

	// An over-long line is refused (the framing is bounded like punch/relay).
	var big bytes.Buffer
	long := SignalReq{ID: 3, Op: SignalOpPunch, Payload: json.RawMessage(`"` + strings.Repeat("x", maxPunchLine) + `"`)}
	if err := WriteSignalReq(&big, long); err == nil {
		t.Fatal("over-long request line was accepted")
	}
	// The availability marker is distinct from an application error string.
	if SignalUnavailable == "" {
		t.Fatal("signal availability marker must be set")
	}
}

func TestSignalErrorCodesAndMatching(t *testing.T) {
	t.Parallel()
	// Definitive refusal codes vs non-definitive / unknown codes.
	for _, tc := range []struct {
		code string
		want bool
	}{
		{link.ErrCodeOffline, true},
		{link.ErrCodeNotFound, true},
		{link.ErrCodeDenied, true},
		{link.ErrCodeNoRoom, true},
		{link.ErrCodeDeviceOnly, true},
		{link.ErrCodeBadTarget, true},
		{link.ErrCodeUnsupported, false},
		{link.ErrCodeNoRelay, false},
		{"", false},
		{"transient", false},
	} {
		if got := link.IsDefinitiveRefusalCode(tc.code); got != tc.want {
			t.Errorf("IsDefinitiveRefusalCode(%q) = %v, want %v", tc.code, got, tc.want)
		}
	}

	// SignalError preserves message, exposes Code, and matches via errors.Is.
	denied := link.NewSignalError(link.ErrCodeDenied, "tunn.sh: permission denied")
	if denied.Error() != "tunn.sh: permission denied" {
		t.Errorf("Error() = %q", denied.Error())
	}
	if got := link.ErrorCode(denied); got != link.ErrCodeDenied {
		t.Errorf("ErrorCode(denied) = %q, want %q", got, link.ErrCodeDenied)
	}
	if !errors.Is(denied, link.ErrTargetDenied) {
		t.Error("errors.Is(denied, ErrTargetDenied) = false, want true")
	}
	wrapped := fmt.Errorf("outer: %w", denied)
	if !errors.Is(wrapped, link.ErrTargetDenied) {
		t.Error("errors.Is(wrapped denied, ErrTargetDenied) = false, want true")
	}
	if got := link.ErrorCode(wrapped); got != link.ErrCodeDenied {
		t.Errorf("ErrorCode(wrapped) = %q, want %q", got, link.ErrCodeDenied)
	}

	offline := link.NewSignalError(link.ErrCodeOffline, "gpu is offline")
	if errors.Is(offline, link.ErrTargetDenied) {
		t.Error("errors.Is(offline, ErrTargetDenied) = true, want false")
	}
	if got := link.ErrorCode(errors.New("plain error")); got != "" {
		t.Errorf("ErrorCode(plain) = %q, want empty", got)
	}
	if got := (&link.SignalError{Code: link.ErrCodeOffline}).Error(); got != link.ErrCodeOffline {
		t.Errorf("empty-message SignalError.Error() = %q, want %q", got, link.ErrCodeOffline)
	}

	// Wire JSON round-trip of Code on SignalResp, PunchResp, and RelayResp.
	var sb bytes.Buffer
	if err := WriteSignalResp(&sb, SignalResp{ID: 7, OK: false, Error: "gpu is offline", Code: link.ErrCodeOffline}); err != nil {
		t.Fatal(err)
	}
	var gotSig SignalResp
	if err := ReadSignalResp(&sb, &gotSig); err != nil {
		t.Fatal(err)
	}
	if gotSig.Code != link.ErrCodeOffline || gotSig.Error != "gpu is offline" {
		t.Errorf("SignalResp round-trip = %+v", gotSig)
	}

	var pb bytes.Buffer
	if err := WritePunchLine(&pb, link.PunchResp{OK: false, Error: "denied", Code: link.ErrCodeDenied}); err != nil {
		t.Fatal(err)
	}
	var gotPunch link.PunchResp
	if err := ReadPunchLine(&pb, &gotPunch); err != nil {
		t.Fatal(err)
	}
	if gotPunch.Code != link.ErrCodeDenied || gotPunch.Error != "denied" {
		t.Errorf("PunchResp round-trip = %+v", gotPunch)
	}

	var rb bytes.Buffer
	if err := WriteRelayLine(&rb, link.RelayResp{OK: false, Error: "no peer relay available", Code: link.ErrCodeNoRelay}); err != nil {
		t.Fatal(err)
	}
	var gotRelay link.RelayResp
	if err := ReadRelayLine(&rb, &gotRelay); err != nil {
		t.Fatal(err)
	}
	if gotRelay.Code != link.ErrCodeNoRelay || gotRelay.Error != "no peer relay available" {
		t.Errorf("RelayResp round-trip = %+v", gotRelay)
	}
}

func TestWelcomeSignalStreamAndStreamHeaderRoundTrip(t *testing.T) {
	t.Parallel()

	// TypeWelcome with SignalStream: true round-trips and encodes signal_stream.
	wTrue := Msg{Type: TypeWelcome, Version: Version, Room: "r1", Name: "n1", SignalStream: true}
	raw, err := json.Marshal(wTrue)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"signal_stream":true`) {
		t.Fatalf("marshal SignalStream=true = %s, want signal_stream:true", raw)
	}
	var gotTrue Msg
	if err := json.Unmarshal(raw, &gotTrue); err != nil {
		t.Fatal(err)
	}
	if !gotTrue.SignalStream {
		t.Fatalf("unmarshal SignalStream=true: got false")
	}

	// TypeWelcome with SignalStream: false omits signal_stream (backward compatible).
	wFalse := Msg{Type: TypeWelcome, Version: Version, Room: "r1", Name: "n1"}
	rawFalse, err := json.Marshal(wFalse)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawFalse), "signal_stream") {
		t.Fatalf("marshal SignalStream=false = %s, want signal_stream omitted", rawFalse)
	}
	var gotFalse Msg
	if err := json.Unmarshal(rawFalse, &gotFalse); err != nil {
		t.Fatal(err)
	}
	if gotFalse.SignalStream {
		t.Fatalf("unmarshal SignalStream=false: got true")
	}

	// StreamSignal header round-trips and leaves subsequent NDJSON bytes unread.
	var buf bytes.Buffer
	if err := WriteStreamHeader(&buf, StreamSignal); err != nil {
		t.Fatal(err)
	}
	if err := WriteSignalReq(&buf, SignalReq{ID: 42, Op: SignalOpResolve, Target: "gpu"}); err != nil {
		t.Fatal(err)
	}
	hdr, err := ReadStreamHeader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if hdr.Kind != StreamSignal {
		t.Fatalf("StreamHeader.Kind = %q, want %q", hdr.Kind, StreamSignal)
	}
	var req SignalReq
	if err := ReadSignalReq(&buf, &req); err != nil {
		t.Fatal(err)
	}
	if req.ID != 42 || req.Op != SignalOpResolve || req.Target != "gpu" {
		t.Fatalf("following SignalReq = %+v", req)
	}
}

func TestSignalRespMoreRoundTrip(t *testing.T) {
	t.Parallel()

	// Intermediate frame (More: true) encodes "more":true and round-trips.
	var inter bytes.Buffer
	payload := json.RawMessage(`{"ok":true,"relays":[{"name":"r1"}]}`)
	if err := WriteSignalResp(&inter, SignalResp{ID: 9, OK: true, More: true, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(inter.String(), `"more":true`) {
		t.Fatalf("More=true wire = %q, want \"more\":true", inter.String())
	}
	var gotInter SignalResp
	if err := ReadSignalResp(&inter, &gotInter); err != nil {
		t.Fatal(err)
	}
	if gotInter.ID != 9 || !gotInter.OK || !gotInter.More || string(gotInter.Payload) != string(payload) {
		t.Fatalf("More=true round-trip = %+v", gotInter)
	}

	// Terminal frame (More: false) omits "more" and round-trips with More=false.
	var term bytes.Buffer
	if err := WriteSignalResp(&term, SignalResp{ID: 9, OK: true, Payload: json.RawMessage(`{"ok":true}`)}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(term.String(), `"more"`) {
		t.Fatalf("More=false wire = %q, want \"more\" omitted", term.String())
	}
	var gotTerm SignalResp
	if err := ReadSignalResp(&term, &gotTerm); err != nil {
		t.Fatal(err)
	}
	if gotTerm.ID != 9 || !gotTerm.OK || gotTerm.More {
		t.Fatalf("More=false round-trip = %+v", gotTerm)
	}
}
