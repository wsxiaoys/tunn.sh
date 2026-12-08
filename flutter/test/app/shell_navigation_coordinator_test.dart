import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/shell_navigation_coordinator.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/alerts/domain/agent_alert_event.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/roaming_terminal_session.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/test_doubles.dart';

void main() {
  test('selectTab and exitBrowserToHub update tab and focus state', () async {
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(info: const RoomInfo(room: 'r1', self: 'me', nodes: [])),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final workspace = TerminalWorkspaceController(NoNetworkTerminalRepository());
    addTearDown(workspace.dispose);
    final alerts = InAppAlertController();
    addTearDown(alerts.dispose);

    var popToRootCalls = 0;
    final coordinator = ShellNavigationCoordinator(
      roomController: roomController,
      workspaceController: workspace,
      alertController: alerts,
      isActive: () => true,
      isUnlocked: () => true,
      isTerminalOpen: () => false,
      popToRoot: () => popToRootCalls += 1,
      popToTerminalRoute: () {},
      openTerminal: (
        _, {
        String? initialTabId,
        bool expectBlocked = false,
        String? previewSnippet,
        String? previewTimestamp,
        AgentState? previewAlertState,
      }) async {},
      onTerminalTargetPrepared: () {},
    );
    addTearDown(coordinator.dispose);

    expect(coordinator.selectedTab, 0);
    coordinator.selectTab(1);
    expect(coordinator.selectedTab, 1);

    coordinator.exitBrowserToHub(focusAddress: true);
    expect(coordinator.selectedTab, 2);
    expect(coordinator.pendingBrowserHubFocus, isTrue);
    expect(popToRootCalls, 1);

    coordinator.consumeBrowserHubFocus();
    expect(coordinator.pendingBrowserHubFocus, isFalse);

    coordinator.navigateToInboxTab();
    expect(coordinator.selectedTab, 0);
    expect(popToRootCalls, 2);
  });

  test('queues push tap while locked and routes once unlocked and ready', () async {
    const onlineNode = RoomNode(name: 'mac', online: true);
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: const RoomInfo(room: 'r1', self: 'me', nodes: [onlineNode]),
      ),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final workspace = TerminalWorkspaceController(NoNetworkTerminalRepository());
    addTearDown(workspace.dispose);
    final alerts = InAppAlertController();
    addTearDown(alerts.dispose);

    var unlocked = false;
    final opened = <(String, String?, String?, String?, AgentState?)>[];

    final coordinator = ShellNavigationCoordinator(
      roomController: roomController,
      workspaceController: workspace,
      alertController: alerts,
      isActive: () => true,
      isUnlocked: () => unlocked,
      isTerminalOpen: () => false,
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
        opened.add((
          node.name,
          initialTabId,
          previewSnippet,
          previewTimestamp,
          previewAlertState,
        ));
      },
      onTerminalTargetPrepared: () {},
    );
    addTearDown(coordinator.dispose);

    coordinator.handlePushTap(
      const PushTapPayload(
        node: 'mac',
        tab: 't-1',
        state: 'blocked',
        since: '2026-12-05T10:00:00Z',
        snippet: '❯ 1. Yes\n2. No',
      ),
    );
    expect(coordinator.hasPendingPushTap, isTrue);
    expect(opened, isEmpty);

    unlocked = true;
    coordinator.flushPendingPushTap();
    expect(coordinator.hasPendingPushTap, isFalse);
    expect(opened, [
      (
        'mac',
        't-1',
        '❯ 1. Yes\n2. No',
        '2026-12-05T10:00:00Z',
        AgentState.blocked,
      ),
    ]);
  });

  test('falls back to Inbox when alert or push targets an offline/missing node', () async {
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: const RoomInfo(
          room: 'r1',
          self: 'me',
          nodes: [RoomNode(name: 'mac', online: false)],
        ),
      ),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final workspace = TerminalWorkspaceController(NoNetworkTerminalRepository());
    addTearDown(workspace.dispose);
    final alerts = InAppAlertController();
    addTearDown(alerts.dispose);

    var popToRootCalls = 0;
    var openedTerminal = false;
    final coordinator = ShellNavigationCoordinator(
      roomController: roomController,
      workspaceController: workspace,
      alertController: alerts,
      isActive: () => true,
      isUnlocked: () => true,
      isTerminalOpen: () => false,
      popToRoot: () => popToRootCalls += 1,
      popToTerminalRoute: () {},
      openTerminal: (
        _, {
        String? initialTabId,
        bool expectBlocked = false,
        String? previewSnippet,
        String? previewTimestamp,
        AgentState? previewAlertState,
      }) async {
        openedTerminal = true;
      },
      onTerminalTargetPrepared: () {},
    );
    addTearDown(coordinator.dispose);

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

    expect(openedTerminal, isFalse);
    expect(coordinator.selectedTab, 0);
    expect(popToRootCalls, 1);
  });

  test('navigateToAgentTarget reuses open terminal route and prepares session', () async {
    const targetNode = RoomNode(
      name: 'mac',
      online: true,
      agents: [
        RoomAgent(
          tab: 't-2',
          title: 'Refactor',
          status: AgentStatus(state: AgentState.blocked),
        ),
      ],
    );
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: const RoomInfo(room: 'r1', self: 'me', nodes: [targetNode]),
      ),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final workspace = TerminalWorkspaceController(
      CompletingTerminalRepository(),
    );
    addTearDown(workspace.dispose);
    final alerts = InAppAlertController();
    addTearDown(alerts.dispose);

    var popToRootCalls = 0;
    var popToTerminalCalls = 0;
    var openTerminalCalls = 0;
    var preparedCallbacks = 0;
    final openedTargets = <(String, String)>[];

    final coordinator = ShellNavigationCoordinator(
      roomController: roomController,
      workspaceController: workspace,
      alertController: alerts,
      isActive: () => true,
      isUnlocked: () => true,
      isTerminalOpen: () => true,
      popToRoot: () => popToRootCalls += 1,
      popToTerminalRoute: () => popToTerminalCalls += 1,
      openTerminal: (
        _, {
        String? initialTabId,
        bool expectBlocked = false,
        String? previewSnippet,
        String? previewTimestamp,
        AgentState? previewAlertState,
      }) async {
        openTerminalCalls += 1;
      },
      onTerminalTargetPrepared: () => preparedCallbacks += 1,
      onAgentTargetOpened: (nodeName, tab) =>
          openedTargets.add((nodeName, tab)),
    );
    addTearDown(coordinator.dispose);

    coordinator.navigateToAgentTarget(nodeName: 'mac', tab: 't-2');

    expect(popToTerminalCalls, 1);
    expect(popToRootCalls, 0);
    expect(openTerminalCalls, 0);
    expect(preparedCallbacks, 1);
    expect(openedTargets, [('mac', 't-2')]);
    expect(workspace.activeSession?.host.name, 'mac');
    expect(workspace.activeSession?.switchingTabId, 't-2');
    expect(coordinator.isPreparingTerminalSession, isFalse);
  });

  test('scheduleTabJump clears switching state on timeout and on disconnect', () async {
    const targetNode = RoomNode(
      name: 'mac',
      online: true,
      agents: [
        RoomAgent(
          tab: 't-missing',
          title: 'Missing',
          status: AgentStatus(state: AgentState.blocked),
        ),
      ],
    );
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: const RoomInfo(room: 'r1', self: 'me', nodes: [targetNode]),
      ),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final workspace = TerminalWorkspaceController(
      CompletingTerminalRepository(),
    );
    addTearDown(workspace.dispose);
    final alerts = InAppAlertController();
    addTearDown(alerts.dispose);

    final coordinator = ShellNavigationCoordinator(
      roomController: roomController,
      workspaceController: workspace,
      alertController: alerts,
      isActive: () => true,
      isUnlocked: () => true,
      isTerminalOpen: () => false,
      popToRoot: () {},
      popToTerminalRoute: () {},
      openTerminal: (
        _, {
        String? initialTabId,
        bool expectBlocked = false,
        String? previewSnippet,
        String? previewTimestamp,
        AgentState? previewAlertState,
      }) async {},
      onTerminalTargetPrepared: () {},
      tabJumpTimeout: const Duration(milliseconds: 25),
    );
    addTearDown(coordinator.dispose);

    final session = workspace.open(roomController.hostFor(targetNode));
    await session.connect();

    // 1. Timeout clears switching state when target tab never appears.
    coordinator.scheduleTabJump(session, 't-missing', title: 'Missing');
    expect(session.isSwitchingTab, isTrue);
    await Future<void>.delayed(const Duration(milliseconds: 50));
    expect(session.isSwitchingTab, isFalse);

    // 2. Disconnect clears switching state immediately without waiting for timeout.
    coordinator.scheduleTabJump(session, 't-missing', title: 'Missing');
    expect(session.isSwitchingTab, isTrue);
    await session.disconnect();
    expect(session.isSwitchingTab, isFalse);
  });

  group('transient inboxFilter', () {
    Future<
      ({
        ShellNavigationCoordinator coordinator,
        InAppAlertController alerts,
        int Function() popToRootCalls,
      })
    >
    createCoordinator({
      List<RoomNode> nodes = const [RoomNode(name: 'mac', online: false)],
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
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);
      final alerts = InAppAlertController();
      addTearDown(alerts.dispose);

      var popCalls = 0;
      final coordinator = ShellNavigationCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        alertController: alerts,
        isActive: () => true,
        isUnlocked: () => true,
        isTerminalOpen: () => false,
        popToRoot: () => popCalls += 1,
        popToTerminalRoute: () {},
        openTerminal: (
          _, {
          String? initialTabId,
          bool expectBlocked = false,
          String? previewSnippet,
          String? previewTimestamp,
          AgentState? previewAlertState,
        }) async {},
        onTerminalTargetPrepared: () {},
      );
      addTearDown(coordinator.dispose);
      return (
        coordinator: coordinator,
        alerts: alerts,
        popToRootCalls: () => popCalls,
      );
    }

    test('defaults to unread and notifies only on actual filter changes', () async {
      final harness = await createCoordinator();
      final coordinator = harness.coordinator;

      var notifications = 0;
      coordinator.addListener(() => notifications += 1);

      expect(coordinator.inboxFilter, InboxFilter.unread);

      coordinator.setInboxFilter(InboxFilter.unread);
      expect(notifications, 0);

      coordinator.setInboxFilter(InboxFilter.all);
      expect(coordinator.inboxFilter, InboxFilter.all);
      expect(notifications, 1);

      coordinator.setInboxFilter(InboxFilter.all);
      expect(notifications, 1);

      coordinator.resetInboxFilter();
      expect(coordinator.inboxFilter, InboxFilter.unread);
      expect(notifications, 2);

      coordinator.resetInboxFilter();
      expect(notifications, 2);
    });

    test('selectTab resets filter on tab switch and on re-tapping Inbox', () async {
      final harness = await createCoordinator();
      final coordinator = harness.coordinator;

      var notifications = 0;
      coordinator.addListener(() => notifications += 1);

      // Re-tapping Inbox while on All resets to Unread and notifies once.
      coordinator.setInboxFilter(InboxFilter.all);
      expect(notifications, 1);
      coordinator.selectTab(0);
      expect(coordinator.selectedTab, 0);
      expect(coordinator.inboxFilter, InboxFilter.unread);
      expect(notifications, 2);

      // Re-tapping Inbox while already on Unread is a no-op.
      coordinator.selectTab(0);
      expect(notifications, 2);

      // Switching from Inbox(All) to Room(1) resets to Unread.
      coordinator.setInboxFilter(InboxFilter.all);
      expect(notifications, 3);
      coordinator.selectTab(1);
      expect(coordinator.selectedTab, 1);
      expect(coordinator.inboxFilter, InboxFilter.unread);
      expect(notifications, 4);

      // Switching from Inbox(All) to Browser(2) resets to Unread.
      coordinator.selectTab(0);
      coordinator.setInboxFilter(InboxFilter.all);
      coordinator.selectTab(2);
      expect(coordinator.selectedTab, 2);
      expect(coordinator.inboxFilter, InboxFilter.unread);

      // Even if filter were set while on another tab, entering Inbox resets it.
      coordinator.setInboxFilter(InboxFilter.all);
      coordinator.selectTab(0);
      expect(coordinator.selectedTab, 0);
      expect(coordinator.inboxFilter, InboxFilter.unread);
    });

    test('exitBrowserToHub resets filter from All to Unread', () async {
      final harness = await createCoordinator();
      final coordinator = harness.coordinator;

      coordinator.setInboxFilter(InboxFilter.all);
      coordinator.exitBrowserToHub();
      expect(coordinator.selectedTab, 2);
      expect(coordinator.inboxFilter, InboxFilter.unread);
      expect(harness.popToRootCalls(), 1);

      // Even if already on tab 2, exitBrowserToHub still resets filter.
      coordinator.setInboxFilter(InboxFilter.all);
      var notifications = 0;
      coordinator.addListener(() => notifications += 1);
      coordinator.exitBrowserToHub();
      expect(coordinator.inboxFilter, InboxFilter.unread);
      expect(notifications, 1);
      expect(harness.popToRootCalls(), 2);
    });

    test('navigateToInboxTab resets filter from another tab, on tab 0, via alert overflow, and via push tap fallback', () async {
      final harness = await createCoordinator();
      final coordinator = harness.coordinator;

      var notifications = 0;
      coordinator.addListener(() => notifications += 1);

      // 1. Already on tab 0 with All -> resets and notifies.
      coordinator.setInboxFilter(InboxFilter.all);
      notifications = 0;
      coordinator.navigateToInboxTab();
      expect(coordinator.selectedTab, 0);
      expect(coordinator.inboxFilter, InboxFilter.unread);
      expect(notifications, 1);

      // Already on tab 0 with Unread -> does not spuriously notify.
      coordinator.navigateToInboxTab();
      expect(notifications, 1);

      // 2. From another tab -> switches to 0 and resets to Unread.
      coordinator.selectTab(1);
      coordinator.setInboxFilter(InboxFilter.all);
      notifications = 0;
      coordinator.navigateToInboxTab();
      expect(coordinator.selectedTab, 0);
      expect(coordinator.inboxFilter, InboxFilter.unread);
      expect(notifications, 1);

      // 3. Via handleAlertOverflow() while on All.
      coordinator.setInboxFilter(InboxFilter.all);
      coordinator.handleAlertOverflow();
      expect(coordinator.selectedTab, 0);
      expect(coordinator.inboxFilter, InboxFilter.unread);

      // 4. Via push tap fallback (no terminal target / offline target) while on All.
      coordinator.setInboxFilter(InboxFilter.all);
      coordinator.handlePushTap(const PushTapPayload());
      expect(coordinator.selectedTab, 0);
      expect(coordinator.inboxFilter, InboxFilter.unread);

      coordinator.setInboxFilter(InboxFilter.all);
      coordinator.handlePushTap(
        const PushTapPayload(node: 'mac', tab: 't-1', state: 'done'),
      );
      expect(coordinator.selectedTab, 0);
      expect(coordinator.inboxFilter, InboxFilter.unread);
    });
  });

  test('prepareTerminalSession probes a live session whose resume link is down', () async {
    const onlineNode = RoomNode(name: 'mac', online: true);
    final roomController = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: const RoomInfo(room: 'r1', self: 'me', nodes: [onlineNode]),
      ),
    );
    addTearDown(roomController.dispose);
    await roomController.init();

    final route = ValueNotifier<TunnelRoute?>(
      const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 5),
        link: TunnelLink.down,
      ),
    );
    addTearDown(route.dispose);
    final roamingSession = _ProbingTerminalSession(tunnelRoute: route);
    final workspace = TerminalWorkspaceController(
      CountingTerminalRepository((_) => roamingSession),
    );
    addTearDown(workspace.dispose);
    final alerts = InAppAlertController();
    addTearDown(alerts.dispose);

    final coordinator = ShellNavigationCoordinator(
      roomController: roomController,
      workspaceController: workspace,
      alertController: alerts,
      isActive: () => true,
      isUnlocked: () => true,
      isTerminalOpen: () => false,
      popToRoot: () {},
      popToTerminalRoute: () {},
      openTerminal: (
        _, {
        String? initialTabId,
        bool expectBlocked = false,
        String? previewSnippet,
        String? previewTimestamp,
        AgentState? previewAlertState,
      }) async {},
      onTerminalTargetPrepared: () {},
    );
    addTearDown(coordinator.dispose);

    // Open and connect the session first.
    final session = workspace.open(roomController.hostFor(onlineNode));
    await session.connect();
    expect(roamingSession.rehomeCount, 0);

    // Tapping into the node while linkDown is true should trigger probeLink().
    coordinator.prepareTerminalSession(onlineNode);
    expect(roamingSession.rehomeCount, 1);

    // Once link is back up, tapping again should not spuriously probe.
    route.value = const TunnelRoute(
      kind: TunnelRouteKind.direct,
      rtt: Duration(milliseconds: 5),
      link: TunnelLink.up,
    );
    coordinator.prepareTerminalSession(onlineNode);
    expect(roamingSession.rehomeCount, 1);
  });
}

class _ProbingTerminalSession extends TrackableTerminalSession
    implements RoamingTerminalSession {
  _ProbingTerminalSession({super.tunnelRoute});

  int rehomeCount = 0;

  @override
  Future<void> rehome() async {
    rehomeCount += 1;
  }
}
