package device

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

func TestRelayStreamAndAggregate(t *testing.T) {
	t.Parallel()

	mustMarshal := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("streams_and_aggregates_offers", func(t *testing.T) {
		f1 := proto.SignalResp{OK: true, More: true, Payload: mustMarshal(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "amp-1"}}})}
		f2 := proto.SignalResp{OK: true, More: false, Payload: mustMarshal(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "amp-2"}}})}
		resp, err := AggregateRelayOffers(context.Background(), link.RelayReq{}, func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
			term, emitted, err := RelayStream(func(onFrame func(proto.SignalResp) bool) error {
				if onFrame(f1) {
					onFrame(f2)
				}
				return nil
			}, onOffer)
			if !emitted {
				t.Error("expected emitted=true")
			}
			return term, err
		})
		if err != nil || !resp.OK || len(resp.Relays) != 2 || resp.Relays[0].Name != "amp-1" || resp.Relays[1].Name != "amp-2" {
			t.Fatalf("AggregateRelayOffers = (%+v, %v)", resp, err)
		}
	})

	t.Run("early_stop_returns_ok_and_emitted", func(t *testing.T) {
		f1 := proto.SignalResp{OK: true, More: true, Payload: mustMarshal(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "a"}, {Name: "b"}}})}
		var seen []string
		term, emitted, err := RelayStream(func(onFrame func(proto.SignalResp) bool) error {
			onFrame(f1)
			return nil
		}, func(o link.RelayOffer) bool {
			seen = append(seen, o.Name)
			return false
		})
		if err != nil || !emitted || !term.OK || len(seen) != 1 || seen[0] != "a" {
			t.Fatalf("early stop = (term=%+v emitted=%v err=%v seen=%v)", term, emitted, err, seen)
		}
	})

	t.Run("signal_error_and_bad_json", func(t *testing.T) {
		_, emitted, err := RelayStream(func(onFrame func(proto.SignalResp) bool) error {
			onFrame(proto.SignalResp{OK: false, Code: link.ErrCodeNoRelay, Error: "none"})
			return nil
		}, nil)
		if emitted || err == nil {
			t.Fatalf("expected signal error with emitted=false, got emitted=%v err=%v", emitted, err)
		}

		_, _, err = RelayStream(func(onFrame func(proto.SignalResp) bool) error {
			onFrame(proto.SignalResp{OK: true, Payload: json.RawMessage("{bad")})
			return nil
		}, nil)
		if err == nil {
			t.Fatal("expected JSON unmarshal error")
		}

		wantErr := errors.New("stream broken")
		_, _, err = RelayStream(func(onFrame func(proto.SignalResp) bool) error {
			return wantErr
		}, nil)
		if !errors.Is(err, wantErr) {
			t.Fatalf("stream err = %v, want %v", err, wantErr)
		}
	})
}

func TestDecodePunchResp(t *testing.T) {
	t.Parallel()

	if _, err := DecodePunchResp(proto.SignalResp{OK: false, Code: "denied", Error: "no"}); err == nil {
		t.Fatal("expected error for !OK")
	}
	if _, err := DecodePunchResp(proto.SignalResp{OK: true, Payload: json.RawMessage("{bad")}); err == nil {
		t.Fatal("expected error for bad json")
	}
	resp, err := DecodePunchResp(proto.SignalResp{OK: true, Payload: json.RawMessage(`{"ok":true,"host_key":"ssh-ed25519 AAAA"}`)})
	if err != nil || !resp.OK || resp.HostKey != "ssh-ed25519 AAAA" {
		t.Fatalf("DecodePunchResp = (%+v, %v)", resp, err)
	}
}
