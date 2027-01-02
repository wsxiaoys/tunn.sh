import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/shell_navigation_coordinator.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/features/alerts/domain/agent_alert_event.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/roaming_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/room_doubles.dart';
import '../support/terminal_doubles.dart';

void main() {
  Future<
    ({
      ShellNavigationCoordinator coordinator,
      RoomController roomController,
      TerminalWorkspaceController workspace,
      InAppAlertController alerts,
      int Function() popToRootCalls,
      int Function() popToTerminalCalls,
      int Function() openTerminalCalls,
      int Function() preparedCallbacks,
    })
  >
  createCoordinator({
    List<RoomNode> nodes = const [
      RoomNode(name: 'mac', status: NodeStatus.offline),
    ],
    SshTerminalRepository? terminalRepository,
    bool Function()? isTerminalOpen,
    Future<void> Function(
      RoomNode node, {
      String? initialTabId,
      bool expectBlocked,
      String? previewSnippet,
      String? previewTimestamp,
      AgentState? previewAlertState,
    })?
    openTerminal,
    void Function(String nodeName, String tab)? onAgentTargetOpened,
    void Function(String nodeName)? onTargetUnavailable,
    bool? inboxVisible,
    Duration tabJumpTimeout = const Duration(seconds: 15),
  }) async {
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: RoomInfo(room: 'r1', self: 'me', nodes: nodes),
      ),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final workspace = TerminalWorkspaceController(
      terminalRepository ?? FakeTerminalRepository.noNetwork(),
    );
    addTearDown(workspace.dispose);
    final alerts = InAppAlertController();
    addTearDown(alerts.dispose);

    var popCalls = 0;
    var popTerminalCalls = 0;
    var openCalls = 0;
    var preparedCalls = 0;
    final coordinator = ShellNavigationCoordinator(
      roomController: roomController,
      workspaceController: workspace,
      alertController: alerts,
      isActive: () => true,
      isTerminalOpen: isTerminalOpen ?? () => false,
      popToRoot: () => popCalls += 1,
      popToTerminalRoute: () => popTerminalCalls += 1,
      openTerminal:
          (
            node, {
            String? initialTabId,
            bool expectBlocked = false,
            String? previewSnippet,
            String? previewTimestamp,
            AgentState? previewAlertState,
          }) async {
            openCalls += 1;
            await openTerminal?.call(
              node,
              initialTabId: initialTabId,
              expectBlocked: expectBlocked,
              previewSnippet: previewSnippet,
              previewTimestamp: previewTimestamp,
              previewAlertState: previewAlertState,
            );
          },
      onTerminalTargetPrepared: () => preparedCalls += 1,
      onAgentTargetOpened: onAgentTargetOpened,
      onTargetUnavailable: onTargetUnavailable,
      inboxVisible: inboxVisible ?? false,
      tabJumpTimeout: tabJumpTimeout,
    );
    addTearDown(coordinator.dispose);
    return (
      coordinator: coordinator,
      roomController: roomController,
      workspace: workspace,
      alerts: alerts,
      popToRootCalls: () => popCalls,
      popToTerminalCalls: () => popTerminalCalls,
      openTerminalCalls: () => openCalls,
      preparedCallbacks: () => preparedCalls,
    );
  }

  test(
    'defaults to inboxVisible: false with [Room, Web] tabs and ShellTab.room selected',
    () async {
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(room: 'r1', self: 'me', nodes: []),
        ),
      );
      addTearDown(roomController.dispose);
      await roomController.init();
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.noNetwork(),
      );
      addTearDown(workspace.dispose);
      final alerts = InAppAlertController();
      addTearDown(alerts.dispose);
      final coordinator = ShellNavigationCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        alertController: alerts,
        isActive: () => true,
        isTerminalOpen: () => false,
        popToRoot: () {},
        popToTerminalRoute: () {},
        openTerminal:
            (
              _, {
              initialTabId,
              expectBlocked = false,
              previewSnippet,
              previewTimestamp,
              previewAlertState,
            }) async {},
        onTerminalTargetPrepared: () {},
      );
      addTearDown(coordinator.dispose);

      expect(coordinator.inboxVisible, isFalse);
      expect(coordinator.visibleTabs, const [ShellTab.room, ShellTab.web]);
      expect(coordinator.selectedTab, ShellTab.room);
      expect(coordinator.terminalBackDestinationLabel(), 'Room');
    },
  );

  test(
    '3-tab navigation manages typed ShellTab state, browser hub focus, notifies once on navigateToRoom, and returns naturally on terminal close',
    () async {
      final h = await createCoordinator(nodes: const [], inboxVisible: true);
      final c = h.coordinator;

      expect(c.inboxVisible, isTrue);
      expect(c.visibleTabs, const [
        ShellTab.inbox,
        ShellTab.room,
        ShellTab.web,
      ]);
      expect(c.selectedTab, ShellTab.inbox);
      expect(c.terminalBackDestinationLabel(), 'Inbox');
      c.handleTerminalClosed();
      expect(c.selectedTab, ShellTab.inbox);

      c.selectTab(ShellTab.web);
      expect(c.selectedTab, ShellTab.web);
      expect(c.terminalBackDestinationLabel(), 'Web');
      c.handleTerminalClosed();
      expect(c.selectedTab, ShellTab.web);
      c.selectTab(ShellTab.inbox);
      expect(c.selectedTab, ShellTab.inbox);

      c.exitBrowserToHub(focusAddress: true);
      expect(c.selectedTab, ShellTab.web);
      expect(c.pendingBrowserHubFocus, isTrue);
      expect(h.popToRootCalls(), 1);
      c.consumeBrowserHubFocus();
      expect(c.pendingBrowserHubFocus, isFalse);

      var notifications = 0;
      c.addListener(() => notifications += 1);
      c.exitBrowserToHub(focusAddress: true);
      notifications = 0;
      c.navigateToRoom();
      expect(c.selectedTab, ShellTab.room);
      expect(c.pendingBrowserHubFocus, isFalse);
      expect(c.terminalBackDestinationLabel(), 'Room');
      expect(notifications, 1);
      c.navigateToRoom();
      expect(notifications, 1);

      c.exitBrowserToHub(focusAddress: true);
      c.navigateToInboxTab();
      expect(c.selectedTab, ShellTab.inbox);
      expect(c.pendingBrowserHubFocus, isFalse);
      expect(h.popToRootCalls(), 4);
    },
  );

  test(
    'inboxVisible: false starts on Room, clamps selectTab(inbox), and routes all Inbox fallbacks to Room',
    () async {
      final unavailable = <String>[];
      final h = await createCoordinator(
        inboxVisible: false,
        onTargetUnavailable: unavailable.add,
      );
      final c = h.coordinator;

      expect(c.inboxVisible, isFalse);
      expect(c.visibleTabs, const [ShellTab.room, ShellTab.web]);
      expect(c.selectedTab, ShellTab.room);
      expect(c.terminalBackDestinationLabel(), 'Room');

      // Selecting ShellTab.inbox redirects to ShellTab.room without dismissing alerts.
      c.selectTab(ShellTab.web);
      expect(c.selectedTab, ShellTab.web);
      h.alerts.ingestSnapshot(
        status: RoomStatus.ready,
        room: const RoomInfo(room: 'r1', self: 'me', nodes: []),
      );
      h.alerts.ingestSnapshot(
        status: RoomStatus.ready,
        room: const RoomInfo(
          room: 'r1',
          self: 'me',
          nodes: [
            RoomNode(
              name: 'box',
              status: NodeStatus.online,
              agents: [
                RoomAgent(
                  tab: 't-1',
                  title: 'Approve',
                  status: AgentStatus(state: AgentState.blocked),
                ),
              ],
            ),
          ],
        ),
      );
      expect(h.alerts.isVisible, isTrue);

      c.selectTab(ShellTab.inbox);
      expect(c.selectedTab, ShellTab.room);
      expect(h.alerts.isVisible, isTrue);

      // navigateToInboxTab falls back to Room.
      c.exitBrowserToHub(focusAddress: true);
      expect(c.selectedTab, ShellTab.web);
      c.navigateToInboxTab();
      expect(c.selectedTab, ShellTab.room);
      expect(c.pendingBrowserHubFocus, isFalse);

      // handleAlertOverflow falls back to Room.
      c.selectTab(ShellTab.web);
      c.handleAlertOverflow();
      expect(c.selectedTab, ShellTab.room);

      // Targetless push tap falls back to Room.
      c.selectTab(ShellTab.web);
      c.handlePushTap(const PushTapPayload());
      expect(c.selectedTab, ShellTab.room);

      // Offline target fallback lands on Room.
      c.selectTab(ShellTab.web);
      c.navigateToAgentTarget(nodeName: 'mac', tab: 't-1');
      expect(c.selectedTab, ShellTab.room);
      expect(unavailable, ['mac']);
    },
  );

  test(
    'setInboxVisible switches inbox -> room, preserves web, and re-enables inbox without changing current tab',
    () async {
      final h = await createCoordinator(nodes: const [], inboxVisible: true);
      final c = h.coordinator;

      expect(c.selectedTab, ShellTab.inbox);

      var notifications = 0;
      c.addListener(() => notifications += 1);

      // Turning off while on Inbox switches to Room.
      c.setInboxVisible(false);
      expect(c.inboxVisible, isFalse);
      expect(c.visibleTabs, const [ShellTab.room, ShellTab.web]);
      expect(c.selectedTab, ShellTab.room);
      expect(c.terminalBackDestinationLabel(), 'Room');
      expect(notifications, 1);

      // No-op when unchanged.
      c.setInboxVisible(false);
      expect(notifications, 1);

      // Turning back on keeps Room selected and re-enables selecting Inbox.
      c.setInboxVisible(true);
      expect(c.inboxVisible, isTrue);
      expect(c.visibleTabs, const [
        ShellTab.inbox,
        ShellTab.room,
        ShellTab.web,
      ]);
      expect(c.selectedTab, ShellTab.room);
      expect(notifications, 2);

      c.selectTab(ShellTab.inbox);
      expect(c.selectedTab, ShellTab.inbox);

      // Turning off while on Web preserves Web.
      c.selectTab(ShellTab.web);
      c.setInboxVisible(false);
      expect(c.selectedTab, ShellTab.web);
      expect(c.terminalBackDestinationLabel(), 'Web');

      // Turning back on while on Web preserves Web.
      c.setInboxVisible(true);
      expect(c.selectedTab, ShellTab.web);
    },
  );

  test(
    'alert tap on offline node falls back to Inbox while sleeping node wakes and opens terminal',
    () async {
      final unavailable = <String>[];
      final openedTargets = <(String, String)>[];
      final openedNodes = <RoomNode>[];
      final h = await createCoordinator(
        inboxVisible: true,
        nodes: const [
          RoomNode(name: 'mac', status: NodeStatus.offline),
          RoomNode(
            name: 'now-box',
            status: NodeStatus.sleeping,
            agents: [
              RoomAgent(
                tab: 't-sleep',
                title: 'Claude',
                status: AgentStatus(state: AgentState.blocked),
              ),
            ],
          ),
        ],
        openTerminal:
            (
              node, {
              String? initialTabId,
              bool expectBlocked = false,
              String? previewSnippet,
              String? previewTimestamp,
              AgentState? previewAlertState,
            }) async {
              openedNodes.add(node);
            },
        onAgentTargetOpened: (node, tab) => openedTargets.add((node, tab)),
        onTargetUnavailable: unavailable.add,
      );

      h.coordinator.selectTab(ShellTab.web);
      h.coordinator.handleAlertTap(
        const AgentAlertEvent(
          nodeName: 'mac',
          tab: 't-1',
          app: 'claude',
          title: 'Build',
          status: AgentStatus(state: AgentState.blocked),
        ),
      );
      expect(h.openTerminalCalls(), 0);
      expect(h.coordinator.selectedTab, ShellTab.inbox);
      expect(h.popToRootCalls(), 1);
      expect(unavailable, ['mac']);

      h.coordinator.navigateToAgentTarget(
        nodeName: 'now-box',
        tab: 't-sleep',
        expectBlocked: true,
      );
      expect(h.openTerminalCalls(), 1);
      expect(openedNodes.single.sleeping, isTrue);
      expect(openedTargets, [('now-box', 't-sleep')]);
    },
  );

  test(
    'speculative cold-start push supports cached and live sleeping nodes with pinned hostKey',
    () async {
      const cachedSleeping = RoomNode(
        name: 'now-box',
        status: NodeStatus.sleeping,
        hostKey: 'ssh-ed25519 SLEEPKEY',
      );
      final roomGate = Completer<void>();
      final roomController = RoomController(
        InMemoryRoomRepository(
          paired: true,
          cachedRoom: const RoomInfo(
            room: 'r1',
            self: 'me',
            nodes: [cachedSleeping],
          ),
        ),
        FakeRoomClient(
          info: const RoomInfo(room: 'r1', self: 'me', nodes: [cachedSleeping]),
        )..gate = roomGate,
      );
      addTearDown(roomController.dispose);
      unawaited(roomController.init());
      await Future<void>.delayed(Duration.zero);

      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.pending(),
      );
      addTearDown(workspace.dispose);
      final alerts = InAppAlertController();
      addTearDown(alerts.dispose);

      var terminalOpen = false;
      final openedNodes = <String>[];
      final unavailable = <String>[];
      late final ShellNavigationCoordinator coordinator;
      coordinator = ShellNavigationCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        alertController: alerts,
        isActive: () => true,
        isTerminalOpen: () => terminalOpen,
        popToRoot: () {},
        popToTerminalRoute: () {},
        openTerminal:
            (
              node, {
              String? initialTabId,
              bool expectBlocked = false,
              String? previewSnippet,
              String? previewTimestamp,
              AgentState? previewAlertState,
            }) async {
              terminalOpen = true;
              openedNodes.add(node.name);
              coordinator.prepareTerminalSession(
                node,
                initialTabId: initialTabId,
              );
            },
        onTerminalTargetPrepared: () {},
        onTargetUnavailable: unavailable.add,
      );
      addTearDown(coordinator.dispose);

      coordinator.handlePushTap(
        const PushTapPayload(node: 'now-box', tab: 't-1', state: 'blocked'),
      );
      await Future<void>.delayed(Duration.zero);
      expect(openedNodes, ['now-box']);
      expect(workspace.sessions, hasLength(1));

      roomGate.complete();
      await Future<void>.delayed(Duration.zero);
      coordinator.flushPendingPushTap();
      expect(roomController.status, RoomStatus.ready);
      expect(workspace.sessions, hasLength(1));
      expect(unavailable, isEmpty);
    },
  );

  test(
    'navigateToAgentTarget reuses open terminal route, and prepareTerminalSession handles expectBlocked and link-down probing',
    () async {
      const targetNode = RoomNode(
        name: 'mac',
        status: NodeStatus.online,
        agents: [
          RoomAgent(
            tab: 't-2',
            title: 'Refactor',
            status: AgentStatus(state: AgentState.working),
          ),
        ],
      );
      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(
          kind: TunnelRouteKind.direct,
          rtt: Duration(milliseconds: 5),
          link: TunnelLink.down,
        ),
      );
      addTearDown(route.dispose);
      final roamingSession = _ProbingTerminalSession(tunnelRoute: route);
      final openedTargets = <(String, String)>[];

      final h = await createCoordinator(
        nodes: const [targetNode],
        terminalRepository: FakeTerminalRepository.immediate(roamingSession),
        isTerminalOpen: () => true,
        onAgentTargetOpened: (n, t) => openedTargets.add((n, t)),
      );

      h.coordinator.navigateToAgentTarget(
        nodeName: 'mac',
        tab: 't-2',
        expectBlocked: true,
      );
      expect(h.popToTerminalCalls(), 1);
      expect(h.openTerminalCalls(), 0);
      expect(h.preparedCallbacks(), 1);
      expect(openedTargets, [('mac', 't-2')]);
      final session = h.workspace.activeSession!;
      expect(session.switchingTabId, 't-2');
      expect(session.isExpectedBlockedTab, isTrue);

      await session.connect();
      expect(roamingSession.rehomeCount, 0);

      // Re-preparing with link down probes once and clears explicit expectBlocked.
      h.coordinator.prepareTerminalSession(targetNode, initialTabId: 't-2');
      expect(roamingSession.rehomeCount, 1);
      expect(session.isExpectedBlockedTab, isFalse);

      route.value = const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 5),
        link: TunnelLink.up,
      );
      h.coordinator.prepareTerminalSession(targetNode);
      expect(roamingSession.rehomeCount, 1);
    },
  );

  test('scheduleTabJump clears switching state on timeout and disconnect', () {
    const targetNode = RoomNode(
      name: 'mac',
      status: NodeStatus.online,
      agents: [
        RoomAgent(
          tab: 't-missing',
          title: 'Missing',
          status: AgentStatus(state: AgentState.blocked),
        ),
      ],
    );

    fakeAsync((async) {
      late ShellNavigationCoordinator coordinator;
      late RoomController roomController;
      late TerminalWorkspaceController workspace;
      unawaited(
        createCoordinator(
          nodes: const [targetNode],
          terminalRepository: FakeTerminalRepository.completing(),
          tabJumpTimeout: const Duration(milliseconds: 25),
        ).then((h) {
          coordinator = h.coordinator;
          roomController = h.roomController;
          workspace = h.workspace;
        }),
      );
      async.flushMicrotasks();

      final session = workspace.open(roomController.hostFor(targetNode));
      unawaited(session.connect());
      async.flushMicrotasks();

      coordinator.scheduleTabJump(session, 't-missing', title: 'Missing');
      expect(session.isSwitchingTab, isTrue);
      async.elapse(const Duration(milliseconds: 25));
      expect(session.isSwitchingTab, isFalse);

      coordinator.scheduleTabJump(session, 't-missing', title: 'Missing');
      expect(session.isSwitchingTab, isTrue);
      unawaited(session.disconnect());
      async.flushMicrotasks();
      expect(session.isSwitchingTab, isFalse);
    });
  });
}

class _ProbingTerminalSession extends FakeTerminalSession
    implements RoamingTerminalSession {
  _ProbingTerminalSession({super.tunnelRoute});

  int rehomeCount = 0;

  @override
  Future<void> rehome() async {
    rehomeCount += 1;
  }
}
