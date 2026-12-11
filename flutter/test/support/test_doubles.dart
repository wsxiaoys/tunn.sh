import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/native/tunn_socks_library.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/app_lock/domain/app_authenticator.dart';
import 'package:tunn_app/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_repository.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/network_connectivity.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/roaming_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

SftpEntry entry(SftpEntryKind kind) =>
    SftpEntry(name: 'x', path: '/x', kind: kind);

RoomTarget buildHost(
  String id, {
  String username = 'user',
  String platform = '',
}) {
  return RoomTarget(
    id: id,
    name: 'Host $id',
    host: '192.168.1.1',
    port: 22,
    username: username,
    privateKey: 'test-key',
    platform: platform,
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
    String? initialTabId,
    bool keepSize = false,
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
    String? initialTabId,
    bool keepSize = false,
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
    String? initialTabId,
    bool keepSize = false,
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
    String? initialTabId,
    bool keepSize = false,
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
    String? initialTabId,
    bool keepSize = false,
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
    Map<String, List<SftpEntry>>? tree,
    this.files = const {},
    this.onStat,
    this.onReadToFile,
    this.writeError,
    this.failWriteAtIndex,
    this.listGate,
    this.hangRead = false,
    this.hangWrite = false,
    this.hangWriteProgressFraction,
    this.listMissingAsEmpty = false,
    this.addCreatedDirsToParent = false,
  }) : tree = tree == null
           ? <String, List<SftpEntry>>{}
           : addCreatedDirsToParent
           ? {for (final e in tree.entries) e.key: List.of(e.value)}
           : tree;

  final String home;
  final Map<String, List<SftpEntry>> tree;
  final Map<String, Uint8List> files;
  final Future<SftpEntry?> Function(String path)? onStat;
  final Future<int> Function(
    String path,
    String localPath, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
    bool Function()? isCancelled,
  })?
  onReadToFile;
  final Completer<List<SftpEntry>>? listGate;
  final bool hangRead;
  final bool hangWrite;
  final double? hangWriteProgressFraction;
  final bool listMissingAsEmpty;
  final bool addCreatedDirsToParent;
  final List<String> madeDirectories = [];
  final Map<String, List<int>> writtenFiles = {};
  final Map<String, int> listCalls = {};
  final List<String> statCalls = [];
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
    final gate = listGate;
    if (gate != null && !gate.isCompleted) {
      return gate.future;
    }
    final entries = tree[path];
    if (entries == null) {
      if (listMissingAsEmpty) {
        return const <SftpEntry>[];
      }
      throw StateError('No such directory: $path');
    }
    return List.of(entries);
  }

  @override
  Future<SftpEntry?> stat(String path) async {
    statCalls.add(path);
    final custom = onStat;
    if (custom != null) {
      return custom(path);
    }
    if (tree.containsKey(path)) {
      return SftpEntry(
        name: baseName(path),
        path: path,
        kind: SftpEntryKind.directory,
      );
    }
    for (final entries in tree.values) {
      for (final entry in entries) {
        if (entry.path == path) {
          return entry;
        }
      }
    }
    final bytes = files[path];
    if (bytes != null) {
      return SftpEntry(
        name: baseName(path),
        path: path,
        kind: SftpEntryKind.file,
        size: bytes.length,
      );
    }
    return null;
  }

  @override
  Future<String> resolve(String path) async => path == '.' ? home : path;

  @override
  Future<Uint8List> read(
    String path, {
    void Function(int bytesRead, int? total)? onProgress,
  }) async {
    if (hangRead) {
      return Completer<Uint8List>().future;
    }
    final bytes = files[path] ?? Uint8List.fromList([1, 2, 3]);
    onProgress?.call(bytes.length, bytes.length);
    return bytes;
  }

  @override
  Future<int> readToFile(
    String path,
    String localPath, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
    bool Function()? isCancelled,
  }) async {
    final custom = onReadToFile;
    if (custom != null) {
      return custom(
        path,
        localPath,
        maxBytes: maxBytes,
        onProgress: onProgress,
        isCancelled: isCancelled,
      );
    }
    if (hangRead) {
      return Completer<int>().future;
    }
    if (isCancelled?.call() == true) {
      throw const SftpDownloadCancelledException();
    }
    final bytes = files[path] ?? Uint8List.fromList([1, 2, 3]);
    if (maxBytes != null && bytes.length > maxBytes) {
      throw SftpFileTooLargeException(
        bytesRead: bytes.length,
        maxBytes: maxBytes,
      );
    }
    final localFile = File(localPath);
    localFile.parent.createSync(recursive: true);
    localFile.writeAsBytesSync(bytes, flush: true);
    onProgress?.call(bytes.length, bytes.length);
    return bytes.length;
  }

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) async {
    if (hangWrite) {
      if (hangWriteProgressFraction != null) {
        onProgress?.call((length * hangWriteProgressFraction!).round());
      }
      return Completer<void>().future;
    }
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
    if (addCreatedDirsToParent) {
      final parent = parentPath(path);
      final name = baseName(path);
      tree
          .putIfAbsent(parent, () => <SftpEntry>[])
          .add(SftpEntry(name: name, path: path, kind: SftpEntryKind.directory));
    }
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
  FakeRoomClient({this.info, this.error, this.onFetch});

  RoomInfo? info;
  Object? error;
  void Function()? onFetch;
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
    onFetch?.call();
    final pending = gate;
    if (pending != null) {
      await pending.future;
    }
    final failure = error;
    if (failure != null) {
      throw failure;
    }
    return info ??
        const RoomInfo(room: 'r', self: 'me', nodes: []);
  }
}

/// Reusable fake [SshTerminalSession] + [SshSessionAux] +
/// [InitialTabAwareSession] supporting gated/held tab actions, stdout emission,
/// exec scripting, SFTP delegation, and connection drops.
class ControllableAuxSession
    implements SshTerminalSession, SshSessionAux, InitialTabAwareSession {
  ControllableAuxSession({
    this.state,
    this.route,
    this.initialTabAccepted = false,
    this.holdTabActions = false,
    this.refuseTabActions = false,
    this.failFetchState = false,
    this.fetchStateGate,
    this.selectGate,
    this.closeGate,
    this.sftpSession,
    this.hangSftp = false,
    this.updateStateOnSelect = true,
    this.cwdForSelectedTab,
    this.defaultExecOutput = const ExecOutput(
      exitCode: 0,
      stdout: '',
      stderr: '',
    ),
  });

  TermState? state;
  final ValueListenable<TunnelRoute?>? route;
  @override
  final bool initialTabAccepted;
  bool holdTabActions;
  bool refuseTabActions;
  bool failFetchState;
  Completer<void>? fetchStateGate;
  Completer<void>? selectGate;
  Completer<void>? closeGate;
  final SftpSession? sftpSession;
  bool hangSftp;
  final bool updateStateOnSelect;
  final String? Function(String tabId)? cwdForSelectedTab;
  final ExecOutput defaultExecOutput;

  final List<String> selectedTabs = <String>[];
  final List<Completer<TermState?>> pendingTabActions = <Completer<TermState?>>[];
  final List<List<int>> sent = <List<int>>[];
  final Map<String, ExecOutput> execResults = <String, ExecOutput>{};
  final List<String> commands = <String>[];
  int fetchStateCalls = 0;
  int closeCount = 0;
  bool alive = true;

  final _stdout = StreamController<Uint8List>.broadcast();
  final _stderr = StreamController<Uint8List>.broadcast();
  final _done = Completer<void>();

  void emitStdout(String text) {
    if (!_stdout.isClosed) {
      _stdout.add(Uint8List.fromList(utf8.encode(text)));
    }
  }

  void triggerDrop() {
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  void releaseNextTabAction({TermState? overrideState, bool refuse = false}) {
    final completer = pendingTabActions.removeAt(0);
    if (refuse) {
      completer.complete(null);
      return;
    }
    if (overrideState != null) {
      state = overrideState;
    }
    completer.complete(state);
  }

  @override
  Stream<Uint8List> get stdout => _stdout.stream;

  @override
  Stream<Uint8List> get stderr => _stderr.stream;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => alive && !_done.isCompleted;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => route;

  @override
  Future<void> send(List<int> data) async {
    sent.add(List<int>.of(data));
  }

  @override
  void resize(int columns, int rows, [int pixelWidth = 0, int pixelHeight = 0]) {}

  @override
  Future<void> close() async {
    closeCount += 1;
    alive = false;
    final gate = closeGate;
    if (gate != null) {
      await gate.future;
    }
    if (!_done.isCompleted) {
      _done.complete();
    }
    if (!_stdout.isClosed) {
      await _stdout.close();
    }
    if (!_stderr.isClosed) {
      await _stderr.close();
    }
  }

  @override
  Future<TermState?> fetchState() async {
    fetchStateCalls += 1;
    final gate = fetchStateGate;
    if (gate != null) {
      await gate.future;
    }
    return failFetchState ? null : state;
  }

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async {
    if (action == TerminalTabAction.select && id != null) {
      selectedTabs.add(id);
    }
    if (holdTabActions) {
      final completer = Completer<TermState?>();
      pendingTabActions.add(completer);
      return completer.future;
    }
    if (action == TerminalTabAction.select && id != null) {
      final gate = selectGate;
      if (gate != null && !gate.isCompleted) {
        await gate.future;
      }
    }
    if (refuseTabActions) {
      return null;
    }
    final current = state;
    if (updateStateOnSelect &&
        action == TerminalTabAction.select &&
        id != null &&
        current != null) {
      state = TermState(
        cwd: cwdForSelectedTab?.call(id) ?? current.cwd,
        muxer: current.muxer,
        tabs: [
          for (final tab in current.tabs) tab.copyWith(active: tab.id == id),
        ],
      );
    }
    return state;
  }

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  Future<void> releaseSize() async {}

  @override
  void resetCtrlBackoff() {}

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async {
    commands.add(command);
    return execResults[command] ?? defaultExecOutput;
  }

  @override
  Future<SftpSession> openSftp() {
    if (hangSftp) {
      return Completer<SftpSession>().future;
    }
    if (sftpSession != null) {
      return Future.value(sftpSession!);
    }
    return Future.error(UnsupportedError('no sftp in test'));
  }
}

class FakeWatchHandle implements RoomWatchHandle {
  final StreamController<String> controller = StreamController<String>();
  int stopCount = 0;

  @override
  Stream<String> get lines => controller.stream;

  @override
  void stop() {
    stopCount += 1;
    if (!controller.isClosed) {
      unawaited(controller.close());
    }
  }
}

class FakeRoomWatchSource implements RoomWatchSource {
  FakeRoomWatchSource({this.onStart});

  final void Function()? onStart;
  final List<FakeWatchHandle> handles = <FakeWatchHandle>[];

  @override
  RoomWatchHandle start({
    required RelayConfig relay,
    required RoomIdentity identity,
    String relayHostKey = '',
  }) {
    onStart?.call();
    final handle = FakeWatchHandle();
    handles.add(handle);
    return handle;
  }
}

class FakeSocksBackend implements TunnSocksBackend {
  FakeSocksBackend({this.addr = '127.0.0.1:54321'});

  final String addr;
  final List<String> resets = <String>[];
  final List<String> stoppedAddrs = <String>[];
  final List<String> updatedNodes = <String>[];

  @override
  String start({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String nodesJson,
  }) => '{"addr":"$addr","user":"u","pass":"p"}';

  @override
  String updateNodes(String addr, String nodesJson) {
    updatedNodes.add(nodesJson);
    return '{"ok":true}';
  }

  @override
  String reset(String addr) {
    resets.add(addr);
    return '{"ok":true}';
  }

  @override
  void stop(String addr) {
    stoppedAddrs.add(addr);
  }
}

