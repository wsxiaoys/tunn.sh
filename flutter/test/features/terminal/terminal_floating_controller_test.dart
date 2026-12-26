import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_floating_controller.dart';

TerminalFloatingItem _item({
  required String nodeId,
  required String path,
  double scrollOffset = 0,
  String? cachedText,
}) {
  return TerminalFloatingItem(
    id: TerminalFloatingItem.idFor(path),
    nodeId: nodeId,
    path: path,
    title: path.split('/').last,
    subtitle: '~/repo',
    scrollOffset: scrollOffset,
    cachedText: cachedText,
    floatedAt: DateTime(2026),
  );
}

void main() {
  group('TerminalFloatingItem', () {
    test('idFor formats deterministic file identity', () {
      expect(TerminalFloatingItem.idFor('/repo/a.dart'), 'file:/repo/a.dart');
    });

    test('idForDiff formats deterministic staged/unstaged diff identity', () {
      expect(
        TerminalFloatingItem.idForDiff('/repo/a.dart', staged: false),
        'diff:unstaged:/repo/a.dart',
      );
      expect(
        TerminalFloatingItem.idForDiff('/repo/a.dart', staged: true),
        'diff:staged:/repo/a.dart',
      );
    });

    test('kind getters and diff fields copyWith cleanly', () {
      final diffItem = TerminalFloatingItem(
        id: TerminalFloatingItem.idForDiff('/repo/a.dart', staged: false),
        nodeId: 'node-a',
        path: '/repo/a.dart',
        title: 'a.dart',
        subtitle: 'Diff · ~/repo',
        kind: TerminalFloatingItemKind.diff,
        diffRepo: '/repo',
        cachedText: '+new',
        floatedAt: DateTime(2026),
      );
      expect(diffItem.isDiff, isTrue);
      expect(diffItem.isFile, isFalse);
      expect(diffItem.diffRepo, '/repo');
      expect(diffItem.diffStaged, isFalse);

      final staged = diffItem.copyWith(diffStaged: true, scrollOffset: 64);
      expect(staged.diffRepo, '/repo');
      expect(staged.diffStaged, isTrue);
      expect(staged.scrollOffset, 64);
      expect(staged.isDiff, isTrue);
    });

    test('copyWith overrides requested fields and preserves others', () {
      final base = _item(
        nodeId: 'node-a',
        path: '/repo/README.md',
        scrollOffset: 42,
        cachedText: 'hello',
      );
      final updated = base.copyWith(scrollOffset: 120, showSource: true);
      expect(updated.id, base.id);
      expect(updated.nodeId, 'node-a');
      expect(updated.path, '/repo/README.md');
      expect(updated.scrollOffset, 120);
      expect(updated.showSource, isTrue);
      expect(updated.cachedText, 'hello');
    });
  });

  group('TerminalFloatingController', () {
    test('upserts by id, keeps most recent first, and deduplicates', () {
      final ctrl = TerminalFloatingController();
      addTearDown(ctrl.dispose);

      var notifications = 0;
      ctrl.addListener(() => notifications += 1);

      final first = _item(nodeId: 'node-a', path: '/a.txt', scrollOffset: 10);
      final second = _item(nodeId: 'node-a', path: '/b.txt', scrollOffset: 20);
      ctrl.floatItem(first);
      ctrl.floatItem(second);

      expect(ctrl.itemsForNode('node-a').map((e) => e.path), [
        '/b.txt',
        '/a.txt',
      ]);

      final updatedFirst = first.copyWith(scrollOffset: 99);
      ctrl.floatItem(updatedFirst);

      final items = ctrl.itemsForNode('node-a');
      expect(items.length, 2);
      expect(items.first.path, '/a.txt');
      expect(items.first.scrollOffset, 99);
      expect(items.last.path, '/b.txt');
      expect(notifications, 3);
      expect(
        () => items.add(first),
        throwsUnsupportedError,
        reason: 'itemsForNode must return an unmodifiable list',
      );
    });

    test('evicts oldest items beyond maxItemsPerNode (5)', () {
      final ctrl = TerminalFloatingController();
      addTearDown(ctrl.dispose);

      for (var i = 1; i <= 7; i++) {
        ctrl.floatItem(_item(nodeId: 'node-a', path: '/file$i.txt'));
      }

      final items = ctrl.itemsForNode('node-a');
      expect(items.length, TerminalFloatingController.maxItemsPerNode);
      expect(items.map((e) => e.path), [
        '/file7.txt',
        '/file6.txt',
        '/file5.txt',
        '/file4.txt',
        '/file3.txt',
      ]);
    });

    test('strictly scopes items per node', () {
      final ctrl = TerminalFloatingController();
      addTearDown(ctrl.dispose);

      ctrl.floatItem(_item(nodeId: 'node-a', path: '/a.txt'));
      ctrl.floatItem(_item(nodeId: 'node-b', path: '/b.txt'));

      expect(ctrl.hasItemsForNode('node-a'), isTrue);
      expect(ctrl.hasItemsForNode('node-b'), isTrue);
      expect(ctrl.hasItemsForNode('node-c'), isFalse);
      expect(ctrl.itemsForNode('node-a').map((e) => e.path), ['/a.txt']);
      expect(ctrl.itemsForNode('node-b').map((e) => e.path), ['/b.txt']);
      expect(ctrl.itemsForNode('node-c'), isEmpty);

      // Looking up node-a's item via node-b must return null and leave node-a intact.
      expect(ctrl.findItem('node-b', 'file:/a.txt'), isNull);
      expect(ctrl.itemsForNode('node-a').length, 1);

      ctrl.clearNode('node-a');
      expect(ctrl.hasItemsForNode('node-a'), isFalse);
      expect(ctrl.hasItemsForNode('node-b'), isTrue);
    });

    test(
      'findItem returns matching entry without removing or notifying; removeItem removes and notifies',
      () {
        final ctrl = TerminalFloatingController();
        addTearDown(ctrl.dispose);

        var notifications = 0;
        ctrl.addListener(() => notifications += 1);

        final a = _item(nodeId: 'node-a', path: '/a.txt');
        final b = _item(nodeId: 'node-a', path: '/b.txt');
        ctrl.floatItem(a);
        ctrl.floatItem(b);
        notifications = 0;

        final found = ctrl.findItem('node-a', a.id);
        expect(found?.path, '/a.txt');
        expect(notifications, 0);
        expect(ctrl.itemsForNode('node-a').map((e) => e.path), [
          '/b.txt',
          '/a.txt',
        ]);

        // Removing a nonexistent item is a no-op.
        ctrl.removeItem('node-a', 'file:/missing.txt');
        expect(notifications, 0);

        ctrl.removeItem('node-a', a.id);
        expect(notifications, 1);
        expect(ctrl.itemsForNode('node-a').map((e) => e.path), ['/b.txt']);

        ctrl.removeItem('node-a', b.id);
        expect(notifications, 2);
        expect(ctrl.hasItemsForNode('node-a'), isFalse);

        // Clearing an already-empty node is a no-op.
        ctrl.clearNode('node-a');
        expect(notifications, 2);
      },
    );

    test('setDockPosition clamps verticalFraction to [0.0, 1.0]', () {
      final ctrl = TerminalFloatingController();
      addTearDown(ctrl.dispose);

      var notifications = 0;
      ctrl.addListener(() => notifications += 1);

      expect(ctrl.edge, TerminalFloatingDockEdge.right);
      expect(ctrl.verticalFraction, 0.38);

      ctrl.setDockPosition(
        edge: TerminalFloatingDockEdge.left,
        verticalFraction: -0.5,
      );
      expect(ctrl.edge, TerminalFloatingDockEdge.left);
      expect(ctrl.verticalFraction, 0.0);
      expect(notifications, 1);

      // Same value does not notify again.
      ctrl.setDockPosition(
        edge: TerminalFloatingDockEdge.left,
        verticalFraction: 0.0,
      );
      expect(notifications, 1);

      ctrl.setDockPosition(
        edge: TerminalFloatingDockEdge.right,
        verticalFraction: 2.5,
      );
      expect(ctrl.edge, TerminalFloatingDockEdge.right);
      expect(ctrl.verticalFraction, 1.0);
      expect(notifications, 2);
    });

    test(
      'tucked defaults to true, notifies on change, and stays tucked on floatItem',
      () {
        final ctrl = TerminalFloatingController();
        addTearDown(ctrl.dispose);

        var notifications = 0;
        ctrl.addListener(() => notifications += 1);

        expect(ctrl.tucked, isTrue);

        // Setting true when already true is a no-op.
        ctrl.setTucked(true);
        expect(notifications, 0);

        ctrl.setTucked(false);
        expect(ctrl.tucked, isFalse);
        expect(notifications, 1);

        // Setting false when already false is a no-op.
        ctrl.setTucked(false);
        expect(notifications, 1);

        // Floating a new item collapses the dock into the edge-tucked handle.
        ctrl.floatItem(_item(nodeId: 'node-a', path: '/notes.md'));
        expect(ctrl.tucked, isTrue);
        expect(notifications, 2);

        ctrl.setTucked(false);
        expect(ctrl.tucked, isFalse);
        expect(notifications, 3);

        ctrl.setTucked(true);
        expect(ctrl.tucked, isTrue);
        expect(notifications, 4);
      },
    );

    test(
      'TerminalFloatingItem browserTabId supports copyWith, ==, and hashCode',
      () {
        final now = DateTime.utc(2026, 12, 11);
        final a = TerminalFloatingItem(
          id: TerminalFloatingItem.idForBrowser('tab-1'),
          nodeId: 'box',
          path: 'http://box.tunn:5173',
          title: ':5173 · box',
          subtitle: 'http://box.tunn:5173',
          kind: TerminalFloatingItemKind.browser,
          previewUrl: 'http://box.tunn:5173',
          browserTabId: 'ephemeral-1',
          floatedAt: now,
        );
        final b = a.copyWith();
        final c = a.copyWith(browserTabId: 'ephemeral-2');

        expect(a, equals(b));
        expect(a.hashCode, equals(b.hashCode));
        expect(a, isNot(equals(c)));
        expect(c.browserTabId, 'ephemeral-2');
      },
    );

    test(
      'notifies eviction callbacks on removeItem, overflow, clearNode, and browserTabId replacement',
      () {
        final evicted = <TerminalFloatingItem>[];
        final listenerEvicted = <String?>[];
        final ctrl = TerminalFloatingController(onItemEvicted: evicted.add);
        void listener(TerminalFloatingItem item) {
          listenerEvicted.add(item.browserTabId);
        }

        ctrl.addEvictionListener(listener);
        addTearDown(() {
          ctrl.removeEvictionListener(listener);
          ctrl.dispose();
        });

        final now = DateTime.utc(2026, 12, 11);
        TerminalFloatingItem preview(int port, String tabId) =>
            TerminalFloatingItem(
              id: TerminalFloatingItem.idForBrowser('tab-$port'),
              nodeId: 'box',
              path: 'http://box.tunn:$port',
              title: ':$port · box',
              subtitle: 'http://box.tunn:$port',
              kind: TerminalFloatingItemKind.browser,
              previewUrl: 'http://box.tunn:$port',
              browserTabId: tabId,
              floatedAt: now,
            );

        // Same browserTabId update does NOT evict.
        final p1 = preview(5173, 'ephemeral-1');
        ctrl.floatItem(p1);
        ctrl.floatItem(p1.copyWith(commentModeEnabled: true));
        expect(evicted, isEmpty);

        // Replacing same item id with a different browserTabId evicts the old one.
        ctrl.floatItem(p1.copyWith(browserTabId: 'ephemeral-1b'));
        expect(evicted.map((e) => e.browserTabId), ['ephemeral-1']);

        // Overflow past maxItemsPerNode evicts the oldest entry.
        for (var i = 0; i < TerminalFloatingController.maxItemsPerNode; i++) {
          ctrl.floatItem(preview(3000 + i, 'ephemeral-extra-$i'));
        }
        expect(evicted.last.browserTabId, 'ephemeral-1b');

        // removeItem with notifyEviction: false does NOT evict.
        final beforeSilent = evicted.length;
        ctrl.removeItem(
          'box',
          TerminalFloatingItem.idForBrowser('tab-3000'),
          notifyEviction: false,
        );
        expect(evicted.length, beforeSilent);

        // removeItem (default notifyEviction: true) evicts.
        ctrl.removeItem(
          'box',
          TerminalFloatingItem.idForBrowser('tab-3001'),
        );
        expect(evicted.last.browserTabId, 'ephemeral-extra-1');

        // clearNode evicts all remaining items on the node.
        final beforeClear = evicted.length;
        ctrl.clearNode('box');
        expect(evicted.length, beforeClear + 3);
        expect(listenerEvicted.length, evicted.length);
      },
    );

    test(
      'TerminalFloatingItem.idForBrowser, isBrowser, and floatedBrowserTabIds()',
      () {
        final ctrl = TerminalFloatingController();
        addTearDown(ctrl.dispose);

        final now = DateTime.utc(2026, 12, 24);
        final browserItemA = TerminalFloatingItem(
          id: TerminalFloatingItem.idForBrowser('tab-10'),
          nodeId: 'node-a',
          path: 'https://example.com/docs',
          previewUrl: 'https://example.com/docs',
          browserTabId: 'tab-10',
          title: 'Example Docs',
          subtitle: 'example.com/docs',
          kind: TerminalFloatingItemKind.browser,
          floatedAt: now,
        );
        final browserItemB = TerminalFloatingItem(
          id: TerminalFloatingItem.idForBrowser('tab-20'),
          nodeId: 'node-b',
          path: 'https://github.com/org/repo',
          previewUrl: 'https://github.com/org/repo',
          browserTabId: 'tab-20',
          title: 'GitHub',
          subtitle: 'github.com/org/repo',
          kind: TerminalFloatingItemKind.browser,
          floatedAt: now,
        );
        final fileItem = TerminalFloatingItem(
          id: TerminalFloatingItem.idFor('/app/README.md'),
          nodeId: 'node-a',
          path: '/app/README.md',
          title: 'README.md',
          subtitle: '/app',
          kind: TerminalFloatingItemKind.file,
          floatedAt: now,
        );
        final browserWithoutTabId = TerminalFloatingItem(
          id: TerminalFloatingItem.idForBrowser('empty'),
          nodeId: 'node-b',
          path: 'https://example.org',
          title: 'No Tab Id',
          subtitle: 'example.org',
          kind: TerminalFloatingItemKind.browser,
          browserTabId: '',
          floatedAt: now,
        );

        expect(browserItemA.id, 'browser:tab-10');
        expect(browserItemA.isBrowser, isTrue);
        expect(browserItemA.isFile, isFalse);
        expect(browserItemA.isDiff, isFalse);
        expect(fileItem.isBrowser, isFalse);
        expect(TerminalFloatingItemKind.values, [
          TerminalFloatingItemKind.file,
          TerminalFloatingItemKind.diff,
          TerminalFloatingItemKind.browser,
        ]);

        ctrl.floatItem(browserItemA);
        ctrl.floatItem(browserItemB);
        ctrl.floatItem(fileItem);
        ctrl.floatItem(browserWithoutTabId);

        expect(ctrl.floatedBrowserTabIds(), {'tab-10', 'tab-20'});

        ctrl.removeItem('node-a', browserItemA.id);
        expect(ctrl.floatedBrowserTabIds(), {'tab-20'});
      },
    );

    test(
      'updateItemInPlace preserves dock order and tucked state while updating fields',
      () {
        final ctrl = TerminalFloatingController();
        addTearDown(ctrl.dispose);

        final now = DateTime(2026, 12, 26, 12, 0);
        final itemA = TerminalFloatingItem(
          id: TerminalFloatingItem.idForBrowser('tab-a'),
          nodeId: 'node-a',
          path: 'http://workstation-a.tunn:5173/a',
          previewUrl: 'http://workstation-a.tunn:5173/a',
          browserTabId: 'tab-a',
          title: 'Tab A',
          subtitle: 'workstation-a.tunn:5173/a',
          kind: TerminalFloatingItemKind.browser,
          commentModeEnabled: true,
          floatedAt: now,
        );
        final itemB = TerminalFloatingItem(
          id: TerminalFloatingItem.idForBrowser('tab-b'),
          nodeId: 'node-a',
          path: 'http://workstation-a.tunn:5173/b',
          previewUrl: 'http://workstation-a.tunn:5173/b',
          browserTabId: 'tab-b',
          title: 'Tab B',
          subtitle: 'workstation-a.tunn:5173/b',
          kind: TerminalFloatingItemKind.browser,
          commentModeEnabled: false,
          floatedAt: now.add(const Duration(seconds: 5)),
        );

        ctrl.floatItem(itemA);
        ctrl.floatItem(itemB);
        ctrl.setTucked(false);

        final updatedA = itemA.copyWith(
          path: 'http://workstation-a.tunn:5173/a-updated',
          previewUrl: 'http://workstation-a.tunn:5173/a-updated',
          title: 'Tab A Updated',
          commentModeEnabled: false,
        );
        final changed = ctrl.updateItemInPlace(
          'node-a',
          itemA.id,
          updatedA,
          notifyEviction: false,
        );

        expect(changed, isTrue);
        expect(ctrl.tucked, isFalse);
        final items = ctrl.itemsForNode('node-a');
        expect(items.map((e) => e.id).toList(), [itemB.id, itemA.id]);
        expect(items[1].title, 'Tab A Updated');
        expect(items[1].previewUrl, 'http://workstation-a.tunn:5173/a-updated');
        expect(items[1].commentModeEnabled, isFalse);

        expect(
          ctrl.updateItemInPlace('node-a', 'browser:missing', updatedA),
          isFalse,
        );
      },
    );
  });
}
