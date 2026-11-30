package proto

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// The signal envelope round-trips as one bounded newline-delimited JSON line,
// keeping a punch payload opaque (raw bytes, never parsed here), and leaves the
// bytes after the line unconsumed so a stream of requests reads back in order.
func TestSignalLineRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	payload := json.RawMessage(`{"token":"tok","candidates":[]}`)
	reqs := []SignalReq{
		{ID: 1, Op: SignalOpPunch, Target: "tunn.sh+gpu", Payload: payload},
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
	if SignalUnavailable == "" || ErrSignalUnsupported == nil {
		t.Fatal("signal error sentinels must be set")
	}
}
