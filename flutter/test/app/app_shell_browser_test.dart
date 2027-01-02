import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/web_hub_page.dart';
import 'package:tunn_app/features/browser/presentation/widgets/room_web_hub_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';

import '../features/browser/browser_test_support.dart';
import '../support/core_doubles.dart';
import '../support/room_doubles.dart';
import '../support/sftp_doubles.dart';
import '../support/terminal_doubles.dart';
import 'app_shell_test_support.dart';

void main() {
  late FakeSocksBackend backend;
  late TunnSocksProxy proxy;
  late FakeRoomClient client;

  setUp(() {
    backend = FakeSocksBackend();
    proxy = TunnSocksProxy(backend);
    client = FakeRoomClient(
      info: const RoomInfo(
        room: 'ab12',
        self: 'meng',
        nodes: [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            hostKey: 'ssh-ed25519 LAPTOP',
          ),
        ],
      ),
    );
  });

  Future<RoomController> readyController() =>
      readyRoomController(client: client);

  Widget shell(
    RoomController controller, {
    BrowserStorageRepository? browserStorage,
    BrowserWorkspaceController? browserWorkspace,
    TerminalWorkspaceController? workspaceController,
    FakeSftpRepository? sftpRepository,
    ThemeController? themeController,
  }) => buildAppShell(
    roomController: controller,
    workspaceController: workspaceController,
    themeController: themeController,
    sftpRepository: sftpRepository,
    browserStorage: browserStorage,
    browserWorkspace: browserWorkspace,
    socksProxy: proxy,
  );

  Future<void> settle(WidgetTester tester) => settleAppShell(tester);

  Future<void> openRoomTab(WidgetTester tester) async {
    await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
    await settle(tester);
  }

  Future<void> openWebSection(WidgetTester tester) async {
    await tester.tap(find.byKey(const ValueKey('nav-tab-web')));
    await settle(tester);
  }

  Future<void> openBrowser(
    WidgetTester tester, {
    String address = 'laptop:3000',
  }) async {
    if (find
        .byKey(const ValueKey('room-web-address-input'))
        .evaluate()
        .isEmpty) {
      await openWebSection(tester);
    }
    await tester.enterText(
      find.byKey(const ValueKey('room-web-address-input')),
      address,
    );
    await tester.testTextInput.receiveAction(TextInputAction.go);
    await settle(tester);
  }

  /// The tab-count badge in the Browser's bottom bar.
  Finder tabBadge(String count) =>
      find.descendant(of: find.byTooltip('Tabs'), matching: find.text(count));

  Future<void> sendLifecycle(WidgetTester tester, String state) async {
    await tester.binding.defaultBinaryMessenger.handlePlatformMessage(
      'flutter/lifecycle',
      const StringCodec().encodeMessage(state),
      (_) {},
    );
    await tester.pump();
  }

  Future<void> resume(WidgetTester tester) async {
    // Mirror the iOS background -> foreground sequence:
    // inactive -> paused -> inactive -> resumed.
    await sendLifecycle(tester, 'AppLifecycleState.inactive');
    await sendLifecycle(tester, 'AppLifecycleState.paused');
    await sendLifecycle(tester, 'AppLifecycleState.inactive');
    await sendLifecycle(tester, 'AppLifecycleState.resumed');
  }

  testWidgets(
    'switching to the Browser tab is lazy; opening a page starts the proxy',
    (tester) async {
      final controller = await readyController();

      await tester.pumpWidget(shell(controller));
      await settle(tester);
      expect(backend.starts, isEmpty);

      // Opening the Room Web section does NOT start the proxy.
      await openWebSection(tester);
      expect(backend.starts, isEmpty);
      expect(proxy.isRunning, isFalse);

      // Opening a URL pushes BrowserPage and starts the proxy.
      await openBrowser(tester);

      expect(find.byType(BrowserPage), findsOneWidget);
      expect(backend.starts, hasLength(1));
      final start = backend.starts.single;
      expect(start['relay'], 'tunn.sh');
      expect(start['keyPem'], isNotEmpty);
      expect(start['nodesJson'], contains('laptop'));
      expect(start['nodesJson'], contains('ssh-ed25519 LAPTOP'));
      expect(proxy.isRunning, isTrue);
    },
  );

  testWidgets('a node refresh is pushed to the running proxy', (tester) async {
    final controller = await readyController();

    await tester.pumpWidget(shell(controller));
    await settle(tester);
    await openBrowser(tester);
    expect(proxy.isRunning, isTrue);

    client.info = const RoomInfo(
      room: 'ab12',
      self: 'meng',
      nodes: [
        RoomNode(
          name: 'laptop',
          status: NodeStatus.online,
          hostKey: 'ssh-ed25519 LAPTOP',
        ),
        RoomNode(
          name: 'gpu',
          status: NodeStatus.online,
          hostKey: 'ssh-ed25519 GPU',
        ),
      ],
    );
    await controller.refresh();
    await tester.pump();

    expect(backend.updatedNodes, hasLength(1));
    expect(backend.updatedNodes.single, contains('gpu'));
  });

  testWidgets(
    'foreground resume probes/resumes the proxy pool, ignores transient inactive -> resumed, and re-points workspace on rebound port',
    (tester) async {
      final controller = await readyController();

      await tester.pumpWidget(shell(controller));
      await settle(tester);
      await openBrowser(tester);
      expect(proxy.isRunning, isTrue);

      // Transient inactive -> resumed (e.g. Control Center) does not resume/reset.
      await sendLifecycle(tester, 'AppLifecycleState.inactive');
      await sendLifecycle(tester, 'AppLifecycleState.resumed');
      expect(backend.resumes, isEmpty);
      expect(backend.resets, isEmpty);
      expect(proxy.endpoint!.addr, '127.0.0.1:54321');

      // Full background -> foreground probes/resumes the pool keeping the same listener.
      await resume(tester);
      expect(backend.resumes, ['127.0.0.1:54321']);
      expect(backend.resets, isEmpty);
      expect(proxy.endpoint!.addr, '127.0.0.1:54321');

      // When iOS reclaims the loopback socket and resume reports a fresh port,
      // the workspace is re-pointed.
      backend.resumeReply = '{"ok":true,"addr":"127.0.0.1:60000"}';
      await resume(tester);
      expect(backend.resumes, ['127.0.0.1:54321', '127.0.0.1:54321']);
      expect(backend.resets, isEmpty);
      expect(proxy.endpoint!.addr, '127.0.0.1:60000');
      final page = tester.widget<BrowserPage>(find.byType(BrowserPage));
      expect(page.workspace.endpoint!.addr, '127.0.0.1:60000');
    },
  );

  testWidgets('disposing the shell stops the proxy', (tester) async {
    final controller = await readyController();

    await tester.pumpWidget(shell(controller));
    await settle(tester);
    await openBrowser(tester);
    expect(proxy.isRunning, isTrue);

    await tester.pumpWidget(const SizedBox());
    await tester.pump();

    expect(backend.stoppedAddrs, ['127.0.0.1:54321']);
    expect(proxy.isRunning, isFalse);
  });

  testWidgets(
    'the persisted Browser history loads into the Browser tab without starting the proxy',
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
      final controller = await readyController();

      await tester.pumpWidget(shell(controller, browserStorage: storage));
      await settle(tester);
      await openWebSection(tester);

      expect(backend.starts, isEmpty);
      expect(find.text('BOOKMARKS'), findsOneWidget);
      expect(find.text('Box dev'), findsWidgets);
      expect(find.text('grafana:8080'), findsOneWidget);
    },
  );

  testWidgets('open tabs survive leaving and re-opening the Browser', (
    tester,
  ) async {
    final controller = await readyController();

    await tester.pumpWidget(shell(controller));
    await settle(tester);
    await openBrowser(tester);

    expect(tabBadge('1'), findsOneWidget);

    await tester.binding.handlePopRoute();
    await settle(tester);

    expect(find.byType(WebHubPage), findsOneWidget);
    expect(find.text('OPEN TABS'), findsOneWidget);
    expect(find.byKey(const ValueKey('room-web-tab:tab-0')), findsOneWidget);

    await tester.tap(find.byKey(const ValueKey('room-web-tab:tab-0')));
    await settle(tester);
    expect(find.byType(BrowserPage), findsOneWidget);
    expect(tabBadge('1'), findsOneWidget);
  });

  testWidgets(
    'opening a link from the terminal opens an isolated floating tab that closes on return',
    (tester) async {
      final controller = await readyController();
      final browserStorage = BrowserStorageRepository(MemoryKvStore());
      final browserWs = BrowserWorkspaceController(
        roomController: controller,
        socksProxy: proxy,
        storage: browserStorage,
      );
      addTearDown(browserWs.dispose);

      await tester.pumpWidget(
        shell(
          controller,
          browserStorage: browserStorage,
          browserWorkspace: browserWs,
        ),
      );
      await settle(tester);
      await openRoomTab(tester);

      await tester.tap(find.text('laptop'));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);

      final page = tester.widget<TerminalPage>(find.byType(TerminalPage));
      page.deps.onOpenBrowserUrl!('http://box.tunn:5173');
      await settle(tester);

      expect(find.byType(BrowserPage), findsOneWidget);
      final browser = tester.widget<BrowserPage>(find.byType(BrowserPage));
      expect(browser.workspace.activeTab?.url, 'http://box.tunn:5173');
      expect(browser.workspace.tabCount, 1);
      expect(browserWs.tabCount, 0);
      expect(browserWs.rootTabState.floatingTabCount, 1);
      expect(backend.starts, hasLength(1));

      // Popping back to TerminalPage closes the unfloated TUI tab.
      await tester.binding.handlePopRoute();
      await settle(tester);
      expect(find.byType(BrowserPage), findsNothing);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(browserWs.tabCount, 0);
      expect(browserWs.rootTabState.floatingTabCount, 0);

      await tester.binding.handlePopRoute();
      await settle(tester);
      await openWebSection(tester);
      expect(find.text('OPEN TABS'), findsNothing);
    },
  );

  testWidgets(
    'strict tab isolation: TUI BrowserPage never shows Room tabs, and Room/Inbox UI never counts or shows TUI tabs',
    (tester) async {
      final controller = await readyController();
      final browserStorage = BrowserStorageRepository(MemoryKvStore());
      final drivers = FakeBrowserDriverFactory();
      addTearDown(drivers.disposeAll);
      final browserWs = BrowserWorkspaceController(
        roomController: controller,
        socksProxy: proxy,
        createDriver: drivers.call,
        storage: browserStorage,
      );
      final terminalWs = TerminalWorkspaceController(FakeTerminalRepository());
      addTearDown(() {
        browserWs.dispose();
        terminalWs.dispose();
      });

      final firstRoomTab = browserWs.newTab(
        url: 'http://workstation-a.tunn:3000',
      );
      final secondRoomTab = browserWs.newTab(
        url: 'http://build-node.tunn:8080',
      );
      browserWs.switchTab(firstRoomTab.id);

      await tester.pumpWidget(
        shell(
          controller,
          browserStorage: browserStorage,
          browserWorkspace: browserWs,
          workspaceController: terminalWs,
        ),
      );
      await settle(tester);
      await openRoomTab(tester);
      await tester.tap(find.text('laptop'));
      await settle(tester);

      final nodeId = terminalWs.activeSession!.host.id;
      final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
      terminal.deps.onOpenBrowserUrl!('https://github.com/org/repo/pull/42');
      await settle(tester);

      expect(find.byType(BrowserPage), findsOneWidget);
      expect(browserWs.tabCount, 2);
      expect(browserWs.activeTab?.id, firstRoomTab.id);
      expect(browserWs.rootTabState.floatingTabCount, 1);

      final tuiBrowser = tester.widget<BrowserPage>(find.byType(BrowserPage));
      expect(tuiBrowser.workspace.tabCount, 1);
      expect(tuiBrowser.onExitToHub, isNull);
      expect(find.byTooltip('Tabs'), findsNothing);
      expect(find.byKey(const ValueKey('browser-home-button')), findsNothing);
      expect(
        find.byKey(const ValueKey('browser-new-tab-button')),
        findsNothing,
      );
      expect(
        find.byKey(const ValueKey('browser-float-button')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('browser-toolbar-comment-button')),
        findsOneWidget,
      );

      // target="_blank" from the TUI tab navigates the single floating tab in place.
      drivers.drivers.last.emitOpenNewTab('https://docs.example.com/guide');
      await settle(tester);
      expect(browserWs.tabCount, 2);
      expect(tuiBrowser.workspace.tabCount, 1);
      expect(
        tuiBrowser.workspace.activeTab?.url,
        'https://docs.example.com/guide',
      );

      // Float the active TUI tab, then leave terminal to check Room/Inbox UI.
      await tester.tap(find.byKey(const ValueKey('browser-float-button')));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(browserWs.rootTabState.floatingTabsForNode(nodeId), hasLength(1));

      await tester.binding.handlePopRoute();
      await settle(tester);
      final webBadge = find.byKey(const ValueKey('nav-web-badge'));
      expect(
        find.descendant(of: webBadge, matching: find.text('2')),
        findsOneWidget,
      );

      await openWebSection(tester);
      expect(find.textContaining('workstation-a'), findsWidgets);
      expect(find.textContaining('build-node'), findsWidgets);
      expect(find.textContaining('docs.example.com'), findsNothing);
      expect(find.textContaining('github.com'), findsNothing);

      // Close all Room tabs preserves the floated TUI tab.
      await browserWs.closeAllTabs();
      await settle(tester);
      expect(browserWs.tabCount, 0);
      expect(browserWs.rootTabState.floatingTabsForNode(nodeId), hasLength(1));
      expect(terminalWs.floatingWindows.itemsForNode(nodeId), hasLength(1));
      expect(secondRoomTab.url, 'http://build-node.tunn:8080');
    },
  );

  testWidgets('the room Disconnect menu tears sessions, tabs and proxy down', (
    tester,
  ) async {
    final controller = await readyController();
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.noNetwork(),
    );
    addTearDown(workspace.dispose);

    await tester.pumpWidget(shell(controller, workspaceController: workspace));
    await settle(tester);
    await openRoomTab(tester);

    await tester.tap(find.text('laptop'));
    await settle(tester);
    expect(find.byType(TerminalPage), findsOneWidget);
    expect(workspace.sessions, hasLength(1));

    await tester.binding.handlePopRoute();
    await settle(tester);
    await openBrowser(tester);
    expect(backend.starts, hasLength(1));
    expect(proxy.isRunning, isTrue);

    await tester.binding.handlePopRoute();
    await settle(tester);

    await tester.tap(
      find.byWidgetPredicate((widget) => widget is PopupMenuButton),
    );
    await settle(tester);
    await tester.tap(find.text('Disconnect'));
    await settle(tester);
    expect(find.text('Disconnect?'), findsOneWidget);

    await tester.tap(find.widgetWithText(FilledButton, 'Disconnect'));
    await settle(tester);

    expect(workspace.sessions, isEmpty);
    expect(backend.stoppedAddrs, ['127.0.0.1:54321']);
    expect(proxy.isRunning, isFalse);
    expect(controller.status, RoomStatus.needsSetup);
    expect(find.text('Pair with your room'), findsOneWidget);
  });

  testWidgets('a stalled SSH close does not delay Disconnect', (tester) async {
    final stalled = Completer<void>();
    final transport = FakeTerminalSession(closeGate: stalled.future);
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.immediate(transport),
    );
    addTearDown(() {
      if (!stalled.isCompleted) stalled.complete();
      workspace.dispose();
    });

    final controller = await readyController();
    await tester.pumpWidget(shell(controller, workspaceController: workspace));
    await settle(tester);

    await openRoomTab(tester);
    await tester.tap(find.text('laptop'));
    await settle(tester);
    expect(find.byType(TerminalPage), findsOneWidget);
    expect(
      workspace.sessions.single.status,
      TerminalConnectionStatus.connected,
    );
    await tester.binding.handlePopRoute();
    await settle(tester);

    await tester.tap(
      find.byWidgetPredicate((widget) => widget is PopupMenuButton),
    );
    await settle(tester);
    await tester.tap(find.text('Disconnect'));
    await settle(tester);
    expect(find.text('Disconnect?'), findsOneWidget);
    await tester.tap(find.widgetWithText(FilledButton, 'Disconnect'));
    await settle(tester);

    expect(stalled.isCompleted, isFalse);
    expect(workspace.sessions, isEmpty);
    expect(controller.status, RoomStatus.needsSetup);
    expect(find.text('Pair with your room'), findsOneWidget);
  });

  group('AppShell <-> Browser route & lifecycle wiring', () {
    testWidgets(
      'Web Hub temporary tab: no Home button, + New tab opens in-browser Start Page, popping cleans up blank tabs, and closing all returns to WebHubPage',
      (tester) async {
        final controller = await readyController();

        await tester.pumpWidget(shell(controller));
        await settle(tester);
        expect(find.byType(RoomPage), findsOneWidget);

        // 1. Open Browser from Web Hub: Web toolbar has + New tab & Tabs, no Home button.
        await openBrowser(tester, address: 'workstation-a.tunn:3000');
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(tabBadge('1'), findsOneWidget);
        expect(find.byKey(const ValueKey('browser-home-button')), findsNothing);
        expect(
          find.byKey(const ValueKey('browser-new-tab-button')),
          findsOneWidget,
        );

        // 2. Tap + New tab -> stays in BrowserPage showing Start Page, then pop cleans up blank tab.
        await tester.tap(find.byKey(const ValueKey('browser-new-tab-button')));
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(
          find.byKey(const ValueKey('browser-start-page')),
          findsOneWidget,
        );
        expect(tabBadge('2'), findsOneWidget);

        await tester.binding.handlePopRoute();
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(WebHubPage), findsOneWidget);
        expect(find.byType(RoomWebHubView), findsOneWidget);
        expect(find.text('OPEN TABS'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('room-web-tab:tab-0')),
          findsOneWidget,
        );
        // Blank Start Page tab was cleaned up on exit.
        expect(find.text('Start page'), findsNothing);

        // 3. Re-open tab -> tap + New tab -> submit URL from address bar opens 2nd tab.
        await tester.tap(find.byKey(const ValueKey('room-web-tab:tab-0')));
        await settle(tester);
        await tester.tap(find.byKey(const ValueKey('browser-new-tab-button')));
        await settle(tester);
        expect(
          find.byKey(const ValueKey('browser-start-page')),
          findsOneWidget,
        );

        await tester.tap(find.byKey(const ValueKey('address-display')));
        await settle(tester);
        await tester.enterText(
          find.byKey(const ValueKey('address-field')),
          'build-node.tunn:8080',
        );
        await tester.testTextInput.receiveAction(TextInputAction.go);
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(find.byKey(const ValueKey('browser-start-page')), findsNothing);
        expect(tabBadge('2'), findsOneWidget);

        // 4. Close all -> returns to WebHubPage with no tabs.
        await tester.tap(find.byTooltip('Tabs'));
        await settle(tester);
        expect(find.text('New tab'), findsNothing);
        await tester.tap(find.byKey(const ValueKey('close-all-tabs')));
        await settle(tester);
        await tester.tap(find.widgetWithText(FilledButton, 'Close all'));
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(WebHubPage), findsOneWidget);
        expect(find.text('OPEN TABS'), findsNothing);
      },
    );

    testWidgets(
      'Web Hub bookmark tab opens fullscreen with Home & Reload; Home navigates to bookmark home URL and Back to Web returns to WebHubPage',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final drivers = FakeBrowserDriverFactory();
        addTearDown(drivers.disposeAll);
        await storage.saveBookmarks([
          BrowserBookmark(
            url: 'http://workstation-a.tunn:3001/home',
            title: 'Grafana',
            createdAt: DateTime.utc(2026, 12, 30),
          ),
        ]);
        final browserWs = BrowserWorkspaceController(
          roomController: controller,
          socksProxy: proxy,
          createDriver: drivers.call,
          storage: storage,
        );
        addTearDown(browserWs.dispose);

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
          ),
        );
        await settle(tester);
        await openWebSection(tester);

        await tester.tap(find.text('Grafana'));
        await settle(tester);

        expect(find.byType(BrowserPage), findsOneWidget);
        expect(find.byKey(const ValueKey('browser-top-chrome')), findsNothing);
        expect(
          find.byKey(const ValueKey('browser-home-button')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('browser-toolbar-reload-button')),
          findsOneWidget,
        );
        expect(find.byTooltip('Tabs'), findsNothing);

        // Simulate navigating to a sub-path, then tap Home -> stays in BrowserPage at home URL.
        drivers.last.navigation.value = navigationState(
          url: 'http://workstation-a.tunn:3001/d/alerts',
          title: 'Alerts',
        );
        await settle(tester);

        await tester.tap(find.byKey(const ValueKey('browser-home-button')));
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(drivers.last.loads.last, 'http://workstation-a.tunn:3001/home');

        // ••• -> Back to Web returns to WebHubPage keeping bookmark slot live.
        await tester.tap(find.byTooltip('More'));
        await settle(tester);
        await tester.tap(find.byKey(const ValueKey('page-action-back-to-web')));
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(WebHubPage), findsOneWidget);
        expect(browserWs.tabCount, 1);
      },
    );

    testWidgets(
      'WebHubPage address input unfocuses when switching to Inbox or Room tab',
      (tester) async {
        final controller = await readyController();
        final themeController = ThemeController(
          InMemoryThemePreferences(
            const ThemePreferences(
              themeMode: ThemeMode.system,
              palette: AppPalette.tunn,
              showInboxTab: true,
            ),
          ),
        );
        addTearDown(themeController.dispose);
        await themeController.load();

        await tester.pumpWidget(
          shell(controller, themeController: themeController),
        );
        await settle(tester);
        await openWebSection(tester);

        final inputFinder = find.byKey(
          const ValueKey('room-web-address-input'),
        );
        await tester.tap(inputFinder);
        await tester.pump();
        final addressFocus = tester.widget<TextField>(inputFinder).focusNode!;
        expect(addressFocus.hasFocus, isTrue);

        // Switching to Inbox tab unfocuses the offstage RoomWebHubView input.
        await tester.tap(find.byKey(const ValueKey('nav-tab-inbox')));
        await settle(tester);
        expect(addressFocus.hasFocus, isFalse);
        expect(tester.testTextInput.isVisible, isFalse);

        // Return to Web tab, focus again, then switch to Room -> unfocused & unmounted.
        await openWebSection(tester);
        await tester.tap(inputFinder);
        await tester.pump();
        expect(
          tester.widget<TextField>(inputFinder).focusNode!.hasFocus,
          isTrue,
        );
        expect(tester.testTextInput.isVisible, isTrue);
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settle(tester);
        expect(find.byType(RoomWebHubView), findsNothing);
        expect(tester.testTextInput.isVisible, isFalse);
      },
    );

    testWidgets(
      'BrowserPage opened from TerminalPage renders 5-button TUI toolbar, floats to TerminalPage, and system back cleans up transient tab without escaping to WebHubPage',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final browserWs = BrowserWorkspaceController(
          roomController: controller,
          socksProxy: proxy,
          storage: storage,
        );
        addTearDown(browserWs.dispose);

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
          ),
        );
        await settle(tester);
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);

        // 1. Open link from TerminalPage: verify 5-button TUI toolbar and no WebHub escape.
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('http://workstation-a.tunn:5173');
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        final browser = tester.widget<BrowserPage>(find.byType(BrowserPage));
        expect(browser.onExitToHub, isNull);
        expect(find.byTooltip('Back'), findsOneWidget);
        expect(find.byTooltip('Forward'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('browser-float-button')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('browser-toolbar-comment-button')),
          findsOneWidget,
        );
        expect(find.byTooltip('More'), findsOneWidget);
        expect(find.byKey(const ValueKey('browser-home-button')), findsNothing);
        expect(
          find.byKey(const ValueKey('browser-new-tab-button')),
          findsNothing,
        );
        expect(find.byTooltip('Tabs'), findsNothing);

        // System back pops only BrowserPage back to TerminalPage and cleans up transient tab.
        await tester.binding.handlePopRoute();
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(browserWs.rootTabState.floatingTabCount, 0);

        // 2. Float button in bottom toolbar floats tab to TerminalPage.
        terminal.deps.onOpenBrowserUrl!('http://laptop.tunn:5173');
        await settle(tester);
        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(browserWs.rootTabState.floatingTabCount, 1);
      },
    );

    testWidgets(
      'hoisted browserWorkspace restarts proxy after unmount/remount (Lock -> Unlock)',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final browserWs = BrowserWorkspaceController(
          roomController: controller,
          socksProxy: proxy,
          storage: storage,
        );
        addTearDown(browserWs.dispose);

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
          ),
        );
        await settle(tester);
        await openBrowser(tester);
        expect(proxy.isRunning, isTrue);
        expect(browserWs.endpoint?.addr, '127.0.0.1:54321');
        expect(backend.starts, hasLength(1));

        // Unmount AppShell while hoisted instances stay alive.
        await tester.pumpWidget(const SizedBox());
        await tester.pump();
        expect(proxy.isRunning, isFalse);
        expect(browserWs.endpoint, isNull);

        // Remount AppShell with a new loopback port on restart.
        backend.startReply = '{"addr":"127.0.0.1:54322"}';
        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
          ),
        );
        await settle(tester);
        await openBrowser(tester);

        expect(proxy.isRunning, isTrue);
        expect(backend.starts, hasLength(2));
        expect(browserWs.endpoint?.addr, '127.0.0.1:54322');
      },
    );

    testWidgets(
      'unmounting AppShell while BrowserPage is open on a transient terminal link closes it and restores Room tabs',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final browserWs = BrowserWorkspaceController(
          roomController: controller,
          socksProxy: proxy,
          storage: storage,
        );
        addTearDown(browserWs.dispose);

        final firstTab = browserWs.newTab(
          url: 'http://workstation-a.tunn:3000',
        );
        final secondTab = browserWs.newTab(url: 'http://build-node.tunn:8080');
        browserWs.switchTab(firstTab.id);

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
          ),
        );
        await settle(tester);
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);

        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('https://github.com/org/repo/pull/42');
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(browserWs.rootTabState.floatingTabCount, 1);

        await tester.pumpWidget(const SizedBox());
        await tester.pump();
        await tester.pump();

        expect(browserWs.rootTabState.floatingTabCount, 0);
        expect(browserWs.tabCount, 2);
        expect(browserWs.tabs.map((tab) => tab.id), [
          firstTab.id,
          secondTab.id,
        ]);
        expect(browserWs.activeTab?.id, firstTab.id);
      },
    );

    testWidgets(
      'swapping MaterialApp.home away from AppShell while BrowserPage stays pushed keeps the transient tab intact until popped',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final browserWs = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          storage: storage,
        );
        final swapped = ValueNotifier<bool>(false);
        addTearDown(() {
          swapped.dispose();
          browserWs.dispose();
        });

        await tester.pumpWidget(
          MaterialApp(
            home: ValueListenableBuilder<bool>(
              valueListenable: swapped,
              builder: (context, isSwapped, _) {
                if (isSwapped) {
                  return const Scaffold(body: Text('Placeholder'));
                }
                return AppShell(
                  deps: buildTestAppDependencies(
                    roomController: controller,
                    browserStorage: storage,
                    browserWorkspace: browserWs,
                    socksProxy: proxy,
                  ),
                );
              },
            ),
          ),
        );
        await settle(tester);
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);

        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('https://github.com/org/repo/pull/99');
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(browserWs.rootTabState.floatingTabCount, 1);

        swapped.value = true;
        await tester.pump();
        await tester.pump();

        expect(find.byType(BrowserPage), findsOneWidget);
        expect(browserWs.rootTabState.floatingTabCount, 1);

        await tester.binding.handlePopRoute();
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(browserWs.tabCount, 0);
        expect(browserWs.rootTabState.floatingTabCount, 0);
      },
    );

    testWidgets(
      'terminal external link -> float to terminal -> restore -> dismiss lifecycle and Comment mode wiring',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final drivers = FakeBrowserDriverFactory();
        addTearDown(drivers.disposeAll);
        final browserWs = BrowserWorkspaceController(
          roomController: controller,
          socksProxy: proxy,
          createDriver: drivers.call,
          storage: storage,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository(),
        );
        addTearDown(() {
          browserWs.dispose();
          terminalWs.dispose();
        });

        final persistentTab = browserWs.newTab(url: 'http://laptop.tunn:3000');

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            workspaceController: terminalWs,
          ),
        );
        await settle(tester);

        // Direct Web Hub BrowserPage hides Comment mode (onSendComments == null).
        await openWebSection(tester);
        await tester.tap(
          find.byKey(ValueKey('room-web-tab:${persistentTab.id}')),
        );
        await settle(tester);
        await tester.tap(find.byTooltip('More'));
        await settle(tester);
        expect(
          find.byKey(const ValueKey('page-action-comment-mode')),
          findsNothing,
        );
        await tester.binding.handlePopRoute();
        await settle(tester);
        await tester.binding.handlePopRoute();
        await settle(tester);

        // Open Terminal and launch a loopback link with Comment mode enabled.
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);

        final nodeId = terminalWs.activeSession!.host.id;
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!(
          'http://laptop.tunn:5173/dashboard',
          initialCommentMode: true,
        );
        await settle(tester);

        expect(find.byType(BrowserPage), findsOneWidget);
        expect(browserWs.tabCount, 1);
        expect(browserWs.rootTabState.floatingTabCount, 1);
        final floatedTab = browserWs.rootTabState.activeFloatingTabForNode(
          nodeId,
        )!;
        expect(floatedTab.commentModeEnabled, isTrue);
        expect(find.byKey(BrowserPage.addCommentButtonKey), findsOneWidget);

        // Queue a comment, then float to terminal dock.
        await tester.tap(find.byKey(BrowserPage.addCommentButtonKey));
        await settle(tester);
        await tester.enterText(
          find.byKey(BrowserPage.inlineCommentInputKey),
          'Adjust padding',
        );
        await tester.tap(find.byKey(BrowserPage.inlineCommentSubmitKey));
        await settle(tester);

        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(
          browserWs.rootTabState.floatingTabById(floatedTab.id),
          isNotNull,
        );
        expect(browserWs.tabById(floatedTab.id), isNull);
        expect(browserWs.activeTab?.id, persistentTab.id);

        final floated = terminalWs.floatingWindows.itemsForNode(nodeId).single;
        expect(floated.kind, TerminalFloatingItemKind.browser);
        expect(floated.browserTabId, floatedTab.id);
        expect(floated.id, TerminalFloatingItem.idForBrowser(floatedTab.id));
        expect(floated.previewUrl, 'http://laptop.tunn:5173/dashboard');
        expect(floated.commentCount, 1);

        // Expand dock: comment badge renders "1", tapping card restores BrowserPage.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        final badge = find.byKey(
          TerminalFloatingDock.cardCommentBadgeKeyFor(floated.id),
        );
        expect(badge, findsOneWidget);
        expect(
          find.descendant(of: badge, matching: find.text('1')),
          findsOneWidget,
        );

        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(floated.id)),
        );
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(
          browserWs.rootTabState.activeFloatingTabForNode(nodeId)?.id,
          floatedTab.id,
        );

        // Pop without floating keeps item docked and tab alive.
        await tester.binding.handlePopRoute();
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(terminalWs.floatingWindows.itemsForNode(nodeId), hasLength(1));

        // Dismissing the floating card closes the isolated tab and keeps Room tab.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardCloseKeyFor(floated.id)),
        );
        await settle(tester);

        expect(terminalWs.floatingWindows.itemsForNode(nodeId), isEmpty);
        expect(browserWs.rootTabState.floatingTabById(floatedTab.id), isNull);
        expect(browserWs.tabById(persistentTab.id), isNotNull);
      },
    );
  });
}
