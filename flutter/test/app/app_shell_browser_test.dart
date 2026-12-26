import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/app/socks_sync_coordinator.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_hub_sheet.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/inbox_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';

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
    SocksSyncCoordinator? socksSyncCoordinator,
    TerminalWorkspaceController? workspaceController,
  }) => buildAppShell(
    roomController: controller,
    workspaceController: workspaceController,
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
    page.deps.onOpenBrowserUrl!('http://box.tunn:5173');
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
    terminal.deps.onOpenBrowserUrl!('https://github.com/org/repo/pull/42');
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
    terminal.deps.onOpenBrowserUrl!('https://github.com/org/repo/pull/42');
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
        expect(browserWs.tabCount, 3);
        expect(browserWs.activeTab?.transient, isTrue);

        // Unmount AppShell and BrowserPage while the hoisted browserWs stays alive.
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
        expect(browserWs.tabCount, 1);
        expect(browserWs.activeTab?.transient, isTrue);

        // Swap MaterialApp.home away from AppShell while BrowserPage
        // remains pushed on MaterialApp's Navigator.
        swapped.value = true;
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
        expect(browserWs.tabCount, 2);
        final floatedTab = browserWs.activeTab!;
        expect(floatedTab.transient, isTrue);

        // Tap the float button to minimize back into the terminal dock.
        final floatBtn = find.byKey(const ValueKey('browser-float-button'));
        expect(floatBtn, findsOneWidget);
        await tester.tap(floatBtn);
        await settle(tester);

        // Returned to TerminalPage; transient tab is kept alive, floating item
        // is registered on the active node, and previous persistent tab is
        // restored as active so regular Browser stays on the persistent tab.
        expect(find.byType(BrowserPage), findsNothing);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(browserWs.tabById(floatedTab.id), isNotNull);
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
        expect(browserWs.activeTab?.id, floatedTab.id);

        // Pop without floating: floated item stays in dock and tab stays alive.
        await tester.binding.handlePopRoute();
        await settle(tester);
        expect(find.byType(BrowserPage), findsNothing);
        expect(terminalWs.floatingWindows.itemsForNode(nodeId), hasLength(1));
        expect(browserWs.tabById(floatedTab.id), isNotNull);
        expect(browserWs.activeTab?.id, persistentTab.id);

        // Dismiss the floating card: closes the transient tab, keeps persistent.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        await tester.tap(
          find.byKey(
            TerminalFloatingDock.cardCloseKeyFor(floatedItems.single.id),
          ),
        );
        await settle(tester);

        expect(terminalWs.floatingWindows.itemsForNode(nodeId), isEmpty);
        expect(browserWs.tabById(floatedTab.id), isNull);
        expect(browserWs.tabById(persistentTab.id), isNotNull);
      },
    );

    testWidgets(
      'evicting a floated persistent browser tab never closes the persistent tab',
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

        // Open a transient link, then switch to the persistent tab and float it.
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('https://example.com');
        await settle(tester);
        browserWs.switchTab(persistentTab.id);
        await settle(tester);

        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);

        final floated = terminalWs.floatingWindows.itemsForNode(nodeId).single;
        expect(floated.browserTabId, persistentTab.id);

        // Dismiss the floating item -> persistent tab must remain open.
        terminalWs.floatingWindows.removeItem(nodeId, floated.id);
        await settle(tester);

        expect(browserWs.tabById(persistentTab.id), isNotNull);
        expect(browserWs.tabCount, 1);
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
        final transientTab = browserWs.activeTab!;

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

        // Close that transient tab while inside BrowserPage, then pop back.
        await browserWs.closeTab(transientTab.id);
        await settle(tester);
        await tester.binding.handlePopRoute();
        await settle(tester);

        expect(find.byType(BrowserPage), findsNothing);
        expect(terminalWs.floatingWindows.itemsForNode(nodeId), isEmpty);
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
        final replacementTab = browserWs.activeTab!;
        expect(replacementTab.id, isNot('dead-tab-id'));
        expect(replacementTab.transient, isTrue);
        expect(replacementTab.url, 'https://docs.example.com/start');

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
        expect(browserWs.tabById(replacementTab.id), isNotNull);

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

        final replacementTab2 = browserWs.activeTab!;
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
      'restoring floated item A, switching to tab B, and floating B preserves both A and B',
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

        final tabB = browserWs.newTab(url: 'https://example.org/tab-b');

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

        // Open transient link A and float it.
        final terminal = tester.widget<TerminalPage>(find.byType(TerminalPage));
        terminal.deps.onOpenBrowserUrl!('https://example.com/tab-a');
        await settle(tester);
        final tabA = browserWs.activeTab!;
        expect(tabA.transient, isTrue);

        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);
        final itemA = terminalWs.floatingWindows.itemsForNode(nodeId).single;
        expect(itemA.browserTabId, tabA.id);

        // Restore floated item A, switch to tab B, and float tab B.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await settle(tester);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(itemA.id)),
        );
        await settle(tester);
        expect(browserWs.activeTab?.id, tabA.id);

        browserWs.switchTab(tabB.id);
        await settle(tester);

        await tester.tap(find.byKey(const ValueKey('browser-float-button')));
        await settle(tester);

        // Both A and B must remain in floatingWindows, and A's transient tab
        // must still be alive in browserWs.
        final items = terminalWs.floatingWindows.itemsForNode(nodeId);
        expect(items, hasLength(2));
        expect(
          items.map((item) => item.browserTabId).toSet(),
          {tabA.id, tabB.id},
        );
        expect(browserWs.tabById(tabA.id), isNotNull);
        expect(browserWs.tabById(tabB.id), isNotNull);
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
        final tab = browserWs.activeTab!;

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
  });
}
