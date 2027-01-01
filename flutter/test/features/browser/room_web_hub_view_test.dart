import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_tab_switcher_sheet.dart';
import 'package:tunn_app/features/browser/presentation/widgets/room_web_hub_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import 'browser_widget_test_support.dart';

void main() {
  final theme = testBrowserTheme();

  Future<BrowserWorkspaceController> makeWorkspace({
    List<BrowserBookmark> bookmarks = const [],
    List<String> recents = const [],
    List<RoomNode> nodes = const [
      RoomNode(
        name: 'workstation-a',
        status: NodeStatus.online,
        platform: 'linux/amd64',
        relay: true,
      ),
      RoomNode(
        name: 'dev-laptop',
        status: NodeStatus.online,
        platform: 'darwin/arm64',
      ),
    ],
  }) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    if (bookmarks.isNotEmpty) {
      await storage.saveBookmarks(bookmarks);
    }
    if (recents.isNotEmpty) {
      await storage.saveRecents(recents);
    }
    final workspace = BrowserWorkspaceController(
      startProxy: () async => testSocksEndpoint,
      storage: storage,
    );
    workspace.updateNodes(nodes);
    await workspace.loadPersisted();
    addTearDown(workspace.dispose);
    return workspace;
  }

  Widget wrapHub(
    BrowserWorkspaceController workspace, {
    VoidCallback? onOpenBrowser,
    bool focusAddress = false,
    VoidCallback? onFocusAddressConsumed,
  }) => MaterialApp(
    theme: theme,
    home: Scaffold(
      body: SingleChildScrollView(
        child: RoomWebHubView(
          workspace: workspace,
          onOpenBrowser: onOpenBrowser ?? () {},
          focusAddress: focusAddress,
          onFocusAddressConsumed: onFocusAddressConsumed,
        ),
      ),
    ),
  );

  testWidgets('renders empty state when tabs, bookmarks, and recents are empty', (
    tester,
  ) async {
    final workspace = await makeWorkspace();
    await tester.pumpWidget(wrapHub(workspace));

    expect(find.byKey(const ValueKey('room-web-hub-view')), findsOneWidget);
    expect(find.text('No open web tabs'), findsOneWidget);
    expect(
      find.textContaining('Enter a *.tunn:<port> address above'),
      findsOneWidget,
    );
    expect(find.text('OPEN TABS'), findsNothing);
    expect(find.text('BOOKMARKS'), findsNothing);
    expect(find.text('RECENT'), findsNothing);
  });

  testWidgets(
    'address input submits normalized URL, clears & unfocuses, and Clear button resets input while keeping focus',
    (tester) async {
      final workspace = await makeWorkspace();
      var browserOpens = 0;

      await tester.pumpWidget(
        wrapHub(workspace, onOpenBrowser: () => browserOpens++),
      );

      final inputFinder = find.byKey(const ValueKey('room-web-address-input'));
      expect(find.byKey(const ValueKey('hub-exit-badge')), findsOneWidget);

      await tester.enterText(inputFinder, '   ');
      await tester.testTextInput.receiveAction(TextInputAction.go);
      await tester.pump();
      expect(browserOpens, 0);
      expect(workspace.tabCount, 0);

      await tester.enterText(inputFinder, 'workstation-a:5173');
      await tester.pump();
      expect(find.byKey(const ValueKey('hub-exit-badge')), findsNothing);
      await tester.tap(find.byTooltip('Clear'));
      await tester.pump();
      expect(tester.widget<TextField>(inputFinder).controller!.text, isEmpty);
      expect(tester.widget<TextField>(inputFinder).focusNode!.hasFocus, isTrue);
      expect(find.byKey(const ValueKey('hub-exit-badge')), findsOneWidget);

      await tester.enterText(inputFinder, 'workstation-a:3000');
      await tester.testTextInput.receiveAction(TextInputAction.go);
      await tester.pump();

      expect(browserOpens, 1);
      expect(workspace.tabCount, 1);
      expect(workspace.activeTab?.url, 'http://workstation-a.tunn:3000');
      expect(tester.widget<TextField>(inputFinder).controller!.text, isEmpty);
      expect(
        tester.widget<TextField>(inputFinder).focusNode!.hasFocus,
        isFalse,
      );
      expect(find.text('No open web tabs'), findsNothing);
      expect(find.text('OPEN TABS'), findsOneWidget);
    },
  );

  testWidgets(
    'exit-node badge shows direct/active icon, opens NetworkSheet without diagnostics, updates exit, and survives scrim dismiss',
    (tester) async {
      final workspace = await makeWorkspace();

      await tester.pumpWidget(wrapHub(workspace));

      final badge = find.byKey(const ValueKey('hub-exit-badge'));
      expect(badge, findsOneWidget);
      expect(find.descendant(of: badge, matching: find.byType(Text)), findsNothing);
      expect(
        find.descendant(
          of: badge,
          matching: find.byIcon(Icons.outbound_outlined),
        ),
        findsOneWidget,
      );
      expect(
        tester
            .widget<Tooltip>(
              find.descendant(of: badge, matching: find.byType(Tooltip)),
            )
            .message,
        'Direct',
      );

      await tester.tap(badge);
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('network-sheet-diagnostics')),
        findsNothing,
      );

      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(const ValueKey('exit-option-workstation-a')));
      await tester.pumpAndSettle();
      expect(workspace.exitNodeName, 'workstation-a');

      await tester.tapAt(const Offset(10, 10));
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsNothing);

      final activeIcon = tester.widget<Icon>(
        find.descendant(of: badge, matching: find.byType(Icon)),
      );
      expect(activeIcon.icon, Icons.outbound_rounded);
      expect(activeIcon.color, theme.colorScheme.primary);
      expect(
        tester
            .widget<Tooltip>(
              find.descendant(of: badge, matching: find.byType(Tooltip)),
            )
            .message,
        'Exit: workstation-a',
      );

      // Reopen & dismiss on scrim keeps active exit node.
      await tester.tap(badge);
      await tester.pumpAndSettle();
      await tester.tapAt(const Offset(10, 10));
      await tester.pumpAndSettle();
      expect(workspace.exitNodeName, 'workstation-a');
    },
  );

  testWidgets(
    'Open tabs switches active tab, closes a single tab, and shows Close all only when >1 tab',
    (tester) async {
      final workspace = await makeWorkspace();
      final tab0 = workspace.newTab(url: 'http://workstation-a.tunn:3000');
      final tab1 = workspace.newTab(url: 'http://dev-laptop.tunn:8080');
      var browserOpens = 0;

      await tester.pumpWidget(
        wrapHub(workspace, onOpenBrowser: () => browserOpens++),
      );

      expect(find.text('OPEN TABS'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('room-web-close-all-tabs')),
        findsOneWidget,
      );

      expect(workspace.activeTab?.id, tab1.id);
      await tester.tap(find.byKey(ValueKey('room-web-tab:${tab0.id}')));
      await tester.pump();
      expect(workspace.activeTab?.id, tab0.id);
      expect(browserOpens, 1);

      await tester.tap(
        find.descendant(
          of: find.byKey(ValueKey('room-web-tab:${tab1.id}')),
          matching: find.byTooltip('Close tab'),
        ),
      );
      await tester.pump();
      expect(workspace.tabCount, 1);
      expect(
        find.byKey(const ValueKey('room-web-close-all-tabs')),
        findsNothing,
      );

      workspace.newTab(url: 'http://dev-laptop.tunn:4000');
      await tester.pump();
      await tester.tap(find.byKey(const ValueKey('room-web-close-all-tabs')));
      await tester.pump();
      expect(workspace.tabCount, 0);
      expect(find.text('OPEN TABS'), findsNothing);
      expect(find.text('No open web tabs'), findsOneWidget);
    },
  );

  testWidgets(
    'Bookmark Slot Ownership: reuses live slot across sub-path, deduplicates Open tabs, edits, and demotes on remove',
    (tester) async {
      final now = DateTime.utc(2026, 12, 26);
      final workspace = await makeWorkspace(
        bookmarks: [
          BrowserBookmark(
            url: 'http://workstation-a.tunn:3001/',
            title: 'Grafana',
            createdAt: now,
          ),
          BrowserBookmark(
            url: 'http://dev-laptop.tunn:6006',
            title: 'Storybook',
            createdAt: now,
          ),
        ],
      );
      final boundTab = workspace.newTab(
        url: 'http://workstation-a.tunn:3001/d/alerts',
        bookmarkUrl: 'http://workstation-a.tunn:3001/',
      );
      final tempTab = workspace.newTab(url: 'http://dev-laptop.tunn:9000');

      var browserOpens = 0;
      await tester.pumpWidget(
        wrapHub(workspace, onOpenBrowser: () => browserOpens++),
      );

      expect(find.byKey(ValueKey('room-web-tab:${boundTab.id}')), findsNothing);
      expect(find.byKey(ValueKey('room-web-tab:${tempTab.id}')), findsOneWidget);
      expect(
        find.byKey(
          const ValueKey('bookmark-active-dot:http://workstation-a.tunn:3001/'),
        ),
        findsOneWidget,
      );
      expect(
        find.byKey(
          const ValueKey('bookmark-close-tab:http://workstation-a.tunn:3001/'),
        ),
        findsOneWidget,
      );
      expect(find.text('workstation-a:3001/d/alerts'), findsOneWidget);

      await tester.tap(find.text('Grafana'));
      await tester.pump();
      expect(browserOpens, 1);
      expect(workspace.tabCount, 2);
      expect(workspace.activeTab?.id, boundTab.id);
      expect(boundTab.standalone, isTrue);

      await tester.tap(find.text('Storybook'));
      await tester.pump();
      expect(browserOpens, 2);
      expect(workspace.tabCount, 3);
      expect(workspace.activeTab?.bookmarkUrl, 'http://dev-laptop.tunn:6006');
      expect(
        find.byKey(ValueKey('room-web-tab:${workspace.activeTab!.id}')),
        findsNothing,
      );

      // Edit Storybook bookmark title via menu.
      await tester.tap(
        find.byKey(const ValueKey('bookmark-menu:http://dev-laptop.tunn:6006')),
      );
      await tester.pumpAndSettle();
      await tester.tap(find.text('Edit'));
      await tester.pumpAndSettle();
      final sheetFields = find.descendant(
        of: find.byType(BottomSheet),
        matching: find.byType(TextField),
      );
      await tester.enterText(sheetFields.first, 'UI Kit');
      await tester.tap(find.widgetWithText(FilledButton, 'Save'));
      await tester.pumpAndSettle();
      expect(find.text('UI Kit'), findsOneWidget);
      expect(find.text('Storybook'), findsNothing);

      // Remove Grafana bookmark -> demotes live boundTab back to Open tabs.
      await tester.tap(
        find.byKey(
          const ValueKey('bookmark-menu:http://workstation-a.tunn:3001/'),
        ),
      );
      await tester.pumpAndSettle();
      await tester.tap(find.text('Remove'));
      await tester.pumpAndSettle();
      expect(find.text('Grafana'), findsNothing);
      expect(boundTab.bookmarkUrl, isNull);
      expect(find.byKey(ValueKey('room-web-tab:${boundTab.id}')), findsOneWidget);
    },
  );

  testWidgets('Recents open in new tab, remove single item, and Clear all', (
    tester,
  ) async {
    final workspace = await makeWorkspace(
      recents: const [
        'http://workstation-a.tunn:5173/docs',
        'http://dev-laptop.tunn:4000/api',
      ],
    );
    var browserOpens = 0;

    await tester.pumpWidget(
      wrapHub(workspace, onOpenBrowser: () => browserOpens++),
    );

    expect(find.text('RECENT'), findsOneWidget);
    await tester.tap(find.text('workstation-a:5173/docs'));
    await tester.pump();
    expect(browserOpens, 1);
    expect(workspace.tabCount, 1);

    await tester.tap(
      find.descendant(
        of: find.byKey(const ValueKey('recent-http://dev-laptop.tunn:4000/api')),
        matching: find.byTooltip('Remove recent'),
      ),
    );
    await tester.pump();
    expect(find.text('dev-laptop:4000/api'), findsNothing);

    await tester.tap(find.byKey(const ValueKey('room-web-clear-recents')));
    await tester.pump();
    expect(workspace.libraryState.recentUrls, isEmpty);
    expect(find.text('RECENT'), findsNothing);
  });

  testWidgets(
    'focusAddress focuses on mount and when transitioning false -> true',
    (tester) async {
      final workspace = await makeWorkspace();
      var consumed = 0;

      await tester.pumpWidget(
        wrapHub(
          workspace,
          focusAddress: true,
          onFocusAddressConsumed: () => consumed++,
        ),
      );
      await tester.pump();
      final inputFinder = find.byKey(const ValueKey('room-web-address-input'));
      expect(consumed, 1);
      expect(tester.widget<TextField>(inputFinder).focusNode!.hasFocus, isTrue);

      var focusAddress = false;
      late StateSetter setHostState;
      await tester.pumpWidget(
        StatefulBuilder(
          builder: (context, setState) {
            setHostState = setState;
            return wrapHub(
              workspace,
              focusAddress: focusAddress,
              onFocusAddressConsumed: () => consumed++,
            );
          },
        ),
      );
      await tester.pump();
      tester.widget<TextField>(inputFinder).focusNode!.unfocus();
      await tester.pump();
      expect(
        tester.widget<TextField>(inputFinder).focusNode!.hasFocus,
        isFalse,
      );
      setHostState(() => focusAddress = true);
      await tester.pump();
      await tester.pump();
      expect(consumed, 2);
      expect(tester.widget<TextField>(inputFinder).focusNode!.hasFocus, isTrue);
    },
  );

  testWidgets(
    'TabSwitcherSheet separates active Bookmark slots (with Bookmark badge) from temporary Open tabs',
    (tester) async {
      final workspace = await makeWorkspace(
        bookmarks: [
          BrowserBookmark(
            url: 'http://dashboard.tunn:8080',
            title: 'Dashboard',
            createdAt: DateTime.utc(2026, 12, 26),
          ),
        ],
      );
      final bmTab = workspace.newTab(
        url: 'http://dashboard.tunn:8080/tasks/123',
        bookmarkUrl: 'http://dashboard.tunn:8080',
      );
      final tmpTab = workspace.newTab(url: 'http://build-01.tunn:5173/preview');

      await tester.pumpWidget(
        MaterialApp(
          theme: theme,
          home: Scaffold(body: TabSwitcherSheet(workspace: workspace)),
        ),
      );

      expect(find.text('BOOKMARKS'), findsOneWidget);
      expect(find.text('OPEN TABS'), findsOneWidget);
      expect(
        find.byKey(ValueKey('tab-bookmark-badge-${bmTab.id}')),
        findsOneWidget,
      );
      expect(
        find.byKey(ValueKey('tab-bookmark-badge-${tmpTab.id}')),
        findsNothing,
      );
      expect(find.text('Dashboard'), findsOneWidget);
      expect(find.text('dashboard.tunn:8080/tasks/123'), findsOneWidget);
      expect(find.text('build-01.tunn:5173/preview'), findsOneWidget);
      // Duplicate New tab row was removed from TabSwitcherSheet.
      expect(find.text('New tab'), findsNothing);
    },
  );

  testWidgets(
    'excludes bookmarked URLs (including stale persisted recents and opened bookmarks) from RECENT and hides header when empty',
    (tester) async {
      final now = DateTime.utc(2026, 12, 28);
      final workspace = await makeWorkspace(
        bookmarks: [
          BrowserBookmark(
            url: 'http://node-a.tunn:8765',
            title: 'Dashboard',
            createdAt: now,
          ),
          BrowserBookmark(
            url: 'http://dev-1.tunn:5173',
            title: 'Preview',
            createdAt: now,
          ),
        ],
        recents: const [
          'http://node-a.tunn:8765/',
          'HTTP://DEV-1.TUNN:5173',
        ],
        nodes: const [
          RoomNode(name: 'node-a', status: NodeStatus.online),
          RoomNode(name: 'dev-1', status: NodeStatus.online),
        ],
      );

      var browserOpens = 0;
      await tester.pumpWidget(
        wrapHub(workspace, onOpenBrowser: () => browserOpens++),
      );

      expect(find.text('BOOKMARKS'), findsOneWidget);
      expect(find.text('RECENT'), findsNothing);
      expect(workspace.libraryState.recentUrls, isEmpty);

      // Tapping a bookmark opens it without adding it to RECENT.
      await tester.tap(find.text('Dashboard'));
      await tester.pump();
      expect(browserOpens, 1);
      expect(find.text('RECENT'), findsNothing);
      expect(workspace.libraryState.recentUrls, isEmpty);
    },
  );

  testWidgets(
    'keeps non-bookmarked recents (including bookmarked-host sub-paths) under RECENT while hiding bookmarked URLs',
    (tester) async {
      final now = DateTime.utc(2026, 12, 28);
      final workspace = await makeWorkspace(
        bookmarks: [
          BrowserBookmark(
            url: 'http://node-a.tunn:8765',
            title: 'Dashboard',
            createdAt: now,
          ),
        ],
        recents: const [
          'http://node-a.tunn:8765/',
          'http://node-a.tunn:8765/tasks/123',
          'http://box.tunn:3000/docs',
        ],
        nodes: const [
          RoomNode(name: 'node-a', status: NodeStatus.online),
          RoomNode(name: 'box', status: NodeStatus.online),
        ],
      );

      await tester.pumpWidget(wrapHub(workspace));

      expect(find.text('BOOKMARKS'), findsOneWidget);
      expect(find.text('RECENT'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('recent-http://node-a.tunn:8765/')),
        findsNothing,
      );
      expect(
        find.byKey(const ValueKey('recent-http://node-a.tunn:8765/tasks/123')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('recent-http://box.tunn:3000/docs')),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'compacts single-label *.tunn URLs case-insensitively and leaves bare .tunn and multi-label a.b.tunn intact',
    (tester) async {
      final workspace = await makeWorkspace(
        recents: const [
          'HTTP://WORKSTATION-A.TUNN:5173/app',
          'http://a.b.tunn:3000/nested',
          'http://.tunn:4000',
        ],
      );
      workspace.newTab(url: 'HTTP://DEV-LAPTOP.TUNN:8080/dash');
      workspace.newTab(url: 'http://a.b.tunn:9000/page');
      workspace.newTab(url: 'http://.tunn:9001');

      await tester.pumpWidget(wrapHub(workspace));

      // Single-label uppercase .TUNN tab title and subtitle are compacted.
      expect(find.text('dev-laptop'), findsOneWidget);
      expect(find.text('dev-laptop:8080/dash'), findsOneWidget);
      expect(find.text('workstation-a:5173/app'), findsOneWidget);

      // Multi-label and bare .tunn hosts are not stripped.
      expect(find.text('a.b.tunn'), findsOneWidget);
      expect(find.text('a.b.tunn:9000/page'), findsOneWidget);
      expect(find.text('a.b.tunn:3000/nested'), findsOneWidget);
      expect(find.text('.tunn'), findsOneWidget);
      expect(find.text('.tunn:9001'), findsOneWidget);
      expect(find.text('.tunn:4000'), findsOneWidget);
    },
  );
}
