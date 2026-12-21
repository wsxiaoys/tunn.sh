package link

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRelayReqExitJSON(t *testing.T) {
	t.Parallel()

	t.Run("exit_true_round_trip", func(t *testing.T) {
		t.Parallel()
		b, err := json.Marshal(RelayReq{Exit: true})
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if string(b) != `{"exit":true}` {
			t.Fatalf("Marshal(RelayReq{Exit:true}) = %s, want {\"exit\":true}", b)
		}
		var got RelayReq
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if !got.Exit {
			t.Fatalf("Unmarshal(%s).Exit = false, want true", b)
		}
	})

	t.Run("old_json_decodes_exit_false", func(t *testing.T) {
		t.Parallel()
		var got RelayReq
		if err := json.Unmarshal([]byte(`{"version":1}`), &got); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if got.Version != 1 || got.Exit {
			t.Fatalf("Unmarshal = %+v, want Version=1 Exit=false", got)
		}
	})

	t.Run("exit_false_omitted", func(t *testing.T) {
		t.Parallel()
		b, err := json.Marshal(RelayReq{Version: 1})
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if strings.Contains(string(b), `"exit"`) {
			t.Fatalf("Marshal(RelayReq{Version:1}) = %s, want exit omitted", b)
		}
	})
}

func TestRelayOfferExternalJSON(t *testing.T) {
	t.Parallel()

	t.Run("external_false_omitted", func(t *testing.T) {
		t.Parallel()
		b, err := json.Marshal(RelayOffer{Name: "inroom", VNI: 7, Token: "tok"})
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if strings.Contains(string(b), `"external"`) {
			t.Fatalf("Marshal(External:false) = %s, want external omitted", b)
		}
		var got RelayOffer
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if got.External {
			t.Fatalf("Unmarshal(%s).External = true, want false", b)
		}
	})

	t.Run("external_true_included", func(t *testing.T) {
		t.Parallel()
		b, err := json.Marshal(RelayOffer{Name: "relay-a", VNI: 7, Token: "tok", External: true})
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if !strings.Contains(string(b), `"external":true`) {
			t.Fatalf("Marshal(External:true) = %s, want \"external\":true", b)
		}
		var got RelayOffer
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if !got.External {
			t.Fatalf("Unmarshal(%s).External = false, want true", b)
		}
	})
}
