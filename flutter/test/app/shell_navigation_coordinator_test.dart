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
    List<RoomNode> nodes = const [RoomNode(name: 'mac', status: NodeStatus.offline)],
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
      openTerminal: (
        node, {
        String? initialTabId,
        bool expectBlocked = false,
        String? previewSnippet,
        String? previewTimestamp,
        AgentState? previewAlertState,
      }) async {
        openCalls += 1;
        if (openTerminal != null) {
          await openTerminal(
            node,
            initialTabId: initialTabId,
            expectBlocked: expectBlocked,
            previewSnippet: previewSnippet,
            previewTimestamp: previewTimestamp,
            previewAlertState: previewAlertState,
          );
        }
      },
      onTerminalTargetPrepared: () => preparedCalls += 1,
      onAgentTargetOpened: onAgentTargetOpened,
      onTargetUnavailable: onTargetUnavailable,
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

  test('selectTab and exitBrowserToHub switch across 3 tabs (Inbox, Room, Web) and update focus state', () async {
    final harness = await createCoordinator(nodes: const []);
    final coordinator = harness.coordinator;

    // From Inbox (0), exitBrowserToHub switches to Web (2) and requests focus.
    expect(coordinator.selectedTab, 0);
    coordinator.exitBrowserToHub(focusAddress: true);
    expect(coordinator.selectedTab, 2);
    expect(coordinator.pendingBrowserHubFocus, isTrue);
    expect(harness.popToRootCalls(), 1);

    coordinator.consumeBrowserHubFocus();
    expect(coordinator.pendingBrowserHubFocus, isFalse);

    // From Room (1), exitBrowserToHub switches to Web (2) and requests focus.
    coordinator.selectTab(1);
    expect(coordinator.selectedTab, 1);
    coordinator.exitBrowserToHub(focusAddress: true);
    expect(coordinator.selectedTab, 2);
    expect(coordinator.pendingBrowserHubFocus, isTrue);
    expect(harness.popToRootCalls(), 2);

    coordinator.consumeBrowserHubFocus();
    expect(coordinator.pendingBrowserHubFocus, isFalse);

    coordinator.navigateToInboxTab();
    expect(coordinator.selectedTab, 0);
    expect(harness.popToRootCalls(), 3);
  });

  test('falls back to Inbox and notifies unavailable when alert or push targets an offline/missing node', () async {
    final unavailable = <String>[];
    final harness = await createCoordinator(
      onTargetUnavailable: unavailable.add,
    );
    final coordinator = harness.coordinator;

    coordinator.selectTab(2);
    coordinator.handleAlertTap(
      const AgentAlertEvent(
        nodeName: 'mac',
        tab: 't-1',
        app: 'claude',
        title: 'Build',
        status: AgentStatus(state: AgentState.blocked),
      ),
    );

    expect(harness.openTerminalCalls(), 0);
    expect(coordinator.selectedTab, 0);
    expect(harness.popToRootCalls(), 1);
    expect(unavailable, ['mac']);
  });

  test('navigateToAgentTarget accepts sleeping nodes and wakes them without falling back', () async {
    const sleepingNode = RoomNode(
      name: 'now-box',
      status: NodeStatus.sleeping,
      agents: [
        RoomAgent(
          tab: 't-sleep',
          title: 'Claude',
          status: AgentStatus(state: AgentState.blocked),
        ),
      ],
    );
    final openedTargets = <(String, String)>[];
    final openedNodes = <RoomNode>[];
    final unavailable = <String>[];

    final harness = await createCoordinator(
      nodes: const [sleepingNode],
      openTerminal: (
        node, {
        String? initialTabId,
        bool expectBlocked = false,
        String? previewSnippet,
        String? previewTimestamp,
        AgentState? previewAlertState,
      }) async {
        openedNodes.add(node);
      },
      onAgentTargetOpened: (nodeName, tab) =>
          openedTargets.add((nodeName, tab)),
      onTargetUnavailable: unavailable.add,
    );
    final coordinator = harness.coordinator;

    coordinator.selectTab(1);
    coordinator.navigateToAgentTarget(
      nodeName: 'now-box',
      tab: 't-sleep',
      expectBlocked: true,
    );

    expect(harness.openTerminalCalls(), 1);
    expect(openedNodes.single.name, 'now-box');
    expect(openedNodes.single.sleeping, isTrue);
    expect(openedTargets, [('now-box', 't-sleep')]);
    expect(unavailable, isEmpty);
  });

  test('speculative cold-start push supports cached and live sleeping nodes with pinned hostKey', () async {
    const cachedSleeping = RoomNode(
      name: 'now-box',
      status: NodeStatus.sleeping,
      hostKey: 'ssh-ed25519 SLEEPKEY',
    );
    final roomGate = Completer<void>();
    final roomClient = FakeRoomClient(
      info: const RoomInfo(
        room: 'r1',
        self: 'me',
        nodes: [cachedSleeping],
      ),
    )..gate = roomGate;
    final roomController = RoomController(
      InMemoryRoomRepository(
        paired: true,
        cachedRoom: const RoomInfo(
          room: 'r1',
          self: 'me',
          nodes: [cachedSleeping],
        ),
      ),
      roomClient,
    );
    addTearDown(roomController.dispose);
    unawaited(roomController.init());
    await Future<void>.delayed(Duration.zero);
    expect(roomController.status, RoomStatus.connecting);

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
      openTerminal: (
        node, {
        String? initialTabId,
        bool expectBlocked = false,
        String? previewSnippet,
        String? previewTimestamp,
        AgentState? previewAlertState,
      }) async {
        terminalOpen = true;
        openedNodes.add(node.name);
        coordinator.prepareTerminalSession(node, initialTabId: initialTabId);
      },
      onTerminalTargetPrepared: () {},
      onTargetUnavailable: unavailable.add,
    );
    addTearDown(coordinator.dispose);

    // Speculative push during connecting accepts cached sleeping node.
    coordinator.handlePushTap(
      const PushTapPayload(node: 'now-box', tab: 't-1', state: 'blocked'),
    );
    await Future<void>.delayed(Duration.zero);
    expect(openedNodes, ['now-box']);
    expect(workspace.sessions, hasLength(1));

    // Live room settles with node still sleeping -> session is preserved.
    roomGate.complete();
    await Future<void>.delayed(Duration.zero);
    coordinator.flushPendingPushTap();
    expect(roomController.status, RoomStatus.ready);
    expect(workspace.sessions, hasLength(1));
    expect(unavailable, isEmpty);
  });

  test('navigateToAgentTarget reuses open terminal route and prepares session', () async {
    const targetNode = RoomNode(
      name: 'mac',
      status: NodeStatus.online,
      agents: [
        RoomAgent(
          tab: 't-2',
          title: 'Refactor',
          status: AgentStatus(state: AgentState.blocked),
        ),
      ],
    );
    final openedTargets = <(String, String)>[];

    final harness = await createCoordinator(
      nodes: const [targetNode],
      terminalRepository: FakeTerminalRepository.completing(),
      isTerminalOpen: () => true,
      onAgentTargetOpened: (nodeName, tab) =>
          openedTargets.add((nodeName, tab)),
    );
    final coordinator = harness.coordinator;

    coordinator.navigateToAgentTarget(nodeName: 'mac', tab: 't-2');

    expect(harness.popToTerminalCalls(), 1);
    expect(harness.popToRootCalls(), 0);
    expect(harness.openTerminalCalls(), 0);
    expect(harness.preparedCallbacks(), 1);
    expect(openedTargets, [('mac', 't-2')]);
    expect(harness.workspace.activeSession?.host.name, 'mac');
    expect(harness.workspace.activeSession?.switchingTabId, 't-2');
    expect(coordinator.isPreparingTerminalSession, isFalse);
  });

  test('scheduleTabJump clears switching state on timeout and on disconnect', () {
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
        ).then((harness) {
          coordinator = harness.coordinator;
          roomController = harness.roomController;
          workspace = harness.workspace;
        }),
      );
      async.flushMicrotasks();

      final session = workspace.open(roomController.hostFor(targetNode));
      unawaited(session.connect());
      async.flushMicrotasks();

      // 1. Timeout clears switching state when target tab never appears.
      coordinator.scheduleTabJump(session, 't-missing', title: 'Missing');
      expect(session.isSwitchingTab, isTrue);
      async.elapse(const Duration(milliseconds: 25));
      expect(session.isSwitchingTab, isFalse);

      // 2. Disconnect clears switching state immediately without waiting for timeout.
      coordinator.scheduleTabJump(session, 't-missing', title: 'Missing');
      expect(session.isSwitchingTab, isTrue);
      unawaited(session.disconnect());
      async.flushMicrotasks();
      expect(session.isSwitchingTab, isFalse);
    });
  });

  group('3-tab shell navigation & focus', () {
    test('selectTab clamps to 0..2 and leaving Web tab clears pendingBrowserHubFocus', () async {
      final harness = await createCoordinator();
      final coordinator = harness.coordinator;

      coordinator.selectTab(99);
      expect(coordinator.selectedTab, 2);
      coordinator.selectTab(-5);
      expect(coordinator.selectedTab, 0);

      coordinator.exitBrowserToHub(focusAddress: true);
      expect(coordinator.selectedTab, 2);
      expect(coordinator.pendingBrowserHubFocus, isTrue);

      coordinator.selectTab(1);
      expect(coordinator.selectedTab, 1);
      expect(coordinator.pendingBrowserHubFocus, isFalse);

      coordinator.exitBrowserToHub(focusAddress: true);
      expect(coordinator.pendingBrowserHubFocus, isTrue);

      coordinator.selectTab(0);
      expect(coordinator.pendingBrowserHubFocus, isFalse);

      coordinator.exitBrowserToHub(focusAddress: true);
      expect(coordinator.pendingBrowserHubFocus, isTrue);

      coordinator.navigateToInboxTab();
      expect(coordinator.selectedTab, 0);
      expect(coordinator.pendingBrowserHubFocus, isFalse);
    });

    test('navigateToRoom selects tab 1, clears browser focus, and notifies once', () async {
      final harness = await createCoordinator();
      final coordinator = harness.coordinator;

      var notifications = 0;
      coordinator.addListener(() => notifications += 1);

      coordinator.exitBrowserToHub(focusAddress: true);
      notifications = 0;

      coordinator.navigateToRoom();
      expect(coordinator.selectedTab, 1);
      expect(coordinator.pendingBrowserHubFocus, isFalse);
      expect(notifications, 1);

      coordinator.navigateToRoom();
      expect(notifications, 1);
    });
  });

  test(
    'prepareTerminalSession marks expected blocked from explicit expectBlocked '
    'even when the node snapshot has no blocked agent',
    () async {
      const node = RoomNode(
        name: 'mac',
        status: NodeStatus.online,
        agents: [
          RoomAgent(
            tab: 't1',
            status: AgentStatus(state: AgentState.working),
          ),
        ],
      );
      final harness = await createCoordinator(nodes: const [node]);

      final session = harness.coordinator.prepareTerminalSession(
        node,
        initialTabId: 't1',
        expectBlocked: true,
      );
      expect(session.isExpectedBlockedTab, isTrue);
      expect(session.effectiveActiveTabId, 't1');

      final cleared = harness.coordinator.prepareTerminalSession(
        node,
        initialTabId: 't1',
      );
      expect(identical(cleared, session), isTrue);
      expect(cleared.isExpectedBlockedTab, isFalse);
    },
  );

  test('prepareTerminalSession probes a live session whose resume link is down', () async {
    const onlineNode = RoomNode(name: 'mac', status: NodeStatus.online);
    final route = ValueNotifier<TunnelRoute?>(
      const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 5),
        link: TunnelLink.down,
      ),
    );
    addTearDown(route.dispose);
    final roamingSession = _ProbingTerminalSession(tunnelRoute: route);

    final harness = await createCoordinator(
      nodes: const [onlineNode],
      terminalRepository: FakeTerminalRepository.counting((_) => roamingSession),
    );

    // Open and connect the session first.
    final session = harness.workspace.open(
      harness.roomController.hostFor(onlineNode),
    );
    await session.connect();
    expect(roamingSession.rehomeCount, 0);

    // Tapping into the node while linkDown is true should trigger probeLink().
    harness.coordinator.prepareTerminalSession(onlineNode);
    expect(roamingSession.rehomeCount, 1);

    // Once link is back up, tapping again should not spuriously probe.
    route.value = const TunnelRoute(
      kind: TunnelRouteKind.direct,
      rtt: Duration(milliseconds: 5),
      link: TunnelLink.up,
    );
    harness.coordinator.prepareTerminalSession(onlineNode);
    expect(roamingSession.rehomeCount, 1);
  });

  group('terminal close returns naturally to originating tab', () {
    test('terminalBackDestinationLabel matches active tab and handleTerminalClosed never redirects', () async {
      const nodeWithAgent = RoomNode(
        name: 'mac',
        status: NodeStatus.online,
        agents: [
          RoomAgent(
            tab: 't1',
            status: AgentStatus(state: AgentState.working),
          ),
        ],
      );
      final harness = await createCoordinator(nodes: const [nodeWithAgent]);
      final coordinator = harness.coordinator;

      expect(coordinator.selectedTab, 0);
      expect(coordinator.terminalBackDestinationLabel(), 'Inbox');
      coordinator.handleTerminalClosed();
      expect(coordinator.selectedTab, 0);

      coordinator.navigateToRoom();
      expect(coordinator.terminalBackDestinationLabel(), 'Room');
      coordinator.handleTerminalClosed();
      expect(coordinator.selectedTab, 1);

      coordinator.selectTab(2);
      expect(coordinator.terminalBackDestinationLabel(), 'Web');
      coordinator.handleTerminalClosed();
      expect(coordinator.selectedTab, 2);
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
