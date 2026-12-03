import 'dart:async';

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/theme_preferences_repository.dart';
import 'package:conduit/features/app_lock/domain/app_authenticator.dart';
import 'package:conduit/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:conduit/features/room/domain/room_client.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/domain/room_repository.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/sftp/domain/sftp_entry.dart';
import 'package:conduit/features/sftp/domain/sftp_repository.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/sftp/domain/upload_manifest.dart';
import 'package:conduit/features/terminal/domain/host_key_prompt.dart';
import 'package:conduit/features/terminal/domain/host_key_verifier.dart';
import 'package:conduit/features/terminal/domain/network_connectivity.dart';
import 'package:conduit/features/terminal/domain/roaming_terminal_session.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';

SftpEntry entry(SftpEntryKind kind) =>
    SftpEntry(name: 'x', path: '/x', kind: kind);

RoomTarget buildHost(String id, {String username = 'user'}) {
  return RoomTarget(
    id: id,
    name: 'Host $id',
    host: '192.168.1.1',
    port: 22,
    username: username,
    privateKey: 'test-key',
  );
}

HostKeyPromptRequest request(String host) {
  return HostKeyPromptRequest(
    host: host,
    port: 22,
    type: 'ssh-rsa',
    fingerprint: 'MD5:aa',
    kind: HostKeyPromptKind.firstTrust,
  );
}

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

class AlwaysAuthenticates implements AppAuthenticator {
  @override
  Future<AppAuthenticationResult> authenticate() async =>
      AppAuthenticationResult.success;

  @override
  Future<bool> canAuthenticate() async => true;
}

class UnavailableAuthenticator implements AppAuthenticator {
  @override
  Future<AppAuthenticationResult> authenticate() async =>
      AppAuthenticationResult.unavailable;

  @override
  Future<bool> canAuthenticate() async => false;
}

class ScriptedAuthenticator implements AppAuthenticator {
  ScriptedAuthenticator(this.result);

  final AppAuthenticationResult result;

  @override
  Future<AppAuthenticationResult> authenticate() async => result;

  @override
  Future<bool> canAuthenticate() async => true;
}

class ThrowingAuthenticator implements AppAuthenticator {
  const ThrowingAuthenticator({this.throwFromCanAuthenticate = false});

  final bool throwFromCanAuthenticate;

  @override
  Future<AppAuthenticationResult> authenticate() async {
    throw StateError('auth failed');
  }

  @override
  Future<bool> canAuthenticate() async {
    if (throwFromCanAuthenticate) {
      throw StateError('availability failed');
    }
    return true;
  }
}

class NoNetworkTerminalRepository implements SshTerminalRepository {
  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
  }) {
    throw StateError('This test does not open network connections.');
  }
}

class CompletingTerminalRepository implements SshTerminalRepository {
  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
  }) async {
    return FakeTerminalSession();
  }
}

class PendingTerminalRepository implements SshTerminalRepository {
  final Completer<SshTerminalSession> _completer =
      Completer<SshTerminalSession>();

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
  }) {
    return _completer.future;
  }

  void complete(SshTerminalSession session) {
    _completer.complete(session);
  }
}

class FakeTerminalSession implements SshTerminalSession {
  final Completer<void> _done = Completer<void>();
  bool alive = true;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => alive && !_done.isCompleted;

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Stream<List<int>> get stdout => const Stream.empty();

  @override
  Future<void> close() async {
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> send(List<int> data) async {}
}

class TrackableTerminalSession implements SshTerminalSession {
  TrackableTerminalSession({
    this.completeAfterSends,
    this.tunnelRoute,
    this.closeGate,
  });

  final int? completeAfterSends;
  final Completer<void> _done = Completer<void>();
  final List<List<int>> sent = <List<int>>[];
  int closeCount = 0;
  bool alive = true;

  /// When set, `close()` waits for it before completing, so a test can observe
  /// the controller while a teardown is still in flight.
  final Future<void>? closeGate;

  @override
  final ValueListenable<TunnelRoute?>? tunnelRoute;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => alive && !_done.isCompleted;

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Stream<List<int>> get stdout => const Stream.empty();

  @override
  Future<void> close() async {
    closeCount += 1;
    final gate = closeGate;
    if (gate != null) {
      await gate;
    }
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> send(List<int> data) async {
    sent.add(List<int>.of(data));
    if (completeAfterSends != null &&
        sent.length >= completeAfterSends! &&
        !_done.isCompleted) {
      _done.complete();
    }
  }
}

class ImmediateTerminalRepository implements SshTerminalRepository {
  ImmediateTerminalRepository(this._session);

  final SshTerminalSession _session;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
  }) async {
    return _session;
  }
}

/// A repository that hands out a session per connect and counts the calls, so
/// tests can observe silent reconnects.
class CountingTerminalRepository implements SshTerminalRepository {
  CountingTerminalRepository(this._sessionForCount);

  final SshTerminalSession Function(int connectCount) _sessionForCount;
  int connectCount = 0;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
  }) async {
    final session = _sessionForCount(connectCount);
    connectCount += 1;
    return session;
  }
}

class FakeRoamingTerminalSession
    implements SshTerminalSession, RoamingTerminalSession {
  final Completer<void> _done = Completer<void>();
  int rehomeCount = 0;
  bool alive = true;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => alive && !_done.isCompleted;

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Stream<List<int>> get stdout => const Stream.empty();

  @override
  Future<void> close() async {
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> send(List<int> data) async {}

  @override
  Future<void> rehome() async {
    rehomeCount += 1;
  }
}

class FakeNetworkConnectivity implements NetworkConnectivity {
  final StreamController<void> _controller = StreamController<void>.broadcast();

  void emit() => _controller.add(null);

  @override
  Stream<void> get onNetworkChanged => _controller.stream;
}

class StubPrompt implements HostKeyPrompt {
  StubPrompt({required this.decision});

  final HostKeyDecision decision;
  int calls = 0;

  @override
  Future<HostKeyDecision> request(HostKeyPromptRequest request) async {
    calls += 1;
    return decision;
  }
}

class CapturingPrompt implements HostKeyPrompt {
  CapturingPrompt({required this.decision});

  final HostKeyDecision decision;
  final List<HostKeyPromptRequest> requests = [];

  @override
  Future<HostKeyDecision> request(HostKeyPromptRequest request) async {
    requests.add(request);
    return decision;
  }
}

class NoopVerifier implements HostKeyVerifier {
  @override
  Future<List<HostKeyRecord>> loadTrustedKeys() async => const [];

  @override
  Future<void> saveTrustedKeys(List<HostKeyRecord> records) async {}

  @override
  Future<void> removeTrustedKey(String host, int port) async {}

  @override
  Future<bool> verify({
    required String host,
    required int port,
    required String type,
    required String fingerprint,
  }) async => false;
}

class InMemoryUploadManifest implements UploadManifestRepository {
  final Map<String, List<UploadManifestEntry>> entries = {};

  @override
  Future<List<UploadManifestEntry>> entriesFor(String hostId) async =>
      List.of(entries[hostId] ?? const []);

  @override
  Future<void> setEntries(
    String hostId,
    List<UploadManifestEntry> newEntries,
  ) async {
    if (newEntries.isEmpty) {
      entries.remove(hostId);
    } else {
      entries[hostId] = List.of(newEntries);
    }
  }
}

class NoNetworkSftpRepository implements SftpRepository {
  @override
  Future<SftpSession> connect(RoomTarget host) {
    throw StateError('This test does not open SFTP connections.');
  }
}

class FakeSftpRepository implements SftpRepository {
  FakeSftpRepository(this.session);

  final FakeSftpSession session;

  @override
  Future<SftpSession> connect(RoomTarget host) async => session;
}

class ThrowingSftpRepository implements SftpRepository {
  @override
  Future<SftpSession> connect(RoomTarget host) async => throw StateError('boom');
}

class FakeSftpSession implements SftpSession {
  FakeSftpSession({
    required this.home,
    required this.tree,
    this.writeError,
    this.failWriteAtIndex,
  });

  final String home;
  final Map<String, List<SftpEntry>> tree;
  final List<String> madeDirectories = [];
  final Map<String, List<int>> writtenFiles = {};
  final Map<String, int> listCalls = {};
  final List<String> deletedPaths = [];
  int closeCount = 0;

  /// When set, every write throws this error after draining nothing.
  final Object? writeError;

  /// When set, only the write with this zero-based index throws.
  final int? failWriteAtIndex;
  int _writeCount = 0;

  @override
  Future<List<SftpEntry>> list(String path) async {
    listCalls[path] = (listCalls[path] ?? 0) + 1;
    final entries = tree[path];
    if (entries == null) {
      throw StateError('No such directory: $path');
    }
    return List.of(entries);
  }

  @override
  Future<String> resolve(String path) async => path == '.' ? home : path;

  @override
  Future<Uint8List> read(
    String path, {
    void Function(int bytesRead, int? total)? onProgress,
  }) async {
    final bytes = Uint8List.fromList([1, 2, 3]);
    onProgress?.call(bytes.length, bytes.length);
    return bytes;
  }

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) async {
    final index = _writeCount;
    _writeCount += 1;
    final error = writeError;
    if (error != null || index == failWriteAtIndex) {
      throw error ?? StateError('write $index failed');
    }
    final bytes = <int>[];
    await for (final chunk in data) {
      bytes.addAll(chunk);
      onProgress?.call(bytes.length);
    }
    writtenFiles[path] = bytes;
  }

  @override
  Future<void> makeDirectory(String path) async {
    madeDirectories.add(path);
    tree.putIfAbsent(path, () => <SftpEntry>[]);
  }

  @override
  Future<void> rename(String from, String to) async {}

  @override
  Future<void> delete(SftpEntry entry) async {
    deletedPaths.add(entry.path);
  }

  @override
  Future<void> close() async {
    closeCount += 1;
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

/// An in-memory [RoomRepository] for room tests. [paired] mirrors the
/// tri-state persisted flag: null (unset), true (paired) or false (explicitly
/// disconnected).
class InMemoryRoomRepository implements RoomRepository {
  InMemoryRoomRepository({
    this.identity,
    this.relay = const RelayConfig(),
    this.paired,
    this.cachedRoom,
  });

  RoomIdentity? identity;
  RelayConfig relay;
  bool? paired;
  int createCount = 0;

  @override
  Future<RoomIdentity?> loadIdentity() async => identity;

  @override
  Future<RoomIdentity> createIdentity() async {
    createCount += 1;
    final generated = const Dartssh2SshKeyService().generateEd25519(
      comment: defaultTargetPlatform == TargetPlatform.iOS
          ? 'tunn-ios'
          : 'tunn-macos',
    );
    return identity = RoomIdentity(
      privateKeyPem: generated.privateKeyPem,
      publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
      fingerprintSha256: generated.details.fingerprintSha256,
      comment: generated.details.comment,
    );
  }

  @override
  Future<void> clearIdentity() async {
    identity = null;
    paired = false;
    cachedRoom = null;
  }

  @override
  Future<RelayConfig> loadRelay() async => relay;

  @override
  Future<void> saveRelay(RelayConfig config) async => relay = config;

  @override
  Future<bool?> loadPaired() async => paired;

  @override
  Future<void> savePaired(bool isPaired) async => paired = isPaired;

  RoomInfo? cachedRoom;
  int saveCachedRoomCount = 0;

  @override
  Future<RoomInfo?> loadCachedRoom() async => cachedRoom;

  @override
  Future<void> saveCachedRoom(RoomInfo? room) async {
    saveCachedRoomCount += 1;
    cachedRoom = room;
  }
}

/// A [RoomClient] that returns a canned room (or throws it).
class FakeRoomClient implements RoomClient {
  FakeRoomClient({this.info, this.error});

  RoomInfo? info;
  Object? error;
  int fetchCount = 0;
  RelayConfig? lastRelay;

  /// When set, every fetch waits on it before answering, so a test can observe
  /// the controller while the relay round-trip is still in flight.
  Completer<void>? gate;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async {
    fetchCount += 1;
    lastRelay = relay;
    final pending = gate;
    if (pending != null) {
      await pending.future;
    }
    final failure = error;
    if (failure != null) {
      throw failure;
    }
    return info ??
        const RoomInfo(room: 'r', self: 'me', manage: false, nodes: []);
  }
}

