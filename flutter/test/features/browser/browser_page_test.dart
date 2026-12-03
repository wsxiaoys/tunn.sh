import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/app_theme.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:conduit/features/browser/presentation/browser_controller.dart';
import 'package:conduit/features/browser/presentation/browser_page.dart';
import 'package:conduit/features/browser/presentation/browser_workspace_controller.dart';
import 'package:conduit/features/browser/presentation/native_browser_view.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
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
        info: RoomInfo(room: 'ab12', self: 'meng', manage: true, nodes: nodes),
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

  /// The editable address field (present only while the bar is focused).
  final addressField = find.byKey(const ValueKey('address-field'));

  /// The read-only address display (present only while the bar is blurred).
  final addressDisplay = find.byKey(const ValueKey('address-display'));

  /// The text currently shown in the address bar: the focused field's text, or
  /// the blurred display's line (empty when the bar shows its hint).
  String addressText(WidgetTester tester) {
    if (addressField.evaluate().isNotEmpty) {
      return tester.widget<TextField>(addressField).controller!.text;
    }
    final line = find.byKey(const ValueKey('address-display-text'));
    if (line.evaluate().isNotEmpty) {
      return tester.widget<Text>(line).data!;
    }
    return '';
  }

  /// Focuses the address bar: taps the read-only display when the bar is
  /// blurred, or the field itself when it is already focused.
  Future<void> focusAddress(WidgetTester tester) async {
    if (addressField.evaluate().isEmpty) {
      await tester.tap(addressDisplay);
    } else {
      tester.widget<TextField>(addressField).focusNode!.requestFocus();
    }
    await tester.pumpAndSettle();
  }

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
    // The Recent list shows the clean host form, without the scheme.
    expect(find.text('grafana.tunn:8080'), findsOneWidget);
    expect(find.text('http://grafana.tunn:8080'), findsNothing);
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

    await tester.tap(find.text('grafana.tunn:8080'));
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
    expect(find.text('grafana.tunn:8080'), findsNothing);

    await tester.tap(find.text('Clear'));
    await tester.pumpAndSettle();
    expect(browserWorkspace.recentUrls, isEmpty);
    expect(find.textContaining('Nothing yet'), findsOneWidget);
  });

  testWidgets('the bookmark edit sheet edits name, URL and fullscreen',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveBookmarks([
      BrowserBookmark(
        url: 'http://box.tunn:3000',
        title: 'Vite App',
        createdAt: DateTime.utc(2026),
      ),
    ]);
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.loadPersisted();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    // The row shows the name over the display URL, with a tonal monogram (no
    // icon was captured) and no fullscreen mark yet.
    expect(find.text('Vite App'), findsOneWidget);
    expect(find.text('box.tunn:3000'), findsOneWidget);
    expect(find.byKey(const ValueKey('bookmark-monogram')), findsOneWidget);
    expect(
      find.byKey(const ValueKey('bookmark-fullscreen-http://box.tunn:3000')),
      findsNothing,
    );

    await tester.tap(find.byTooltip('Edit bookmark'));
    await tester.pumpAndSettle();

    // The sheet is prefilled with the bookmark's current values.
    expect(find.text('Edit bookmark'), findsOneWidget);
    String fieldText(String key) =>
        tester.widget<TextField>(find.byKey(ValueKey(key))).controller!.text;
    expect(fieldText('bookmark-edit-name'), 'Vite App');
    expect(fieldText('bookmark-edit-url'), 'http://box.tunn:3000');
    final fullscreen = find.byKey(const ValueKey('bookmark-edit-fullscreen'));
    expect(tester.widget<SwitchListTile>(fullscreen).value, isFalse);
    expect(find.text('Fullscreen'), findsOneWidget);

    await tester.enterText(
      find.byKey(const ValueKey('bookmark-edit-name')),
      'Laptop dev',
    );
    await tester.enterText(
      find.byKey(const ValueKey('bookmark-edit-url')),
      'laptop.tunn:5173',
    );
    await tester.tap(fullscreen);
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(const ValueKey('bookmark-edit-save')));
    await tester.pumpAndSettle();

    final edited = browserWorkspace.bookmarks.single;
    expect(edited.title, 'Laptop dev');
    expect(edited.url, 'http://laptop.tunn:5173');
    expect(edited.standalone, isTrue);
    expect(find.text('Vite App'), findsNothing);
    expect(find.text('Laptop dev'), findsOneWidget);
    expect(find.text('laptop.tunn:5173'), findsOneWidget);
    // The row now carries the quiet fullscreen mark.
    expect(
      find.byKey(const ValueKey('bookmark-fullscreen-http://laptop.tunn:5173')),
      findsOneWidget,
    );
    expect(find.byTooltip('Opens fullscreen'), findsOneWidget);
    expect((await storage.loadBookmarks()).single, edited);
  });

  testWidgets('the bookmark edit sheet can be cancelled', (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveBookmarks([
      BrowserBookmark(
        url: 'http://box.tunn:3000',
        title: 'Vite App',
        createdAt: DateTime.utc(2026),
      ),
    ]);
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.loadPersisted();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    await tester.tap(find.byTooltip('Edit bookmark'));
    await tester.pumpAndSettle();
    await tester.enterText(
      find.byKey(const ValueKey('bookmark-edit-name')),
      'Changed',
    );
    await tester.tap(find.text('Cancel'));
    await tester.pumpAndSettle();

    expect(browserWorkspace.bookmarks.single.title, 'Vite App');
    expect(find.text('Vite App'), findsOneWidget);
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
    // Unfocused, the bar shows the clean host form (no scheme).
    expect(addressText(tester), 'box.tunn:3000');

    // A blank new tab (Home) clears the previous address.
    browserWorkspace.newTab();
    await tester.pumpAndSettle();
    expect(addressText(tester), '');
    expect(find.text('NODES'), findsOneWidget);

    // …and closing the last tab clears it again from the loaded tab's URL.
    browserWorkspace.switchTab(tab.id);
    await tester.pumpAndSettle();
    expect(addressText(tester), 'box.tunn:3000');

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
    expect(firstFrame, 'box.tunn:3000');

    await tester.pump();
    expect(addressText(tester), 'box.tunn:3000');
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
    await focusAddress(tester);
    await tester.enterText(addressField, 'laptop:8080');
    await tester.testTextInput.receiveAction(TextInputAction.go);
    await tester.pumpAndSettle();

    expect(factory.last.loads, ['http://laptop.tunn:8080']);
    expect(find.text('laptop.tunn:8080'), findsOneWidget);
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

  testWidgets(
      'the bottom toolbar lays out Back, Forward, Home, Tabs, More in equal '
      'slots', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    final centers = [
      for (final tooltip in ['Back', 'Forward', 'Home', 'Tabs', 'More'])
        tester.getCenter(find.byTooltip(tooltip)),
    ];
    for (var i = 1; i < centers.length; i++) {
      // One row, left to right, with the same pitch between every slot.
      expect((centers[i].dy - centers[0].dy).abs(), lessThan(0.5));
      expect(centers[i].dx, greaterThan(centers[i - 1].dx));
      expect(
        (centers[i].dx - centers[i - 1].dx) - (centers[1].dx - centers[0].dx),
        closeTo(0, 0.5),
      );
    }
    // Home is the middle slot, centred on the screen.
    final width = tester.getSize(find.byType(BrowserPage)).width;
    expect(centers[2].dx, closeTo(width / 2, 0.5));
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

    // Tapping the blurred display focuses the bar and reveals the editable
    // field, with the whole URL selected.
    await focusAddress(tester);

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
        matching: find.text('a.tunn:3000'),
      ),
      findsOneWidget,
    );
    expect(
      find.descendant(
        of: find.byType(TabSwitcherSheet),
        matching: find.text('b.tunn:8080'),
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

  testWidgets('swiping a tab left closes it and Undo restores it',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://a.tunn:3000');
    browserWorkspace.newTab(url: 'http://b.tunn:8080');
    await tester.pump();

    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();

    final second = browserWorkspace.tabs[1];
    await tester.drag(
      find.byKey(ValueKey('dismiss-${second.id}')),
      const Offset(-500, 0),
    );
    await tester.pumpAndSettle();

    // The switcher dismissed, one tab is left, and the Undo SnackBar is up.
    expect(find.byType(TabSwitcherSheet), findsNothing);
    expect(browserWorkspace.tabCount, 1);
    expect(find.text('Closed b.tunn'), findsOneWidget);

    await tester.tap(find.text('Undo'));
    await tester.pumpAndSettle();

    // The reopened tab lands back in its old slot.
    expect(browserWorkspace.tabCount, 2);
    expect(browserWorkspace.tabs.map((tab) => tab.url), [
      'http://a.tunn:3000',
      'http://b.tunn:8080',
    ]);
  });

  testWidgets('the × close button also closes a tab and offers Undo',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://a.tunn:3000');
    browserWorkspace.newTab(url: 'http://b.tunn:8080');
    await tester.pump();

    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();
    expect(find.byTooltip('Close tab'), findsNWidgets(2));

    await tester.tap(find.byTooltip('Close tab').first);
    await tester.pumpAndSettle();

    expect(browserWorkspace.tabCount, 1);
    expect(find.text('Closed a.tunn'), findsOneWidget);

    await tester.tap(find.text('Undo'));
    await tester.pumpAndSettle();

    expect(browserWorkspace.tabCount, 2);
    expect(browserWorkspace.tabs.map((tab) => tab.url), [
      'http://a.tunn:3000',
      'http://b.tunn:8080',
    ]);
  });

  testWidgets('Close all confirms with more than one tab and clears them',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://a.tunn:3000');
    browserWorkspace.newTab(url: 'http://b.tunn:8080');
    await tester.pump();

    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();
    expect(find.text('Close all'), findsOneWidget);

    // Cancel leaves every tab open and the switcher up.
    await tester.tap(find.byKey(const ValueKey('close-all-tabs')));
    await tester.pumpAndSettle();
    expect(find.text('Close 2 tabs?'), findsOneWidget);
    await tester.tap(find.text('Cancel'));
    await tester.pumpAndSettle();
    expect(browserWorkspace.tabCount, 2);
    expect(find.byType(TabSwitcherSheet), findsOneWidget);

    // Confirming clears every tab and dismisses the switcher.
    await tester.tap(find.byKey(const ValueKey('close-all-tabs')));
    await tester.pumpAndSettle();
    await tester.tap(find.widgetWithText(FilledButton, 'Close all'));
    await tester.pumpAndSettle();

    expect(browserWorkspace.tabCount, 0);
    expect(find.byType(TabSwitcherSheet), findsNothing);
  });

  testWidgets('Close all is hidden while a single tab is open', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://a.tunn:3000');
    await tester.pump();

    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();

    // One tab: its row's own `×` says everything `Close all` would, so the
    // bulk action is not offered at all.
    expect(find.byKey(const ValueKey('close-all-tabs')), findsNothing);
    expect(find.text('Close all'), findsNothing);
    expect(find.byTooltip('Close tab'), findsOneWidget);

    // The row's `×` still closes it, with no confirmation dialog.
    await tester.tap(find.byTooltip('Close tab'));
    await tester.pumpAndSettle();

    expect(find.byType(AlertDialog), findsNothing);
    expect(browserWorkspace.tabCount, 0);
    expect(find.byType(TabSwitcherSheet), findsNothing);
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

    // The bottom bar's `Nodes` button is now the unified `Home` button (the
    // room nodes live on the Home launcher), so the node picker is reached from
    // the load-error view's `Nodes` escape.
    browserWorkspace.newTab(url: 'http://example.com:9999');
    await tester.pump();
    factory.last.error.value = const BrowserLoadError(
      url: 'http://example.com:9999',
      code: browserCannotConnectToHostErrorCode,
      message: 'Could not connect to the server.',
    );
    await tester.pump();

    await tester.tap(find.byKey(const ValueKey('load-error-nodes')));
    await tester.pumpAndSettle();

    // Only the online node is offered by the picker.
    expect(find.text('laptop'), findsOneWidget);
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

  /// Pumps the page with one loaded tab, so the page-action menu has something
  /// to act on (`workspace.hasPage` is true and its URL is non-empty).
  Future<void> pumpLoadedPage(
    WidgetTester tester,
    BrowserWorkspaceController browserWorkspace,
    RoomController roomController,
  ) async {
    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();
    browserWorkspace.newTab(url: 'http://box.tunn:3000');
    await tester.pump();
    factory.last.navigation.value = navigationState(url: 'http://box.tunn:3000');
    await tester.pump();
  }

  /// The text in the find bar's `active/total` counter.
  String findCounter(WidgetTester tester) => tester
      .widget<Text>(find.byKey(const ValueKey('find-in-page-counter')))
      .data!;

  final findBar = find.byKey(const ValueKey('find-in-page-bar'));

  testWidgets('the overflow menu lists the four page actions', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await pumpLoadedPage(tester, browserWorkspace, roomController);

    expect(find.byTooltip('More'), findsOneWidget);
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();

    expect(find.text('Copy URL'), findsOneWidget);
    expect(find.text('Find in page'), findsOneWidget);
    expect(find.text('Page zoom'), findsOneWidget);
    expect(find.text('Clear site data'), findsOneWidget);
  });

  testWidgets('the page actions are disabled without a page', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();

    bool enabled(String label) => tester
        .widget<ListTile>(
          find.ancestor(
            of: find.text(label),
            matching: find.byType(ListTile),
          ),
        )
        .enabled;

    expect(enabled('Copy URL'), isFalse);
    expect(enabled('Find in page'), isFalse);
    expect(enabled('Page zoom'), isFalse);
    // Clearing site data needs no page of its own.
    expect(enabled('Clear site data'), isTrue);
  });

  testWidgets('Copy URL puts the page URL on the clipboard', (tester) async {
    String? copied;
    tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
      SystemChannels.platform,
      (call) async {
        if (call.method == 'Clipboard.setData') {
          copied = (call.arguments as Map)['text'] as String?;
        }
        return null;
      },
    );
    addTearDown(
      () => tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
        SystemChannels.platform,
        null,
      ),
    );

    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Copy URL'));
    await tester.pumpAndSettle();

    expect(copied, 'http://box.tunn:3000');
    expect(find.text('URL copied'), findsOneWidget);
  });

  testWidgets('Find in page opens the inline bar and steps the matches',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    expect(findBar, findsNothing);

    factory.last.findResult = const BrowserFindResult(
      activeMatch: 2,
      totalMatches: 5,
    );
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Find in page'));
    await tester.pumpAndSettle();

    expect(findBar, findsOneWidget);
    final field = find.byKey(const ValueKey('find-in-page-field'));
    expect(field, findsOneWidget);

    await tester.enterText(field, 'log');
    await tester.pump();
    expect(factory.last.finds, [('log', true)]);
    expect(findCounter(tester), '2/5');

    await tester.tap(find.byTooltip('Next match'));
    await tester.pump();
    expect(factory.last.finds.last, ('log', true));

    await tester.tap(find.byTooltip('Previous match'));
    await tester.pump();
    expect(factory.last.finds.last, ('log', false));

    await tester.tap(find.byTooltip('Close find'));
    await tester.pumpAndSettle();
    expect(findBar, findsNothing);
    expect(factory.last.findClears, 1);
  });

  testWidgets('the find bar reports 0/0 and clears for an empty query',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Find in page'));
    await tester.pumpAndSettle();

    expect(findCounter(tester), '0/0');

    // A query that matches nothing reports 0/0 without panicking.
    await tester.enterText(
      find.byKey(const ValueKey('find-in-page-field')),
      'nothing',
    );
    await tester.pump();
    expect(findCounter(tester), '0/0');

    // Clearing the field drops the highlights again.
    await tester.enterText(find.byKey(const ValueKey('find-in-page-field')), '');
    await tester.pump();
    expect(factory.last.findClears, 1);
  });

  testWidgets('Page zoom steps the active tab with A- / percent / A+',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    expect(browserWorkspace.pageZoom, 1.0);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();

    // The desktop-site switch is gone, replaced by the page-zoom controls.
    expect(find.text('Desktop site'), findsNothing);
    expect(find.text('Page zoom'), findsOneWidget);
    expect(find.text('100%'), findsOneWidget);

    // A+ steps to the next factor.
    await tester.tap(find.byTooltip('Zoom in'));
    await tester.pumpAndSettle();
    expect(browserWorkspace.pageZoom, 1.15);
    expect(factory.last.pageZooms, [1.15]);

    // Re-opening the menu reflects the new per-tab state; tapping the
    // percentage resets it to 100%.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    expect(find.text('115%'), findsOneWidget);
    await tester.tap(find.byKey(const ValueKey('page-zoom-reset')));
    await tester.pumpAndSettle();
    expect(browserWorkspace.pageZoom, 1.0);
    expect(factory.last.pageZooms, [1.15, 1.0]);

    // A- from 100% steps down.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.byTooltip('Zoom out'));
    await tester.pumpAndSettle();
    expect(browserWorkspace.pageZoom, 0.9);
    expect(factory.last.pageZooms, [1.15, 1.0, 0.9]);
  });

  testWidgets('scrolling down collapses the chrome, scrolling up restores it',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    final expandedTop = tester
        .getSize(find.byKey(const ValueKey('browser-top-chrome')))
        .height;
    final expandedBottom = tester
        .getSize(find.byKey(const ValueKey('browser-bottom-chrome')))
        .height;
    expect(expandedTop, greaterThan(0));
    expect(expandedBottom, greaterThan(0));
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);

    factory.last.emitChromeCollapsed(true);
    await tester.pumpAndSettle();

    // Both bars are fully clipped away, and the reveal strip is offered
    // instead so the chrome stays restorable.
    expect(
      tester.getSize(find.byKey(const ValueKey('browser-top-chrome'))).height,
      0,
    );
    expect(
      tester.getSize(find.byKey(const ValueKey('browser-bottom-chrome'))).height,
      0,
    );
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsOneWidget);

    // Tapping the reveal strip brings the chrome back.
    await tester.tap(find.byKey(const ValueKey('chrome-reveal-strip')));
    await tester.pumpAndSettle();
    expect(
      tester.getSize(find.byKey(const ValueKey('browser-top-chrome'))).height,
      expandedTop,
    );
    expect(
      tester.getSize(find.byKey(const ValueKey('browser-bottom-chrome'))).height,
      expandedBottom,
    );

    // The page scrolling back up expands it again too.
    factory.last.emitChromeCollapsed(true);
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsOneWidget);
    factory.last.emitChromeCollapsed(false);
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);
  });

  testWidgets('the chrome stays expanded while the address bar is focused',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    await focusAddress(tester);

    factory.last.emitChromeCollapsed(true);
    await tester.pumpAndSettle();

    // The page asked for a collapse, but the bar must stay visible to type.
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);
    expect(
      tester.getSize(find.byKey(const ValueKey('browser-top-chrome'))).height,
      greaterThan(0),
    );
  });

  testWidgets('the chrome stays expanded while the find bar is open',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Find in page'));
    await tester.pumpAndSettle();

    factory.last.emitChromeCollapsed(true);
    await tester.pumpAndSettle();

    expect(find.byKey(const ValueKey('find-in-page-bar')), findsOneWidget);
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);
  });

  testWidgets('switching tabs force-expands the chrome', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    factory.last.emitChromeCollapsed(true);
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsOneWidget);

    // Opening a second tab activates it, and the chrome comes back.
    browserWorkspace.newTab(url: 'http://gpu.tunn:3000');
    await tester.pumpAndSettle();

    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);
    expect(
      tester.getSize(find.byKey(const ValueKey('browser-top-chrome'))).height,
      greaterThan(0),
    );
  });

  testWidgets('Clear site data asks for confirmation first', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Clear site data'));
    await tester.pumpAndSettle();

    expect(
      find.text('Clear cookies, cache, and site storage for all sites?'),
      findsOneWidget,
    );

    // Cancelling leaves the site data alone.
    await tester.tap(find.text('Cancel'));
    await tester.pumpAndSettle();
    expect(factory.last.siteDataClears, 0);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Clear site data'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Clear'));
    await tester.pumpAndSettle();

    expect(factory.last.siteDataClears, 1);
    expect(find.text('Site data cleared'), findsOneWidget);
  });

  testWidgets('switching tabs closes the find bar and clears its highlights',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Find in page'));
    await tester.pumpAndSettle();
    expect(findBar, findsOneWidget);

    final other = browserWorkspace.newTab(url: 'http://gpu.tunn:3000');
    await tester.pumpAndSettle();

    expect(browserWorkspace.activeTab!.id, other.id);
    expect(findBar, findsNothing);
    expect(factory.drivers.first.findClears, 1);
  });

  testWidgets('the address bar suggests bookmarks and nodes while focused',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveBookmarks([
      BrowserBookmark(
        url: 'http://box.tunn:3000',
        title: 'Box dev',
        createdAt: DateTime.utc(2026),
      ),
    ]);
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.loadPersisted();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'laptop', online: true, platform: 'darwin/arm64'),
    ]);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    // Nothing is offered until the bar is focused.
    expect(find.byKey(const ValueKey('address-suggestions')), findsNothing);

    // Focusing on the home state offers the pinned bookmark and the online node.
    await focusAddress(tester);
    expect(find.byKey(const ValueKey('address-suggestions')), findsOneWidget);
    expect(find.text('laptop.tunn'), findsOneWidget);

    // Typing filters the dropdown to the matching bookmark.
    await tester.enterText(addressField, 'box');
    await tester.pumpAndSettle();
    expect(find.text('Box dev'), findsWidgets);
    expect(find.text('laptop.tunn'), findsNothing);

    // Tapping the suggestion navigates and dismisses the dropdown.
    await tester.tap(
      find.byKey(const ValueKey('suggestion-bookmark-http://box.tunn:3000')),
    );
    await tester.pumpAndSettle();

    expect(factory.last.loads, ['http://box.tunn:3000']);
    expect(find.byKey(const ValueKey('address-suggestions')), findsNothing);
    // Selecting leaves the editing form, back to the clean display.
    expect(addressField, findsNothing);
    expect(addressDisplay, findsOneWidget);
    expect(addressText(tester), 'box.tunn:3000');
  });

  testWidgets('a node suggestion opens the port picker', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    await focusAddress(tester);

    await tester.tap(
      find.byKey(const ValueKey('suggestion-node-http://laptop.tunn')),
    );
    await tester.pumpAndSettle();

    // The port picker is offered instead of a bare navigation.
    expect(find.text('Custom port'), findsOneWidget);
    expect(factory.drivers, isEmpty);
  });

  testWidgets('the address bar clear button shows only while focused with text',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(
      wrap(browserWorkspace, roomController, initialUrl: 'laptop.tunn:8080'),
    );
    await tester.pumpAndSettle();

    // Unfocused, with text: the bar is a read-only, ellipsizing display in the
    // clean host form, with no editable field to clip the port.
    expect(addressText(tester), 'laptop.tunn:8080');
    expect(addressDisplay, findsOneWidget);
    expect(addressField, findsNothing);
    expect(find.byTooltip('Clear'), findsNothing);

    // Focusing swaps in the editable field, restores the full URL, and offers
    // the clear button.
    await focusAddress(tester);
    expect(addressText(tester), 'http://laptop.tunn:8080');
    expect(addressField, findsOneWidget);
    expect(find.byTooltip('Clear'), findsOneWidget);

    // Focused, empty: nothing left to clear.
    await tester.enterText(addressField, '');
    await tester.pumpAndSettle();
    expect(find.byTooltip('Clear'), findsNothing);
  });

  testWidgets(
      'focusing the address bar on an active page lists bookmarks and nodes',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveBookmarks([
      BrowserBookmark(
        url: 'http://box.tunn:3000',
        title: 'Box dev',
        createdAt: DateTime.utc(2026),
      ),
    ]);
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.loadPersisted();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'laptop', online: true, platform: 'darwin/arm64'),
    ]);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();
    browserWorkspace.newTab(url: 'http://grafana.tunn:3000/dashboards');
    await tester.pump();
    factory.last.navigation.value =
        navigationState(url: 'http://grafana.tunn:3000/dashboards');
    await tester.pump();

    // Unfocused: the clean host form fits a narrow phone screen.
    expect(addressText(tester), 'grafana.tunn:3000/dashboards');
    expect(find.byKey(const ValueKey('address-suggestions')), findsNothing);

    // Focusing restores the full URL and selects it all.
    await focusAddress(tester);
    expect(addressText(tester), 'http://grafana.tunn:3000/dashboards');
    final editable = tester.widget<EditableText>(
      find.byType(EditableText).first,
    );
    expect(editable.controller.selection.baseOffset, 0);
    expect(
      editable.controller.selection.extentOffset,
      editable.controller.text.length,
    );

    // …and the top Bookmarks and Online Nodes appear at once, without the user
    // having to clear the field first.
    expect(find.byKey(const ValueKey('address-suggestions')), findsOneWidget);
    expect(find.text('Box dev'), findsOneWidget);
    expect(find.text('laptop.tunn'), findsOneWidget);

    // Typing filters the list down to the matching bookmark.
    await tester.enterText(addressField, 'box');
    await tester.pumpAndSettle();
    expect(find.text('Box dev'), findsOneWidget);
    expect(find.text('laptop.tunn'), findsNothing);
  });

  testWidgets('tapping the scrim dismisses the overlay and restores the host',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveBookmarks([
      BrowserBookmark(
        url: 'http://box.tunn:3000',
        title: 'Box dev',
        createdAt: DateTime.utc(2026),
      ),
    ]);
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.loadPersisted();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();
    browserWorkspace.newTab(url: 'http://grafana.tunn:3000/dashboards');
    await tester.pump();
    factory.last.navigation.value =
        navigationState(url: 'http://grafana.tunn:3000/dashboards');
    await tester.pump();

    await focusAddress(tester);
    final scrim = find.byKey(const ValueKey('address-suggestions-scrim'));
    expect(scrim, findsOneWidget);
    expect(find.byKey(const ValueKey('address-suggestions')), findsOneWidget);

    // Tap low on the scrim, below the dropdown, to blur the bar.
    final rect = tester.getRect(scrim);
    await tester.tapAt(Offset(rect.center.dx, rect.bottom - 20));
    await tester.pumpAndSettle();

    expect(find.byKey(const ValueKey('address-suggestions')), findsNothing);
    // Blurring swaps the editable field back for the read-only display.
    expect(addressField, findsNothing);
    expect(addressDisplay, findsOneWidget);
    // The unfocused bar is back to the clean host form.
    expect(addressText(tester), 'grafana.tunn:3000/dashboards');
  });

  testWidgets('a horizontal swipe on the bottom toolbar switches tabs',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();
    browserWorkspace.newTab(url: 'http://a.tunn:3000');
    browserWorkspace.newTab(url: 'http://b.tunn:8080');
    await tester.pumpAndSettle();
    expect(browserWorkspace.activeIndex, 1);

    // A leftward swipe from the last tab has nowhere to go: it is a no-op.
    await tester.fling(find.byTooltip('Tabs'), const Offset(-300, 0), 1000);
    await tester.pumpAndSettle();
    expect(browserWorkspace.activeIndex, 1);

    // A rightward swipe steps back to the previous tab.
    await tester.fling(find.byTooltip('Tabs'), const Offset(300, 0), 1000);
    await tester.pumpAndSettle();
    expect(browserWorkspace.activeIndex, 0);

    // …and a leftward swipe steps forward again.
    await tester.fling(find.byTooltip('Tabs'), const Offset(-300, 0), 1000);
    await tester.pumpAndSettle();
    expect(browserWorkspace.activeIndex, 1);
  });

  /// The tab ids whose view is mounted: the [IndexedStack] children that are not
  /// the zero-cost `SizedBox.shrink()` placeholder, in tab order.
  List<String> mountedTabIds(WidgetTester tester) {
    final stack = tester.widget<IndexedStack>(find.byType(IndexedStack));
    final ids = <String>[];
    for (final child in stack.children) {
      final keyed = child as KeyedSubtree;
      if (keyed.child is! SizedBox) {
        ids.add((keyed.key! as ValueKey<String>).value);
      }
    }
    return ids;
  }

  testWidgets('restores the tabs and mounts only the active tab view',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    // A previous session: three tabs, the middle one active.
    await storage.saveTabSession(
      const BrowserTabSession(
        urls: ['http://a.tunn:3000', 'http://b.tunn:8080', 'http://c.tunn:9090'],
        activeIndex: 1,
      ),
    );
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.loadPersisted();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    final tabs = browserWorkspace.tabs;
    expect(tabs.map((tab) => tab.url), [
      'http://a.tunn:3000',
      'http://b.tunn:8080',
      'http://c.tunn:9090',
    ]);
    expect(browserWorkspace.activeIndex, 1);

    // Only the active tab has a view; the two background tabs are placeholders,
    // so no `WKWebView` is created for them at startup.
    expect(mountedTabIds(tester), [tabs[1].id]);
    // And no view was told to load before it is mounted.
    expect(factory.drivers.every((driver) => driver.loads.isEmpty), isTrue);

    // Switching to the first tab mounts it and keeps the second mounted.
    browserWorkspace.switchTab(tabs[0].id);
    await tester.pumpAndSettle();
    expect(mountedTabIds(tester), [tabs[0].id, tabs[1].id]);

    // The tab switcher lists every restored tab with the active one selected.
    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();
    final sheet = find.byType(TabSwitcherSheet);
    expect(
      find.descendant(of: sheet, matching: find.text('a.tunn:3000')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: sheet, matching: find.text('b.tunn:8080')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: sheet, matching: find.text('c.tunn:9090')),
      findsOneWidget,
    );
    expect(
      tester
          .widget<ListTile>(find.byKey(ValueKey('tab-row-${tabs[0].id}')))
          .selected,
      isTrue,
    );
  });

  testWidgets('a load error with an empty URL falls back to the tab URL',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://gpu.tunn:3000');
    await tester.pump();
    factory.last.navigation.value = navigationState(url: 'http://gpu.tunn:3000');
    // A provisional failure carries no URL: the `WKWebView`'s own `url` is nil.
    factory.last.error.value = const BrowserLoadError(
      url: '',
      code: browserCannotConnectToHostErrorCode,
      message: 'Could not connect to the server.',
    );
    await tester.pump();

    expect(
      tester.widget<Text>(find.byKey(const ValueKey('load-error-title'))).data,
      'gpu is offline',
    );
    expect(
      tester.widget<Text>(find.byKey(const ValueKey('load-error-hint'))).data,
      contains('gpu'),
    );
    // The address bar keeps the attempted URL instead of reverting.
    expect(addressText(tester), 'gpu.tunn:3000');
  });

  testWidgets('the load error is a full-page view with Retry and Nodes',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://example.com:9999');
    await tester.pump();
    factory.last.navigation.value =
        navigationState(url: 'http://example.com:9999');
    factory.last.error.value = const BrowserLoadError(
      url: 'http://example.com:9999',
      code: browserCannotConnectToHostErrorCode,
      message: 'Could not connect to the server.',
    );
    await tester.pump();

    // The failure fills the whole web-view area rather than a strip.
    final errorView = find.byKey(const ValueKey('browser-error'));
    expect(errorView, findsOneWidget);
    expect(
      tester.getRect(errorView),
      tester.getRect(find.byType(IndexedStack)),
    );

    expect(
      tester.widget<Text>(find.byKey(const ValueKey('load-error-title'))).data,
      "Can't reach example.com",
    );
    expect(find.byIcon(Icons.cloud_off_rounded), findsOneWidget);
    expect(
      tester.widget<Text>(find.byKey(const ValueKey('load-error-detail'))).data,
      'Could not connect to the server.',
    );
    expect(find.byKey(const ValueKey('load-error-retry')), findsOneWidget);
    expect(find.byKey(const ValueKey('load-error-nodes')), findsOneWidget);

    // Retry clears the error and reloads the failed URL.
    await tester.tap(find.byKey(const ValueKey('load-error-retry')));
    await tester.pump();
    expect(factory.last.clears, 1);
    expect(factory.last.loads.last, 'http://example.com:9999');
    expect(errorView, findsNothing);

    // The Nodes action offers the room's nodes, which open the port picker.
    factory.last.error.value = const BrowserLoadError(
      url: 'http://example.com:9999',
      code: browserCannotConnectToHostErrorCode,
      message: 'Could not connect to the server.',
    );
    await tester.pump();
    await tester.tap(find.byKey(const ValueKey('load-error-nodes')));
    await tester.pumpAndSettle();
    await tester.tap(find.text('laptop'));
    await tester.pumpAndSettle();
    expect(find.text('Custom port'), findsOneWidget);
  });

  testWidgets('an offline node failure uses the offline headline and icon',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://gpu.tunn:3000');
    await tester.pump();
    factory.last.navigation.value = navigationState(url: 'http://gpu.tunn:3000');
    factory.last.error.value = const BrowserLoadError(
      url: 'http://gpu.tunn:3000',
      code: browserCannotConnectToHostErrorCode,
      message: 'Could not connect to the server.',
    );
    await tester.pump();

    expect(
      tester.widget<Text>(find.byKey(const ValueKey('load-error-title'))).data,
      'gpu is offline',
    );
    expect(find.byIcon(Icons.wifi_off_rounded), findsOneWidget);
  });

  testWidgets('a fresh load shows a connecting state that dismisses',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://laptop.tunn:3000');
    await tester.pump();
    // Nothing has painted yet: the viewport would otherwise be dead black.
    factory.last.navigation.value = navigationState(
      url: 'http://laptop.tunn:3000',
      title: '',
      isLoading: true,
      progress: 0.05,
    );
    await tester.pump();

    final connecting = find.byKey(const ValueKey('browser-connecting'));
    expect(connecting, findsOneWidget);
    expect(
      tester.widget<Text>(find.byKey(const ValueKey('connecting-label'))).data,
      'Connecting to laptop.tunn…',
    );

    // Progress advances: the document is painting, so the state goes away.
    factory.last.navigation.value = navigationState(
      url: 'http://laptop.tunn:3000',
      isLoading: true,
      progress: 0.6,
    );
    await tester.pump();
    expect(connecting, findsNothing);

    // The load finishes: still nothing.
    factory.last.navigation.value = navigationState(
      url: 'http://laptop.tunn:3000',
    );
    await tester.pump();
    expect(connecting, findsNothing);

    // A later load on a tab that has already rendered a page is not covered;
    // the page it is leaving stays visible.
    factory.last.navigation.value = navigationState(
      url: 'http://laptop.tunn:3000/next',
      isLoading: true,
      progress: 0.02,
    );
    await tester.pump();
    expect(connecting, findsNothing);
  });

  testWidgets('a failed load shows the error, never the connecting state',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    browserWorkspace.newTab(url: 'http://example.com:9999');
    await tester.pump();
    factory.last.navigation.value = navigationState(
      url: 'http://example.com:9999',
      isLoading: true,
      progress: 0.02,
    );
    await tester.pump();
    expect(find.byKey(const ValueKey('browser-connecting')), findsOneWidget);

    factory.last.error.value = const BrowserLoadError(
      url: 'http://example.com:9999',
      code: browserCannotConnectToHostErrorCode,
      message: 'Could not connect to the server.',
    );
    await tester.pump();

    expect(find.byKey(const ValueKey('browser-error')), findsOneWidget);
    expect(find.byKey(const ValueKey('browser-connecting')), findsNothing);
  });

  /// The foreground colour a `TextButton` resolves to when enabled.
  Color? buttonForeground(WidgetTester tester, Finder finder) =>
      tester
          .widget<TextButton>(finder)
          .style
          ?.foregroundColor
          ?.resolve(<WidgetState>{});

  testWidgets('the focused address bar collapses the chrome and offers Cancel',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(
      wrap(browserWorkspace, roomController, initialUrl: 'laptop.tunn:8080'),
    );
    await tester.pumpAndSettle();

    // Blurred: the star and the reload control are up next to the bar, and
    // there is no leading back button (leaving is the edge swipe).
    expect(find.byTooltip('Room'), findsNothing);
    expect(find.byTooltip('Bookmark'), findsOneWidget);
    expect(find.byTooltip('Reload page'), findsOneWidget);
    expect(find.byKey(const ValueKey('address-cancel')), findsNothing);
    final blurredLeft = tester.getTopLeft(addressDisplay).dx;

    await focusAddress(tester);

    // Focused: the peripheral chrome steps aside and Cancel takes the right
    // edge; the field keeps the bar's left inset and runs up to Cancel.
    expect(addressField, findsOneWidget);
    expect(find.byTooltip('Room'), findsNothing);
    expect(find.byTooltip('Bookmark'), findsNothing);
    expect(find.byTooltip('Reload page'), findsNothing);
    final cancel = find.byKey(const ValueKey('address-cancel'));
    expect(cancel, findsOneWidget);
    expect(tester.getTopLeft(addressField).dx, blurredLeft);
    expect(
      tester.getTopLeft(cancel).dx - tester.getTopRight(addressField).dx,
      lessThan(24),
    );

    // Cancel blurs the bar and restores the full chrome.
    await tester.tap(find.byKey(const ValueKey('address-cancel')));
    await tester.pumpAndSettle();
    expect(addressField, findsNothing);
    expect(addressDisplay, findsOneWidget);
    expect(find.byTooltip('Room'), findsNothing);
    expect(find.byTooltip('Bookmark'), findsOneWidget);
  });

  testWidgets('the header has no back button and the bar starts at the inset',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(
      wrap(browserWorkspace, roomController, initialUrl: 'laptop.tunn:8080'),
    );
    await tester.pumpAndSettle();

    final appBar = tester.widget<AppBar>(find.byType(AppBar));
    expect(appBar.leading, isNull);
    expect(appBar.automaticallyImplyLeading, isFalse);
    expect(find.byIcon(Icons.arrow_back_rounded), findsNothing);
    expect(find.byTooltip('Room'), findsNothing);
    // The address bar takes the page's edge inset rather than the screen edge
    // or a leading slot.
    expect(tester.getTopLeft(addressDisplay).dx, greaterThanOrEqualTo(12));
    expect(tester.getTopLeft(addressDisplay).dx, lessThan(40));
    // The star and reload stay in the header.
    expect(find.byTooltip('Bookmark'), findsOneWidget);
    expect(find.byTooltip('Reload page'), findsOneWidget);
  });

  testWidgets('the tab switcher shows Start page, never about:blank',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    // A blank tab plus a loaded one, so `Close all` is offered as well.
    browserWorkspace.newTab();
    browserWorkspace.newTab(url: 'http://a.tunn:3000');
    await tester.pump();

    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();

    final sheet = find.byType(TabSwitcherSheet);
    expect(sheet, findsOneWidget);
    expect(find.text('about:blank'), findsNothing);
    // The blank tab reads as a start page, and its URL line carries no scheme.
    expect(find.text('Start page'), findsOneWidget);
    expect(find.descendant(of: sheet, matching: find.text('a.tunn:3000')),
        findsOneWidget);

    // `Close all` is up with two tabs, tinted with the danger colour rather
    // than the positive accent.
    final scheme = Theme.of(tester.element(sheet)).colorScheme;
    expect(
      buttonForeground(tester, find.byKey(const ValueKey('close-all-tabs'))),
      scheme.error,
    );

    // The active row's title is accented and bold while its URL stays muted.
    final activeTitle = tester.widget<Text>(
      find.descendant(of: sheet, matching: find.text('a.tunn')),
    );
    expect(activeTitle.style?.color, scheme.primary);
    expect(activeTitle.style?.fontWeight, FontWeight.w600);
    final activeUrl = tester.widget<Text>(
      find.descendant(of: sheet, matching: find.text('a.tunn:3000')),
    );
    expect(activeUrl.style?.color, scheme.onSurfaceVariant);

    // Every row's `×` shares the right edge of `Close all`.
    final closeAll = tester.getRect(
      find.byKey(const ValueKey('close-all-tabs')),
    );
    final closes = find.byTooltip('Close tab');
    expect(closes, findsNWidgets(2));
    for (var i = 0; i < 2; i++) {
      expect(
        tester.getRect(closes.at(i)).right,
        closeAll.right,
        reason: 'the × column must line up with Close all',
      );
    }
  });

  testWidgets('the page-actions sheet bounds the zoom stepper and divides the '
      'destructive row', (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();

    // The redundant single-section `PAGE` header is gone.
    expect(find.text('PAGE'), findsNothing);

    // The zoom controls sit inside one bounded pill, each on a uniform 40×40
    // touch target, with the percentage still readable between them.
    final stepper = find.byKey(const ValueKey('page-zoom-stepper'));
    expect(stepper, findsOneWidget);
    expect(find.text('100%'), findsOneWidget);
    final zoomOut = tester.getSize(find.byTooltip('Zoom out'));
    final zoomIn = tester.getSize(find.byTooltip('Zoom in'));
    expect(zoomOut.width, greaterThanOrEqualTo(40));
    expect(zoomOut.height, greaterThanOrEqualTo(40));
    expect(zoomIn.width, greaterThanOrEqualTo(40));
    expect(zoomIn.height, greaterThanOrEqualTo(40));
    expect(
      tester.getSize(stepper).width,
      greaterThan(zoomOut.width + zoomIn.width),
    );

    // `Clear site data` is separated by a hairline divider and danger-tinted.
    final divider = find.byKey(const ValueKey('page-actions-divider'));
    expect(divider, findsOneWidget);
    expect(
      tester.getTopLeft(divider).dy,
      lessThan(tester.getTopLeft(find.text('Clear site data')).dy),
    );
    final danger = Theme.of(tester.element(stepper)).colorScheme.error;
    expect(
      tester
          .widget<Text>(find.byKey(const ValueKey('clear-site-data-label')))
          .style
          ?.color,
      danger,
    );
  });

  testWidgets('the home aligns its trailing icons, title weights and muted '
      'actions', (tester) async {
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

    // The Recent tile shows the clean host form.
    expect(find.text('grafana.tunn:8080'), findsOneWidget);

    // Bookmarks and Nodes card titles share one weight.
    final bookmarkTitle = tester.widget<Text>(find.text('Box dev'));
    final nodeTitle = tester.widget<Text>(find.text('laptop'));
    expect(bookmarkTitle.style?.fontWeight, nodeTitle.style?.fontWeight);

    // The Recent `×` sits in the same right-edge column as the Nodes trailing
    // icon.
    final nodeTrailing = tester.getRect(
      find.byKey(const ValueKey('node-trailing-laptop')),
    );
    final recentTrailing = tester.getRect(find.byTooltip('Remove recent'));
    expect(recentTrailing.right, nodeTrailing.right);
    expect(recentTrailing.width, nodeTrailing.width);

    // The `Clear` action and the `×` icons are muted, not accented.
    final scheme = Theme.of(
      tester.element(find.text('grafana.tunn:8080')),
    ).colorScheme;
    expect(
      buttonForeground(tester, find.widgetWithText(TextButton, 'Clear')),
      scheme.onSurfaceVariant,
    );
    expect(
      tester
          .widget<Icon>(
            find.descendant(
              of: find.byTooltip('Remove recent'),
              matching: find.byIcon(Icons.close_rounded),
            ),
          )
          .color,
      scheme.onSurfaceVariant,
    );
  });

  testWidgets(
      'the Home button toggles the launcher over a page without touching tabs',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'laptop', online: true),
    ]);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    expect(browserWorkspace.tabCount, 1);
    // The loaded page is on screen, not Home.
    expect(find.text('NODES'), findsNothing);

    await tester.tap(find.byKey(const ValueKey('browser-home-button')));
    await tester.pumpAndSettle();

    // Home is showing, and no tab was added, closed, or switched.
    expect(find.text('NODES'), findsOneWidget);
    expect(browserWorkspace.tabCount, 1);
    expect(browserWorkspace.activeTab!.url, 'http://box.tunn:3000');
    expect(factory.last.loads, ['http://box.tunn:3000']);

    await tester.tap(find.byKey(const ValueKey('browser-home-button')));
    await tester.pumpAndSettle();

    // Toggling back returns to the same page, again with no extra tab.
    expect(find.text('NODES'), findsNothing);
    expect(browserWorkspace.tabCount, 1);
    expect(browserWorkspace.activeTab!.url, 'http://box.tunn:3000');
  });

  testWidgets('the home has no APPS and opens a bookmark with its fullscreen',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveBookmarks([
      BrowserBookmark(
        url: 'http://laptop.tunn:7317',
        title: 'Chat',
        createdAt: DateTime.utc(2026),
        standalone: true,
      ),
    ]);
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.loadPersisted();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);

    await tester.pumpWidget(wrap(browserWorkspace, roomController));
    await tester.pumpAndSettle();

    expect(find.text('APPS'), findsNothing);
    expect(find.text('BOOKMARKS'), findsOneWidget);
    expect(find.text('Chat'), findsOneWidget);

    await tester.tap(find.text('Chat'));
    await tester.pumpAndSettle();
    factory.last.navigation.value =
        navigationState(url: 'http://laptop.tunn:7317');
    await tester.pumpAndSettle();

    expect(factory.last.loads, ['http://laptop.tunn:7317']);
    expect(browserWorkspace.activeStandalone, isTrue);
    // Fullscreen hides only the header; the bottom toolbar stays.
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsNothing);
    expect(find.byKey(const ValueKey('browser-bottom-chrome')), findsOneWidget);
    expect(find.byKey(const ValueKey('standalone-pill')), findsNothing);
  });

  testWidgets('pinning captures the page favicon and the home row shows it',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    final browserWorkspace = workspace(storage: storage);
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    factory.last.emitFavicon(_onePixelPng);
    await tester.tap(find.byTooltip('Bookmark'));
    await tester.pumpAndSettle();

    final pinned = browserWorkspace.bookmarks.single;
    expect(pinned.iconDataUrl, _onePixelPng);
    expect(pinned.standalone, isFalse);
    expect((await storage.loadBookmarks()).single.iconDataUrl, _onePixelPng);

    await tester.tap(find.byKey(const ValueKey('browser-home-button')));
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('bookmark-favicon')), findsOneWidget);
    expect(find.byKey(const ValueKey('bookmark-monogram')), findsNothing);
  });

  testWidgets('Fullscreen hides only the header; the bottom toolbar stays',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const []);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    final expandedBottom = tester
        .getSize(find.byKey(const ValueKey('browser-bottom-chrome')))
        .height;

    // Entered from the More sheet's `Fullscreen` row.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Fullscreen'));
    await tester.pumpAndSettle();

    expect(browserWorkspace.activeStandalone, isTrue);
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsNothing);
    expect(find.byKey(const ValueKey('address-display')), findsNothing);
    expect(find.byKey(const ValueKey('standalone-pill')), findsNothing);
    // All five toolbar slots stay, at full height.
    expect(
      tester.getSize(find.byKey(const ValueKey('browser-bottom-chrome'))).height,
      expandedBottom,
    );
    expect(find.byTooltip('Back'), findsOneWidget);
    expect(find.byTooltip('Forward'), findsOneWidget);
    expect(find.byKey(const ValueKey('browser-home-button')), findsOneWidget);
    expect(find.byTooltip('More'), findsOneWidget);

    // Scrolling the page does not slide the toolbar away in this mode.
    factory.last.emitChromeCollapsed(true);
    await tester.pumpAndSettle();
    expect(
      tester.getSize(find.byKey(const ValueKey('browser-bottom-chrome'))).height,
      expandedBottom,
    );
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);

    // `Exit fullscreen` in the same sheet brings the header back.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Exit fullscreen'));
    await tester.pumpAndSettle();
    expect(browserWorkspace.activeStandalone, isFalse);
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsOneWidget);
  });

  testWidgets('Home over a fullscreen tab shows the header again',
      (tester) async {
    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    final roomController = await room(const [
      RoomNode(name: 'laptop', online: true),
    ]);
    await pumpLoadedPage(tester, browserWorkspace, roomController);

    browserWorkspace.setStandalone(true);
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsNothing);

    await tester.tap(find.byKey(const ValueKey('browser-home-button')));
    await tester.pumpAndSettle();

    expect(find.text('NODES'), findsOneWidget);
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsOneWidget);
    expect(browserWorkspace.tabCount, 1);
  });

  testWidgets(
    'opens on the active tab; Home is an opaque surface over offstage tabs',
    (tester) async {
      final browserWorkspace = workspace();
      await browserWorkspace.ensureProxy();
      final roomController = await room(const [
        RoomNode(name: 'laptop', online: true),
      ]);
      await browserWorkspace.openUrl('http://laptop.tunn:7317/');

      await tester.pumpWidget(
        MaterialApp(
          theme: ThemeData.dark(),
          home: BrowserPage(
            workspace: browserWorkspace,
            roomController: roomController,
            palette: AppPalette.catppuccin,
          ),
        ),
      );
      await tester.pumpAndSettle();

      Offstage tabsOffstage() => tester.widget<Offstage>(
        find
            .ancestor(
              of: find.byType(IndexedStack, skipOffstage: false),
              matching: find.byType(Offstage),
            )
            .first,
      );

      // Entering the Browser with a tab open lands straight on that tab.
      expect(find.text('NODES'), findsNothing);
      expect(
        find.byKey(const ValueKey('browser-home-surface')),
        findsNothing,
      );
      expect(tabsOffstage().offstage, isFalse);
      expect(browserWorkspace.tabCount, 1);

      // The bottom Home button reaches Home: painted on an opaque backdrop,
      // with the tab IndexedStack offstage so native WKWebViews cannot bleed
      // through on iOS.
      await tester.tap(find.byKey(const ValueKey('browser-home-button')));
      await tester.pumpAndSettle();
      expect(find.text('NODES'), findsOneWidget);
      final surface = tester.widget<ColoredBox>(
        find.byKey(const ValueKey('browser-home-surface')),
      );
      expect(surface.color.a, 1.0);
      expect(tabsOffstage().offstage, isTrue);
      expect(browserWorkspace.tabCount, 1);

      // Tapping Home again toggles back to the live tab.
      await tester.tap(find.byKey(const ValueKey('browser-home-button')));
      await tester.pumpAndSettle();
      expect(find.text('NODES'), findsNothing);
      expect(tabsOffstage().offstage, isFalse);
    },
  );
}

/// A valid 1×1 PNG as a `data:` URI, standing in for a captured favicon.
const String _onePixelPng =
    'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlE'
    'QVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==';
