import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/browser/presentation/browser_workspace_controller.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  Future<RoomController> readyController(List<RoomNode> nodes) async {
    final repository = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: RoomInfo(room: 'ab12', self: 'meng', admin: true, nodes: nodes),
    );
    final controller = RoomController(repository, client);
    await controller.init();
    return controller;
  }

  /// A room-wide Browser workspace with no proxy behind it: the room page only
  /// reads its tab state.
  BrowserWorkspaceController browserWorkspace() {
    final controller = BrowserWorkspaceController(
      startProxy: () async => throw StateError('no proxy in this test'),
    );
    addTearDown(controller.dispose);
    return controller;
  }

  Widget wrap(
    RoomController controller, {
    ValueChanged<RoomNode>? onTerminal,
    VoidCallback? onAppearance,
    VoidCallback? onRoomInfo,
    VoidCallback? onBrowser,
    VoidCallback? onDisconnect,
    BrowserWorkspaceController? browser,
    TerminalWorkspaceController? workspace,
  }) {
    final ws =
        workspace ??
        TerminalWorkspaceController(NoNetworkTerminalRepository());
    addTearDown(ws.dispose);
    return MaterialApp(
      home: RoomPage(
        controller: controller,
        workspace: ws,
        palette: AppPalette.catppuccin,
        onOpenTerminal: onTerminal ?? (_) {},
        onOpenAppearance: onAppearance ?? () {},
        onOpenTrustedKeys: () {},
        onOpenRoomInfo: onRoomInfo ?? () {},
        onLock: () {},
        onDisconnect: onDisconnect ?? () {},
        browser: browser ?? browserWorkspace(),
        onOpenBrowser: onBrowser ?? () {},
      ),
    );
  }

  testWidgets('renders the room header and every node', (tester) async {
    final controller = await readyController(const [
      RoomNode(
        name: 'laptop',
        online: true,
        platform: 'darwin/arm64',
        note: 'my laptop',
      ),
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(find.text('ab12'), findsOneWidget);
    expect(find.textContaining('you are meng'), findsOneWidget);
    expect(find.text('laptop'), findsOneWidget);
    expect(find.textContaining('darwin/arm64'), findsOneWidget);
    expect(find.text('gpu'), findsOneWidget);
    expect(find.textContaining('offline'), findsOneWidget);
  });

  testWidgets('tapping an online node opens its terminal', (tester) async {
    RoomNode? opened;
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(
      wrap(controller, onTerminal: (node) => opened = node),
    );
    await tester.pumpAndSettle();

    await tester.tap(find.text('laptop'));
    await tester.pump();

    expect(opened?.name, 'laptop');
  });

  testWidgets('an offline node is not tappable', (tester) async {
    var taps = 0;
    final controller = await readyController(const [
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(controller, onTerminal: (_) => taps += 1));
    await tester.pumpAndSettle();

    await tester.tap(find.text('gpu'));
    await tester.pump();

    expect(taps, 0);
  });

  // The room list is the session switcher: the node card distinguishes
  // offline / online / online-with-a-live-session.
  Color dotColor(WidgetTester tester, String nodeName) {
    final container = tester.widget<Container>(
      find.descendant(
        of: find.ancestor(
          of: find.text(nodeName),
          matching: find.byType(Card),
        ),
        matching: find.byKey(const ValueKey('node-status-dot')),
      ),
    );
    return (container.decoration! as BoxDecoration).color!;
  }

  testWidgets('an offline node shows a gray dot and no session badge', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(dotColor(tester, 'gpu'), isNot(const Color(0xFF22C55E)));
    expect(find.byKey(const ValueKey('node-session-badge')), findsNothing);
  });

  testWidgets('an online node with no session shows a plain green dot', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(dotColor(tester, 'laptop'), const Color(0xFF22C55E));
    expect(find.byKey(const ValueKey('node-session-badge')), findsNothing);
  });

  testWidgets('an online node with a live session shows the session badge', (
    tester,
  ) async {
    const node = RoomNode(name: 'laptop', online: true);
    final controller = await readyController(const [node]);
    final workspace = TerminalWorkspaceController(NoNetworkTerminalRepository());
    workspace.open(controller.hostFor(node));

    await tester.pumpWidget(wrap(controller, workspace: workspace));
    await tester.pumpAndSettle();

    expect(dotColor(tester, 'laptop'), const Color(0xFF22C55E));
    expect(find.byKey(const ValueKey('node-session-badge')), findsOneWidget);
    expect(find.textContaining('session live'), findsOneWidget);
  });

  testWidgets('long-press ends a live session after confirming', (
    tester,
  ) async {
    const node = RoomNode(name: 'laptop', online: true);
    final controller = await readyController(const [node]);
    final workspace = TerminalWorkspaceController(NoNetworkTerminalRepository());
    workspace.open(controller.hostFor(node));

    await tester.pumpWidget(wrap(controller, workspace: workspace));
    await tester.pumpAndSettle();

    await tester.longPress(find.text('laptop'));
    await tester.pumpAndSettle();

    expect(find.text('End session?'), findsOneWidget);
    await tester.tap(find.text('End session'));
    await tester.pumpAndSettle();

    expect(workspace.sessions, isEmpty);
    expect(find.byKey(const ValueKey('node-session-badge')), findsNothing);
  });

  testWidgets('cancelling the end-session dialog keeps the session', (
    tester,
  ) async {
    const node = RoomNode(name: 'laptop', online: true);
    final controller = await readyController(const [node]);
    final workspace = TerminalWorkspaceController(NoNetworkTerminalRepository());
    workspace.open(controller.hostFor(node));

    await tester.pumpWidget(wrap(controller, workspace: workspace));
    await tester.pumpAndSettle();

    await tester.longPress(find.text('laptop'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Cancel'));
    await tester.pumpAndSettle();

    expect(workspace.sessions, hasLength(1));
    expect(find.byKey(const ValueKey('node-session-badge')), findsOneWidget);
  });

  testWidgets('an empty room shows the add-a-node hint', (tester) async {
    final controller = await readyController(const []);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(find.textContaining('No nodes yet'), findsOneWidget);
  });

  testWidgets('the room menu offers Appearance, trusted keys, and lock',
      (tester) async {
    var appearanceOpened = 0;
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(
      wrap(controller, onAppearance: () => appearanceOpened += 1),
    );
    await tester.pumpAndSettle();

    await tester.tap(
      find.byWidgetPredicate((widget) => widget is PopupMenuButton),
    );
    await tester.pumpAndSettle();

    expect(find.text('Appearance'), findsOneWidget);
    expect(find.text('Trusted host keys'), findsOneWidget);
    expect(find.text('Diagnose'), findsNothing);
    expect(find.text('Room info'), findsNothing);
    expect(find.text('Lock'), findsOneWidget);
    expect(find.text('Disconnect'), findsOneWidget);
    expect(find.text('Saved machines'), findsNothing);

    await tester.tap(find.text('Appearance'));
    await tester.pumpAndSettle();

    expect(appearanceOpened, 1);
  });

  testWidgets('the room header shows the room, your identity and node counts', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
      RoomNode(name: 'nas', online: true),
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(controller));
    // No probe runs on mount, so nothing animates and the tree settles.
    await tester.pumpAndSettle();

    final header = find.byKey(const ValueKey('room-header'));
    expect(
      find.descendant(of: header, matching: find.text('ab12')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: header, matching: find.textContaining('you are meng')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: header, matching: find.text('3 nodes · 2 online')),
      findsOneWidget,
    );
    // The netcheck reading lives on the Room info page: no NAT / Relay /
    // External / RTT text, no loading caption, no spinner, no refresh glyph.
    for (final gone in [
      'NAT',
      'Relay',
      'relay',
      'External',
      'ms',
      'Checking NAT',
    ]) {
      expect(
        find.descendant(of: header, matching: find.textContaining(gone)),
        findsNothing,
      );
    }
    // Icon-less on the right: no chevron, no info icon.
    for (final icon in [
      Icons.chevron_right_rounded,
      Icons.info_outline_rounded,
      Icons.info_outline,
      Icons.info_rounded,
    ]) {
      expect(
        find.descendant(of: header, matching: find.byIcon(icon)),
        findsNothing,
      );
    }
    expect(find.byType(CircularProgressIndicator), findsNothing);
    expect(find.byIcon(Icons.travel_explore_rounded), findsNothing);
  });

  testWidgets('the summary line is singular for a one-node room', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: false),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(find.byKey(const ValueKey('room-header-summary')), findsOneWidget);
    expect(find.text('1 node · 0 online'), findsOneWidget);
  });

  testWidgets('tapping the room header opens Room info', (tester) async {
    var roomInfoOpened = 0;
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(
      wrap(controller, onRoomInfo: () => roomInfoOpened += 1),
    );
    await tester.pumpAndSettle();

    await tester.tap(find.byKey(const ValueKey('room-header-summary')));
    await tester.pumpAndSettle();
    expect(roomInfoOpened, 1);

    await tester.tap(find.text('ab12'));
    await tester.pumpAndSettle();
    expect(roomInfoOpened, 2);

    // No other entry point: no app-bar info icon.
    expect(find.byTooltip('Room info'), findsNothing);
    expect(find.byIcon(Icons.info_outline_rounded), findsNothing);
  });

  testWidgets('the room menu disconnects immediately when idle', (tester) async {
    var disconnects = 0;
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(
      wrap(controller, onDisconnect: () => disconnects += 1),
    );
    await tester.pumpAndSettle();

    await tester.tap(
      find.byWidgetPredicate((widget) => widget is PopupMenuButton),
    );
    await tester.pumpAndSettle();
    await tester.tap(find.text('Disconnect'));
    await tester.pumpAndSettle();

    // Nothing to lose, so no confirmation dialog.
    expect(find.text('Disconnect?'), findsNothing);
    expect(disconnects, 1);
  });

  testWidgets('disconnecting with a live session confirms first', (
    tester,
  ) async {
    const node = RoomNode(name: 'laptop', online: true);
    final controller = await readyController(const [node]);
    final workspace = TerminalWorkspaceController(NoNetworkTerminalRepository());
    workspace.open(controller.hostFor(node));
    var disconnects = 0;

    await tester.pumpWidget(
      wrap(
        controller,
        workspace: workspace,
        onDisconnect: () => disconnects += 1,
      ),
    );
    await tester.pumpAndSettle();

    Future<void> openDisconnectMenu() async {
      await tester.tap(
        find.byWidgetPredicate((widget) => widget is PopupMenuButton),
      );
      await tester.pumpAndSettle();
      await tester.tap(find.text('Disconnect'));
      await tester.pumpAndSettle();
    }

    await openDisconnectMenu();

    // A live session means the dialog warns before tearing it down.
    expect(find.text('Disconnect?'), findsOneWidget);
    expect(disconnects, 0);

    await tester.tap(find.text('Cancel'));
    await tester.pumpAndSettle();
    expect(disconnects, 0);
    expect(workspace.sessions, hasLength(1));

    await openDisconnectMenu();
    await tester.tap(find.widgetWithText(FilledButton, 'Disconnect'));
    await tester.pumpAndSettle();

    expect(disconnects, 1);
  });

  testWidgets('disconnecting with an open browser tab confirms first', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);
    final browser = BrowserWorkspaceController(
      startProxy: () async => throw StateError('no proxy in this test'),
    );
    addTearDown(browser.dispose);
    browser.newTab(url: 'http://box.tunn');
    var disconnects = 0;

    await tester.pumpWidget(
      wrap(controller, browser: browser, onDisconnect: () => disconnects += 1),
    );
    await tester.pumpAndSettle();

    await tester.tap(
      find.byWidgetPredicate((widget) => widget is PopupMenuButton),
    );
    await tester.pumpAndSettle();
    await tester.tap(find.text('Disconnect'));
    await tester.pumpAndSettle();

    expect(find.text('Disconnect?'), findsOneWidget);
    expect(disconnects, 0);
  });

  testWidgets('a node card carries no per-node NAT / edge toggle',
      (tester) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    // Neither the header nor a node card carries a NAT/edge affordance (it
    // lives on the Room info page); the Browser lives at the room level.
    expect(find.byIcon(Icons.travel_explore_rounded), findsNothing);
    expect(find.byIcon(Icons.folder_outlined), findsNothing);
    expect(find.byTooltip('Browser'), findsNothing);
    expect(find.byKey(const ValueKey('room-browser-entry')), findsOneWidget);
  });

  testWidgets(
      'a node card ellipsizes a long description and shows a trailing chevron',
      (tester) async {
    final controller = await readyController(const [
      RoomNode(
        name: 'gpu-box',
        online: true,
        platform: 'linux/amd64',
        note: 'A long description that runs on and on well past the second '
            'line, clipping mid-sentence without an ellipsis if unhandled',
      ),
      RoomNode(name: 'raspberry', online: false),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    final onlineCard = find.ancestor(
      of: find.text('gpu-box'),
      matching: find.byType(Card),
    );
    final description = tester.widget<Text>(
      find.descendant(
        of: onlineCard,
        matching: find.textContaining('linux/amd64'),
      ),
    );
    // The description caps at two lines and truncates cleanly with an ellipsis,
    // rather than hard-clipping mid-word.
    expect(description.maxLines, 2);
    expect(description.overflow, TextOverflow.ellipsis);

    // A tappable (online) node reads as a disclosure row.
    expect(
      find.descendant(
        of: onlineCard,
        matching: find.byIcon(Icons.chevron_right_rounded),
      ),
      findsOneWidget,
    );

    // An offline node opens nothing, so it carries no chevron.
    final offlineCard = find.ancestor(
      of: find.text('raspberry'),
      matching: find.byType(Card),
    );
    expect(
      find.descendant(
        of: offlineCard,
        matching: find.byIcon(Icons.chevron_right_rounded),
      ),
      findsNothing,
    );
  });

  testWidgets('the room-level Browser entry opens the browser', (tester) async {
    var opened = 0;
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(wrap(controller, onBrowser: () => opened += 1));
    await tester.pumpAndSettle();

    // The AppBar carries no Browser action: the room-level entry is the single
    // affordance.
    expect(
      find.descendant(
        of: find.byType(AppBar),
        matching: find.byTooltip('Browser'),
      ),
      findsNothing,
    );

    await tester.tap(find.byKey(const ValueKey('room-browser-entry')));
    await tester.pump();

    expect(opened, 1);
  });
}
