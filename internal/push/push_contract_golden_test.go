package push

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

// updatePushTransportContract rewrites testdata/contracts/push_transport.json;
// run `go test ./internal/push -run TestPushTransportContractGolden -update`.
var updatePushTransportContract = flag.Bool("update", false, "rewrite testdata/contracts/push_transport.json")

const pushTransportContractPath = "../../testdata/contracts/push_transport.json"

type pushTransportContractDoc struct {
	Version  int                   `json:"version"`
	Contract string                `json:"contract"`
	APNs     apnsTransportContract `json:"apns"`
	FCM      fcmTransportContract  `json:"fcm"`
}

type apnsTransportContract struct {
	Alert        apnsContractCase   `json:"alert"`
	Dismiss      apnsContractCase   `json:"dismiss"`
	LiveActivity []apnsContractCase `json:"live_activity"`
}

type apnsContractCase struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Headers     map[string]string `json:"headers"`
	Wire        json.RawMessage   `json:"wire"`
}

type fcmTransportContract struct {
	Alert       fcmContractCase   `json:"alert"`
	Dismiss     fcmContractCase   `json:"dismiss"`
	LiveSummary []fcmContractCase `json:"live_summary"`
}

type fcmContractCase struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Wire        json.RawMessage `json:"wire"`
}

func captureAPNs(t *testing.T, fn func(a *APNs) error) (map[string]string, json.RawMessage) {
	t.Helper()
	_, p8 := newTestP8Key(t)
	fixedNow := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	var (
		gotHeaders map[string]string
		gotBody    []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = map[string]string{
			"apns-topic":     r.Header.Get("apns-topic"),
			"apns-push-type": r.Header.Get("apns-push-type"),
			"apns-priority":  r.Header.Get("apns-priority"),
		}
		if cid := r.Header.Get("apns-collapse-id"); cid != "" {
			gotHeaders["apns-collapse-id"] = cid
		}
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	apns, err := NewAPNs(Config{
		KeyID:      "KEY1234567",
		TeamID:     "TEAM123456",
		BundleID:   "sh.tunn.app",
		KeyP8:      p8,
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewAPNs: %v", err)
	}
	if err := fn(apns); err != nil {
		t.Fatalf("APNs call failed: %v", err)
	}
	return gotHeaders, json.RawMessage(gotBody)
}

func captureFCM(t *testing.T, fn func(f *FCM) error) json.RawMessage {
	t.Helper()
	_, rsaPEM := newTestRSAKeyPKCS8(t)
	fixedNow := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"ya29.contract-test","expires_in":3600}`))
	}))
	defer oauthSrv.Close()

	var gotBody []byte
	fcmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"projects/tunn-test/messages/1"}`))
	}))
	defer fcmSrv.Close()

	saJSON := makeServiceAccountJSON(t, "tunn-test", "svc@tunn-test.iam.gserviceaccount.com", rsaPEM, oauthSrv.URL)
	fcm, err := NewFCM(FCMConfig{
		ServiceAccountJSON: saJSON,
		BaseURL:            fcmSrv.URL,
		HTTPClient:         fcmSrv.Client(),
		Now:                func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewFCM: %v", err)
	}
	if err := fn(fcm); err != nil {
		t.Fatalf("FCM call failed: %v", err)
	}
	return json.RawMessage(gotBody)
}

func buildPushTransportContract(t *testing.T) pushTransportContractDoc {
	t.Helper()
	ctx := context.Background()
	targetFP := "SHA256:ICWTIMFqIa1seHwfScxOpzmnnS/35sGRnuqEN5d9eOM"
	baseTS := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	iosEp := Endpoint{
		FP:       targetFP,
		Platform: "ios",
		Env:      "prod",
		Token:    "apns-device-token-1",
		Room:     "calm-otter-42",
		Node:     "workstation-a",
	}
	androidEp := Endpoint{
		FP:       targetFP,
		Platform: "android",
		Env:      "prod",
		Token:    "fcm-device-token-1",
		Room:     "calm-otter-42",
		Node:     "workstation-a",
	}

	alertEnv := &proto.AlertEnvelope{
		ID:   "alert-contract-1",
		CT:   "Y2lwaGVydGV4dC1wYXlsb2Fk",
		Sig:  "c2lnbmF0dXJlLWJ5dGVz",
		Keys: map[string]string{targetFP: "d3JhcHBlZC1kZWstYnl0ZXM="},
	}
	dismiss := &proto.AlertDismiss{
		ID:  "alert-contract-1",
		Sig: "ZGlzbWlzcy1zaWduYXR1cmU=",
	}

	apnsAlertHdr, apnsAlertBody := captureAPNs(t, func(a *APNs) error {
		return a.Push(ctx, iosEp, alertEnv)
	})
	apnsDismissHdr, apnsDismissBody := captureAPNs(t, func(a *APNs) error {
		return a.Dismiss(ctx, iosEp, dismiss)
	})
	apnsLiveStartHdr, apnsLiveStartBody := captureAPNs(t, func(a *APNs) error {
		return a.PushLive(ctx, iosEp, LiveSummary{
			Event:      LiveEventStart,
			Working:    2,
			Blocked:    1,
			Error:      0,
			Done:       3,
			Timestamp:  baseTS,
			StaleAfter: 15 * time.Minute,
		})
	})
	apnsLiveUpdateHdr, apnsLiveUpdateBody := captureAPNs(t, func(a *APNs) error {
		return a.PushLive(ctx, iosEp, LiveSummary{
			Event:        LiveEventUpdate,
			Working:      1,
			Blocked:      1,
			Error:        1,
			Done:         2,
			HighPriority: true,
			Timestamp:    baseTS.Add(30 * time.Second),
			StaleAfter:   15 * time.Minute,
		})
	})
	apnsLiveEndHdr, apnsLiveEndBody := captureAPNs(t, func(a *APNs) error {
		return a.PushLive(ctx, iosEp, LiveSummary{
			Event:     LiveEventEnd,
			Working:   0,
			Blocked:   0,
			Error:     0,
			Done:      4,
			Timestamp: baseTS.Add(60 * time.Second),
		})
	})

	fcmAlertBody := captureFCM(t, func(f *FCM) error {
		return f.Push(ctx, androidEp, alertEnv)
	})
	fcmDismissBody := captureFCM(t, func(f *FCM) error {
		return f.Dismiss(ctx, androidEp, dismiss)
	})
	fcmLiveStartBody := captureFCM(t, func(f *FCM) error {
		return f.PushLive(ctx, androidEp, LiveSummary{
			Event:     LiveEventStart,
			Working:   2,
			Blocked:   1,
			Error:     0,
			Done:      3,
			Timestamp: baseTS,
		})
	})
	fcmLiveUpdateBody := captureFCM(t, func(f *FCM) error {
		return f.PushLive(ctx, androidEp, LiveSummary{
			Event:        LiveEventUpdate,
			Working:      1,
			Blocked:      1,
			Error:        1,
			Done:         2,
			HighPriority: true,
			Timestamp:    baseTS.Add(30 * time.Second),
		})
	})
	fcmLiveEndBody := captureFCM(t, func(f *FCM) error {
		return f.PushLive(ctx, androidEp, LiveSummary{
			Event:     LiveEventEnd,
			Working:   0,
			Blocked:   0,
			Error:     0,
			Done:      4,
			Timestamp: baseTS.Add(60 * time.Second),
		})
	})

	return pushTransportContractDoc{
		Version:  1,
		Contract: "push_transport",
		APNs: apnsTransportContract{
			Alert: apnsContractCase{
				Name:        "alert_v1",
				Description: "Outer APNs mutable-content sealed alert envelope (without removed host_ed25519)",
				Headers:     apnsAlertHdr,
				Wire:        apnsAlertBody,
			},
			Dismiss: apnsContractCase{
				Name:        "dismiss_v1",
				Description: "Outer APNs silent background dismissal envelope",
				Headers:     apnsDismissHdr,
				Wire:        apnsDismissBody,
			},
			LiveActivity: []apnsContractCase{
				{
					Name:        "start",
					Description: "APNs push-to-start liveactivity payload for TunnAgentsAttributes",
					Headers:     apnsLiveStartHdr,
					Wire:        apnsLiveStartBody,
				},
				{
					Name:        "update",
					Description: "APNs high-priority liveactivity content-state update",
					Headers:     apnsLiveUpdateHdr,
					Wire:        apnsLiveUpdateBody,
				},
				{
					Name:        "end",
					Description: "APNs liveactivity end event with immediate past dismissal-date",
					Headers:     apnsLiveEndHdr,
					Wire:        apnsLiveEndBody,
				},
			},
		},
		FCM: fcmTransportContract{
			Alert: fcmContractCase{
				Name:        "alert_v1",
				Description: "Outer FCM HTTP v1 data-only sealed alert envelope (without removed host_ed25519)",
				Wire:        fcmAlertBody,
			},
			Dismiss: fcmContractCase{
				Name:        "dismiss_v1",
				Description: "Outer FCM HTTP v1 data-only dismissal envelope",
				Wire:        fcmDismissBody,
			},
			LiveSummary: []fcmContractCase{
				{
					Name:        "start_maps_to_update",
					Description: "FCM live_summary normalizes start to tunn_event=update with normal priority",
					Wire:        fcmLiveStartBody,
				},
				{
					Name:        "update_high_priority",
					Description: "FCM live_summary high-priority update carrying monotonic tunn_ts",
					Wire:        fcmLiveUpdateBody,
				},
				{
					Name:        "end",
					Description: "FCM live_summary end event with high priority",
					Wire:        fcmLiveEndBody,
				},
			},
		},
	}
}

func TestPushTransportContractGolden(t *testing.T) {
	doc := buildPushTransportContract(t)
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal push_transport contract: %v", err)
	}
	got = append(got, '\n')

	if *updatePushTransportContract {
		if err := os.MkdirAll(filepath.Dir(pushTransportContractPath), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(pushTransportContractPath), err)
		}
		if err := os.WriteFile(pushTransportContractPath, got, 0o644); err != nil {
			t.Fatalf("write %s: %v", pushTransportContractPath, err)
		}
		return
	}

	want, err := os.ReadFile(pushTransportContractPath)
	if err != nil {
		t.Fatalf("read %s: %v (run `go test ./internal/push -run TestPushTransportContractGolden -update`)", pushTransportContractPath, err)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("%s drifted from APNs/FCM wire payloads (run `go test ./internal/push -run TestPushTransportContractGolden -update`)", pushTransportContractPath)
	}

	// Explicitly guard against reintroducing the dead host_ed25519 wire field.
	if bytes.Contains(got, []byte(`"host_ed25519"`)) {
		t.Fatalf("%s must not contain removed host_ed25519 wire field", pushTransportContractPath)
	}
}
