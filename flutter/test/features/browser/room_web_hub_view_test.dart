import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_tab_switcher_sheet.dart';
import 'package:tunn_app/features/browser/presentation/widgets/room_web_hub_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

void main() {
  const palette = AppPalette.catppuccin;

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
      startProxy: () async => const TunnSocksEndpoint(addr: '127.0.0.1:43210'),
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
    bool isActive = true,
    bool focusAddress = false,
    VoidCallback? onFocusAddressConsumed,
  }) {
    return MaterialApp(
      theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
      home: Scaffold(
        body: SingleChildScrollView(
          child: RoomWebHubView(
            workspace: workspace,
            onOpenBrowser: onOpenBrowser ?? () {},
            isActive: isActive,
            focusAddress: focusAddress,
            onFocusAddressConsumed: onFocusAddressConsumed,
          ),
        ),
      ),
    );
  }

  testWidgets('renders empty state when tabs, bookmarks, and recents are empty', (
    tester,
  ) async {
    final workspace = await makeWorkspace();
    await tester.pumpWidget(wrapHub(workspace));
    await tester.pumpAndSettle();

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
      await tester.pumpAndSettle();

      final inputFinder = find.byKey(const ValueKey('room-web-address-input'));
      expect(find.byKey(const ValueKey('hub-exit-badge')), findsOneWidget);

      // Empty / whitespace submission is a no-op.
      await tester.enterText(inputFinder, '   ');
      await tester.testTextInput.receiveAction(TextInputAction.go);
      await tester.pump();
      expect(browserOpens, 0);
      expect(workspace.tabCount, 0);

      // Clear button appears when text is non-empty and clears while keeping focus.
      await tester.enterText(inputFinder, 'workstation-a:5173');
      await tester.pump();
      expect(find.byKey(const ValueKey('hub-exit-badge')), findsNothing);
      await tester.tap(find.byTooltip('Clear'));
      await tester.pump();
      expect(tester.widget<TextField>(inputFinder).controller!.text, isEmpty);
      expect(
        tester.widget<TextField>(inputFinder).focusNode!.hasFocus,
        isTrue,
      );
      expect(find.byKey(const ValueKey('hub-exit-badge')), findsOneWidget);

      // Submitting a bare known-node address opens a normalized .tunn tab.
      await tester.enterText(inputFinder, 'workstation-a:3000');
      await tester.testTextInput.receiveAction(TextInputAction.go);
      await tester.pumpAndSettle();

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
    'exit-node badge opens NetworkSheet without diagnostics and updates exit selection',
    (tester) async {
      final workspace = await makeWorkspace();

      await tester.pumpWidget(wrapHub(workspace));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(const ValueKey('hub-exit-badge')));
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('network-sheet-diagnostics')),
        findsNothing,
      );
      expect(find.text('Network diagnostics'), findsNothing);

      // Select exit node.
      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(const ValueKey('exit-option-workstation-a')));
      await tester.pumpAndSettle();
      expect(workspace.exitNodeName, 'workstation-a');

      // Dismiss sheet cleanly.
      await tester.tapAt(const Offset(10, 10));
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsNothing);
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
      await tester.pumpAndSettle();

      expect(find.text('OPEN TABS'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('room-web-close-all-tabs')),
        findsOneWidget,
      );

      // Tapping an inactive tab switches to it and opens Browser.
      expect(workspace.activeTab?.id, tab1.id);
      await tester.tap(find.byKey(ValueKey('room-web-tab:${tab0.id}')));
      await tester.pumpAndSettle();
      expect(workspace.activeTab?.id, tab0.id);
      expect(browserOpens, 1);

      // Closing one tab hides "Close all" once only 1 tab remains.
      await tester.tap(
        find.descendant(
          of: find.byKey(ValueKey('room-web-tab:${tab1.id}')),
          matching: find.byTooltip('Close tab'),
        ),
      );
      await tester.pumpAndSettle();
      expect(workspace.tabCount, 1);
      expect(
        find.byKey(const ValueKey('room-web-close-all-tabs')),
        findsNothing,
      );

      // Open a second tab again and tap "Close all".
      workspace.newTab(url: 'http://dev-laptop.tunn:4000');
      await tester.pumpAndSettle();
      expect(
        find.byKey(const ValueKey('room-web-close-all-tabs')),
        findsOneWidget,
      );
      await tester.tap(find.byKey(const ValueKey('room-web-close-all-tabs')));
      await tester.pumpAndSettle();
      expect(workspace.tabCount, 0);
      expect(find.text('OPEN TABS'), findsNothing);
      expect(find.text('No open web tabs'), findsOneWidget);
    },
  );

  testWidgets(
    'Bookmark Slot Ownership: reuses live slot across sub-path, deduplicates Open tabs, closes live slot, edits, and demotes on remove',
    (tester) async {
      final now = DateTime.utc(2026, 12, 26);
      final workspace = await makeWorkspace(
        bookmarks: [
          BrowserBookmark(
            url: 'http://workstation-a.tunn:3001/',
            title: 'Grafana',
            createdAt: now,
            standalone: true,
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
      expect(boundTab.standalone, isFalse);

      var browserOpens = 0;
      await tester.pumpWidget(
        wrapHub(workspace, onOpenBrowser: () => browserOpens++),
      );
      await tester.pumpAndSettle();

      // Visual deduplication: boundTab is NOT duplicated in Open tabs; only tempTab appears there.
      expect(find.byKey(ValueKey('room-web-tab:${boundTab.id}')), findsNothing);
      expect(find.byKey(ValueKey('room-web-tab:${tempTab.id}')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('bookmark-active-dot:http://workstation-a.tunn:3001/')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('bookmark-close-tab:http://workstation-a.tunn:3001/')),
        findsOneWidget,
      );
      expect(find.text('workstation-a:3001/d/alerts'), findsOneWidget);

      // 1. Tapping Grafana switches to boundTab preserving /d/alerts and syncs standalone.
      await tester.tap(find.text('Grafana'));
      await tester.pumpAndSettle();
      expect(browserOpens, 1);
      expect(workspace.tabCount, 2);
      expect(workspace.activeTab?.id, boundTab.id);
      expect(boundTab.url, 'http://workstation-a.tunn:3001/d/alerts');
      expect(boundTab.standalone, isTrue);

      // 2. Tapping Storybook has no live slot -> opens a new bound tab (deduped from Open tabs).
      await tester.tap(find.text('Storybook'));
      await tester.pumpAndSettle();
      expect(browserOpens, 2);
      expect(workspace.tabCount, 3);
      expect(workspace.activeTab?.url, 'http://dev-laptop.tunn:6006');
      expect(
        workspace.activeTab?.bookmarkUrl,
        'http://dev-laptop.tunn:6006',
      );
      expect(find.byKey(ValueKey('room-web-tab:${workspace.activeTab!.id}')), findsNothing);

      // 3. Edit Storybook bookmark title via menu.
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
      expect(sheetFields, findsNWidgets(2));
      await tester.enterText(sheetFields.first, 'UI Kit');
      await tester.tap(find.widgetWithText(FilledButton, 'Save'));
      await tester.pumpAndSettle();
      expect(find.text('UI Kit'), findsOneWidget);
      expect(find.text('Storybook'), findsNothing);

      // 4. Remove Grafana bookmark via menu -> demotes live boundTab back to Open tabs without closing it.
      await tester.tap(
        find.byKey(
          const ValueKey('bookmark-menu:http://workstation-a.tunn:3001/'),
        ),
      );
      await tester.pumpAndSettle();
      await tester.tap(find.text('Remove'));
      await tester.pumpAndSettle();
      expect(find.text('Grafana'), findsNothing);
      expect(workspace.libraryState.bookmarks, hasLength(1));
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
    await tester.pumpAndSettle();

    expect(find.text('RECENT'), findsOneWidget);
    expect(find.text('workstation-a:5173/docs'), findsOneWidget);
    expect(find.text('dev-laptop:4000/api'), findsOneWidget);

    // Tap recent -> opens in new tab & invokes onOpenBrowser.
    await tester.tap(find.text('workstation-a:5173/docs'));
    await tester.pumpAndSettle();
    expect(browserOpens, 1);
    expect(workspace.tabCount, 1);
    expect(workspace.activeTab?.url, 'http://workstation-a.tunn:5173/docs');

    // Remove a single recent item.
    await tester.tap(
      find.descendant(
        of: find.byKey(const ValueKey('recent-http://dev-laptop.tunn:4000/api')),
        matching: find.byTooltip('Remove recent'),
      ),
    );
    await tester.pumpAndSettle();
    expect(find.text('dev-laptop:4000/api'), findsNothing);
    expect(workspace.libraryState.recentUrls, [
      'http://workstation-a.tunn:5173/docs',
    ]);

    // Clear all recents.
    await tester.tap(find.byKey(const ValueKey('room-web-clear-recents')));
    await tester.pumpAndSettle();
    expect(workspace.libraryState.recentUrls, isEmpty);
    expect(find.text('RECENT'), findsNothing);
  });

  testWidgets(
    'focusAddress focuses on mount and on update, and isActive=false unfocuses and defers focus until active',
    (tester) async {
      final workspace = await makeWorkspace();
      var consumed = 0;

      // 1. Mount with focusAddress=true -> focuses immediately on first frame.
      await tester.pumpWidget(
        wrapHub(
          workspace,
          focusAddress: true,
          onFocusAddressConsumed: () => consumed++,
        ),
      );
      await tester.pumpAndSettle();
      final inputFinder = find.byKey(const ValueKey('room-web-address-input'));
      expect(consumed, 1);
      expect(tester.widget<TextField>(inputFinder).focusNode!.hasFocus, isTrue);

      // 2. Switching isActive -> false unfocuses the input cleanly.
      var isActive = false;
      var focusAddress = false;
      late StateSetter setHostState;
      await tester.pumpWidget(
        StatefulBuilder(
          builder: (context, setState) {
            setHostState = setState;
            return wrapHub(
              workspace,
              isActive: isActive,
              focusAddress: focusAddress,
              onFocusAddressConsumed: () => consumed++,
            );
          },
        ),
      );
      await tester.pumpAndSettle();
      expect(
        tester.widget<TextField>(inputFinder).focusNode!.hasFocus,
        isFalse,
      );

      // 3. Setting focusAddress=true while inactive does NOT focus or consume.
      setHostState(() => focusAddress = true);
      await tester.pumpAndSettle();
      expect(consumed, 1);
      expect(
        tester.widget<TextField>(inputFinder).focusNode!.hasFocus,
        isFalse,
      );

      // 4. Becoming active consumes focusAddress and focuses the input.
      setHostState(() => isActive = true);
      await tester.pumpAndSettle();
      expect(consumed, 2);
      expect(tester.widget<TextField>(inputFinder).focusNode!.hasFocus, isTrue);

      // 5. Transitioning focusAddress false -> true while already active focuses again.
      setHostState(() => focusAddress = false);
      await tester.pump();
      tester.widget<TextField>(inputFinder).focusNode!.unfocus();
      await tester.pump();
      expect(
        tester.widget<TextField>(inputFinder).focusNode!.hasFocus,
        isFalse,
      );
      setHostState(() => focusAddress = true);
      await tester.pumpAndSettle();
      expect(consumed, 3);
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
          theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
          home: Scaffold(
            body: TabSwitcherSheet(workspace: workspace),
          ),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.text('BOOKMARKS'), findsOneWidget);
      expect(find.text('OPEN TABS'), findsOneWidget);
      expect(find.byKey(ValueKey('tab-bookmark-badge-${bmTab.id}')), findsOneWidget);
      expect(find.byKey(ValueKey('tab-bookmark-badge-${tmpTab.id}')), findsNothing);
      expect(find.text('Dashboard'), findsOneWidget);
      expect(find.text('dashboard.tunn:8080/tasks/123'), findsOneWidget);
      expect(find.text('build-01.tunn:5173/preview'), findsOneWidget);
    },
  );
}
