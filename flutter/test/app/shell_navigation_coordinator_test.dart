import 'package:conduit/app/shell_navigation_coordinator.dart';
import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/features/alerts/domain/agent_alert_event.dart';
import 'package:conduit/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:conduit/features/push/domain/push_models.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter_test/flutter_test.dart';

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
      openTerminal: (_, {String? initialTabId}) async {},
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
    final opened = <(String, String?)>[];

    final coordinator = ShellNavigationCoordinator(
      roomController: roomController,
      workspaceController: workspace,
      alertController: alerts,
      isActive: () => true,
      isUnlocked: () => unlocked,
      isTerminalOpen: () => false,
      popToRoot: () {},
      popToTerminalRoute: () {},
      openTerminal: (node, {String? initialTabId}) async {
        opened.add((node.name, initialTabId));
      },
      onTerminalTargetPrepared: () {},
    );
    addTearDown(coordinator.dispose);

    coordinator.handlePushTap(
      const PushTapPayload(node: 'mac', tab: 't-1'),
    );
    expect(coordinator.hasPendingPushTap, isTrue);
    expect(opened, isEmpty);

    unlocked = true;
    coordinator.flushPendingPushTap();
    expect(coordinator.hasPendingPushTap, isFalse);
    expect(opened, [('mac', 't-1')]);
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
      openTerminal: (_, {String? initialTabId}) async {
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
}
