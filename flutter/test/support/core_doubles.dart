import 'dart:ffi';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_socks_library.dart';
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
    this.resetReply = '{"ok":true}',
  });

  final String addr;
  String? startReply;
  String resetReply;
  final List<Map<String, String>> starts = <Map<String, String>>[];
  final List<String> resets = <String>[];
  final List<String> stoppedAddrs = <String>[];
  final List<String> updatedNodes = <String>[];
  final List<String> rewriteHostUpdates = <String>[];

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
    return startReply ?? '{"addr":"$addr","user":"u","pass":"p"}';
  }

  @override
  String updateNodes(String addr, String nodesJson) {
    updatedNodes.add(nodesJson);
    return '{"ok":true}';
  }

  @override
  String setRewriteHosts(String addr, String originsJson) {
    rewriteHostUpdates.add(originsJson);
    return '{"ok":true}';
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
  final openRoomAgentsBlobCalls = <Map<String, String>>[];

  @override
  String start({
    required String relay,
    required String target,
    required String port,
    required String user,
    required String keyPem,
    required String relayHostKey,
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
