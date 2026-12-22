import 'dart:async';
import 'dart:ffi';
import 'dart:isolate';
import 'dart:typed_data';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/material.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_socks_library.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

class InMemoryThemePreferences implements ThemePreferencesRepository {
  InMemoryThemePreferences([
    ThemePreferences preferences = const ThemePreferences(
      themeMode: ThemeMode.system,
      palette: AppPalette.catppuccin,
      // Existing terminal widget tests exercise the shortcut bar UI; keep the
      // test fixture explicitly enabled while product defaults are OFF.
      terminalShowKeyboardBar: true,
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
  });

  final String addr;
  String? startReply;
  String updateReply;
  String setRewriteHostsReply;
  String? setExitReply;
  String? setExitRouteReply;
  String resetReply;
  final List<Map<String, String>> starts = <Map<String, String>>[];
  final List<String> resets = <String>[];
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
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String nodesJson,
  }) {
    starts.add({
      'relay': relay,
      'user': user,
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
  void stop(String addr) {
    stoppedAddrs.add(addr);
  }
}

class FakeTunnDialBackend implements TunnDialBackend {
  FakeTunnDialBackend(
    this.reply, {
    this.writeResult = 0,
    this.onWrite,
    this.onProbe,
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

  final String reply;
  int writeResult;
  final int Function(int id, Uint8List data)? onWrite;
  final void Function(int id)? onProbe;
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
  final starts = <Map<String, Object?>>[];
  final writes = <({int id, Uint8List data})>[];
  final stops = <int>[];
  final probes = <int>[];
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
  String start({
    required String relay,
    required String target,
    required String port,
    required String user,
    required String keyPem,
    required String relayHostKey,
    String room = '',
    required int dartPort,
    required Pointer<Void> dartApi,
  }) {
    starts.add({
      'relay': relay,
      'target': target,
      'port': port,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
      'room': room,
      'dartPort': dartPort,
      'dartApi': dartApi,
    });
    return reply;
  }

  @override
  int write(int id, Uint8List data) {
    writes.add((id: id, data: Uint8List.fromList(data)));
    if (onWrite != null) {
      return onWrite!(id, data);
    }
    return writeResult;
  }

  @override
  void stop(int id) => stops.add(id);

  @override
  void probe(int id) {
    probes.add(id);
    onProbe?.call(id);
  }

  @override
  String netcheck(String relay) {
    netchecks.add(relay);
    return netcheckReply;
  }

  @override
  String roomInfo({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) {
    roomInfos.add({
      'relay': relay,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
    });
    return roomInfoReply;
  }

  @override
  String ping({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) {
    pings.add({
      'relay': relay,
      'target': target,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
    });
    return pingReply;
  }

  @override
  String relayExec({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String cmd,
  }) {
    relayExecs.add({
      'relay': relay,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
      'cmd': cmd,
    });
    return relayExecReply;
  }

  @override
  String resetRelay() {
    resets.add(resets.length);
    onResetRelay?.call();
    return '{"ok":true}';
  }

  @override
  String roomWatchStart({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required int port,
    required Pointer<Void> dartApi,
  }) {
    roomWatchStarts.add({
      'relay': relay,
      'user': user,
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
    final handler = onPairStart;
    if (handler != null) {
      return handler(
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
    final handler = onOpenRoomAgentsBlob;
    if (handler != null) {
      return handler(
        blobJson: blobJson,
        roomId: roomId,
        hostKey: hostKey,
        recipientSeedB64: recipientSeedB64,
      );
    }
    return openRoomAgentsBlobReply;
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

/// In-memory [SSHSocket] double supporting traffic recording, simulated reads,
/// and optional stuck-close behavior.
class FakeSshSocket implements SSHSocket {
  FakeSshSocket() {
    _sink.stream.listen(written.add);
  }

  final _incoming = StreamController<Uint8List>.broadcast(sync: true);
  final _sink = StreamController<List<int>>.broadcast(sync: true);
  final _done = Completer<void>();
  final List<List<int>> written = <List<int>>[];

  bool closed = false;
  bool destroyed = false;
  bool completeClose = true;

  void receive(List<int> bytes) => _incoming.add(Uint8List.fromList(bytes));

  @override
  Stream<Uint8List> get stream => _incoming.stream;

  @override
  StreamSink<List<int>> get sink => _sink.sink;

  @override
  Future<void> get done => _done.future;

  @override
  Future<void> close() async {
    closed = true;
    if (!completeClose) {
      return Completer<void>().future;
    }
    if (!_done.isCompleted) {
      _done.complete();
    }
    await _incoming.close();
    await _sink.close();
  }

  @override
  void destroy() {
    destroyed = true;
    if (!_done.isCompleted) {
      _done.complete();
    }
  }
}

/// Recorded [TunnDialSocket] session created by [FakeTunnDial.sessions].
class FakeTunnDialSession {
  FakeTunnDialSession({
    required this.target,
    required this.socket,
    required this.routeNotifier,
    required this.receivePort,
  });

  final TunnDialTarget target;
  final TunnDialSocket socket;
  final ValueNotifier<TunnelRoute?> routeNotifier;
  final ReceivePort receivePort;
  bool stopped = false;
  bool closed = false;
}

/// Configurable [TunnDial] double.
///
/// By default returns [socket] (a [FakeSshSocket]), or throws [AppFailure]
/// when [fail] is `true`. Use [FakeTunnDial.withSessions] to vend real
/// [TunnDialSocket] instances backed by a [ValueNotifier] route handle.
class FakeTunnDial implements TunnDial {
  FakeTunnDial({this.fail = false})
    : _useSessions = false,
      onSessionConnect = null;

  FakeTunnDial.withSessions({this.onSessionConnect})
    : fail = false,
      _useSessions = true;

  final bool fail;
  final bool _useSessions;
  final void Function(FakeTunnDialSession session)? onSessionConnect;

  final List<TunnDialTarget> targets = <TunnDialTarget>[];
  TunnDialTarget? get lastTarget => targets.isEmpty ? null : targets.last;
  String? lastKeyPem;

  final FakeSshSocket socket = FakeSshSocket();
  final List<FakeTunnDialSession> sessions = <FakeTunnDialSession>[];

  @override
  Future<SSHSocket> connect(
    TunnDialTarget target, {
    required String keyPem,
    required Duration timeout,
  }) async {
    targets.add(target);
    lastKeyPem = keyPem;
    if (fail) {
      throw const AppFailure('no direct link');
    }
    if (_useSessions) {
      final receivePort = ReceivePort();
      final routeNotifier = ValueNotifier<TunnelRoute?>(null);
      late final FakeTunnDialSession record;
      final dialSocket = TunnDialSocket(
        receivePort: receivePort,
        write: (bytes) => bytes.length,
        stop: () => record.stopped = true,
        route: routeNotifier,
        onClose: () => record.closed = true,
      );
      record = FakeTunnDialSession(
        target: target,
        socket: dialSocket,
        routeNotifier: routeNotifier,
        receivePort: receivePort,
      );
      sessions.add(record);
      onSessionConnect?.call(record);
      return dialSocket;
    }
    return socket;
  }
}
