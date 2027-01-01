import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_surface_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_address_bar.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import 'browser_widget_test_support.dart';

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

  Future<BrowserWorkspaceController> pumpBrowser(
    WidgetTester tester, {
    List<RoomNode> nodes = const [],
    BrowserStorageRepository? storage,
    Future<TunnSocksEndpoint> Function()? startProxy,
    bool loadPersisted = false,
    String? initialUrl,
    String? url,
    void Function({bool focusAddress})? onExitToHub,
    VoidCallback? onLastTabClosed,
    VoidCallback? onFloatToTerminal,
    bool settle = false,
  }) => pumpBrowserPage(
    tester,
    drivers: factory,
    nodes: nodes,
    storage: storage,
    startProxy: startProxy,
    loadPersisted: loadPersisted,
    initialUrl: initialUrl,
    url: url,
    onExitToHub: onExitToHub,
    onLastTabClosed: onLastTabClosed,
    onFloatToTerminal: onFloatToTerminal,
    settle: settle,
  );

  /// The editable address field (present only while the bar is focused).
  final addressField = find.byKey(const ValueKey('address-field'));

  /// The read-only address display (present only while the bar is blurred).
  final addressDisplay = find.byKey(const ValueKey('address-display'));

  /// The text currently shown in the address bar.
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

  Future<void> focusAddress(WidgetTester tester) async {
    if (addressField.evaluate().isEmpty) {
      await tester.tap(addressDisplay);
    } else {
      tester.widget<TextField>(addressField).focusNode!.requestFocus();
    }
    await tester.pump();
  }

  Future<BrowserWorkspaceController> pumpLoadedPage(
    WidgetTester tester, {
    void Function({bool focusAddress})? onExitToHub,
  }) async {
    final browserWorkspace = await pumpBrowser(
      tester,
      url: 'http://box.tunn:3000',
      onExitToHub: onExitToHub,
    );
    factory.last.navigation.value = navigationState(url: 'http://box.tunn:3000');
    await tester.pump();
    return browserWorkspace;
  }

  String findCounter(WidgetTester tester) => tester
      .widget<Text>(find.byKey(const ValueKey('find-in-page-counter')))
      .data!;

  final findBar = find.byKey(const ValueKey('find-in-page-bar'));

  test('resolveBrowserSurfaceState keeps top progress bar exclusive with connecting, empty, error, and editing', () {
    final driver = FakeBrowserWebViewDriver();
    final tab = BrowserTab(
      id: 't1',
      initialUrl: 'http://workstation-a.tunn:3000/',
      driver: driver,
    );
    addTearDown(() {
      tab.dispose();
      driver.dispose();
    });

    driver.navigation.value = navigationState(
      url: 'http://workstation-a.tunn:3000/',
      title: '',
      isLoading: true,
      progress: 0.1,
    );
    expect(
      resolveBrowserSurfaceState(
        proxyStatus: BrowserProxyStatus.ready,
        hasTabs: true,
        addressEditing: false,
        activeTab: tab,
      ),
      const BrowserSurfaceState(
        body: BrowserBodyView.connecting,
        showTopProgressBar: false,
        showStopAction: true,
      ),
    );

    driver.navigation.value = navigationState(
      url: 'http://workstation-a.tunn:3000/',
      title: 'App',
    );
    driver.navigation.value = navigationState(
      url: 'http://workstation-a.tunn:3000/next',
      title: 'App',
      canGoBack: true,
      isLoading: true,
      progress: 0.4,
    );
    expect(
      resolveBrowserSurfaceState(
        proxyStatus: BrowserProxyStatus.ready,
        hasTabs: true,
        addressEditing: false,
        activeTab: tab,
      ),
      const BrowserSurfaceState(
        body: BrowserBodyView.page,
        showTopProgressBar: true,
        showStopAction: true,
      ),
    );
    expect(
      resolveBrowserSurfaceState(
        proxyStatus: BrowserProxyStatus.ready,
        hasTabs: false,
        addressEditing: false,
        activeTab: null,
      ),
      const BrowserSurfaceState(
        body: BrowserBodyView.empty,
        showTopProgressBar: false,
        showStopAction: false,
      ),
    );
    expect(
      resolveBrowserSurfaceState(
        proxyStatus: BrowserProxyStatus.ready,
        hasTabs: true,
        addressEditing: true,
        activeTab: tab,
      ).showTopProgressBar,
      isFalse,
    );
  });

  testWidgets('the AppBar star pins and unpins the active tab URL',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    final browserWorkspace = await pumpBrowser(
      tester,
      storage: storage,
      url: 'http://box.tunn:3000',
    );
    factory.last.navigation.value = navigationState(
      url: 'http://box.tunn:3000',
      title: 'Box dev',
    );
    await tester.pump();

    expect(find.byIcon(Icons.star_border_rounded), findsOneWidget);

    factory.last.emitFavicon(_onePixelPng);
    await tester.tap(find.byTooltip('Bookmark'));
    await tester.pump();

    expect(
      browserWorkspace.libraryState.isBookmarked('http://box.tunn:3000'),
      isTrue,
    );
    expect(find.byTooltip('Remove bookmark'), findsOneWidget);
    expect(find.byIcon(Icons.star_rounded), findsOneWidget);
    final pinned = browserWorkspace.libraryState.bookmarks.single;
    expect(pinned.iconDataUrl, _onePixelPng);
    expect(pinned.standalone, isTrue);
    // Pinning keeps the top AppBar visible immediately so the user can unstar
    // a misclick, while transitioning the bottom toolbar to Bookmark mode and
    // keeping Reload unique.
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsOneWidget);
    expect(find.byKey(const ValueKey('browser-home-button')), findsOneWidget);
    expect(find.byTooltip('Reload page'), findsOneWidget);
    final stored = (await storage.loadBookmarks()).single;
    expect(stored.title, 'Box dev');
    expect(stored.iconDataUrl, _onePixelPng);
    expect(stored.standalone, isTrue);

    await tester.tap(find.byTooltip('Remove bookmark'));
    await tester.pump();

    expect(browserWorkspace.libraryState.bookmarks, isEmpty);
    expect(find.byIcon(Icons.star_border_rounded), findsOneWidget);
    expect(find.byKey(const ValueKey('browser-new-tab-button')), findsOneWidget);
    expect(find.byTooltip('Reload page'), findsOneWidget);
  });

  testWidgets('the address bar clears on a blank tab and closing the last tab',
      (tester) async {
    final browserWorkspace = await pumpBrowser(
      tester,
      url: 'http://box.tunn:3000',
    );
    final tab = browserWorkspace.activeTab!;
    factory.last.navigation.value = navigationState(url: 'http://box.tunn:3000');
    await tester.pump();
    expect(addressText(tester), 'box.tunn:3000');

    browserWorkspace.newTab();
    await tester.pump();
    expect(addressText(tester), '');

    browserWorkspace.switchTab(tab.id);
    await tester.pump();
    expect(addressText(tester), 'box.tunn:3000');

    await browserWorkspace.closeTab(tab.id);
    await tester.pump();
    expect(addressText(tester), '');
    expect(browserWorkspace.tabCount, 1);

    await browserWorkspace.closeTab(browserWorkspace.activeTab!.id);
    await tester.pump();
    expect(browserWorkspace.tabCount, 0);
    expect(addressText(tester), '');
    expect(find.byKey(const ValueKey('browser-home-surface')), findsNothing);
  });

  testWidgets('the address bar is pre-filled on the very first frame',
      (tester) async {
    String? firstFrame;
    WidgetsBinding.instance.addPostFrameCallback((_) {
      firstFrame = addressText(tester);
    });

    final browserWorkspace = workspace();
    await browserWorkspace.ensureProxy();
    browserWorkspace.newTab(url: 'http://box.tunn:3000');
    await tester.pumpWidget(wrapBrowserPage(browserWorkspace));
    expect(firstFrame, 'box.tunn:3000');

    await tester.pump();
    expect(addressText(tester), 'box.tunn:3000');
  });

  testWidgets('proxy starting overlay shows unified host label and unavailable state offers Retry',
      (tester) async {
    final startGate = Completer<TunnSocksEndpoint>();
    final startingWs = workspace(startProxy: () => startGate.future);
    unawaited(startingWs.openUrl('http://workstation-a.tunn:3000/'));
    await tester.pumpWidget(wrapBrowserPage(startingWs));
    await tester.pump();

    expect(find.byKey(const ValueKey('browser-proxy-starting')), findsOneWidget);
    expect(find.text('Connecting to workstation-a.tunn…'), findsOneWidget);
    expect(find.byType(CircularProgressIndicator), findsOneWidget);
    expect(find.byType(LinearProgressIndicator), findsNothing);

    await pumpBrowser(
      tester,
      startProxy: () async => throw const AppFailure('no engine'),
    );
    expect(find.text('Browsing is unavailable'), findsOneWidget);
    expect(find.textContaining('no engine'), findsOneWidget);
    expect(find.text('Retry'), findsOneWidget);
  });

  testWidgets('submitting address bar dispatches normalized URL and initialUrl loads immediately',
      (tester) async {
    await pumpBrowser(
      tester,
      nodes: const [RoomNode(name: 'laptop', status: NodeStatus.online)],
    );

    await focusAddress(tester);
    await tester.enterText(addressField, 'laptop:8080');
    await tester.testTextInput.receiveAction(TextInputAction.go);
    await tester.pump();

    expect(factory.last.loads, ['http://laptop.tunn:8080']);
    expect(find.text('laptop.tunn:8080'), findsOneWidget);

    await tester.pumpWidget(const SizedBox.shrink());
    await pumpBrowser(tester, initialUrl: 'laptop.tunn:3000');
    expect(factory.last.loads, ['http://laptop.tunn:3000']);
  });

  testWidgets('navigation controls (back, forward, reload) and host icons reflect tab state',
      (tester) async {
    await pumpBrowser(tester, url: 'http://laptop.tunn:8080');
    factory.last.navigation.value = navigationState(canGoBack: true);
    await tester.pump();

    // Tunnel icon + single AppBar Reload control.
    expect(find.byIcon(Icons.vpn_lock_rounded), findsOneWidget);
    expect(find.byTooltip('Reload page'), findsOneWidget);
    expect(find.byIcon(Icons.refresh_rounded), findsOneWidget);

    await tester.tap(find.byTooltip('Reload page'));
    await tester.pump();
    expect(factory.last.reloads, 1);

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
      url: 'https://example.com',
      canGoBack: true,
      canGoForward: true,
    );
    await tester.pump();
    expect(find.byIcon(Icons.lock_outline_rounded), findsOneWidget);
    expect(find.byIcon(Icons.vpn_lock_rounded), findsNothing);

    await tester.tap(find.byTooltip('Forward'));
    await tester.pump();
    expect(factory.last.forwards, 1);

    factory.last.navigation.value = navigationState(url: 'http://example.com');
    await tester.pump();
    expect(find.byIcon(Icons.language_rounded), findsOneWidget);
  });

  testWidgets('Web mode 5-button toolbar: + New tab opens in-browser Start Page without focusing keyboard or duplicating blank tabs, and TabSwitcherSheet omits New tab',
      (tester) async {
    final exits = <bool>[];
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveBookmarks([
      BrowserBookmark(
        url: 'http://grafana.tunn:3001',
        title: 'Grafana',
        createdAt: DateTime.utc(2026, 12, 30),
      ),
    ]);
    await storage.saveRecents(['http://dev-laptop.tunn:5173/docs']);

    final browserWorkspace = await pumpBrowser(
      tester,
      storage: storage,
      loadPersisted: true,
      url: 'http://workstation-a.tunn:3000',
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
    );

    // Web mode toolbar has 5 buttons: Back, Forward, + New tab, Tabs, More — no Home.
    expect(find.byTooltip('Back'), findsOneWidget);
    expect(find.byTooltip('Forward'), findsOneWidget);
    expect(find.byKey(const ValueKey('browser-new-tab-button')), findsOneWidget);
    expect(find.byTooltip('Tabs'), findsOneWidget);
    expect(find.byTooltip('More'), findsOneWidget);
    expect(find.byKey(const ValueKey('browser-home-button')), findsNothing);

    // TabSwitcherSheet omits duplicate New tab row.
    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();
    expect(find.text('New tab'), findsNothing);
    await tester.binding.handlePopRoute();
    await tester.pumpAndSettle();

    // Tapping + New tab stays in BrowserPage and renders BrowserStartPageView
    // with Bookmarks above Recent and without auto-focusing the address bar.
    await tester.tap(find.byKey(const ValueKey('browser-new-tab-button')));
    await tester.pump();

    expect(exits, isEmpty);
    expect(browserWorkspace.tabCount, 2);
    expect(browserWorkspace.activeTab?.hasPage, isFalse);
    expect(find.byKey(const ValueKey('browser-start-page')), findsOneWidget);
    expect(addressField, findsNothing);
    expect(find.text('BOOKMARKS'), findsOneWidget);
    expect(find.text('RECENT'), findsOneWidget);
    expect(
      tester.getTopLeft(find.text('BOOKMARKS')).dy,
      lessThan(tester.getTopLeft(find.text('RECENT')).dy),
    );
    expect(find.text('Grafana'), findsOneWidget);
    expect(find.text('dev-laptop:5173/docs'), findsOneWidget);

    // Tapping + New tab again while already on an empty Start Page does not stack blank tabs.
    await tester.tap(find.byKey(const ValueKey('browser-new-tab-button')));
    await tester.pump();
    expect(browserWorkspace.tabCount, 2);

    // Tapping a recent URL navigates the blank tab in place without leaving an orphan blank tab.
    await tester.tap(find.text('dev-laptop:5173/docs'));
    await tester.pump();
    expect(browserWorkspace.tabCount, 2);
    expect(browserWorkspace.activeTab?.url, 'http://dev-laptop.tunn:5173/docs');
    expect(find.byKey(const ValueKey('browser-start-page')), findsNothing);
  });

  testWidgets('Start Page renders empty state when Bookmarks and Recent are empty',
      (tester) async {
    final browserWorkspace = await pumpBrowser(
      tester,
      url: 'http://workstation-a.tunn:3000',
    );
    await tester.tap(find.byKey(const ValueKey('browser-new-tab-button')));
    await tester.pump();

    expect(browserWorkspace.tabCount, 2);
    expect(find.byKey(const ValueKey('browser-start-page')), findsOneWidget);
    expect(find.text('Start page'), findsOneWidget);
    expect(find.textContaining('Enter a URL or *.tunn:<port>'), findsOneWidget);
  });

  testWidgets('swiping a tab left or tapping × closes it without a SnackBar',
      (tester) async {
    final browserWorkspace = await pumpBrowser(tester);

    browserWorkspace.newTab(url: 'http://a.tunn:3000');
    browserWorkspace.newTab(url: 'http://b.tunn:8080');
    await tester.pump();

    expect(
      find.descendant(of: find.byTooltip('Tabs'), matching: find.text('2')),
      findsOneWidget,
    );

    // Swipe left on second tab -> closes without SnackBar.
    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();
    expect(find.text('New tab'), findsNothing);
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
    final second = browserWorkspace.tabs[1];
    await tester.drag(
      find.byKey(ValueKey('dismiss-${second.id}')),
      const Offset(-500, 0),
    );
    await tester.pumpAndSettle();
    expect(find.byType(TabSwitcherSheet), findsNothing);
    expect(browserWorkspace.tabCount, 1);
    expect(browserWorkspace.activeTab?.url, 'http://a.tunn:3000');
    expect(find.byType(SnackBar), findsNothing);

    // Tapping × close button also closes without SnackBar.
    browserWorkspace.newTab(url: 'http://b.tunn:8080');
    await tester.pump();
    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();
    expect(find.byTooltip('Close tab'), findsNWidgets(2));
    await tester.tap(find.byTooltip('Close tab').first);
    await tester.pumpAndSettle();
    expect(find.byType(TabSwitcherSheet), findsNothing);
    expect(browserWorkspace.tabCount, 1);
    expect(browserWorkspace.activeTab?.url, 'http://b.tunn:8080');
    expect(find.byType(SnackBar), findsNothing);
  });

  testWidgets('Close all confirms with >1 tab, is hidden with 1 tab, and exits to hub',
      (tester) async {
    final exits = <bool>[];
    final browserWorkspace = await pumpBrowser(
      tester,
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
    );

    // 1 tab: Close all is hidden; row × closes it and exits to hub.
    browserWorkspace.newTab(url: 'http://a.tunn:3000');
    await tester.pump();
    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('close-all-tabs')), findsNothing);
    expect(find.byTooltip('Close tab'), findsOneWidget);

    await tester.tap(find.byTooltip('Close tab'));
    await tester.pumpAndSettle();
    await tester.pump();
    expect(find.byType(AlertDialog), findsNothing);
    expect(browserWorkspace.tabCount, 0);
    expect(exits, [false]);

    // 2 tabs: Close all prompts for confirmation; Cancel keeps tabs, Confirm clears & exits.
    exits.clear();
    await tester.pumpWidget(const SizedBox.shrink());
    final ws2 = await pumpBrowser(
      tester,
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
    );
    ws2.newTab(url: 'http://a.tunn:3000');
    ws2.newTab(url: 'http://b.tunn:8080');
    await tester.pump();

    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(const ValueKey('close-all-tabs')));
    await tester.pumpAndSettle();
    expect(find.text('Close 2 tabs?'), findsOneWidget);
    await tester.tap(find.text('Cancel'));
    await tester.pumpAndSettle();
    expect(ws2.tabCount, 2);
    expect(exits, isEmpty);

    await tester.tap(find.byKey(const ValueKey('close-all-tabs')));
    await tester.pumpAndSettle();
    await tester.tap(find.widgetWithText(FilledButton, 'Close all'));
    await tester.pumpAndSettle();
    await tester.pump();
    expect(ws2.tabCount, 0);
    expect(find.byType(TabSwitcherSheet), findsNothing);
    expect(exits, [false]);
  });

  testWidgets('the port sheet offers quick ports and stays above the soft keyboard',
      (tester) async {
    const node = RoomNode(name: 'laptop', status: NodeStatus.online);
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

    final field = tester.getRect(find.byType(TextField));
    expect(field.bottom, lessThanOrEqualTo(keyboardTop));
    for (final label in ['3000', '5173', '8000', '8080', 'Custom port']) {
      expect(find.text(label), findsOneWidget);
    }
  });

  testWidgets('page actions: disabled without page, Copy URL, Page zoom, and Clear site data confirmation',
      (tester) async {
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

    // 1. Without a page: Copy/Find/Zoom disabled; Clear site data enabled.
    await pumpBrowser(tester);
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    bool enabled(String label) => tester
        .widget<ListTile>(
          find.ancestor(of: find.text(label), matching: find.byType(ListTile)),
        )
        .enabled;
    expect(enabled('Reload'), isFalse);
    expect(enabled('Copy URL'), isFalse);
    expect(enabled('Find in page'), isFalse);
    expect(enabled('Page zoom'), isFalse);
    expect(enabled('Clear site data'), isTrue);
    await tester.binding.handlePopRoute();
    await tester.pumpAndSettle();
    await tester.pumpWidget(const SizedBox.shrink());

    // 2. With a loaded page: Copy URL, Page zoom (A+/reset/A-), Clear site data.
    final browserWorkspace = await pumpLoadedPage(tester);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Copy URL'));
    await tester.pumpAndSettle();
    expect(copied, 'http://box.tunn:3000');
    expect(find.text('URL copied'), findsOneWidget);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    expect(find.text('Desktop site'), findsNothing);
    expect(find.text('100%'), findsOneWidget);
    await tester.tap(find.byTooltip('Zoom in'));
    await tester.pumpAndSettle();
    expect(browserWorkspace.tabState.pageZoom, 1.15);
    expect(factory.last.pageZooms, [1.15]);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    expect(find.text('115%'), findsOneWidget);
    await tester.tap(find.byKey(const ValueKey('page-zoom-reset')));
    await tester.pumpAndSettle();
    expect(browserWorkspace.tabState.pageZoom, 1.0);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.byTooltip('Zoom out'));
    await tester.pumpAndSettle();
    expect(browserWorkspace.tabState.pageZoom, 0.9);
    expect(factory.last.pageZooms, [1.15, 1.0, 0.9]);

    // Clear site data asks for confirmation.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Clear site data'));
    await tester.pumpAndSettle();
    expect(
      find.text('Clear cookies, cache, and site storage for all sites?'),
      findsOneWidget,
    );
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

  testWidgets(
    'Find in page steps matches, ignores out-of-order completions, and clears on close, tab switch, or dispose',
    (tester) async {
      final browserWorkspace = await pumpLoadedPage(tester);
      expect(findBar, findsNothing);

      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Find in page'));
      await tester.pumpAndSettle();

      expect(findBar, findsOneWidget);
      final field = find.byKey(const ValueKey('find-in-page-field'));
      expect(findCounter(tester), '0/0');

      await tester.enterText(field, 'nothing');
      await tester.pump();
      expect(findCounter(tester), '0/0');

      await tester.enterText(field, '');
      await tester.pump();
      expect(factory.last.findClears, 1);

      factory.last.finds.clear();
      factory.last.findResult = const BrowserFindResult(
        activeMatch: 2,
        totalMatches: 5,
      );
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

      // Out-of-order async completion ignored by generation guard.
      final firstQuery = Completer<BrowserFindResult>();
      final secondQuery = Completer<BrowserFindResult>();
      factory.last.onFindInPage = (query, {required forward}) =>
          query == 'a' ? firstQuery.future : secondQuery.future;

      await tester.enterText(field, 'a');
      await tester.pump();
      await tester.enterText(field, 'ab');
      await tester.pump();
      secondQuery.complete(
        const BrowserFindResult(activeMatch: 1, totalMatches: 2),
      );
      await tester.pump();
      expect(findCounter(tester), '1/2');
      firstQuery.complete(
        const BrowserFindResult(activeMatch: 4, totalMatches: 9),
      );
      await tester.pump();
      expect(findCounter(tester), '1/2');
      factory.last.onFindInPage = null;

      await tester.tap(find.byTooltip('Close find'));
      await tester.pump();
      expect(findBar, findsNothing);
      expect(factory.last.findClears, 2);

      // Switching tabs closes find bar and clears highlights on previous tab.
      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Find in page'));
      await tester.pumpAndSettle();
      final other = browserWorkspace.newTab(url: 'http://gpu.tunn:3000');
      await tester.pump();
      expect(browserWorkspace.activeTab!.id, other.id);
      expect(findBar, findsNothing);
      expect(factory.drivers.first.findClears, 3);

      // Disposing BrowserPage while find bar is open clears highlights on active tab.
      factory.last.navigation.value = navigationState(url: 'http://gpu.tunn:3000');
      await tester.pump();
      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Find in page'));
      await tester.pumpAndSettle();
      final clearsBeforeDispose = factory.last.findClears;
      await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
      await tester.pump();
      expect(factory.last.findClears, clearsBeforeDispose + 1);
    },
  );

  testWidgets(
    'chrome collapses on scroll, restores via reveal strip/scroll-up, stays expanded during address focus or find, and expands on tab switch',
    (tester) async {
      final browserWorkspace = await pumpLoadedPage(tester);

      final expandedTop = tester
          .getSize(find.byKey(const ValueKey('browser-top-chrome')))
          .height;
      final expandedBottom = tester
          .getSize(find.byKey(const ValueKey('browser-bottom-chrome')))
          .height;
      expect(expandedTop, greaterThan(0));
      expect(expandedBottom, greaterThan(0));
      expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);

      // Collapse on scroll down -> reveal strip appears.
      factory.last.emitChromeCollapsed(true);
      await tester.pumpAndSettle();
      expect(
        tester.getSize(find.byKey(const ValueKey('browser-top-chrome'))).height,
        0,
      );
      expect(
        tester
            .getSize(find.byKey(const ValueKey('browser-bottom-chrome')))
            .height,
        0,
      );
      expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsOneWidget);

      // Tap reveal strip -> restores chrome.
      await tester.tap(find.byKey(const ValueKey('chrome-reveal-strip')));
      await tester.pumpAndSettle();
      expect(
        tester.getSize(find.byKey(const ValueKey('browser-top-chrome'))).height,
        expandedTop,
      );
      expect(
        tester
            .getSize(find.byKey(const ValueKey('browser-bottom-chrome')))
            .height,
        expandedBottom,
      );

      // Scroll up also restores chrome.
      factory.last.emitChromeCollapsed(true);
      await tester.pumpAndSettle();
      factory.last.emitChromeCollapsed(false);
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);

      // Address bar focus guards against collapse.
      await focusAddress(tester);
      factory.last.emitChromeCollapsed(true);
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);
      await tester.tap(find.byKey(const ValueKey('address-cancel')));
      await tester.pump();
      factory.last.emitChromeCollapsed(false);
      await tester.pump();

      // Find bar guards against collapse.
      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Find in page'));
      await tester.pumpAndSettle();
      factory.last.emitChromeCollapsed(true);
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);
      await tester.tap(find.byTooltip('Close find'));
      await tester.pump();

      // Tab switch force-expands collapsed chrome.
      factory.last.emitChromeCollapsed(true);
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsOneWidget);
      browserWorkspace.newTab(url: 'http://gpu.tunn:3000');
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);
    },
  );

  testWidgets('address bar suggests bookmarks/nodes, selects all on focus, dismisses via scrim, opens port picker for node, and keeps consistent height',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveBookmarks([
      BrowserBookmark(
        url: 'http://box.tunn:3000',
        title: 'Box dev',
        createdAt: DateTime.utc(2026),
        standalone: false,
      ),
    ]);
    final browserWorkspace = await pumpBrowser(
      tester,
      storage: storage,
      loadPersisted: true,
      nodes: const [
        RoomNode(
          name: 'laptop',
          status: NodeStatus.online,
          platform: 'darwin/arm64',
        ),
      ],
    );

    // Nothing offered until focused; node suggestion opens port picker.
    expect(find.byKey(const ValueKey('address-suggestions')), findsNothing);
    await focusAddress(tester);
    expect(find.byKey(const ValueKey('address-suggestions')), findsOneWidget);
    expect(find.text('laptop.tunn'), findsOneWidget);

    await tester.tap(
      find.byKey(const ValueKey('suggestion-node-http://laptop.tunn')),
    );
    await tester.pumpAndSettle();
    expect(find.text('Custom port'), findsOneWidget);
    expect(factory.drivers, isEmpty);
    await tester.binding.handlePopRoute();
    await tester.pumpAndSettle();

    // Active page: blurred host form, consistent height across states, full URL selected on focus.
    browserWorkspace.newTab(url: 'http://grafana.tunn:3000/dashboards');
    await tester.pump();
    factory.last.navigation.value = navigationState(
      url: 'http://grafana.tunn:3000/dashboards',
    );
    await tester.pump();

    expect(addressText(tester), 'grafana.tunn:3000/dashboards');
    expect(find.byTooltip('Clear'), findsNothing);
    final blurredHeight = tester.getSize(addressDisplay).height;
    final blurredLeft = tester.getTopLeft(addressDisplay).dx;

    await focusAddress(tester);
    expect(addressText(tester), 'http://grafana.tunn:3000/dashboards');
    expect(find.byTooltip('Clear'), findsOneWidget);
    expect(find.byTooltip('Bookmark'), findsNothing);
    expect(find.byTooltip('Reload page'), findsNothing);
    final cancel = find.byKey(const ValueKey('address-cancel'));
    expect(cancel, findsOneWidget);
    expect(tester.getTopLeft(addressField).dx, blurredLeft);
    expect(
      tester.getTopLeft(cancel).dx - tester.getTopRight(addressField).dx,
      lessThan(24),
    );
    expect(tester.getSize(addressField).height, blurredHeight);

    final editable = tester.widget<EditableText>(
      find.byType(EditableText).first,
    );
    expect(editable.controller.selection.baseOffset, 0);
    expect(
      editable.controller.selection.extentOffset,
      editable.controller.text.length,
    );
    expect(find.text('Box dev'), findsOneWidget);
    expect(find.text('laptop.tunn'), findsOneWidget);

    // Clear button empties field, hides itself, and keeps height.
    await tester.tap(find.byTooltip('Clear'));
    await tester.pump();
    expect(addressText(tester), isEmpty);
    expect(find.byTooltip('Clear'), findsNothing);
    expect(tester.getSize(addressField).height, blurredHeight);

    // Tapping scrim dismisses overlay and restores clean host display.
    final scrim = find.byKey(const ValueKey('address-suggestions-scrim'));
    final rect = tester.getRect(scrim);
    await tester.tapAt(Offset(rect.center.dx, rect.bottom - 20));
    await tester.pump();
    expect(find.byKey(const ValueKey('address-suggestions')), findsNothing);
    expect(addressText(tester), 'grafana.tunn:3000/dashboards');

    // Re-focusing and typing filters and navigates on tap.
    await focusAddress(tester);
    await tester.enterText(addressField, 'box');
    await tester.pump();
    expect(find.text('Box dev'), findsOneWidget);
    expect(find.text('laptop.tunn'), findsNothing);

    factory.last.navigation.value = null;
    await tester.tap(
      find.byKey(const ValueKey('suggestion-bookmark-http://box.tunn:3000')),
    );
    await tester.pump();
    expect(factory.last.loads.last, 'http://box.tunn:3000');
    expect(addressText(tester), 'box.tunn:3000');
  });

  testWidgets('a horizontal swipe on the bottom toolbar switches only among temporary tabs and skips bookmark slots',
      (tester) async {
    final browserWorkspace = await pumpBrowser(tester);
    final tmpA = browserWorkspace.newTab(url: 'http://a.tunn:3000');
    browserWorkspace.newTab(
      url: 'http://bm.tunn:9000',
      bookmarkUrl: 'http://bm.tunn:9000',
    );
    final tmpB = browserWorkspace.newTab(url: 'http://b.tunn:8080');
    await tester.pump();
    expect(browserWorkspace.activeTab?.id, tmpB.id);

    // At the last temporary tab, swiping left does nothing.
    await tester.fling(find.byTooltip('Tabs'), const Offset(-300, 0), 1000);
    await tester.pumpAndSettle();
    expect(browserWorkspace.activeTab?.id, tmpB.id);

    // Swiping right skips the middle bookmark slot and lands on tmpA.
    await tester.fling(find.byTooltip('Tabs'), const Offset(300, 0), 1000);
    await tester.pumpAndSettle();
    expect(browserWorkspace.activeTab?.id, tmpA.id);

    // Swiping left skips the middle bookmark slot back to tmpB.
    await tester.fling(find.byTooltip('Tabs'), const Offset(-300, 0), 1000);
    await tester.pumpAndSettle();
    expect(browserWorkspace.activeTab?.id, tmpB.id);
  });

  List<String> mountedTabIds(WidgetTester tester) {
    final stack = tester.widget<IndexedStack>(find.byType(IndexedStack));
    return [
      for (final child in stack.children)
        if ((child as KeyedSubtree).child is! SizedBox)
          (child.key! as ValueKey<String>).value,
    ];
  }

  testWidgets('restores the tabs and mounts only the active tab view',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    await storage.saveTabSession(
      const BrowserTabSession(
        urls: ['http://a.tunn:3000', 'http://b.tunn:8080', 'http://c.tunn:9090'],
        activeIndex: 1,
      ),
    );
    final browserWorkspace = await pumpBrowser(
      tester,
      storage: storage,
      loadPersisted: true,
    );

    final tabs = browserWorkspace.tabs;
    expect(tabs.map((tab) => tab.url), [
      'http://a.tunn:3000',
      'http://b.tunn:8080',
      'http://c.tunn:9090',
    ]);
    expect(browserWorkspace.activeIndex, 1);
    expect(mountedTabIds(tester), [tabs[1].id]);
    expect(factory.drivers.every((driver) => driver.loads.isEmpty), isTrue);

    browserWorkspace.switchTab(tabs[0].id);
    await tester.pump();
    expect(mountedTabIds(tester), [tabs[0].id, tabs[1].id]);

    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();
    final sheet = find.byType(TabSwitcherSheet);
    for (final host in ['a.tunn:3000', 'b.tunn:8080', 'c.tunn:9090']) {
      expect(find.descendant(of: sheet, matching: find.text(host)), findsOneWidget);
    }
    expect(
      tester
          .widget<ListTile>(find.byKey(ValueKey('tab-row-${tabs[0].id}')))
          .selected,
      isTrue,
    );
  });

  testWidgets('load errors show offline/sleeping/unreachable copy, clear on recovery or AppBar Reload, and offer Retry & Nodes',
      (tester) async {
    final browserWorkspace = await pumpBrowser(
      tester,
      nodes: const [
        RoomNode(name: 'laptop', status: NodeStatus.online),
        RoomNode(name: 'gpu', status: NodeStatus.offline),
        RoomNode(name: 'sandbox', status: NodeStatus.sleeping),
      ],
    );

    // 1. Offline node with empty error URL falls back to tab URL.
    browserWorkspace.newTab(url: 'http://gpu.tunn:3000');
    await tester.pump();
    factory.last.navigation.value = navigationState(url: 'http://gpu.tunn:3000');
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
    expect(find.byIcon(Icons.wifi_off_rounded), findsOneWidget);
    expect(addressText(tester), 'gpu.tunn:3000');

    // Recovered navigation removes the error banner.
    factory.last.error.value = null;
    await tester.pump();
    expect(find.byKey(const ValueKey('browser-error')), findsNothing);

    // 2. Sleeping node shows bedtime icon and sleeping copy.
    browserWorkspace.newTab(url: 'http://sandbox.tunn:3000');
    await tester.pump();
    factory.last.navigation.value = navigationState(
      url: 'http://sandbox.tunn:3000',
    );
    factory.last.error.value = const BrowserLoadError(
      url: 'http://sandbox.tunn:3000',
      code: browserCannotConnectToHostErrorCode,
      message: 'Could not connect to the server.',
    );
    await tester.pump();
    expect(
      tester.widget<Text>(find.byKey(const ValueKey('load-error-title'))).data,
      'sandbox is sleeping',
    );
    expect(find.byIcon(Icons.bedtime_rounded), findsOneWidget);
    expect(
      tester.widget<Text>(find.byKey(const ValueKey('load-error-hint'))).data,
      '`sandbox` is sleeping — retry to wake it, or open it from the Room screen.',
    );

    // 3. Full-page unreachable error with Retry, AppBar Reload, and Nodes picker.
    browserWorkspace.newTab(url: 'http://example.com:9999');
    await tester.pump();
    factory.last.navigation.value = navigationState(
      url: 'http://example.com:9999',
    );
    factory.last.error.value = const BrowserLoadError(
      url: 'http://example.com:9999',
      code: browserCannotConnectToHostErrorCode,
      message: 'Could not connect to the server.',
    );
    await tester.pump();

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

    await tester.tap(find.byKey(const ValueKey('load-error-retry')));
    await tester.pump();
    expect(factory.last.clears, 1);
    expect(factory.last.loads.last, 'http://example.com:9999');
    expect(errorView, findsNothing);

    // AppBar Reload on error also delegates to retry().
    factory.last.error.value = const BrowserLoadError(
      url: 'http://example.com:9999',
      code: browserCannotConnectToHostErrorCode,
      message: 'Could not connect to the server.',
    );
    await tester.pump();
    await tester.tap(find.byTooltip('Reload page'));
    await tester.pump();
    expect(factory.last.clears, 2);
    expect(errorView, findsNothing);

    // Nodes action lists only online nodes and opens port picker.
    factory.last.error.value = const BrowserLoadError(
      url: 'http://example.com:9999',
      code: browserCannotConnectToHostErrorCode,
      message: 'Could not connect to the server.',
    );
    await tester.pump();
    await tester.tap(find.byKey(const ValueKey('load-error-nodes')));
    await tester.pumpAndSettle();
    expect(find.text('laptop'), findsOneWidget);
    expect(find.text('gpu'), findsNothing);
    await tester.tap(find.text('laptop'));
    await tester.pumpAndSettle();
    expect(find.text('Custom port'), findsOneWidget);
  });

  testWidgets('connecting overlay suppresses top progress bar, dismisses on paint or error, and editing hides progress bar',
      (tester) async {
    await pumpBrowser(tester, url: 'http://laptop.tunn:3000');

    // Fresh load: connecting overlay owns loading, no LinearProgressIndicator.
    factory.last.navigation.value = navigationState(
      url: 'http://laptop.tunn:3000',
      title: '',
      isLoading: true,
      progress: 0.05,
    );
    await tester.pump();

    final connecting = find.byKey(const ValueKey('browser-connecting'));
    expect(connecting, findsOneWidget);
    expect(find.byType(CircularProgressIndicator), findsOneWidget);
    expect(find.byType(LinearProgressIndicator), findsNothing);
    expect(
      tester.widget<Text>(find.byKey(const ValueKey('connecting-label'))).data,
      'Connecting to laptop.tunn…',
    );

    // Error replaces connecting overlay.
    factory.last.error.value = const BrowserLoadError(
      url: 'http://laptop.tunn:3000',
      code: browserCannotConnectToHostErrorCode,
      message: 'Could not connect to the server.',
    );
    await tester.pump();
    expect(find.byKey(const ValueKey('browser-error')), findsOneWidget);
    expect(connecting, findsNothing);

    // Recovery & paint dismisses connecting overlay; subsequent load shows top progress bar.
    factory.last.error.value = null;
    factory.last.navigation.value = navigationState(
      url: 'http://laptop.tunn:3000',
    );
    await tester.pump();
    factory.last.navigation.value = navigationState(
      url: 'http://laptop.tunn:3000/next',
      isLoading: true,
      progress: 0.45,
    );
    await tester.pump();
    expect(connecting, findsNothing);
    expect(find.byType(LinearProgressIndicator), findsOneWidget);

    // Focusing address bar hides top progress bar; Cancel restores it.
    await focusAddress(tester);
    expect(find.byType(LinearProgressIndicator), findsNothing);
    await tester.tap(find.byKey(const ValueKey('address-cancel')));
    await tester.pump();
    expect(find.byType(LinearProgressIndicator), findsOneWidget);
  });

  testWidgets('Bookmark mode 5-button app toolbar: Home navigates to bookmark home, Reload/Stop works, swipe disabled, Back to Web exits to hub',
      (tester) async {
    final exits = <bool>[];
    final storage = BrowserStorageRepository(MemoryKvStore());
    final bookmark = BrowserBookmark(
      url: 'http://grafana.tunn:3001/home',
      title: 'Grafana',
      createdAt: DateTime.utc(2026, 12, 30),
    );
    await storage.saveBookmarks([bookmark]);
    final browserWorkspace = await pumpBrowser(
      tester,
      storage: storage,
      loadPersisted: true,
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
    );

    browserWorkspace.newTab(url: 'http://temp.tunn:5173');
    await browserWorkspace.openBookmark(bookmark, inNewTab: true);
    final bmDriver = factory.last;
    bmDriver.navigation.value = navigationState(
      url: 'http://grafana.tunn:3001/d/alerts',
      title: 'Alerts',
      canGoBack: true,
    );
    await tester.pumpAndSettle();

    // Fullscreen by default: top AppBar hidden, 5-button Bookmark toolbar shown.
    expect(browserWorkspace.tabState.activeStandalone, isTrue);
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsNothing);
    expect(find.byTooltip('Back'), findsOneWidget);
    expect(find.byTooltip('Forward'), findsOneWidget);
    expect(find.byKey(const ValueKey('browser-home-button')), findsOneWidget);
    expect(
      find.byKey(const ValueKey('browser-toolbar-reload-button')),
      findsOneWidget,
    );
    expect(find.byTooltip('More'), findsOneWidget);
    expect(find.byTooltip('Tabs'), findsNothing);
    expect(find.byKey(const ValueKey('browser-new-tab-button')), findsNothing);

    // Horizontal swipe on bottom bar is disabled in Bookmark mode.
    final bmTabId = browserWorkspace.activeTab!.id;
    await tester.fling(
      find.byKey(const ValueKey('browser-home-button')),
      const Offset(300, 0),
      1000,
    );
    await tester.pumpAndSettle();
    expect(browserWorkspace.activeTab?.id, bmTabId);

    // Tapping Home navigates back to bookmark home URL without calling onExitToHub.
    await tester.tap(find.byKey(const ValueKey('browser-home-button')));
    await tester.pump();
    expect(exits, isEmpty);
    expect(bmDriver.loads.last, 'http://grafana.tunn:3001/home');

    // Reload / Stop button in bottom toolbar reloads and stops.
    await tester.tap(find.byKey(const ValueKey('browser-toolbar-reload-button')));
    await tester.pump();
    expect(bmDriver.reloads, 1);

    bmDriver.navigation.value = navigationState(
      url: 'http://grafana.tunn:3001/home',
      title: 'Grafana',
      isLoading: true,
      progress: 0.4,
    );
    await tester.pump();
    expect(find.byTooltip('Stop loading'), findsOneWidget);
    await tester.tap(find.byKey(const ValueKey('browser-toolbar-reload-button')));
    await tester.pump();
    expect(bmDriver.stops, 1);

    // Exiting fullscreen keeps Reload unique (only in bottom toolbar, omitted in top AppBar).
    bmDriver.navigation.value = navigationState(
      url: 'http://grafana.tunn:3001/home',
      title: 'Grafana',
    );
    await tester.pump();
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Exit fullscreen'));
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsOneWidget);
    expect(find.byTooltip('Reload page'), findsOneWidget);

    // ••• -> Back to Web invokes onExitToHub.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('page-action-back-to-web')), findsOneWidget);
    await tester.tap(find.byKey(const ValueKey('page-action-back-to-web')));
    await tester.pumpAndSettle();
    expect(exits, [false]);
  });

  testWidgets('last-tab callbacks and Fullscreen (including after Find + workspace event)',
      (tester) async {
    final exits = <bool>[];
    var lastTabClosedCalls = 0;
    final browserWorkspace = await pumpBrowser(
      tester,
      url: 'http://workstation-a.tunn:3000',
      nodes: const [RoomNode(name: 'workstation-a', status: NodeStatus.online)],
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
    );
    factory.last.navigation.value = navigationState(
      url: 'http://workstation-a.tunn:3000',
    );
    await tester.pump();

    final expandedBottom = tester
        .getSize(find.byKey(const ValueKey('browser-bottom-chrome')))
        .height;

    // Non-bookmark Web tab hides Back to Web in More sheet and Home in bottom bar.
    expect(find.byKey(const ValueKey('browser-home-button')), findsNothing);
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('page-action-back-to-web')), findsNothing);
    await tester.binding.handlePopRoute();
    await tester.pumpAndSettle();

    // Enter Fullscreen: hides only header; bottom toolbar stays and ignores scroll collapse.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Fullscreen'));
    await tester.pumpAndSettle();

    expect(browserWorkspace.tabState.activeStandalone, isTrue);
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsNothing);
    expect(
      tester
          .getSize(find.byKey(const ValueKey('browser-bottom-chrome')))
          .height,
      expandedBottom,
    );

    factory.last.emitChromeCollapsed(true);
    await tester.pump();
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);

    // Open Find in page while fullscreen + emit workspace change + close Find -> still fullscreen.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Find in page'));
    await tester.pumpAndSettle();
    expect(findBar, findsOneWidget);

    factory.last.navigation.value = navigationState(
      url: 'http://gpu.tunn:3000/next',
      title: 'Next',
    );
    await tester.pump();

    await tester.tap(find.byTooltip('Close find'));
    await tester.pump();
    expect(findBar, findsNothing);
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsNothing);

    // Exit fullscreen restores header.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Exit fullscreen'));
    await tester.pumpAndSettle();
    expect(browserWorkspace.tabState.activeStandalone, isFalse);
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsOneWidget);

    // Closing last tab externally calls onExitToHub when onLastTabClosed is null.
    exits.clear();
    await tester.pumpWidget(const SizedBox.shrink());
    final ws1 = await pumpBrowser(
      tester,
      url: 'http://workstation-a.tunn:3000',
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
    );
    await ws1.closeTab(ws1.activeTab!.id);
    await tester.pump();
    await tester.pump();
    expect(exits, [false]);

    // When onLastTabClosed is provided, closing last tab invokes it instead of onExitToHub.
    exits.clear();
    await tester.pumpWidget(const SizedBox.shrink());
    final ws2 = await pumpBrowser(
      tester,
      url: 'http://workstation-a.tunn:3000',
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
      onLastTabClosed: () => lastTabClosedCalls += 1,
    );
    await ws2.closeTab(ws2.activeTab!.id);
    await tester.pump();
    await tester.pump();
    expect(lastTabClosedCalls, 1);
    expect(exits, isEmpty);
  });

  testWidgets(
    'More sheet Reload / Stop loading works across normal, fullscreen, loading, error, and disabled states',
    (tester) async {
      // 1. Direct sheet with canUsePage == false: Reload tile is disabled and
      // cannot pop an action.
      var popped = false;
      BrowserPageAction? picked;
      await tester.pumpWidget(
        MaterialApp(
          theme: testBrowserTheme(),
          home: Builder(
            builder: (context) => Scaffold(
              body: Center(
                child: ElevatedButton(
                  onPressed: () async {
                    picked = await showModalBottomSheet<BrowserPageAction>(
                      context: context,
                      builder: (_) => const BrowserPageActionsSheet(
                        canCopyUrl: false,
                        canUsePage: false,
                        pageZoom: 1.0,
                        canZoomIn: false,
                        canZoomOut: false,
                        standalone: false,
                        pageTitle: '',
                        pageUrl: '',
                      ),
                    );
                    popped = true;
                  },
                  child: const Text('Open sheet'),
                ),
              ),
            ),
          ),
        ),
      );
      await tester.tap(find.text('Open sheet'));
      await tester.pumpAndSettle();

      final disabledReload = find.byKey(const ValueKey('page-action-reload'));
      expect(disabledReload, findsOneWidget);
      final disabledTile = tester.widget<ListTile>(
        find.descendant(of: disabledReload, matching: find.byType(ListTile)),
      );
      expect(disabledTile.enabled, isFalse);
      expect(disabledTile.onTap, isNull);
      await tester.tap(disabledReload, warnIfMissed: false);
      await tester.pumpAndSettle();
      expect(popped, isFalse);
      expect(picked, isNull);
      await tester.binding.handlePopRoute();
      await tester.pumpAndSettle();
      await tester.pumpWidget(const SizedBox.shrink());

      // 2. Normal mode: Reload is at the top above Copy URL and reloads tab.
      final browserWorkspace = await pumpBrowser(
        tester,
        url: 'http://workstation-a.tunn:3000',
        nodes: const [
          RoomNode(name: 'workstation-a', status: NodeStatus.online),
        ],
      );
      factory.last.navigation.value = navigationState(
        url: 'http://workstation-a.tunn:3000',
        title: 'Dashboard',
      );
      await tester.pump();

      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      final reloadRow = find.byKey(const ValueKey('page-action-reload'));
      expect(reloadRow, findsOneWidget);
      expect(
        find.descendant(of: reloadRow, matching: find.text('Reload')),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: reloadRow,
          matching: find.byIcon(Icons.refresh_rounded),
        ),
        findsOneWidget,
      );
      expect(
        tester.getTopLeft(reloadRow).dy,
        lessThan(tester.getTopLeft(find.text('Copy URL')).dy),
      );
      await tester.tap(reloadRow);
      await tester.pumpAndSettle();
      expect(factory.last.reloads, 1);

      // 3. Fullscreen mode: Reload works and keeps standalone active.
      browserWorkspace.tabState.setStandalone(true);
      await tester.pumpAndSettle();
      expect(browserWorkspace.tabState.activeStandalone, isTrue);
      expect(find.byKey(const ValueKey('browser-top-chrome')), findsNothing);

      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      expect(
        find.descendant(of: reloadRow, matching: find.text('Reload')),
        findsOneWidget,
      );
      expect(
        tester.getTopLeft(reloadRow).dy,
        lessThan(tester.getTopLeft(find.text('Copy URL')).dy),
      );
      await tester.tap(reloadRow);
      await tester.pumpAndSettle();
      expect(factory.last.reloads, 2);
      expect(browserWorkspace.tabState.activeStandalone, isTrue);
      expect(find.byKey(const ValueKey('browser-top-chrome')), findsNothing);

      // 4. While loading: shows Stop loading (Icons.close_rounded), and tapping
      // calls stopLoading() without triggering a reload even if load completes
      // before the tap.
      factory.last.navigation.value = navigationState(
        url: 'http://workstation-a.tunn:3000',
        title: 'Dashboard',
        isLoading: true,
        progress: 0.4,
      );
      await tester.pump();

      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      expect(
        find.descendant(of: reloadRow, matching: find.text('Stop loading')),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: reloadRow,
          matching: find.byIcon(Icons.close_rounded),
        ),
        findsOneWidget,
      );

      // Simulate page finishing load while the sheet is still open.
      factory.last.navigation.value = navigationState(
        url: 'http://workstation-a.tunn:3000',
        title: 'Dashboard',
      );
      await tester.pump();

      await tester.tap(reloadRow);
      await tester.pumpAndSettle();
      expect(factory.last.stops, 1);
      expect(factory.last.reloads, 2);
      expect(browserWorkspace.tabState.activeStandalone, isTrue);

      // 5. Load error in fullscreen: Reload delegates to retry() and preserves
      // standalone mode.
      factory.last.error.value = const BrowserLoadError(
        url: 'http://workstation-a.tunn:3000',
        code: browserCannotConnectToHostErrorCode,
        message: 'Could not connect to the server.',
      );
      await tester.pump();

      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      expect(
        find.descendant(of: reloadRow, matching: find.text('Reload')),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: reloadRow,
          matching: find.byIcon(Icons.refresh_rounded),
        ),
        findsOneWidget,
      );
      await tester.tap(reloadRow);
      await tester.pumpAndSettle();
      expect(factory.last.clears, 1);
      expect(factory.last.loads.last, 'http://workstation-a.tunn:3000');
      expect(factory.last.reloads, 2);
      expect(browserWorkspace.tabState.activeStandalone, isTrue);
    },
  );

  testWidgets(
    'progress ticks, library updates, and regular tab switches do not rebuild AppBar/body/Scaffold',
    (tester) async {
      final browserWorkspace = workspace();
      await browserWorkspace.ensureProxy();
      browserWorkspace.updateNodes(const [
        RoomNode(name: 'gpu', status: NodeStatus.online),
      ]);
      final first = browserWorkspace.newTab(url: 'http://gpu.tunn:3000');
      final second = browserWorkspace.newTab(
        url: 'http://box.tunn:8080',
        activate: false,
      );

      var tabBodyBuilds = 0;
      await tester.pumpWidget(
        wrapBrowserPage(
          browserWorkspace,
          tabBodyBuilder: (context, tab) {
            tabBodyBuilds += 1;
            return ColoredBox(
              key: ValueKey('custom-body-${tab.id}'),
              color: Colors.black,
            );
          },
        ),
      );
      await tester.pump();

      factory.drivers[0].navigation.value = navigationState(
        url: 'http://gpu.tunn:3000',
        title: 'GPU',
        isLoading: true,
        progress: 0.4,
      );
      await tester.pump();

      final appBarBefore = tester.widget<AppBar>(find.byType(AppBar));
      final bodyBefore = tester.widget<IndexedStack>(find.byType(IndexedStack));
      final scaffoldBefore = tester.widget<Scaffold>(find.byType(Scaffold));
      final buildsBefore = tabBodyBuilds;

      // Progress-only tick updates LinearProgressIndicator without rebuilding AppBar/IndexedStack.
      factory.drivers[0].navigation.value = navigationState(
        url: 'http://gpu.tunn:3000',
        title: 'GPU',
        isLoading: true,
        progress: 0.7,
      );
      await tester.pump();
      expect(identical(tester.widget<AppBar>(find.byType(AppBar)), appBarBefore), isTrue);
      expect(identical(tester.widget<IndexedStack>(find.byType(IndexedStack)), bodyBefore), isTrue);
      expect(
        tester
            .widget<LinearProgressIndicator>(find.byType(LinearProgressIndicator))
            .value,
        0.7,
      );

      // Library/node mutations do not rebuild tab body or Scaffold.
      await browserWorkspace.libraryState.toggleBookmark(
        url: 'http://gpu.tunn:3000',
        title: 'GPU',
      );
      await tester.pump();
      expect(find.byIcon(Icons.star_rounded), findsOneWidget);
      browserWorkspace.libraryState.remember('http://gpu.tunn:3000');
      browserWorkspace.updateNodes(const [
        RoomNode(name: 'gpu', status: NodeStatus.online),
        RoomNode(name: 'laptop', status: NodeStatus.online),
      ]);
      await browserWorkspace.libraryState.removeBookmark('http://gpu.tunn:3000');
      await browserWorkspace.libraryState.clearRecents();
      await tester.pump();
      expect(tabBodyBuilds, buildsBefore);
      expect(
        identical(tester.widget<Scaffold>(find.byType(Scaffold)), scaffoldBefore),
        isTrue,
      );

      // Navigating and switching tabs keep outer Scaffold intact.
      factory.drivers[0].navigation.value = navigationState(
        url: 'http://gpu.tunn:3000/dashboard',
        title: 'Dashboard',
      );
      await tester.pump();
      expect(addressText(tester), 'gpu.tunn:3000/dashboard');
      browserWorkspace.switchTab(second.id);
      await tester.pump();
      expect(addressText(tester), 'box.tunn:8080');
      browserWorkspace.switchTab(first.id);
      await tester.pump();
      expect(
        identical(tester.widget<Scaffold>(find.byType(Scaffold)), scaffoldBefore),
        isTrue,
      );
    },
  );

  testWidgets('didUpdateWidget rebinds workspace listeners cleanly', (
    tester,
  ) async {
    final workspaceA = workspace();
    final workspaceB = workspace();
    await workspaceA.ensureProxy();
    await workspaceB.ensureProxy();
    workspaceA.updateNodes(const [
      RoomNode(name: 'alpha', status: NodeStatus.online),
    ]);
    workspaceB.updateNodes(const [
      RoomNode(name: 'beta', status: NodeStatus.online),
    ]);
    workspaceA.newTab(url: 'http://alpha.tunn:3000');
    workspaceB.newTab(url: 'http://beta.tunn:8080');

    await tester.pumpWidget(wrapBrowserPage(workspaceA));
    await tester.pump();
    expect(addressText(tester), 'alpha.tunn:3000');

    await tester.pumpWidget(wrapBrowserPage(workspaceB));
    await tester.pump();
    expect(addressText(tester), 'beta.tunn:8080');

    workspaceA.newTab(url: 'http://stale.tunn:9000');
    await tester.pump();
    expect(addressText(tester), 'beta.tunn:8080');

    workspaceB.newTab(url: 'http://gamma.tunn:5173');
    await tester.pump();
    expect(addressText(tester), 'gamma.tunn:5173');
  });

  group('TUI mode 5-button toolbar & float to terminal controls', () {
    testWidgets(
      'renders 5-button TUI toolbar (Back, Forward, Float, Comment mode, More), omits Home/New tab/Tabs/swipe, keeps Reload in top AppBar',
      (tester) async {
        // Hidden when onFloatToTerminal is null.
        await pumpBrowser(tester, url: 'https://example.com');
        expect(find.byKey(const ValueKey('browser-float-button')), findsNothing);
        expect(
          find.byKey(const ValueKey('browser-toolbar-comment-button')),
          findsNothing,
        );
        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        expect(find.byKey(const ValueKey('page-action-float')), findsNothing);
        await tester.binding.handlePopRoute();
        await tester.pumpAndSettle();
        await tester.pumpWidget(const SizedBox.shrink());

        // Disabled without active page URL.
        var floatCalls = 0;
        await pumpBrowserPage(
          tester,
          drivers: factory,
          onFloatToTerminal: () => floatCalls += 1,
          enableCommentMode: true,
        );
        final floatBtn = find.byKey(const ValueKey('browser-float-button'));
        final commentBtn = find.byKey(
          const ValueKey('browser-toolbar-comment-button'),
        );
        expect(
          tester
              .widget<IconButton>(
                find.descendant(
                  of: floatBtn,
                  matching: find.byType(IconButton),
                ),
              )
              .onPressed,
          isNull,
        );
        expect(
          tester
              .widget<IconButton>(
                find.descendant(
                  of: commentBtn,
                  matching: find.byType(IconButton),
                ),
              )
              .onPressed,
          isNull,
        );
        expect(floatCalls, 0);
        await tester.pumpWidget(const SizedBox.shrink());

        // Enabled with active URL in bottom toolbar + More sheet; top AppBar keeps Reload and omits float button.
        final tuiWs = await pumpBrowserPage(
          tester,
          drivers: factory,
          url: 'https://example.com/guide',
          onFloatToTerminal: () => floatCalls += 1,
          enableCommentMode: true,
        );
        tuiWs.newTab(url: 'https://example.com/second', activate: false);
        await tester.pump();

        expect(find.byTooltip('Back'), findsOneWidget);
        expect(find.byTooltip('Forward'), findsOneWidget);
        expect(floatBtn, findsOneWidget);
        expect(commentBtn, findsOneWidget);
        expect(find.byTooltip('More'), findsOneWidget);
        expect(find.byKey(const ValueKey('browser-home-button')), findsNothing);
        expect(
          find.byKey(const ValueKey('browser-new-tab-button')),
          findsNothing,
        );
        expect(find.byTooltip('Tabs'), findsNothing);

        // Float button is in the bottom toolbar, NOT the top AppBar, while Reload stays in the top AppBar.
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('browser-top-chrome')),
            matching: floatBtn,
          ),
          findsNothing,
        );
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('browser-bottom-chrome')),
            matching: floatBtn,
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('browser-top-chrome')),
            matching: find.byTooltip('Reload page'),
          ),
          findsOneWidget,
        );

        // Horizontal swipe on bottom bar is disabled in TUI mode.
        final initialTabId = tuiWs.activeTab!.id;
        await tester.fling(floatBtn, const Offset(-300, 0), 1000);
        await tester.pumpAndSettle();
        expect(tuiWs.activeTab?.id, initialTabId);

        // Comment mode button toggles activeCommentMode and updates icon.
        expect(tuiWs.tabState.activeCommentMode, isFalse);
        expect(
          find.descendant(
            of: commentBtn,
            matching: find.byIcon(Icons.chat_bubble_outline_rounded),
          ),
          findsOneWidget,
        );
        await tester.tap(commentBtn);
        await tester.pump();
        expect(tuiWs.tabState.activeCommentMode, isTrue);
        expect(
          find.descendant(
            of: commentBtn,
            matching: find.byIcon(Icons.chat_bubble_rounded),
          ),
          findsOneWidget,
        );
        await tester.tap(commentBtn);
        await tester.pump();
        expect(tuiWs.tabState.activeCommentMode, isFalse);

        // Float button in bottom toolbar + More sheet both invoke onFloatToTerminal.
        await tester.tap(floatBtn);
        await tester.pump();
        expect(floatCalls, 1);

        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        expect(find.text('Minimize to floating window'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('page-action-back-to-web')),
          findsNothing,
        );
        await tester.tap(find.byKey(const ValueKey('page-action-float')));
        await tester.pumpAndSettle();
        expect(floatCalls, 2);
      },
    );
  });

  group('exit badge & picker wiring', () {
    testWidgets(
      'BrowserAddressBar exit badge shows active/direct icons on public URLs, isolates tap, and hides on *.tunn or null callback',
      (tester) async {
        final controller = TextEditingController(text: 'example.com');
        final focusNode = FocusNode();
        addTearDown(() {
          controller.dispose();
          focusNode.dispose();
        });
        final accent = AppPalette.tunn.accentFor(Brightness.dark);
        var badgeTapped = 0;
        var barTapped = 0;

        Future<void> pumpBar({
          required String url,
          String? exitNodeName,
          VoidCallback? onTapExitBadge,
        }) => tester.pumpWidget(
          MaterialApp(
            theme: testBrowserTheme(AppPalette.tunn),
            home: Scaffold(
              body: BrowserAddressBar(
                controller: controller,
                focusNode: focusNode,
                url: url,
                accent: accent,
                editing: false,
                exitNodeName: exitNodeName,
                onTapExitBadge: onTapExitBadge,
                onTap: () => barTapped += 1,
                onSubmitted: (_) {},
                onChanged: (_) {},
              ),
            ),
          ),
        );

        // 1. Active exit node on public URL.
        await pumpBar(
          url: 'https://example.com',
          exitNodeName: 'tokyo-vps',
          onTapExitBadge: () => badgeTapped += 1,
        );
        final badge = find.byKey(const ValueKey('address-bar-exit-badge'));
        expect(badge, findsOneWidget);
        expect(find.descendant(of: badge, matching: find.byType(Text)), findsNothing);
        final activeIcon = tester.widget<Icon>(
          find.descendant(of: badge, matching: find.byType(Icon)),
        );
        expect(activeIcon.icon, Icons.outbound_rounded);
        expect(activeIcon.color, accent);
        expect(
          tester
              .widget<Tooltip>(
                find.descendant(of: badge, matching: find.byType(Tooltip)),
              )
              .message,
          'Exit: tokyo-vps',
        );
        await tester.tap(badge);
        await tester.pump();
        expect(badgeTapped, 1);
        expect(barTapped, 0);

        // 2. Direct (off) on public URL.
        await pumpBar(
          url: 'https://example.com',
          onTapExitBadge: () => badgeTapped += 1,
        );
        final offIcon = tester.widget<Icon>(
          find.descendant(of: badge, matching: find.byType(Icon)),
        );
        expect(offIcon.icon, Icons.outbound_outlined);
        expect(offIcon.color, isNot(accent));
        expect(
          tester
              .widget<Tooltip>(
                find.descendant(of: badge, matching: find.byType(Tooltip)),
              )
              .message,
          'Direct',
        );

        // 3. Hidden on single-label *.tunn URLs (case-insensitive) and when onTapExitBadge is null.
        await pumpBar(
          url: 'http://workstation-a.tunn:5173',
          exitNodeName: 'tokyo-vps',
          onTapExitBadge: () {},
        );
        expect(badge, findsNothing);
        expect(find.byIcon(Icons.vpn_lock_rounded), findsOneWidget);

        await pumpBar(
          url: 'http://WORKSTATION-A.TUNN:5173',
          exitNodeName: 'tokyo-vps',
          onTapExitBadge: () {},
        );
        expect(badge, findsNothing);
        expect(find.byIcon(Icons.vpn_lock_rounded), findsOneWidget);

        // Bare .tunn and multi-label a.b.tunn are not treated as room tunnels.
        for (final nonTunn in const [
          'http://.tunn:5173',
          'http://a.b.tunn:5173',
        ]) {
          await pumpBar(
            url: nonTunn,
            exitNodeName: 'tokyo-vps',
            onTapExitBadge: () {},
          );
          expect(badge, findsOneWidget, reason: nonTunn);
          expect(find.byIcon(Icons.vpn_lock_rounded), findsNothing, reason: nonTunn);
        }

        await pumpBar(url: 'https://example.com');
        expect(badge, findsNothing);
      },
    );

    testWidgets('tapping address bar exit badge opens NetworkSheet and updates exit', (
      tester,
    ) async {
      final browserWorkspace = await pumpBrowser(
        tester,
        nodes: sampleExitNodes,
        url: 'https://example.com',
      );
      await browserWorkspace.selectExitNode('tokyo-vps');
      factory.last.navigation.value = navigationState(
        url: 'https://example.com',
        title: 'Example Domain',
      );
      await tester.pump();

      final badge = find.byKey(const ValueKey('address-bar-exit-badge'));
      expect(badge, findsOneWidget);

      await tester.tap(badge);
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);

      // Switch to Direct (Off).
      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(const ValueKey('exit-option-direct')));
      await tester.pumpAndSettle();
      expect(browserWorkspace.exitNodeName, isNull);

      await tester.tapAt(const Offset(10, 10));
      await tester.pumpAndSettle();
      expect(
        find.descendant(
          of: badge,
          matching: find.byIcon(Icons.outbound_outlined),
        ),
        findsOneWidget,
      );

      // Reopen and pick frankfurt-01.
      await tester.tap(badge);
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(const ValueKey('network-exit-node-row')));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(const ValueKey('exit-option-frankfurt-01')));
      await tester.pumpAndSettle();
      expect(browserWorkspace.exitNodeName, 'frankfurt-01');

      await tester.tapAt(const Offset(10, 10));
      await tester.pumpAndSettle();
      expect(
        find.descendant(
          of: badge,
          matching: find.byIcon(Icons.outbound_rounded),
        ),
        findsOneWidget,
      );
      expect(
        tester
            .widget<Tooltip>(
              find.descendant(of: badge, matching: find.byType(Tooltip)),
            )
            .message,
        'Exit: frankfurt-01',
      );
    });
  });

  group('BrowserPage unmounted async action guards', () {
    testWidgets(
      'unmounting BrowserPage while node picker sheet is open avoids unmounted BuildContext error',
      (tester) async {
        final browserWorkspace = workspace();
        await browserWorkspace.ensureProxy();
        browserWorkspace.updateNodes(const [
          RoomNode(name: 'laptop', status: NodeStatus.online),
        ]);
        browserWorkspace.newTab(url: 'http://example.com:9999');

        final showBrowser = ValueNotifier<bool>(true);
        addTearDown(showBrowser.dispose);

        await tester.pumpWidget(
          MaterialApp(
            theme: testBrowserTheme(),
            home: ValueListenableBuilder<bool>(
              valueListenable: showBrowser,
              builder: (context, visible, _) => visible
                  ? BrowserPage(
                      workspace: browserWorkspace,
                      palette: AppPalette.catppuccin,
                    )
                  : const SizedBox.shrink(),
            ),
          ),
        );
        await tester.pump();

        factory.last.error.value = const BrowserLoadError(
          url: 'http://example.com:9999',
          code: browserCannotConnectToHostErrorCode,
          message: 'Could not connect to the server.',
        );
        await tester.pump();

        await tester.tap(find.byKey(const ValueKey('load-error-nodes')));
        await tester.pumpAndSettle();
        expect(find.text('laptop'), findsOneWidget);

        showBrowser.value = false;
        await tester.pump();

        await tester.tap(find.text('laptop'));
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        expect(find.text('Custom port'), findsNothing);
      },
    );

    testWidgets(
      'unmounting BrowserPage while port sheet is open avoids unmounted BuildContext error',
      (tester) async {
        final browserWorkspace = workspace();
        await browserWorkspace.ensureProxy();
        browserWorkspace.updateNodes(const [
          RoomNode(name: 'laptop', status: NodeStatus.online),
        ]);

        final showBrowser = ValueNotifier<bool>(true);
        addTearDown(showBrowser.dispose);

        await tester.pumpWidget(
          MaterialApp(
            theme: testBrowserTheme(),
            home: ValueListenableBuilder<bool>(
              valueListenable: showBrowser,
              builder: (context, visible, _) => visible
                  ? BrowserPage(
                      workspace: browserWorkspace,
                      palette: AppPalette.catppuccin,
                      disposeWorkspace: true,
                    )
                  : const SizedBox.shrink(),
            ),
          ),
        );
        await tester.pump();

        await focusAddress(tester);
        await tester.tap(
          find.byKey(const ValueKey('suggestion-node-http://laptop.tunn')),
        );
        await tester.pumpAndSettle();
        expect(find.text('Custom port'), findsOneWidget);
        expect(find.text('3000'), findsOneWidget);

        showBrowser.value = false;
        await tester.pump();
        expect(browserWorkspace.isDisposed, isTrue);

        await tester.tap(find.text('3000'));
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        expect(factory.drivers, isEmpty);
      },
    );

    testWidgets(
      'unmounting BrowserPage while copyUrl clipboard write is awaiting avoids unmounted BuildContext error',
      (tester) async {
        String? copiedUrl;
        final clipboardCalled = Completer<void>();
        final clipboardCompleter = Completer<void>();
        tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
          SystemChannels.platform,
          (call) async {
            if (call.method == 'Clipboard.setData') {
              copiedUrl = (call.arguments as Map)['text'] as String?;
              if (!clipboardCalled.isCompleted) {
                clipboardCalled.complete();
              }
              await clipboardCompleter.future;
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

        await pumpLoadedPage(tester);
        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        await tester.tap(find.text('Copy URL'));
        await tester.pump();
        await clipboardCalled.future;

        await tester.pumpWidget(const SizedBox.shrink());
        clipboardCompleter.complete();
        await tester.pump();

        expect(tester.takeException(), isNull);
        expect(copiedUrl, 'http://box.tunn:3000');
        expect(find.text('URL copied'), findsNothing);
      },
    );
  });
}

/// A valid 1×1 PNG as a `data:` URI, standing in for a captured favicon.
const String _onePixelPng =
    'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlE'
    'QVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==';
