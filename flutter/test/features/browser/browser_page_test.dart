import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/app_theme.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:conduit/features/browser/presentation/browser_page.dart';
import 'package:conduit/features/browser/presentation/browser_workspace_controller.dart';
import 'package:conduit/features/browser/presentation/native_browser_view.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';
import 'browser_test_support.dart';

void main() {
  late FakeBrowserDriverFactory factory;

  setUp(() => factory = FakeBrowserDriverFactory());
  tearDown(() => factory.disposeAll());

  BrowserWorkspaceController workspace({
    Future<TunnSocksEndpoint> Function()? startProxy,
    BrowserStorageRepository? storage,
  }) {
    final controller = BrowserWorkspaceController(
      startProxy: startProxy ?? () async => testSocksEndpoint,
      createDriver: factory.call,
      storage: storage,
    );
    addTearDown(controller.dispose);
    return controller;
  }

  Future<RoomController> room(List<RoomNode> nodes) async {
    final controller = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: RoomInfo(room: 'ab12', self: 'meng', admin: true, nodes: nodes),
      ),
    );
    await controller.init();
    return controller;
  }

  Widget wrap(
    BrowserWorkspaceController browserWorkspace,
    RoomController roomController, {
    String? initialUrl,
  }) {
    return MaterialApp(
      theme: AppTheme.build(
        brightness: Brightness.dark,
        palette: AppPalette.catppuccin,
      ),
      home: BrowserPage(
        workspace: browserWorkspace,
        roomController: roomController,
        palette: AppPalette.catppuccin,
        initialUrl: initialUrl,
      ),
    );
  }

  /// The text currently shown in the address bar.
  String addressText(WidgetTester tester) =>
      tester.widget<TextField>(find.byType(TextField)).controller!.text;

  testWidgets('renders the home with the online nodes and an empty recent hint',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'laptop', online: true, platform: 'darwin/arm64'),
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    expect(find.text('laptop'), findsOneWidget);
    expect(find.text('darwin/arm64'), findsOneWidget);
    expect(find.text('gpu'), findsNothing);
    expect(find.text('NODES'), findsOneWidget);
    expect(find.text('RECENT'), findsOneWidget);
    // No bookmarks yet, so the section is absent.
    expect(find.text('BOOKMARKS'), findsNothing);
    expect(find.textContaining('Nothing yet'), findsOneWidget);
  });

  testWidgets('the home lists Bookmarks, Nodes and Recent, in that order',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveBookmarks([
      BrowserBookmark(
        url: 'http://box.tunn:3000',
        title: 'Box dev',
        createdAt: DateTime.utc(2026),
      ),
    ]);
    await storage.saveRecents(['http://grafana.tunn:8080']);
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.loadPersisted();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    expect(find.text('BOOKMARKS'), findsOneWidget);
    expect(find.text('Box dev'), findsOneWidget);
    expect(find.text('NODES'), findsOneWidget);
    expect(find.text('RECENT'), findsOneWidget);
    expect(find.text('http://grafana.tunn:8080'), findsOneWidget);
    expect(find.text('Clear'), findsOneWidget);

    final bookmarksY = tester.getTopLeft(find.text('BOOKMARKS')).dy;
    final nodesY = tester.getTopLeft(find.text('NODES')).dy;
    final recentY = tester.getTopLeft(find.text('RECENT')).dy;
    expect(bookmarksY, lessThan(nodesY));
    expect(nodesY, lessThan(recentY));

    // A tapped bookmark opens in the active tab.
    await tester.tap(find.text('Box dev'));
    await tester.pumpAndSettle();
    expect(factory.last.loads, ['http://box.tunn:3000']);
  });

  testWidgets('a tapped recent URL opens in the active tab', (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveRecents(['http://grafana.tunn:8080']);
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.loadPersisted();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    await tester.tap(find.text('http://grafana.tunn:8080'));
    await tester.pumpAndSettle();

    expect(factory.last.loads, ['http://grafana.tunn:8080']);
  });

  testWidgets('removing one bookmark and one recent, then clearing recents',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveBookmarks([
      BrowserBookmark(
        url: 'http://box.tunn:3000',
        title: 'Box dev',
        createdAt: DateTime.utc(2026),
      ),
    ]);
    await storage.saveRecents([
      'http://grafana.tunn:8080',
      'http://prom.tunn:9090',
    ]);
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.loadPersisted();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    await tester.tap(find.byTooltip('Remove bookmark'));
    await tester.pumpAndSettle();
    expect(browserWorkspace.bookmarks, isEmpty);
    expect(find.text('Box dev'), findsNothing);
    expect(find.text('BOOKMARKS'), findsNothing);

    // The first recent tile's close button drops just that URL.
    await tester.tap(find.byTooltip('Remove recent').first);
    await tester.pumpAndSettle();
    expect(browserWorkspace.recentUrls, ['http://prom.tunn:9090']);
    expect(find.text('http://grafana.tunn:8080'), findsNothing);

    await tester.tap(find.text('Clear'));
    await tester.pumpAndSettle();
    expect(browserWorkspace.recentUrls, isEmpty);
    expect(find.textContaining('Nothing yet'), findsOneWidget);
  });

  testWidgets('swiping a recent tile left removes it', (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveRecents(['http://grafana.tunn:8080']);
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.loadPersisted();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    await tester.drag(
      find.byKey(const ValueKey('recent-http://grafana.tunn:8080')),
      const Offset(-500, 0),
    );
    await tester.pumpAndSettle();

    expect(browserWorkspace.recentUrls, isEmpty);
    expect(find.textContaining('Nothing yet'), findsOneWidget);
  });

  testWidgets('the AppBar star pins and unpins the active tab URL',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://box.tunn:3000');
    await tester.pump();
    factory.last.navigation.value = navigationState(
      url: 'http://box.tunn:3000',
      title: 'Box dev',
    );
    await tester.pump();

    expect(find.byIcon(Icons.star_border_rounded), findsOneWidget);

    await tester.tap(find.byTooltip('Bookmark'));
    await tester.pumpAndSettle();

    expect(browserWorkspace.isBookmarked('http://box.tunn:3000'), isTrue);
    expect(find.byTooltip('Remove bookmark'), findsOneWidget);
    expect(find.byIcon(Icons.star_rounded), findsOneWidget);
    expect((await storage.loadBookmarks()).single.title, 'Box dev');

    await tester.tap(find.byTooltip('Remove bookmark'));
    await tester.pumpAndSettle();

    expect(browserWorkspace.bookmarks, isEmpty);
    expect(find.byIcon(Icons.star_border_rounded), findsOneWidget);
  });

  testWidgets('the address bar clears on a blank tab and closing the last tab',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    final tab = browserWorkspace.newTab(url: 'http://box.tunn:3000');
    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();
    factory.last.navigation.value = navigationState(
      url: 'http://box.tunn:3000',
    );
    await tester.pump();
    expect(addressText(tester), 'http://box.tunn:3000');

    // A blank new tab (Home) clears the previous address.
    browserWorkspace.newTab();
    await tester.pumpAndSettle();
    expect(addressText(tester), '');
    expect(find.text('NODES'), findsOneWidget);

    // …and closing the last tab clears it again from the loaded tab's URL.
    browserWorkspace.switchTab(tab.id);
    await tester.pumpAndSettle();
    expect(addressText(tester), 'http://box.tunn:3000');

    await browserWorkspace.closeTab(tab.id);
    await tester.pumpAndSettle();
    // The blank tab that took over keeps the bar empty.
    expect(addressText(tester), '');
    expect(browserWorkspace.tabCount, 1);

    await browserWorkspace.closeTab(browserWorkspace.activeTab!.id);
    await tester.pumpAndSettle();
    expect(browserWorkspace.tabCount, 0);
    expect(addressText(tester), '');
    expect(find.text('NODES'), findsOneWidget);
  });

  testWidgets('the address bar is pre-filled when the page opens on a tab',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    browserWorkspace.newTab(url: 'http://box.tunn:3000');

    // The page's own post-frame node sync also fills the bar a moment later;
    // capture the controller on the first frame, before that callback runs, so
    // this pins the seed in `initState` and not the later sync.
    String? firstFrame;
    WidgetsBinding.instance.addPostFrameCallback((_) {
      firstFrame = addressText(tester);
    });

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    expect(firstFrame, 'http://box.tunn:3000');

    await tester.pump();
    expect(addressText(tester), 'http://box.tunn:3000');
  });

  testWidgets('shows the starting spinner while the proxy starts',
      (tester) async {
    final browserWorkspace = workspace(
      startProxy: () => Future<TunnSocksEndpoint>.delayed(
        const Duration(seconds: 30),
        () => testSocksEndpoint,
      ),
    );
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pump();

    expect(find.byType(CircularProgressIndicator), findsOneWidget);
  });

  testWidgets('reports the unavailable state when the proxy cannot start',
      (tester) async {
    final browserWorkspace = workspace(
      startProxy: () async => throw const AppFailure('no engine'),
    );
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    expect(find.text('Browsing is unavailable'), findsOneWidget);
    expect(find.textContaining('no engine'), findsOneWidget);
    expect(find.text('Retry'), findsOneWidget);
  });

  testWidgets('submitting the address bar dispatches the normalized URL',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    // A bare room node name is auto-qualified against the live node list.
    await tester.enterText(find.byType(TextField), 'laptop:8080');
    await tester.testTextInput.receiveAction(TextInputAction.go);
    await tester.pumpAndSettle();

    expect(factory.last.loads, ['http://laptop.tunn:8080']);
    expect(find.text('http://laptop.tunn:8080'), findsOneWidget);
  });

  testWidgets('an initial URL loads without typing', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(
      wrap(browserWorkspace, roomController, initialUrl: 'laptop.tunn:3000'),
    );
    await tester.pumpAndSettle();

    expect(factory.last.loads, ['http://laptop.tunn:3000']);
  });

  testWidgets('back and forward reflect the reported navigation state',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://laptop.tunn:8080');
    await tester.pump();
    factory.last.navigation.value = navigationState(canGoBack: true);
    await tester.pump();

    await tester.tap(find.byTooltip('Back'));
    await tester.pump();
    expect(factory.last.backs, 1);

    final forward = tester.widget<IconButton>(
      find.ancestor(
        of: find.byTooltip('Forward'),
        matching: find.byType(IconButton),
      ),
    );
    expect(forward.onPressed, isNull);

    factory.last.navigation.value = navigationState(
      canGoBack: true,
      canGoForward: true,
    );
    await tester.pump();

    await tester.tap(find.byTooltip('Forward'));
    await tester.pump();
    expect(factory.last.forwards, 1);
  });

  testWidgets('the AppBar keeps the single Stop/Reload control', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://laptop.tunn:8080');
    await tester.pump();
    factory.last.navigation.value = navigationState();
    await tester.pump();

    // Only one reload/stop affordance on the page (the AppBar's).
    expect(find.byTooltip('Reload page'), findsOneWidget);
    expect(find.byIcon(Icons.refresh_rounded), findsOneWidget);

    await tester.tap(find.byTooltip('Reload page'));
    await tester.pump();
    expect(factory.last.reloads, 1);
  });

  testWidgets('a load error renders a retry action that clears it',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://gpu.tunn:3000');
    await tester.pump();
    factory.last.navigation.value = navigationState(url: 'http://gpu.tunn:3000');
    factory.last.error.value = const BrowserLoadError(
      url: 'http://gpu.tunn:3000',
      code: 1,
      message: 'Could not connect to the server.',
    );
    await tester.pump();

    expect(find.text('Retry'), findsOneWidget);

    await tester.tap(find.text('Retry'));
    await tester.pump();

    expect(factory.last.clears, 1);
    expect(factory.last.loads.last, 'http://gpu.tunn:3000');
  });

  testWidgets('a recovered navigation removes the error banner', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://gpu.tunn:3000');
    await tester.pump();
    factory.last.navigation.value = navigationState(url: 'http://gpu.tunn:3000');
    factory.last.error.value = const BrowserLoadError(
      url: 'http://gpu.tunn:3000',
      code: 1,
      message: 'Could not connect to the server.',
    );
    await tester.pump();
    expect(find.byKey(const ValueKey('browser-error')), findsOneWidget);

    // The native controller clears the error once a navigation commits/finishes;
    // drive the notifier the same way a recovered page would.
    factory.last.error.value = null;
    await tester.pump();
    expect(find.byKey(const ValueKey('browser-error')), findsNothing);
  });

  testWidgets('the address bar icon reflects tunnel vs public hosts',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://laptop.tunn:8080');
    await tester.pump();
    factory.last.navigation.value = navigationState();
    await tester.pump();
    expect(find.byIcon(Icons.vpn_lock_rounded), findsOneWidget);

    factory.last.navigation.value = navigationState(url: 'https://example.com');
    await tester.pump();
    expect(find.byIcon(Icons.lock_outline_rounded), findsOneWidget);
    expect(find.byIcon(Icons.vpn_lock_rounded), findsNothing);

    factory.last.navigation.value = navigationState(url: 'http://example.com');
    await tester.pump();
    expect(find.byIcon(Icons.language_rounded), findsOneWidget);
  });

  testWidgets('focusing the address bar selects the whole URL', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(
      wrap(browserWorkspace, roomController, initialUrl: 'laptop.tunn:8080'),
    );
    await tester.pumpAndSettle();

    final textField = tester.widget<TextField>(find.byType(TextField));
    textField.focusNode!.requestFocus();
    await tester.pump();

    final editable = tester.widget<EditableText>(
      find.byType(EditableText).first,
    );
    final selection = editable.controller.selection;
    expect(selection.baseOffset, 0);
    expect(selection.extentOffset, editable.controller.text.length);
    expect(editable.controller.text, isNotEmpty);
  });

  testWidgets('the tab badge shows the count and opens the tab switcher',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://a.tunn:3000');
    browserWorkspace.newTab(url: 'http://b.tunn:8080');
    await tester.pump();

    expect(
      find.descendant(of: find.byTooltip('Tabs'), matching: find.text('2')),
      findsOneWidget,
    );

    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();

    expect(find.text('New tab'), findsOneWidget);
    expect(
      find.descendant(
        of: find.byType(TabSwitcherSheet),
        matching: find.text('http://a.tunn:3000'),
      ),
      findsOneWidget,
    );
    expect(
      find.descendant(
        of: find.byType(TabSwitcherSheet),
        matching: find.text('http://b.tunn:8080'),
      ),
      findsOneWidget,
    );
    expect(find.byTooltip('Close tab'), findsNWidgets(2));

    await tester.tap(find.text('New tab'));
    await tester.pumpAndSettle();
    expect(browserWorkspace.tabCount, 3);

    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();
    await tester.tap(find.byTooltip('Close tab').first);
    await tester.pumpAndSettle();
    expect(browserWorkspace.tabCount, 2);
  });

  testWidgets('the Nodes picker lists the online nodes', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'laptop', online: true),
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    await tester.tap(find.text('Nodes'));
    await tester.pumpAndSettle();

    // The node appears once on the home list and once in the picker.
    expect(find.text('laptop'), findsNWidgets(2));
    expect(find.text('gpu'), findsNothing);
  });

  testWidgets('the port picker offers the quick ports', (tester) async {
    const node = RoomNode(name: 'laptop', online: true);
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) => TextButton(
              onPressed: () => showBrowserPortSheet(
                context,
                node: node,
                ports: defaultBrowserPorts,
              ),
              child: const Text('open'),
            ),
          ),
        ),
      ),
    );

    await tester.tap(find.text('open'));
    await tester.pumpAndSettle();

    expect(find.text('3000'), findsOneWidget);
    expect(find.text('5173'), findsOneWidget);
    expect(find.text('8000'), findsOneWidget);
    expect(find.text('8080'), findsOneWidget);
    expect(find.text('Custom port'), findsOneWidget);
  });

  testWidgets('the port sheet stays above the soft keyboard', (tester) async {
    const node = RoomNode(name: 'laptop', online: true);
    // A keyboard takes the bottom third of the screen (values are physical px).
    tester.view.viewInsets = const FakeViewPadding(bottom: 900);
    addTearDown(tester.view.reset);

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) => TextButton(
              onPressed: () => showBrowserPortSheet(
                context,
                node: node,
                ports: defaultBrowserPorts,
              ),
              child: const Text('open'),
            ),
          ),
        ),
      ),
    );

    await tester.tap(find.text('open'));
    await tester.pumpAndSettle();

    final dpr = tester.view.devicePixelRatio;
    final keyboardTop = tester.view.physicalSize.height / dpr - 900 / dpr;

    // The custom-port field sits fully above the keyboard's top edge.
    final field = tester.getRect(find.byType(TextField));
    expect(field.bottom, lessThanOrEqualTo(keyboardTop));
    expect(find.text('Custom port'), findsOneWidget);
  });
}
