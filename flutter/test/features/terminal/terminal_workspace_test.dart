import 'dart:async';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_floating_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

void main() {
  test('workspace opens, focuses, and closes machine tabs', () async {
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.completing(),
    );
    const firstHost = RoomTarget(
      id: 'first',
      name: 'First',
      host: '192.168.1.10',
      port: 22,
      username: 'user',
      privateKey: 'key',
    );
    const secondHost = RoomTarget(
      id: 'second',
      name: 'Second',
      host: '192.168.1.11',
      port: 22,
      username: 'user',
      privateKey: 'key',
    );

    final firstSession = workspace.open(firstHost);
    final duplicateFirstSession = workspace.open(firstHost);
    final secondSession = workspace.open(secondHost);

    expect(workspace.sessions, hasLength(2));
    expect(duplicateFirstSession, same(firstSession));
    expect(workspace.activeSession, same(secondSession));
    expect(workspace.liveSessionCount, 0);

    await firstSession.connect();
    expect(workspace.liveSessionCount, 1);
    await secondSession.connect();
    expect(workspace.liveSessionCount, 2);

    workspace.activate(firstSession);
    expect(workspace.activeSession, same(firstSession));

    await workspace.close(firstSession);
    expect(workspace.sessions, hasLength(1));
    expect(workspace.activeSession, same(secondSession));
    expect(workspace.liveSessionCount, 1);

    await workspace.closeAll();
    expect(workspace.sessions, isEmpty);
    expect(workspace.liveSessionCount, 0);
  });

  test('closeAll tears every session down in parallel', () async {
    final gates = [Completer<void>(), Completer<void>()];
    final transports = [
      for (final gate in gates) FakeTerminalSession(closeGate: gate.future),
    ];
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.counting((count) => transports[count]),
    );
    addTearDown(workspace.dispose);
    final first = workspace.open(buildHost('first'));
    final second = workspace.open(buildHost('second'));
    await first.connect();
    await second.connect();
    expect(workspace.liveSessionCount, 2);

    var finished = false;
    unawaited(workspace.closeAll().then((_) => finished = true));
    await pumpEventQueue();

    // The workspace empties at once, and BOTH transports are already closing
    // while the first close is still stalled: a sequential teardown would
    // never have reached the second one.
    expect(workspace.sessions, isEmpty);
    expect(transports[0].closeCount, 1);
    expect(transports[1].closeCount, 1);
    expect(finished, isFalse);

    gates[1].complete();
    await pumpEventQueue();
    expect(finished, isFalse);

    gates[0].complete();
    await pumpEventQueue();
    expect(finished, isTrue);
  });

  test(
    'close and closeAll preserve floating windows, comments, and cached temp videos until dispose',
    () async {
      final tempDir = await Directory.systemTemp.createTemp(
        'tunn_floating_cleanup_',
      );
      addTearDown(() async {
        if (tempDir.existsSync()) {
          await tempDir.delete(recursive: true);
        }
      });

      final videoA = File('${tempDir.path}/video_a.mp4')
        ..writeAsBytesSync(const [1, 2, 3]);
      final videoB = File('${tempDir.path}/video_b.mp4')
        ..writeAsBytesSync(const [4, 5, 6]);

      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.completing(),
      );
      var disposed = false;
      addTearDown(() {
        if (!disposed) {
          workspace.dispose();
        }
      });

      final evictedIds = <String>[];
      workspace.floatingWindows.addEvictionListener(
        (item) => evictedIds.add(item.id),
      );

      final first = workspace.open(buildHost('first'));
      final second = workspace.open(buildHost('second'));

      const firstComment = TerminalInlineComment(
        id: 'c-first',
        kind: TerminalInlineCommentKind.element,
        targetLabel: '<Header />',
        anchor: 'header.main',
        comment: 'Tighten padding',
      );

      workspace.floatingWindows.floatItem(
        TerminalFloatingItem(
          id: 'dev:first',
          nodeId: first.host.id,
          path: 'http://first.tunn:3000',
          title: 'First preview',
          subtitle: 'first.tunn:3000',
          kind: TerminalFloatingItemKind.devPreview,
          browserTabId: 'tab-first',
          cachedVideoPath: videoA.path,
          comments: const [firstComment],
          floatedAt: DateTime.utc(2026, 12, 16),
        ),
      );
      workspace.floatingWindows.floatItem(
        TerminalFloatingItem(
          id: 'dev:second',
          nodeId: second.host.id,
          path: 'http://second.tunn:3000',
          title: 'Second preview',
          subtitle: 'second.tunn:3000',
          kind: TerminalFloatingItemKind.devPreview,
          browserTabId: 'tab-second',
          cachedVideoPath: videoB.path,
          floatedAt: DateTime.utc(2026, 12, 16),
        ),
      );

      expect(workspace.floatingWindows.hasItemsForNode(first.host.id), isTrue);
      expect(workspace.floatingWindows.hasItemsForNode(second.host.id), isTrue);

      // Closing first preserves its floating window, comments, and cached video.
      await workspace.close(first);
      expect(workspace.floatingWindows.hasItemsForNode(first.host.id), isTrue);
      expect(
        workspace.floatingWindows
            .findItem(first.host.id, 'dev:first')
            ?.comments,
        [firstComment],
      );
      expect(workspace.floatingWindows.hasItemsForNode(second.host.id), isTrue);
      expect(evictedIds, isEmpty);
      expect(videoA.existsSync(), isTrue);
      expect(videoB.existsSync(), isTrue);

      // closeAll also preserves floating windows, comments, and cached videos.
      await workspace.closeAll();
      expect(workspace.floatingWindows.hasItemsForNode(first.host.id), isTrue);
      expect(
        workspace.floatingWindows
            .findItem(first.host.id, 'dev:first')
            ?.comments,
        [firstComment],
      );
      expect(workspace.floatingWindows.hasItemsForNode(second.host.id), isTrue);
      expect(
        workspace.floatingWindows.findItem(second.host.id, 'dev:second'),
        isNotNull,
      );
      expect(evictedIds, isEmpty);
      expect(videoA.existsSync(), isTrue);
      expect(videoB.existsSync(), isTrue);

      // Disposing the workspace cleans up cached temp videos and clears items.
      disposed = true;
      workspace.dispose();
      expect(videoA.existsSync(), isFalse);
      expect(videoB.existsSync(), isFalse);
      expect(workspace.floatingWindows.hasItemsForNode(first.host.id), isFalse);
      expect(
        workspace.floatingWindows.hasItemsForNode(second.host.id),
        isFalse,
      );
    },
  );

  test(
    'TerminalFloatingController.dispose cleans up remaining cached temp video files',
    () async {
      final tempDir = await Directory.systemTemp.createTemp(
        'tunn_floating_dispose_',
      );
      addTearDown(() async {
        if (tempDir.existsSync()) {
          await tempDir.delete(recursive: true);
        }
      });

      final videoFile = File('${tempDir.path}/dangling.mp4')
        ..writeAsBytesSync(const [7, 8, 9]);
      final floating = TerminalFloatingController();
      floating.floatItem(
        TerminalFloatingItem(
          id: 'video:1',
          nodeId: 'node-1',
          path: '/tmp/dangling.mp4',
          title: 'dangling.mp4',
          subtitle: '/tmp',
          cachedVideoPath: videoFile.path,
          floatedAt: DateTime.utc(2026, 12, 16),
        ),
      );
      expect(videoFile.existsSync(), isTrue);

      floating.dispose();

      expect(videoFile.existsSync(), isFalse);
    },
  );
}
