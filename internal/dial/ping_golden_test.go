package dial

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPingResultGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "proto", "testdata", "ping_result.json"))
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}

	var got PingResult
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal golden fixture: %v", err)
	}

	if got.Target != "tunn.sh+workstation-a" {
		t.Errorf("Target = %q, want tunn.sh+workstation-a", got.Target)
	}
	if got.CallerNAT != "endpoint-independent" {
		t.Errorf("CallerNAT = %q, want endpoint-independent", got.CallerNAT)
	}
	if got.NodeNAT != "symmetric" {
		t.Errorf("NodeNAT = %q, want symmetric", got.NodeNAT)
	}
	if got.Region != "sjc" {
		t.Errorf("Region = %q, want sjc", got.Region)
	}
	if got.Verdict != "fastest: direct-lan (1.2ms min)" {
		t.Errorf("Verdict = %q, want fastest: direct-lan (1.2ms min)", got.Verdict)
	}

	wantRoutes := []RouteResult{
		{
			Route:     RouteLAN,
			Status:    StatusOK,
			Detail:    "192.0.2.10:42420",
			Count:     5,
			MinMs:     1.2,
			AvgMs:     1.5,
			P95Ms:     1.9,
			UpMbs:     142.5,
			DownMbs:   188.2,
			ConnectMs: 8.4,
		},
		{
			Route:  RouteWAN,
			Status: StatusSkipped,
			Detail: "node behind symmetric NAT",
		},
		{
			Route:     RoutePeer,
			Status:    StatusFailed,
			Detail:    "via build-box: timeout",
			ConnectMs: 600.5,
			Error:     "dial timeout",
		},
		{
			Route:     RouteRelay,
			Status:    StatusOK,
			Detail:    "tunn.sh",
			Count:     4,
			Lost:      1,
			MinMs:     28.4,
			AvgMs:     31.2,
			P95Ms:     36.8,
			ConnectMs: 42.5,
		},
	}
	if !reflect.DeepEqual(got.Routes, wantRoutes) {
		t.Errorf("Routes mismatch:\ngot:  %+v\nwant: %+v", got.Routes, wantRoutes)
	}

	marshaled, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal PingResult: %v", err)
	}
	var wantDoc, gotDoc any
	if err := json.Unmarshal(raw, &wantDoc); err != nil {
		t.Fatalf("unmarshal fixture as generic JSON: %v", err)
	}
	if err := json.Unmarshal(marshaled, &gotDoc); err != nil {
		t.Fatalf("unmarshal marshaled PingResult as generic JSON: %v", err)
	}
	if !reflect.DeepEqual(gotDoc, wantDoc) {
		t.Errorf("round-trip JSON mismatch:\ngot:  %s\nwant: %s", marshaled, raw)
	}
}
