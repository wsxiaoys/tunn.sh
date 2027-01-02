// GENERATED CODE - DO NOT MODIFY BY HAND
//
// Generated from cmd/libtunn/export.go by `make ffi-exports`
// (`go generate ./cmd/libtunn`).

import 'dart:ffi';

import 'package:ffi/ffi.dart';

typedef TunnDebugLogClearNative = Pointer<Utf8> Function();
typedef TunnDebugLogClearDart = Pointer<Utf8> Function();
typedef TunnDebugLogConfigureNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Int32,
    );
typedef TunnDebugLogConfigureDart = Pointer<Utf8> Function(Pointer<Utf8>, int);
typedef TunnDialFreeNative = Void Function(Pointer<Utf8>);
typedef TunnDialFreeDart = void Function(Pointer<Utf8>);
typedef TunnEd25519GenerateNative = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnEd25519GenerateDart = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnNetcheckNative = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnNetcheckDart = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnNetifaceSetNative = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnNetifaceSetDart = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnNetifaceSetNat64PrefixNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
    );
typedef TunnNetifaceSetNat64PrefixDart = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnOpenRoomAgentsBlobNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnOpenRoomAgentsBlobDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnPairStartNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Int64,
      Pointer<Void>,
    );
typedef TunnPairStartDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      int,
      Pointer<Void>,
    );
typedef TunnPairStopNative = Void Function(Pointer<Utf8>);
typedef TunnPairStopDart = void Function(Pointer<Utf8>);
typedef TunnPingNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnPingDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnRelayExecNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnRelayExecDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnRelayResetNative = Pointer<Utf8> Function();
typedef TunnRelayResetDart = Pointer<Utf8> Function();
typedef TunnRoomInfoNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnRoomInfoDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnRoomWatchStartNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Int64,
      Pointer<Void>,
    );
typedef TunnRoomWatchStartDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      int,
      Pointer<Void>,
    );
typedef TunnRoomWatchStopNative = Void Function(Pointer<Utf8>);
typedef TunnRoomWatchStopDart = void Function(Pointer<Utf8>);
typedef TunnSetHardwareEcdhCallbackNative =
    Void Function(
      Pointer<NativeFunction<Int Function(Pointer<Utf8>, Pointer<Uint8>, Size, Pointer<Uint8>, Size, Pointer<Size>)>>,
    );
typedef TunnSetHardwareEcdhCallbackDart =
    void Function(
      Pointer<NativeFunction<Int Function(Pointer<Utf8>, Pointer<Uint8>, Size, Pointer<Uint8>, Size, Pointer<Size>)>>,
    );
typedef TunnSetHardwareSignerCallbackNative =
    Void Function(
      Pointer<NativeFunction<Int Function(Pointer<Utf8>, Pointer<Uint8>, Size, Pointer<Uint8>, Size, Pointer<Size>)>>,
    );
typedef TunnSetHardwareSignerCallbackDart =
    void Function(
      Pointer<NativeFunction<Int Function(Pointer<Utf8>, Pointer<Uint8>, Size, Pointer<Uint8>, Size, Pointer<Size>)>>,
    );
typedef TunnSocksResetNative = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnSocksResetDart = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnSocksResumeNative = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnSocksResumeDart = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnSocksSetExitNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnSocksSetExitDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnSocksSetExitRouteNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnSocksSetExitRouteDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnSocksSetRewriteHostsNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnSocksSetRewriteHostsDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnSocksStartNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnSocksStartDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnSocksStopNative = Void Function(Pointer<Utf8>);
typedef TunnSocksStopDart = void Function(Pointer<Utf8>);
typedef TunnSocksUpdateNodesNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnSocksUpdateNodesDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnSshCloseNative = Void Function(Uint64);
typedef TunnSshCloseDart = void Function(int);
typedef TunnSshConnectNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Int64,
      Pointer<Void>,
    );
typedef TunnSshConnectDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      int,
      Pointer<Void>,
    );
typedef TunnSshCtrlCloseNative = Void Function(Uint64);
typedef TunnSshCtrlCloseDart = void Function(int);
typedef TunnSshCtrlOpenNative =
    Pointer<Utf8> Function(
      Uint64,
      Int64,
      Pointer<Void>,
    );
typedef TunnSshCtrlOpenDart = Pointer<Utf8> Function(int, int, Pointer<Void>);
typedef TunnSshCtrlWriteNative = Int32 Function(Uint64, Pointer<Uint8>, Int32);
typedef TunnSshCtrlWriteDart = int Function(int, Pointer<Uint8>, int);
typedef TunnSshExecNative =
    Pointer<Utf8> Function(
      Uint64,
      Pointer<Utf8>,
      Int32,
    );
typedef TunnSshExecDart = Pointer<Utf8> Function(int, Pointer<Utf8>, int);
typedef TunnSshProbeNative = Void Function(Uint64);
typedef TunnSshProbeDart = void Function(int);
typedef TunnSshPtyRequestNative =
    Pointer<Utf8> Function(
      Uint64,
      Pointer<Utf8>,
      Int64,
      Pointer<Void>,
    );
typedef TunnSshPtyRequestDart =
    Pointer<Utf8> Function(
      int,
      Pointer<Utf8>,
      int,
      Pointer<Void>,
    );
typedef TunnSshResizeNative =
    Int32 Function(
      Uint64,
      Int32,
      Int32,
      Int32,
      Int32,
    );
typedef TunnSshResizeDart = int Function(int, int, int, int, int);
typedef TunnSshSftpCancelNative = Void Function(Uint64);
typedef TunnSshSftpCancelDart = void Function(int);
typedef TunnSshSftpCloseNative = Void Function(Uint64);
typedef TunnSshSftpCloseDart = void Function(int);
typedef TunnSshSftpOpNative = Pointer<Utf8> Function(Uint64, Pointer<Utf8>);
typedef TunnSshSftpOpDart = Pointer<Utf8> Function(int, Pointer<Utf8>);
typedef TunnSshSftpOpenNative = Pointer<Utf8> Function(Uint64);
typedef TunnSshSftpOpenDart = Pointer<Utf8> Function(int);
typedef TunnSshSftpTransferNative =
    Pointer<Utf8> Function(
      Uint64,
      Pointer<Utf8>,
      Int64,
      Pointer<Void>,
    );
typedef TunnSshSftpTransferDart =
    Pointer<Utf8> Function(
      int,
      Pointer<Utf8>,
      int,
      Pointer<Void>,
    );
typedef TunnSshUnixHttpNative =
    Pointer<Utf8> Function(
      Uint64,
      Pointer<Utf8>,
      Int64,
      Pointer<Void>,
    );
typedef TunnSshUnixHttpDart =
    Pointer<Utf8> Function(
      int,
      Pointer<Utf8>,
      int,
      Pointer<Void>,
    );
typedef TunnSshWriteNative = Int32 Function(Uint64, Pointer<Uint8>, Int32);
typedef TunnSshWriteDart = int Function(int, Pointer<Uint8>, int);
typedef TunnTunNetworkConfigNative = Pointer<Utf8> Function();
typedef TunnTunNetworkConfigDart = Pointer<Utf8> Function();
typedef TunnTunNotifyNetworkChangeNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
    );
typedef TunnTunNotifyNetworkChangeDart = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnTunSetDefaultInterfaceNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      UnsignedInt,
    );
typedef TunnTunSetDefaultInterfaceDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      int,
    );
typedef TunnTunSetExitNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnTunSetExitDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnTunSetProtectCallbackNative =
    Void Function(
      Pointer<NativeFunction<Int Function(Int)>>,
    );
typedef TunnTunSetProtectCallbackDart =
    void Function(
      Pointer<NativeFunction<Int Function(Int)>>,
    );
typedef TunnTunSetRewriteHostsNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnTunSetRewriteHostsDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnTunSetRoutePolicyNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnTunSetRoutePolicyDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnTunSetStatusCallbackNative =
    Void Function(
      Pointer<NativeFunction<Void Function(Pointer<Utf8>, Pointer<Utf8>, Pointer<Utf8>)>>,
    );
typedef TunnTunSetStatusCallbackDart =
    void Function(
      Pointer<NativeFunction<Void Function(Pointer<Utf8>, Pointer<Utf8>, Pointer<Utf8>)>>,
    );
typedef TunnTunSetUpstreamDnsNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnTunSetUpstreamDnsDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnTunStartJsonNative =
    Pointer<Utf8> Function(
      Int,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnTunStartJsonDart =
    Pointer<Utf8> Function(
      int,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnTunStatusNative = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnTunStatusDart = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnTunStopNative = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnTunStopDart = Pointer<Utf8> Function(Pointer<Utf8>);
typedef TunnTunUpdateNodesNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef TunnTunUpdateNodesDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
    );

class TunnFfiBindings {
  const TunnFfiBindings(this._lib);

  final DynamicLibrary _lib;

  TunnDebugLogClearDart lookupTunnDebugLogClear() =>
      _lib.lookupFunction<TunnDebugLogClearNative, TunnDebugLogClearDart>('tunn_debug_log_clear');

  TunnDebugLogClearDart? tryLookupTunnDebugLogClear() => _tryLookup(lookupTunnDebugLogClear);

  TunnDebugLogConfigureDart lookupTunnDebugLogConfigure() =>
      _lib.lookupFunction<TunnDebugLogConfigureNative, TunnDebugLogConfigureDart>('tunn_debug_log_configure');

  TunnDebugLogConfigureDart? tryLookupTunnDebugLogConfigure() => _tryLookup(lookupTunnDebugLogConfigure);

  TunnDialFreeDart lookupTunnDialFree() =>
      _lib.lookupFunction<TunnDialFreeNative, TunnDialFreeDart>('tunn_dial_free');

  TunnDialFreeDart? tryLookupTunnDialFree() => _tryLookup(lookupTunnDialFree);

  TunnEd25519GenerateDart lookupTunnEd25519Generate() =>
      _lib.lookupFunction<TunnEd25519GenerateNative, TunnEd25519GenerateDart>('tunn_ed25519_generate');

  TunnEd25519GenerateDart? tryLookupTunnEd25519Generate() => _tryLookup(lookupTunnEd25519Generate);

  TunnNetcheckDart lookupTunnNetcheck() =>
      _lib.lookupFunction<TunnNetcheckNative, TunnNetcheckDart>('tunn_netcheck');

  TunnNetcheckDart? tryLookupTunnNetcheck() => _tryLookup(lookupTunnNetcheck);

  TunnNetifaceSetDart lookupTunnNetifaceSet() =>
      _lib.lookupFunction<TunnNetifaceSetNative, TunnNetifaceSetDart>('tunn_netiface_set');

  TunnNetifaceSetDart? tryLookupTunnNetifaceSet() => _tryLookup(lookupTunnNetifaceSet);

  TunnNetifaceSetNat64PrefixDart lookupTunnNetifaceSetNat64Prefix() =>
      _lib.lookupFunction<TunnNetifaceSetNat64PrefixNative, TunnNetifaceSetNat64PrefixDart>('tunn_netiface_set_nat64_prefix');

  TunnNetifaceSetNat64PrefixDart? tryLookupTunnNetifaceSetNat64Prefix() => _tryLookup(lookupTunnNetifaceSetNat64Prefix);

  TunnOpenRoomAgentsBlobDart lookupTunnOpenRoomAgentsBlob() =>
      _lib.lookupFunction<TunnOpenRoomAgentsBlobNative, TunnOpenRoomAgentsBlobDart>('tunn_open_room_agents_blob');

  TunnOpenRoomAgentsBlobDart? tryLookupTunnOpenRoomAgentsBlob() => _tryLookup(lookupTunnOpenRoomAgentsBlob);

  TunnPairStartDart lookupTunnPairStart() =>
      _lib.lookupFunction<TunnPairStartNative, TunnPairStartDart>('tunn_pair_start');

  TunnPairStartDart? tryLookupTunnPairStart() => _tryLookup(lookupTunnPairStart);

  TunnPairStopDart lookupTunnPairStop() =>
      _lib.lookupFunction<TunnPairStopNative, TunnPairStopDart>('tunn_pair_stop');

  TunnPairStopDart? tryLookupTunnPairStop() => _tryLookup(lookupTunnPairStop);

  TunnPingDart lookupTunnPing() =>
      _lib.lookupFunction<TunnPingNative, TunnPingDart>('tunn_ping');

  TunnPingDart? tryLookupTunnPing() => _tryLookup(lookupTunnPing);

  TunnRelayExecDart lookupTunnRelayExec() =>
      _lib.lookupFunction<TunnRelayExecNative, TunnRelayExecDart>('tunn_relay_exec');

  TunnRelayExecDart? tryLookupTunnRelayExec() => _tryLookup(lookupTunnRelayExec);

  TunnRelayResetDart lookupTunnRelayReset() =>
      _lib.lookupFunction<TunnRelayResetNative, TunnRelayResetDart>('tunn_relay_reset');

  TunnRelayResetDart? tryLookupTunnRelayReset() => _tryLookup(lookupTunnRelayReset);

  TunnRoomInfoDart lookupTunnRoomInfo() =>
      _lib.lookupFunction<TunnRoomInfoNative, TunnRoomInfoDart>('tunn_room_info');

  TunnRoomInfoDart? tryLookupTunnRoomInfo() => _tryLookup(lookupTunnRoomInfo);

  TunnRoomWatchStartDart lookupTunnRoomWatchStart() =>
      _lib.lookupFunction<TunnRoomWatchStartNative, TunnRoomWatchStartDart>('tunn_room_watch_start');

  TunnRoomWatchStartDart? tryLookupTunnRoomWatchStart() => _tryLookup(lookupTunnRoomWatchStart);

  TunnRoomWatchStopDart lookupTunnRoomWatchStop() =>
      _lib.lookupFunction<TunnRoomWatchStopNative, TunnRoomWatchStopDart>('tunn_room_watch_stop');

  TunnRoomWatchStopDart? tryLookupTunnRoomWatchStop() => _tryLookup(lookupTunnRoomWatchStop);

  TunnSetHardwareEcdhCallbackDart lookupTunnSetHardwareEcdhCallback() =>
      _lib.lookupFunction<TunnSetHardwareEcdhCallbackNative, TunnSetHardwareEcdhCallbackDart>('tunn_set_hardware_ecdh_callback');

  TunnSetHardwareEcdhCallbackDart? tryLookupTunnSetHardwareEcdhCallback() => _tryLookup(lookupTunnSetHardwareEcdhCallback);

  TunnSetHardwareSignerCallbackDart lookupTunnSetHardwareSignerCallback() =>
      _lib.lookupFunction<TunnSetHardwareSignerCallbackNative, TunnSetHardwareSignerCallbackDart>('tunn_set_hardware_signer_callback');

  TunnSetHardwareSignerCallbackDart? tryLookupTunnSetHardwareSignerCallback() => _tryLookup(lookupTunnSetHardwareSignerCallback);

  TunnSocksResetDart lookupTunnSocksReset() =>
      _lib.lookupFunction<TunnSocksResetNative, TunnSocksResetDart>('tunn_socks_reset');

  TunnSocksResetDart? tryLookupTunnSocksReset() => _tryLookup(lookupTunnSocksReset);

  TunnSocksResumeDart lookupTunnSocksResume() =>
      _lib.lookupFunction<TunnSocksResumeNative, TunnSocksResumeDart>('tunn_socks_resume');

  TunnSocksResumeDart? tryLookupTunnSocksResume() => _tryLookup(lookupTunnSocksResume);

  TunnSocksSetExitDart lookupTunnSocksSetExit() =>
      _lib.lookupFunction<TunnSocksSetExitNative, TunnSocksSetExitDart>('tunn_socks_set_exit');

  TunnSocksSetExitDart? tryLookupTunnSocksSetExit() => _tryLookup(lookupTunnSocksSetExit);

  TunnSocksSetExitRouteDart lookupTunnSocksSetExitRoute() =>
      _lib.lookupFunction<TunnSocksSetExitRouteNative, TunnSocksSetExitRouteDart>('tunn_socks_set_exit_route');

  TunnSocksSetExitRouteDart? tryLookupTunnSocksSetExitRoute() => _tryLookup(lookupTunnSocksSetExitRoute);

  TunnSocksSetRewriteHostsDart lookupTunnSocksSetRewriteHosts() =>
      _lib.lookupFunction<TunnSocksSetRewriteHostsNative, TunnSocksSetRewriteHostsDart>('tunn_socks_set_rewrite_hosts');

  TunnSocksSetRewriteHostsDart? tryLookupTunnSocksSetRewriteHosts() => _tryLookup(lookupTunnSocksSetRewriteHosts);

  TunnSocksStartDart lookupTunnSocksStart() =>
      _lib.lookupFunction<TunnSocksStartNative, TunnSocksStartDart>('tunn_socks_start');

  TunnSocksStartDart? tryLookupTunnSocksStart() => _tryLookup(lookupTunnSocksStart);

  TunnSocksStopDart lookupTunnSocksStop() =>
      _lib.lookupFunction<TunnSocksStopNative, TunnSocksStopDart>('tunn_socks_stop');

  TunnSocksStopDart? tryLookupTunnSocksStop() => _tryLookup(lookupTunnSocksStop);

  TunnSocksUpdateNodesDart lookupTunnSocksUpdateNodes() =>
      _lib.lookupFunction<TunnSocksUpdateNodesNative, TunnSocksUpdateNodesDart>('tunn_socks_update_nodes');

  TunnSocksUpdateNodesDart? tryLookupTunnSocksUpdateNodes() => _tryLookup(lookupTunnSocksUpdateNodes);

  TunnSshCloseDart lookupTunnSshClose() =>
      _lib.lookupFunction<TunnSshCloseNative, TunnSshCloseDart>('tunn_ssh_close');

  TunnSshCloseDart? tryLookupTunnSshClose() => _tryLookup(lookupTunnSshClose);

  TunnSshConnectDart lookupTunnSshConnect() =>
      _lib.lookupFunction<TunnSshConnectNative, TunnSshConnectDart>('tunn_ssh_connect');

  TunnSshConnectDart? tryLookupTunnSshConnect() => _tryLookup(lookupTunnSshConnect);

  TunnSshCtrlCloseDart lookupTunnSshCtrlClose() =>
      _lib.lookupFunction<TunnSshCtrlCloseNative, TunnSshCtrlCloseDart>('tunn_ssh_ctrl_close');

  TunnSshCtrlCloseDart? tryLookupTunnSshCtrlClose() => _tryLookup(lookupTunnSshCtrlClose);

  TunnSshCtrlOpenDart lookupTunnSshCtrlOpen() =>
      _lib.lookupFunction<TunnSshCtrlOpenNative, TunnSshCtrlOpenDart>('tunn_ssh_ctrl_open');

  TunnSshCtrlOpenDart? tryLookupTunnSshCtrlOpen() => _tryLookup(lookupTunnSshCtrlOpen);

  TunnSshCtrlWriteDart lookupTunnSshCtrlWrite() =>
      _lib.lookupFunction<TunnSshCtrlWriteNative, TunnSshCtrlWriteDart>('tunn_ssh_ctrl_write');

  TunnSshCtrlWriteDart? tryLookupTunnSshCtrlWrite() => _tryLookup(lookupTunnSshCtrlWrite);

  TunnSshExecDart lookupTunnSshExec() =>
      _lib.lookupFunction<TunnSshExecNative, TunnSshExecDart>('tunn_ssh_exec');

  TunnSshExecDart? tryLookupTunnSshExec() => _tryLookup(lookupTunnSshExec);

  TunnSshProbeDart lookupTunnSshProbe() =>
      _lib.lookupFunction<TunnSshProbeNative, TunnSshProbeDart>('tunn_ssh_probe');

  TunnSshProbeDart? tryLookupTunnSshProbe() => _tryLookup(lookupTunnSshProbe);

  TunnSshPtyRequestDart lookupTunnSshPtyRequest() =>
      _lib.lookupFunction<TunnSshPtyRequestNative, TunnSshPtyRequestDart>('tunn_ssh_pty_request');

  TunnSshPtyRequestDart? tryLookupTunnSshPtyRequest() => _tryLookup(lookupTunnSshPtyRequest);

  TunnSshResizeDart lookupTunnSshResize() =>
      _lib.lookupFunction<TunnSshResizeNative, TunnSshResizeDart>('tunn_ssh_resize');

  TunnSshResizeDart? tryLookupTunnSshResize() => _tryLookup(lookupTunnSshResize);

  TunnSshSftpCancelDart lookupTunnSshSftpCancel() =>
      _lib.lookupFunction<TunnSshSftpCancelNative, TunnSshSftpCancelDart>('tunn_ssh_sftp_cancel');

  TunnSshSftpCancelDart? tryLookupTunnSshSftpCancel() => _tryLookup(lookupTunnSshSftpCancel);

  TunnSshSftpCloseDart lookupTunnSshSftpClose() =>
      _lib.lookupFunction<TunnSshSftpCloseNative, TunnSshSftpCloseDart>('tunn_ssh_sftp_close');

  TunnSshSftpCloseDart? tryLookupTunnSshSftpClose() => _tryLookup(lookupTunnSshSftpClose);

  TunnSshSftpOpDart lookupTunnSshSftpOp() =>
      _lib.lookupFunction<TunnSshSftpOpNative, TunnSshSftpOpDart>('tunn_ssh_sftp_op');

  TunnSshSftpOpDart? tryLookupTunnSshSftpOp() => _tryLookup(lookupTunnSshSftpOp);

  TunnSshSftpOpenDart lookupTunnSshSftpOpen() =>
      _lib.lookupFunction<TunnSshSftpOpenNative, TunnSshSftpOpenDart>('tunn_ssh_sftp_open');

  TunnSshSftpOpenDart? tryLookupTunnSshSftpOpen() => _tryLookup(lookupTunnSshSftpOpen);

  TunnSshSftpTransferDart lookupTunnSshSftpTransfer() =>
      _lib.lookupFunction<TunnSshSftpTransferNative, TunnSshSftpTransferDart>('tunn_ssh_sftp_transfer');

  TunnSshSftpTransferDart? tryLookupTunnSshSftpTransfer() => _tryLookup(lookupTunnSshSftpTransfer);

  TunnSshUnixHttpDart lookupTunnSshUnixHttp() =>
      _lib.lookupFunction<TunnSshUnixHttpNative, TunnSshUnixHttpDart>('tunn_ssh_unix_http');

  TunnSshUnixHttpDart? tryLookupTunnSshUnixHttp() => _tryLookup(lookupTunnSshUnixHttp);

  TunnSshWriteDart lookupTunnSshWrite() =>
      _lib.lookupFunction<TunnSshWriteNative, TunnSshWriteDart>('tunn_ssh_write');

  TunnSshWriteDart? tryLookupTunnSshWrite() => _tryLookup(lookupTunnSshWrite);

  TunnTunNetworkConfigDart lookupTunnTunNetworkConfig() =>
      _lib.lookupFunction<TunnTunNetworkConfigNative, TunnTunNetworkConfigDart>('tunn_tun_network_config');

  TunnTunNetworkConfigDart? tryLookupTunnTunNetworkConfig() => _tryLookup(lookupTunnTunNetworkConfig);

  TunnTunNotifyNetworkChangeDart lookupTunnTunNotifyNetworkChange() =>
      _lib.lookupFunction<TunnTunNotifyNetworkChangeNative, TunnTunNotifyNetworkChangeDart>('tunn_tun_notify_network_change');

  TunnTunNotifyNetworkChangeDart? tryLookupTunnTunNotifyNetworkChange() => _tryLookup(lookupTunnTunNotifyNetworkChange);

  TunnTunSetDefaultInterfaceDart lookupTunnTunSetDefaultInterface() =>
      _lib.lookupFunction<TunnTunSetDefaultInterfaceNative, TunnTunSetDefaultInterfaceDart>('tunn_tun_set_default_interface');

  TunnTunSetDefaultInterfaceDart? tryLookupTunnTunSetDefaultInterface() => _tryLookup(lookupTunnTunSetDefaultInterface);

  TunnTunSetExitDart lookupTunnTunSetExit() =>
      _lib.lookupFunction<TunnTunSetExitNative, TunnTunSetExitDart>('tunn_tun_set_exit');

  TunnTunSetExitDart? tryLookupTunnTunSetExit() => _tryLookup(lookupTunnTunSetExit);

  TunnTunSetProtectCallbackDart lookupTunnTunSetProtectCallback() =>
      _lib.lookupFunction<TunnTunSetProtectCallbackNative, TunnTunSetProtectCallbackDart>('tunn_tun_set_protect_callback');

  TunnTunSetProtectCallbackDart? tryLookupTunnTunSetProtectCallback() => _tryLookup(lookupTunnTunSetProtectCallback);

  TunnTunSetRewriteHostsDart lookupTunnTunSetRewriteHosts() =>
      _lib.lookupFunction<TunnTunSetRewriteHostsNative, TunnTunSetRewriteHostsDart>('tunn_tun_set_rewrite_hosts');

  TunnTunSetRewriteHostsDart? tryLookupTunnTunSetRewriteHosts() => _tryLookup(lookupTunnTunSetRewriteHosts);

  TunnTunSetRoutePolicyDart lookupTunnTunSetRoutePolicy() =>
      _lib.lookupFunction<TunnTunSetRoutePolicyNative, TunnTunSetRoutePolicyDart>('tunn_tun_set_route_policy');

  TunnTunSetRoutePolicyDart? tryLookupTunnTunSetRoutePolicy() => _tryLookup(lookupTunnTunSetRoutePolicy);

  TunnTunSetStatusCallbackDart lookupTunnTunSetStatusCallback() =>
      _lib.lookupFunction<TunnTunSetStatusCallbackNative, TunnTunSetStatusCallbackDart>('tunn_tun_set_status_callback');

  TunnTunSetStatusCallbackDart? tryLookupTunnTunSetStatusCallback() => _tryLookup(lookupTunnTunSetStatusCallback);

  TunnTunSetUpstreamDnsDart lookupTunnTunSetUpstreamDns() =>
      _lib.lookupFunction<TunnTunSetUpstreamDnsNative, TunnTunSetUpstreamDnsDart>('tunn_tun_set_upstream_dns');

  TunnTunSetUpstreamDnsDart? tryLookupTunnTunSetUpstreamDns() => _tryLookup(lookupTunnTunSetUpstreamDns);

  TunnTunStartJsonDart lookupTunnTunStartJson() =>
      _lib.lookupFunction<TunnTunStartJsonNative, TunnTunStartJsonDart>('tunn_tun_start_json');

  TunnTunStartJsonDart? tryLookupTunnTunStartJson() => _tryLookup(lookupTunnTunStartJson);

  TunnTunStatusDart lookupTunnTunStatus() =>
      _lib.lookupFunction<TunnTunStatusNative, TunnTunStatusDart>('tunn_tun_status');

  TunnTunStatusDart? tryLookupTunnTunStatus() => _tryLookup(lookupTunnTunStatus);

  TunnTunStopDart lookupTunnTunStop() =>
      _lib.lookupFunction<TunnTunStopNative, TunnTunStopDart>('tunn_tun_stop');

  TunnTunStopDart? tryLookupTunnTunStop() => _tryLookup(lookupTunnTunStop);

  TunnTunUpdateNodesDart lookupTunnTunUpdateNodes() =>
      _lib.lookupFunction<TunnTunUpdateNodesNative, TunnTunUpdateNodesDart>('tunn_tun_update_nodes');

  TunnTunUpdateNodesDart? tryLookupTunnTunUpdateNodes() => _tryLookup(lookupTunnTunUpdateNodes);

  T? _tryLookup<T>(T Function() lookup) {
    try {
      return lookup();
    } catch (_) {
      return null;
    }
  }
}
