import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_hub_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/test_doubles.dart';
import 'browser_test_support.dart';

void main() {
  late FakeBrowserDriverFactory factory;

  setUp(() => factory = FakeBrowserDriverFactory());
  tearDown(() => factory.disposeAll());

  BrowserWorkspaceController createWorkspace({
    Future<TunnSocksEndpoint> Function()? startProxy,
    BrowserStorageRepository? storage,
    List<RoomNode> nodes = const <RoomNode>[],
  }) {
    final controller = BrowserWorkspaceController(
      startProxy: startProxy ?? () async => testSocksEndpoint,
      createDriver: factory.call,
      storage: storage,
    );
    controller.updateNodes(nodes);
    addTearDown(controller.dispose);
    return controller;
  }

  Future<RoomController> createRoom(List<RoomNode> nodes) async {
    final controller = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: RoomInfo(room: 'ab12', self: 'meng', nodes: nodes),
      ),
    );
    await controller.init();
    return controller;
  }

  Widget wrap({
    required BrowserWorkspaceController workspace,
    required RoomController roomController,
    VoidCallback? onOpenBrowser,
    bool focusAddress = false,
    VoidCallback? onAddressFocused,
  }) {
    final terminalWorkspace = TerminalWorkspaceController(
      NoNetworkTerminalRepository(),
    );
    addTearDown(terminalWorkspace.dispose);
    return MaterialApp(
      theme: AppTheme.build(
        brightness: Brightness.dark,
        palette: AppPalette.catppuccin,
      ),
      home: BrowserHubPage(
        workspace: workspace,
        roomController: roomController,
        hasOpenWork: () =>
            terminalWorkspace.sessions.isNotEmpty || workspace.tabCount > 0,
        palette: AppPalette.catppuccin,
        onOpenBrowser: onOpenBrowser ?? () {},
        onOpenAppearance: () {},
        onLock: () {},
        onDisconnect: () {},
        focusAddress: focusAddress,
        onAddressFocused: onAddressFocused,
      ),
    );
  }

  testWidgets('renders address input, online nodes, and empty hints without starting proxy', (
    tester,
  ) async {
    var proxyStarts = 0;
    const nodes = [
      RoomNode(name: 'laptop', online: true, platform: 'darwin/arm64'),
      RoomNode(name: 'offline-box', online: false, platform: 'linux/amd64'),
    ];
    final ws = createWorkspace(
      startProxy: () async {
        proxyStarts += 1;
        return testSocksEndpoint;
      },
      nodes: nodes,
    );
    final room = await createRoom(nodes);

    await tester.pumpWidget(wrap(workspace: ws, roomController: room));
    await tester.pumpAndSettle();

    expect(proxyStarts, 0);
    expect(find.byKey(const ValueKey('browser-hub-address-input')), findsOneWidget);
    expect(find.text('OPEN TABS'), findsNothing);
    expect(find.text('BOOKMARKS'), findsNothing);
    expect(find.text('SHORTCUTS'), findsOneWidget);
    expect(find.text('laptop'), findsOneWidget);
    expect(find.text('laptop.tunn:<port>'), findsOneWidget);
    expect(find.text('offline-box'), findsNothing);
    expect(find.text('RECENT'), findsOneWidget);
    expect(
      find.text('Nothing yet — type an address above or pick a shortcut.'),
      findsOneWidget,
    );
  });

  testWidgets('shows empty nodes hint when no nodes are online', (tester) async {
    const nodes = [RoomNode(name: 'gpu', online: false)];
    final ws = createWorkspace(nodes: nodes);
    final room = await createRoom(nodes);

    await tester.pumpWidget(wrap(workspace: ws, roomController: room));
    await tester.pumpAndSettle();

    expect(find.text('No nodes are online in this room yet.'), findsOneWidget);
  });

  testWidgets('submitting an address normalizes bare node names, clears input, and opens Browser', (
    tester,
  ) async {
    var opened = 0;
    const nodes = [RoomNode(name: 'laptop', online: true)];
    final ws = createWorkspace(nodes: nodes);
    final room = await createRoom(nodes);

    await tester.pumpWidget(
      wrap(
        workspace: ws,
        roomController: room,
        onOpenBrowser: () => opened += 1,
      ),
    );
    await tester.pumpAndSettle();

    final inputFinder = find.byKey(const ValueKey('browser-hub-address-input'));
    await tester.enterText(inputFinder, 'laptop:5173');
    await tester.testTextInput.receiveAction(TextInputAction.go);
    await tester.pumpAndSettle();

    expect(opened, 1);
    expect(ws.activeTab?.url, 'http://laptop.tunn:5173');
    expect(tester.widget<TextField>(inputFinder).controller!.text, isEmpty);
    expect(tester.widget<TextField>(inputFinder).focusNode!.hasFocus, isFalse);
  });

  testWidgets('open tabs section lists tabs, resumes on tap, closes single tab, and closes all', (
    tester,
  ) async {
    var opened = 0;
    final ws = createWorkspace();
    final room = await createRoom(const []);
    final tab1 = ws.newTab(url: 'http://alpha.tunn:3000');
    final tab2 = ws.newTab(url: 'http://beta.tunn:8080');
    expect(ws.activeTab?.id, tab2.id);

    await tester.pumpWidget(
      wrap(
        workspace: ws,
        roomController: room,
        onOpenBrowser: () => opened += 1,
      ),
    );
    await tester.pumpAndSettle();

    expect(find.text('OPEN TABS'), findsOneWidget);
    expect(find.byKey(ValueKey('browser-hub-tab:${tab1.id}')), findsOneWidget);
    expect(find.byKey(ValueKey('browser-hub-tab:${tab2.id}')), findsOneWidget);
    expect(find.byKey(const ValueKey('browser-hub-close-all-tabs')), findsOneWidget);

    // Tapping an inactive tab selects it and opens BrowserPage.
    await tester.tap(find.byKey(ValueKey('browser-hub-tab:${tab1.id}')));
    await tester.pumpAndSettle();
    expect(ws.activeTab?.id, tab1.id);
    expect(opened, 1);

    // Closing one tab removes it and hides Close all (only 1 tab left).
    final closeFirst = find.descendant(
      of: find.byKey(ValueKey('browser-hub-tab:${tab1.id}')),
      matching: find.byTooltip('Close tab'),
    );
    await tester.tap(closeFirst);
    await tester.pumpAndSettle();
    expect(ws.tabCount, 1);
    expect(find.byKey(ValueKey('browser-hub-tab:${tab1.id}')), findsNothing);
    expect(find.byKey(const ValueKey('browser-hub-close-all-tabs')), findsNothing);

    // Add another tab, then tap Close all.
    ws.newTab(url: 'http://gamma.tunn:9000');
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('browser-hub-close-all-tabs')), findsOneWidget);

    await tester.tap(find.byKey(const ValueKey('browser-hub-close-all-tabs')));
    await tester.pumpAndSettle();
    expect(ws.tabs, isEmpty);
    expect(find.text('OPEN TABS'), findsNothing);
  });

  testWidgets('bookmarks section opens, edits, and removes bookmarks', (
    tester,
  ) async {
    var opened = 0;
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveBookmarks([
      BrowserBookmark(
        url: 'http://box.tunn:3000',
        title: 'Box Dev',
        createdAt: DateTime.utc(2026),
        standalone: true,
      ),
    ]);
    final ws = createWorkspace(storage: storage);
    await ws.loadPersisted();
    final room = await createRoom(const []);

    await tester.pumpWidget(
      wrap(
        workspace: ws,
        roomController: room,
        onOpenBrowser: () => opened += 1,
      ),
    );
    await tester.pumpAndSettle();

    expect(find.text('BOOKMARKS'), findsOneWidget);
    expect(find.text('Box Dev'), findsOneWidget);

    // Tap bookmark -> opens with standalone flag and calls onOpenBrowser.
    await tester.tap(find.text('Box Dev'));
    await tester.pumpAndSettle();
    expect(opened, 1);
    expect(ws.activeTab?.url, 'http://box.tunn:3000');
    expect(ws.activeTab?.standalone, isTrue);

    // Edit bookmark -> updates title.
    await tester.tap(find.byTooltip('Edit bookmark'));
    await tester.pumpAndSettle();
    await tester.enterText(
      find.byKey(const ValueKey('bookmark-edit-name')),
      'Box Prod',
    );
    await tester.tap(find.byKey(const ValueKey('bookmark-edit-save')));
    await tester.pumpAndSettle();
    expect(find.text('Box Prod'), findsOneWidget);

    // Remove bookmark -> section disappears.
    await tester.tap(find.byTooltip('Remove bookmark'));
    await tester.pumpAndSettle();
    expect(ws.bookmarks, isEmpty);
    expect(find.text('BOOKMARKS'), findsNothing);
  });

  testWidgets('nodes section opens port picker and launches selected port', (
    tester,
  ) async {
    var opened = 0;
    const nodes = [RoomNode(name: 'gpu', online: true, platform: 'linux/amd64')];
    final ws = createWorkspace(nodes: nodes);
    final room = await createRoom(nodes);

    await tester.pumpWidget(
      wrap(
        workspace: ws,
        roomController: room,
        onOpenBrowser: () => opened += 1,
      ),
    );
    await tester.pumpAndSettle();

    await tester.tap(find.text('gpu'));
    await tester.pumpAndSettle();

    // Port picker sheet is open; tap detected vite (:5173).
    await tester.tap(find.byKey(const ValueKey('detected-port-5173')));
    await tester.pumpAndSettle();

    expect(opened, 1);
    expect(ws.activeTab?.url, 'http://gpu.tunn:5173');
  });

  testWidgets('recent section opens URL on tap and clears recents', (
    tester,
  ) async {
    var opened = 0;
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveRecents([
      'http://grafana.tunn:8080',
      'http://docs.tunn:3000',
    ]);
    final ws = createWorkspace(storage: storage);
    await ws.loadPersisted();
    final room = await createRoom(const []);

    await tester.pumpWidget(
      wrap(
        workspace: ws,
        roomController: room,
        onOpenBrowser: () => opened += 1,
      ),
    );
    await tester.pumpAndSettle();

    expect(find.text('grafana.tunn:8080'), findsOneWidget);
    expect(find.text('docs.tunn:3000'), findsOneWidget);

    await tester.tap(find.text('grafana.tunn:8080'));
    await tester.pumpAndSettle();
    expect(opened, 1);
    expect(ws.activeTab?.url, 'http://grafana.tunn:8080');

    await tester.tap(find.byKey(const ValueKey('browser-hub-clear-recents')));
    await tester.pumpAndSettle();
    expect(ws.recentUrls, isEmpty);
    expect(
      find.text('Nothing yet — type an address above or pick a shortcut.'),
      findsOneWidget,
    );
  });

  testWidgets('focusAddress focuses address input on mount and fires onAddressFocused', (
    tester,
  ) async {
    var focusedCallbacks = 0;
    final ws = createWorkspace();
    final room = await createRoom(const []);

    await tester.pumpWidget(
      wrap(
        workspace: ws,
        roomController: room,
        focusAddress: true,
        onAddressFocused: () => focusedCallbacks += 1,
      ),
    );
    await tester.pumpAndSettle();

    final input = tester.widget<TextField>(
      find.byKey(const ValueKey('browser-hub-address-input')),
    );
    expect(input.focusNode!.hasFocus, isTrue);
    expect(focusedCallbacks, 1);
  });

  testWidgets(
    'focusAddress transitioning false -> true focuses address input and fires onAddressFocused',
    (tester) async {
      var focusedCallbacks = 0;
      final ws = createWorkspace();
      final room = await createRoom(const []);
      final terminalWorkspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(terminalWorkspace.dispose);

      Widget buildHub(bool focus) => MaterialApp(
        theme: AppTheme.build(
          brightness: Brightness.dark,
          palette: AppPalette.catppuccin,
        ),
        home: BrowserHubPage(
          workspace: ws,
          roomController: room,
          hasOpenWork: () =>
              terminalWorkspace.sessions.isNotEmpty || ws.tabCount > 0,
          palette: AppPalette.catppuccin,
          onOpenBrowser: () {},
          onOpenAppearance: () {},
          onLock: () {},
          onDisconnect: () {},
          focusAddress: focus,
          onAddressFocused: () => focusedCallbacks += 1,
        ),
      );

      await tester.pumpWidget(buildHub(false));
      await tester.pumpAndSettle();

      final inputFinder = find.byKey(const ValueKey('browser-hub-address-input'));
      expect(tester.widget<TextField>(inputFinder).focusNode!.hasFocus, isFalse);
      expect(focusedCallbacks, 0);

      await tester.pumpWidget(buildHub(true));
      await tester.pumpAndSettle();

      expect(tester.widget<TextField>(inputFinder).focusNode!.hasFocus, isTrue);
      expect(focusedCallbacks, 1);
    },
  );

  testWidgets('bookmarks render captured favicon or tonal monogram fallback', (
    tester,
  ) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveBookmarks([
      BrowserBookmark(
        url: 'http://workstation-a.tunn:3000',
        title: 'App with icon',
        createdAt: DateTime.utc(2026),
        iconDataUrl: _onePixelPng,
      ),
      BrowserBookmark(
        url: 'http://build-node.tunn:8080',
        title: 'App without icon',
        createdAt: DateTime.utc(2026),
      ),
    ]);
    final ws = createWorkspace(storage: storage);
    await ws.loadPersisted();
    final room = await createRoom(const []);

    await tester.pumpWidget(wrap(workspace: ws, roomController: room));
    await tester.pumpAndSettle();

    expect(find.byKey(const ValueKey('bookmark-favicon')), findsOneWidget);
    expect(find.byKey(const ValueKey('bookmark-monogram')), findsOneWidget);

    // Cancelling the bookmark edit sheet leaves the bookmark unchanged.
    await tester.tap(find.byTooltip('Edit bookmark').first);
    await tester.pumpAndSettle();
    await tester.enterText(
      find.byKey(const ValueKey('bookmark-edit-name')),
      'Changed',
    );
    await tester.tap(find.text('Cancel'));
    await tester.pumpAndSettle();
    expect(ws.bookmarks.first.title, 'App with icon');
  });

  testWidgets('swiping a recent tile left removes it', (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveRecents(['http://workstation-a.tunn:8080']);
    final ws = createWorkspace(storage: storage);
    await ws.loadPersisted();
    final room = await createRoom(const []);

    await tester.pumpWidget(wrap(workspace: ws, roomController: room));
    await tester.pumpAndSettle();

    await tester.drag(
      find.byKey(const ValueKey('recent-http://workstation-a.tunn:8080')),
      const Offset(-500, 0),
    );
    await tester.pumpAndSettle();

    expect(ws.recentUrls, isEmpty);
  });

  testWidgets(
    'launching URL, bookmark, node, or recent with an open tab creates a new tab',
    (tester) async {
      var opened = 0;
      final storage = BrowserStorageRepository(MemoryKvStore());
      await storage.saveBookmarks([
        BrowserBookmark(
          url: 'http://workstation-a.tunn:5173',
          title: 'Workstation Dev',
          createdAt: DateTime.utc(2026),
        ),
      ]);
      await storage.saveRecents(['http://build-node.tunn:9090']);
      const nodes = [
        RoomNode(name: 'build-node', online: true, platform: 'linux/amd64'),
      ];
      final ws = createWorkspace(storage: storage, nodes: nodes);
      await ws.loadPersisted();
      ws.newTab(url: 'http://workstation-a.tunn:3000');
      final room = await createRoom(nodes);

      await tester.pumpWidget(
        wrap(
          workspace: ws,
          roomController: room,
          onOpenBrowser: () => opened += 1,
        ),
      );
      await tester.pumpAndSettle();

      // 1. Address input opens a 2nd tab without overwriting tab 1.
      final inputFinder = find.byKey(const ValueKey('browser-hub-address-input'));
      await tester.enterText(inputFinder, 'build-node:4000');
      await tester.testTextInput.receiveAction(TextInputAction.go);
      await tester.pumpAndSettle();
      expect(ws.tabCount, 2);
      expect(ws.tabs[0].url, 'http://workstation-a.tunn:3000');
      expect(ws.tabs[1].url, 'http://build-node.tunn:4000');

      // 2. Bookmark opens a 3rd tab.
      await tester.tap(find.text('Workstation Dev'));
      await tester.pumpAndSettle();
      expect(ws.tabCount, 3);
      expect(ws.tabs[2].url, 'http://workstation-a.tunn:5173');

      // 3. Node + port picker opens a 4th tab.
      await tester.scrollUntilVisible(
        find.text('build-node'),
        200,
        scrollable: find.byType(Scrollable).first,
      );
      await tester.tap(find.text('build-node'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('8000'));
      await tester.pumpAndSettle();
      expect(ws.tabCount, 4);
      expect(ws.tabs[3].url, 'http://build-node.tunn:8000');

      // 4. Recent opens a 5th tab.
      await tester.scrollUntilVisible(
        find.text('build-node.tunn:9090'),
        200,
        scrollable: find.byType(Scrollable).first,
      );
      await tester.tap(find.text('build-node.tunn:9090'));
      await tester.pumpAndSettle();
      expect(ws.tabCount, 5);
      expect(ws.tabs[4].url, 'http://build-node.tunn:9090');
      expect(opened, 4);
    },
  );
}

/// A valid 1×1 PNG as a `data:` URI, standing in for a captured favicon.
const String _onePixelPng =
    'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlE'
    'QVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==';
