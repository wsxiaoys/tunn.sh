import 'dart:async';
import 'dart:typed_data';

import 'package:fake_async/fake_async.dart';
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
  ({
    FakeBrowserDriverFactory drivers,
    BrowserViewPool pool,
    List<String> released,
    BrowserWorkspaceController browserWs,
    FakeTerminalSession termSession,
    TerminalWorkspaceController terminalWs,
    FakeSftpSession sftpSession,
    List<String> toasts,
    FloatingBrowserCoordinator coordinator,
    String nodeId,
  })
  buildCoordinatorHarness({String nodeName = 'node-a'}) {
    final drivers = FakeBrowserDriverFactory();
    final released = <String>[];
    final pool = BrowserViewPool(
      releaseView: (id) async => released.add(id),
    );
    final browserWs = BrowserWorkspaceController(
      startProxy: () async => const TunnSocksEndpoint(addr: '127.0.0.1:41000'),
      createDriver: drivers.call,
      browserViews: pool,
    );
    final termSession = FakeTerminalSession();
    final terminalWs = TerminalWorkspaceController(
      FakeTerminalRepository.immediate(termSession),
    );
    final host = buildHost(nodeName).copyWith(name: nodeName);
    terminalWs.open(host);
    final sftpSession = FakeSftpSession(home: '/home/dev');
    final toasts = <String>[];

    final coordinator = FloatingBrowserCoordinator(
      browserWorkspace: browserWs,
      workspaceController: terminalWs,
      sftpRepository: FakeSftpRepository(sftpSession),
      isMounted: () => true,
      showToast: toasts.add,
      clock: () => DateTime.utc(2026, 12, 26, 12),
    );
    addTearDown(() {
      coordinator.dispose();
      browserWs.dispose();
      terminalWs.dispose();
      drivers.disposeAll();
    });
    return (
      drivers: drivers,
      pool: pool,
      released: released,
      browserWs: browserWs,
      termSession: termSession,
      terminalWs: terminalWs,
      sftpSession: sftpSession,
      toasts: toasts,
      coordinator: coordinator,
      nodeId: host.id,
    );
  }

  group('FloatingBrowserCoordinator', () {
    test(
      'live-projects BrowserTab mutations onto docked TerminalFloatingItem and prunes on tab close',
      () async {
        final h = buildCoordinatorHarness();

        final launch = h.coordinator.prepareOpenTerminalUrl(
          'http://node-a.tunn:5173/home',
          initialCommentMode: true,
        );
        expect(launch, isNotNull);
        expect(launch!.floatNodeId, h.nodeId);
        expect(launch.expandFromFloat, isFalse);

        final scoped = h.browserWs.scopedForFloatingNode(h.nodeId);
        addTearDown(scoped.dispose);
        expect(scoped.tabState, isA<BrowserTabScope>());
        expect(scoped.tabState, isNot(isA<BrowserTabState>()));
        expect(scoped.tabState.browserViews, same(h.pool));
        expect(
          scoped.tabState.rewriteHostEnabledForUrl(
            'http://node-a.tunn:5173/home',
          ),
          isTrue,
        );

        final tab = scoped.activeTab!;
        final thumb = Uint8List.fromList(const <int>[9, 8, 7]);
        h.drivers.drivers.single.snapshotResult = thumb;
        final floated = await h.coordinator.floatActiveTab(
          nodeId: h.nodeId,
          pageWorkspace: scoped,
          canStillFloat: () => true,
        );
        expect(floated, isTrue);

        final dockedBefore = h.terminalWs.floatingWindows
            .itemsForNode(h.nodeId)
            .single;
        expect(dockedBefore.browserTabId, tab.id);
        expect(dockedBefore.cachedImageBytes, thumb);
        expect(dockedBefore.commentCount, 0);

        // Mutate BrowserTab directly -> docked item updates live in-place,
        // preserving cachedImageBytes and floatedAt.
        h.drivers.drivers.single.navigation.value = navigationState(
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

        final dockedAfter = h.terminalWs.floatingWindows
            .itemsForNode(h.nodeId)
            .single;
        expect(dockedAfter.id, dockedBefore.id);
        expect(dockedAfter.previewUrl, 'http://node-a.tunn:5173/settings');
        expect(dockedAfter.title, 'Settings Page');
        expect(dockedAfter.commentModeEnabled, isFalse);
        expect(dockedAfter.comments, [comment]);
        expect(dockedAfter.cachedImageBytes, thumb);
        expect(dockedAfter.floatedAt, dockedBefore.floatedAt);

        // Closing the floating tab prunes the docked item automatically.
        await h.browserWs.rootTabState.closeFloatingTab(tab.id);
        expect(h.terminalWs.floatingWindows.itemsForNode(h.nodeId), isEmpty);
      },
    );

    test(
      'evicting a docked browser item closes its floating tab, and restoring a stale item migrates its ID immediately',
      () async {
        final h = buildCoordinatorHarness(nodeName: 'node-b');

        // Seed stale item referencing a missing tab.
        final stale = TerminalFloatingItem(
          id: TerminalFloatingItem.idForBrowser('dead-tab'),
          nodeId: h.nodeId,
          path: 'https://example.com/docs',
          previewUrl: 'https://example.com/docs',
          browserTabId: 'dead-tab',
          title: 'example.com',
          subtitle: 'example.com/docs',
          kind: TerminalFloatingItemKind.browser,
          commentModeEnabled: true,
          floatedAt: DateTime.utc(2026, 12, 26),
        );
        h.terminalWs.floatingWindows.floatItem(stale);

        final restored = h.coordinator.prepareRestoreFloatedItem(stale);
        expect(restored, isNotNull);
        expect(restored!.expandFromFloat, isTrue);

        final replacementTab = h.browserWs.rootTabState.activeFloatingTabForNode(
          h.nodeId,
        )!;
        expect(replacementTab.id, isNot('dead-tab'));
        final migrated = h.terminalWs.floatingWindows
            .itemsForNode(h.nodeId)
            .single;
        expect(migrated.id, TerminalFloatingItem.idForBrowser(replacementTab.id));
        expect(migrated.browserTabId, replacementTab.id);

        // Removing the docked item evicts and closes the live floating tab.
        h.terminalWs.floatingWindows.removeItem(h.nodeId, migrated.id);
        await pumpEventQueue();
        expect(
          h.browserWs.rootTabState.floatingTabById(replacementTab.id),
          isNull,
        );
      },
    );

    test(
      'prepareOpenTerminalUrl sets loopback defaults, reuses floated tab on exact URL without reloading, and navigates on same-origin path change',
      () async {
        final h = buildCoordinatorHarness();
        final scoped = h.browserWs.scopedForFloatingNode(h.nodeId);
        addTearDown(scoped.dispose);

        // 1. Non-loopback link defaults comment mode OFF and rewrite host OFF.
        h.coordinator.prepareOpenTerminalUrl(
          'https://example.com/docs',
        );
        final publicTab = scoped.activeTab!;
        expect(publicTab.commentModeEnabled, isFalse);
        expect(scoped.tabState.activeRewriteHost, isFalse);
        await h.coordinator.cleanupUnfloatedTabs(h.nodeId);

        // 2. Loopback link defaults comment mode ON & rewrite host ON; float it
        // with a queued comment and commentModeEnabled=false.
        h.coordinator.prepareOpenTerminalUrl(
          'http://node-a.tunn:5173/dashboard',
          initialCommentMode: true,
        );
        final tab = scoped.activeTab!;
        final driver = h.drivers.last;
        expect(tab.commentModeEnabled, isTrue);
        expect(scoped.tabState.activeRewriteHost, isTrue);
        driver.navigation.value = navigationState(
          url: 'http://node-a.tunn:5173/dashboard',
          title: 'Dev App',
        );
        tab.setComments(const <TerminalInlineComment>[
          TerminalInlineComment(
            id: 'c-1',
            kind: TerminalInlineCommentKind.text,
            targetLabel: 'Heading',
            anchor: 'h1',
            comment: 'Tighten padding',
          ),
        ]);
        tab.setCommentModeEnabled(false);

        expect(
          await h.coordinator.floatActiveTab(
            nodeId: h.nodeId,
            pageWorkspace: scoped,
            canStillFloat: () => true,
          ),
          isTrue,
        );

        // 3. Re-tapping exact same URL reuses existing tab with zero reload
        // and preserves commentModeEnabled=false & queued comment.
        final loadsBefore = driver.loads.length;
        final exactMatch = h.coordinator.prepareOpenTerminalUrl(
          'http://node-a.tunn:5173/dashboard',
          initialCommentMode: true,
        );
        expect(exactMatch?.expandFromFloat, isTrue);
        expect(h.browserWs.tabs, isEmpty);
        expect(h.browserWs.rootTabState.floatingTabsForNode(h.nodeId), hasLength(1));
        expect(scoped.activeTab, same(tab));
        expect(driver.loads.length, loadsBefore);
        expect(tab.commentModeEnabled, isFalse);
        expect(tab.commentCount, 1);

        // 4. Re-tapping same origin with a different path reuses tab & navigates.
        final pathChange = h.coordinator.prepareOpenTerminalUrl(
          'http://node-a.tunn:5173/settings?tab=2',
          initialCommentMode: true,
        );
        expect(pathChange?.expandFromFloat, isTrue);
        expect(h.browserWs.rootTabState.floatingTabsForNode(h.nodeId), hasLength(1));
        expect(scoped.activeTab, same(tab));
        expect(driver.loads.last, 'http://node-a.tunn:5173/settings?tab=2');
        expect(tab.commentCount, 1);
      },
    );

    test(
      'floatActiveTab preserves cachedImageBytes on null snapshot, and multi-tab floating preserves Room tabs & dock order',
      () async {
        final h = buildCoordinatorHarness();
        final roomTab = h.browserWs.newTab(url: 'https://room.example.org/main');
        final scoped = h.browserWs.scopedForFloatingNode(h.nodeId);
        addTearDown(scoped.dispose);

        // Float F1 with a cached thumbnail.
        h.coordinator.prepareOpenTerminalUrl(
          'http://node-a.tunn:5173/first',
          initialCommentMode: true,
        );
        final tabF1 = scoped.activeTab!;
        final driverF1 = h.drivers.last;
        final savedBytes = Uint8List.fromList(const <int>[1, 2, 3, 4]);
        driverF1.snapshotResult = savedBytes;
        await h.coordinator.floatActiveTab(
          nodeId: h.nodeId,
          pageWorkspace: scoped,
          canStillFloat: () => true,
        );
        expect(
          h.terminalWs.floatingWindows.itemsForNode(h.nodeId).single.cachedImageBytes,
          savedBytes,
        );

        // Re-floating F1 when takeSnapshot() returns null keeps savedBytes.
        driverF1.snapshotResult = null;
        await h.coordinator.floatActiveTab(
          nodeId: h.nodeId,
          pageWorkspace: scoped,
          canStillFloat: () => true,
        );
        expect(
          h.terminalWs.floatingWindows.itemsForNode(h.nodeId).single.cachedImageBytes,
          savedBytes,
        );

        // Spawn target="_blank" child tab F2 inside TUI scope and float F2 ->
        // dock order is [F2, F1] and Room tab stays untouched.
        driverF1.emitOpenNewTab('http://node-a.tunn:5174/second');
        await pumpEventQueue();
        final tabF2 = scoped.activeTab!;
        expect(tabF2.id, isNot(tabF1.id));
        await h.coordinator.floatActiveTab(
          nodeId: h.nodeId,
          pageWorkspace: scoped,
          canStillFloat: () => true,
        );
        expect(
          h.terminalWs.floatingWindows
              .itemsForNode(h.nodeId)
              .map((e) => e.browserTabId)
              .toList(),
          [tabF2.id, tabF1.id],
        );

        // Open unfloated F3, switch to F1 & mutate both F1 and F2, then clean up
        // unfloated tabs -> F3 closed, dock order [F2, F1] preserved, both synced.
        h.coordinator.prepareOpenTerminalUrl('https://example.com/third');
        h.browserWs.rootTabState.switchFloatingTab(h.nodeId, tabF1.id);
        driverF1.navigation.value = navigationState(
          url: 'http://node-a.tunn:5173/first-updated',
          title: 'First Updated',
        );
        tabF1.setComments(const <TerminalInlineComment>[
          TerminalInlineComment(
            id: 'f1-c1',
            kind: TerminalInlineCommentKind.text,
            targetLabel: 'Header',
            anchor: 'header',
            comment: 'Fix F1 header',
          ),
        ]);
        tabF2.setComments(const <TerminalInlineComment>[
          TerminalInlineComment(
            id: 'f2-c1',
            kind: TerminalInlineCommentKind.text,
            targetLabel: 'Body',
            anchor: 'main',
            comment: 'Tighten F2 spacing',
          ),
        ]);
        await h.coordinator.cleanupUnfloatedTabs(h.nodeId);

        final docked = h.terminalWs.floatingWindows.itemsForNode(h.nodeId);
        expect(docked.map((e) => e.browserTabId).toList(), [tabF2.id, tabF1.id]);
        expect(docked[0].commentCount, 1);
        expect(docked[1].previewUrl, 'http://node-a.tunn:5173/first-updated');
        expect(docked[1].title, 'First Updated');
        expect(docked[1].commentCount, 1);
        expect(h.browserWs.tabById(roomTab.id), same(roomTab));
      },
    );

    test(
      'sendComments uploads screenshot via SFTP, formats prompt, clears badge, floats back, and delivers with 120ms delayed Enter',
      () {
        fakeAsync((async) {
          final h = buildCoordinatorHarness();
          unawaited(h.terminalWs.activeSession!.connect());
          async.flushMicrotasks();
          h.coordinator.prepareOpenTerminalUrl(
            'http://node-a.tunn:5173/dashboard',
            initialCommentMode: true,
          );
          final tab = h.browserWs.rootTabState.activeFloatingTabForNode(h.nodeId)!;
          final comments = <TerminalInlineComment>[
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
                0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
              ]),
            ),
          ];
          tab.setComments(comments);

          var floatedBack = 0;
          bool? sent;
          unawaited(
            h.coordinator
                .sendComments(
                nodeId: h.nodeId,
                tab: tab,
                comments: comments,
                summary: 'Polish mobile header',
                floatToTerminal: () async => floatedBack += 1,
              )
                .then((result) => sent = result),
          );

          async.flushMicrotasks();
          expect(sent, isTrue);
          expect(floatedBack, 1);
          expect(tab.commentCount, 0);
          expect(h.sftpSession.writtenFiles, hasLength(1));

          // Prompt body sent immediately; trailing Enter fires after 120ms.
          expect(h.termSession.sentStrings.last, isNot('\r'));
          async.elapse(const Duration(milliseconds: 160));
          expect(h.termSession.sentStrings.last, '\r');

          final uploadedPath = h.sftpSession.writtenFiles.keys.single;
          final sentPayload = h.termSession.sentStrings.join();
          expect(
            sentPayload,
            contains('Inline UI comments on http://node-a.tunn:5173/dashboard:'),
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
        });
      },
    );
  });
}
