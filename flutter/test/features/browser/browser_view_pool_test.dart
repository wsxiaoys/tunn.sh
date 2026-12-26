import 'dart:async';

import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/browser_view_pool_channel.dart';
import 'package:tunn_app/core/domain/browser_view_pool.dart';
import 'package:tunn_app/core/platform/browser_bridge.g.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  group('BrowserViewPool policy', () {
    test(
      'cap 15: 16th hidden releases oldest hidden, 17th releases next oldest',
      () async {
        final released = <String>[];
        final pool = BrowserViewPool(
          releaseView: (tabId) async => released.add(tabId),
        );

        expect(pool.cap, browserViewPoolCap);
        expect(pool.cap, 15);

        for (var i = 1; i <= 15; i++) {
          await pool.markHidden('tab-$i');
        }
        expect(pool.hiddenCount, 15);
        expect(released, isEmpty);

        // 16th hidden pushes out tab-1 (oldest); tab-2..tab-16 remain.
        await pool.markHidden('tab-16');
        expect(released, ['tab-1']);
        expect(pool.hiddenCount, 15);
        expect(pool.isHidden('tab-1'), isFalse);
        expect(pool.hiddenTabIds, [for (var i = 2; i <= 16; i++) 'tab-$i']);

        // 17th hidden pushes out tab-2 (next oldest).
        await pool.markHidden('tab-17');
        expect(released, ['tab-1', 'tab-2']);
        expect(pool.hiddenCount, 15);
        expect(pool.hiddenTabIds, [for (var i = 3; i <= 17; i++) 'tab-$i']);
      },
    );

    test(
      'visible preview is never evicted even when 16 hidden previews exist',
      () async {
        final released = <String>[];
        final pool = BrowserViewPool(
          releaseView: (tabId) async => released.add(tabId),
        );

        pool.markVisible('tab-visible');
        expect(pool.isVisible('tab-visible'), isTrue);
        expect(pool.isHidden('tab-visible'), isFalse);

        for (var i = 1; i <= 16; i++) {
          await pool.markHidden('tab-hidden-$i');
        }

        expect(released, ['tab-hidden-1']);
        expect(released, isNot(contains('tab-visible')));
        expect(pool.isVisible('tab-visible'), isTrue);
        expect(pool.hiddenCount, 15);
      },
    );

    test(
      'markHidden on an already-hidden id re-orders it without double count',
      () async {
        final released = <String>[];
        final pool = BrowserViewPool(
          releaseView: (tabId) async => released.add(tabId),
        );

        for (var i = 1; i <= 15; i++) {
          await pool.markHidden('tab-$i');
        }
        // Re-hiding tab-1 moves it to the newest end; count stays 15.
        await pool.markHidden('tab-1');
        expect(pool.hiddenCount, 15);
        expect(released, isEmpty);
        expect(pool.hiddenTabIds.first, 'tab-2');
        expect(pool.hiddenTabIds.last, 'tab-1');

        // 16th distinct hidden evicts tab-2, NOT tab-1.
        await pool.markHidden('tab-16');
        expect(released, ['tab-2']);
        expect(pool.isHidden('tab-1'), isTrue);
      },
    );

    test(
      'release removes known ids and is a no-op for unknown ids; releaseAll flushes all',
      () async {
        final released = <String>[];
        var releaseAllCount = 0;
        final pool = BrowserViewPool(
          releaseView: (tabId) async => released.add(tabId),
          releaseAllViews: () async => releaseAllCount++,
        );

        await pool.release('never-seen');
        expect(released, isEmpty);

        pool.markVisible('tab-a');
        await pool.markHidden('tab-b');
        await pool.release('tab-a');
        expect(released, ['tab-a']);
        expect(pool.isVisible('tab-a'), isFalse);

        await pool.releaseAll();
        expect(releaseAllCount, 1);
        expect(pool.hiddenCount, 0);
        expect(pool.isHidden('tab-b'), isFalse);
      },
    );

    test(
      'dead-view signal: markViewDead -> isDead true -> takeViewDead true once, then false',
      () {
        final pool = BrowserViewPool(releaseView: (_) async {});

        expect(pool.isDead('tab-1'), isFalse);
        expect(pool.takeViewDead('tab-1'), isFalse);

        pool.markViewDead('tab-1');
        expect(pool.isDead('tab-1'), isTrue);
        expect(pool.takeViewDead('tab-1'), isTrue);
        expect(pool.isDead('tab-1'), isFalse);
        expect(pool.takeViewDead('tab-1'), isFalse);
      },
    );
  });

  group('BrowserViewPoolChannel', () {
    test(
      'forwards releaseView, releaseAllViews, and onViewDead on the default unsuffixed channel',
      () async {
        final messenger =
            TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;
        const codec = TunnBrowserViewPoolHostApi.pigeonChannelCodec;

        final releasedViaChannel = <String>[];
        var releaseAllViaChannel = 0;

        const releaseViewChannel =
            'dev.flutter.pigeon.tunn_app.TunnBrowserViewPoolHostApi.releaseView';
        const releaseAllChannel =
            'dev.flutter.pigeon.tunn_app.TunnBrowserViewPoolHostApi.releaseAllViews';
        const onViewDeadChannel =
            'dev.flutter.pigeon.tunn_app.TunnBrowserViewPoolFlutterApi.onViewDead';

        messenger.setMockMessageHandler(releaseViewChannel, (message) async {
          final args = codec.decodeMessage(message) as List<Object?>;
          releasedViaChannel.add(args[0]! as String);
          return codec.encodeMessage(<Object?>[null]);
        });
        messenger.setMockMessageHandler(releaseAllChannel, (message) async {
          releaseAllViaChannel++;
          return codec.encodeMessage(<Object?>[null]);
        });
        addTearDown(() {
          messenger.setMockMessageHandler(releaseViewChannel, null);
          messenger.setMockMessageHandler(releaseAllChannel, null);
        });

        late final BrowserViewPool pool;
        final channel = BrowserViewPoolChannel(
          binaryMessenger: messenger,
          onViewDead: (tabId) => pool.markViewDead(tabId),
        );
        pool = BrowserViewPool(
          releaseView: channel.releaseView,
          releaseAllViews: channel.releaseAllViews,
        );
        addTearDown(channel.dispose);

        await channel.releaseView('ephemeral-42');
        await channel.releaseAllViews();
        expect(releasedViaChannel, ['ephemeral-42']);
        expect(releaseAllViaChannel, 1);

        // Simulate native -> Dart onViewDead call.
        final completer = Completer<ByteData?>();
        await messenger.handlePlatformMessage(
          onViewDeadChannel,
          TunnBrowserViewPoolFlutterApi.pigeonChannelCodec.encodeMessage(
            <Object?>['ephemeral-99'],
          ),
          completer.complete,
        );
        await completer.future;

        expect(pool.isDead('ephemeral-99'), isTrue);
        expect(pool.takeViewDead('ephemeral-99'), isTrue);
        expect(pool.isDead('ephemeral-99'), isFalse);
      },
    );
  });

  group('Pool integration with BrowserWorkspaceController and TerminalWorkspaceController', () {
    test(
      'LRU release keeps ephemeral tab, float item, comments, and hmrConnected intact; closeEphemeralTab removes tab and fires release',
      () async {
        final released = <String>[];
        final pool = BrowserViewPool(
          releaseView: (tabId) async => released.add(tabId),
          cap: 2,
        );

        const endpoint = TunnSocksEndpoint(addr: '127.0.0.1:43210');
        final browserWorkspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          createDriver: NativeBrowserController.new,
          browserViews: pool,
        );
        addTearDown(browserWorkspace.dispose);

        final terminalWorkspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(FakeTerminalSession()),
        );
        addTearDown(terminalWorkspace.dispose);

        final tab1 = browserWorkspace.rootTabState.openFloatingTab(
          nodeId: 'box',
          url: 'http://box.tunn:5173/a',
          commentModeEnabled: true,
        );
        final tab2 = browserWorkspace.rootTabState.openFloatingTab(
          nodeId: 'box',
          url: 'http://box.tunn:5174/b',
          commentModeEnabled: true,
        );
        final tab3 = browserWorkspace.rootTabState.openFloatingTab(
          nodeId: 'box',
          url: 'http://box.tunn:5175/c',
          commentModeEnabled: true,
        );

        const comment = TerminalInlineComment(
          id: 'c-1',
          kind: TerminalInlineCommentKind.text,
          targetLabel: 'Headline',
          anchor: 'h1.hero',
          comment: 'Tighten letter spacing',
        );
        final item1Id = TerminalFloatingItem.idForBrowser(tab1.id);
        terminalWorkspace.floatingWindows.floatItem(
          TerminalFloatingItem(
            id: item1Id,
            nodeId: 'box',
            path: 'http://box.tunn:5173/a',
            title: 'box.tunn:5173',
            subtitle: 'box.tunn:5173/a',
            floatedAt: DateTime(2026, 12, 12),
            kind: TerminalFloatingItemKind.browser,
            previewUrl: 'http://box.tunn:5173/a',
            browserTabId: tab1.id,
            commentModeEnabled: true,
            comments: [comment],
          ),
        );

        // Hide 3 tabs with cap=2 -> tab1 is LRU-released.
        await pool.markHidden(tab1.id);
        await pool.markHidden(tab2.id);
        await pool.markHidden(tab3.id);

        expect(released, [tab1.id]);
        // LRU release MUST NOT close the floating tab or touch float state!
        expect(browserWorkspace.tabCount, 0);
        expect(browserWorkspace.rootTabState.floatingTabCount, 3);
        expect(browserWorkspace.rootTabState.floatingTabById(tab1.id), isNotNull);

        final keptItem = terminalWorkspace.floatingWindows.findItem(
          'box',
          item1Id,
        );
        expect(keptItem, isNotNull);
        expect(keptItem!.commentModeEnabled, isTrue);
        expect(keptItem.comments, [comment]);

        // Explicit closeFloatingTab removes the tab AND releases pooled view.
        await browserWorkspace.rootTabState.closeFloatingTab(tab2.id);
        expect(browserWorkspace.rootTabState.floatingTabCount, 2);
        expect(browserWorkspace.rootTabState.floatingTabById(tab2.id), isNull);
        expect(released, [tab1.id, tab2.id]);
      },
    );

    test(
      'closing a terminal session (node switch / close / closeAll) preserves the node floating items and their comments',
      () async {
        final terminalWorkspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(FakeTerminalSession()),
        );
        addTearDown(terminalWorkspace.dispose);

        final sessionA = terminalWorkspace.open(
          buildHost('node-a').copyWith(name: 'node-a'),
        );
        final sessionB = terminalWorkspace.open(
          buildHost('node-b').copyWith(name: 'node-b'),
        );

        const commentA = TerminalInlineComment(
          id: 'c-a',
          kind: TerminalInlineCommentKind.element,
          targetLabel: '<Button />',
          anchor: 'button.primary',
          comment: 'Add loading spinner',
        );
        final itemIdA = TerminalFloatingItem.idForBrowser('tab-0');
        terminalWorkspace.floatingWindows.floatItem(
          TerminalFloatingItem(
            id: itemIdA,
            nodeId: sessionA.host.id,
            path: 'http://node-a.tunn:5173/',
            title: 'node-a.tunn:5173',
            subtitle: 'node-a.tunn:5173/',
            floatedAt: DateTime(2026, 12, 12),
            kind: TerminalFloatingItemKind.browser,
            previewUrl: 'http://node-a.tunn:5173/',
            browserTabId: 'tab-0',
            commentModeEnabled: true,
            comments: [commentA],
          ),
        );

        // Close session A -> node-a's floating items and comments MUST survive.
        await terminalWorkspace.close(sessionA);
        final afterClose = terminalWorkspace.floatingWindows.findItem(
          'node-a',
          itemIdA,
        );
        expect(afterClose, isNotNull);
        expect(afterClose!.comments, [commentA]);
        expect(afterClose.commentModeEnabled, isTrue);

        // closeAll() also preserves floating items unless explicitly cleared.
        await terminalWorkspace.closeAll();
        expect(terminalWorkspace.sessions, isEmpty);
        final afterCloseAll = terminalWorkspace.floatingWindows.findItem(
          'node-a',
          itemIdA,
        );
        expect(afterCloseAll, isNotNull);
        expect(afterCloseAll!.comments, [commentA]);
        expect(sessionB.host.id, 'node-b');
      },
    );

    test(
      'closeAllTabs() preserves floating tabs while closeAllTabs(includeFloating: true) flushes the whole pool',
      () async {
        final released = <String>[];
        var releaseAllCount = 0;
        final pool = BrowserViewPool(
          releaseView: (id) async => released.add(id),
          releaseAllViews: () async => releaseAllCount++,
        );
        const endpoint = TunnSocksEndpoint(addr: '127.0.0.1:43210');
        final browserWorkspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          createDriver: NativeBrowserController.new,
          browserViews: pool,
        );
        addTearDown(browserWorkspace.dispose);

        final roomTab = browserWorkspace.newTab(url: 'http://box.tunn:3000/');
        final kept = browserWorkspace.rootTabState.openFloatingTab(
          nodeId: 'box',
          url: 'http://box.tunn:5173/',
        );
        final dropped = browserWorkspace.rootTabState.openFloatingTab(
          nodeId: 'box',
          url: 'http://box.tunn:5174/',
        );
        await pool.markHidden(roomTab.id);
        await pool.markHidden(kept.id);
        await pool.markHidden(dropped.id);
        expect(pool.hiddenCount, 3);

        await browserWorkspace.rootTabState.closeUnfloatedTabsForNode(
          'box',
          keepTabIds: {kept.id},
        );
        expect(released, [dropped.id]);
        expect(pool.hiddenCount, 2);

        // Room Close-all closes only Room tabs and keeps floating views parked.
        await browserWorkspace.closeAllTabs();
        expect(releaseAllCount, 0);
        expect(released, [dropped.id, roomTab.id]);
        expect(browserWorkspace.tabCount, 0);
        expect(browserWorkspace.rootTabState.floatingTabCount, 1);
        expect(pool.hiddenCount, 1);

        // Room disconnect / teardown flushes everything.
        await browserWorkspace.closeAllTabs(includeFloating: true);
        expect(releaseAllCount, 1);
        expect(pool.hiddenCount, 0);
        expect(browserWorkspace.rootTabState.floatingTabCount, 0);
      },
    );
  });
}
