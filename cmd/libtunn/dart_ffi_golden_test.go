package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
)

const libtunnDartFFIContractPath = "../../testdata/contracts/libtunn_dart_ffi.json"

type libtunnDartFFIContractDoc struct {
	Version        int                  `json:"version"`
	Contract       string               `json:"contract"`
	DialStart      []dartFFIContractRow `json:"dial_start"`
	DialEvents     []dartFFIContractRow `json:"dial_events"`
	SocksInputs    socksInputContract   `json:"socks_inputs"`
	SocksStart     []dartFFIContractRow `json:"socks_start"`
	SocksAck       []dartFFIContractRow `json:"socks_ack"`
	SocksSetExit   []dartFFIContractRow `json:"socks_set_exit"`
	SocksSetRoute  []dartFFIContractRow `json:"socks_set_exit_route"`
	SocksReset     []dartFFIContractRow `json:"socks_reset"`
	RoomInfoReply  []dartFFIContractRow `json:"room_info_reply"`
	RoomWatchStart []dartFFIContractRow `json:"room_watch_start"`
	RelayExec      []dartFFIContractRow `json:"relay_exec"`
	RelayReset     []dartFFIContractRow `json:"relay_reset"`
}

type socksInputContract struct {
	Nodes   json.RawMessage `json:"nodes"`
	Origins json.RawMessage `json:"origins"`
}

type dartFFIContractRow struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	ExpectOK    bool            `json:"expect_ok"`
	Wire        json.RawMessage `json:"wire"`
}

func rawFromJSONString(t *testing.T, s string) json.RawMessage {
	t.Helper()
	if !json.Valid([]byte(s)) {
		t.Fatalf("invalid JSON string: %s", s)
	}
	return json.RawMessage(s)
}

func buildLibtunnDartFFIContract(t *testing.T) libtunnDartFFIContractDoc {
	t.Helper()

	const sampleHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICmsuuFBvMrwsi4alNNNC8c2HlJtC/4SyJeUvJMilm3X"
	const sampleRoomJSON = `{"room":"calm-otter-42","self":"dev","nodes":[{"name":"workstation-a","status":"online","note":""}]}`

	return libtunnDartFFIContractDoc{
		Version:  1,
		Contract: "libtunn_dart_ffi",
		DialStart: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_dial_start succeeded and returned positive session handle",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(map[string]uint64{"id": 1})),
			},
			{
				Name:        "error_invalid_key",
				Description: "tunn_dial_start failed with error envelope",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, errorJSON(errors.New("ssh: no key found"))),
			},
		},
		DialEvents: []dartFFIContractRow{
			{
				Name:        "status_pending_link_up",
				Description: "Initial link-up status before route selection completes",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, dialStatusEventJSON(link.Route{}, false, true, true, link.ReconnectStatus{})),
			},
			{
				Name:        "status_ready_direct",
				Description: "Direct route established with RTT and link up",
				ExpectOK:    true,
				Wire: rawFromJSONString(t, dialStatusEventJSON(
					link.Route{Kind: "direct", RTT: 12 * time.Millisecond},
					true, true, true, link.ReconnectStatus{},
				)),
			},
			{
				Name:        "status_ready_peer_relay_amp",
				Description: "AMP-accelerated peer-relay route established with amp=true",
				ExpectOK:    true,
				Wire: rawFromJSONString(t, dialStatusEventJSON(
					link.Route{Kind: "peer-relay", RTT: 42 * time.Millisecond, Amp: true},
					true, true, true, link.ReconnectStatus{},
				)),
			},
			{
				Name:        "status_link_down_reconnecting",
				Description: "Route degraded with link down and structured reconnect status",
				ExpectOK:    true,
				Wire: rawFromJSONString(t, dialStatusEventJSON(
					link.Route{Kind: "direct-wan", RTT: 35 * time.Millisecond},
					true, false, true,
					link.ReconnectStatus{Phase: "dialing", Attempt: 2, LastErr: "i/o timeout"},
				)),
			},
			{
				Name:        "closed_clean",
				Description: "Clean session close omits error field",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, dialClosedEventJSON(nil)),
			},
			{
				Name:        "closed_canceled",
				Description: "Context cancellation renders as clean close without error",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, dialClosedEventJSON(context.Canceled)),
			},
			{
				Name:        "closed_error",
				Description: "Non-cancellation failure carries error message",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, dialClosedEventJSON(errors.New("session reset"))),
			},
		},
		SocksInputs: socksInputContract{
			Nodes: mustRawJSON(t, []map[string]string{
				{"name": "workstation-a", "host_key": sampleHostKey},
			}),
			Origins: mustRawJSON(t, []string{"workstation-a.tunn:5173", "build-box.tunn:8080"}),
		},
		SocksStart: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_socks_start bound loopback listener address",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(socksStartReply{Addr: "127.0.0.1:54321"})),
			},
			{
				Name:        "error_bad_nodes",
				Description: "tunn_socks_start returned error envelope",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, errorJSON(errors.New("nodes: invalid character"))),
			},
		},
		SocksAck: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_socks_update_nodes / tunn_socks_set_rewrite_hosts success reply",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, okJSON()),
			},
			{
				Name:        "error_unknown_socks",
				Description: "Unknown SOCKS proxy address error reply",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, errorJSON(errUnknownSocks)),
			},
		},
		SocksSetExit: []dartFFIContractRow{
			{
				Name:        "selected_direct",
				Description: "tunn_socks_set_exit selected direct exit node",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(socksSetExitReply{OK: true, Node: "workstation-a", Status: string(exit.StatusDirect)})),
			},
			{
				Name:        "selected_peer_relay",
				Description: "tunn_socks_set_exit selected peer-relay exit node",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(socksSetExitReply{OK: true, Node: "exit-box", Status: string(exit.StatusPeerRelay)})),
			},
			{
				Name:        "cleared_idle",
				Description: "tunn_socks_set_exit cleared exit node back to idle",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(socksSetExitReply{OK: true, Node: "", Status: string(exit.StatusIdle)})),
			},
			{
				Name:        "error_udp_blocked",
				Description: "tunn_socks_set_exit failed because UDP is blocked",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, errorJSON(exit.ErrUDPBlocked)),
			},
		},
		SocksSetRoute: []dartFFIContractRow{
			{
				Name:        "bypass_cn",
				Description: "tunn_socks_set_exit_route set bypass:86 policy",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(socksSetExitRouteReply{OK: true, Route: "bypass:86"})),
			},
			{
				Name:        "all_canonical_empty",
				Description: "tunn_socks_set_exit_route canonicalized all to empty string",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(socksSetExitRouteReply{OK: true, Route: ""})),
			},
			{
				Name:        "error_invalid_route",
				Description: "tunn_socks_set_exit_route rejected invalid route policy",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, errorJSON(errors.New("invalid route policy"))),
			},
		},
		SocksReset: []dartFFIContractRow{
			{
				Name:        "same_addr",
				Description: "tunn_socks_reset rebound on the same loopback address",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(socksResetReply{OK: true, Addr: "127.0.0.1:54321"})),
			},
			{
				Name:        "rebound_addr",
				Description: "tunn_socks_reset rebound on a fresh loopback port",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(socksResetReply{OK: true, Addr: "127.0.0.1:54322"})),
			},
			{
				Name:        "error_unknown_socks",
				Description: "tunn_socks_reset called on unknown address",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, errorJSON(errUnknownSocks)),
			},
		},
		RoomInfoReply: []dartFFIContractRow{
			{
				Name:        "ok_with_host_key",
				Description: "tunn_room_info returned output and observed relay_host_key",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(map[string]string{"output": sampleRoomJSON, "relay_host_key": sampleHostKey})),
			},
			{
				Name:        "ok_without_host_key",
				Description: "tunn_room_info returned output without relay_host_key",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(map[string]string{"output": sampleRoomJSON})),
			},
			{
				Name:        "error_relay_refused",
				Description: "tunn_room_info failed with error envelope",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, errorJSON(errors.New("relay handshake failed"))),
			},
		},
		RoomWatchStart: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_room_watch_start started watch stream with string id",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(map[string]string{"id": "w1"})),
			},
			{
				Name:        "error_invalid_config",
				Description: "tunn_room_watch_start rejected invalid config",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, errorJSON(errors.New("ssh: no key found"))),
			},
		},
		RelayExec: []dartFFIContractRow{
			{
				Name:        "ok_stdout",
				Description: "tunn_relay_exec succeeded with JSON stdout payload",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(map[string]any{"ok": true, "stdout": `{"room":"calm-otter-42"}` + "\n"})),
			},
			{
				Name:        "ok_empty_stdout",
				Description: "tunn_relay_exec succeeded with empty stdout",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(map[string]any{"ok": true, "stdout": ""})),
			},
			{
				Name:        "error_empty_command",
				Description: "tunn_relay_exec rejected empty command with ok:false envelope",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, relayExec("tunn.sh:22", "", "", "   ")),
			},
			{
				Name:        "error_remote_failure",
				Description: "tunn_relay_exec returned ok:false error envelope on command failure",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, jsonString(map[string]any{"ok": false, "error": "permission denied"})),
			},
		},
		RelayReset: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_relay_reset returns ok:true",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, relayReset()),
			},
		},
	}
}

func TestLibtunnDartFFIContractGolden(t *testing.T) {
	t.Parallel()
	doc := buildLibtunnDartFFIContract(t)
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal libtunn_dart_ffi contract: %v", err)
	}
	got = append(got, '\n')

	if *updateTunContractVectors {
		if err := os.MkdirAll(filepath.Dir(libtunnDartFFIContractPath), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(libtunnDartFFIContractPath), err)
		}
		if err := os.WriteFile(libtunnDartFFIContractPath, got, 0o644); err != nil {
			t.Fatalf("write %s: %v", libtunnDartFFIContractPath, err)
		}
		return
	}

	want, err := os.ReadFile(libtunnDartFFIContractPath)
	if err != nil {
		t.Fatalf("read %s: %v (run `go test ./cmd/libtunn -run TestLibtunnDartFFIContractGolden -update`)", libtunnDartFFIContractPath, err)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("%s drifted from Go dialapi/socksapi/roomapi JSON envelopes (run `go test ./cmd/libtunn -run TestLibtunnDartFFIContractGolden -update`)", libtunnDartFFIContractPath)
	}

	// Verify SOCKS input parsers accept the contract input payloads cleanly.
	nodes, err := parseNodes(string(doc.SocksInputs.Nodes))
	if err != nil {
		t.Fatalf("parseNodes(contract): %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "workstation-a" || nodes[0].HostKey == "" {
		t.Fatalf("parseNodes(contract) = %+v", nodes)
	}
	origins, err := parseOrigins(string(doc.SocksInputs.Origins))
	if err != nil {
		t.Fatalf("parseOrigins(contract): %v", err)
	}
	wantOrigins := []string{"workstation-a.tunn:5173", "build-box.tunn:8080"}
	if !reflect.DeepEqual(origins, wantOrigins) {
		t.Fatalf("parseOrigins(contract) = %v, want %v", origins, wantOrigins)
	}
}
