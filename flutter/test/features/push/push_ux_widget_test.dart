import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_banner.dart';
import 'package:tunn_app/features/push/data/native_push_relay_client.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../app/app_shell_test_support.dart';
import '../../support/push_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/test_ssh_key.dart';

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
  final generated = const TestSshKeyService().generateEd25519(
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
      PushController pushController,
      FakePushService pushService,
      FakeTerminalRepository terminalRepo,
      List<ControllableAuxSession> terminalSessions,
      List<String> execCmds,
    })
  >
  pumpShell(
    WidgetTester tester, {
    required RoomInfo room,
    required FakePushService pushService,
    RoomInfo? cachedRoom,
    RoomClient? roomClient,
    bool showInboxTab = true,
    bool settle = true,
  }) async {
    final identity = _makeIdentity();
    final repo = InMemoryRoomRepository(
      identity: identity,
      paired: true,
      cachedRoom: cachedRoom,
    );
    final roomController = RoomController(
      repo,
      roomClient ?? FakeRoomClient(info: room),
    );
    final terminalSessions = <ControllableAuxSession>[];
    final terminalRepo = FakeTerminalRepository.callback((_, _, _) {
      final session = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'tab-1', title: 'shell', active: true),
            TerminalTab(id: 'tab-7', title: 'claude'),
          ],
        ),
      );
      terminalSessions.add(session);
      return session;
    });
    final workspaceController = TerminalWorkspaceController(terminalRepo);
    final themeStorage = MemoryKvStore();
    if (showInboxTab) {
      await themeStorage.write('tunn.show_inbox_tab.v1', 'true');
    }
    final themeController = ThemeController(
      ThemePreferencesRepository(themeStorage),
    );
    await themeController.load();
    addTearDown(themeController.dispose);

    final execCmds = <String>[];
    final relayClient = NativePushRelayClient(
      invoke:
          ({
            required String relay,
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
    addTearDown(() {
      pushController.dispose();
      roomController.dispose();
      workspaceController.dispose();
      pushService.dispose();
    });

    await tester.pumpWidget(
      buildAppShell(
        roomController: roomController,
        terminalRepository: terminalRepo,
        workspaceController: workspaceController,
        themeController: themeController,
        sftpRepository: ThrowingSftpRepository(),
        inboxRepository: KvInboxRepository(MemoryKvStore()),
        pushController: pushController,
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
      pushController: pushController,
      pushService: pushService,
      terminalRepo: terminalRepo,
      terminalSessions: terminalSessions,
      execCmds: execCmds,
    );
  }

  testWidgets(
    'denied authorization renders passive dismissible Inbox hint and never calls push register',
    (tester) async {
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.denied,
          token: 'deadbeef',
        ),
      );
      final harness = await pumpShell(
        tester,
        room: const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [RoomNode(name: 'gpu', status: NodeStatus.online)],
        ),
        pushService: pushService,
      );

      expect(harness.execCmds, isEmpty);
      expect(
        find.byKey(const ValueKey('inbox-push-denied-hint')),
        findsOneWidget,
      );

      await tester.tap(
        find.byKey(const ValueKey('inbox-push-denied-settings')),
      );
      await tester.pump();
      expect(pushService.openSettingsCalls, 1);

      await tester.tap(find.byKey(const ValueKey('inbox-push-denied-dismiss')));
      await tester.pump();
      expect(
        find.byKey(const ValueKey('inbox-push-denied-hint')),
        findsNothing,
      );
    },
  );

  testWidgets(
    'cold-launch getInitialNotification routes to terminal for live (node, tab) and clears delivered notification',
    (tester) async {
      final pushService = FakePushService(
        status: const PushStatus(status: PushAuthorizationStatus.authorized),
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
              status: NodeStatus.online,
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

      expect(find.byType(TerminalPage), findsOneWidget);
      expect(harness.terminalRepo.connectCalls.map((c) => c.host.name), [
        'gpu',
      ]);
      expect(harness.terminalSessions.single.selectedTabs, ['tab-7']);
      expect(pushService.clearedDeliveries, [
        {'node': 'gpu', 'tab': 'tab-7'},
      ]);
    },
  );

  testWidgets(
    'cold-launch getInitialNotification routes to Inbox for stale (node, tab)',
    (tester) async {
      final pushService = FakePushService(
        status: const PushStatus(status: PushAuthorizationStatus.authorized),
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
          nodes: [RoomNode(name: 'gpu', status: NodeStatus.online)],
        ),
        pushService: pushService,
      );

      expect(find.byType(TerminalPage), findsNothing);
      expect(find.text('Inbox'), findsWidgets);
      expect(harness.terminalRepo.connectCalls, isEmpty);
      expect(pushService.clearedDeliveries, [
        {'node': 'gone-node', 'tab': 'tab-99'},
      ]);
    },
  );

  testWidgets(
    'foreground in-app alert produces no system-side suppression call of our own',
    (tester) async {
      final pushService = FakePushService(
        status: const PushStatus(status: PushAuthorizationStatus.authorized),
      );
      final harness = await pumpShell(
        tester,
        room: const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [RoomNode(name: 'gpu', status: NodeStatus.online)],
        ),
        pushService: pushService,
      );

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
              status: NodeStatus.online,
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
        nodes: [RoomNode(name: 'gpu', status: NodeStatus.offline)],
      );
      const liveRoom = RoomInfo(
        room: 'room-1',
        self: 'ios',
        nodes: [
          RoomNode(
            name: 'gpu',
            status: NodeStatus.online,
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
      final gate = Completer<void>();
      final roomClient = FakeRoomClient(info: liveRoom)..gate = gate;
      final pushService = FakePushService(
        status: const PushStatus(status: PushAuthorizationStatus.authorized),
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

      // Stale cached room is loaded while the live fetch is still connecting:
      // the pending tap must wait rather than misrouting against stale state.
      expect(harness.roomController.status, RoomStatus.connecting);
      expect(harness.roomController.room, isNotNull);
      expect(harness.terminalRepo.connectCalls, isEmpty);
      expect(pushService.clearedDeliveries, isEmpty);

      // Deliver the live room; the tap now flushes and opens the live terminal.
      gate.complete();
      await tester.pumpAndSettle();

      expect(harness.roomController.status, RoomStatus.ready);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(harness.terminalRepo.connectCalls.map((c) => c.host.name), [
        'gpu',
      ]);
      expect(harness.terminalSessions.single.selectedTabs, ['tab-7']);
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
        nodes: [RoomNode(name: 'gpu', status: NodeStatus.online)],
      );
      const liveRoom = RoomInfo(
        room: 'room-1',
        self: 'ios',
        nodes: [RoomNode(name: 'gpu', status: NodeStatus.offline)],
      );
      final gate = Completer<void>();
      final roomClient = FakeRoomClient(info: liveRoom)..gate = gate;
      final pushService = FakePushService(
        status: const PushStatus(status: PushAuthorizationStatus.authorized),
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

      expect(harness.roomController.status, RoomStatus.connecting);
      expect(harness.roomController.room, isNotNull);
      expect(harness.terminalRepo.connectCalls, isEmpty);
      expect(pushService.clearedDeliveries, isEmpty);

      gate.complete();
      await tester.pumpAndSettle();

      expect(harness.roomController.status, RoomStatus.ready);
      expect(find.byType(TerminalPage), findsNothing);
      expect(find.text('Inbox'), findsWidgets);
      expect(harness.terminalRepo.connectCalls, isEmpty);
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
            status: NodeStatus.online,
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
        status: const PushStatus(status: PushAuthorizationStatus.authorized),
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
      await pumpShell(tester, room: room, pushService: pushService);

      expect(pushService.drainDeliveredAlertsCalls, greaterThanOrEqualTo(1));
      // Node is online and tab-9 already moved on to working -> auto-marked
      // read so Unread stays clean and badge stays hidden.
      expect(
        find.byKey(const ValueKey('inbox-section-needs-attention')),
        findsNothing,
      );
      expect(
        tester
            .widget<Badge>(find.byKey(const ValueKey('nav-inbox-badge')))
            .isLabelVisible,
        isFalse,
      );

      // History entry is preserved in All quietly (no status pill on resolved items).
      final row = find.byKey(const ValueKey('inbox-item:workstation-a:tab-9'));
      expect(row, findsOneWidget);
      expect(
        find.descendant(of: row, matching: find.byType(TunnStatusPill)),
        findsNothing,
      );
      expect(find.text('Error · Working'), findsNothing);
    },
  );

  Future<void> verifyStaleSnapshotDrain(
    WidgetTester tester, {
    required String liveTitle,
    required String staleTab,
    required String staleTitle,
    required String alertIdPrefix,
    RoomClient Function(RoomInfo initialRoom)? buildRoomClient,
    void Function()? onPumped,
    required Future<void> Function(RoomController roomController) markStale,
    required Future<void> Function(RoomController roomController) triggerDrain,
    required Future<void> Function(RoomController roomController)
    deliverFreshRoom,
  }) async {
    final initialRoom = RoomInfo(
      room: 'room-1',
      self: 'ios',
      nodes: [
        RoomNode(
          name: 'workstation-a',
          status: NodeStatus.online,
          agents: [
            RoomAgent(
              tab: 'tab-live',
              title: liveTitle,
              status: const AgentStatus(state: AgentState.working),
              since: '2026-12-06T11:50:00Z',
            ),
            RoomAgent(
              tab: staleTab,
              title: staleTitle,
              status: const AgentStatus(state: AgentState.working),
              since: '2026-12-06T11:50:00Z',
            ),
          ],
        ),
      ],
    );
    final pushService = FakePushService(
      status: const PushStatus(status: PushAuthorizationStatus.authorized),
    );
    final harness = await pumpShell(
      tester,
      room: initialRoom,
      roomClient: buildRoomClient?.call(initialRoom),
      pushService: pushService,
    );
    onPumped?.call();

    await markStale(harness.roomController);

    pushService.queuedDeliveredAlerts = [
      DeliveredPushAlert(
        id: '$alertIdPrefix-live',
        room: 'room-1',
        node: 'workstation-a',
        tab: 'tab-live',
        state: 'done',
        title: liveTitle,
        since: '2026-12-06T12:01:00Z',
        receivedAt: DateTime.utc(2026, 12, 6, 12, 1, 2),
      ),
      DeliveredPushAlert(
        id: '$alertIdPrefix-stale',
        room: 'room-1',
        node: 'workstation-a',
        tab: staleTab,
        state: 'error',
        title: staleTitle,
        since: '2026-12-06T12:00:30Z',
        receivedAt: DateTime.utc(2026, 12, 6, 12, 0, 32),
      ),
    ];

    await triggerDrain(harness.roomController);

    expect(
      find.byKey(const ValueKey('inbox-item:workstation-a:tab-live')),
      findsOneWidget,
    );
    expect(
      find.byKey(ValueKey('inbox-item:workstation-a:$staleTab')),
      findsOneWidget,
    );
    expect(
      find.descendant(
        of: find.byKey(const ValueKey('nav-inbox-badge')),
        matching: find.text('2'),
      ),
      findsOneWidget,
    );

    await deliverFreshRoom(harness.roomController);
    await tester.pumpAndSettle();

    expect(
      find.byKey(const ValueKey('inbox-item:workstation-a:tab-live')),
      findsOneWidget,
    );
    // Stale item is auto-marked read and stays quietly in Recent (no unread dot).
    expect(
      find.byKey(ValueKey('inbox-item:workstation-a:$staleTab')),
      findsOneWidget,
    );
    expect(
      find.descendant(
        of: find.byKey(ValueKey('inbox-item:workstation-a:$staleTab')),
        matching: find.byWidgetPredicate(
          (w) =>
              w.key is ValueKey<String> &&
              (w.key! as ValueKey<String>).value.startsWith(
                'inbox-unread-dot:',
              ),
        ),
      ),
      findsNothing,
    );
    expect(
      find.descendant(
        of: find.byKey(const ValueKey('nav-inbox-badge')),
        matching: find.text('1'),
      ),
      findsOneWidget,
    );

    expect(
      find.byKey(ValueKey('inbox-item:workstation-a:$staleTab')),
      findsOneWidget,
    );
  }

  testWidgets(
    'AppShell warm resume marks room snapshot stale so drained alerts stay unread until refreshSilently delivers fresh RoomInfo',
    (tester) async {
      final resumeFetchCompleter = Completer<RoomInfo>();
      late _SequencedRoomClient roomClient;

      await verifyStaleSnapshotDrain(
        tester,
        liveTitle: 'Build release',
        staleTab: 'tab-moved',
        staleTitle: 'Lint check',
        alertIdPrefix: 'env-resume',
        buildRoomClient: (initialRoom) {
          roomClient = _SequencedRoomClient([
            () async => initialRoom,
            () => resumeFetchCompleter.future,
          ]);
          return roomClient;
        },
        onPumped: () {
          expect(roomClient.fetchCount, 1);
          expect(find.text('No reminders yet'), findsOneWidget);
        },
        markStale: (_) async {
          // Background the app -> AppShell marks room snapshot stale.
          tester.binding.handleAppLifecycleStateChanged(
            AppLifecycleState.paused,
          );
          await tester.pump();
        },
        triggerDrain: (_) async {
          // Resume -> drainDeliveredAlerts finishes BEFORE gated refreshSilently().
          tester.binding.handleAppLifecycleStateChanged(
            AppLifecycleState.resumed,
          );
          await tester.pumpAndSettle();
          expect(roomClient.fetchCount, 2);
        },
        deliverFreshRoom: (_) async {
          // Fresh RoomInfo arrives: tab-live is still done, tab-moved moved back
          // to working -> tab-live stays in Unread, tab-moved auto-reads into All.
          resumeFetchCompleter.complete(
            const RoomInfo(
              room: 'room-1',
              self: 'ios',
              nodes: [
                RoomNode(
                  name: 'workstation-a',
                  status: NodeStatus.online,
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
        },
      );
    },
  );
}
