import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_banner.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/push/data/native_push_relay_client.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/test_doubles.dart';
import 'push_controller_test.dart';

class _AuxTerminalSession extends FakeTerminalSession implements SshSessionAux {
  _AuxTerminalSession(this.state);

  TermState state;
  final List<String> selectedTabs = [];

  @override
  Future<TermState?> fetchState() async => state;

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? cwd,
    String? harness,
    String? prompt,
  }) async {
    if (action == TerminalTabAction.select && id != null) {
      selectedTabs.add(id);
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

class _RecordingTerminalRepo implements SshTerminalRepository {
  final List<RoomTarget> openedHosts = [];
  final List<_AuxTerminalSession> sessions = [];

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
  }) async {
    openedHosts.add(host);
    final session = _AuxTerminalSession(
      const TermState(
        muxer: 'herdr',
        tabs: [
          TerminalTab(id: 'tab-1', title: 'shell', active: true),
          TerminalTab(id: 'tab-7', title: 'claude', active: false),
        ],
      ),
    );
    sessions.add(session);
    return session;
  }
}

class _StaticRoomClient implements RoomClient {
  _StaticRoomClient(this.room);

  RoomInfo room;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async => room;
}

class _CompleterRoomClient implements RoomClient {
  final Completer<RoomInfo> completer = Completer<RoomInfo>();

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) => completer.future;
}

class _SequencedRoomClient implements RoomClient {
  _SequencedRoomClient(this._responses);

  final List<Future<RoomInfo> Function()> _responses;
  int fetchCount = 0;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) {
    final index = fetchCount < _responses.length
        ? fetchCount
        : _responses.length - 1;
    fetchCount += 1;
    return _responses[index]();
  }
}

RoomIdentity _makeIdentity() {
  final generated = const Dartssh2SshKeyService().generateEd25519(
    comment: 'tunn-ios',
  );
  return RoomIdentity(
    privateKeyPem: generated.privateKeyPem,
    publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
    fingerprintSha256: generated.details.fingerprintSha256,
    comment: generated.details.comment,
  );
}

void main() {
  Future<
    ({
      RoomController roomController,
      TerminalWorkspaceController workspaceController,
      ThemeController themeController,
      AppLockController lockController,
      PushController pushController,
      FakePushService pushService,
      _RecordingTerminalRepo terminalRepo,
      List<String> execCmds,
    })
  >
  pumpShell(
    WidgetTester tester, {
    required RoomInfo room,
    required FakePushService pushService,
    RoomInfo? cachedRoom,
    RoomClient? roomClient,
    bool settle = true,
  }) async {
    final identity = _makeIdentity();
    final repo = InMemoryRoomRepository(
      identity: identity,
      relay: const RelayConfig(host: 'tunn.sh', port: 22),
      paired: true,
      cachedRoom: cachedRoom,
    );
    final roomController = RoomController(
      repo,
      roomClient ?? _StaticRoomClient(room),
    );
    final terminalRepo = _RecordingTerminalRepo();
    final workspaceController = TerminalWorkspaceController(
      terminalRepo,
      connectivity: FakeNetworkConnectivity(),
    );
    final themeController = ThemeController(
      ThemePreferencesRepository(MemoryKvStore()),
    );
    final lockController = AppLockController(AlwaysAuthenticates());
    await lockController.unlock();

    final execCmds = <String>[];
    final relayClient = NativePushRelayClient(
      invoke:
          ({
            required String relay,
            required String user,
            required String keyPem,
            required String relayHostKey,
            required String cmd,
          }) async {
            execCmds.add(cmd);
            return '{"ok":true,"stdout":""}';
          },
    );
    final pushController = PushController(
      pushService: pushService,
      relayClient: relayClient,
      roomController: roomController,
    );

    await tester.pumpWidget(
      MaterialApp(
        home: AppShell(
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspaceController,
          themeController: themeController,
          lockController: lockController,
          sftpRepository: ThrowingSftpRepository(),
          browserStorage: BrowserStorageRepository(MemoryKvStore()),
          inboxRepository: KvInboxRepository(MemoryKvStore()),
          pushController: pushController,
        ),
      ),
    );
    if (settle) {
      await tester.pumpAndSettle();
    } else {
      await tester.pump();
      await tester.pump();
    }

    return (
      roomController: roomController,
      workspaceController: workspaceController,
      themeController: themeController,
      lockController: lockController,
      pushController: pushController,
      pushService: pushService,
      terminalRepo: terminalRepo,
      execCmds: execCmds,
    );
  }

  testWidgets(
    'denied authorization renders passive dismissible Inbox hint and never calls push register',
    (tester) async {
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.denied,
          env: 'prod',
          token: 'deadbeef',
        ),
      );
      final harness = await pumpShell(
        tester,
        room: const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [RoomNode(name: 'gpu', online: true)],
        ),
        pushService: pushService,
      );
      addTearDown(() {
        harness.pushController.dispose();
        harness.roomController.dispose();
        harness.workspaceController.dispose();
        harness.pushService.dispose();
      });

      expect(harness.execCmds, isEmpty);
      expect(find.byKey(const ValueKey('inbox-push-denied-hint')), findsOneWidget);

      await tester.tap(
        find.byKey(const ValueKey('inbox-push-denied-settings')),
      );
      await tester.pump();
      expect(pushService.openSettingsCalls, 1);

      await tester.tap(find.byKey(const ValueKey('inbox-push-denied-dismiss')));
      await tester.pump();
      expect(find.byKey(const ValueKey('inbox-push-denied-hint')), findsNothing);
    },
  );

  testWidgets(
    'cold-launch getInitialNotification routes to terminal for live (node, tab) and clears delivered notification',
    (tester) async {
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          env: 'prod',
        ),
        initialNotification: const PushTapPayload(
          node: 'gpu',
          tab: 'tab-7',
          state: 'blocked',
          since: '2026-12-06T12:00:00Z',
        ),
      );
      final harness = await pumpShell(
        tester,
        room: const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'gpu',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'tab-7',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.permission,
                    since: '2026-12-06T12:00:00Z',
                  ),
                  title: 'claude',
                ),
              ],
            ),
          ],
        ),
        pushService: pushService,
      );
      addTearDown(() {
        harness.pushController.dispose();
        harness.roomController.dispose();
        harness.workspaceController.dispose();
        harness.pushService.dispose();
      });

      expect(find.byType(TerminalPage), findsOneWidget);
      expect(harness.terminalRepo.openedHosts.map((h) => h.name), ['gpu']);
      expect(harness.terminalRepo.sessions.single.selectedTabs, ['tab-7']);
      expect(pushService.clearedDeliveries, [
        {'node': 'gpu', 'tab': 'tab-7'},
      ]);
    },
  );

  testWidgets(
    'cold-launch getInitialNotification routes to Inbox for stale (node, tab)',
    (tester) async {
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          env: 'prod',
        ),
        initialNotification: const PushTapPayload(
          node: 'gone-node',
          tab: 'tab-99',
          state: 'blocked',
          since: '',
        ),
      );
      final harness = await pumpShell(
        tester,
        room: const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [RoomNode(name: 'gpu', online: true)],
        ),
        pushService: pushService,
      );
      addTearDown(() {
        harness.pushController.dispose();
        harness.roomController.dispose();
        harness.workspaceController.dispose();
        harness.pushService.dispose();
      });

      expect(find.byType(TerminalPage), findsNothing);
      expect(find.text('Inbox'), findsWidgets);
      expect(harness.terminalRepo.openedHosts, isEmpty);
      expect(pushService.clearedDeliveries, [
        {'node': 'gone-node', 'tab': 'tab-99'},
      ]);
    },
  );

  testWidgets(
    'foreground in-app alert produces no system-side suppression call of our own',
    (tester) async {
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          env: 'prod',
        ),
      );
      final harness = await pumpShell(
        tester,
        room: const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [RoomNode(name: 'gpu', online: true)],
        ),
        pushService: pushService,
      );
      addTearDown(() {
        harness.pushController.dispose();
        harness.roomController.dispose();
        harness.workspaceController.dispose();
        harness.pushService.dispose();
      });

      // Switch to Room tab so foreground in-app alert banners are eligible.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await tester.pumpAndSettle();

      // Emit a fresh blocked agent while foregrounded.
      harness.roomController.applyWatchedRoom(
        const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'gpu',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'tab-1',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.permission,
                    since: '2026-12-06T12:01:00Z',
                  ),
                  title: 'claude',
                ),
              ],
            ),
          ],
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));

      expect(find.byType(InAppAlertBanner), findsOneWidget);
      // Native willPresent owns foreground suppression: Dart must not issue
      // any clearDeliveredNotifications call for a foreground alert.
      expect(pushService.clearedDeliveries, isEmpty);
    },
  );

  testWidgets(
    'cold-launch tap waits through connecting with stale cached room and routes to live online node',
    (tester) async {
      const staleCachedRoom = RoomInfo(
        room: 'room-1',
        self: 'ios',
        nodes: [RoomNode(name: 'gpu', online: false)],
      );
      const liveRoom = RoomInfo(
        room: 'room-1',
        self: 'ios',
        nodes: [
          RoomNode(
            name: 'gpu',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-7',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  since: '2026-12-06T12:00:00Z',
                ),
                title: 'claude',
              ),
            ],
          ),
        ],
      );
      final roomClient = _CompleterRoomClient();
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          env: 'prod',
        ),
        initialNotification: const PushTapPayload(
          node: 'gpu',
          tab: 'tab-7',
          state: 'blocked',
          since: '2026-12-06T12:00:00Z',
        ),
      );
      final harness = await pumpShell(
        tester,
        room: liveRoom,
        cachedRoom: staleCachedRoom,
        roomClient: roomClient,
        pushService: pushService,
        settle: false,
      );
      addTearDown(() {
        harness.pushController.dispose();
        harness.roomController.dispose();
        harness.workspaceController.dispose();
        harness.pushService.dispose();
      });

      // Stale cached room is loaded while the live fetch is still connecting:
      // the pending tap must wait rather than misrouting against stale state.
      expect(harness.roomController.status, RoomStatus.connecting);
      expect(harness.roomController.room, isNotNull);
      expect(harness.terminalRepo.openedHosts, isEmpty);
      expect(pushService.clearedDeliveries, isEmpty);

      // Deliver the live room; the tap now flushes and opens the live terminal.
      roomClient.completer.complete(liveRoom);
      await tester.pumpAndSettle();

      expect(harness.roomController.status, RoomStatus.ready);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(harness.terminalRepo.openedHosts.map((h) => h.name), ['gpu']);
      expect(harness.terminalRepo.sessions.single.selectedTabs, ['tab-7']);
      expect(pushService.clearedDeliveries, [
        {'node': 'gpu', 'tab': 'tab-7'},
      ]);
    },
  );

  testWidgets(
    'cold-launch tap waits through connecting and falls back to Inbox when cached node is offline in live room',
    (tester) async {
      const staleCachedRoom = RoomInfo(
        room: 'room-1',
        self: 'ios',
        nodes: [RoomNode(name: 'gpu', online: true)],
      );
      const liveRoom = RoomInfo(
        room: 'room-1',
        self: 'ios',
        nodes: [RoomNode(name: 'gpu', online: false)],
      );
      final roomClient = _CompleterRoomClient();
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          env: 'prod',
        ),
        initialNotification: const PushTapPayload(
          node: 'gpu',
          tab: 'tab-7',
          state: 'blocked',
          since: '2026-12-06T12:00:00Z',
        ),
      );
      final harness = await pumpShell(
        tester,
        room: liveRoom,
        cachedRoom: staleCachedRoom,
        roomClient: roomClient,
        pushService: pushService,
        settle: false,
      );
      addTearDown(() {
        harness.pushController.dispose();
        harness.roomController.dispose();
        harness.workspaceController.dispose();
        harness.pushService.dispose();
      });

      expect(harness.roomController.status, RoomStatus.connecting);
      expect(harness.roomController.room, isNotNull);
      expect(harness.terminalRepo.openedHosts, isEmpty);
      expect(pushService.clearedDeliveries, isEmpty);

      roomClient.completer.complete(liveRoom);
      await tester.pumpAndSettle();

      expect(harness.roomController.status, RoomStatus.ready);
      expect(find.byType(TerminalPage), findsNothing);
      expect(find.text('Inbox'), findsWidgets);
      expect(harness.terminalRepo.openedHosts, isEmpty);
      expect(pushService.clearedDeliveries, [
        {'node': 'gpu', 'tab': 'tab-7'},
      ]);
    },
  );

  testWidgets(
    'AppShell drains delivered background push alerts into persistent Inbox even after agent recovers',
    (tester) async {
      const room = RoomInfo(
        room: 'room-1',
        self: 'ios',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-9',
                title: 'Build worker',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-06T12:05:00Z',
              ),
            ],
          ),
        ],
      );
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
        ),
        deliveredAlerts: [
          DeliveredPushAlert(
            id: 'env-bg-1',
            room: 'room-1',
            node: 'workstation-a',
            tab: 'tab-9',
            state: 'error',
            title: 'Build worker',
            app: 'codex',
            msg: 'Step failed',
            since: '2026-12-06T12:00:00Z',
            receivedAt: DateTime.utc(2026, 12, 6, 12, 0, 2),
          ),
        ],
      );
      final harness = await pumpShell(
        tester,
        room: room,
        pushService: pushService,
      );
      addTearDown(() {
        harness.pushController.dispose();
        harness.roomController.dispose();
        harness.workspaceController.dispose();
        harness.pushService.dispose();
      });

      expect(pushService.drainDeliveredAlertsCalls, greaterThanOrEqualTo(1));
      // Node is online and tab-9 already moved on to working -> auto-marked
      // read so Unread stays clean and badge stays hidden.
      expect(find.text('All caught up'), findsOneWidget);
      expect(
        tester
            .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
            .isLabelVisible,
        isFalse,
      );

      // History entry is preserved in All quietly (no status pill on resolved items).
      await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
      await tester.pumpAndSettle();
      final row = find.byKey(const ValueKey('inbox-item:workstation-a:tab-9'));
      expect(row, findsOneWidget);
      expect(
        find.descendant(of: row, matching: find.byType(TunnStatusPill)),
        findsNothing,
      );
      expect(find.text('Error · Working'), findsNothing);
    },
  );

  testWidgets(
    'AppShell warm resume marks room snapshot stale so drained alerts stay unread until refreshSilently delivers fresh RoomInfo',
    (tester) async {
      const preBackgroundRoom = RoomInfo(
        room: 'room-1',
        self: 'ios',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-live',
                title: 'Build release',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-06T11:50:00Z',
              ),
              RoomAgent(
                tab: 'tab-moved',
                title: 'Lint check',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-06T11:50:00Z',
              ),
            ],
          ),
        ],
      );
      final resumeFetchCompleter = Completer<RoomInfo>();
      final roomClient = _SequencedRoomClient([
        () async => preBackgroundRoom,
        () => resumeFetchCompleter.future,
      ]);
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
        ),
      );
      final harness = await pumpShell(
        tester,
        room: preBackgroundRoom,
        roomClient: roomClient,
        pushService: pushService,
      );
      addTearDown(() {
        harness.pushController.dispose();
        harness.roomController.dispose();
        harness.workspaceController.dispose();
        harness.pushService.dispose();
      });

      expect(roomClient.fetchCount, 1);
      expect(find.text('All caught up'), findsOneWidget);

      // Background the app -> AppShell marks room snapshot stale.
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();

      // Queue two background push alerts that arrived while paused.
      pushService.queuedDeliveredAlerts = [
        DeliveredPushAlert(
          id: 'env-resume-live',
          room: 'room-1',
          node: 'workstation-a',
          tab: 'tab-live',
          state: 'done',
          title: 'Build release',
          since: '2026-12-06T12:01:00Z',
          receivedAt: DateTime.utc(2026, 12, 6, 12, 1, 2),
        ),
        DeliveredPushAlert(
          id: 'env-resume-moved',
          room: 'room-1',
          node: 'workstation-a',
          tab: 'tab-moved',
          state: 'error',
          title: 'Lint check',
          since: '2026-12-06T12:00:30Z',
          receivedAt: DateTime.utc(2026, 12, 6, 12, 0, 32),
        ),
      ];

      // Resume -> drainDeliveredAlerts finishes BEFORE gated refreshSilently().
      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.resumed);
      await tester.pumpAndSettle();

      expect(roomClient.fetchCount, 2);
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:tab-live')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:tab-moved')),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('nav-inbox-badge')),
          matching: find.text('2'),
        ),
        findsOneWidget,
      );

      // Fresh RoomInfo arrives: tab-live is still done, tab-moved moved back
      // to working -> tab-live stays in Unread, tab-moved auto-reads into All.
      resumeFetchCompleter.complete(
        const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'workstation-a',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'tab-live',
                  title: 'Build release',
                  status: AgentStatus(state: AgentState.done),
                  since: '2026-12-06T12:01:00Z',
                ),
                RoomAgent(
                  tab: 'tab-moved',
                  title: 'Lint check',
                  status: AgentStatus(state: AgentState.working),
                  since: '2026-12-06T12:02:00Z',
                ),
              ],
            ),
          ],
        ),
      );
      await tester.pumpAndSettle();

      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:tab-live')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:tab-moved')),
        findsNothing,
      );
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('nav-inbox-badge')),
          matching: find.text('1'),
        ),
        findsOneWidget,
      );

      await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
      await tester.pumpAndSettle();
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:tab-moved')),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'AppShell lock -> unlock marks room snapshot stale so drained alerts stay unread until fresh watch RoomInfo arrives',
    (tester) async {
      const preLockRoom = RoomInfo(
        room: 'room-1',
        self: 'ios',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'tab-live',
                title: 'Deploy prod',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-06T11:50:00Z',
              ),
              RoomAgent(
                tab: 'tab-closed',
                title: 'Old task',
                status: AgentStatus(state: AgentState.working),
                since: '2026-12-06T11:50:00Z',
              ),
            ],
          ),
        ],
      );
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
        ),
      );
      final harness = await pumpShell(
        tester,
        room: preLockRoom,
        pushService: pushService,
      );
      addTearDown(() {
        harness.pushController.dispose();
        harness.roomController.dispose();
        harness.workspaceController.dispose();
        harness.pushService.dispose();
      });

      // Lock the app -> AppShell marks room snapshot stale.
      harness.lockController.lock();
      await tester.pump();

      pushService.queuedDeliveredAlerts = [
        DeliveredPushAlert(
          id: 'env-lock-live',
          room: 'room-1',
          node: 'workstation-a',
          tab: 'tab-live',
          state: 'done',
          title: 'Deploy prod',
          since: '2026-12-06T12:01:00Z',
          receivedAt: DateTime.utc(2026, 12, 6, 12, 1, 2),
        ),
        DeliveredPushAlert(
          id: 'env-lock-closed',
          room: 'room-1',
          node: 'workstation-a',
          tab: 'tab-closed',
          state: 'error',
          title: 'Old task',
          since: '2026-12-06T12:00:30Z',
          receivedAt: DateTime.utc(2026, 12, 6, 12, 0, 32),
        ),
      ];

      // Unlock triggers drainDeliveredAlerts while RoomController still holds
      // the pre-lock snapshot -> both drained alerts remain unread.
      await harness.lockController.unlock();
      await tester.pumpAndSettle();

      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:tab-live')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:tab-closed')),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('nav-inbox-badge')),
          matching: find.text('2'),
        ),
        findsOneWidget,
      );

      // Fresh watched snapshot arrives: tab-live is live done, tab-closed is
      // gone -> tab-live stays in Unread, tab-closed auto-reads into All.
      harness.roomController.applyWatchedRoom(
        const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'workstation-a',
              online: true,
              agents: [
                RoomAgent(
                  tab: 'tab-live',
                  title: 'Deploy prod',
                  status: AgentStatus(state: AgentState.done),
                  since: '2026-12-06T12:01:00Z',
                ),
              ],
            ),
          ],
        ),
      );
      await tester.pumpAndSettle();

      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:tab-live')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:tab-closed')),
        findsNothing,
      );
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('nav-inbox-badge')),
          matching: find.text('1'),
        ),
        findsOneWidget,
      );

      await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
      await tester.pumpAndSettle();
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:tab-closed')),
        findsOneWidget,
      );
    },
  );
}
