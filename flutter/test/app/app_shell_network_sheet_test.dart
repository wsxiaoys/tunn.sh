import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/agent_widgets.dart';
import 'package:tunn_app/features/room/presentation/network_diagnostics_page.dart';
import 'package:tunn_app/features/room/presentation/room_info_page.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';

import '../support/room_doubles.dart';
import 'app_shell_test_support.dart';

void main() {
  const roomNodes = <RoomNode>[
    RoomNode(
      name: 'tokyo-vps',
      status: NodeStatus.online,
      relay: true,
      nat: 'full-cone',
      hostKey: 'ssh-ed25519 TOKYO',
    ),
    RoomNode(
      name: 'frankfurt-01',
      status: NodeStatus.online,
      relay: true,
      nat: 'cone',
      hostKey: 'ssh-ed25519 FRANKFURT',
    ),
  ];

  Future<void> openRoomTab(WidgetTester tester) async {
    await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
    await settleAppShell(tester);
  }

  Future<void> openTopRightMenu(WidgetTester tester) async {
    await tester.tap(find.byType(PopupMenuButton<RoomMenuAction>));
    await settleAppShell(tester);
  }

  testWidgets(
    'Room top-right menu shows Network parallel to Appearance with live subtitle and opens NetworkSheet without opening Browser',
    (tester) async {
      final client = FakeRoomClient(
        info: const RoomInfo(room: 'ab12', self: 'test-user', nodes: roomNodes),
      );
      final roomController = await readyRoomController(client: client);
      addTearDown(roomController.dispose);

      await tester.pumpWidget(
        buildAppShell(roomController: roomController),
      );
      await settleAppShell(tester);

      await openRoomTab(tester);
      expect(find.byType(RoomPage), findsOneWidget);
      expect(find.byType(BrowserPage), findsNothing);

      // Open Room top-right settings menu: Network is parallel to Appearance.
      await openTopRightMenu(tester);
      expect(find.byKey(const ValueKey('room-menu-network')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('room-menu-appearance')),
        findsOneWidget,
      );
      expect(find.text('Network'), findsOneWidget);
      expect(find.text('Appearance'), findsOneWidget);
      expect(find.text('Direct'), findsOneWidget);

      // Tapping Network closes the menu and opens NetworkSheet over Room
      // without switching tabs or opening BrowserPage.
      await tester.tap(find.byKey(const ValueKey('room-menu-network')));
      await settleAppShell(tester);

      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
      expect(find.byType(BrowserPage), findsNothing);
      expect(find.byKey(const ValueKey('network-exit-node-row')), findsOneWidget);

      // Open Exit node sub-view and select tokyo-vps: sheet stays open so
      // the user can see the live connection result before dismissing.
      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await settleAppShell(tester);
      expect(
        find.byKey(const ValueKey('network-exit-node-view')),
        findsOneWidget,
      );

      await tester.tap(find.byKey(const ValueKey('exit-option-tokyo-vps')));
      await settleAppShell(tester);

      expect(
        find.byKey(const ValueKey('network-exit-node-view')),
        findsOneWidget,
      );
      expect(find.byType(BrowserPage), findsNothing);

      // Dismiss sheet on scrim, then re-open Room settings menu and verify
      // live subtitle updated.
      await tester.tapAt(const Offset(10, 10));
      await settleAppShell(tester);
      expect(find.byKey(const ValueKey('network-exit-node-view')), findsNothing);
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsNothing);

      await openTopRightMenu(tester);
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('room-menu-network')),
          matching: find.text('tokyo-vps'),
        ),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'Room settings menu hydrates persisted System VPN and Host rewrite state on startup before Browser is ever opened',
    (tester) async {
      final kv = MemoryKvStore();
      final storage = BrowserStorageRepository(kv);
      await storage.saveVpnModeEnabled(true);
      await storage.saveRewriteHosts(const <String, bool>{
        'mac-studio.tunn:3000': true,
      });

      final client = FakeRoomClient(
        info: const RoomInfo(room: 'ab12', self: 'test-user', nodes: roomNodes),
      );
      final roomController = await readyRoomController(client: client);
      addTearDown(roomController.dispose);

      await tester.pumpWidget(
        buildAppShell(
          roomController: roomController,
          browserStorage: storage,
        ),
      );
      await settleAppShell(tester);

      await openRoomTab(tester);
      await openTopRightMenu(tester);

      // Hydrated System VPN state is immediately reflected in Room menu.
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('room-menu-network')),
          matching: find.text('System VPN'),
        ),
        findsOneWidget,
      );

      // Open NetworkSheet and verify Host rewrite row is present and toggles.
      await tester.tap(find.byKey(const ValueKey('room-menu-network')));
      await settleAppShell(tester);

      final rewriteRow = find.byKey(const ValueKey('network-host-rewrite-row'));
      expect(rewriteRow, findsOneWidget);
      expect(find.text('1 origin'), findsOneWidget);

      await tester.ensureVisible(rewriteRow);
      await settleAppShell(tester);
      await tester.tap(rewriteRow);
      await settleAppShell(tester);

      final originSwitch = find.byKey(
        const ValueKey('network-rewrite-switch-mac-studio.tunn:3000'),
      );
      expect(tester.widget<Switch>(originSwitch).value, isTrue);

      await tester.tap(originSwitch);
      await settleAppShell(tester);
      expect(tester.widget<Switch>(originSwitch).value, isFalse);

      // Back to main Network view.
      await tester.tap(find.byKey(const ValueKey('network-host-rewrite-back')));
      await settleAppShell(tester);
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);

      // Open Exit node sub-view and pick tokyo-vps -> sheet stays open with
      // result; dismiss and verify menu subtitle updates to `VPN · tokyo-vps`.
      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await settleAppShell(tester);
      await tester.tap(find.byKey(const ValueKey('exit-option-tokyo-vps')));
      await settleAppShell(tester);
      expect(
        find.byKey(const ValueKey('network-exit-node-view')),
        findsOneWidget,
      );

      await tester.tapAt(const Offset(10, 10));
      await settleAppShell(tester);

      await openTopRightMenu(tester);
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('room-menu-network')),
          matching: find.text('VPN · tokyo-vps'),
        ),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'RoomWebHubView URL bar exit pill continues to open shared NetworkSheet',
    (tester) async {
      final client = FakeRoomClient(
        info: const RoomInfo(room: 'ab12', self: 'test-user', nodes: roomNodes),
      );
      final roomController = await readyRoomController(client: client);
      addTearDown(roomController.dispose);

      await tester.pumpWidget(
        buildAppShell(roomController: roomController),
      );
      await settleAppShell(tester);

      await openRoomTab(tester);
      await tester.tap(find.byKey(const ValueKey('room-section-web')));
      await settleAppShell(tester);

      expect(find.byKey(const ValueKey('hub-exit-badge')), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('hub-exit-badge')));
      await settleAppShell(tester);

      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await settleAppShell(tester);
      await tester.tap(find.byKey(const ValueKey('exit-option-frankfurt-01')));
      await settleAppShell(tester);

      expect(
        find.byKey(const ValueKey('network-exit-node-view')),
        findsOneWidget,
      );
      await tester.tapAt(const Offset(10, 10));
      await settleAppShell(tester);

      expect(find.byKey(const ValueKey('network-exit-node-view')), findsNothing);
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsNothing);
      expect(
        tester
            .widget<Tooltip>(
              find.descendant(
                of: find.byKey(const ValueKey('hub-exit-badge')),
                matching: find.byType(Tooltip),
              ),
            )
            .message,
        'Exit: frankfurt-01',
      );
    },
  );

  testWidgets(
    'Network sheet does not expose Network diagnostics from Inbox, Room, or RoomWebHubView',
    (tester) async {
      final client = FakeRoomClient(
        info: const RoomInfo(room: 'ab12', self: 'test-user', nodes: roomNodes),
      );
      final roomController = await readyRoomController(client: client);
      addTearDown(roomController.dispose);

      await tester.pumpWidget(
        buildAppShell(
          roomController: roomController,
          netcheckProbe: FakeNetcheckProbe(),
          pingProbe: FakePingProbe(),
        ),
      );
      await settleAppShell(tester);

      // 1. From Inbox overflow menu -> Network.
      await tester.tap(find.byIcon(Icons.more_vert));
      await settleAppShell(tester);
      await tester.tap(find.byKey(const ValueKey('room-menu-network')));
      await settleAppShell(tester);
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('network-sheet-diagnostics')),
        findsNothing,
      );
      expect(find.text('Network diagnostics'), findsNothing);
      await tester.tapAt(const Offset(10, 10));
      await settleAppShell(tester);

      // 2. From Room overflow menu -> Network.
      await openRoomTab(tester);
      await tester.tap(find.byIcon(Icons.more_vert));
      await settleAppShell(tester);
      await tester.tap(find.byKey(const ValueKey('room-menu-network')));
      await settleAppShell(tester);
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('network-sheet-diagnostics')),
        findsNothing,
      );
      expect(find.text('Network diagnostics'), findsNothing);
      await tester.tapAt(const Offset(10, 10));
      await settleAppShell(tester);

      // 3. From RoomWebHubView URL bar exit pill -> Network.
      await tester.tap(find.byKey(const ValueKey('room-section-web')));
      await settleAppShell(tester);
      await tester.tap(find.byKey(const ValueKey('hub-exit-badge')));
      await settleAppShell(tester);
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('network-sheet-diagnostics')),
        findsNothing,
      );
      expect(find.text('Network diagnostics'), findsNothing);
    },
  );

  testWidgets(
    'Room header card opens Members and overflow menu navigates to NetworkDiagnosticsPage and back to Members',
    (tester) async {
      final client = FakeRoomClient(
        info: const RoomInfo(room: 'ab12', self: 'test-user', nodes: roomNodes),
      );
      final roomController = await readyRoomController(client: client);
      addTearDown(roomController.dispose);

      await tester.pumpWidget(
        buildAppShell(
          roomController: roomController,
          netcheckProbe: FakeNetcheckProbe(),
          pingProbe: FakePingProbe(),
        ),
      );
      await settleAppShell(tester);

      await openRoomTab(tester);
      await tester.tap(find.byKey(const ValueKey('room-header')));
      await settleAppShell(tester);

      expect(find.byType(RoomInfoPage), findsOneWidget);
      expect(find.text('Members'), findsOneWidget);

      await tester.tap(find.byKey(const ValueKey('members-overflow-menu')));
      await settleAppShell(tester);
      expect(
        find.byKey(const ValueKey('members-overflow-network-diagnostics')),
        findsOneWidget,
      );
      await tester.tap(
        find.byKey(const ValueKey('members-overflow-network-diagnostics')),
      );
      await settleAppShell(tester);

      expect(find.byType(NetworkDiagnosticsPage), findsOneWidget);
      expect(find.text('Network diagnostics'), findsOneWidget);

      // Navigating back pops NetworkDiagnosticsPage and returns to Members.
      await tester.pageBack();
      await settleAppShell(tester);
      expect(find.byType(NetworkDiagnosticsPage), findsNothing);
      expect(find.byType(RoomInfoPage), findsOneWidget);
      expect(find.text('Members'), findsOneWidget);

      // Navigating back again returns to the Room tab.
      await tester.pageBack();
      await settleAppShell(tester);
      expect(find.byType(RoomInfoPage), findsNothing);
      expect(find.byType(RoomPage), findsOneWidget);
    },
  );
}
