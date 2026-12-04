package webproto

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestPushRegisterContractCodec(t *testing.T) {
	reg := PushRegister{
		Token: "apns-device-token-hex",
		Prefs: AlertPrefs{
			Input:      true,
			Done:       DoneLong,
			Permission: true,
			Error:      false,
			Muted:      []string{"tab-1", "tab-2"},
		},
	}
	b, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"token":"apns-device-token-hex","prefs":{"input":true,"done":"long","permission":true,"error":false,"muted":["tab-1","tab-2"]}}`
	if string(b) != want {
		t.Fatalf("marshal = %s, want %s", b, want)
	}
	var got PushRegister
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, reg) {
		t.Fatalf("round trip = %+v, want %+v", got, reg)
	}
}

func TestWatchingHeartbeatContractCodec(t *testing.T) {
	tab := "w1:t1"
	hb := WatchingHeartbeat{Watching: &tab, Visible: true}
	b, err := json.Marshal(hb)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"watching":"w1:t1","visible":true}` {
		t.Fatalf("watching marshal = %s", b)
	}
	var got WatchingHeartbeat
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Watching == nil || *got.Watching != "w1:t1" || !got.Visible {
		t.Fatalf("watching unmarshal = %+v", got)
	}

	hidden := WatchingHeartbeat{Watching: nil, Visible: false}
	b, err = json.Marshal(hidden)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"watching":null,"visible":false}` {
		t.Fatalf("hidden marshal = %s", b)
	}
	var gotHidden WatchingHeartbeat
	if err := json.Unmarshal(b, &gotHidden); err != nil {
		t.Fatal(err)
	}
	if gotHidden.Watching != nil || gotHidden.Visible {
		t.Fatalf("hidden unmarshal = %+v", gotHidden)
	}
}

func TestAlertPrefsNormalize(t *testing.T) {
	p := AlertPrefs{Done: "bogus"}.Normalize()
	if p.Done != DoneLong {
		t.Fatalf("Done = %q, want %q", p.Done, DoneLong)
	}
	if p.Muted == nil || len(p.Muted) != 0 {
		t.Fatalf("Muted = %#v, want non-nil empty slice", p.Muted)
	}
	for _, mode := range []string{DoneOff, DoneLong, DoneAlways} {
		if got := (AlertPrefs{Done: mode}).Normalize().Done; got != mode {
			t.Errorf("mode %q normalized to %q", mode, got)
		}
	}
}
