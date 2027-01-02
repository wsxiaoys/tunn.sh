// GENERATED CODE - DO NOT MODIFY BY HAND
//
// Generated from cmd/libtunn/export.go by `make ffi-exports`
// (`go generate ./cmd/libtunn`).
//
// Hardware callback bindings (`tunn_set_hardware_*_callback`) are emitted in
// `flutter/shared/TunnHardwareFfiBindings.g.swift` so iOS `Runner`,
// `PacketTunnel`, and macOS `Runner` share a single generated declaration.

import Darwin

typealias TunnProtectFdCallback = @convention(c) (Int32) -> Int32

typealias TunnTunStatusCallback = @convention(c) (
  UnsafePointer<CChar>?,
  UnsafePointer<CChar>?,
  UnsafePointer<CChar>?
) -> Void

@_silgen_name("tunn_debug_log_clear")
func c_tunn_debug_log_clear() -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_debug_log_configure")
func c_tunn_debug_log_configure(
  _ dir: UnsafePointer<CChar>?,
  _ enabled: Int32
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_dial_free")
func c_tunn_dial_free(_ c: UnsafeMutablePointer<CChar>?)

@_silgen_name("tunn_ed25519_generate")
func c_tunn_ed25519_generate(_ cRequest: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_netcheck")
func c_tunn_netcheck(_ cRelay: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_netiface_set")
func c_tunn_netiface_set(_ cJSON: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_netiface_set_nat64_prefix")
func c_tunn_netiface_set_nat64_prefix(_ cPrefix: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_open_room_agents_blob")
func c_tunn_open_room_agents_blob(
  _ cBlobJSON: UnsafePointer<CChar>?,
  _ cRoomID: UnsafePointer<CChar>?,
  _ cHostKey: UnsafePointer<CChar>?,
  _ cRecipientSeedB64: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_pair_start")
func c_tunn_pair_start(
  _ cLink: UnsafePointer<CChar>?,
  _ cKey: UnsafePointer<CChar>?,
  _ cLabel: UnsafePointer<CChar>?,
  _ port: Int64,
  _ dartAPI: UnsafeMutableRawPointer?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_pair_stop")
func c_tunn_pair_stop(_ cID: UnsafePointer<CChar>?)

@_silgen_name("tunn_ping")
func c_tunn_ping(
  _ cRelay: UnsafePointer<CChar>?,
  _ cTarget: UnsafePointer<CChar>?,
  _ cKey: UnsafePointer<CChar>?,
  _ cHostKey: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_relay_exec")
func c_tunn_relay_exec(
  _ cRelay: UnsafePointer<CChar>?,
  _ cKey: UnsafePointer<CChar>?,
  _ cHostKey: UnsafePointer<CChar>?,
  _ cCmd: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_relay_reset")
func c_tunn_relay_reset() -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_room_info")
func c_tunn_room_info(
  _ cRelay: UnsafePointer<CChar>?,
  _ cKey: UnsafePointer<CChar>?,
  _ cHostKey: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_room_watch_start")
func c_tunn_room_watch_start(
  _ cRelay: UnsafePointer<CChar>?,
  _ cKey: UnsafePointer<CChar>?,
  _ cHostKey: UnsafePointer<CChar>?,
  _ port: Int64,
  _ dartAPI: UnsafeMutableRawPointer?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_room_watch_stop")
func c_tunn_room_watch_stop(_ cID: UnsafePointer<CChar>?)

@_silgen_name("tunn_socks_reset")
func c_tunn_socks_reset(_ cAddr: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_socks_resume")
func c_tunn_socks_resume(_ cAddr: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_socks_set_exit")
func c_tunn_socks_set_exit(
  _ cAddr: UnsafePointer<CChar>?,
  _ cNode: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_socks_set_exit_route")
func c_tunn_socks_set_exit_route(
  _ cAddr: UnsafePointer<CChar>?,
  _ cRoute: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_socks_set_rewrite_hosts")
func c_tunn_socks_set_rewrite_hosts(
  _ cAddr: UnsafePointer<CChar>?,
  _ cOriginsJSON: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_socks_start")
func c_tunn_socks_start(
  _ cRelay: UnsafePointer<CChar>?,
  _ cKey: UnsafePointer<CChar>?,
  _ cHostKey: UnsafePointer<CChar>?,
  _ cNodesJSON: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_socks_stop")
func c_tunn_socks_stop(_ cAddr: UnsafePointer<CChar>?)

@_silgen_name("tunn_socks_update_nodes")
func c_tunn_socks_update_nodes(
  _ cAddr: UnsafePointer<CChar>?,
  _ cNodesJSON: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_ssh_close")
func c_tunn_ssh_close(_ cID: UInt64)

@_silgen_name("tunn_ssh_connect")
func c_tunn_ssh_connect(
  _ cReqJSON: UnsafePointer<CChar>?,
  _ cPortID: Int64,
  _ cDartAPI: UnsafeMutableRawPointer?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_ssh_ctrl_close")
func c_tunn_ssh_ctrl_close(_ cCtrlID: UInt64)

@_silgen_name("tunn_ssh_ctrl_open")
func c_tunn_ssh_ctrl_open(
  _ cID: UInt64,
  _ cPortID: Int64,
  _ cDartAPI: UnsafeMutableRawPointer?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_ssh_ctrl_write")
func c_tunn_ssh_ctrl_write(
  _ cCtrlID: UInt64,
  _ cData: UnsafePointer<UInt8>?,
  _ cLen: Int32
) -> Int32

@_silgen_name("tunn_ssh_exec")
func c_tunn_ssh_exec(
  _ cID: UInt64,
  _ cCmd: UnsafePointer<CChar>?,
  _ cTimeoutMs: Int32
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_ssh_probe")
func c_tunn_ssh_probe(_ cID: UInt64)

@_silgen_name("tunn_ssh_pty_request")
func c_tunn_ssh_pty_request(
  _ cID: UInt64,
  _ cReqJSON: UnsafePointer<CChar>?,
  _ cDartPort: Int64,
  _ cDartAPI: UnsafeMutableRawPointer?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_ssh_resize")
func c_tunn_ssh_resize(
  _ cID: UInt64,
  _ cCols: Int32,
  _ cRows: Int32,
  _ cPxW: Int32,
  _ cPxH: Int32
) -> Int32

@_silgen_name("tunn_ssh_sftp_cancel")
func c_tunn_ssh_sftp_cancel(_ cTransferID: UInt64)

@_silgen_name("tunn_ssh_sftp_close")
func c_tunn_ssh_sftp_close(_ cSftpID: UInt64)

@_silgen_name("tunn_ssh_sftp_op")
func c_tunn_ssh_sftp_op(
  _ cSftpID: UInt64,
  _ cOpJSON: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_ssh_sftp_open")
func c_tunn_ssh_sftp_open(_ cSessID: UInt64) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_ssh_sftp_transfer")
func c_tunn_ssh_sftp_transfer(
  _ cSftpID: UInt64,
  _ cReqJSON: UnsafePointer<CChar>?,
  _ cPortID: Int64,
  _ cDartAPI: UnsafeMutableRawPointer?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_ssh_unix_http")
func c_tunn_ssh_unix_http(
  _ cID: UInt64,
  _ cReqJSON: UnsafePointer<CChar>?,
  _ cDartPort: Int64,
  _ cDartAPI: UnsafeMutableRawPointer?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_ssh_write")
func c_tunn_ssh_write(_ cID: UInt64, _ cData: UnsafePointer<UInt8>?, _ cLen: Int32) -> Int32

@_silgen_name("tunn_tun_network_config")
func c_tunn_tun_network_config() -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_tun_notify_network_change")
func c_tunn_tun_notify_network_change(_ id: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_tun_set_default_interface")
func c_tunn_tun_set_default_interface(
  _ id: UnsafePointer<CChar>?,
  _ ifIndex: UInt32
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_tun_set_exit")
func c_tunn_tun_set_exit(
  _ id: UnsafePointer<CChar>?,
  _ nodeName: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_tun_set_protect_callback")
func c_tunn_tun_set_protect_callback(_ fn: TunnProtectFdCallback?)

@_silgen_name("tunn_tun_set_rewrite_hosts")
func c_tunn_tun_set_rewrite_hosts(
  _ id: UnsafePointer<CChar>?,
  _ originsJSON: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_tun_set_route_policy")
func c_tunn_tun_set_route_policy(
  _ id: UnsafePointer<CChar>?,
  _ policy: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_tun_set_status_callback")
func c_tunn_tun_set_status_callback(_ fn: TunnTunStatusCallback?)

@_silgen_name("tunn_tun_set_upstream_dns")
func c_tunn_tun_set_upstream_dns(
  _ id: UnsafePointer<CChar>?,
  _ upstreamDNS: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_tun_start_json")
func c_tunn_tun_start_json(
  _ fd: Int32,
  _ keyPEM: UnsafePointer<CChar>?,
  _ configJSON: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_tun_status")
func c_tunn_tun_status(_ id: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_tun_stop")
func c_tunn_tun_stop(_ id: UnsafePointer<CChar>?) -> UnsafeMutablePointer<CChar>?

@_silgen_name("tunn_tun_update_nodes")
func c_tunn_tun_update_nodes(
  _ id: UnsafePointer<CChar>?,
  _ nodesJSON: UnsafePointer<CChar>?
) -> UnsafeMutablePointer<CChar>?
