import 'dart:async';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/app/socks_sync_coordinator.dart';
import 'package:tunn_app/core/platform/browser_bridge.g.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_hub_sheet.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/inbox_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';

import '../support/core_doubles.dart';
import '../support/room_doubles.dart';
import '../support/sftp_doubles.dart';
import '../support/terminal_doubles.dart';
import '../features/browser/browser_test_support.dart';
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
    SocksSyncCoordinator? socksSyncCoordinator,
    TerminalWorkspaceController? workspaceController,
    FakeSftpRepository? sftpRepository,
  }) => buildAppShell(
    roomController: controller,
    workspaceController: workspaceController,
    sftpRepository: sftpRepository,
    browserStorage: browserStorage,
    deps: AppShellDeps(
      controllers: AppShellControllers(
        browserWorkspace: browserWorkspace,
        socksSyncCoordinator: socksSyncCoordinator,
      ),
      socksProxy: proxy,
    ),
  );

  Future<void> settle(WidgetTester tester) => settleAppShell(tester);

  Future<void> openRoomTab(WidgetTester tester) async {
    await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
    await settle(tester);
  }

  Future<void> openWebHubSheet(WidgetTester tester) async {
    if (find.byKey(const ValueKey('room-appbar-web-hub')).evaluate().isEmpty) {
      await openRoomTab(tester);
    }
    await tester.tap(find.byKey(const ValueKey('room-appbar-web-hub')));
    await settle(tester);
  }

  Future<void> openBrowser(
    WidgetTester tester, {
    String address = 'laptop:3000',
  }) async {
    if (find
        .byKey(const ValueKey('browser-hub-sheet-address-input'))
        .evaluate()
        .isEmpty) {
      await openWebHubSheet(tester);
    }
    await tester.enterText(
      find.byKey(const ValueKey('browser-hub-sheet-address-input')),
      address,
    );
    await tester.testTextInput.receiveAction(TextInputAction.go);
    await settle(tester);
  }

  /// The tab-count badge in the Browser's bottom bar.
  Finder tabBadge(String count) => find.descendant(
    of: find.byTooltip('Tabs'),
    matching: find.text(count),
  );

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

    // Opening the Web Hub sheet does NOT start the proxy.
    await openWebHubSheet(tester);
    expect(backend.starts, isEmpty);
    expect(proxy.isRunning, isFalse);

    // Opening a URL pushes BrowserPage and starts the proxy.
    await openBrowser(tester);

    expect(find.byType(BrowserPage), findsOneWidget);
    expect(backend.starts, hasLength(1));
    final start = backend.starts.single;
    expect(start['relay'], 'tunn.sh');
    expect(start['user'], 'tunn.sh');
    expect(start['keyPem'], isNotEmpty);
    expect(start['nodesJson'], contains('laptop'));
    expect(start['nodesJson'], contains('ssh-ed25519 LAPTOP'));
    expect(proxy.isRunning, isTrue);
  });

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
        RoomNode(name: 'laptop', status: NodeStatus.online, hostKey: 'ssh-ed25519 LAPTOP'),
        RoomNode(name: 'gpu', status: NodeStatus.online, hostKey: 'ssh-ed25519 GPU'),
      ],
    );
    await controller.refresh();
    await tester.pump();

    expect(backend.updatedNodes, hasLength(1));
    expect(backend.updatedNodes.single, contains('gpu'));
  });

  testWidgets('a foreground resume resets the proxy pool', (tester) async {
    final controller = await readyController();

    await tester.pumpWidget(shell(controller));
    await settle(tester);
    await openBrowser(tester);
    expect(proxy.isRunning, isTrue);

    await resume(tester);

    expect(backend.resets, ['127.0.0.1:54321']);
    // The listener the web view is bound to is untouched.
    expect(proxy.endpoint!.addr, '127.0.0.1:54321');
  });

  testWidgets('a transient inactive -> resumed does not reset the proxy',
      (tester) async {
    final controller = await readyController();

    await tester.pumpWidget(shell(controller));
    await settle(tester);
    await openBrowser(tester);
    expect(proxy.isRunning, isTrue);

    await sendLifecycle(tester, 'AppLifecycleState.inactive');
    await sendLifecycle(tester, 'AppLifecycleState.resumed');

    expect(backend.resets, isEmpty);
    expect(proxy.endpoint!.addr, '127.0.0.1:54321');
  });

  testWidgets('a resume that re-bound a new port re-points the workspace',
      (tester) async {
    final controller = await readyController();

    await tester.pumpWidget(shell(controller));
    await settle(tester);
    await openBrowser(tester);
    expect(proxy.isRunning, isTrue);

    // iOS reclaimed the loopback socket and the engine could not rebind the old
    // port, so the reset reports a fresh one.
    backend.resetReply = '{"ok":true,"addr":"127.0.0.1:60000"}';
    await resume(tester);

    expect(backend.resets, ['127.0.0.1:54321']);
    expect(proxy.endpoint!.addr, '127.0.0.1:60000');
    final page = tester.widget<BrowserPage>(find.byType(BrowserPage));
    expect(page.workspace.endpoint!.addr, '127.0.0.1:60000');
  });

  testWidgets('re-enrolling stops the proxy', (tester) async {
    final controller = await readyController();

    await tester.pumpWidget(shell(controller));
    await settle(tester);
    await openBrowser(tester);
    expect(proxy.isRunning, isTrue);

    controller.showOnboarding();
    await settle(tester);

    expect(backend.stoppedAddrs, ['127.0.0.1:54321']);
    expect(proxy.isRunning, isFalse);
  });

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

  testWidgets('the persisted Browser history loads into the Browser tab without starting the proxy',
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
    await openWebHubSheet(tester);

    expect(backend.starts, isEmpty);
    expect(find.text('BOOKMARKS'), findsOneWidget);
    expect(find.text('Box dev'), findsWidgets);
    // The Recent list shows the compact <node>:<port> form, matching Open Tabs
    // and Bookmarks.
    expect(find.text('grafana:8080'), findsOneWidget);
  });

  testWidgets('open tabs survive leaving and re-opening the Browser',
      (tester) async {
    final controller = await readyController();

    await tester.pumpWidget(shell(controller));
    await settle(tester);
    await openBrowser(tester);

    // One tab is open from submitting laptop:3000.
    expect(tabBadge('1'), findsOneWidget);

    // Leave the Browser with the system back (the header has no back button;
    // on iOS this is the edge swipe).
    await tester.binding.handlePopRoute();
    await settle(tester);

    // Back on RoomPage: AppBar 🌐 badge shows 1, and Web Hub sheet shows the open tab.
    expect(find.byType(RoomPage), findsOneWidget);
    await openWebHubSheet(tester);
    expect(find.text('OPEN TABS'), findsOneWidget);
    expect(
      find.byKey(const ValueKey('browser-hub-sheet-tab:tab-0')),
      findsOneWidget,
    );

    // Tap the open tab row to resume BrowserPage with the same tab.
    await tester.tap(find.byKey(const ValueKey('browser-hub-sheet-tab:tab-0')));
    await settle(tester);
    expect(find.byType(BrowserPage), findsOneWidget);
    expect(tabBadge('1'), findsOneWidget);
  });

  testWidgets(
      'opening a link from the terminal opens an isolated floating tab that closes on return',
      (tester) async {
    final controller = await readyController();
    final browserStorage = BrowserStorageRepository(MemoryKvStore());
    late final SocksSyncCoordinator socksSync;
    final browserWs = BrowserWorkspaceController(
      startProxy: () => socksSync.ensureProxy(),
      storage: browserStorage,
    );
    socksSync = SocksSyncCoordinator(
      roomController: controller,
      browserWorkspace: browserWs,
      socksProxy: proxy,
    );
    addTearDown(() {
      socksSync.dispose();
      browserWs.dispose();
    });

    await tester.pumpWidget(
      shell(
        controller,
        browserStorage: browserStorage,
        browserWorkspace: browserWs,
        socksSyncCoordinator: socksSync,
      ),
    );
    await settle(tester);
    await openRoomTab(tester);

    // Open the node's terminal from the room.
    await tester.tap(find.text('laptop'));
    await settle(tester);
    expect(find.byType(TerminalPage), findsOneWidget);

    // A link tap in the terminal hands the URL to the shell.
    final page = tester.widget<TerminalPage>(find.byType(TerminalPage));
    page.deps.onOpenBrowserUrl!('http://box.tunn:5173');
    await settle(tester);

    expect(find.byType(BrowserPage), findsOneWidget);
    final browser = tester.widget<BrowserPage>(find.byType(BrowserPage));
    expect(browser.workspace.activeTab?.url, 'http://box.tunn:5173');
    expect(browser.workspace.tabCount, 1);
    // Room workspace stays strictly isolated (0 Room tabs, 1 floating tab).
    expect(browserWs.tabCount, 0);
    expect(browserWs.rootTabState.floatingTabCount, 1);
    // The Browser's SOCKS5 proxy comes up for the room.
    expect(backend.starts, hasLength(1));

    // Popping back to TerminalPage closes the unfloated TUI tab.
    await tester.binding.handlePopRoute();
    await settle(tester);
    expect(find.byType(BrowserPage), findsNothing);
    expect(find.byType(TerminalPage), findsOneWidget);
    expect(browserWs.tabCount, 0);
    expect(browserWs.rootTabState.floatingTabCount, 0);

    // Returning to RoomPage and opening the Web Hub confirms no OPEN TABS.
    await tester.binding.handlePopRoute();
    await settle(tester);
    await openWebHubSheet(tester);
    expect(find.text('OPEN TABS'), findsNothing);
  });

  testWidgets(
      'strict tab isolation: TUI BrowserPage never shows Room tabs, and Room/Inbox UI never counts or shows TUI tabs',
      (tester) async {
    final controller = await readyController();
    final browserStorage = BrowserStorageRepository(MemoryKvStore());
    final drivers = FakeBrowserDriverFactory();
    late final SocksSyncCoordinator socksSync;
    final browserWs = BrowserWorkspaceController(
      startProxy: () => socksSync.ensureProxy(),
      createDriver: drivers.call,
      storage: browserStorage,
    );
    socksSync = SocksSyncCoordinator(
      roomController: controller,
      browserWorkspace: browserWs,
      socksProxy: proxy,
    );
    final terminalWs = TerminalWorkspaceController(FakeTerminalRepository());
    addTearDown(() {
      socksSync.dispose();
      browserWs.dispose();
      terminalWs.dispose();
    });

    final firstRoomTab = browserWs.newTab(url: 'http://workstation-a.tunn:3000');
    final secondRoomTab = browserWs.newTab(url: 'http://build-node.tunn:8080');
    browserWs.switchTab(firstRoomTab.id);
    expect(browserWs.activeTab?.id, firstRoomTab.id);

    await tester.pumpWidget(
      shell(
        controller,
        browserStorage: browserStorage,
        browserWorkspace: browserWs,
        socksSyncCoordinator: socksSync,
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

    // Room workspace tabs and activeTab are untouched.
    expect(find.byType(BrowserPage), findsOneWidget);
    expect(browserWs.tabCount, 2);
    expect(browserWs.activeTab?.id, firstRoomTab.id);
    expect(browserWs.rootTabState.floatingTabCount, 1);

    // Inside TUI BrowserPage, badge shows ONLY 1 (TUI tab), never the 2 Room tabs!
    final tuiBrowser = tester.widget<BrowserPage>(find.byType(BrowserPage));
    expect(tuiBrowser.workspace.tabCount, 1);
    expect(tabBadge('1'), findsOneWidget);

    // Opening TabSwitcherSheet inside TUI BrowserPage lists ONLY the TUI tab.
    await tester.tap(find.byTooltip('Tabs'));
    await settle(tester);
    expect(find.textContaining('github.com'), findsWidgets);
    expect(find.textContaining('workstation-a'), findsNothing);
    expect(find.textContaining('build-node'), findsNothing);
    // Close sheet.
    await tester.binding.handlePopRoute();
    await settle(tester);

    // target="_blank" from the TUI tab stays inside the TUI tab scope!
    final tuiDriver = drivers.drivers.last;
    tuiDriver.emitOpenNewTab('https://docs.example.com/guide');
    await settle(tester);
    expect(browserWs.tabCount, 2);
    expect(tuiBrowser.workspace.tabCount, 2);
    expect(tabBadge('2'), findsOneWidget);

    // Float the active TUI tab, then leave terminal to check Room/Inbox UI.
    await tester.tap(find.byKey(const ValueKey('browser-float-button')));
    await settle(tester);
    expect(find.byType(TerminalPage), findsOneWidget);
    expect(browserWs.rootTabState.floatingTabsForNode(nodeId), hasLength(1));

    // Return to RoomPage -> AppBar web hub badge still shows 2 (Room tabs only).
    await tester.binding.handlePopRoute();
    await settle(tester);
    final badgeFinder = find.byKey(const ValueKey('room-web-hub-badge'));
    expect(
      find.descendant(of: badgeFinder, matching: find.text('2')),
      findsOneWidget,
    );

    // Open Web Hub -> lists only Room tabs (never the floated TUI tab).
    await openWebHubSheet(tester);
    expect(find.textContaining('workstation-a'), findsWidgets);
    expect(find.textContaining('build-node'), findsWidgets);
    expect(find.textContaining('docs.example.com'), findsNothing);
    expect(find.textContaining('github.com'), findsNothing);

    // Close all tabs in Room Browser -> clears ONLY Room tabs, preserving the floated TUI tab!
    await browserWs.closeAllTabs();
    await settle(tester);
    expect(browserWs.tabCount, 0);
    expect(browserWs.rootTabState.floatingTabsForNode(nodeId), hasLength(1));
    expect(terminalWs.floatingWindows.itemsForNode(nodeId), hasLength(1));
    expect(secondRoomTab.url, 'http://build-node.tunn:8080');
  });

  testWidgets('the room Disconnect menu tears sessions, tabs and proxy down', (
    tester,
  ) async {
    final controller = await readyController();
    final workspace = TerminalWorkspaceController(FakeTerminalRepository.noNetwork());
    addTearDown(workspace.dispose);

    await tester.pumpWidget(shell(controller, workspaceController: workspace));
    await settle(tester);
    await openRoomTab(tester);

    // A live terminal session for the node.
    await tester.tap(find.text('laptop'));
    await settle(tester);
    expect(find.byType(TerminalPage), findsOneWidget);
    expect(workspace.sessions, hasLength(1));

    // Back to the room, then open a Browser tab so the proxy comes up.
    await tester.binding.handlePopRoute();
    await settle(tester);
    await openBrowser(tester);
    expect(backend.starts, hasLength(1));
    expect(proxy.isRunning, isTrue);

    await tester.binding.handlePopRoute();
    await settle(tester);

    // Disconnect from the room menu. Sessions and tabs are open, so it confirms
    // first.
    await tester.tap(
      find.byWidgetPredicate((widget) => widget is PopupMenuButton),
    );
    await settle(tester);
    await tester.tap(find.text('Disconnect'));
    await settle(tester);
    expect(find.text('Disconnect?'), findsOneWidget);

    await tester.tap(find.widgetWithText(FilledButton, 'Disconnect'));
    await settle(tester);

    // Sessions and tabs are gone, the proxy is stopped, and the shell is back
    // on onboarding.
    expect(workspace.sessions, isEmpty);
    expect(backend.stoppedAddrs, ['127.0.0.1:54321']);
    expect(proxy.isRunning, isFalse);
    expect(controller.status, RoomStatus.needsSetup);
    expect(find.text('Pair with your room'), findsOneWidget);
  });

  group('a stalled SSH close', () {
    // A transport whose close() never returns: a half-open socket after the
    // app was backgrounded.
    late Completer<void> stalled;
    late FakeTerminalSession transport;
    late TerminalWorkspaceController workspace;

    setUp(() {
      stalled = Completer<void>();
      transport = FakeTerminalSession(closeGate: stalled.future);
      workspace = TerminalWorkspaceController(
        FakeTerminalRepository.immediate(transport),
      );
    });

    tearDown(() {
      if (!stalled.isCompleted) stalled.complete();
      workspace.dispose();
    });

    Future<void> openTerminalAndReturn(WidgetTester tester) async {
      await openRoomTab(tester);
      await tester.tap(find.text('laptop'));
      await settle(tester);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(workspace.sessions, hasLength(1));
      expect(
        workspace.sessions.single.status,
        TerminalConnectionStatus.connected,
      );
      await tester.binding.handlePopRoute();
      await settle(tester);
    }

    Future<void> chooseMenu(WidgetTester tester, String item) async {
      await tester.tap(
        find.byWidgetPredicate((widget) => widget is PopupMenuButton),
      );
      await settle(tester);
      await tester.tap(find.text(item));
      await tester.pump();
    }

    testWidgets('does not delay Disconnect', (tester) async {
      final controller = await readyController();

      await tester.pumpWidget(
        shell(controller, workspaceController: workspace),
      );
      await settle(tester);
      await openTerminalAndReturn(tester);

      await chooseMenu(tester, 'Disconnect');
      await settle(tester);
      expect(find.text('Disconnect?'), findsOneWidget);
      await tester.tap(find.widgetWithText(FilledButton, 'Disconnect'));
      await settle(tester);

      // Back on onboarding while the session teardown is still in flight.
      expect(stalled.isCompleted, isFalse);
      expect(workspace.sessions, isEmpty);
      expect(controller.status, RoomStatus.needsSetup);
      expect(find.text('Pair with your room'), findsOneWidget);
    });
  });

  group('BrowserPage Home-to-Hub flows', () {
    testWidgets(
      'tapping Home in BrowserPage returns to RoomPage keeping the tab alive',
      (tester) async {
        final controller = await readyController();

        await tester.pumpWidget(shell(controller));
        await settle(tester);
        await openBrowser(tester, address: 'workstation-a.tunn:3000');
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(tabBadge('1'), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('browser-home-button')));
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(RoomPage), findsOneWidget);
        await openWebHubSheet(tester);
        expect(find.text('OPEN TABS'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('browser-hub-sheet-tab:tab-0')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'tapping Home in BrowserPage opened from TerminalPage returns to RoomPage while system back returns to TerminalPage',
      (tester) async {
        final controller = await readyController();

        await tester.pumpWidget(shell(controller));
        await settle(tester);
        await openRoomTab(tester);

        await tester.tap(find.text('laptop'));
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);

        // Open Browser from terminal link; system back returns to TerminalPage.
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('http://workstation-a.tunn:5173');
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);

        await tester.binding.handlePopRoute();
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(TerminalPage), findsOneWidget);

        // Open again and tap Home: returns to AppShell on the Room tab and
        // closes the transient tab so it does not linger in OPEN TABS.
        terminal.deps.onOpenBrowserUrl!('http://build-node.tunn:8080');
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('browser-home-button')));
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.byType(RoomPage), findsOneWidget);
        await openWebHubSheet(tester);
        expect(find.text('OPEN TABS'), findsNothing);
      },
    );

    testWidgets(
      'tapping Tabs -> New tab opens BrowserHubSheet with address focused and opens a 2nd tab on submit',
      (tester) async {
        final controller = await readyController();

        await tester.pumpWidget(shell(controller));
        await settle(tester);
        await openBrowser(tester, address: 'workstation-a.tunn:3000');
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(tabBadge('1'), findsOneWidget);

        await tester.tap(find.byTooltip('Tabs'));
        await settle(tester);
        await tester.tap(find.text('New tab'));
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(BrowserHubSheet), findsOneWidget);
        final inputFinder = find.byKey(
          const ValueKey('browser-hub-sheet-address-input'),
        );
        expect(
          tester.widget<TextField>(inputFinder).focusNode!.hasFocus,
          isTrue,
        );

        // Submitting a URL creates a 2nd tab without overwriting the 1st.
        await tester.enterText(inputFinder, 'build-node.tunn:8080');
        await tester.testTextInput.receiveAction(TextInputAction.go);
        await settle(tester);

        expect(find.byType(BrowserPage), findsOneWidget);
        expect(tabBadge('2'), findsOneWidget);
        final page = tester.widget<BrowserPage>(find.byType(BrowserPage));
        expect(page.workspace.tabs.map((tab) => tab.url), [
          'http://workstation-a.tunn:3000',
          'http://build-node.tunn:8080',
        ]);
      },
    );

    testWidgets(
      'closing the last tab and Close all automatically return to RoomPage',
      (tester) async {
        final controller = await readyController();

        await tester.pumpWidget(shell(controller));
        await settle(tester);
        await openBrowser(tester, address: 'workstation-a.tunn:3000');
        expect(find.byType(BrowserPage), findsOneWidget);

        // Close the single open tab via TabSwitcherSheet -> returns to Room.
        await tester.tap(find.byTooltip('Tabs'));
        await settle(tester);
        await tester.tap(find.byTooltip('Close tab'));
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(RoomPage), findsOneWidget);

        // Open two tabs, then tap Close all -> returns to Room with no tabs.
        await openBrowser(tester, address: 'workstation-a.tunn:3000');
        await tester.tap(find.byTooltip('Tabs'));
        await settle(tester);
        await tester.tap(find.text('New tab'));
        await settle(tester);
        await openBrowser(tester, address: 'build-node.tunn:8080');
        expect(tabBadge('2'), findsOneWidget);

        await tester.tap(find.byTooltip('Tabs'));
        await settle(tester);
        await tester.tap(find.byKey(const ValueKey('close-all-tabs')));
        await settle(tester);
        await tester.tap(find.widgetWithText(FilledButton, 'Close all'));
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(RoomPage), findsOneWidget);
      },
    );

    testWidgets(
      'opening Browser from Inbox Web Hub returns to Inbox on Home, closing last tab, and Tabs -> New tab',
      (tester) async {
        final controller = await readyController();

        await tester.pumpWidget(shell(controller));
        await settle(tester);
        expect(find.byType(InboxPage), findsOneWidget);

        Future<void> openBrowserFromInbox(String address) async {
          await tester.tap(find.byKey(const ValueKey('inbox-appbar-web-hub')));
          await settle(tester);
          await tester.enterText(
            find.byKey(const ValueKey('browser-hub-sheet-address-input')),
            address,
          );
          await tester.testTextInput.receiveAction(TextInputAction.go);
          await settle(tester);
        }

        // 1. Tap Home -> returns to Inbox (does not jump to Room).
        await openBrowserFromInbox('workstation-a.tunn:3000');
        expect(find.byType(BrowserPage), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('browser-home-button')));
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(InboxPage), findsOneWidget);
        expect(find.byKey(const ValueKey('inbox-appbar-web-hub')), findsOneWidget);

        // 2. Tabs -> New tab -> returns to Inbox with BrowserHubSheet focused.
        await tester.tap(find.byKey(const ValueKey('inbox-appbar-web-hub')));
        await settle(tester);
        await tester.tap(find.byKey(const ValueKey('browser-hub-sheet-tab:tab-0')));
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);

        await tester.tap(find.byTooltip('Tabs'));
        await settle(tester);
        await tester.tap(find.text('New tab'));
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(InboxPage), findsOneWidget);
        expect(find.byType(BrowserHubSheet), findsOneWidget);
        final inputFinder = find.byKey(
          const ValueKey('browser-hub-sheet-address-input'),
        );
        expect(
          tester.widget<TextField>(inputFinder).focusNode!.hasFocus,
          isTrue,
        );

        // Dismiss sheet and re-open tab, then close last tab -> returns to Inbox.
        await tester.binding.handlePopRoute();
        await settle(tester);
        await tester.tap(find.byKey(const ValueKey('inbox-appbar-web-hub')));
        await settle(tester);
        await tester.tap(find.byKey(const ValueKey('browser-hub-sheet-tab:tab-0')));
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);

        await tester.tap(find.byTooltip('Tabs'));
        await settle(tester);
        await tester.tap(find.byTooltip('Close tab'));
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(InboxPage), findsOneWidget);
      },
    );

    testWidgets(
      'closing sole transient tab in BrowserPage opened from TerminalPage pops back to TerminalPage',
      (tester) async {
        final controller = await readyController();

        await tester.pumpWidget(shell(controller));
        await settle(tester);
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);

        // Open transient Browser link with 0 persistent tabs.
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('http://laptop.tunn:5173');
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);

        // Close the sole transient tab in Tab Switcher -> pops ONLY BrowserPage.
        await tester.tap(find.byTooltip('Tabs'));
        await settle(tester);
        await tester.tap(find.byTooltip('Close tab'));
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(TerminalPage), findsOneWidget);
      },
    );

    testWidgets(
      'tapping Home in BrowserPage opened from TerminalPage (from Inbox) returns to Inbox without Room redirect',
      (tester) async {
        final inboxClient = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'meng',
            nodes: [
              RoomNode(
                name: 'laptop',
                status: NodeStatus.online,
                hostKey: 'ssh-ed25519 LAPTOP',
                agents: [
                  RoomAgent(
                    tab: 't-done',
                    title: 'Build',
                    status: AgentStatus(state: AgentState.done),
                    since: '2026-12-06T09:00:00Z',
                  ),
                ],
              ),
            ],
          ),
        );
        final controller = await readyRoomController(client: inboxClient);

        await tester.pumpWidget(shell(controller));
        await settle(tester);
        expect(find.byType(InboxPage), findsOneWidget);

        // Open Terminal from the sole Inbox unread item (marks it read -> 0 unread).
        await tester.tap(
          find.byKey(const ValueKey('inbox-item:laptop:t-done')),
        );
        await settle(tester);
        expect(find.byType(TerminalPage), findsOneWidget);

        // Open Browser from Terminal link, then tap Home.
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('http://laptop.tunn:8080');
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('browser-home-button')));
        await settle(tester);

        // Returns to Inbox (not redirected to Room despite 0 unread items) and
        // cleans up the transient tab.
        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.byType(InboxPage), findsOneWidget);
        await tester.tap(find.byKey(const ValueKey('inbox-appbar-web-hub')));
        await settle(tester);
        expect(find.text('OPEN TABS'), findsNothing);
      },
    );

    testWidgets(
      'hoisted browserWorkspace + socksSyncCoordinator restart proxy after unmount/remount (Lock -> Unlock)',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
        });

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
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

        // Remount AppShell with the same hoisted instances,
        // and the engine binding a new loopback port on restart.
        backend.startReply = '{"addr":"127.0.0.1:54322"}';
        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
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
      'unmounting AppShell while BrowserPage is open on a transient terminal link closes the transient tab and restores the previous persistent tab',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
        });

        final firstTab = browserWs.newTab(url: 'http://workstation-a.tunn:3000');
        final secondTab = browserWs.newTab(url: 'http://build-node.tunn:8080');
        browserWs.switchTab(firstTab.id);

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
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
        expect(browserWs.tabCount, 2);
        expect(browserWs.rootTabState.floatingTabCount, 1);

        // Unmount AppShell and BrowserPage while the hoisted browserWs stays alive.
        await tester.pumpWidget(const SizedBox());
        await tester.pump();
        await tester.pump();

        // Unfloated TUI tab is closed and Room tabs remain untouched.
        expect(browserWs.rootTabState.floatingTabCount, 0);
        expect(browserWs.tabCount, 2);
        expect(
          browserWs.tabs.map((tab) => tab.id),
          [firstTab.id, secondTab.id],
        );
        expect(browserWs.activeTab?.id, firstTab.id);

        // Remount AppShell with the same hoisted workspace.
        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
          ),
        );
        await settle(tester);
        expect(browserWs.tabCount, 2);
        expect(browserWs.activeTab?.id, firstTab.id);
      },
    );

    testWidgets(
      'swapping MaterialApp.home away from AppShell while BrowserPage stays pushed keeps the transient tab intact until popped',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final browserWs = BrowserWorkspaceController(
          startProxy: () async =>
              const TunnSocksEndpoint(addr: '127.0.0.1:54321'),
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
                  roomController: controller,
                  terminalRepository: FakeTerminalRepository.noNetwork(),
                  workspaceController: TerminalWorkspaceController(
                    FakeTerminalRepository.noNetwork(),
                  ),
                  themeController: ThemeController(InMemoryThemePreferences()),
                  sftpRepository: NoNetworkSftpRepository(),
                  browserStorage: storage,
                  deps: AppShellDeps(
                    controllers: AppShellControllers(
                      browserWorkspace: browserWs,
                    ),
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

        // Open a transient terminal link with 0 persistent tabs.
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('https://github.com/org/repo/pull/99');
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(browserWs.tabCount, 0);
        expect(browserWs.rootTabState.floatingTabCount, 1);

        // Swap MaterialApp.home away from AppShell while BrowserPage
        // remains pushed on MaterialApp's Navigator.
        swapped.value = true;
        await tester.pump();
        await tester.pump();

        // BrowserPage is still active on Navigator, so its floating tab must
        // not be yanked out from under it.
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(browserWs.rootTabState.floatingTabCount, 1);

        // Once BrowserPage is popped, the unfloated TUI tab is cleaned up even
        // though the original AppShell state was unmounted.
        await tester.binding.handlePopRoute();
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(browserWs.tabCount, 0);
        expect(browserWs.rootTabState.floatingTabCount, 0);
      },
    );

    testWidgets(
      'terminal external link -> float to terminal -> restore -> dismiss lifecycle',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository(),
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        // Pre-open a persistent Browser tab so we verify it is preserved and
        // never evicted.
        final persistentTab = browserWs.newTab(
          url: 'http://laptop.tunn:3000',
        );

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
            workspaceController: terminalWs,
          ),
        );
        await settle(tester);
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);

        final nodeId = terminalWs.activeSession!.host.id;

        // Open an external link from the terminal.
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('https://github.com/org/repo/pull/42');
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(browserWs.tabCount, 1);
        expect(browserWs.rootTabState.floatingTabCount, 1);
        final floatedTab = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;

        // Tap the float button to minimize back into the terminal dock.
        final floatBtn = find.byKey(const ValueKey('browser-float-button'));
        expect(floatBtn, findsOneWidget);
        await tester.tap(floatBtn);
        await settle(tester);

        // Returned to TerminalPage; floating tab is kept alive in isolated store,
        // floating item is registered on the active node, and Room Browser stays
        // untouched on the persistent tab.
        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(browserWs.rootTabState.floatingTabById(floatedTab.id), isNotNull);
        expect(browserWs.tabById(floatedTab.id), isNull);
        expect(browserWs.activeTab?.id, persistentTab.id);

        final floatedItems = terminalWs.floatingWindows.itemsForNode(nodeId);
        expect(floatedItems, hasLength(1));
        expect(floatedItems.single.kind, TerminalFloatingItemKind.browser);
        expect(floatedItems.single.browserTabId, floatedTab.id);
        expect(floatedItems.single.id, TerminalFloatingItem.idForBrowser(floatedTab.id));
        expect(floatedItems.single.previewUrl, 'https://github.com/org/repo/pull/42');

        // Expand the floating dock and tap the card to restore BrowserPage.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(floatedItems.single.id)),
        );
        await settle(tester);

        expect(find.byType(BrowserPage), findsOneWidget);
        expect(browserWs.rootTabState.activeFloatingTabForNode(nodeId)?.id, floatedTab.id);

        // Pop without floating: floated item stays in dock and tab stays alive.
        await tester.binding.handlePopRoute();
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(terminalWs.floatingWindows.itemsForNode(nodeId), hasLength(1));
        expect(browserWs.rootTabState.floatingTabById(floatedTab.id), isNotNull);
        expect(browserWs.activeTab?.id, persistentTab.id);

        // Dismiss the floating card: closes the isolated floating tab, keeps Room tab.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        await tester.tap(
          find.byKey(
            TerminalFloatingDock.cardCloseKeyFor(floatedItems.single.id),
          ),
        );
        await settle(tester);

        expect(terminalWs.floatingWindows.itemsForNode(nodeId), isEmpty);
        expect(browserWs.rootTabState.floatingTabById(floatedTab.id), isNull);
        expect(browserWs.tabById(persistentTab.id), isNotNull);
      },
    );

    testWidgets(
      'closing sole TUI tab pops back to TerminalPage while keeping Room tabs untouched',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository(),
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        final roomTab = browserWs.newTab(url: 'http://laptop.tunn:3000');

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
            workspaceController: terminalWs,
          ),
        );
        await settle(tester);
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);

        final nodeId = terminalWs.activeSession!.host.id;
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('https://example.com');
        await settle(tester);

        final tuiTab = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;
        // Close the sole TUI tab inside TUI BrowserPage -> pops back to TerminalPage!
        await browserWs.rootTabState.closeFloatingTab(tuiTab.id);
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(TerminalPage), findsOneWidget);
        // Room tab is completely unaffected.
        expect(browserWs.tabCount, 1);
        expect(browserWs.tabById(roomTab.id), same(roomTab));
      },
    );

    testWidgets(
      'closing a restored floated tab inside BrowserPage removes its floating item on pop',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository(),
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        // Keep one persistent tab so closing the transient tab doesn't auto-pop
        // to the hub before we pop back.
        browserWs.newTab(url: 'http://laptop.tunn:3000');

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
            workspaceController: terminalWs,
          ),
        );
        await settle(tester);
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);

        final nodeId = terminalWs.activeSession!.host.id;
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('https://example.org/docs');
        await settle(tester);
        final floatingTab = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;

        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);
        final floated = terminalWs.floatingWindows.itemsForNode(nodeId).single;

        // Restore the floated browser item.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(floated.id)),
        );
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);

        // Close that floating tab while inside BrowserPage -> auto-pops back to TerminalPage and clears floating item!
        await browserWs.rootTabState.closeFloatingTab(floatingTab.id);
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(terminalWs.floatingWindows.itemsForNode(nodeId), isEmpty);
        // Room tab remains untouched.
        expect(browserWs.tabCount, 1);
      },
    );

    testWidgets(
      'restoring a floated item whose tab was already closed falls back to previewUrl and migrates its floating item ID',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository(),
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
            workspaceController: terminalWs,
          ),
        );
        await settle(tester);
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);

        final nodeId = terminalWs.activeSession!.host.id;

        // Seed a floated browser item referencing a dead/missing tab id.
        final staleItem = TerminalFloatingItem(
          id: TerminalFloatingItem.idForBrowser('dead-tab-id'),
          nodeId: nodeId,
          path: 'https://docs.example.com/start',
          previewUrl: 'https://docs.example.com/start',
          browserTabId: 'dead-tab-id',
          title: 'docs.example.com',
          subtitle: 'docs.example.com/start',
          kind: TerminalFloatingItemKind.browser,
          floatedAt: DateTime.utc(2026, 12, 24),
        );
        terminalWs.floatingWindows.floatItem(staleItem);
        await settle(tester);

        // Restore from dock -> creates a fresh transient tab for previewUrl.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(staleItem.id)),
        );
        await settle(tester);

        expect(find.byType(BrowserPage), findsOneWidget);
        final replacementTab = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;
        expect(replacementTab.id, isNot('dead-tab-id'));
        expect(replacementTab.url, 'https://docs.example.com/start');
        expect(browserWs.tabCount, 0);

        // Pop back without clicking float -> migrates floating item ID to new tab.
        await tester.binding.handlePopRoute();
        await settle(tester);

        final itemsAfterBack = terminalWs.floatingWindows.itemsForNode(nodeId);
        expect(itemsAfterBack, hasLength(1));
        expect(
          itemsAfterBack.single.id,
          TerminalFloatingItem.idForBrowser(replacementTab.id),
        );
        expect(itemsAfterBack.single.browserTabId, replacementTab.id);
        expect(browserWs.rootTabState.floatingTabById(replacementTab.id), isNotNull);

        // Repeat fallback with a second dead item and pop via Float button.
        final staleItem2 = staleItem.copyWith(
          id: TerminalFloatingItem.idForBrowser('dead-tab-id-2'),
          browserTabId: 'dead-tab-id-2',
          previewUrl: 'https://docs.example.com/second',
          path: 'https://docs.example.com/second',
        );
        terminalWs.floatingWindows.floatItem(staleItem2);
        await settle(tester);

        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(staleItem2.id)),
        );
        await settle(tester);

        final replacementTab2 = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;
        expect(replacementTab2.id, isNot('dead-tab-id-2'));

        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);

        final itemsAfterFloat = terminalWs.floatingWindows.itemsForNode(nodeId);
        expect(itemsAfterFloat.map((e) => e.browserTabId), containsAll([
          replacementTab.id,
          replacementTab2.id,
        ]));
        expect(
          itemsAfterFloat.any((e) => e.id == staleItem2.id),
          isFalse,
        );
      },
    );

    testWidgets(
      'restoring floated TUI tab A and switching to same-node TUI child tab B preserves both A and B while hiding Room tabs',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final drivers = FakeBrowserDriverFactory();
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          createDriver: drivers.call,
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository(),
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        final roomTab = browserWs.newTab(url: 'https://room.example.org/main');

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
            workspaceController: terminalWs,
          ),
        );
        await settle(tester);
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);

        final nodeId = terminalWs.activeSession!.host.id;

        // Open TUI link A and float it.
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('https://example.com/tab-a');
        await settle(tester);
        final tabA = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;
        final driverA = drivers.drivers.last;

        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);
        final itemA = terminalWs.floatingWindows.itemsForNode(nodeId).single;
        expect(itemA.browserTabId, tabA.id);

        // Restore floated item A, spawn a target="_blank" child tab B in TUI scope, and float B.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(itemA.id)),
        );
        await settle(tester);
        expect(browserWs.rootTabState.activeFloatingTabForNode(nodeId)?.id, tabA.id);

        driverA.emitOpenNewTab('https://example.org/tab-b');
        await settle(tester);
        final tabB = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;
        expect(tabB.id, isNot(tabA.id));
        expect(browserWs.tabCount, 1); // Room tab only!
        expect(browserWs.rootTabState.floatingTabsForNode(nodeId), hasLength(2));

        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);

        // Both A and B remain in floatingWindows and in the isolated TUI store,
        // while Room tab stays completely untouched.
        final items = terminalWs.floatingWindows.itemsForNode(nodeId);
        expect(items, hasLength(2));
        expect(
          items.map((item) => item.browserTabId).toSet(),
          {tabA.id, tabB.id},
        );
        expect(browserWs.rootTabState.floatingTabById(tabA.id), isNotNull);
        expect(browserWs.rootTabState.floatingTabById(tabB.id), isNotNull);
        expect(browserWs.tabById(roomTab.id), same(roomTab));
      },
    );

    testWidgets(
      'navigating to a new URL after restoring a floated item updates dock metadata on Back',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository(),
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
            workspaceController: terminalWs,
          ),
        );
        await settle(tester);
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);

        final nodeId = terminalWs.activeSession!.host.id;
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('https://example.com/initial');
        await settle(tester);
        final tab = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;

        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);
        final initialItem =
            terminalWs.floatingWindows.itemsForNode(nodeId).single;
        expect(initialItem.previewUrl, 'https://example.com/initial');

        // Restore, navigate to a new URL, and press Back without floating.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(initialItem.id)),
        );
        await settle(tester);

        await tab.navigate('https://news.ycombinator.com/item?id=123');
        await settle(tester);

        await tester.binding.handlePopRoute();
        await settle(tester);

        final updated = terminalWs.floatingWindows.itemsForNode(nodeId).single;
        expect(updated.id, initialItem.id);
        expect(updated.path, 'https://news.ycombinator.com/item?id=123');
        expect(updated.previewUrl, 'https://news.ycombinator.com/item?id=123');
        expect(updated.title, 'news.ycombinator.com');
        expect(updated.subtitle, 'news.ycombinator.com/item?id=123');
      },
    );

    testWidgets(
      'loopback link defaults Comment mode ON & Rewrite Host ON; non-loopback defaults OFF; Web Hub hides Comment mode',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final drivers = FakeBrowserDriverFactory();
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          socksProxy: proxy,
          createDriver: drivers.call,
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository(),
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
            workspaceController: terminalWs,
          ),
        );
        await settle(tester);

        // 1. Direct Web Hub BrowserPage (outside terminal) hides Comment mode row.
        await openBrowser(tester, address: 'laptop:3000');
        await tester.tap(find.byTooltip('More'));
        await settle(tester);
        expect(
          find.byKey(const ValueKey('page-action-comment-mode')),
          findsNothing,
        );
        // Close sheet & exit back to Room.
        await tester.binding.handlePopRoute();
        await settle(tester);
        await tester.binding.handlePopRoute();
        await settle(tester);

        // 2. Open Terminal and tap loopback link (initialCommentMode: true).
        await tester.tap(find.text('laptop'));
        await settle(tester);
        final nodeId = terminalWs.activeSession!.host.id;
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!(
          'http://laptop.tunn:5173/app',
          initialCommentMode: true,
        );
        await settle(tester);

        expect(find.byType(BrowserPage), findsOneWidget);
        final loopbackBrowser = tester.widget<BrowserPage>(
          find.byType(BrowserPage),
        );
        expect(
          browserWs.rootTabState.activeFloatingTabForNode(nodeId)!.commentModeEnabled,
          isTrue,
        );
        expect(loopbackBrowser.workspace.tabState.activeRewriteHost, isTrue);
        expect(find.byKey(BrowserPage.addCommentButtonKey), findsOneWidget);

        // Toggle Comment mode OFF via ••• sheet.
        await tester.tap(find.byTooltip('More'));
        await settle(tester);
        expect(
          find.byKey(const ValueKey('page-action-comment-mode')),
          findsOneWidget,
        );
        await tester.tap(
          find.byKey(const ValueKey('page-action-comment-mode')),
        );
        await settle(tester);
        expect(
          browserWs.rootTabState.activeFloatingTabForNode(nodeId)!.commentModeEnabled,
          isFalse,
        );
        expect(find.byKey(BrowserPage.addCommentButtonKey), findsNothing);

        // Return to terminal.
        await tester.binding.handlePopRoute();
        await settle(tester);

        // 3. Non-loopback link defaults Comment mode OFF, toggleable ON via •••.
        terminal.deps.onOpenBrowserUrl!(
          'https://example.com/docs',
          initialCommentMode: false,
        );
        await settle(tester);
        expect(
          browserWs.rootTabState.activeFloatingTabForNode(nodeId)!.commentModeEnabled,
          isFalse,
        );
        expect(find.byKey(BrowserPage.addCommentButtonKey), findsNothing);

        await tester.tap(find.byTooltip('More'));
        await settle(tester);
        await tester.tap(
          find.byKey(const ValueKey('page-action-comment-mode')),
        );
        await settle(tester);
        expect(
          browserWs.rootTabState.activeFloatingTabForNode(nodeId)!.commentModeEnabled,
          isTrue,
        );
        expect(find.byKey(BrowserPage.addCommentButtonKey), findsOneWidget);
      },
    );

    testWidgets(
      're-tapping an already-floated link reuses the existing tab, preserves comment state & queue, and navigates only if path changed',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final drivers = FakeBrowserDriverFactory();
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          socksProxy: proxy,
          createDriver: drivers.call,
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository(),
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
            workspaceController: terminalWs,
          ),
        );
        await settle(tester);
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

        final tab = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;
        final driver = drivers.drivers.single;
        driver.navigation.value = navigationState(
          url: 'http://laptop.tunn:5173/dashboard',
          title: 'Dev App',
        );
        await settle(tester);

        // Add a comment, then toggle Comment mode OFF before floating.
        await tester.tap(find.byKey(BrowserPage.addCommentButtonKey));
        await settle(tester);
        await tester.enterText(
          find.byKey(BrowserPage.inlineCommentInputKey),
          'Adjust padding',
        );
        await tester.tap(find.byKey(BrowserPage.inlineCommentSubmitKey));
        await settle(tester);
        expect(tab.commentCount, 1);

        await tester.tap(find.byTooltip('More'));
        await settle(tester);
        await tester.tap(
          find.byKey(const ValueKey('page-action-comment-mode')),
        );
        await settle(tester);
        expect(tab.commentModeEnabled, isFalse);

        // Float to dock -> badge shows "1" and preserves commentModeEnabled=false.
        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);
        final floated = terminalWs.floatingWindows.itemsForNode(nodeId).single;
        expect(floated.browserTabId, tab.id);
        expect(floated.commentCount, 1);
        expect(floated.commentModeEnabled, isFalse);

        // Verify FloatingCommentCountBadge is rendered on the PiP card.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        final badge = find.byKey(
          TerminalFloatingDock.cardCommentBadgeKeyFor(floated.id),
        );
        expect(badge, findsOneWidget);
        expect(find.descendant(of: badge, matching: find.text('1')), findsOneWidget);

        // Re-tap exact same link -> reuses existing tab with ZERO reload and preserves commentModeEnabled=false!
        final loadsBeforeRetap = driver.loads.length;
        terminal.deps.onOpenBrowserUrl!(
          'http://laptop.tunn:5173/dashboard',
          initialCommentMode: true,
        );
        await settle(tester);

        expect(browserWs.tabs, isEmpty);
        expect(browserWs.rootTabState.floatingTabsForNode(nodeId), hasLength(1));
        expect(browserWs.rootTabState.activeFloatingTabForNode(nodeId), same(tab));
        expect(driver.loads.length, loadsBeforeRetap);
        expect(tab.commentModeEnabled, isFalse);
        expect(tab.commentCount, 1);

        // Float again, then re-tap same origin with a DIFFERENT path -> reuses tab AND navigates!
        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);

        terminal.deps.onOpenBrowserUrl!(
          'http://laptop.tunn:5173/settings?tab=2',
          initialCommentMode: true,
        );
        await settle(tester);

        expect(browserWs.tabs, isEmpty);
        expect(browserWs.rootTabState.floatingTabsForNode(nodeId), hasLength(1));
        expect(browserWs.rootTabState.activeFloatingTabForNode(nodeId), same(tab));
        expect(driver.loads.last, 'http://laptop.tunn:5173/settings?tab=2');
        expect(tab.commentCount, 1);
      },
    );

    testWidgets(
      'sending browser comments uploads screenshot via SFTP, formats prompt, clears badge, floats back, and delivers with 120ms Enter',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final drivers = FakeBrowserDriverFactory();
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          socksProxy: proxy,
          createDriver: drivers.call,
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        final sftpSession = FakeSftpSession(home: '/home/dev');
        final sftpRepo = FakeSftpRepository(sftpSession);
        final termSession = FakeTerminalSession();
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(termSession),
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
            workspaceController: terminalWs,
            sftpRepository: sftpRepo,
          ),
        );
        await settle(tester);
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

        final tab = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;
        drivers.drivers.single.navigation.value = navigationState(
          url: 'http://laptop.tunn:5173/dashboard',
          title: 'Dev App',
        );
        // Seed a text comment + a screenshot comment with PNG bytes.
        tab.setComments(<TerminalInlineComment>[
          const TerminalInlineComment(
            id: 'c-1',
            kind: TerminalInlineCommentKind.text,
            targetLabel: 'ACTIVE TUNNELS',
            anchor: '.kpi .label',
            comment: 'Shorten label',
          ),
          TerminalInlineComment(
            id: 'shot-1',
            kind: TerminalInlineCommentKind.screenshot,
            targetLabel: 'Annotated screenshot',
            anchor: '/dashboard',
            comment: 'Header spacing',
            screenshotBytes: Uint8List.fromList(const <int>[
              0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D,
              0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
              0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4, 0x89, 0x00, 0x00, 0x00,
              0x0A, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
              0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00, 0x00, 0x00, 0x00, 0x49,
              0x45, 0x4E, 0x44, 0xAE, 0x42, 0x60, 0x82,
            ]),
          ),
        ]);
        // Re-open BrowserPage or trigger tray directly (tab hydrated on init, so float & restore to exercise hydration + send).
        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);
        final floated = terminalWs.floatingWindows.itemsForNode(nodeId).single;
        expect(floated.commentCount, 2);

        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(floated.id)),
        );
        await settle(tester);

        // Open tray, add summary, tap Send.
        await tester.tap(find.byKey(BrowserPage.commentsTrayTriggerKey));
        await settle(tester);
        await tester.enterText(
          find.byKey(BrowserPage.commentsSummaryFieldKey),
          'Polish mobile header',
        );
        await tester.pump();
        await tester.tap(find.byKey(BrowserPage.sendCommentsButtonKey));
        await settle(tester);
        // Advance past the 120ms delayed Enter flush.
        await tester.pump(const Duration(milliseconds: 160));

        // Returned to TerminalPage with BrowserPage popped and floated card cleared to 0 comments.
        expect(find.byType(BrowserPage), findsNothing);
        expect(tab.commentCount, 0);
        final updatedFloat =
            terminalWs.floatingWindows.itemsForNode(nodeId).single;
        expect(updatedFloat.commentCount, 0);

        // Screenshot uploaded over SFTP and prompt + separate Enter delivered to terminal.
        expect(sftpSession.writtenFiles, isNotEmpty);
        final uploadedPath = sftpSession.writtenFiles.keys.single;
        final sentPayload = termSession.sentStrings.join();
        expect(
          sentPayload,
          contains('Inline UI comments on http://laptop.tunn:5173/dashboard:'),
        );
        expect(
          sentPayload,
          contains('1. [Text] "ACTIVE TUNNELS" (.kpi .label): Shorten label'),
        );
        expect(
          sentPayload,
          contains(
            '2. [Screenshot] Annotated screenshot (/dashboard): Header spacing',
          ),
        );
        expect(sentPayload, contains('  Image: $uploadedPath'));
        expect(sentPayload, contains('Polish mobile header'));
        expect(termSession.sentStrings.last, '\r');
      },
    );

    testWidgets(
      're-tapping a floated same-origin link with a new path detaches stale NativeBrowserController channel and issues loadUrl after re-attach',
      (tester) async {
        final messenger =
            TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;
        String hostChannel(int viewId, String method) =>
            'dev.flutter.pigeon.tunn_app.TunnBrowserHostApi.$method.$viewId';
        String flutterChannel(int viewId, String method) =>
            'dev.flutter.pigeon.tunn_app.TunnBrowserFlutterApi.$method.$viewId';

        final loads101 = <String>[];
        final loads102 = <String>[];
        void registerHost(int viewId, List<String> loadSink) {
          messenger.setMockMessageHandler(hostChannel(viewId, 'loadUrl'), (
            message,
          ) async {
            final decoded =
                TunnBrowserHostApi.pigeonChannelCodec.decodeMessage(message)
                    as List<Object?>?;
            if (decoded != null && decoded.isNotEmpty) {
              loadSink.add(decoded.first! as String);
            }
            return TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(
              <Object?>[null],
            );
          });
          messenger.setMockMessageHandler(
            hostChannel(viewId, 'takeSnapshot'),
            (_) async => TunnBrowserHostApi.pigeonChannelCodec.encodeMessage(
              <Object?>[null],
            ),
          );
        }

        void clearHost(int viewId) {
          messenger.setMockMessageHandler(hostChannel(viewId, 'loadUrl'), null);
          messenger.setMockMessageHandler(
            hostChannel(viewId, 'takeSnapshot'),
            null,
          );
        }

        addTearDown(() {
          clearHost(101);
          clearHost(102);
        });

        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          socksProxy: proxy,
          createDriver: NativeBrowserController.new,
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository(),
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
            workspaceController: terminalWs,
          ),
        );
        await settle(tester);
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

        final tab = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;
        final native = tab.nativeController!;
        registerHost(101, loads101);
        native.attach(101);
        await messenger.handlePlatformMessage(
          flutterChannel(101, 'onNavigationState'),
          TunnBrowserFlutterApi.pigeonChannelCodec.encodeMessage(<Object?>[
            BridgeBrowserNavigationState(
              url: 'http://laptop.tunn:5173/dashboard',
              title: 'Dev Dashboard',
              canGoBack: false,
              canGoForward: false,
              isLoading: false,
              progress: 1.0,
            ),
          ]),
          (_) {},
        );
        await settle(tester);
        expect(native.viewId, 101);

        // Float to terminal -> unmounts BrowserPage and detaches channel 101.
        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);
        expect(native.viewId, isNull);
        final floated = terminalWs.floatingWindows.itemsForNode(nodeId).single;
        expect(floated.title, 'Dev Dashboard');
        expect(floated.previewUrl, 'http://laptop.tunn:5173/dashboard');

        // Tear down channel 101 handlers (matching native deinit/dispose).
        clearHost(101);

        // Re-tap same origin with a DIFFERENT path -> queues navigation until
        // replacement platform view 102 attaches (no PlatformException on 101).
        terminal.deps.onOpenBrowserUrl!(
          'http://laptop.tunn:5173/settings?tab=2',
          initialCommentMode: true,
        );
        await settle(tester);

        expect(loads101, isEmpty);
        expect(browserWs.rootTabState.floatingTabsForNode(nodeId), hasLength(1));
        expect(browserWs.rootTabState.activeFloatingTabForNode(nodeId), same(tab));
        expect(tab.url, 'http://laptop.tunn:5173/settings?tab=2');
        expect(
          native.pendingLoadUrl,
          'http://laptop.tunn:5173/settings?tab=2',
        );

        // Replacement platform view 102 attaches -> flushes loadUrl on channel 102.
        registerHost(102, loads102);
        native.attach(102);
        await tester.pumpAndSettle();

        expect(native.pendingLoadUrl, isNull);
        expect(loads102, ['http://laptop.tunn:5173/settings?tab=2']);
      },
    );

    testWidgets(
      'switching across multiple floated tabs on the same node syncs every floated card and badge in-place on return',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final drivers = FakeBrowserDriverFactory();
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          socksProxy: proxy,
          createDriver: drivers.call,
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository(),
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
            workspaceController: terminalWs,
          ),
        );
        await settle(tester);
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);

        final nodeId = terminalWs.activeSession!.host.id;
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));

        // Float F1 and F2 on the same node -> dock order is [F2, F1].
        terminal.deps.onOpenBrowserUrl!(
          'http://laptop.tunn:5173/first',
          initialCommentMode: true,
        );
        await settle(tester);
        final tabF1 = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;
        drivers.drivers.last.navigation.value = navigationState(
          url: 'http://laptop.tunn:5173/first',
          title: 'First App',
        );
        await settle(tester);
        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);

        terminal.deps.onOpenBrowserUrl!(
          'http://laptop.tunn:5174/second',
          initialCommentMode: true,
        );
        await settle(tester);
        final tabF2 = browserWs.rootTabState.activeFloatingTabForNode(nodeId)!;
        drivers.drivers.last.navigation.value = navigationState(
          url: 'http://laptop.tunn:5174/second',
          title: 'Second App',
        );
        await settle(tester);
        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);

        final initialItems = terminalWs.floatingWindows.itemsForNode(nodeId);
        expect(initialItems.map((e) => e.browserTabId).toList(), [
          tabF2.id,
          tabF1.id,
        ]);

        // Flow 1 (restoringItem == null): tap a new link F3, switch to F1,
        // add a comment + navigate + toggle Comment mode OFF on F1, press Back.
        terminal.deps.onOpenBrowserUrl!(
          'https://example.com/third',
          initialCommentMode: false,
        );
        await settle(tester);
        browserWs.rootTabState.switchFloatingTab(nodeId, tabF1.id);
        await settle(tester);

        await tester.tap(find.byKey(BrowserPage.addCommentButtonKey));
        await settle(tester);
        await tester.enterText(
          find.byKey(BrowserPage.inlineCommentInputKey),
          'Fix F1 header',
        );
        await tester.tap(find.byKey(BrowserPage.inlineCommentSubmitKey));
        await settle(tester);

        await tabF1.navigate('http://laptop.tunn:5173/first-updated');
        drivers.drivers[0].navigation.value = navigationState(
          url: 'http://laptop.tunn:5173/first-updated',
          title: 'First Updated',
        );
        await settle(tester);

        await tester.tap(find.byTooltip('More'));
        await settle(tester);
        await tester.tap(
          find.byKey(const ValueKey('page-action-comment-mode')),
        );
        await settle(tester);

        await tester.binding.handlePopRoute();
        await settle(tester);

        // Unfloated F3 cleaned up; dock order preserved [F2, F1]; F1 synced in-place.
        final afterFlow1 = terminalWs.floatingWindows.itemsForNode(nodeId);
        expect(afterFlow1.map((e) => e.browserTabId).toList(), [
          tabF2.id,
          tabF1.id,
        ]);
        final syncedF1 = afterFlow1[1];
        expect(syncedF1.previewUrl, 'http://laptop.tunn:5173/first-updated');
        expect(syncedF1.title, 'First Updated');
        expect(syncedF1.commentModeEnabled, isFalse);
        expect(syncedF1.commentCount, 1);

        // Open dock -> FloatingCommentCountBadge for F1 renders "1".
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        final badgeF1 = find.byKey(
          TerminalFloatingDock.cardCommentBadgeKeyFor(syncedF1.id),
        );
        expect(badgeF1, findsOneWidget);
        expect(
          find.descendant(of: badgeF1, matching: find.text('1')),
          findsOneWidget,
        );

        // Flow 2: restore F1, switch to F2, queue a comment on F2, press Back.
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(syncedF1.id)),
        );
        await settle(tester);
        browserWs.rootTabState.switchFloatingTab(nodeId, tabF2.id);
        await settle(tester);

        await tester.tap(find.byKey(BrowserPage.addCommentButtonKey));
        await settle(tester);
        await tester.enterText(
          find.byKey(BrowserPage.inlineCommentInputKey),
          'Tighten F2 spacing',
        );
        await tester.tap(find.byKey(BrowserPage.inlineCommentSubmitKey));
        await settle(tester);

        await tester.binding.handlePopRoute();
        await settle(tester);

        // Dock order still [F2, F1] and BOTH F2 and F1 items have commentCount == 1.
        final afterFlow2 = terminalWs.floatingWindows.itemsForNode(nodeId);
        expect(afterFlow2.map((e) => e.browserTabId).toList(), [
          tabF2.id,
          tabF1.id,
        ]);
        expect(afterFlow2[0].commentCount, 1);
        expect(afterFlow2[1].commentCount, 1);

        // Re-open dock (it tucked when restoring F1) -> both badges render "1".
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        final badgeF2 = find.byKey(
          TerminalFloatingDock.cardCommentBadgeKeyFor(afterFlow2[0].id),
        );
        expect(badgeF2, findsOneWidget);
        expect(
          find.descendant(of: badgeF2, matching: find.text('1')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      're-floating a browser window preserves cachedImageBytes when takeSnapshot returns null',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final drivers = FakeBrowserDriverFactory();
        late final SocksSyncCoordinator socksSync;
        final browserWs = BrowserWorkspaceController(
          startProxy: () => socksSync.ensureProxy(),
          socksProxy: proxy,
          createDriver: drivers.call,
          storage: storage,
        );
        socksSync = SocksSyncCoordinator(
          roomController: controller,
          browserWorkspace: browserWs,
          socksProxy: proxy,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository(),
        );
        addTearDown(() {
          socksSync.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        await tester.pumpWidget(
          shell(
            controller,
            browserStorage: storage,
            browserWorkspace: browserWs,
            socksSyncCoordinator: socksSync,
            workspaceController: terminalWs,
          ),
        );
        await settle(tester);
        await openRoomTab(tester);
        await tester.tap(find.text('laptop'));
        await settle(tester);

        final nodeId = terminalWs.activeSession!.host.id;
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!(
          'http://laptop.tunn:5173/preview',
          initialCommentMode: true,
        );
        await settle(tester);

        final savedBytes = Uint8List.fromList(const <int>[1, 2, 3, 4]);
        drivers.drivers.single.snapshotResult = savedBytes;
        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);

        final firstFloat =
            terminalWs.floatingWindows.itemsForNode(nodeId).single;
        expect(firstFloat.cachedImageBytes, savedBytes);

        // Restore and re-float when snapshot capture returns null.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(firstFloat.id)),
        );
        await settle(tester);

        drivers.drivers.single.snapshotResult = null;
        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);

        final secondFloat =
            terminalWs.floatingWindows.itemsForNode(nodeId).single;
        expect(secondFloat.cachedImageBytes, savedBytes);
      },
    );
  });
}
