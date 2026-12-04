package proto

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestNotifyContractCodec(t *testing.T) {
	msg := NotifyMsg{
		Op:      NotifyOp,
		Device:  "iphone",
		Token:   "deadbeef0123456789",
		Payload: "c2VhbGVkLWJveA==",
	}
	var buf bytes.Buffer
	if err := WriteStreamHeader(&buf, StreamNotify); err != nil {
		t.Fatalf("WriteStreamHeader: %v", err)
	}
	if err := WriteNotifyLine(&buf, msg); err != nil {
		t.Fatalf("WriteNotifyLine: %v", err)
	}

	// Verify exact JSON wire keys required by the contract.
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2: %q", len(lines), buf.String())
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &raw); err != nil {
		t.Fatalf("unmarshal raw notify line: %v", err)
	}
	for k, want := range map[string]string{
		"op":      "notify",
		"device":  "iphone",
		"token":   "deadbeef0123456789",
		"payload": "c2VhbGVkLWJveA==",
	} {
		if raw[k] != want {
			t.Errorf("field %q = %v, want %q", k, raw[k], want)
		}
	}
	if len(raw) != 4 {
		t.Errorf("unexpected extra keys in notify line: %v", raw)
	}

	h, err := ReadStreamHeader(&buf)
	if err != nil {
		t.Fatalf("ReadStreamHeader: %v", err)
	}
	if h.Kind != StreamNotify {
		t.Fatalf("Kind = %q, want %q", h.Kind, StreamNotify)
	}
	got, err := ReadNotifyLine(&buf)
	if err != nil {
		t.Fatalf("ReadNotifyLine: %v", err)
	}
	if got != msg {
		t.Fatalf("ReadNotifyLine = %+v, want %+v", got, msg)
	}
}

func TestNotifyValidationRejectsMalformed(t *testing.T) {
	cases := []struct {
		name string
		line string
	}{
		{"wrong op", `{"op":"other","device":"iphone","token":"abc","payload":"eA=="}` + "\n"},
		{"missing device", `{"op":"notify","token":"abc","payload":"eA=="}` + "\n"},
		{"missing token", `{"op":"notify","device":"iphone","payload":"eA=="}` + "\n"},
		{"missing payload", `{"op":"notify","device":"iphone","token":"abc"}` + "\n"},
		{"bad json", "not-json\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ReadNotifyLine(strings.NewReader(tc.line)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestNotifyPayloadJSON(t *testing.T) {
	p := NotifyPayload{
		Room:  "amber-otter-01",
		Node:  "workstation-a",
		Tab:   "w1:t1",
		Kind:  NotifyKindPermission,
		Title: "workstation-a · agents",
		Body:  "Allow git push?",
		TS:    1700000000,
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"room", "node", "tab", "kind", "title", "body", "ts"} {
		if _, ok := raw[key]; !ok {
			t.Errorf("missing contract key %q in %s", key, b)
		}
	}
	var round NotifyPayload
	if err := json.Unmarshal(b, &round); err != nil {
		t.Fatal(err)
	}
	if round != p {
		t.Fatalf("round trip = %+v, want %+v", round, p)
	}
	for _, k := range []string{"input", "permission", "done", "ended", "error"} {
		if !ValidNotifyKind(k) {
			t.Errorf("ValidNotifyKind(%q) = false", k)
		}
	}
	if ValidNotifyKind("unknown") {
		t.Errorf("ValidNotifyKind(unknown) = true")
	}
}
