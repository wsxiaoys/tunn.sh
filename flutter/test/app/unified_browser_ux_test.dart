import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/dev_preview_host.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_hub_sheet.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/inbox_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_dev_preview_overlay.dart';

import '../support/room_doubles.dart';

void main() {
  const palette = AppPalette.catppuccin;

  Future<RoomController> readyRoom(List<RoomNode> nodes) async {
    final controller = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: RoomInfo(room: 'dev-room', self: 'dev', nodes: nodes),
      ),
    );
    await controller.init();
    return controller;
  }

  testWidgets(
    'RoomPage keeps body pure (no Web Apps section) with AppBar web hub badge and online node web shortcut',
    (tester) async {
      final controller = await readyRoom(const [
        RoomNode(name: 'workstation-a', platform: 'linux', status: NodeStatus.online),
        RoomNode(name: 'studio-b', platform: 'darwin', status: NodeStatus.offline),
      ]);
      addTearDown(controller.dispose);

      var hubOpens = 0;
      RoomNode? webNode;

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
          home: RoomPage(
            controller: controller,
            hasOpenWork: () => false,
            palette: palette,
            onOpenTerminal: (_, {initialTabId}) {},
            onOpenAppearance: () {},
            onOpenRoomInfo: () {},
            onDisconnect: () {},
            activeWebTabCount: 2,
            onOpenWebHub: () => hubOpens++,
            onOpenNodeWeb: (node) => webNode = node,
          ),
        ),
      );
      await tester.pumpAndSettle();

      // AppBar 🌐 button with neutral-styled badge count 2 (not error red).
      final hubButton = find.byKey(const ValueKey('room-appbar-web-hub'));
      expect(hubButton, findsOneWidget);
      final badgeFinder = find.byKey(const ValueKey('room-web-hub-badge'));
      expect(
        find.descendant(of: badgeFinder, matching: find.text('2')),
        findsOneWidget,
      );
      final badgeWidget = tester.widget<Badge>(badgeFinder);
      final scheme = Theme.of(tester.element(badgeFinder)).colorScheme;
      expect(badgeWidget.backgroundColor, scheme.surfaceContainerHighest);
      expect(badgeWidget.textColor, scheme.onSurface);
      expect(badgeWidget.backgroundColor, isNot(scheme.error));
      await tester.tap(hubButton);
      expect(hubOpens, 1);

      // Room body stays pure (no Web Apps section).
      expect(find.text('WEB APPS'), findsNothing);

      // Online node exposes trailing 🌐 button; offline node does not.
      final onlineWebBtn = find.byKey(
        const ValueKey('room-node-web:workstation-a'),
      );
      expect(onlineWebBtn, findsOneWidget);
      expect(
        find.byKey(const ValueKey('room-node-web:studio-b')),
        findsNothing,
      );
      await tester.tap(onlineWebBtn);
      expect(webNode?.name, 'workstation-a');
    },
  );

  testWidgets('InboxPage exposes AppBar web hub button with active tab badge', (
    tester,
  ) async {
    final controller = await readyRoom(const [
      RoomNode(name: 'workstation-a', platform: 'linux', status: NodeStatus.online),
    ]);
    addTearDown(controller.dispose);

    var hubOpens = 0;

    await tester.pumpWidget(
      MaterialApp(
        theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
        home: InboxPage(
          controller: controller,
          hasOpenWork: () => false,
          palette: palette,
          entries: const <InboxEntry>[],
          actions: InboxPageActions(
            onMarkRead: (_) {},
            onMarkUnread: (_) {},
            onMarkAllRead: () {},
            onOpenItem: (_) {},
            onOpenRoomTab: () {},
            onOpenAppearance: () {},
            onDisconnect: () {},
            activeWebTabCount: 1,
            onOpenWebHub: () => hubOpens++,
          ),
        ),
      ),
    );
    await tester.pumpAndSettle();

    final inboxHubBtn = find.byKey(const ValueKey('inbox-appbar-web-hub'));
    expect(inboxHubBtn, findsOneWidget);
    expect(
      find.descendant(
        of: find.byKey(const ValueKey('inbox-web-hub-badge')),
        matching: find.text('1'),
      ),
      findsOneWidget,
    );
    await tester.tap(inboxHubBtn);
    expect(hubOpens, 1);
  });

  testWidgets(
    'BrowserHubSheet labels Bookmarks with compact host subtitles and focuses existing tab instead of duplicating',
    (tester) async {
      final storage = BrowserStorageRepository(MemoryKvStore());
      await storage.saveBookmarks([
        BrowserBookmark(
          url: 'http://workstation-a.tunn:3773',
          title: 't3code',
          createdAt: DateTime.utc(2026, 12, 10),
          standalone: true,
        ),
      ]);
      await storage.saveRecents([
        'http://workstation-a.tunn:5173/dashboard',
      ]);
      final workspace = BrowserWorkspaceController(
        startProxy: () async => const TunnSocksEndpoint(
          addr: '127.0.0.1:43210',
          user: 'u',
          password: 'p',
        ),
        storage: storage,
      );
      addTearDown(workspace.dispose);
      await workspace.loadPersisted();
      final existingTab = workspace.newTab(
        url: 'http://workstation-a.tunn:3773',
      );
      expect(existingTab.standalone, isFalse);
      workspace.newTab(url: 'http://studio-b.tunn:3000');
      expect(workspace.tabCount, 2);
      expect(workspace.activeTab?.id, isNot(existingTab.id));

      var browserOpened = 0;

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
          home: Scaffold(
            body: BrowserHubSheet(
              workspace: workspace,
              onOpenBrowser: () => browserOpened++,
            ),
          ),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.text('Web & Browser'), findsNothing);
      expect(
        find.byKey(const ValueKey('browser-hub-sheet-address-input')),
        findsOneWidget,
      );
      expect(find.text('Enter URL or node:port'), findsOneWidget);
      expect(find.text('BOOKMARKS'), findsOneWidget);
      expect(find.text('PINNED WEB APPS'), findsNothing);
      expect(find.text('workstation-a:3773'), findsWidgets);
      // RECENT rows also format .tunn URLs consistently as <node>:<port>.
      expect(find.text('workstation-a:5173/dashboard'), findsOneWidget);

      await tester.tap(find.text('t3code'));
      await tester.pumpAndSettle();

      // Reused existing tab instead of creating a 3rd duplicate tab, and synced
      // the bookmark's standalone (fullscreen) flag onto the reused tab.
      expect(workspace.tabCount, 2);
      expect(workspace.activeTab?.id, existingTab.id);
      expect(existingTab.standalone, isTrue);
      expect(browserOpened, 1);
    },
  );

  testWidgets(
    'BrowserPage stays a pure room browser without Inspect/Agent chrome even on online .tunn URLs',
    (tester) async {
      final room = await readyRoom(const [
        RoomNode(name: 'workstation-a', platform: 'linux', status: NodeStatus.online),
      ]);
      addTearDown(room.dispose);

      final workspace = BrowserWorkspaceController(
        startProxy: () async => const TunnSocksEndpoint(
          addr: '127.0.0.1:43210',
          user: 'u',
          password: 'p',
        ),
        storage: BrowserStorageRepository(MemoryKvStore()),
      );
      addTearDown(workspace.dispose);
      await workspace.ensureProxy();
      workspace.updateNodes(room.room!.nodes);
      workspace.newTab(url: 'http://workstation-a.tunn:3773');

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
          home: BrowserPage(
            workspace: workspace,
            roomController: room,
            palette: palette,
          ),
        ),
      );
      await tester.pumpAndSettle();

      // Pure browser toolbar: no Inspect/Agent icon.
      expect(find.byIcon(Icons.ads_click_rounded), findsNothing);
      expect(find.byKey(const ValueKey('browser-home-button')), findsOneWidget);

      // More (⋮) sheet has no Inspect/Agent action.
      await tester.tap(find.byTooltip('More'));
      await tester.pumpAndSettle();
      expect(find.byIcon(Icons.ads_click_rounded), findsNothing);
      expect(find.textContaining('Inspect / Send'), findsNothing);
    },
  );

  testWidgets(
    'TerminalDevPreviewPage shows compact host:port pill, omits Full Browser button, and updates Bookmark star reactively',
    (tester) async {
      final sessionNotifier = ValueNotifier<TerminalDevPreviewSession>(
        const TerminalDevPreviewSession(
          nodeName: 'workstation-a',
          port: 5173,
          hmrConnected: true,
        ),
      );
      addTearDown(sessionNotifier.dispose);

      final bookmarkedUrls = ValueNotifier<Set<String>>(<String>{});
      addTearDown(bookmarkedUrls.dispose);

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(brightness: Brightness.dark, palette: palette),
          home: TerminalDevPreviewPage(
            sessionListenable: sessionNotifier,
            palette: palette,
            brightness: Brightness.dark,
            devPreviewHost: DevPreviewHost.callbacks(
              previewBookmarkListenable: bookmarkedUrls,
              isPreviewBookmarked: (url) => bookmarkedUrls.value.contains(url),
              onBookmarkPreview: (url, {title}) {
                final next = Set<String>.of(bookmarkedUrls.value);
                if (!next.add(url)) {
                  next.remove(url);
                }
                bookmarkedUrls.value = next;
              },
            ),
          ),
        ),
      );
      await tester.pumpAndSettle();

      // Compact <node>:<port> pill and no Full Browser jump icon.
      expect(
        find.descendant(
          of: find.byKey(TerminalDevPreviewOverlay.pillKey),
          matching: find.text('workstation-a:5173'),
        ),
        findsOneWidget,
      );
      expect(find.byIcon(Icons.open_in_new_rounded), findsNothing);

      final starBtn = find.byKey(TerminalDevPreviewOverlay.bookmarkButtonKey);
      expect(starBtn, findsOneWidget);
      expect(find.byIcon(Icons.star_outline_rounded), findsOneWidget);
      expect(find.byTooltip('Bookmark'), findsOneWidget);

      // Tap to bookmark -> icon and tooltip update reactively while open.
      await tester.tap(starBtn);
      await tester.pumpAndSettle();
      expect(find.byIcon(Icons.star_rounded), findsOneWidget);
      expect(find.byTooltip('Bookmarked'), findsOneWidget);

      // Tap again to remove bookmark -> reverts reactively.
      await tester.tap(starBtn);
      await tester.pumpAndSettle();
      expect(find.byIcon(Icons.star_outline_rounded), findsOneWidget);
      expect(find.byTooltip('Bookmark'), findsOneWidget);
    },
  );
}
