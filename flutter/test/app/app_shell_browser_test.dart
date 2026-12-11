import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/app/socks_sync_coordinator.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_hub_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/test_doubles.dart';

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
            online: true,
            hostKey: 'ssh-ed25519 LAPTOP',
          ),
        ],
      ),
    );
  });

  Future<RoomController> readyController() async {
    final controller = RoomController(
      InMemoryRoomRepository(paired: true),
      client,
    );
    await controller.init();
    return controller;
  }

  Widget shell(
    RoomController controller, {
    BrowserStorageRepository? browserStorage,
    BrowserWorkspaceController? browserWorkspace,
    SocksSyncCoordinator? socksSyncCoordinator,
    TerminalWorkspaceController? workspaceController,
    AppLockController? lockController,
  }) {
    return MaterialApp(
      home: AppShell(
        roomController: controller,
        terminalRepository: NoNetworkTerminalRepository(),
        workspaceController:
            workspaceController ??
            TerminalWorkspaceController(NoNetworkTerminalRepository()),
        themeController: ThemeController(InMemoryThemePreferences()),
        lockController:
            lockController ?? AppLockController(AlwaysAuthenticates()),
        sftpRepository: NoNetworkSftpRepository(),
        browserStorage:
            browserStorage ?? BrowserStorageRepository(MemoryKvStore()),
        controllers: AppShellControllers(
          browserWorkspace: browserWorkspace,
          socksSyncCoordinator: socksSyncCoordinator,
        ),
        socksProxy: proxy,
      ),
    );
  }

  Future<void> settle(WidgetTester tester) async {
    // The room header's NAT probe is a real isolate in this harness (AppShell
    // does not inject a probe), so its spinner never settles; drive a bounded
    // number of frames instead of pumpAndSettle.
    for (var i = 0; i < 25; i++) {
      await tester.pump(const Duration(milliseconds: 20));
    }
  }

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
        RoomNode(name: 'laptop', online: true, hostKey: 'ssh-ed25519 LAPTOP'),
        RoomNode(name: 'gpu', online: true, hostKey: 'ssh-ed25519 GPU'),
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
      'opening a link from the terminal opens a transient tab that closes on return',
      (tester) async {
    final controller = await readyController();

    await tester.pumpWidget(shell(controller));
    await settle(tester);
    await openRoomTab(tester);

    // Open the node's terminal from the room.
    await tester.tap(find.text('laptop'));
    await settle(tester);
    expect(find.byType(TerminalPage), findsOneWidget);

    // A link tap in the terminal hands the URL to the shell.
    final page = tester.widget<TerminalPage>(find.byType(TerminalPage));
    page.onOpenBrowserUrl!('http://box.tunn:5173');
    await settle(tester);

    expect(find.byType(BrowserPage), findsOneWidget);
    final browser = tester.widget<BrowserPage>(find.byType(BrowserPage));
    final browserWorkspace = browser.workspace;
    expect(browserWorkspace.activeTab?.url, 'http://box.tunn:5173');
    expect(browserWorkspace.activeTab?.transient, isTrue);
    expect(browserWorkspace.tabCount, 1);
    // The Browser's SOCKS5 proxy comes up for the room.
    expect(backend.starts, hasLength(1));

    // Popping back to TerminalPage closes the transient tab.
    await tester.binding.handlePopRoute();
    await settle(tester);
    expect(find.byType(BrowserPage), findsNothing);
    expect(find.byType(TerminalPage), findsOneWidget);
    expect(browserWorkspace.tabCount, 0);
    expect(browserWorkspace.activeTab, isNull);

    // Returning to RoomPage and opening the Web Hub confirms no OPEN TABS.
    await tester.binding.handlePopRoute();
    await settle(tester);
    await openWebHubSheet(tester);
    expect(find.text('OPEN TABS'), findsNothing);
  });

  testWidgets(
      'opening a terminal link with existing persistent tabs restores the previous active tab on return',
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

    final firstTab = browserWs.newTab(url: 'http://workstation-a.tunn:3000');
    final secondTab = browserWs.newTab(url: 'http://build-node.tunn:8080');
    browserWs.switchTab(firstTab.id);
    expect(browserWs.activeTab?.id, firstTab.id);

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
    await tester.tap(find.text('laptop'));
    await settle(tester);

    final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
    terminal.onOpenBrowserUrl!('https://github.com/org/repo/pull/42');
    await settle(tester);

    expect(find.byType(BrowserPage), findsOneWidget);
    expect(browserWs.tabCount, 3);
    expect(browserWs.activeTab?.transient, isTrue);
    expect(browserWs.activeTab?.url, 'https://github.com/org/repo/pull/42');

    // System back closes the transient tab and restores firstTab.
    await tester.binding.handlePopRoute();
    await settle(tester);
    expect(find.byType(TerminalPage), findsOneWidget);
    expect(browserWs.tabCount, 2);
    expect(browserWs.tabs.map((tab) => tab.id), [firstTab.id, secondTab.id]);
    expect(browserWs.activeTab?.id, firstTab.id);
  });

  testWidgets(
      'switching to another persistent tab inside BrowserPage keeps it active after closing transient tab on return',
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

    final firstTab = browserWs.newTab(url: 'http://workstation-a.tunn:3000');
    final secondTab = browserWs.newTab(url: 'http://build-node.tunn:8080');
    browserWs.switchTab(firstTab.id);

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
    await tester.tap(find.text('laptop'));
    await settle(tester);

    final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
    terminal.onOpenBrowserUrl!('https://github.com/org/repo/pull/42');
    await settle(tester);
    expect(find.byType(BrowserPage), findsOneWidget);
    expect(browserWs.activeTab?.transient, isTrue);

    // User switches to secondTab while in BrowserPage.
    browserWs.switchTab(secondTab.id);
    await settle(tester);
    expect(browserWs.activeTab?.id, secondTab.id);

    // Returning closes the transient tab and keeps secondTab active.
    await tester.binding.handlePopRoute();
    await settle(tester);
    expect(find.byType(TerminalPage), findsOneWidget);
    expect(browserWs.tabCount, 2);
    expect(browserWs.tabs.map((tab) => tab.id), [firstTab.id, secondTab.id]);
    expect(browserWs.activeTab?.id, secondTab.id);
  });

  testWidgets('the room Disconnect menu tears sessions, tabs and proxy down', (
    tester,
  ) async {
    final controller = await readyController();
    final workspace = TerminalWorkspaceController(NoNetworkTerminalRepository());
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
    late TrackableTerminalSession transport;
    late TerminalWorkspaceController workspace;

    setUp(() {
      stalled = Completer<void>();
      transport = TrackableTerminalSession(closeGate: stalled.future);
      workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(transport),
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

    testWidgets('does not delay Lock', (tester) async {
      final controller = await readyController();
      final lock = AppLockController(AlwaysAuthenticates());
      await lock.unlock();
      expect(lock.status, AppLockStatus.unlocked);

      await tester.pumpWidget(
        shell(controller, workspaceController: workspace, lockController: lock),
      );
      await settle(tester);
      await openTerminalAndReturn(tester);
      final session = workspace.sessions.single;

      await chooseMenu(tester, 'Lock');

      // Locked on the very frame of the tap, while the session's teardown is
      // still in flight (its transport close never returns here). Awaiting
      // the teardown first would leave the app unlocked indefinitely.
      expect(lock.status, AppLockStatus.locked);
      expect(workspace.sessions, isEmpty);
      expect(session.status, TerminalConnectionStatus.disconnected);
      expect(stalled.isCompleted, isFalse);
    });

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
        terminal.onOpenBrowserUrl!('http://workstation-a.tunn:5173');
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);

        await tester.binding.handlePopRoute();
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(TerminalPage), findsOneWidget);

        // Open again and tap Home: returns to AppShell on the Room tab and
        // closes the transient tab so it does not linger in OPEN TABS.
        terminal.onOpenBrowserUrl!('http://build-node.tunn:8080');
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

        // Close the single open tab via TabSwitcherSheet -> returns to Room with Undo.
        await tester.tap(find.byTooltip('Tabs'));
        await settle(tester);
        await tester.tap(find.byTooltip('Close tab'));
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(RoomPage), findsOneWidget);
        expect(find.text('Undo'), findsOneWidget);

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

        // Simulate Lock replacing AppShell with LockPage (unmounts AppShell).
        await tester.pumpWidget(const SizedBox());
        await tester.pump();
        expect(proxy.isRunning, isFalse);
        expect(browserWs.endpoint, isNull);

        // Simulate Unlock remounting AppShell with the same hoisted instances,
        // and the engine binding a new loopback port on restart.
        backend.startReply =
            '{"addr":"127.0.0.1:54322","user":"u2","pass":"p2"}';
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
      'unmounting AppShell while BrowserPage is open on a transient terminal link closes the transient tab and restores the previous persistent tab (Lock -> Unlock)',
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
        terminal.onOpenBrowserUrl!('https://github.com/org/repo/pull/42');
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(browserWs.tabCount, 3);
        expect(browserWs.activeTab?.transient, isTrue);

        // Simulate Lock replacing AppShell with LockPage (unmounts AppShell
        // and BrowserPage while the hoisted browserWs stays alive).
        await tester.pumpWidget(const SizedBox());
        await tester.pump();
        await tester.pump();

        // Transient tab is closed and the previous persistent tab is restored.
        expect(browserWs.tabCount, 2);
        expect(
          browserWs.tabs.map((tab) => tab.id),
          [firstTab.id, secondTab.id],
        );
        expect(browserWs.activeTab?.id, firstTab.id);

        // Simulate Unlock remounting AppShell with the same hoisted workspace.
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
      'swapping MaterialApp.home from AppShell to LockPage while BrowserPage stays pushed keeps the transient tab intact until popped',
      (tester) async {
        final controller = await readyController();
        final storage = BrowserStorageRepository(MemoryKvStore());
        final browserWs = BrowserWorkspaceController(
          startProxy: () async => const TunnSocksEndpoint(
            addr: '127.0.0.1:54321',
            user: 'u',
            password: 'p',
          ),
          storage: storage,
        );
        final locked = ValueNotifier<bool>(false);
        addTearDown(() {
          locked.dispose();
          browserWs.dispose();
        });

        await tester.pumpWidget(
          MaterialApp(
            home: ValueListenableBuilder<bool>(
              valueListenable: locked,
              builder: (context, isLocked, _) {
                if (isLocked) {
                  return const Scaffold(body: Text('Locked'));
                }
                return AppShell(
                  roomController: controller,
                  terminalRepository: NoNetworkTerminalRepository(),
                  workspaceController: TerminalWorkspaceController(
                    NoNetworkTerminalRepository(),
                  ),
                  themeController: ThemeController(InMemoryThemePreferences()),
                  lockController: AppLockController(AlwaysAuthenticates()),
                  sftpRepository: NoNetworkSftpRepository(),
                  browserStorage: storage,
                  controllers: AppShellControllers(
                    browserWorkspace: browserWs,
                  ),
                  socksProxy: proxy,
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
        terminal.onOpenBrowserUrl!('https://github.com/org/repo/pull/99');
        await settle(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(browserWs.tabCount, 1);
        expect(browserWs.activeTab?.transient, isTrue);

        // Swap MaterialApp.home from AppShell to Locked while BrowserPage
        // remains pushed on MaterialApp's Navigator (matching TunnApp).
        locked.value = true;
        await tester.pump();
        await tester.pump();

        // BrowserPage is still active on Navigator, so its transient tab must
        // not be yanked out from under it.
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(browserWs.tabCount, 1);
        expect(browserWs.activeTab?.transient, isTrue);

        // Once BrowserPage is popped, the transient tab is cleaned up even
        // though the original AppShell state was unmounted.
        await tester.binding.handlePopRoute();
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(browserWs.tabCount, 0);
        expect(browserWs.tabs, isEmpty);
      },
    );
  });
}
