package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

const libtunnDartFFIContractPath = "../../testdata/contracts/libtunn_dart_ffi.json"

type libtunnDartFFIContractDoc struct {
	Version                int                  `json:"version"`
	Contract               string               `json:"contract"`
	DialStart              []dartFFIContractRow `json:"dial_start"`
	DialEvents             []dartFFIContractRow `json:"dial_events"`
	SocksInputs            socksInputContract   `json:"socks_inputs"`
	SocksStart             []dartFFIContractRow `json:"socks_start"`
	SocksAck               []dartFFIContractRow `json:"socks_ack"`
	SocksSetExit           []dartFFIContractRow `json:"socks_set_exit"`
	SocksSetRoute          []dartFFIContractRow `json:"socks_set_exit_route"`
	SocksReset             []dartFFIContractRow `json:"socks_reset"`
	RoomInfoReply          []dartFFIContractRow `json:"room_info_reply"`
	RoomWatchStart         []dartFFIContractRow `json:"room_watch_start"`
	RelayExec              []dartFFIContractRow `json:"relay_exec"`
	RelayReset             []dartFFIContractRow `json:"relay_reset"`
	HardwareKeySpec        []dartFFIContractRow `json:"hardware_key_spec"`
	PairStart              []dartFFIContractRow `json:"pair_start"`
	PairEvents             []dartFFIContractRow `json:"pair_events"`
	Ed25519GenerateRequest json.RawMessage      `json:"ed25519_generate_request"`
	Ed25519Generate        []dartFFIContractRow `json:"ed25519_generate"`
	NetifaceInputs         json.RawMessage      `json:"netiface_inputs"`
	NetifaceSet            []dartFFIContractRow `json:"netiface_set"`
	OpenRoomAgentsBlob     []dartFFIContractRow `json:"open_room_agents_blob"`
	SSHConnectRequest      json.RawMessage      `json:"ssh_connect_request"`
	SSHConnect             []dartFFIContractRow `json:"ssh_connect"`
	SSHEvents              []dartFFIContractRow `json:"ssh_events"`
	SSHExec                []dartFFIContractRow `json:"ssh_exec"`
	SSHCtrlOpen            []dartFFIContractRow `json:"ssh_ctrl_open"`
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
	const sampleP256PubKey = "ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBAx/zDIcdxGSA9vnmGSQfk8KAZF3id6i1HMVMaUqIuK6wXZtIeRhfXL7vvh9bt8tj4C1JpVuPCwXAfFrfzEVAMY="
	const sampleP256Fingerprint = "SHA256:cu/nYeeXTacpwdWMjZQeswzfAQtE7Z5+nPtuCVCEH/o"
	const sampleEd25519Fingerprint = "SHA256:2iD8f2P6g6q2d3G0jL4mN9pQ1rS5tU7vW9xY1zA3bC5"
	const sampleEd25519PrivateKeyPEM = "-----BEGIN OPENSSH PRIVATE KEY-----\n" +
		"b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZW\n" +
		"QyNTUxOQAAACAprLrhQbzK8LJeGrTTTgvHN45SbQ/+EsiXlLyTJppt1wAAAJA0M2M0NDM0\n" +
		"NAAAAAtzc2gtZWQyNTUxOQAAACAprLrhQbzK8LJeGrTTTgvHN45SbQ/+EsiXlLyTJppt1w\n" +
		"AAAEAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAACprLrhQbzK8LJeGrTTTgvH\n" +
		"N45SbQ/+EsiXlLyTJppt1wAAAAh0dW5uLWlvcwECAwQF\n" +
		"-----END OPENSSH PRIVATE KEY-----\n"
	const sampleRoomJSON = `{"room":"calm-otter-42","self":"dev","nodes":[{"name":"workstation-a","status":"online","note":""}]}`
	progress45 := uint8(45)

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
		HardwareKeySpec: []dartFFIContractRow{
			{
				Name:        "valid",
				Description: "Valid hardware NIST P-256 key specifier accepted by parseHardwareKeySpec",
				ExpectOK:    true,
				Wire: rawFromJSONString(t, jsonString(hardwareKeySpec{
					KeyID:            "tunn-device-01",
					PublicKeyOpenSSH: sampleP256PubKey,
				})),
			},
			{
				Name:        "error_unknown_field",
				Description: "Hardware key specifier with an unknown field is rejected fail-closed",
				ExpectOK:    false,
				Wire: rawFromJSONString(t, jsonString(map[string]string{
					"hw_key_id":             "tunn-device-01",
					"hw_public_key_openssh": sampleP256PubKey,
					"unexpected_field":      "reject-me",
				})),
			},
			{
				Name:        "error_empty_key_id",
				Description: "Hardware key specifier with empty hw_key_id is rejected",
				ExpectOK:    false,
				Wire: rawFromJSONString(t, jsonString(hardwareKeySpec{
					KeyID:            "",
					PublicKeyOpenSSH: sampleP256PubKey,
				})),
			},
			{
				Name:        "error_non_p256_key",
				Description: "Hardware key specifier with non-P-256 Ed25519 key is rejected",
				ExpectOK:    false,
				Wire: rawFromJSONString(t, jsonString(hardwareKeySpec{
					KeyID:            "tunn-device-01",
					PublicKeyOpenSSH: sampleHostKey,
				})),
			},
		},
		PairStart: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_pair_start started background pairing session with string id",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(map[string]string{"id": "p1"})),
			},
			{
				Name:        "error_empty_link",
				Description: "tunn_pair_start rejected empty pairing link",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, pairStart("", "", "", nil)),
			},
			{
				Name:        "error_invalid_key",
				Description: "tunn_pair_start rejected unparseable SSH private key",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, pairStart("https://tunn.sh/pair#abc", "bad-key", "iphone", nil)),
			},
		},
		PairEvents: []dartFFIContractRow{
			{
				Name:        "pending",
				Description: "Async pairing pending event carrying client key SHA-256 fingerprint",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, pairPendingEventJSON(sampleP256Fingerprint)),
			},
			{
				Name:        "welcome_with_jump",
				Description: "Async pairing welcome event with custom relay jump host",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, pairWelcomeEventJSON("calm-otter-42", "iphone", "relay.example.com:2222")),
			},
			{
				Name:        "welcome_without_jump",
				Description: "Async pairing welcome event omitting jump when relay uses default host",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, pairWelcomeEventJSON("calm-otter-42", "iphone", pairNoJumpSentinel)),
			},
			{
				Name:        "error_with_code",
				Description: "Async pairing error event with structured relay error code",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, pairErrorEventJSON("token expired", "expired", false)),
			},
			{
				Name:        "error_plain",
				Description: "Async pairing error event without error code",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, pairErrorEventJSON("dial failed", "", false)),
			},
			{
				Name:        "error_cancelled",
				Description: "Async pairing cancellation event with cancelled=true",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, pairErrorEventJSON("Pairing cancelled.", "", true)),
			},
		},
		Ed25519GenerateRequest: mustRawJSON(t, ed25519GenerateRequest{
			Comment:    "tunn-ios",
			Passphrase: "",
		}),
		Ed25519Generate: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_ed25519_generate returned PEM private key, OpenSSH public key, and SHA-256 fingerprint",
				ExpectOK:    true,
				Wire: rawFromJSONString(t, jsonString(ed25519GenerateReply{
					PrivateKeyPEM:     sampleEd25519PrivateKeyPEM,
					PublicKeyOpenSSH:  sampleHostKey + " tunn-ios",
					FingerprintSHA256: sampleEd25519Fingerprint,
				})),
			},
			{
				Name:        "error_bad_request",
				Description: "tunn_ed25519_generate rejected malformed JSON request",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, ed25519Generate("{bad")),
			},
		},
		NetifaceInputs: mustRawJSON(t, []netifaceEntryJSON{
			{
				Name:           "wlan0",
				Addrs:          []string{"192.168.1.42/24", "fe80::1/64"},
				IsDefault:      true,
				IsUp:           true,
				IsLoopback:     false,
				IsPointToPoint: false,
			},
		}),
		NetifaceSet: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_netiface_set accepted interface snapshot",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, okJSON()),
			},
			{
				Name:        "error_invalid_json",
				Description: "tunn_netiface_set rejected malformed JSON input",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, netifaceSet("{not-an-array")),
			},
		},
		OpenRoomAgentsBlob: []dartFFIContractRow{
			{
				Name:        "ok_with_agent",
				Description: "tunn_open_room_agents_blob decrypted and returned validated agent snapshot",
				ExpectOK:    true,
				Wire: rawFromJSONString(t, jsonString(struct {
					OK     bool          `json:"ok"`
					Agents []proto.Agent `json:"agents"`
				}{
					OK: true,
					Agents: []proto.Agent{
						{
							Tab:            "t-1",
							Title:          "Claude",
							App:            "claude",
							Workspace:      "/home/dev/app",
							WorkspaceLabel: "app",
							Cwd:            "~/Projects/app",
							CwdLabel:       "app",
							State:          "blocked",
							Kind:           "permission",
							Msg:            "Allow command?",
							PrevMsg:        true,
							Progress:       &progress45,
							Since:          "2026-12-06T08:01:00Z",
							Snippet:        "line 1\nline 2",
						},
					},
				})),
			},
			{
				Name:        "ok_empty",
				Description: "tunn_open_room_agents_blob decrypted verified empty agent list",
				ExpectOK:    true,
				Wire: rawFromJSONString(t, jsonString(struct {
					OK     bool          `json:"ok"`
					Agents []proto.Agent `json:"agents"`
				}{
					OK:     true,
					Agents: []proto.Agent{},
				})),
			},
			{
				Name:        "fail_closed",
				Description: "tunn_open_room_agents_blob returns ok:false on malformed or unverified input",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, openRoomAgentsBlob("{bad", "calm-otter-42", "", "")),
			},
		},
		SSHConnectRequest: mustRawJSON(t, sshConnectRequest{
			Mode:         sshModeTerminal,
			Relay:        "tunn.sh",
			Target:       "workstation-a.tunn",
			Port:         "22",
			KeySpec:      sampleEd25519PrivateKeyPEM,
			RelayHostKey: sampleHostKey,
			HostKeys:     []string{sampleHostKey},
			Room:         "calm-otter-42",
			TimeoutMs:    25000,
			Cols:         80,
			Rows:         24,
			InitialTab:   "tab-1",
			KeepSize:     true,
		}),
		SSHConnect: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_ssh_connect validated request and returned positive session handle",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(map[string]uint64{"id": 1})),
			},
			{
				Name:        "error_invalid_request",
				Description: "tunn_ssh_connect rejected missing host_keys with invalid_request code",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshConnect(`{"mode":"terminal","target":"workstation-a.tunn"}`, nil, nil)),
			},
		},
		SSHEvents: []dartFFIContractRow{
			{
				Name:        "status_ready_direct",
				Description: "Direct route established with RTT and link up",
				ExpectOK:    true,
				Wire: rawFromJSONString(t, sshStatusEventJSON(
					link.Route{Kind: "direct", RTT: 12 * time.Millisecond},
					true, true, true, link.ReconnectStatus{},
				)),
			},
			{
				Name:        "ready_terminal",
				Description: "Terminal PTY session ready with initial_tab_accepted flag",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, sshReadyEventJSON(sshModeTerminal, true, 0)),
			},
			{
				Name:        "ready_sftp",
				Description: "SFTP carrier session ready with initial sftp_id handle",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, sshReadyEventJSON(sshModeSFTP, false, 7)),
			},
			{
				Name:        "ready_probe",
				Description: "Probe session ready without SSH handshake",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, sshReadyEventJSON(sshModeProbe, false, 0)),
			},
			{
				Name:        "stderr_chunk",
				Description: "PTY stderr chunk encoded as base64",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, sshStderrEventJSON([]byte("warning\n"))),
			},
			{
				Name:        "closed_clean",
				Description: "Clean session close omits error and code",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, sshClosedEventJSON(nil)),
			},
			{
				Name:        "closed_host_key_mismatch",
				Description: "Host key mismatch emits structured host_key_mismatch code",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshClosedEventJSON(&sshHostKeyMismatchError{msg: "ssh: host key mismatch (got ssh-ed25519 SHA256:test)"})),
			},
			{
				Name:        "closed_timeout",
				Description: "Connect timeout emits structured timeout code",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshClosedEventJSON(context.DeadlineExceeded)),
			},
		},
		SSHExec: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_ssh_exec returned split stdout, stderr, and exit_code",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(sshExecReply{Stdout: "ok\n", Stderr: "", ExitCode: 0})),
			},
			{
				Name:        "timeout",
				Description: "tunn_ssh_exec returned exit_code -1 on timeout",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(sshExecReply{Stdout: "partial", Stderr: "", ExitCode: -1})),
			},
			{
				Name:        "error_session_closed",
				Description: "tunn_ssh_exec returned session_closed error envelope for unknown session",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshExec(999999, "pwd", 5000)),
			},
		},
		SSHCtrlOpen: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_ssh_ctrl_open returned numeric ctrl_id handle",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(sshCtrlOpenReply{CtrlID: 3})),
			},
			{
				Name:        "error_session_closed",
				Description: "tunn_ssh_ctrl_open rejected unknown session with session_closed code",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshCtrlOpen(999999, nil, nil)),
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

	// Verify hardware_key_spec vectors against parseHardwareKeySpec (strict unknown-field rejection).
	for _, row := range doc.HardwareKeySpec {
		hw, err := parseHardwareKeySpec(string(row.Wire))
		if row.ExpectOK {
			if err != nil {
				t.Fatalf("parseHardwareKeySpec(%s): unexpected error: %v", row.Name, err)
			}
			if hw.keyID != "tunn-device-01" || !strings.HasPrefix(hw.fp, "SHA256:") {
				t.Fatalf("parseHardwareKeySpec(%s) = %+v", row.Name, hw)
			}
		} else {
			if err == nil {
				t.Fatalf("parseHardwareKeySpec(%s): expected error, got %+v", row.Name, hw)
			}
			if row.Name == "error_unknown_field" && !strings.Contains(err.Error(), "unknown field") {
				t.Fatalf("parseHardwareKeySpec(%s): err = %q, want unknown field rejection", row.Name, err.Error())
			}
		}
	}

	// Verify ed25519_generate_request unmarshals cleanly into ed25519GenerateRequest.
	var genReq ed25519GenerateRequest
	if err := json.Unmarshal(doc.Ed25519GenerateRequest, &genReq); err != nil {
		t.Fatalf("unmarshal ed25519_generate_request: %v", err)
	}
	if genReq.Comment != "tunn-ios" || genReq.Passphrase != "" {
		t.Fatalf("ed25519_generate_request = %+v", genReq)
	}

	// Verify netiface_inputs parses cleanly via parseNetifaceSnapshot.
	ifaces, err := parseNetifaceSnapshot(string(doc.NetifaceInputs))
	if err != nil {
		t.Fatalf("parseNetifaceSnapshot(contract): %v", err)
	}
	if len(ifaces) != 1 || ifaces[0].Name != "wlan0" || !ifaces[0].IsDefault || !ifaces[0].IsUp || len(ifaces[0].Addrs) != 2 {
		t.Fatalf("parseNetifaceSnapshot(contract) = %+v", ifaces)
	}

	// Verify ssh_connect_request unmarshals cleanly and host_keys parse cleanly.
	var sshReq sshConnectRequest
	if err := json.Unmarshal(doc.SSHConnectRequest, &sshReq); err != nil {
		t.Fatalf("unmarshal ssh_connect_request: %v", err)
	}
	if sshReq.Mode != sshModeTerminal || sshReq.Target != "workstation-a.tunn" || sshReq.Cols != 80 || sshReq.Rows != 24 {
		t.Fatalf("ssh_connect_request = %+v", sshReq)
	}
	if _, err := parseSSHHostKeys(sshReq.HostKeys); err != nil {
		t.Fatalf("parseSSHHostKeys(contract): %v", err)
	}
}
