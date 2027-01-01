import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_socks_backend.dart';
import 'package:tunn_app/core/native/tunn_ssh_backend.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

class InMemoryThemePreferences implements ThemePreferencesRepository {
  InMemoryThemePreferences([
    ThemePreferences preferences = const ThemePreferences(
      themeMode: ThemeMode.system,
      palette: AppPalette.catppuccin,
    ),
  ]) : _preferences = preferences;

  ThemePreferences _preferences;

  @override
  Future<ThemePreferences> load() async => _preferences;

  @override
  Future<void> save(ThemePreferences preferences) async {
    _preferences = preferences;
  }
}

class InMemorySecureStorage extends FlutterSecureStorage {
  final Map<String, String> _store = {};

  /// The keys currently held, so tests can assert what stays in the Keychain.
  Set<String> get keys => _store.keys.toSet();

  @override
  Future<String?> read({
    required String key,
    AppleOptions? iOptions,
    AndroidOptions? aOptions,
    LinuxOptions? lOptions,
    WebOptions? webOptions,
    AppleOptions? mOptions,
    WindowsOptions? wOptions,
  }) async => _store[key];

  @override
  Future<void> write({
    required String key,
    required String? value,
    AppleOptions? iOptions,
    AndroidOptions? aOptions,
    LinuxOptions? lOptions,
    WebOptions? webOptions,
    AppleOptions? mOptions,
    WindowsOptions? wOptions,
  }) async {
    if (value == null) {
      _store.remove(key);
    } else {
      _store[key] = value;
    }
  }

  @override
  Future<void> delete({
    required String key,
    AppleOptions? iOptions,
    AndroidOptions? aOptions,
    LinuxOptions? lOptions,
    WebOptions? webOptions,
    AppleOptions? mOptions,
    WindowsOptions? wOptions,
  }) async {
    _store.remove(key);
  }
}

class FakeSocksBackend implements TunnSocksBackend {
  FakeSocksBackend({
    this.addr = '127.0.0.1:54321',
    this.startReply,
    this.updateReply = '{"ok":true}',
    this.setRewriteHostsReply = '{"ok":true}',
    this.setExitReply,
    this.setExitRouteReply,
    this.resetReply = '{"ok":true}',
    this.resumeReply,
  });

  final String addr;
  String? startReply;
  String updateReply;
  String setRewriteHostsReply;
  String? setExitReply;
  String? setExitRouteReply;
  String resetReply;
  String? resumeReply;
  final List<Map<String, String>> starts = <Map<String, String>>[];
  final List<String> resets = <String>[];
  final List<String> resumes = <String>[];
  final List<String> stoppedAddrs = <String>[];
  final List<String> updatedNodes = <String>[];
  final List<Map<String, String>> updateCalls = <Map<String, String>>[];
  final List<String> rewriteHostUpdates = <String>[];
  final List<Map<String, String>> rewriteHostUpdateCalls =
      <Map<String, String>>[];
  final List<Map<String, String>> exitCalls = <Map<String, String>>[];
  final List<Map<String, String>> exitRouteCalls = <Map<String, String>>[];

  @override
  String start({
    required String relay,
    required String keyPem,
    required String relayHostKey,
    required String nodesJson,
  }) {
    starts.add({
      'relay': relay,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
      'nodesJson': nodesJson,
    });
    return startReply ?? '{"addr":"$addr"}';
  }

  @override
  String updateNodes(String addr, String nodesJson) {
    updatedNodes.add(nodesJson);
    updateCalls.add({'addr': addr, 'nodesJson': nodesJson});
    return updateReply;
  }

  @override
  String setRewriteHosts(String addr, String originsJson) {
    rewriteHostUpdates.add(originsJson);
    rewriteHostUpdateCalls.add({'addr': addr, 'originsJson': originsJson});
    return setRewriteHostsReply;
  }

  @override
  String setExit(String addr, String nodeName) {
    exitCalls.add({'addr': addr, 'node': nodeName});
    if (setExitReply != null) {
      return setExitReply!;
    }
    final status = nodeName.isEmpty ? 'idle' : 'direct-wan';
    return '{"ok":true,"node":"$nodeName","status":"$status"}';
  }

  @override
  String setExitRoute(String addr, String route) {
    exitRouteCalls.add({'addr': addr, 'route': route});
    if (setExitRouteReply != null) {
      return setExitRouteReply!;
    }
    final canonical = route.trim().toLowerCase() == 'all' ? '' : route.trim();
    return '{"ok":true,"route":"$canonical"}';
  }

  @override
  String reset(String addr) {
    resets.add(addr);
    return resetReply;
  }

  @override
  String resume(String addr) {
    resumes.add(addr);
    return resumeReply ?? resetReply;
  }

  @override
  void stop(String addr) {
    stoppedAddrs.add(addr);
  }
}

class FakeTunnDialBackend implements TunnDialBackend {
  FakeTunnDialBackend(
    this.unusedLegacyReply, {
    this.onResetRelay,
    this.netcheckReply = '{}',
    this.pingReply = '{}',
    this.roomInfoReply = '{"output":"{\\"room\\":\\"r\\"}"}',
    this.relayExecReply = '{"ok":true,"stdout":""}',
    this.roomWatchStartReply = '{"id":"w1"}',
    this.pairStartReply = '{"id":"p1"}',
    this.onPairStart,
    this.openRoomAgentsBlobReply = '{"ok":false}',
    this.onOpenRoomAgentsBlob,
  });

  FakeTunnDialBackend.named({
    this.onResetRelay,
    this.netcheckReply = '{}',
    this.pingReply = '{}',
    this.roomInfoReply = '{"output":"{\\"room\\":\\"r\\"}"}',
    this.relayExecReply = '{"ok":true,"stdout":""}',
    this.roomWatchStartReply = '{"id":"w1"}',
    this.pairStartReply = '{"id":"p1"}',
    this.onPairStart,
    this.openRoomAgentsBlobReply = '{"ok":false}',
    this.onOpenRoomAgentsBlob,
  }) : unusedLegacyReply = '{}';

  final String unusedLegacyReply;
  final void Function()? onResetRelay;
  final String netcheckReply;
  String pingReply;
  String roomInfoReply;
  String relayExecReply;
  String roomWatchStartReply;
  String pairStartReply;
  final String Function({
    required String link,
    required String keyPem,
    required String label,
    required int port,
    required Pointer<Void> dartApi,
  })?
  onPairStart;
  String openRoomAgentsBlobReply;
  final String Function({
    required String blobJson,
    required String roomId,
    required String hostKey,
    required String recipientSeedB64,
  })?
  onOpenRoomAgentsBlob;
  final netchecks = <String>[];
  final roomInfos = <Map<String, String>>[];
  final relayExecs = <Map<String, String>>[];
  final pings = <Map<String, String>>[];
  final resets = <int>[];
  final roomWatchStarts = <Map<String, Object?>>[];
  final roomWatchStops = <String>[];
  final pairStarts = <Map<String, Object?>>[];
  final pairStops = <String>[];
  final openRoomAgentsBlobCalls = <Map<String, String>>[];

  @override
  String netcheck(String relay) {
    netchecks.add(relay);
    return netcheckReply;
  }

  @override
  String roomInfo({
    required String relay,
    required String keyPem,
    required String relayHostKey,
  }) {
    roomInfos.add({
      'relay': relay,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
    });
    return roomInfoReply;
  }

  @override
  String ping({
    required String relay,
    required String target,
    required String keyPem,
    required String relayHostKey,
  }) {
    pings.add({
      'relay': relay,
      'target': target,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
    });
    return pingReply;
  }

  @override
  String relayExec({
    required String relay,
    required String keyPem,
    required String relayHostKey,
    required String cmd,
  }) {
    relayExecs.add({
      'relay': relay,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
      'cmd': cmd,
    });
    return relayExecReply;
  }

  @override
  String resetRelay() {
    resets.add(resets.length + 1);
    onResetRelay?.call();
    return '{"ok":true}';
  }

  @override
  String roomWatchStart({
    required String relay,
    required String keyPem,
    required String relayHostKey,
    required int port,
    required Pointer<Void> dartApi,
  }) {
    roomWatchStarts.add({
      'relay': relay,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
      'port': port,
      'dartApi': dartApi,
    });
    return roomWatchStartReply;
  }

  @override
  void roomWatchStop(String id) {
    roomWatchStops.add(id);
  }

  @override
  String pairStart({
    required String link,
    required String keyPem,
    required String label,
    required int port,
    required Pointer<Void> dartApi,
  }) {
    pairStarts.add({
      'link': link,
      'keyPem': keyPem,
      'label': label,
      'port': port,
      'dartApi': dartApi,
    });
    final custom = onPairStart;
    if (custom != null) {
      return custom(
        link: link,
        keyPem: keyPem,
        label: label,
        port: port,
        dartApi: dartApi,
      );
    }
    return pairStartReply;
  }

  @override
  void pairStop(String id) {
    pairStops.add(id);
  }

  @override
  String openRoomAgentsBlob({
    required String blobJson,
    required String roomId,
    required String hostKey,
    required String recipientSeedB64,
  }) {
    openRoomAgentsBlobCalls.add({
      'blobJson': blobJson,
      'roomId': roomId,
      'hostKey': hostKey,
      'recipientSeedB64': recipientSeedB64,
    });
    final custom = onOpenRoomAgentsBlob;
    if (custom != null) {
      return custom(
        blobJson: blobJson,
        roomId: roomId,
        hostKey: hostKey,
        recipientSeedB64: recipientSeedB64,
      );
    }
    return openRoomAgentsBlobReply;
  }
}

/// Injectable [TunnSshBackend] test double recording every `tunn_ssh_*` FFI
/// call without loading `libtunn`.
class FakeTunnSshBackend implements TunnSshBackend {
  FakeTunnSshBackend({
    this.connectReply = '{"id":1}',
    this.writeResult = 0,
    this.resizeResult = 0,
    this.execReply = '{"stdout":"","stderr":"","exit_code":0}',
    this.ctrlOpenReply = '{"ctrl_id":1}',
    this.ctrlWriteResult = 0,
    this.sftpOpenReply = '{"sftp_id":1}',
    this.sftpOpReply = '{"ok":true}',
    this.sftpTransferReply = '{"transfer_id":1}',
    this.onConnect,
    this.onWrite,
    this.onResize,
    this.onProbe,
    this.onClose,
    this.onExec,
    this.onCtrlOpen,
    this.onCtrlWrite,
    this.onCtrlClose,
    this.onSftpOpen,
    this.onSftpClose,
    this.onSftpOp,
    this.onSftpTransfer,
    this.onSftpCancel,
  });

  String connectReply;
  int writeResult;
  int resizeResult;
  String execReply;
  String ctrlOpenReply;
  int ctrlWriteResult;
  String sftpOpenReply;
  String sftpOpReply;
  String sftpTransferReply;

  String Function(
    Map<String, Object?> request,
    int dartPort,
    Pointer<Void> dartApi,
  )?
  onConnect;
  int Function(int sessionId, Uint8List data)? onWrite;
  int Function(int sessionId, int cols, int rows, int pxW, int pxH)? onResize;
  void Function(int sessionId)? onProbe;
  void Function(int sessionId)? onClose;
  String Function(int sessionId, String command, int timeoutMs)? onExec;
  String Function(int sessionId, int dartPort, Pointer<Void> dartApi)?
  onCtrlOpen;
  int Function(int ctrlId, Uint8List data)? onCtrlWrite;
  void Function(int ctrlId)? onCtrlClose;
  String Function(int sessionId)? onSftpOpen;
  void Function(int sftpId)? onSftpClose;
  String Function(int sftpId, Map<String, Object?> op)? onSftpOp;
  String Function(
    int sftpId,
    Map<String, Object?> request,
    int progressPort,
    Pointer<Void> dartApi,
  )?
  onSftpTransfer;
  void Function(int transferId)? onSftpCancel;

  final List<
    ({Map<String, Object?> request, int dartPort, Pointer<Void> dartApi})
  >
  connectCalls = [];
  final List<({int sessionId, Uint8List data})> writes = [];
  final List<({int sessionId, int cols, int rows, int pxW, int pxH})> resizes =
      [];
  final List<int> probes = [];
  final List<int> closes = [];
  final List<({int sessionId, String command, int timeoutMs})> execCalls = [];
  final List<({int sessionId, int dartPort, Pointer<Void> dartApi})> ctrlOpens =
      [];
  final List<({int ctrlId, Uint8List data})> ctrlWrites = [];
  final List<int> ctrlCloses = [];
  final List<int> sftpOpens = [];
  final List<int> sftpCloses = [];
  final List<({int sftpId, Map<String, Object?> op})> sftpOps = [];
  final List<
    ({
      int sftpId,
      Map<String, Object?> request,
      int progressPort,
      Pointer<Void> dartApi,
    })
  >
  sftpTransfers = [];
  final List<int> sftpCancels = [];

  @override
  String connect({
    required String requestJson,
    required int dartPort,
    required Pointer<Void> dartApi,
  }) {
    final req = (jsonDecode(requestJson) as Map).cast<String, Object?>();
    connectCalls.add((request: req, dartPort: dartPort, dartApi: dartApi));
    final cb = onConnect;
    if (cb != null) return cb(req, dartPort, dartApi);
    return connectReply;
  }

  @override
  int write(int sessionId, Uint8List data) {
    final copy = Uint8List.fromList(data);
    writes.add((sessionId: sessionId, data: copy));
    final cb = onWrite;
    if (cb != null) return cb(sessionId, copy);
    return writeResult;
  }

  @override
  int resize(
    int sessionId,
    int cols,
    int rows,
    int pixelWidth,
    int pixelHeight,
  ) {
    resizes.add((
      sessionId: sessionId,
      cols: cols,
      rows: rows,
      pxW: pixelWidth,
      pxH: pixelHeight,
    ));
    final cb = onResize;
    if (cb != null) return cb(sessionId, cols, rows, pixelWidth, pixelHeight);
    return resizeResult;
  }

  @override
  void probe(int sessionId) {
    probes.add(sessionId);
    onProbe?.call(sessionId);
  }

  @override
  void close(int sessionId) {
    closes.add(sessionId);
    onClose?.call(sessionId);
  }

  @override
  String exec(int sessionId, String command, int timeoutMs) {
    execCalls.add((
      sessionId: sessionId,
      command: command,
      timeoutMs: timeoutMs,
    ));
    final cb = onExec;
    if (cb != null) return cb(sessionId, command, timeoutMs);
    return execReply;
  }

  @override
  String ctrlOpen({
    required int sessionId,
    required int dartPort,
    required Pointer<Void> dartApi,
  }) {
    ctrlOpens.add((sessionId: sessionId, dartPort: dartPort, dartApi: dartApi));
    final cb = onCtrlOpen;
    if (cb != null) return cb(sessionId, dartPort, dartApi);
    return ctrlOpenReply;
  }

  @override
  int ctrlWrite(int ctrlId, Uint8List data) {
    final copy = Uint8List.fromList(data);
    ctrlWrites.add((ctrlId: ctrlId, data: copy));
    final cb = onCtrlWrite;
    if (cb != null) return cb(ctrlId, copy);
    return ctrlWriteResult;
  }

  @override
  void ctrlClose(int ctrlId) {
    ctrlCloses.add(ctrlId);
    onCtrlClose?.call(ctrlId);
  }

  @override
  String sftpOpen(int sessionId) {
    sftpOpens.add(sessionId);
    final cb = onSftpOpen;
    if (cb != null) return cb(sessionId);
    return sftpOpenReply;
  }

  @override
  void sftpClose(int sftpId) {
    sftpCloses.add(sftpId);
    onSftpClose?.call(sftpId);
  }

  @override
  String sftpOp(int sftpId, String opJson) {
    final op = (jsonDecode(opJson) as Map).cast<String, Object?>();
    sftpOps.add((sftpId: sftpId, op: op));
    final cb = onSftpOp;
    if (cb != null) return cb(sftpId, op);
    return sftpOpReply;
  }

  @override
  String sftpTransfer({
    required int sftpId,
    required String requestJson,
    required int progressPort,
    required Pointer<Void> dartApi,
  }) {
    final req = (jsonDecode(requestJson) as Map).cast<String, Object?>();
    sftpTransfers.add((
      sftpId: sftpId,
      request: req,
      progressPort: progressPort,
      dartApi: dartApi,
    ));
    final cb = onSftpTransfer;
    if (cb != null) return cb(sftpId, req, progressPort, dartApi);
    return sftpTransferReply;
  }

  @override
  void sftpCancel(int transferId) {
    sftpCancels.add(transferId);
    onSftpCancel?.call(transferId);
  }
}

class NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}

/// Replaces [WakelockPlusPlatformInterface.instance] with [NoopWakelock] and
/// returns a callback that restores the previous instance.
VoidCallback installNoopWakelock() {
  final previous = WakelockPlusPlatformInterface.instance;
  WakelockPlusPlatformInterface.instance = NoopWakelock();
  return () => WakelockPlusPlatformInterface.instance = previous;
}
