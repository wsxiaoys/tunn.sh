import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:pinenacl/ed25519.dart' as ed;
import 'package:pinenacl/x25519.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/room/data/native_room_watch.dart';
import 'package:tunn_app/features/room/domain/room_agents_codec.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/test_doubles.dart';

String _sealedWatchLine({
  required String roomId,
  required String self,
  required String nodeName,
  required RoomIdentity recipient,
  required List<Map<String, Object?>> agents,
}) {
  final hostSigning = ed.SigningKey.fromSeed(
    Uint8List.fromList(List<int>.generate(32, (i) => i)),
  );
  final hostPub = Uint8List.fromList(hostSigning.verifyKey.asTypedList);
  final keyTypeBytes = ascii.encode('ssh-ed25519');
  final wire = Uint8List(4 + keyTypeBytes.length + 4 + hostPub.length);
  final view = ByteData.sublistView(wire);
  view.setUint32(0, keyTypeBytes.length);
  wire.setRange(4, 4 + keyTypeBytes.length, keyTypeBytes);
  view.setUint32(4 + keyTypeBytes.length, hostPub.length);
  wire.setRange(4 + keyTypeBytes.length + 4, wire.length, hostPub);
  final hostKeyLine = 'ssh-ed25519 ${base64Encode(wire)}';

  final recipientSeed = identitySeed32(recipient)!;
  final recipientX = PrivateKey.fromSeed(recipientSeed);
  final dek = Uint8List.fromList(List<int>.generate(32, (i) => i + 1));
  final sealedDek = SealedBox(recipientX.publicKey).encrypt(dek);
  final plaintext = jsonEncode({'agents': agents});
  final ct = base64Encode(
    SecretBox(
      dek,
    ).encrypt(Uint8List.fromList(utf8.encode(plaintext))).asTypedList,
  );
  final sig = base64Encode(
    hostSigning
        .sign(Uint8List.fromList(utf8.encode('$roomId:$ct')))
        .signature
        .asTypedList,
  );
  return jsonEncode({
    'room': roomId,
    'self': self,
    'nodes': [
      {
        'name': nodeName,
        'online': true,
        'host_key': hostKeyLine,
        'blob': {
          'ct': ct,
          'sig': sig,
          'keys': {recipient.fingerprintSha256: base64Encode(sealedDek)},
        },
      },
    ],
  });
}

class _FakeWatchHandle implements RoomWatchHandle {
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

class _FakeRoomWatchSource implements RoomWatchSource {
  final List<_FakeWatchHandle> handles = [];
  final List<String> startedRelayHostKeys = [];

  _FakeWatchHandle get latest => handles.last;

  @override
  RoomWatchHandle start({
    required RelayConfig relay,
    required RoomIdentity identity,
    String relayHostKey = '',
  }) {
    final handle = _FakeWatchHandle();
    handles.add(handle);
    startedRelayHostKeys.add(relayHostKey);
    return handle;
  }
}

class _AuxTerminalSession extends FakeTerminalSession implements SshSessionAux {
  _AuxTerminalSession(this.state, {this.fetchGate});

  TermState state;
  final Completer<void>? fetchGate;
  final List<String> selectedTabs = [];

  @override
  Future<TermState?> fetchState() async {
    final gate = fetchGate;
    if (gate != null && !gate.isCompleted) {
      await gate.future;
    }
    return state;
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
      state = TermState(
        muxer: state.muxer,
        tabs: [
          for (final tab in state.tabs) tab.copyWith(active: tab.id == id),
        ],
      );
      return state;
    }
    return state;
  }

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(exitCode: 0, stdout: '', stderr: '');

  @override
  Future<SftpSession> openSftp() async => throw UnimplementedError();

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  void resetCtrlBackoff() {}
}

class _SingleSessionRepo implements SshTerminalRepository {
  _SingleSessionRepo(this.session);

  final SshTerminalSession session;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
  }) async => session;
}

class _WatchOnlyBackend implements TunnDialBackend {
  _WatchOnlyBackend(this.watchStartReply);

  final String watchStartReply;
  final List<String> stops = [];
  int startCalls = 0;

  @override
  String roomWatchStart({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required int port,
    required Pointer<Void> dartApi,
  }) {
    startCalls += 1;
    return watchStartReply;
  }

  @override
  void roomWatchStop(String id) {
    stops.add(id);
  }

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
  }) => throw UnimplementedError();

  @override
  int write(String id, Uint8List data) => throw UnimplementedError();

  @override
  void stop(String id) => throw UnimplementedError();

  @override
  void probe(String id) => throw UnimplementedError();

  @override
  String netcheck(String relay) => throw UnimplementedError();

  @override
  String roomInfo({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) => throw UnimplementedError();

  @override
  String relayExec({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String cmd,
  }) => throw UnimplementedError();

  @override
  String ping({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) => throw UnimplementedError();

  @override
  String resetRelay() => '{"ok":true}';
}

void main() {
  Future<AppLockController> unlockedLock() async {
    final lock = AppLockController(AlwaysAuthenticates());
    await lock.unlock();
    return lock;
  }

  Future<void> settle(WidgetTester tester) async {
    for (var i = 0; i < 10; i++) {
      await tester.pump(const Duration(milliseconds: 20));
    }
  }

  Future<void> openRoomTab(WidgetTester tester) async {
    await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
    await settle(tester);
  }

  testWidgets(
    'watcher stream error and end leave the room list intact (never RoomStatus.error)',
    (tester) async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'laptop', online: true)],
        ),
      );
      final controller = RoomController(repository, client);
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);
      final watchSource = _FakeRoomWatchSource();
      final lockController = await unlockedLock();

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: controller,
            terminalRepository: NoNetworkTerminalRepository(),
            workspaceController: workspace,
            themeController: ThemeController(InMemoryThemePreferences()),
            lockController: lockController,
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
            roomWatch: watchSource,
          ),
        ),
      );
      await settle(tester);
      await openRoomTab(tester);

      expect(controller.status, RoomStatus.ready);
      expect(watchSource.handles, hasLength(1));

      // Stream a valid watch update with a sealed agent blob.
      watchSource.latest.controller.add(
        _sealedWatchLine(
          roomId: 'ab12',
          self: 'meng',
          nodeName: 'laptop',
          recipient: controller.identity!,
          agents: const [
            {'tab': 'p1', 'title': 'claude-build', 'state': 'working'},
          ],
        ),
      );
      await settle(tester);
      expect(find.text('claude-build'), findsOneWidget);

      // Stream an {"error":...} line, a stream error, and close the stream.
      watchSource.latest.controller.add('{"error":"unexpected EOF"}');
      watchSource.latest.controller.addError(StateError('stream broke'));
      await watchSource.latest.controller.close();
      await settle(tester);

      // Room list stays intact and never enters RoomStatus.error.
      expect(controller.status, RoomStatus.ready);
      expect(controller.errorMessage, isNull);
      expect(controller.room!.nodes.single.name, 'laptop');
      expect(
        find.byKey(const ValueKey('room-agent-row:laptop:p1')),
        findsOneWidget,
      );
      expect(find.text('claude-build'), findsOneWidget);
    },
  );

  testWidgets(
    'watch stays alive across pushed foreground pages, stops on background or disconnect, and restarts on resume',
    (tester) async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'laptop', online: true)],
        ),
      );
      final controller = RoomController(repository, client);
      final repo = CompletingTerminalRepository();
      final workspace = TerminalWorkspaceController(repo);
      addTearDown(workspace.dispose);
      final watchSource = _FakeRoomWatchSource();
      final lockController = await unlockedLock();

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: controller,
            terminalRepository: repo,
            workspaceController: workspace,
            themeController: ThemeController(InMemoryThemePreferences()),
            lockController: lockController,
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
            roomWatch: watchSource,
          ),
        ),
      );
      await settle(tester);

      expect(watchSource.handles, hasLength(1));
      final first = watchSource.handles.first;
      expect(first.stopCount, 0);

      // Backgrounding stops the watch.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();
      expect(first.stopCount, 1);

      // Foregrounding restarts the watch.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await tester.pump();
      expect(watchSource.handles, hasLength(2));
      final second = watchSource.handles[1];
      expect(second.stopCount, 0);

      // Pushing TerminalPage keeps the watch alive so in-app alerts stay live.
      await openRoomTab(tester);
      await tester.tap(find.text('laptop'));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(second.stopCount, 0);
      expect(watchSource.handles, hasLength(2));

      // Popping back to the Room page reuses the same live watch handle.
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(find.byType(TerminalPage), findsNothing);
      expect(watchSource.handles, hasLength(2));
      expect(second.stopCount, 0);

      // Locking stops the watch; unlocking restarts it.
      lockController.lock();
      await tester.pump();
      expect(second.stopCount, 1);

      await lockController.unlock();
      await tester.pump();
      expect(watchSource.handles, hasLength(3));
      final third = watchSource.handles[2];
      expect(third.stopCount, 0);

      // Disconnecting stops the watch.
      await controller.disconnect();
      await tester.pump();
      expect(third.stopCount, 1);
    },
  );

  testWidgets(
    'terminal {"error":...} on NativeRoomWatch tears down handle so refresh restarts watch',
    (tester) async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'laptop', online: true)],
        ),
      );
      final controller = RoomController(repository, client);
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final backend = _WatchOnlyBackend('{"id":"w1"}');
      final ports = <ReceivePort>[];
      final nativeWatch = NativeRoomWatch(
        backend,
        createReceivePort: () {
          final port = ReceivePort();
          ports.add(port);
          return port;
        },
      );
      final lockController = await unlockedLock();

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: controller,
            terminalRepository: NoNetworkTerminalRepository(),
            workspaceController: workspace,
            themeController: ThemeController(InMemoryThemePreferences()),
            lockController: lockController,
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
            roomWatch: nativeWatch,
          ),
        ),
      );
      await settle(tester);
      await openRoomTab(tester);

      expect(backend.startCalls, 1);
      expect(ports, hasLength(1));

      // Deliver a valid snapshot, then a terminal {"error":...} line on the
      // real ReceivePort (matching cmd/libtunn/roomapi.go's stream-end path).
      // ReceivePort delivers on the real event loop, so flush via runAsync.
      ports.first.sendPort.send(
        _sealedWatchLine(
          roomId: 'ab12',
          self: 'meng',
          nodeName: 'laptop',
          recipient: controller.identity!,
          agents: const [
            {'tab': 'p1', 'title': 'claude-fix', 'state': 'working'},
          ],
        ),
      );
      await tester.runAsync(
        () => Future<void>.delayed(const Duration(milliseconds: 20)),
      );
      await tester.pump();
      await tester.pump();
      expect(find.text('claude-fix'), findsOneWidget);

      ports.first.sendPort.send('{"error":"unexpected EOF"}');
      await tester.runAsync(
        () => Future<void>.delayed(const Duration(milliseconds: 20)),
      );
      await tester.pump();
      await tester.pump();

      // Room stays ready and intact.
      expect(controller.status, RoomStatus.ready);
      expect(controller.errorMessage, isNull);
      expect(find.text('claude-fix'), findsOneWidget);

      // Because the terminal error tore down the dead handle, a manual refresh
      // restarts a fresh watch instead of early-returning on a dead handle.
      await controller.refresh();
      await tester.pump();
      expect(backend.startCalls, 2);
      expect(ports, hasLength(2));
    },
  );

  testWidgets(
    'tapping an agent row in AppShell opens Terminal view and selects initialTabId',
    (tester) async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [
            RoomNode(
              name: 'laptop',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'pane-2',
                  title: 'fix-bug',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.permission,
                  ),
                ),
              ],
            ),
          ],
        ),
      );
      final controller = RoomController(repository, client);
      final fakeSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-1', title: 'main', active: true),
            TerminalTab(
              id: 'pane-2',
              title: 'fix-bug',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
              ),
            ),
          ],
        ),
      );
      final repo = _SingleSessionRepo(fakeSession);
      final workspace = TerminalWorkspaceController(repo);
      addTearDown(workspace.dispose);
      final watchSource = _FakeRoomWatchSource();
      final lockController = await unlockedLock();

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: controller,
            terminalRepository: repo,
            workspaceController: workspace,
            themeController: ThemeController(InMemoryThemePreferences()),
            lockController: lockController,
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
            roomWatch: watchSource,
          ),
        ),
      );
      await settle(tester);
      await openRoomTab(tester);

      expect(watchSource.handles, hasLength(1));

      await tester.tap(
        find.byKey(const ValueKey('room-agent-row:laptop:pane-2')),
      );
      await settle(tester);

      // Watch stays alive while TerminalPage is pushed so in-app alerts work.
      expect(watchSource.handles.first.stopCount, 0);

      // Session selected pane-2.
      expect(workspace.activeSession, isNotNull);
      expect(fakeSession.selectedTabs, contains('pane-2'));
    },
  );

  testWidgets(
    'tapping a blocked agent row shows the blocked keypad before TermState arrives',
    (tester) async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [
            RoomNode(
              name: 'laptop',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'pane-2',
                  title: 'fix-bug',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.permission,
                  ),
                ),
              ],
            ),
          ],
        ),
      );
      final controller = RoomController(repository, client);
      final fetchGate = Completer<void>();
      final fakeSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-1', title: 'main', active: true),
            TerminalTab(
              id: 'pane-2',
              title: 'fix-bug',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
              ),
            ),
          ],
        ),
        fetchGate: fetchGate,
      );
      final repo = _SingleSessionRepo(fakeSession);
      final workspace = TerminalWorkspaceController(repo);
      addTearDown(workspace.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: controller,
            terminalRepository: repo,
            workspaceController: workspace,
            themeController: ThemeController(InMemoryThemePreferences()),
            lockController: AppLockController(AlwaysAuthenticates()),
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
          ),
        ),
      );
      await settle(tester);
      await openRoomTab(tester);

      await tester.tap(
        find.byKey(const ValueKey('room-agent-row:laptop:pane-2')),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));

      // Before TermState arrives, the 12345 blocked keypad is already up —
      // never flashing the standard/compose bar first.
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      expect(find.byKey(keyboardBarToggleKey), findsNothing);

      // Once TermState arrives and selectTab completes, the keypad stays up.
      fetchGate.complete();
      await settle(tester);

      expect(fakeSession.selectedTabs, contains('pane-2'));
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
    },
  );

  testWidgets(
    'blocked keypad clears if live TermState reports the tapped tab unblocked',
    (tester) async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [
            RoomNode(
              name: 'laptop',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'pane-2',
                  title: 'fix-bug',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.permission,
                  ),
                ),
              ],
            ),
          ],
        ),
      );
      final controller = RoomController(repository, client);
      final fetchGate = Completer<void>();
      final fakeSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-1', title: 'main', active: true),
            TerminalTab(
              id: 'pane-2',
              title: 'fix-bug',
              status: AgentStatus(state: AgentState.working),
            ),
          ],
        ),
        fetchGate: fetchGate,
      );
      final repo = _SingleSessionRepo(fakeSession);
      final workspace = TerminalWorkspaceController(repo);
      addTearDown(workspace.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: controller,
            terminalRepository: repo,
            workspaceController: workspace,
            themeController: ThemeController(InMemoryThemePreferences()),
            lockController: AppLockController(AlwaysAuthenticates()),
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
          ),
        ),
      );
      await settle(tester);
      await openRoomTab(tester);

      await tester.tap(
        find.byKey(const ValueKey('room-agent-row:laptop:pane-2')),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));

      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

      fetchGate.complete();
      await settle(tester);

      expect(fakeSession.selectedTabs, contains('pane-2'));
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
      expect(find.byKey(keyboardBarToggleKey), findsOneWidget);
    },
  );

  testWidgets(
    'tapping an agent on an existing session reuses the session and selects the tab',
    (tester) async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [
            RoomNode(
              name: 'laptop',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'pane-2',
                  title: 'fix-bug',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.permission,
                  ),
                ),
              ],
            ),
          ],
        ),
      );
      final controller = RoomController(repository, client);
      final fakeSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'pane-1', title: 'main', active: true),
            TerminalTab(
              id: 'pane-2',
              title: 'fix-bug',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
              ),
            ),
          ],
        ),
      );
      final repo = _SingleSessionRepo(fakeSession);
      final workspace = TerminalWorkspaceController(repo);
      addTearDown(workspace.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: controller,
            terminalRepository: repo,
            workspaceController: workspace,
            themeController: ThemeController(InMemoryThemePreferences()),
            lockController: AppLockController(AlwaysAuthenticates()),
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
            roomWatch: _FakeRoomWatchSource(),
          ),
        ),
      );
      await settle(tester);
      await openRoomTab(tester);

      // Open the node normally first.
      await tester.tap(find.byKey(const ValueKey('node-status-dot')));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      final existingSession = workspace.activeSession!;

      // Return to the Room page while keeping the session alive.
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(find.byType(TerminalPage), findsNothing);

      // Tap the agent row: reuses the existing session and selects pane-2.
      await tester.tap(
        find.byKey(const ValueKey('room-agent-row:laptop:pane-2')),
      );
      await settle(tester);

      expect(find.byType(TerminalPage), findsOneWidget);
      expect(identical(workspace.activeSession, existingSession), isTrue);
      expect(fakeSession.selectedTabs, ['pane-2']);
    },
  );

  testWidgets(
    'popping TerminalPage before target tab appears cancels pending tab-jump listener and timer',
    (tester) async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [
            RoomNode(
              name: 'laptop',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'pane-2',
                  title: 'fix-bug',
                  status: AgentStatus(state: AgentState.working),
                ),
              ],
            ),
          ],
        ),
      );
      final controller = RoomController(repository, client);
      final fakeSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'pane-1', title: 'main', active: true)],
        ),
      );
      final repo = _SingleSessionRepo(fakeSession);
      final workspace = TerminalWorkspaceController(repo);
      addTearDown(workspace.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: controller,
            terminalRepository: repo,
            workspaceController: workspace,
            themeController: ThemeController(InMemoryThemePreferences()),
            lockController: AppLockController(AlwaysAuthenticates()),
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
            roomWatch: _FakeRoomWatchSource(),
          ),
        ),
      );
      await settle(tester);
      await openRoomTab(tester);

      // Tap agent row while pane-2 is not yet reported by the session.
      await tester.tap(
        find.byKey(const ValueKey('room-agent-row:laptop:pane-2')),
      );
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      final session = workspace.activeSession!;
      expect(session.tabs.any((tab) => tab.id == 'pane-2'), isFalse);
      expect(fakeSession.selectedTabs, isEmpty);

      // Pop TerminalPage before pane-2 arrives.
      Navigator.of(tester.element(find.byType(TerminalPage))).pop();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(find.byType(TerminalPage), findsNothing);

      // Deliver pane-2 on a subsequent state poll: the detached listener must
      // not select it.
      fakeSession.state = const TermState(
        muxer: 'herdr',
        tabs: [
          TerminalTab(id: 'pane-1', title: 'main', active: true),
          TerminalTab(id: 'pane-2', title: 'fix-bug'),
        ],
      );
      await tester.pump(const Duration(seconds: 4));
      expect(session.tabs.any((tab) => tab.id == 'pane-2'), isTrue);
      expect(fakeSession.selectedTabs, isEmpty);

      // Unmount AppShell and verify no pending jump timer leaks.
      await tester.pumpWidget(const SizedBox.shrink());
    },
  );

  testWidgets(
    'pending tab-jump listener expires after 15s when tab never appears',
    (tester) async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [
            RoomNode(
              name: 'laptop',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'pane-2',
                  title: 'fix-bug',
                  status: AgentStatus(state: AgentState.working),
                ),
              ],
            ),
          ],
        ),
      );
      final controller = RoomController(repository, client);
      final fakeSession = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'pane-1', title: 'main', active: true)],
        ),
      );
      final repo = _SingleSessionRepo(fakeSession);
      final workspace = TerminalWorkspaceController(repo);
      addTearDown(workspace.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: controller,
            terminalRepository: repo,
            workspaceController: workspace,
            themeController: ThemeController(InMemoryThemePreferences()),
            lockController: AppLockController(AlwaysAuthenticates()),
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
            roomWatch: _FakeRoomWatchSource(),
          ),
        ),
      );
      await settle(tester);
      await openRoomTab(tester);

      await tester.tap(
        find.byKey(const ValueKey('room-agent-row:laptop:pane-2')),
      );
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      final session = workspace.activeSession!;
      expect(fakeSession.selectedTabs, isEmpty);

      // Let the 15s bounded jump window expire without pane-2 appearing.
      await tester.pump(const Duration(seconds: 16));
      expect(fakeSession.selectedTabs, isEmpty);

      // Even if pane-2 arrives later, the expired listener is gone and must
      // not fire a late select.
      fakeSession.state = const TermState(
        muxer: 'herdr',
        tabs: [
          TerminalTab(id: 'pane-1', title: 'main', active: true),
          TerminalTab(id: 'pane-2', title: 'fix-bug'),
        ],
      );
      await tester.pump(const Duration(seconds: 4));
      expect(session.tabs.any((tab) => tab.id == 'pane-2'), isTrue);
      expect(fakeSession.selectedTabs, isEmpty);
    },
  );

  testWidgets(
    'didUpdateWidget re-syncs room watch when roomWatch or relayHostKey changes',
    (tester) async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'laptop', online: true)],
        ),
      );
      final controller = RoomController(repository, client);
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);
      final themeController = ThemeController(InMemoryThemePreferences());
      final lockController = await unlockedLock();
      final browserStorage = BrowserStorageRepository(MemoryKvStore());
      final watchA = _FakeRoomWatchSource();
      final watchB = _FakeRoomWatchSource();

      Widget buildShell({
        required RoomWatchSource? roomWatch,
        required String relayHostKey,
      }) => MaterialApp(
        home: AppShell(
          roomController: controller,
          terminalRepository: NoNetworkTerminalRepository(),
          workspaceController: workspace,
          themeController: themeController,
          lockController: lockController,
          sftpRepository: NoNetworkSftpRepository(),
          browserStorage: browserStorage,
          roomWatch: roomWatch,
          relayHostKey: relayHostKey,
        ),
      );

      await tester.pumpWidget(
        buildShell(roomWatch: watchA, relayHostKey: 'key-1'),
      );
      await settle(tester);

      expect(watchA.handles, hasLength(1));
      expect(watchA.startedRelayHostKeys, ['key-1']);
      expect(watchA.handles[0].stopCount, 0);

      // Updating relayHostKey restarts the watch with the new key.
      await tester.pumpWidget(
        buildShell(roomWatch: watchA, relayHostKey: 'key-2'),
      );
      await tester.pump();

      expect(watchA.handles[0].stopCount, 1);
      expect(watchA.handles, hasLength(2));
      expect(watchA.startedRelayHostKeys, ['key-1', 'key-2']);
      expect(watchA.handles[1].stopCount, 0);

      // Swapping roomWatch stops the old source and starts the new one.
      await tester.pumpWidget(
        buildShell(roomWatch: watchB, relayHostKey: 'key-2'),
      );
      await tester.pump();

      expect(watchA.handles[1].stopCount, 1);
      expect(watchB.handles, hasLength(1));
      expect(watchB.startedRelayHostKeys, ['key-2']);

      // Clearing roomWatch stops the active watch.
      await tester.pumpWidget(
        buildShell(roomWatch: null, relayHostKey: 'key-2'),
      );
      await tester.pump();

      expect(watchB.handles[0].stopCount, 1);
    },
  );

  group('NativeRoomWatch', () {
    const identity = RoomIdentity(
      privateKeyPem: 'pem',
      publicKeyOpenSsh: 'ssh-ed25519 AAAA',
      fingerprintSha256: 'SHA256:abc',
    );

    test('calls roomWatchStart and idempotent roomWatchStop', () {
      final backend = _WatchOnlyBackend('{"id":"w7"}');
      final watch = NativeRoomWatch(backend);

      final handle = watch.start(
        relay: const RelayConfig(),
        identity: identity,
      );
      expect(backend.startCalls, 1);

      handle
        ..stop()
        ..stop();
      expect(backend.stops, ['w7']);
    });

    test('handles error start reply cleanly without leaking', () async {
      final backend = _WatchOnlyBackend('{"error":"bad key"}');
      final watch = NativeRoomWatch(backend);

      final handle = watch.start(
        relay: const RelayConfig(),
        identity: identity,
      );
      expect(await handle.lines.toList(), isEmpty);
      handle.stop();
      expect(backend.stops, isEmpty);
    });

    test(
      'closes ReceivePort and lines stream on terminal error notice',
      () async {
        final backend = _WatchOnlyBackend('{"id":"w9"}');
        late ReceivePort port;
        final watch = NativeRoomWatch(
          backend,
          createReceivePort: () => port = ReceivePort(),
        );

        final handle = watch.start(
          relay: const RelayConfig(),
          identity: identity,
        );
        final collected = handle.lines.toList();

        port.sendPort.send('{"room":"ab12","self":"meng","nodes":[]}');
        port.sendPort.send('{"error":"EOF"}');

        expect(await collected, [
          '{"room":"ab12","self":"meng","nodes":[]}',
          '{"error":"EOF"}',
        ]);
        // Subsequent stop() after local teardown is a no-op.
        handle.stop();
        expect(backend.stops, isEmpty);
      },
    );
  });
}
