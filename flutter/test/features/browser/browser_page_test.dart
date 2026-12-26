import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/room_doubles.dart';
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
        info: RoomInfo(room: 'ab12', self: 'meng', nodes: nodes),
      ),
    );
    await controller.init();
    return controller;
  }

  Widget wrap(
    BrowserWorkspaceController browserWorkspace,
    RoomController roomController, {
    String? initialUrl,
    void Function({bool focusAddress})? onExitToHub,
    VoidCallback? onLastTabClosed,
    VoidCallback? onFloatToTerminal,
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
        onExitToHub: onExitToHub,
        onLastTabClosed: onLastTabClosed,
        onFloatToTerminal: onFloatToTerminal,
      ),
    );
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
    bool settle = true,
  }) async {
    final browserWorkspace = workspace(
      startProxy: startProxy,
      storage: storage,
    );
    if (loadPersisted) {
      await browserWorkspace.loadPersisted();
    }
    await browserWorkspace.ensureProxy();
    final roomController = await room(nodes);
    if (url != null) {
      browserWorkspace.newTab(url: url);
    }
    await tester.pumpWidget(
      wrap(
        browserWorkspace,
        roomController,
        initialUrl: initialUrl,
        onExitToHub: onExitToHub,
        onLastTabClosed: onLastTabClosed,
        onFloatToTerminal: onFloatToTerminal,
      ),
    );
    if (settle) {
      await tester.pumpAndSettle();
    }
    return browserWorkspace;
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

  testWidgets('the AppBar star pins and unpins the active tab URL',
      (tester) async {
    final storage = BrowserStorageRepository(MemoryKvStore());
    final browserWorkspace = await pumpBrowser(tester, storage: storage);

    browserWorkspace.newTab(url: 'http://box.tunn:3000');
    await tester.pump();
    factory.last.navigation.value = navigationState(
      url: 'http://box.tunn:3000',
      title: 'Box dev',
    );
    await tester.pump();

    expect(find.byIcon(Icons.star_border_rounded), findsOneWidget);

    factory.last.emitFavicon(_onePixelPng);
    await tester.tap(find.byTooltip('Bookmark'));
    await tester.pumpAndSettle();

    expect(browserWorkspace.isBookmarked('http://box.tunn:3000'), isTrue);
    expect(find.byTooltip('Remove bookmark'), findsOneWidget);
    expect(find.byIcon(Icons.star_rounded), findsOneWidget);
    final pinned = browserWorkspace.bookmarks.single;
    expect(pinned.iconDataUrl, _onePixelPng);
    expect(pinned.standalone, isFalse);
    final stored = (await storage.loadBookmarks()).single;
    expect(stored.title, 'Box dev');
    expect(stored.iconDataUrl, _onePixelPng);

    await tester.tap(find.byTooltip('Remove bookmark'));
    await tester.pumpAndSettle();

    expect(browserWorkspace.bookmarks, isEmpty);
    expect(find.byIcon(Icons.star_border_rounded), findsOneWidget);
  });

  testWidgets('the address bar clears on a blank tab and closing the last tab',
      (tester) async {
    final browserWorkspace = await pumpBrowser(
      tester,
      url: 'http://box.tunn:3000',
    );
    final tab = browserWorkspace.activeTab!;
    factory.last.navigation.value = navigationState(
      url: 'http://box.tunn:3000',
    );
    await tester.pump();
    // Unfocused, the bar shows the clean host form (no scheme).
    expect(addressText(tester), 'box.tunn:3000');

    // A blank new tab clears the previous address.
    browserWorkspace.newTab();
    await tester.pumpAndSettle();
    expect(addressText(tester), '');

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
    expect(find.byKey(const ValueKey('browser-home-surface')), findsNothing);
  });

  testWidgets('the address bar is pre-filled when the page opens on a tab',
      (tester) async {
    // The page's own post-frame node sync also fills the bar a moment later;
    // capture the controller on the first frame, before that callback runs, so
    // this pins the seed in `initState` and not the later sync.
    String? firstFrame;
    WidgetsBinding.instance.addPostFrameCallback((_) {
      firstFrame = addressText(tester);
    });

    await pumpBrowser(tester, url: 'http://box.tunn:3000', settle: false);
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
    await pumpBrowser(
      tester,
      startProxy: () async => throw const AppFailure('no engine'),
    );

    expect(find.text('Browsing is unavailable'), findsOneWidget);
    expect(find.textContaining('no engine'), findsOneWidget);
    expect(find.text('Retry'), findsOneWidget);
  });

  testWidgets('submitting the address bar dispatches the normalized URL',
      (tester) async {
    await pumpBrowser(
      tester,
      nodes: const [RoomNode(name: 'laptop', status: NodeStatus.online)],
    );

    // A bare room node name is auto-qualified against the live node list.
    await focusAddress(tester);
    await tester.enterText(addressField, 'laptop:8080');
    await tester.testTextInput.receiveAction(TextInputAction.go);
    await tester.pumpAndSettle();

    expect(factory.last.loads, ['http://laptop.tunn:8080']);
    expect(find.text('laptop.tunn:8080'), findsOneWidget);
  });

  testWidgets('an initial URL loads without typing', (tester) async {
    await pumpBrowser(tester, initialUrl: 'laptop.tunn:3000');

    expect(factory.last.loads, ['http://laptop.tunn:3000']);
  });

  testWidgets('back and forward reflect the reported navigation state',
      (tester) async {
    final browserWorkspace = await pumpBrowser(tester);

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
    final browserWorkspace = await pumpBrowser(tester);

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

  testWidgets('a recovered navigation removes the error banner', (tester) async {
    final browserWorkspace = await pumpBrowser(tester);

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
    final browserWorkspace = await pumpBrowser(tester);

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

  testWidgets('TabSwitcherSheet New tab exits to hub with focusAddress: true',
      (tester) async {
    final exits = <bool>[];
    final browserWorkspace = await pumpBrowser(
      tester,
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
    );

    browserWorkspace.newTab(url: 'http://workstation-a.tunn:3000');
    await tester.pump();

    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();

    await tester.tap(find.text('New tab'));
    await tester.pumpAndSettle();

    // Sheet is dismissed, no blank tab is created, and hub exit requests focus.
    expect(find.byType(TabSwitcherSheet), findsNothing);
    expect(browserWorkspace.tabCount, 1);
    expect(exits, [true]);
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

    // Swipe left on second tab -> closes without showing a SnackBar.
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
    final second = browserWorkspace.tabs[1];
    await tester.drag(
      find.byKey(ValueKey('dismiss-${second.id}')),
      const Offset(-500, 0),
    );
    await tester.pumpAndSettle();
    expect(find.byType(TabSwitcherSheet), findsNothing);
    expect(browserWorkspace.tabCount, 1);
    expect(browserWorkspace.activeTab?.url, 'http://a.tunn:3000');
    expect(find.text('Undo'), findsNothing);
    expect(find.byType(SnackBar), findsNothing);

    // Tapping the × close button on first tab also closes without a SnackBar.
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
    expect(find.text('Undo'), findsNothing);
    expect(find.byType(SnackBar), findsNothing);

    // Closing a transient tab via × also closes without a SnackBar.
    browserWorkspace.newTab(
      url: 'https://github.com/org/repo/pull/42',
      transient: true,
    );
    await tester.pump();
    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();
    expect(find.byTooltip('Close tab'), findsNWidgets(2));
    await tester.tap(find.byTooltip('Close tab').last);
    await tester.pumpAndSettle();
    expect(find.byType(TabSwitcherSheet), findsNothing);
    expect(browserWorkspace.tabCount, 1);
    expect(browserWorkspace.activeTab?.url, 'http://b.tunn:8080');
    expect(find.text('Undo'), findsNothing);
    expect(find.byType(SnackBar), findsNothing);
  });

  testWidgets('Close all confirms with more than one tab, clears them, and exits to hub',
      (tester) async {
    final exits = <bool>[];
    final browserWorkspace = await pumpBrowser(
      tester,
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
    );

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
    expect(exits, isEmpty);

    // Confirming clears every tab, dismisses the switcher, and exits to hub.
    await tester.tap(find.byKey(const ValueKey('close-all-tabs')));
    await tester.pumpAndSettle();
    await tester.tap(find.widgetWithText(FilledButton, 'Close all'));
    await tester.pumpAndSettle();

    expect(browserWorkspace.tabCount, 0);
    expect(find.byType(TabSwitcherSheet), findsNothing);
    expect(exits, [false]);
  });

  testWidgets('Close all is hidden while a single tab is open and closing it exits to hub', (tester) async {
    final exits = <bool>[];
    final browserWorkspace = await pumpBrowser(
      tester,
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
    );

    browserWorkspace.newTab(url: 'http://a.tunn:3000');
    await tester.pump();

    await tester.tap(find.byTooltip('Tabs'));
    await tester.pumpAndSettle();

    // One tab: its row's own `×` says everything `Close all` would, so the
    // bulk action is not offered at all.
    expect(find.byKey(const ValueKey('close-all-tabs')), findsNothing);
    expect(find.text('Close all'), findsNothing);
    expect(find.byTooltip('Close tab'), findsOneWidget);

    // The row's `×` closes it, dismisses the sheet, and exits to hub.
    await tester.tap(find.byTooltip('Close tab'));
    await tester.pumpAndSettle();

    expect(find.byType(AlertDialog), findsNothing);
    expect(browserWorkspace.tabCount, 0);
    expect(find.byType(TabSwitcherSheet), findsNothing);
    expect(exits, [false]);
  });

  testWidgets('the port sheet offers quick ports and stays above the soft keyboard',
      (tester) async {
    const node = RoomNode(name: 'laptop', status: NodeStatus.online);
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
    expect(find.text('3000'), findsOneWidget);
    expect(find.text('5173'), findsOneWidget);
    expect(find.text('8000'), findsOneWidget);
    expect(find.text('8080'), findsOneWidget);
    expect(find.text('Custom port'), findsOneWidget);
  });

  /// Pumps the page with one loaded tab, so the page-action menu has something
  /// to act on (`workspace.hasPage` is true and its URL is non-empty).
  Future<BrowserWorkspaceController> pumpLoadedPage(
    WidgetTester tester, {
    void Function({bool focusAddress})? onExitToHub,
  }) async {
    final browserWorkspace = await pumpBrowser(
      tester,
      onExitToHub: onExitToHub,
    );
    browserWorkspace.newTab(url: 'http://box.tunn:3000');
    await tester.pump();
    factory.last.navigation.value = navigationState(url: 'http://box.tunn:3000');
    await tester.pump();
    return browserWorkspace;
  }

  /// The text in the find bar's `active/total` counter.
  String findCounter(WidgetTester tester) => tester
      .widget<Text>(find.byKey(const ValueKey('find-in-page-counter')))
      .data!;

  final findBar = find.byKey(const ValueKey('find-in-page-bar'));

  testWidgets('the page actions are disabled without a page', (tester) async {
    await pumpBrowser(tester);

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

    await pumpLoadedPage(tester);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Copy URL'));
    await tester.pumpAndSettle();

    expect(copied, 'http://box.tunn:3000');
    expect(find.text('URL copied'), findsOneWidget);
  });

  testWidgets('Find in page opens the inline bar, reports 0/0, clears empty query, and steps matches',
      (tester) async {
    await pumpLoadedPage(tester);

    expect(findBar, findsNothing);

    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Find in page'));
    await tester.pumpAndSettle();

    expect(findBar, findsOneWidget);
    final field = find.byKey(const ValueKey('find-in-page-field'));
    expect(field, findsOneWidget);
    expect(findCounter(tester), '0/0');

    // A query that matches nothing reports 0/0 without panicking.
    await tester.enterText(field, 'nothing');
    await tester.pump();
    expect(findCounter(tester), '0/0');

    // Clearing the field drops the highlights again.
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

    await tester.tap(find.byTooltip('Close find'));
    await tester.pumpAndSettle();
    expect(findBar, findsNothing);
    expect(factory.last.findClears, 2);
  });

  testWidgets('Page zoom steps the active tab with A- / percent / A+',
      (tester) async {
    final browserWorkspace = await pumpLoadedPage(tester);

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
    await pumpLoadedPage(tester);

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

  testWidgets(
      'chrome stays expanded during address focus or find bar and force-expands on tab switch',
      (tester) async {
    final browserWorkspace = await pumpLoadedPage(tester);

    // Address bar focus guards against chrome collapse.
    await focusAddress(tester);
    factory.last.emitChromeCollapsed(true);
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);
    expect(
      tester.getSize(find.byKey(const ValueKey('browser-top-chrome'))).height,
      greaterThan(0),
    );
    await tester.tap(find.byKey(const ValueKey('address-cancel')));
    await tester.pumpAndSettle();
    factory.last.emitChromeCollapsed(false);
    await tester.pumpAndSettle();

    // Find bar open also guards against chrome collapse.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Find in page'));
    await tester.pumpAndSettle();
    factory.last.emitChromeCollapsed(true);
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('find-in-page-bar')), findsOneWidget);
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);
    await tester.tap(find.byTooltip('Close find'));
    await tester.pumpAndSettle();

    // With both closed, collapse takes effect and switching tabs force-expands.
    factory.last.emitChromeCollapsed(true);
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsOneWidget);

    browserWorkspace.newTab(url: 'http://gpu.tunn:3000');
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('chrome-reveal-strip')), findsNothing);
    expect(
      tester.getSize(find.byKey(const ValueKey('browser-top-chrome'))).height,
      greaterThan(0),
    );
  });

  testWidgets('Clear site data asks for confirmation first', (tester) async {
    await pumpLoadedPage(tester);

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
    final browserWorkspace = await pumpLoadedPage(tester);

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
    await pumpBrowser(
      tester,
      storage: storage,
      loadPersisted: true,
      nodes: const [
        RoomNode(name: 'laptop', status: NodeStatus.online, platform: 'darwin/arm64'),
      ],
    );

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
    await pumpBrowser(
      tester,
      nodes: const [RoomNode(name: 'laptop', status: NodeStatus.online)],
    );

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
    await pumpBrowser(tester, initialUrl: 'laptop.tunn:8080');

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
    final browserWorkspace = await pumpBrowser(
      tester,
      storage: storage,
      loadPersisted: true,
      nodes: const [
        RoomNode(name: 'laptop', status: NodeStatus.online, platform: 'darwin/arm64'),
      ],
    );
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

    // Tapping low on the scrim dismisses the overlay and restores the host.
    final scrim = find.byKey(const ValueKey('address-suggestions-scrim'));
    expect(scrim, findsOneWidget);
    final rect = tester.getRect(scrim);
    await tester.tapAt(Offset(rect.center.dx, rect.bottom - 20));
    await tester.pumpAndSettle();

    expect(find.byKey(const ValueKey('address-suggestions')), findsNothing);
    expect(addressField, findsNothing);
    expect(addressDisplay, findsOneWidget);
    expect(addressText(tester), 'grafana.tunn:3000/dashboards');

    // Re-focusing and typing filters the list down to the matching bookmark.
    await focusAddress(tester);
    await tester.enterText(addressField, 'box');
    await tester.pumpAndSettle();
    expect(find.text('Box dev'), findsOneWidget);
    expect(find.text('laptop.tunn'), findsNothing);
  });

  testWidgets('a horizontal swipe on the bottom toolbar switches tabs',
      (tester) async {
    final browserWorkspace = await pumpBrowser(tester);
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
    final browserWorkspace = await pumpBrowser(
      tester,
      nodes: const [RoomNode(name: 'gpu', status: NodeStatus.offline)],
    );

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
    expect(find.byIcon(Icons.wifi_off_rounded), findsOneWidget);
    expect(
      tester.widget<Text>(find.byKey(const ValueKey('load-error-hint'))).data,
      contains('gpu'),
    );
    // The address bar keeps the attempted URL instead of reverting.
    expect(addressText(tester), 'gpu.tunn:3000');
  });

  testWidgets('a load error on a sleeping node shows bedtime icon and sleeping copy',
      (tester) async {
    final browserWorkspace = await pumpBrowser(
      tester,
      nodes: const [RoomNode(name: 'sandbox', status: NodeStatus.sleeping)],
    );

    browserWorkspace.newTab(url: 'http://sandbox.tunn:3000');
    await tester.pump();
    factory.last.navigation.value =
        navigationState(url: 'http://sandbox.tunn:3000');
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
    expect(find.byIcon(Icons.wifi_off_rounded), findsNothing);
    expect(
      tester.widget<Text>(find.byKey(const ValueKey('load-error-hint'))).data,
      '`sandbox` is sleeping — retry to wake it, or open it from the Room screen.',
    );
  });

  testWidgets('the load error is a full-page view with Retry and Nodes',
      (tester) async {
    final browserWorkspace = await pumpBrowser(
      tester,
      nodes: const [
        RoomNode(name: 'laptop', status: NodeStatus.online),
        RoomNode(name: 'gpu', status: NodeStatus.offline),
      ],
    );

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
    expect(find.text('laptop'), findsOneWidget);
    expect(find.text('gpu'), findsNothing);
    await tester.tap(find.text('laptop'));
    await tester.pumpAndSettle();
    expect(find.text('Custom port'), findsOneWidget);
  });

  testWidgets('a fresh load shows a connecting state that dismisses',
      (tester) async {
    final browserWorkspace = await pumpBrowser(tester);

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
    final browserWorkspace = await pumpBrowser(tester);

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

  testWidgets('the focused address bar collapses the chrome and offers Cancel',
      (tester) async {
    await pumpBrowser(tester, initialUrl: 'laptop.tunn:8080');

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

  testWidgets(
      'the Home button calls onExitToHub(focusAddress: false) without touching tabs',
      (tester) async {
    final exits = <bool>[];
    final browserWorkspace = await pumpBrowser(
      tester,
      nodes: const [RoomNode(name: 'workstation-a', status: NodeStatus.online)],
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
    );
    browserWorkspace.newTab(url: 'http://workstation-a.tunn:3000');
    await tester.pump();
    factory.last.navigation.value = navigationState(
      url: 'http://workstation-a.tunn:3000',
    );
    await tester.pump();

    expect(browserWorkspace.tabCount, 1);

    await tester.tap(find.byKey(const ValueKey('browser-home-button')));
    await tester.pumpAndSettle();

    expect(exits, [false]);
    expect(browserWorkspace.tabCount, 1);
    expect(browserWorkspace.activeTab!.url, 'http://workstation-a.tunn:3000');
    expect(find.byKey(const ValueKey('browser-home-surface')), findsNothing);
  });

  testWidgets('Fullscreen hides only the header; the bottom toolbar stays and Home exits to hub',
      (tester) async {
    final exits = <bool>[];
    final browserWorkspace = await pumpLoadedPage(
      tester,
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
    );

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

    // Home button stays functional in fullscreen and exits to hub.
    await tester.tap(find.byKey(const ValueKey('browser-home-button')));
    await tester.pumpAndSettle();
    expect(exits, [false]);
    expect(browserWorkspace.tabCount, 1);

    // `Exit fullscreen` in the same sheet brings the header back.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Exit fullscreen'));
    await tester.pumpAndSettle();
    expect(browserWorkspace.activeStandalone, isFalse);
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsOneWidget);
  });

  testWidgets('closing the last tab externally automatically exits to hub',
      (tester) async {
    final exits = <bool>[];
    final browserWorkspace = await pumpBrowser(
      tester,
      url: 'http://workstation-a.tunn:3000',
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
    );
    final tab = browserWorkspace.activeTab!;
    expect(exits, isEmpty);

    await browserWorkspace.closeTab(tab.id);
    await tester.pumpAndSettle();

    expect(browserWorkspace.tabs, isEmpty);
    expect(exits, [false]);
  });

  testWidgets('closing the last tab invokes onLastTabClosed instead of onExitToHub when provided',
      (tester) async {
    final exits = <bool>[];
    var lastTabClosedCalls = 0;
    final browserWorkspace = await pumpBrowser(
      tester,
      url: 'http://workstation-a.tunn:3000',
      onExitToHub: ({bool focusAddress = false}) => exits.add(focusAddress),
      onLastTabClosed: () => lastTabClosedCalls += 1,
    );
    final tab = browserWorkspace.activeTab!;

    await browserWorkspace.closeTab(tab.id);
    await tester.pumpAndSettle();

    expect(browserWorkspace.tabs, isEmpty);
    expect(lastTabClosedCalls, 1);
    expect(exits, isEmpty);
  });

  testWidgets(
      'a workspace progress tick rebuilds neither the AppBar nor the body',
      (tester) async {
    await pumpBrowser(tester, url: 'http://gpu.tunn:3000', settle: false);
    await tester.pump();

    factory.last.navigation.value = navigationState(
      url: 'http://gpu.tunn:3000',
      isLoading: true,
      progress: 0.4,
    );
    await tester.pump();

    final appBar = tester.widget<AppBar>(find.byType(AppBar));
    final body = tester.widget<IndexedStack>(find.byType(IndexedStack));

    // A progress-only tick: the same navigation, a different `progress`.
    factory.last.navigation.value = navigationState(
      url: 'http://gpu.tunn:3000',
      isLoading: true,
      progress: 0.7,
    );
    await tester.pump();

    // The page's own widgets were not rebuilt ...
    expect(
      identical(tester.widget<AppBar>(find.byType(AppBar)), appBar),
      isTrue,
    );
    expect(
      identical(tester.widget<IndexedStack>(find.byType(IndexedStack)), body),
      isTrue,
    );
    // ... but the progress strip did advance.
    expect(
      tester
          .widget<LinearProgressIndicator>(find.byType(LinearProgressIndicator))
          .value,
      0.7,
    );
  });

  testWidgets(
      'exiting fullscreen restores the header after Find in page and a workspace event',
      (tester) async {
    final browserWorkspace = await pumpLoadedPage(tester);

    // 1. Enter fullscreen from the More sheet.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Fullscreen'));
    await tester.pumpAndSettle();

    expect(browserWorkspace.activeStandalone, isTrue);
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsNothing);

    // 2. Open Find in page (temporarily overrides standalone to show the bar).
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Find in page'));
    await tester.pumpAndSettle();
    expect(findBar, findsOneWidget);

    // 3. Emit a discrete workspace change while Find is open so
    //    `_onWorkspaceChanged` runs with `_standaloneActive == false`.
    factory.last.navigation.value = navigationState(
      url: 'http://gpu.tunn:3000/next',
      title: 'Next',
    );
    await tester.pump();

    // 4. Close Find in page (returns the Scaffold to standalone == true).
    await tester.tap(find.byTooltip('Close find'));
    await tester.pumpAndSettle();
    expect(findBar, findsNothing);
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsNothing);

    // 5. Exit fullscreen from the More sheet; the header must come back.
    await tester.tap(find.byTooltip('More'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Exit fullscreen'));
    await tester.pumpAndSettle();

    expect(browserWorkspace.activeStandalone, isFalse);
    expect(find.byKey(const ValueKey('browser-top-chrome')), findsOneWidget);
  });

  testWidgets(
      'the address bar keeps the same height across blurred, empty, and non-empty states',
      (tester) async {
    await pumpLoadedPage(tester);

    // Blurred display with a loaded URL.
    expect(addressDisplay, findsOneWidget);
    final blurredHeight = tester.getSize(addressDisplay).height;

    // Focused with text (clear button visible).
    await focusAddress(tester);
    expect(addressField, findsOneWidget);
    final editingNonEmptyHeight = tester.getSize(addressField).height;

    // Focused and empty (clear button gone).
    await tester.tap(find.byTooltip('Clear'));
    await tester.pumpAndSettle();
    expect(addressField, findsOneWidget);
    expect(addressText(tester), isEmpty);
    final editingEmptyHeight = tester.getSize(addressField).height;

    expect(editingNonEmptyHeight, blurredHeight);
    expect(editingEmptyHeight, blurredHeight);
  });

  testWidgets(
    'library updates do not rebuild the tab body and regular tab updates do not rebuild Scaffold',
    (tester) async {
      final browserWorkspace = workspace();
      await browserWorkspace.ensureProxy();
      final roomController = await room(const [
        RoomNode(name: 'gpu', status: NodeStatus.online),
      ]);
      final first = browserWorkspace.newTab(url: 'http://gpu.tunn:3000');
      final second = browserWorkspace.newTab(
        url: 'http://box.tunn:8080',
        activate: false,
      );

      var tabBodyBuilds = 0;
      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.catppuccin,
          ),
          home: BrowserPage(
            workspace: browserWorkspace,
            roomController: roomController,
            palette: AppPalette.catppuccin,
            tabBodyBuilder: (context, tab) {
              tabBodyBuilds += 1;
              return ColoredBox(
                key: ValueKey('custom-body-${tab.id}'),
                color: Colors.black,
              );
            },
          ),
        ),
      );
      await tester.pumpAndSettle();

      factory.drivers[0].navigation.value = navigationState(
        url: 'http://gpu.tunn:3000',
        title: 'GPU',
      );
      await tester.pump();

      final buildsBeforeLibraryChanges = tabBodyBuilds;
      final scaffoldBefore = tester.widget<Scaffold>(find.byType(Scaffold));

      // Bookmark, recent, and node mutations must NOT rebuild the tab body or
      // the outer Scaffold.
      await browserWorkspace.toggleBookmark(
        url: 'http://gpu.tunn:3000',
        title: 'GPU',
      );
      await tester.pump();
      expect(find.byIcon(Icons.star_rounded), findsOneWidget);

      browserWorkspace.libraryState.remember('http://gpu.tunn:3000');
      await tester.pump();

      browserWorkspace.updateNodes(const [
        RoomNode(name: 'gpu', status: NodeStatus.online),
        RoomNode(name: 'laptop', status: NodeStatus.online),
      ]);
      await tester.pump();

      await browserWorkspace.removeBookmark('http://gpu.tunn:3000');
      await browserWorkspace.clearRecents();
      await tester.pump();

      expect(tabBodyBuilds, buildsBeforeLibraryChanges);
      expect(
        identical(tester.widget<Scaffold>(find.byType(Scaffold)), scaffoldBefore),
        isTrue,
      );

      // Navigating and switching between non-standalone tabs updates the body
      // and address bar without rebuilding the outer Scaffold.
      factory.drivers[0].navigation.value = navigationState(
        url: 'http://gpu.tunn:3000/dashboard',
        title: 'Dashboard',
      );
      await tester.pump();
      expect(addressText(tester), 'gpu.tunn:3000/dashboard');
      expect(
        identical(tester.widget<Scaffold>(find.byType(Scaffold)), scaffoldBefore),
        isTrue,
      );

      browserWorkspace.switchTab(second.id);
      await tester.pump();
      expect(addressText(tester), 'box.tunn:8080');
      expect(
        identical(tester.widget<Scaffold>(find.byType(Scaffold)), scaffoldBefore),
        isTrue,
      );

      // Switching back to the first tab still leaves the outer Scaffold intact.
      browserWorkspace.switchTab(first.id);
      await tester.pump();
      expect(
        identical(tester.widget<Scaffold>(find.byType(Scaffold)), scaffoldBefore),
        isTrue,
      );
    },
  );

  testWidgets(
    'didUpdateWidget rebinds workspace and roomController listeners',
    (tester) async {
      final workspaceA = workspace();
      final workspaceB = workspace();
      await workspaceA.ensureProxy();
      await workspaceB.ensureProxy();
      workspaceA.newTab(url: 'http://alpha.tunn:3000');
      workspaceB.newTab(url: 'http://beta.tunn:8080');

      final roomA = await room(const [RoomNode(name: 'alpha', status: NodeStatus.online)]);
      addTearDown(roomA.dispose);
      final roomB = await room(const [RoomNode(name: 'beta', status: NodeStatus.online)]);
      addTearDown(roomB.dispose);

      await tester.pumpWidget(wrap(workspaceA, roomA));
      await tester.pumpAndSettle();
      expect(addressText(tester), 'alpha.tunn:3000');
      expect(workspaceA.nodes.map((n) => n.name), ['alpha']);

      // Swap both workspace and roomController on the existing State.
      await tester.pumpWidget(wrap(workspaceB, roomB));
      await tester.pumpAndSettle();
      expect(addressText(tester), 'beta.tunn:8080');
      expect(workspaceB.nodes.map((n) => n.name), ['beta']);

      // Mutations on the old roomController/workspace must NOT update the page
      // or workspaceB.
      roomA.applyWatchedRoom(
        const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'stale', status: NodeStatus.online)],
        ),
      );
      workspaceA.newTab(url: 'http://stale.tunn:9000');
      await tester.pump();
      expect(addressText(tester), 'beta.tunn:8080');
      expect(workspaceB.nodes.map((n) => n.name), ['beta']);

      // Mutations on the new roomController/workspace DO update the page.
      roomB.applyWatchedRoom(
        const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'gamma', status: NodeStatus.online)],
        ),
      );
      workspaceB.newTab(url: 'http://gamma.tunn:5173');
      await tester.pump();
      expect(addressText(tester), 'gamma.tunn:5173');
      expect(workspaceB.nodes.map((n) => n.name), ['gamma']);
    },
  );

  testWidgets(
    'disposing BrowserPage while find bar is open clears find highlights on the tab',
    (tester) async {
      await pumpLoadedPage(tester);

      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Find in page'));
      await tester.pumpAndSettle();
      expect(findBar, findsOneWidget);

      final clearsBeforeDispose = factory.last.findClears;
      await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
      await tester.pump();

      expect(factory.last.findClears, clearsBeforeDispose + 1);
    },
  );

  testWidgets(
    'out-of-order findInPage completions are ignored by find generation guard',
    (tester) async {
      await pumpLoadedPage(tester);

      final firstQuery = Completer<BrowserFindResult>();
      final secondQuery = Completer<BrowserFindResult>();
      factory.last.onFindInPage = (query, {required forward}) {
        if (query == 'a') return firstQuery.future;
        return secondQuery.future;
      };

      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Find in page'));
      await tester.pumpAndSettle();

      final field = find.byKey(const ValueKey('find-in-page-field'));
      await tester.enterText(field, 'a');
      await tester.pump();
      await tester.enterText(field, 'ab');
      await tester.pump();

      // Newer query completes first with 1/2.
      secondQuery.complete(
        const BrowserFindResult(activeMatch: 1, totalMatches: 2),
      );
      await tester.pump();
      expect(findCounter(tester), '1/2');

      // Stale earlier query completes later with 4/9 -> must be ignored.
      firstQuery.complete(
        const BrowserFindResult(activeMatch: 4, totalMatches: 9),
      );
      await tester.pump();
      expect(findCounter(tester), '1/2');
    },
  );

  group('float to terminal controls', () {
    testWidgets('hidden when onFloatToTerminal is null', (tester) async {
      await pumpBrowser(tester, url: 'https://example.com');
      expect(find.byKey(const ValueKey('browser-float-button')), findsNothing);

      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('page-action-float')), findsNothing);
      expect(find.text('Minimize to floating window'), findsNothing);
    });

    testWidgets(
      'shown in top bar and actions sheet when onFloatToTerminal is provided',
      (tester) async {
        var floatCalls = 0;
        await pumpBrowser(
          tester,
          url: 'https://example.com/guide',
          onFloatToTerminal: () => floatCalls += 1,
        );

        final floatBtn = find.byKey(const ValueKey('browser-float-button'));
        expect(floatBtn, findsOneWidget);
        await tester.tap(floatBtn);
        await tester.pump();
        expect(floatCalls, 1);

        // Also accessible via the More page-actions sheet (e.g. in fullscreen).
        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        final sheetRow = find.byKey(const ValueKey('page-action-float'));
        expect(sheetRow, findsOneWidget);
        expect(find.text('Minimize to floating window'), findsOneWidget);
        await tester.tap(sheetRow);
        await tester.pumpAndSettle();
        expect(floatCalls, 2);
      },
    );

    testWidgets(
      'float button is disabled when there is no active page URL',
      (tester) async {
        var floatCalls = 0;
        await pumpBrowser(
          tester,
          onFloatToTerminal: () => floatCalls += 1,
        );

        final floatBtnFinder = find.byKey(
          const ValueKey('browser-float-button'),
        );
        expect(floatBtnFinder, findsOneWidget);
        final iconButton = tester.widget<IconButton>(floatBtnFinder);
        expect(iconButton.onPressed, isNull);
        expect(floatCalls, 0);
      },
    );
  });
}

/// A valid 1×1 PNG as a `data:` URI, standing in for a captured favicon.
const String _onePixelPng =
    'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlE'
    'QVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==';
