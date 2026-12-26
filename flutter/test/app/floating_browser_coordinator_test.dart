import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/floating_browser_coordinator.dart';
import 'package:tunn_app/core/domain/browser_view_pool.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../features/browser/browser_test_support.dart';
import '../support/room_doubles.dart';
import '../support/sftp_doubles.dart';
import '../support/terminal_doubles.dart';

void main() {
  group('FloatingBrowserCoordinator', () {
    test(
      'live-projects BrowserTab mutations onto docked TerminalFloatingItem and prunes on tab close',
      () async {
        final drivers = FakeBrowserDriverFactory();
        final released = <String>[];
        final pool = BrowserViewPool(
          releaseView: (id) async => released.add(id),
        );
        final browserWs = BrowserWorkspaceController(
          startProxy: () async =>
              const TunnSocksEndpoint(addr: '127.0.0.1:41000'),
          createDriver: drivers.call,
          browserViews: pool,
        );
        final termSession = FakeTerminalSession();
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(termSession),
        );
        final host = buildHost('node-a').copyWith(name: 'node-a');
        terminalWs.open(host);
        final sftp = FakeSftpRepository(FakeSftpSession(home: '/home/dev'));
        final toasts = <String>[];

        final coordinator = FloatingBrowserCoordinator(
          browserWorkspace: browserWs,
          workspaceController: terminalWs,
          sftpRepository: sftp,
          isMounted: () => true,
          showToast: toasts.add,
          clock: () => DateTime.utc(2026, 12, 26, 12),
        );
        addTearDown(() {
          coordinator.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        final launch = coordinator.prepareOpenTerminalUrl(
          'http://node-a.tunn:5173/home',
          initialCommentMode: true,
        );
        expect(launch, isNotNull);
        expect(launch!.floatNodeId, host.id);
        expect(launch.expandFromFloat, isFalse);

        final scoped = browserWs.scopedForFloatingNode(host.id);
        addTearDown(scoped.dispose);
        expect(scoped.tabState, isA<BrowserTabScope>());
        expect(scoped.tabState, isNot(isA<BrowserTabState>()));
        expect(scoped.tabState.browserViews, same(pool));
        expect(
          scoped.tabState.rewriteHostEnabledForUrl(
            'http://node-a.tunn:5173/home',
          ),
          isTrue,
        );

        final tab = scoped.activeTab!;
        final thumb = Uint8List.fromList(const <int>[9, 8, 7]);
        drivers.drivers.single.snapshotResult = thumb;
        final floated = await coordinator.floatActiveTab(
          nodeId: host.id,
          pageWorkspace: scoped,
          canStillFloat: () => true,
        );
        expect(floated, isTrue);

        final dockedBefore = terminalWs.floatingWindows
            .itemsForNode(host.id)
            .single;
        expect(dockedBefore.browserTabId, tab.id);
        expect(dockedBefore.cachedImageBytes, thumb);
        expect(dockedBefore.commentCount, 0);

        // Mutate BrowserTab directly -> docked item updates live in-place,
        // preserving cachedImageBytes and floatedAt.
        drivers.drivers.single.navigation.value = navigationState(
          url: 'http://node-a.tunn:5173/settings',
          title: 'Settings Page',
        );
        const comment = TerminalInlineComment(
          id: 'c-1',
          kind: TerminalInlineCommentKind.text,
          targetLabel: 'Save',
          anchor: 'button.save',
          comment: 'Make primary',
        );
        tab.setComments(<TerminalInlineComment>[comment]);
        tab.setCommentModeEnabled(false);

        final dockedAfter = terminalWs.floatingWindows
            .itemsForNode(host.id)
            .single;
        expect(dockedAfter.id, dockedBefore.id);
        expect(dockedAfter.previewUrl, 'http://node-a.tunn:5173/settings');
        expect(dockedAfter.title, 'Settings Page');
        expect(dockedAfter.commentModeEnabled, isFalse);
        expect(dockedAfter.comments, [comment]);
        expect(dockedAfter.cachedImageBytes, thumb);
        expect(dockedAfter.floatedAt, dockedBefore.floatedAt);

        // Closing the floating tab prunes the docked item automatically.
        await browserWs.rootTabState.closeFloatingTab(tab.id);
        expect(terminalWs.floatingWindows.itemsForNode(host.id), isEmpty);
      },
    );

    test(
      'evicting a docked browser item closes its floating tab, and restoring a stale item migrates its ID immediately',
      () async {
        final drivers = FakeBrowserDriverFactory();
        final browserWs = BrowserWorkspaceController(
          startProxy: () async =>
              const TunnSocksEndpoint(addr: '127.0.0.1:41000'),
          createDriver: drivers.call,
        );
        final terminalWs = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(FakeTerminalSession()),
        );
        final host = buildHost('node-b').copyWith(name: 'node-b');
        terminalWs.open(host);

        final coordinator = FloatingBrowserCoordinator(
          browserWorkspace: browserWs,
          workspaceController: terminalWs,
          sftpRepository: FakeSftpRepository(FakeSftpSession(home: '/home/dev')),
          isMounted: () => true,
          showToast: (_) {},
        );
        addTearDown(() {
          coordinator.dispose();
          browserWs.dispose();
          terminalWs.dispose();
        });

        // Seed stale item referencing a missing tab.
        final stale = TerminalFloatingItem(
          id: TerminalFloatingItem.idForBrowser('dead-tab'),
          nodeId: host.id,
          path: 'https://example.com/docs',
          previewUrl: 'https://example.com/docs',
          browserTabId: 'dead-tab',
          title: 'example.com',
          subtitle: 'example.com/docs',
          kind: TerminalFloatingItemKind.browser,
          commentModeEnabled: true,
          floatedAt: DateTime.utc(2026, 12, 26),
        );
        terminalWs.floatingWindows.floatItem(stale);

        final restored = coordinator.prepareRestoreFloatedItem(stale);
        expect(restored, isNotNull);
        expect(restored!.expandFromFloat, isTrue);

        final replacementTab = browserWs.rootTabState.activeFloatingTabForNode(
          host.id,
        )!;
        expect(replacementTab.id, isNot('dead-tab'));
        final migrated = terminalWs.floatingWindows
            .itemsForNode(host.id)
            .single;
        expect(migrated.id, TerminalFloatingItem.idForBrowser(replacementTab.id));
        expect(migrated.browserTabId, replacementTab.id);

        // Removing the docked item evicts and closes the live floating tab.
        terminalWs.floatingWindows.removeItem(host.id, migrated.id);
        await pumpEventQueue();
        expect(browserWs.rootTabState.floatingTabById(replacementTab.id), isNull);
      },
    );
  });
}
