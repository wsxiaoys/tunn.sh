//go:build cgo

package main

/*
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>

typedef int (*tunn_protect_fd_fn)(int fd);
static inline int tunn_call_protect_fd(tunn_protect_fd_fn fn, int fd) {
	return fn(fd);
}

typedef void (*tunn_tun_status_fn)(const char *id, const char *node, const char *status);
static inline void tunn_call_tun_status(tunn_tun_status_fn fn, const char *id, const char *node, const char *status) {
	fn(id, node, status);
}

typedef int (*tunn_hardware_sign_fn)(
	const char *key_id,
	const uint8_t *payload,
	size_t payload_len,
	uint8_t *out_sig,
	size_t out_sig_cap,
	size_t *out_sig_len);
static inline int tunn_call_hardware_sign(
	tunn_hardware_sign_fn fn,
	const char *key_id,
	const uint8_t *payload,
	size_t payload_len,
	uint8_t *out_sig,
	size_t out_sig_cap,
	size_t *out_sig_len) {
	return fn(key_id, payload, payload_len, out_sig, out_sig_cap, out_sig_len);
}

typedef int (*tunn_hardware_ecdh_fn)(
	const char *key_id,
	const uint8_t *peer_pub,
	size_t peer_pub_len,
	uint8_t *out_secret,
	size_t out_secret_cap,
	size_t *out_secret_len);
static inline int tunn_call_hardware_ecdh(
	tunn_hardware_ecdh_fn fn,
	const char *key_id,
	const uint8_t *peer_pub,
	size_t peer_pub_len,
	uint8_t *out_secret,
	size_t out_secret_cap,
	size_t *out_secret_len) {
	return fn(key_id, peer_pub, peer_pub_len, out_secret, out_secret_cap, out_secret_len);
}
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unsafe"

	"tunn.sh/internal/netcheck"
	"tunn.sh/internal/proto"
)

// cGoString converts a C string pointer to a Go string, returning "" when p is
// nil so C/FFI callers passing NULL never cause a nil-pointer dereference.
func cGoString(p *C.char) string {
	if p == nil {
		return ""
	}
	return C.GoString(p)
}

// tunn_netcheck runs `tunn netcheck` for the given relay ("" => tunn.sh) and
// returns its Result marshalled as JSON. It is BLOCKING, up to ~10s: the check
// gathers the local NAT mapping over STUN and probes the relay edge, so the
// caller must run it off its UI thread (a background isolate on the Dart side).
// A 12s context bounds it. The caller owns the returned string and frees it
// with tunn_dial_free.
//
//export tunn_netcheck
func tunn_netcheck(cRelay *C.char) *C.char {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	res := netcheck.Run(ctx, netcheck.Config{Relay: cGoString(cRelay)})
	return C.CString(jsonString(res))
}

// tunn_ping runs `tunn ping` — the four-route RTT diagnostic (LAN direct, WAN
// hole punch, in-room Peer Relay, and the relay) — over the embedded in-process
// relay transport and returns the PingResult as JSON:
//
//	{"target":"gpu.tunn","routes":[...],"verdict":"..."}   on success
//	{"error":"..."}                                           on failure
//
// Unlike the desktop `tunn ping`, it does not exec ssh: it drives the shared
// in-process relayssh.RelayClient over the relay connection pool, so it works in the
// iOS sandbox where no ssh binary exists. It is BLOCKING (up to ~25s), so the
// caller must run it off its UI thread (a background isolate on the Dart side).
// keyPEM is the caller's OpenSSH/PEM Ed25519 private key; relayHostKey is the
// relay's public key in authorized_keys form (the pin), or "" to accept any
// (not for production). The caller owns the returned string and frees it with
// tunn_dial_free.
//
//export tunn_ping
func tunn_ping(cRelay, cTarget, cKey, cHostKey *C.char) *C.char {
	return C.CString(pingNode(
		cGoString(cRelay), cGoString(cTarget),
		cGoString(cKey), cGoString(cHostKey),
	))
}

// tunn_socks_start starts an in-process unauthenticated loopback SOCKS5 proxy
// for one room and returns its loopback address:
//
//	{"addr":"127.0.0.1:54321"}   on success
//	{"error":"..."}              on failure
//
// nodesJSON is the room's nodes, and every node's host key is required:
//
//	[{"name":"laptop","host_key":"ssh-ed25519 AAAA..."}]
//
// A request for <name>.tunn:<port> is routed to that node's 127.0.0.1:<port>
// over `tunn dial`'s in-process engine; any other request is dialed directly.
// key is the caller's OpenSSH/PEM Ed25519 private key (from the app's
// Keychain), relayHostKey is the relay's public key in authorized_keys form
// (the pin), or "" to accept any (not for production). The caller owns the
// returned string and frees it with tunn_dial_free.
//
//export tunn_socks_start
func tunn_socks_start(cRelay, cKey, cHostKey, cNodesJSON *C.char) *C.char {
	return C.CString(socksStart(
		cGoString(cRelay), cGoString(cKey),
		cGoString(cHostKey), cGoString(cNodesJSON),
	))
}

// tunn_socks_update_nodes replaces the node list of the proxy whose address
// tunn_socks_start returned, without touching its listener.
// An empty nodesJSON means "no nodes". It returns {"ok":true} or
// {"error":"..."}. The caller owns the returned string and frees it with
// tunn_dial_free.
//
//export tunn_socks_update_nodes
func tunn_socks_update_nodes(cAddr, cNodesJSON *C.char) *C.char {
	return C.CString(socksUpdateNodes(cGoString(cAddr), cGoString(cNodesJSON)))
}

// tunn_socks_set_rewrite_hosts replaces the set of <node>.tunn:<port> origins
// whose HTTP Host/Origin/Referer headers are rewritten to localhost on the
// proxy whose address tunn_socks_start returned. An empty originsJSON means
// "no origins". It returns {"ok":true} or {"error":"..."}. The caller owns the
// returned string and frees it with tunn_dial_free.
//
//export tunn_socks_set_rewrite_hosts
func tunn_socks_set_rewrite_hosts(cAddr, cOriginsJSON *C.char) *C.char {
	return C.CString(socksSetRewriteHosts(cGoString(cAddr), cGoString(cOriginsJSON)))
}

// tunn_socks_set_exit selects (or clears, when cNode is empty) the exit node
// used for outbound public traffic on the proxy whose address tunn_socks_start
// returned. It is BLOCKING (up to 15s while dialing the exit node's QUIC
// transport), so callers must run it off their UI thread. It returns
// {"ok":true,"node":"<name>","status":"<status>"} or {"error":"..."}. The
// caller owns the returned string and frees it with tunn_dial_free.
//
//export tunn_socks_set_exit
func tunn_socks_set_exit(cAddr, cNode *C.char) *C.char {
	return C.CString(socksSetExit(cGoString(cAddr), cGoString(cNode)))
}

// tunn_socks_set_exit_route updates the exit routing policy (e.g. "", "all",
// "bypass:86", "only:86") on the proxy whose address tunn_socks_start returned.
// It returns {"ok":true,"route":"<canonical>"} or {"error":"..."}. The caller
// owns the returned string and frees it with tunn_dial_free.
//
//export tunn_socks_set_exit_route
func tunn_socks_set_exit_route(cAddr, cRoute *C.char) *C.char {
	return C.CString(socksSetExitRoute(cGoString(cAddr), cGoString(cRoute)))
}

// tunn_socks_reset drops the proxy's pooled node connections, closes its stale
// loopback connections, and re-binds its 127.0.0.1 listener, so an app returning
// to the foreground (whose suspended process had its listening socket reclaimed)
// serves again. It returns the loopback address in effect afterwards:
//
//	{"ok":true,"addr":"127.0.0.1:54321"}   on success
//	{"error":"..."}                        on failure
//
// The address is the same one unless the old port could not be rebound, in which
// case it is a fresh one and the caller must re-point its browser at it. The
// caller owns the returned string and frees it with tunn_dial_free.
//
//export tunn_socks_reset
func tunn_socks_reset(cAddr *C.char) *C.char {
	return C.CString(socksReset(cGoString(cAddr)))
}

// tunn_socks_resume checks the proxy's loopback listener and probes pooled node
// SSH clients after a background -> foreground switch without tearing down
// healthy streams. If the loopback listener was reclaimed by the OS, it rebinds
// and resets pooled connections. It returns the loopback address in effect
// afterwards with the same JSON contract as tunn_socks_reset:
//
//	{"ok":true,"addr":"127.0.0.1:54321"}   on success
//	{"error":"..."}                        on failure
//
// The caller owns the returned string and frees it with tunn_dial_free.
//
//export tunn_socks_resume
func tunn_socks_resume(cAddr *C.char) *C.char {
	return C.CString(socksResume(cGoString(cAddr)))
}

// tunn_socks_stop closes the proxy whose address tunn_socks_start returned and
// drops it from the registry. It is idempotent.
//
//export tunn_socks_stop
func tunn_socks_stop(cAddr *C.char) {
	socksStop(cGoString(cAddr))
}

// tunn_ssh_connect starts an async Go inner-SSH (terminal PTY or SFTP carrier)
// or dial-only probe session and returns immediately with:
//
//	{"id":1}                           on valid request
//	{"error":"...","code":"..."}       on validation failure
//
// Incoming PTY stdout bytes are pushed as Uint8List and control events
// (status, ready, stderr, closed) as JSON strings to cPortID via
// Dart_PostCObject. The caller owns the returned string and frees it with
// tunn_dial_free.
//
//export tunn_ssh_connect
func tunn_ssh_connect(cReqJSON *C.char, cPortID C.int64_t, cDartAPI unsafe.Pointer) *C.char {
	return C.CString(sshConnectDart(cGoString(cReqJSON), int64(cPortID), cDartAPI))
}

// tunn_ssh_write enqueues PTY stdin bytes into the session's bounded
// non-blocking queue (4 MiB). Returns:
//
//	 0  on success (including cLen == 0 when the terminal session is open)
//	-1  if cID is unknown, closed, not a terminal session, or cLen/cData invalid
//	-2  if the bounded write buffer is full
//
//export tunn_ssh_write
func tunn_ssh_write(cID C.uint64_t, cData *C.uint8_t, cLen C.int32_t) C.int32_t {
	if cLen < 0 {
		return -1
	}
	var data []byte
	if cLen > 0 {
		if cData == nil {
			return -1
		}
		data = unsafe.Slice((*byte)(unsafe.Pointer(cData)), int(cLen))
	}
	return C.int32_t(sshWrite(uint64(cID), data))
}

// tunn_ssh_resize coalesces PTY resize bursts (latest cols/rows wins) and
// schedules WindowChange asynchronously. Strictly non-blocking. Returns 0 on
// success or -1 if cID is unknown/closed/non-terminal or dimensions invalid.
//
//export tunn_ssh_resize
func tunn_ssh_resize(cID C.uint64_t, cCols C.int32_t, cRows C.int32_t, cPxW C.int32_t, cPxH C.int32_t) C.int32_t {
	return C.int32_t(sshResize(uint64(cID), int(cCols), int(cRows), int(cPxW), int(cPxH)))
}

// tunn_ssh_probe triggers an immediate liveness probe on cID, or on every live
// SSH/probe session when cID is 0. Strictly non-blocking.
//
//export tunn_ssh_probe
func tunn_ssh_probe(cID C.uint64_t) {
	sshProbe(uint64(cID))
}

// tunn_ssh_close unregisters cID, cancels in-flight connect/exec/ctrl/sftp
// contexts, and closes the underlying SSH client and transport asynchronously.
// Strictly non-blocking and idempotent.
//
//export tunn_ssh_close
func tunn_ssh_close(cID C.uint64_t) {
	sshClose(uint64(cID))
}

// tunn_ssh_exec runs a single command on a new ssh.Session over the live
// *ssh.Client identified by cID, capturing stdout and stderr within cTimeoutMs
// (default 8000ms). Blocking: callers must run it off the UI thread. Returns
// {"stdout":"...","stderr":"...","exit_code":N} (exit_code: -1 on timeout) or
// {"error":"...","code":"..."}. Free with tunn_dial_free.
//
//export tunn_ssh_exec
func tunn_ssh_exec(cID C.uint64_t, cCmd *C.char, cTimeoutMs C.int32_t) *C.char {
	return C.CString(sshExec(uint64(cID), cGoString(cCmd), int(cTimeoutMs)))
}

// tunn_ssh_ctrl_open opens a direct-tcpip stream to tunn.ctrl:0 on the live
// session identified by cID, registers a numeric ctrl_id scoped to cID, and
// streams incoming bytes (Uint8List) and {"event":"closed"} to cPortID.
// Blocking during channel open: callers must run it off the UI thread. Returns
// {"ctrl_id":C} or {"error":"...","code":"..."}. Free with tunn_dial_free.
//
//export tunn_ssh_ctrl_open
func tunn_ssh_ctrl_open(cID C.uint64_t, cPortID C.int64_t, cDartAPI unsafe.Pointer) *C.char {
	return C.CString(sshCtrlOpenDart(uint64(cID), int64(cPortID), cDartAPI))
}

// tunn_ssh_ctrl_write enqueues outbound bytes for the live tunn.ctrl:0 stream
// identified by cCtrlID without blocking. Returns 0 on success or -1 if
// cCtrlID is unknown, closed, full, or cLen/cData are invalid.
//
//export tunn_ssh_ctrl_write
func tunn_ssh_ctrl_write(cCtrlID C.uint64_t, cData *C.uint8_t, cLen C.int32_t) C.int32_t {
	if cLen < 0 {
		return -1
	}
	var data []byte
	if cLen > 0 {
		if cData == nil {
			return -1
		}
		data = unsafe.Slice((*byte)(unsafe.Pointer(cData)), int(cLen))
	}
	return C.int32_t(sshCtrlWrite(uint64(cCtrlID), data))
}

// tunn_ssh_ctrl_close unregisters and asynchronously closes the tunn.ctrl:0
// stream identified by cCtrlID. Strictly non-blocking and idempotent.
//
//export tunn_ssh_ctrl_close
func tunn_ssh_ctrl_close(cCtrlID C.uint64_t) {
	sshCtrlClose(uint64(cCtrlID))
}

// tunn_ssh_unix_http executes an async HTTP request over the live SSH
// session's direct-streamlocal@openssh.com channel (defaulting to
// "daemon.sock") backed by a per-session HTTP Keep-Alive connection pool.
// Strictly non-blocking: returns {"ok":true} immediately on launch or
// {"error":"...","code":"..."} on synchronous validation failure, and posts
// exactly one completion JSON envelope to cDartPort via Dart_PostCObject:
//
//	{"status":200,"body_b64":"...","content_type":"..."}   on HTTP response
//	{"error":"...","code":"..."}                           on error
//
// Free the returned string with tunn_dial_free.
//
//export tunn_ssh_unix_http
func tunn_ssh_unix_http(cID C.uint64_t, cReqJSON *C.char, cDartPort C.int64_t, cDartAPI unsafe.Pointer) *C.char {
	return C.CString(sshUnixHTTPDart(uint64(cID), cGoString(cReqJSON), int64(cDartPort), cDartAPI))
}

// tunn_ssh_pty_request sends an async RFC 4254 SSH session channel request
// (select@tunn.sh, focus@tunn.sh, blur@tunn.sh, release-size@tunn.sh) on the
// live terminal session identified by cID. Strictly non-blocking: returns
// {"ok":true} immediately on launch or {"error":"...","code":"..."} on
// synchronous validation failure, and posts exactly one completion JSON
// envelope to cDartPort via Dart_PostCObject:
//
//	{"ok":true,"accepted":true|false}   when want_reply is true
//	{"ok":true}                         when want_reply is false
//	{"error":"...","code":"..."}        on error
//
// Free the returned string with tunn_dial_free.
//
//export tunn_ssh_pty_request
func tunn_ssh_pty_request(cID C.uint64_t, cReqJSON *C.char, cDartPort C.int64_t, cDartAPI unsafe.Pointer) *C.char {
	return C.CString(sshPTYRequestDart(uint64(cID), cGoString(cReqJSON), int64(cDartPort), cDartAPI))
}

// tunn_ssh_sftp_open opens a fresh independent *sftp.Client channel on the
// live SSH session identified by cSessID and returns {"sftp_id":K} or
// {"error":"...","code":"..."}. Blocking during channel open: callers must
// run it off the UI thread. Free with tunn_dial_free.
//
//export tunn_ssh_sftp_open
func tunn_ssh_sftp_open(cSessID C.uint64_t) *C.char {
	return C.CString(sshSftpOpen(uint64(cSessID)))
}

// tunn_ssh_sftp_close unregisters cSftpID, cancels all in-flight transfers
// belonging to cSftpID, and closes only that *sftp.Client asynchronously
// (leaving the parent SSH session and sibling sftp_id handles untouched).
// Strictly non-blocking and idempotent.
//
//export tunn_ssh_sftp_close
func tunn_ssh_sftp_close(cSftpID C.uint64_t) {
	sshSftpClose(uint64(cSftpID))
}

// tunn_ssh_sftp_op executes a synchronous metadata or small-file operation
// (list, stat, resolve, read, mkdir, rename, delete) on cSftpID. Blocking:
// callers must run it off the UI thread. Free with tunn_dial_free.
//
//export tunn_ssh_sftp_op
func tunn_ssh_sftp_op(cSftpID C.uint64_t, cOpJSON *C.char) *C.char {
	return C.CString(sshSftpOp(uint64(cSftpID), cGoString(cOpJSON)))
}

// tunn_ssh_sftp_transfer starts a non-blocking async disk-streaming
// download_to_file or upload_from_file transfer on cSftpID and returns
// immediately with {"transfer_id":M} or {"error":"...","code":"..."}.
// Progress, done, and error JSON events are pushed to cPortID via
// Dart_PostCObject. Free with tunn_dial_free.
//
//export tunn_ssh_sftp_transfer
func tunn_ssh_sftp_transfer(cSftpID C.uint64_t, cReqJSON *C.char, cPortID C.int64_t, cDartAPI unsafe.Pointer) *C.char {
	return C.CString(sshSftpTransferDart(uint64(cSftpID), cGoString(cReqJSON), int64(cPortID), cDartAPI))
}

// tunn_ssh_sftp_cancel cancels the in-flight transfer identified by
// cTransferID and closes its active file handles asynchronously to unblock
// I/O promptly. Strictly non-blocking and idempotent.
//
//export tunn_ssh_sftp_cancel
func tunn_ssh_sftp_cancel(cTransferID C.uint64_t) {
	sshSftpCancel(uint64(cTransferID))
}

// tunn_dial_free releases a string returned by tunn_ssh_connect, tunn_netcheck,
// tunn_ping, tunn_room_info, tunn_room_watch_start, tunn_pair_start,
// tunn_relay_exec, tunn_relay_reset, tunn_open_room_agents_blob,
// tunn_ed25519_generate, any tunn_ssh_* call, any tunn_socks_* call, or any tunn_tun_* call.
//
//export tunn_dial_free
func tunn_dial_free(c *C.char) {
	C.free(unsafe.Pointer(c))
}

// tunn_room_info runs `ssh <relay> info --json` over the shared relay
// connection pool and returns the room as JSON:
//
//	{"output":"<raw room json>","relay_host_key":"ssh-ed25519 ..."}   on success
//	{"error":"..."}                                                   on failure
//
// It warms the pool on the first call, so a later tunn_ssh_connect (a terminal
// open) and the next room refresh reuse the same warm relay connection instead
// of a fresh TCP + SSH handshake. keyPEM is the caller's OpenSSH/PEM Ed25519
// private key; relayHostKey is the relay's public key in authorized_keys form
// (the pin), or "" to accept any (not for production). It is BLOCKING (up to
// ~20s), so the caller must run it off its UI thread (a background isolate).
// The caller owns the returned string and frees it with tunn_dial_free.
//
//export tunn_room_info
func tunn_room_info(cRelay, cKey, cHostKey *C.char) *C.char {
	return C.CString(roomInfo(
		cGoString(cRelay),
		cGoString(cKey), cGoString(cHostKey),
	))
}

// tunn_room_watch_start opens `info --json --watch` over the shared relay
// connection pool and posts each JSON snapshot line to the Dart SendPort
// identified by port (via Dart_PostCObject after one-time Dart_InitializeApiDL
// with dartAPI). Returns {"id":"w..."} on start or {"error":"..."} on failure.
// The caller owns the returned string and frees it with tunn_dial_free.
//
//export tunn_room_watch_start
func tunn_room_watch_start(cRelay, cKey, cHostKey *C.char, port C.int64_t, dartAPI unsafe.Pointer) *C.char {
	return C.CString(roomWatchStartDart(
		cGoString(cRelay),
		cGoString(cKey), cGoString(cHostKey),
		int64(port), dartAPI,
	))
}

// tunn_room_watch_stop cancels the live room watch identified by the id
// returned from tunn_room_watch_start. It is idempotent.
//
//export tunn_room_watch_stop
func tunn_room_watch_stop(cID *C.char) {
	roomWatchStop(cGoString(cID))
}

// tunn_pair_start starts an in-process `/v1/pair` WebSocket pairing handshake
// backed by `internal/tnet.Client.Pair` and posts JSON event messages
// (`pending`, `welcome`, `error`) to the Dart SendPort identified by port (via
// Dart_PostCObject after one-time Dart_InitializeApiDL with dartAPI). Returns
// {"id":"p..."} on start or {"error":"..."} on immediate validation failure.
// The caller owns the returned string and frees it with tunn_dial_free.
//
//export tunn_pair_start
func tunn_pair_start(cLink, cKey, cLabel *C.char, port C.int64_t, dartAPI unsafe.Pointer) *C.char {
	return C.CString(pairStartDart(
		cGoString(cLink), cGoString(cKey), cGoString(cLabel),
		int64(port), dartAPI,
	))
}

// tunn_pair_stop cancels the live pairing handshake identified by the id
// returned from tunn_pair_start. It is idempotent.
//
//export tunn_pair_stop
func tunn_pair_stop(cID *C.char) {
	pairStop(cGoString(cID))
}

// tunn_relay_exec runs a single command (such as `push register ...` or
// `push unregister`) over the shared relay connection pool and returns its
// stdout as a JSON envelope:
//
//	{"ok":true,"stdout":"..."}   on success
//	{"ok":false,"error":"..."}   on failure
//
// It is BLOCKING (up to ~20s), so the caller must run it off its UI thread (a
// background isolate). The caller owns the returned string and frees it with
// tunn_dial_free.
//
//export tunn_relay_exec
func tunn_relay_exec(cRelay, cKey, cHostKey, cCmd *C.char) *C.char {
	return C.CString(relayExec(
		cGoString(cRelay),
		cGoString(cKey), cGoString(cHostKey),
		cGoString(cCmd),
	))
}

// tunn_relay_reset drops every pooled relay connection, so an app returning
// from the iOS background or switching networks does not stall on a half-open
// socket; the next dial / room-info call dials fresh. It returns {"ok":true}.
// The caller owns the returned string and frees it with tunn_dial_free.
//
//export tunn_relay_reset
func tunn_relay_reset() *C.char {
	return C.CString(relayReset())
}

// tunn_debug_log_configure enables or disables rolling debug logging into dir
// (creating <dir>/debug.log with automatic rotation) and toggles the process-
// wide dial debug switch. Returns {"ok":true} or {"error":"..."}. The caller
// owns the returned string and frees it with tunn_dial_free.
//
//export tunn_debug_log_configure
func tunn_debug_log_configure(dir *C.char, enabled C.int32_t) *C.char {
	return C.CString(debugLogConfigure(cGoString(dir), enabled != 0))
}

// tunn_debug_log_clear removes all rolling debug log files in the configured
// directory and reopens a fresh debug.log if logging is currently enabled.
// Returns {"ok":true} or {"error":"..."}. The caller owns the returned string
// and frees it with tunn_dial_free.
//
//export tunn_debug_log_clear
func tunn_debug_log_clear() *C.char {
	return C.CString(debugLogClear())
}

// tunn_netiface_set installs a platform-supplied network interface snapshot
// (JSON array of {name, addrs, is_default, is_up, is_loopback,
// is_point_to_point}) for internal/x/netiface on platforms where Go's
// net.Interfaces() is blocked by SELinux (Android 11+). Passing NULL, "", or
// "null" clears the snapshot back to OS enumeration. Returns {"ok":true} or
// {"error":"..."}. The caller owns the returned string and frees it with
// tunn_dial_free.
//
//export tunn_netiface_set
func tunn_netiface_set(cJSON *C.char) *C.char {
	return C.CString(netifaceSet(cGoString(cJSON)))
}

// tunn_netiface_set_nat64_prefix installs or clears a platform-discovered
// RFC 6052 NAT64 prefix (e.g. from iOS PacketTunnel's zero-packet UDP
// NWConnection probe to 192.0.0.170 on an IPv6-only cellular interface).
// cPrefix accepts either an RFC 6052 CIDR prefix ("2001:2:0:aab1::/96",
// "64:ff9b::/96") or an IPv6 address synthesized for 192.0.0.170 / 192.0.0.171.
// Passing NULL, "", or "null" clears the platform NAT64 prefix. Returns
// {"ok":true,"prefix":"..."} / {"ok":true} or {"error":"..."}. The caller
// owns the returned string and frees it with tunn_dial_free.
//
//export tunn_netiface_set_nat64_prefix
func tunn_netiface_set_nat64_prefix(cPrefix *C.char) *C.char {
	return C.CString(netifaceSetNAT64Prefix(cGoString(cPrefix)))
}

// tunn_open_room_agents_blob verifies, unseals, decrypts, and validates a
// node's sealed AgentsBlob JSON for the given roomID, pinned OpenSSH Ed25519
// hostKey, and standard-base64-encoded 32-byte recipient Ed25519 seed.
// Returns:
//
//	{"ok":true,"agents":[...]}   on success
//	{"ok":false}                 on failure
//
// The caller owns the returned string and frees it with tunn_dial_free.
//
//export tunn_open_room_agents_blob
func tunn_open_room_agents_blob(cBlobJSON, cRoomID, cHostKey, cRecipientSeedB64 *C.char) *C.char {
	return C.CString(openRoomAgentsBlob(
		cGoString(cBlobJSON), cGoString(cRoomID),
		cGoString(cHostKey), cGoString(cRecipientSeedB64),
	))
}

// tunn_ed25519_generate generates a fresh Ed25519 SSH identity for the Flutter
// app's room enrollment. cRequest is an optional JSON object
// {"comment":"...","passphrase":"..."} (NULL, "", "null", or "{}" all mean no
// comment and no passphrase). Returns:
//
//	{"private_key_pem":"...","public_key_openssh":"...","fingerprint_sha256":"..."}   on success
//	{"error":"..."}                                                                   on failure
//
// The caller owns the returned string and frees it with tunn_dial_free.
//
//export tunn_ed25519_generate
func tunn_ed25519_generate(cRequest *C.char) *C.char {
	return C.CString(ed25519Generate(cGoString(cRequest)))
}

// tunn_set_hardware_signer_callback registers (or clears with NULL) the
// process-wide C callback invoked directly by Go to sign SSH payloads with a
// non-exportable NIST P-256 hardware key (Apple Secure Enclave or Android
// StrongBox/TEE) without ever passing private key bytes into Go memory.
//
// Canonical ABI contract:
//   - key_id: NUL-terminated UTF-8 native key identifier (valid only for the
//     duration of the call).
//   - payload / payload_len: raw message bytes to hash with SHA-256 and sign
//     with NIST P-256 ECDSA (may be NULL when payload_len == 0).
//   - out_sig / out_sig_cap: Go-owned output buffer (at least 128 bytes); the
//     callback writes an ASN.1 DER X9.62 signature (`SEQUENCE { INTEGER r,
//     INTEGER s }`, matching SecKeyCreateSignature(.ecdsaSignatureMessageX962SHA256)
//     and Signature.getInstance("SHA256withECDSA")) and stores the exact byte
//     length in *out_sig_len.
//   - Returns 0 on success; any non-zero value is treated as a signing failure.
//   - Invoked synchronously from arbitrary Go OS threads (JNI callers must
//     attach/detach safely; never bounce through the Dart UI isolate).
//
//export tunn_set_hardware_signer_callback
func tunn_set_hardware_signer_callback(fn C.tunn_hardware_sign_fn) {
	if fn == nil {
		setHardwareSignerCallback(nil)
		return
	}
	cb := fn
	setHardwareSignerCallback(func(keyID string, payload []byte) ([]byte, error) {
		cKeyID := C.CString(keyID)
		defer C.free(unsafe.Pointer(cKeyID))

		var cPayload *C.uint8_t
		if len(payload) > 0 {
			p := C.CBytes(payload)
			defer C.free(p)
			cPayload = (*C.uint8_t)(p)
		}

		const outCap = hwMaxSignatureDERBytes
		outMem := C.malloc(C.size_t(outCap))
		if outMem == nil {
			return nil, errors.New("hwsigner: out of memory allocating signature buffer")
		}
		defer C.free(outMem)

		var outLen C.size_t
		rc := C.tunn_call_hardware_sign(
			cb,
			cKeyID,
			cPayload,
			C.size_t(len(payload)),
			(*C.uint8_t)(outMem),
			C.size_t(outCap),
			&outLen,
		)
		if rc != 0 {
			return nil, fmt.Errorf("hwsigner: native callback failed (rc=%d)", int(rc))
		}
		if outLen == 0 || uint64(outLen) > outCap {
			return nil, fmt.Errorf("hwsigner: invalid native signature length %d (cap %d)", uint64(outLen), outCap)
		}
		return C.GoBytes(outMem, C.int(outLen)), nil
	})
}

// tunn_set_hardware_ecdh_callback registers (or clears with NULL) the
// process-wide C callback invoked directly by Go to perform NIST P-256 ECDH
// key agreement in hardware (Apple Secure Enclave or Android StrongBox/TEE)
// when unsealing P-256 room-agent blobs via tunn_open_room_agents_blob.
//
// Canonical ABI contract:
//   - key_id: NUL-terminated UTF-8 native key identifier (valid only for the
//     duration of the call).
//   - peer_pub / peer_pub_len: 65-byte uncompressed SEC1 NIST P-256 ephemeral
//     public key (0x04 || X(32) || Y(32)), pre-validated on-curve by Go after
//     host Ed25519 signature verification.
//   - out_secret / out_secret_cap: Go-owned output buffer (at least 32 bytes);
//     the callback writes the 32-byte raw P-256 ECDH shared secret (X
//     coordinate) and stores 32 in *out_secret_len. Go zeroes and frees the
//     buffer immediately after copying.
//   - Returns 0 on success; any non-zero value is treated as a failure.
//   - Invoked synchronously from arbitrary Go OS threads.
//
//export tunn_set_hardware_ecdh_callback
func tunn_set_hardware_ecdh_callback(fn C.tunn_hardware_ecdh_fn) {
	if fn == nil {
		setHardwareECDHCallback(nil)
		return
	}
	cb := fn
	setHardwareECDHCallback(func(keyID string, peerPub []byte) ([]byte, error) {
		if len(peerPub) != proto.P256UncompressedPubSize {
			return nil, fmt.Errorf("hwsigner: invalid P-256 peer public key length %d", len(peerPub))
		}
		cKeyID := C.CString(keyID)
		defer C.free(unsafe.Pointer(cKeyID))

		p := C.CBytes(peerPub)
		defer C.free(p)

		const outCap = proto.P256SharedSecretSize
		outMem := C.malloc(C.size_t(outCap))
		if outMem == nil {
			return nil, errors.New("hwsigner: out of memory allocating ECDH buffer")
		}
		defer func() {
			clear(unsafe.Slice((*byte)(outMem), outCap))
			C.free(outMem)
		}()

		var outLen C.size_t
		rc := C.tunn_call_hardware_ecdh(
			cb,
			cKeyID,
			(*C.uint8_t)(p),
			C.size_t(len(peerPub)),
			(*C.uint8_t)(outMem),
			C.size_t(outCap),
			&outLen,
		)
		if rc != 0 {
			return nil, fmt.Errorf("hwsigner: native ECDH callback failed (rc=%d)", int(rc))
		}
		if uint64(outLen) != proto.P256SharedSecretSize {
			return nil, fmt.Errorf("hwsigner: invalid native ECDH secret length %d (want %d)", uint64(outLen), proto.P256SharedSecretSize)
		}
		return C.GoBytes(outMem, C.int(outLen)), nil
	})
}

// tunn_tun_set_protect_callback registers (or clears with NULL) the process-wide
// C callback `int (*)(int fd)` used on Android (VpnService.protect(fd)) to
// exempt outbound sockets from the VPN interface. Returning 0 indicates success;
// any non-zero value is treated as an error. The callback is invoked
// synchronously from arbitrary Go OS threads (so JNI callers must attach/detach
// the current thread or cache the JavaVM safely). When unset (NULL), Darwin
// falls back to the per-instance InterfaceBinder (IP_BOUND_IF / IPV6_BOUND_IF).
//
//export tunn_tun_set_protect_callback
func tunn_tun_set_protect_callback(fn C.tunn_protect_fd_fn) {
	if fn == nil {
		setTunProtectCallback(nil)
		return
	}
	cb := fn
	setTunProtectCallback(func(fd int) error {
		if rc := C.tunn_call_protect_fd(cb, C.int(fd)); rc != 0 {
			return fmt.Errorf("tun: protect fd %d failed (rc=%d)", fd, int(rc))
		}
		return nil
	})
}

// tunn_tun_set_status_callback registers (or clears with NULL) the process-wide
// C callback `void (*)(const char *id, const char *node, const char *status)`
// invoked whenever a live TUN session's exit node or transport status changes.
// The callback is invoked synchronously from arbitrary Go OS threads with C
// strings valid only for the duration of the call; callers must copy them
// before returning and must not block Go threads.
//
//export tunn_tun_set_status_callback
func tunn_tun_set_status_callback(fn C.tunn_tun_status_fn) {
	if fn == nil {
		setTunStatusCallback(nil)
		return
	}
	cb := fn
	setTunStatusCallback(func(id, node, status string) {
		cID := C.CString(id)
		cNode := C.CString(node)
		cStatus := C.CString(status)
		defer C.free(unsafe.Pointer(cID))
		defer C.free(unsafe.Pointer(cNode))
		defer C.free(unsafe.Pointer(cStatus))
		C.tunn_call_tun_status(cb, cID, cNode, cStatus)
	})
}

// tunn_tun_network_config returns the authoritative platform TUN interface
// parameters (build-tagged MTU, local/DNS IPv4 addresses, subnet mask,
// excluded IPv4 CIDRs, and exact included IPv4 CIDR complement) as JSON:
//
//	{"ok":true,"mtu":...,"local_address":"198.18.0.2","prefix_length":15,"subnet_mask":"255.254.0.0","dns_address":"198.18.0.1","excluded_ipv4_cidrs":[...],"included_ipv4_cidrs":[...]}
//
// Pure and stateless: safe to call before OS tunnel settings are applied.
// The caller owns the returned string and frees it with tunn_dial_free.
//
//export tunn_tun_network_config
func tunn_tun_network_config() *C.char {
	return C.CString(tunNetworkConfig())
}

// tunn_tun_start_json atomically starts a pure-Go L3/L4 TUN engine on an
// existing OS TUN file descriptor using a JSON config object while keeping
// private key material (keyPEM) in a separate parameter (never inside
// configJSON). Returns:
//
//	{"ok":true,"id":"tun-1","node":"<exitNode>","status":"<status>","policy":"<policy>"}   on success
//	{"error":"..."}                                                                        on failure
//
// Ownership of fd (> 0) transfers unconditionally to tunn_tun_start_json: Go
// closes fd on every error path as well as when tunn_tun_stop is called.
// The caller owns the returned string and frees it with tunn_dial_free.
//
//export tunn_tun_start_json
func tunn_tun_start_json(fd C.int, keyPEM, configJSON *C.char) *C.char {
	return C.CString(tunStartJSON(int(fd), cGoString(keyPEM), cGoString(configJSON)))
}

// tunn_tun_stop idempotently stops and removes the TUN engine identified by id,
// closing its gVisor stack, TUN device, exit client, and node dialer. Returns
// {"ok":true}. The caller owns the returned string and frees it with
// tunn_dial_free.
//
//export tunn_tun_stop
func tunn_tun_stop(id *C.char) *C.char {
	return C.CString(tunStop(cGoString(id)))
}

// tunn_tun_update_nodes replaces the room node list on the running TUN engine
// identified by id, clearing the active exit node if its host key rotated or it
// left the room. Returns {"ok":true} or {"error":"..."}. The caller owns the
// returned string and frees it with tunn_dial_free.
//
//export tunn_tun_update_nodes
func tunn_tun_update_nodes(id, nodesJSON *C.char) *C.char {
	return C.CString(tunUpdateNodes(cGoString(id), cGoString(nodesJSON)))
}

// tunn_tun_set_exit selects (or clears, when nodeName is empty) the exit node
// on the running TUN engine identified by id. Blocking (up to 15s while dialing
// the exit node's QUIC transport). Returns
// {"ok":true,"node":"<name>","status":"<status>","policy":"<policy>"} or
// {"error":"..."}. The caller owns the returned string and frees it with
// tunn_dial_free.
//
//export tunn_tun_set_exit
func tunn_tun_set_exit(id, nodeName *C.char) *C.char {
	return C.CString(tunSetExit(cGoString(id), cGoString(nodeName)))
}

// tunn_tun_set_route_policy parses and atomically updates the exit routing
// policy (e.g. "", "all", "bypass:86", "only:86") on the running TUN engine
// identified by id. Returns {"ok":true,"policy":"<canonical>"} or
// {"error":"..."}. The caller owns the returned string and frees it with
// tunn_dial_free.
//
//export tunn_tun_set_route_policy
func tunn_tun_set_route_policy(id, policy *C.char) *C.char {
	return C.CString(tunSetRoutePolicy(cGoString(id), cGoString(policy)))
}

// tunn_tun_set_rewrite_hosts replaces the set of <node>.tunn:<port> origins
// whose HTTP Host/Origin/Referer/Location headers are rewritten to localhost
// on the running TUN engine identified by id. An empty originsJSON or "[]"
// clears the set. Returns {"ok":true} or {"error":"..."}. The caller owns the
// returned string and frees it with tunn_dial_free.
//
//export tunn_tun_set_rewrite_hosts
func tunn_tun_set_rewrite_hosts(id, originsJSON *C.char) *C.char {
	return C.CString(tunSetRewriteHosts(cGoString(id), cGoString(originsJSON)))
}

// tunn_tun_set_upstream_dns updates the running TUN engine's upstream DNS
// server list (comma-separated OS DNS literals sanitized identically to
// tunn_tun_start_json; an empty or unusable list reverts to the routing
// policy's built-in dual-stack defaults) and resets any per-server cooldown
// state. Returns {"ok":true} or {"error":"..."}. The caller owns the returned
// string and frees it with tunn_dial_free.
//
//export tunn_tun_set_upstream_dns
func tunn_tun_set_upstream_dns(id, upstreamDNS *C.char) *C.char {
	return C.CString(tunSetUpstreamDNS(cGoString(id), cGoString(upstreamDNS)))
}

// tunn_tun_set_default_interface updates the Darwin InterfaceBinder physical
// interface index (IP_BOUND_IF / IPV6_BOUND_IF) on the running TUN engine
// identified by id when NWPathMonitor reports a network switch. Returns
// {"ok":true} or {"error":"..."}. The caller owns the returned string and frees
// it with tunn_dial_free.
//
//export tunn_tun_set_default_interface
func tunn_tun_set_default_interface(id *C.char, ifIndex C.uint) *C.char {
	return C.CString(tunSetDefaultInterface(cGoString(id), uint32(ifIndex)))
}

// tunn_tun_notify_network_change notifies the running TUN engine identified by
// id of an underlying physical network change (e.g. Android Wi-Fi <-> Cellular
// switch), refreshing direct-host IPs, resetting pooled relay/node connections,
// and resetting the active exit transport while preserving the selected exit
// node. Returns {"ok":true} or {"error":"..."}. The caller owns the returned
// string and frees it with tunn_dial_free.
//
//export tunn_tun_notify_network_change
func tunn_tun_notify_network_change(id *C.char) *C.char {
	return C.CString(tunNotifyNetworkChange(cGoString(id)))
}

// tunn_tun_status returns a live JSON status snapshot for the running TUN engine
// identified by id:
//
//	{"ok":true,"node":"...","status":"...","policy":"...","stats":{...}}
//
// Returns {"error":"..."} if id is unknown. The caller owns the returned string
// and frees it with tunn_dial_free.
//
//export tunn_tun_status
func tunn_tun_status(id *C.char) *C.char {
	return C.CString(tunStatus(cGoString(id)))
}
