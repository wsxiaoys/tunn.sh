package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

const libtunnDartFFIContractPath = "../../testdata/contracts/libtunn_dart_ffi.json"

type libtunnDartFFIContractDoc struct {
	Version                int                  `json:"version"`
	Contract               string               `json:"contract"`
	SocksInputs            socksInputContract   `json:"socks_inputs"`
	SocksStart             []dartFFIContractRow `json:"socks_start"`
	SocksAck               []dartFFIContractRow `json:"socks_ack"`
	SocksSetExit           []dartFFIContractRow `json:"socks_set_exit"`
	SocksSetRoute          []dartFFIContractRow `json:"socks_set_exit_route"`
	SocksReset             []dartFFIContractRow `json:"socks_reset"`
	SocksResume            []dartFFIContractRow `json:"socks_resume"`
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
	SSHUnixHTTPRequest     json.RawMessage      `json:"ssh_unix_http_request"`
	SSHUnixHTTPStart       []dartFFIContractRow `json:"ssh_unix_http_start"`
	SSHUnixHTTPReply       []dartFFIContractRow `json:"ssh_unix_http_reply"`
	SSHPTYRequest          json.RawMessage      `json:"ssh_pty_request"`
	SSHPTYRequestStart     []dartFFIContractRow `json:"ssh_pty_request_start"`
	SSHPTYRequestReply     []dartFFIContractRow `json:"ssh_pty_request_reply"`
	SSHSftpOpen            []dartFFIContractRow `json:"ssh_sftp_open"`
	SSHSftpOpRequests      []dartFFIContractRow `json:"ssh_sftp_op_requests"`
	SSHSftpOpReplies       []dartFFIContractRow `json:"ssh_sftp_op_replies"`
	SSHSftpTransferRequest []dartFFIContractRow `json:"ssh_sftp_transfer_request"`
	SSHSftpTransferStart   []dartFFIContractRow `json:"ssh_sftp_transfer_start"`
	SSHSftpTransferEvents  []dartFFIContractRow `json:"ssh_sftp_transfer_events"`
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
	sampleModMs := int64(1700000000000)
	samplePermFile := uint32(0o644)
	samplePermDir := uint32(0o755)
	sampleTotal := int64(204800)
	ptyAcceptedTrue := true
	ptyAcceptedFalse := false

	return libtunnDartFFIContractDoc{
		Version:  1,
		Contract: "libtunn_dart_ffi",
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
		SocksResume: []dartFFIContractRow{
			{
				Name:        "same_addr",
				Description: "tunn_socks_resume kept the healthy loopback listener address",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(socksResetReply{OK: true, Addr: "127.0.0.1:54321"})),
			},
			{
				Name:        "rebound_addr",
				Description: "tunn_socks_resume rebound onto a fresh loopback port after reclaim",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(socksResetReply{OK: true, Addr: "127.0.0.1:54322"})),
			},
			{
				Name:        "error_unknown_socks",
				Description: "tunn_socks_resume called on unknown address",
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
		SSHUnixHTTPRequest: mustRawJSON(t, sshUnixHTTPRequest{
			Socket:           sshDefaultUnixHTTPSocket,
			Method:           "POST",
			Path:             "/v1/muxer/tabs",
			BodyB64:          base64.StdEncoding.EncodeToString([]byte(`{"workspace":"/home/dev/app"}`)),
			ContentType:      "application/json",
			TimeoutMs:        8000,
			MaxResponseBytes: sshDefaultUnixHTTPMaxBytes,
		}),
		SSHUnixHTTPStart: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_ssh_unix_http validated request and launched asynchronously",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, okJSON()),
			},
			{
				Name:        "error_invalid_request",
				Description: "tunn_ssh_unix_http rejected missing method synchronously",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshUnixHTTP(1, `{"method":"","path":"/v1/status"}`, nil)),
			},
			{
				Name:        "error_session_closed",
				Description: "tunn_ssh_unix_http rejected unknown session with session_closed code",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshUnixHTTP(999999, `{"method":"GET","path":"/v1/status"}`, nil)),
			},
		},
		SSHUnixHTTPReply: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_ssh_unix_http posted binary-safe HTTP response envelope",
				ExpectOK:    true,
				Wire: rawFromJSONString(t, jsonString(sshUnixHTTPReply{
					Status:      200,
					BodyB64:     base64.StdEncoding.EncodeToString([]byte(`{"ok":true}`)),
					ContentType: "application/json",
				})),
			},
			{
				Name:        "error_channel_rejected",
				Description: "tunn_ssh_unix_http mapped ssh.Prohibited to channel_rejected",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshErrorJSON(sshErrChannelRejected, &ssh.OpenChannelError{Reason: ssh.Prohibited, Message: "tunn: direct-streamlocal is restricted to daemon.sock"})),
			},
			{
				Name:        "error_timeout",
				Description: "tunn_ssh_unix_http mapped request deadline exceeded to timeout",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshErrorJSON(sshErrTimeout, context.DeadlineExceeded)),
			},
			{
				Name:        "error_too_large",
				Description: "tunn_ssh_unix_http rejected response exceeding max_response_bytes",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshErrorJSON(sshErrTooLarge, errors.New("ssh: response too large: response body exceeds limit (4194304 bytes)"))),
			},
			{
				Name:        "error_session_closed",
				Description: "tunn_ssh_unix_http mapped parent session closure to session_closed",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshErrorJSON(sshErrSessionClosed, errSSHSessionClosed)),
			},
		},
		SSHPTYRequest: mustRawJSON(t, sshPTYRequestPayload{
			Name:       sshPTYReqSelect,
			PayloadB64: base64.StdEncoding.EncodeToString(ssh.Marshal(struct{ Unit string }{Unit: "tab-1"})),
			WantReply:  true,
			TimeoutMs:  8000,
		}),
		SSHPTYRequestStart: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_ssh_pty_request validated request and launched asynchronously",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, okJSON()),
			},
			{
				Name:        "error_invalid_request",
				Description: "tunn_ssh_pty_request rejected non-allowlisted request name synchronously",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshPTYRequest(1, `{"name":"exec"}`, nil)),
			},
			{
				Name:        "error_session_closed",
				Description: "tunn_ssh_pty_request rejected unknown session with session_closed code",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshPTYRequest(999999, `{"name":"focus@tunn.sh"}`, nil)),
			},
		},
		SSHPTYRequestReply: []dartFFIContractRow{
			{
				Name:        "ok_accepted",
				Description: "tunn_ssh_pty_request select@tunn.sh accepted by node",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(sshPTYRequestReply{OK: true, Accepted: &ptyAcceptedTrue})),
			},
			{
				Name:        "ok_rejected",
				Description: "tunn_ssh_pty_request select@tunn.sh rejected by node",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(sshPTYRequestReply{OK: true, Accepted: &ptyAcceptedFalse})),
			},
			{
				Name:        "ok_fire_and_forget",
				Description: "tunn_ssh_pty_request focus/blur/release-size@tunn.sh sent with want_reply=false",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, okJSON()),
			},
			{
				Name:        "error_timeout",
				Description: "tunn_ssh_pty_request select@tunn.sh timed out waiting for reply",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshErrorJSON(sshErrTimeout, context.DeadlineExceeded)),
			},
			{
				Name:        "error_session_closed",
				Description: "tunn_ssh_pty_request aborted because parent session closed",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshErrorJSON(sshErrSessionClosed, errSSHSessionClosed)),
			},
		},
		SSHSftpOpen: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_ssh_sftp_open returned independent numeric sftp_id handle",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(sshSftpOpenReply{SftpID: 5})),
			},
			{
				Name:        "error_session_closed",
				Description: "tunn_ssh_sftp_open rejected unknown session with session_closed code",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshSftpOpen(999999)),
			},
		},
		SSHSftpOpRequests: []dartFFIContractRow{
			{
				Name:        "list",
				Description: "tunn_ssh_sftp_op list directory request",
				ExpectOK:    true,
				Wire:        mustRawJSON(t, sshSftpOpRequest{Op: "list", Path: "/home/dev"}),
			},
			{
				Name:        "stat",
				Description: "tunn_ssh_sftp_op stat path request",
				ExpectOK:    true,
				Wire:        mustRawJSON(t, sshSftpOpRequest{Op: "stat", Path: "/home/dev/notes.md"}),
			},
			{
				Name:        "resolve",
				Description: "tunn_ssh_sftp_op resolve path request",
				ExpectOK:    true,
				Wire:        mustRawJSON(t, sshSftpOpRequest{Op: "resolve", Path: "."}),
			},
			{
				Name:        "read",
				Description: "tunn_ssh_sftp_op small-file read request with max_bytes guard",
				ExpectOK:    true,
				Wire:        mustRawJSON(t, sshSftpOpRequest{Op: "read", Path: "/home/dev/notes.md", MaxBytes: 1048576}),
			},
			{
				Name:        "mkdir",
				Description: "tunn_ssh_sftp_op mkdir request",
				ExpectOK:    true,
				Wire:        mustRawJSON(t, sshSftpOpRequest{Op: "mkdir", Path: "/home/dev/tmp"}),
			},
			{
				Name:        "rename",
				Description: "tunn_ssh_sftp_op rename request",
				ExpectOK:    true,
				Wire:        mustRawJSON(t, sshSftpOpRequest{Op: "rename", From: "/home/dev/a.txt", To: "/home/dev/b.txt"}),
			},
			{
				Name:        "delete_dir",
				Description: "tunn_ssh_sftp_op delete directory request",
				ExpectOK:    true,
				Wire:        mustRawJSON(t, sshSftpOpRequest{Op: "delete", Path: "/home/dev/tmp", IsDir: true}),
			},
		},
		SSHSftpOpReplies: []dartFFIContractRow{
			{
				Name:        "list_ok",
				Description: "tunn_ssh_sftp_op list returned sorted entries without dot entries",
				ExpectOK:    true,
				Wire: rawFromJSONString(t, jsonString(sshSftpListReply{
					Entries: []sshSftpEntry{
						{
							Name:        "src",
							Path:        "/home/dev/src",
							Kind:        "directory",
							Size:        4096,
							ModifiedMs:  &sampleModMs,
							Permissions: &samplePermDir,
						},
						{
							Name:        "notes.md",
							Path:        "/home/dev/notes.md",
							Kind:        "file",
							Size:        12,
							ModifiedMs:  &sampleModMs,
							Permissions: &samplePermFile,
						},
					},
				})),
			},
			{
				Name:        "stat_ok",
				Description: "tunn_ssh_sftp_op stat returned single entry metadata",
				ExpectOK:    true,
				Wire: rawFromJSONString(t, jsonString(sshSftpStatReply{
					Entry: sshSftpEntry{
						Name:        "notes.md",
						Path:        "/home/dev/notes.md",
						Kind:        "file",
						Size:        12,
						ModifiedMs:  &sampleModMs,
						Permissions: &samplePermFile,
					},
				})),
			},
			{
				Name:        "stat_no_such_file",
				Description: "tunn_ssh_sftp_op stat missing path maps to no_such_file",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshSftpErrorJSON(classifySFTPOpError(nil, sftp.ErrSSHFxNoSuchFile), sftp.ErrSSHFxNoSuchFile)),
			},
			{
				Name:        "stat_permission_denied",
				Description: "tunn_ssh_sftp_op stat forbidden path maps to permission_denied",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshSftpErrorJSON(classifySFTPOpError(nil, sftp.ErrSSHFxPermissionDenied), sftp.ErrSSHFxPermissionDenied)),
			},
			{
				Name:        "stat_sftp_failure",
				Description: "tunn_ssh_sftp_op stat generic SFTP status failure maps to sftp_failure",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshSftpErrorJSON(classifySFTPOpError(nil, sftp.ErrSSHFxFailure), sftp.ErrSSHFxFailure)),
			},
			{
				Name:        "resolve_ok",
				Description: "tunn_ssh_sftp_op resolve returned canonical path",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(sshSftpResolveReply{Path: "/home/dev"})),
			},
			{
				Name:        "read_ok",
				Description: "tunn_ssh_sftp_op read returned base64 payload",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(sshSftpReadReply{DataB64: "aGVsbG8K"})),
			},
			{
				Name:        "read_too_large",
				Description: "tunn_ssh_sftp_op read exceeded max_bytes guard",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshSftpErrorJSON(sftpErrTooLarge, &sftpTooLargeError{bytesRead: 2048, maxBytes: 1024})),
			},
			{
				Name:        "mutation_ok",
				Description: "tunn_ssh_sftp_op mkdir/rename/delete succeeded",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(sshSftpOKReply{OK: true})),
			},
			{
				Name:        "error_session_closed",
				Description: "tunn_ssh_sftp_op rejected unknown sftp_id with session_closed",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshSftpOp(999999, `{"op":"resolve","path":"."}`)),
			},
		},
		SSHSftpTransferRequest: []dartFFIContractRow{
			{
				Name:        "download_to_file",
				Description: "tunn_ssh_sftp_transfer download_to_file request with max_bytes",
				ExpectOK:    true,
				Wire: mustRawJSON(t, sshSftpTransferRequest{
					Op:         "download_to_file",
					RemotePath: "/home/dev/report.pdf",
					LocalPath:  "/tmp/cache/report.pdf",
					MaxBytes:   10485760,
				}),
			},
			{
				Name:        "upload_from_file",
				Description: "tunn_ssh_sftp_transfer upload_from_file request",
				ExpectOK:    true,
				Wire: mustRawJSON(t, sshSftpTransferRequest{
					Op:         "upload_from_file",
					RemotePath: "/home/dev/upload.png",
					LocalPath:  "/tmp/upload.png",
				}),
			},
		},
		SSHSftpTransferStart: []dartFFIContractRow{
			{
				Name:        "ok",
				Description: "tunn_ssh_sftp_transfer returned transfer_id immediately",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, jsonString(sshSftpTransferReply{TransferID: 9})),
			},
			{
				Name:        "error_invalid_request",
				Description: "tunn_ssh_sftp_transfer rejected unsupported op with invalid_request",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshSftpTransfer(1, `{"op":"unknown"}`, nil)),
			},
			{
				Name:        "error_session_closed",
				Description: "tunn_ssh_sftp_transfer rejected unknown sftp_id with session_closed",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshSftpTransfer(999999, `{"op":"download_to_file","remote_path":"/a","local_path":"/b"}`, nil)),
			},
		},
		SSHSftpTransferEvents: []dartFFIContractRow{
			{
				Name:        "progress",
				Description: "Streaming transfer progress event with bytes and total",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, sshSftpProgressEventJSON(65536, &sampleTotal)),
			},
			{
				Name:        "done",
				Description: "Streaming transfer terminal done event with total bytes",
				ExpectOK:    true,
				Wire:        rawFromJSONString(t, sshSftpDoneEventJSON(204800)),
			},
			{
				Name:        "error_cancelled",
				Description: "Streaming transfer cancelled via tunn_ssh_sftp_cancel",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshSftpTransferErrorEventJSON(sshErrCancelled, context.Canceled.Error(), 65536, 0)),
			},
			{
				Name:        "error_too_large",
				Description: "Download exceeded max_bytes guard with bytes_read and max_bytes",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshSftpTransferErrorEventJSON(sftpErrTooLarge, (&sftpTooLargeError{bytesRead: 204800, maxBytes: 102400}).Error(), 204800, 102400)),
			},
			{
				Name:        "error_session_closed",
				Description: "Transfer aborted when SFTP handle or SSH session closed",
				ExpectOK:    false,
				Wire:        rawFromJSONString(t, sshSftpTransferErrorEventJSON(sshErrSessionClosed, errSSHSessionClosed.Error(), 0, 0)),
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

	// Verify ssh_unix_http_request and ssh_pty_request unmarshal cleanly.
	var unixHTTPReq sshUnixHTTPRequest
	if err := json.Unmarshal(doc.SSHUnixHTTPRequest, &unixHTTPReq); err != nil {
		t.Fatalf("unmarshal ssh_unix_http_request: %v", err)
	}
	if unixHTTPReq.Socket != sshDefaultUnixHTTPSocket || unixHTTPReq.Method != "POST" || unixHTTPReq.Path != "/v1/muxer/tabs" {
		t.Fatalf("ssh_unix_http_request = %+v", unixHTTPReq)
	}
	var ptyReq sshPTYRequestPayload
	if err := json.Unmarshal(doc.SSHPTYRequest, &ptyReq); err != nil {
		t.Fatalf("unmarshal ssh_pty_request: %v", err)
	}
	if ptyReq.Name != sshPTYReqSelect || !ptyReq.WantReply {
		t.Fatalf("ssh_pty_request = %+v", ptyReq)
	}

	// Verify ssh_sftp_op_requests and ssh_sftp_transfer_request unmarshal cleanly.
	for _, row := range doc.SSHSftpOpRequests {
		var opReq sshSftpOpRequest
		if err := json.Unmarshal(row.Wire, &opReq); err != nil {
			t.Fatalf("unmarshal ssh_sftp_op_requests/%s: %v", row.Name, err)
		}
		if opReq.Op == "" {
			t.Fatalf("ssh_sftp_op_requests/%s has empty op", row.Name)
		}
	}
	for _, row := range doc.SSHSftpTransferRequest {
		var txReq sshSftpTransferRequest
		if err := json.Unmarshal(row.Wire, &txReq); err != nil {
			t.Fatalf("unmarshal ssh_sftp_transfer_request/%s: %v", row.Name, err)
		}
		if txReq.Op == "" || txReq.RemotePath == "" || txReq.LocalPath == "" {
			t.Fatalf("ssh_sftp_transfer_request/%s = %+v", row.Name, txReq)
		}
	}
}
