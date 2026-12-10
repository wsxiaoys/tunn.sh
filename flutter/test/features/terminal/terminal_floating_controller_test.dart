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
      expect(diffItem.isDevPreview, isFalse);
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
  });
}
