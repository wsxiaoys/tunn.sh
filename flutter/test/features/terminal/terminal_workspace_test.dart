import 'dart:async';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_floating_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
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
      privateKey: 'key',
    );
    const secondHost = RoomTarget(
      id: 'second',
      name: 'Second',
      host: '192.168.1.11',
      port: 22,
      privateKey: 'key',
    );

    final firstSession = workspace.open(firstHost);
    final duplicateFirstSession = workspace.open(firstHost);
    final secondSession = workspace.open(secondHost);

    expect(workspace.sessions, hasLength(2));
    expect(duplicateFirstSession, same(firstSession));
    expect(workspace.activeSession, same(secondSession));
    expect(firstSession.isConnected, isFalse);
    expect(secondSession.isConnected, isFalse);

    await firstSession.connect();
    expect(firstSession.isConnected, isTrue);
    expect(secondSession.isConnected, isFalse);
    await secondSession.connect();
    expect(secondSession.isConnected, isTrue);

    workspace.activate(firstSession);
    expect(workspace.activeSession, same(firstSession));

    await workspace.close(firstSession);
    expect(workspace.sessions, hasLength(1));
    expect(workspace.activeSession, same(secondSession));
    expect(workspace.sessions.single.isConnected, isTrue);

    await workspace.closeAll();
    expect(workspace.sessions, isEmpty);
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
    expect(first.isConnected, isTrue);
    expect(second.isConnected, isTrue);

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
          kind: TerminalFloatingItemKind.browser,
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
          kind: TerminalFloatingItemKind.browser,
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

  group('closeAgentTab', () {
    const laptopHost = RoomTarget(
      id: 'tunn.room.node.laptop',
      name: 'laptop',
      host: 'laptop.tunn',
      port: 22,
    );

    test(
      'reuses an existing connected session without re-dialing and suppresses onLastTabCloseRolledBack',
      () async {
        final auxSession = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'p-1',
                title: 'agent-1',
                app: 'claude',
                active: true,
              ),
            ],
          ),
          refuseTabActions: true,
        );
        final repo = FakeTerminalRepository.callback(
          (_, _, _) => auxSession,
        );
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        final started = <(String, String)>[];
        final rolledBack = <(String, String)>[];
        final lastTabRolledBack = <TerminalSessionController>[];
        workspace.setTabCloseHooks(
          onStarted: (node, tab) => started.add((node, tab)),
          onRolledBack: (node, tab) => rolledBack.add((node, tab)),
          onLastTabCloseRolledBack: lastTabRolledBack.add,
        );

        final session = workspace.open(laptopHost);
        await session.connect();
        await pumpEventQueue();
        expect(repo.connectCalls, hasLength(1));

        // Failing last-tab close via closeAgentTab reuses the existing session,
        // rolls back the room tombstone, and does NOT fire
        // onLastTabCloseRolledBack.
        final failedOk = await workspace.closeAgentTab(laptopHost, 'p-1');
        expect(failedOk, isFalse);
        expect(repo.connectCalls, hasLength(1));
        expect(auxSession.tabActionCalls, hasLength(1));
        expect(auxSession.tabActionCalls.single.action, TerminalTabAction.close);
        expect(auxSession.tabActionCalls.single.id, 'p-1');
        expect(started, contains(('laptop', 'p-1')));
        expect(rolledBack, contains(('laptop', 'p-1')));
        expect(lastTabRolledBack, isEmpty);

        // Normal session.closeTab still fires onLastTabCloseRolledBack.
        expect(await session.closeTab('p-1'), isFalse);
        expect(lastTabRolledBack, [session]);

        // Succeeding last-tab close via closeAgentTab closes and removes the
        // existing session.
        auxSession.refuseTabActions = false;
        final ok = await workspace.closeAgentTab(laptopHost, 'p-1');
        await pumpEventQueue();
        expect(ok, isTrue);
        expect(repo.connectCalls, hasLength(1));
        expect(workspace.sessions, isEmpty);
      },
    );

    test(
      'cold-start closeAgentTab connects with keepSize, keeps session warm for remaining tabs, and subsequent open reuses the exact same SSH connection',
      () async {
        final connectGate = Completer<SshTerminalSession>();
        final auxSession = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'p-a',
                title: 'agent-a',
                app: 'claude',
                active: true,
              ),
              TerminalTab(id: 'p-b', title: 'agent-b', app: 'codex'),
            ],
          ),
        );
        final repo = FakeTerminalRepository.callback(
          (_, _, _) => connectGate.future,
        );
        final workspace = TerminalWorkspaceController(repo);
        workspace.setAutoResize(true);
        addTearDown(workspace.dispose);

        final events = <String>[];
        workspace.setTabCloseHooks(
          onStarted: (node, tab) => events.add('started:$node:$tab'),
          onRolledBack: (node, tab) => events.add('rollback:$node:$tab'),
        );

        final future = workspace.closeAgentTab(laptopHost, 'p-a');

        // Tombstone is armed immediately before the SSH dial completes, and the
        // background cold-start connect forces keepSize: true even when
        // autoResize is enabled.
        expect(events, ['started:laptop:p-a']);
        expect(repo.connectCalls, hasLength(1));
        expect(repo.connectCalls.single.keepSize, isTrue);

        connectGate.complete(auxSession);
        expect(await future, isTrue);
        await pumpEventQueue();

        expect(auxSession.tabActionCalls, hasLength(1));
        expect(auxSession.tabActionCalls.single.action, TerminalTabAction.close);
        expect(auxSession.tabActionCalls.single.id, 'p-a');
        expect(auxSession.closeCount, 0);
        expect(auxSession.focusCalls, 0);
        expect(workspace.sessions, hasLength(1));
        expect(workspace.sessions.single.isConnected, isTrue);
        expect(events.last, 'started:laptop:p-a');

        // Tapping into tab B on the same node reuses the exact same warm
        // session with no second SSH connect.
        final reopened = workspace.open(laptopHost);
        expect(reopened, same(workspace.sessions.single));
        expect(reopened.isConnected, isTrue);
        await reopened.connect();
        expect(repo.connectCalls, hasLength(1));
      },
    );

    test(
      'cold-start closeAgentTab closing the last tab removes the session cleanly',
      () async {
        final auxSession = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'p-only',
                title: 'agent-only',
                app: 'claude',
                active: true,
              ),
            ],
          ),
        );
        final repo = FakeTerminalRepository.callback((_, _, _) => auxSession);
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        expect(await workspace.closeAgentTab(laptopHost, 'p-only'), isTrue);
        await pumpEventQueue();

        expect(repo.connectCalls, hasLength(1));
        expect(workspace.sessions, isEmpty);
        expect(auxSession.closeCount, 1);
      },
    );

    test(
      'cold-start closeAgentTab removes failed session and rolls back tombstone when connect fails',
      () async {
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.callback(
            (_, _, _) =>
                Future<SshTerminalSession>.error(StateError('dial failed')),
          ),
        );
        addTearDown(workspace.dispose);

        final rolledBack = <(String, String)>[];
        workspace.setTabCloseHooks(
          onRolledBack: (node, tab) => rolledBack.add((node, tab)),
        );

        expect(await workspace.closeAgentTab(laptopHost, 'p-1'), isFalse);
        await pumpEventQueue();
        expect(workspace.sessions, isEmpty);
        expect(rolledBack, [('laptop', 'p-1')]);
      },
    );

    test(
      'cold-start closeAgentTab rolls back tombstone and does not fire onLastTabCloseRolledBack when closeTab fails or session lacks SshSessionAux',
      () async {
        // 1. tabAction returns null (refused)
        {
          final auxSession = ControllableAuxSession(
            state: const TermState(
              muxer: 'herdr',
              tabs: [TerminalTab(id: 'p-1', title: 'agent-1', active: true)],
            ),
            refuseTabActions: true,
          );
          final workspace = TerminalWorkspaceController(
            FakeTerminalRepository.callback((_, _, _) => auxSession),
          );
          addTearDown(workspace.dispose);
          final rolledBack = <(String, String)>[];
          final lastTabRolledBack = <TerminalSessionController>[];
          workspace.setTabCloseHooks(
            onRolledBack: (node, tab) => rolledBack.add((node, tab)),
            onLastTabCloseRolledBack: lastTabRolledBack.add,
          );
          expect(await workspace.closeAgentTab(laptopHost, 'p-1'), isFalse);
          expect(rolledBack, contains(('laptop', 'p-1')));
          expect(lastTabRolledBack, isEmpty);
        }

        // 2. tabAction throws
        {
          final auxSession = ControllableAuxSession(
            state: const TermState(
              muxer: 'herdr',
              tabs: [TerminalTab(id: 'p-1', title: 'agent-1', active: true)],
            ),
            failTabActions: true,
          );
          final workspace = TerminalWorkspaceController(
            FakeTerminalRepository.callback((_, _, _) => auxSession),
          );
          addTearDown(workspace.dispose);
          final rolledBack = <(String, String)>[];
          final lastTabRolledBack = <TerminalSessionController>[];
          workspace.setTabCloseHooks(
            onRolledBack: (node, tab) => rolledBack.add((node, tab)),
            onLastTabCloseRolledBack: lastTabRolledBack.add,
          );
          expect(await workspace.closeAgentTab(laptopHost, 'p-1'), isFalse);
          expect(rolledBack, contains(('laptop', 'p-1')));
          expect(lastTabRolledBack, isEmpty);
        }

        // 3. session does not implement SshSessionAux
        {
          final plainSession = FakeTerminalSession();
          final workspace = TerminalWorkspaceController(
            FakeTerminalRepository.callback((_, _, _) => plainSession),
          );
          addTearDown(workspace.dispose);
          final rolledBack = <(String, String)>[];
          workspace.setTabCloseHooks(
            onRolledBack: (node, tab) => rolledBack.add((node, tab)),
          );
          expect(await workspace.closeAgentTab(laptopHost, 'p-1'), isFalse);
          expect(rolledBack, [('laptop', 'p-1')]);
        }
      },
    );

    test('open(activate: false) preserves the existing activeSession', () {
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.completing(),
      );
      addTearDown(workspace.dispose);

      final first = workspace.open(buildHost('first'));
      final second = workspace.open(laptopHost, activate: false);

      expect(workspace.sessions, [first, second]);
      expect(workspace.activeSession, same(first));
    });

    test(
      'cold-start closeAgentTab does not yank session if user opens/activates it while connect is in flight and connect fails',
      () async {
        final connectGate = Completer<SshTerminalSession>();
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.callback((_, _, _) => connectGate.future),
        );
        addTearDown(workspace.dispose);

        final rolledBack = <(String, String)>[];
        workspace.setTabCloseHooks(
          onRolledBack: (node, tab) => rolledBack.add((node, tab)),
        );

        final closeFuture = workspace.closeAgentTab(laptopHost, 'p-1');
        expect(workspace.sessions, hasLength(1));

        // User navigates into the node while cold-start connect is in flight.
        final opened = workspace.open(laptopHost);
        expect(opened, same(workspace.sessions.single));

        // Now connect fails: closeAgentTab rolls back the tombstone and returns
        // false, but leaves the session intact for TerminalPage's Retry UI.
        connectGate.completeError(StateError('dial failed'));
        expect(await closeFuture, isFalse);
        await pumpEventQueue();

        expect(rolledBack, [('laptop', 'p-1')]);
        expect(workspace.sessions, [opened]);
        expect(opened.status, TerminalConnectionStatus.failed);
      },
    );

    test(
      'concurrent closeAgentTab calls on a stale session deduplicate disconnect+reconnect and both succeed',
      () async {
        final staleAux = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'p-a', title: 'agent-a', active: true),
              TerminalTab(id: 'p-b', title: 'agent-b'),
              TerminalTab(id: 'p-c', title: 'agent-c'),
            ],
          ),
        );
        final freshAux = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'p-a', title: 'agent-a', active: true),
              TerminalTab(id: 'p-b', title: 'agent-b'),
              TerminalTab(id: 'p-c', title: 'agent-c'),
            ],
          ),
        );
        final reconnectGate = Completer<SshTerminalSession>();
        var connectCount = 0;
        final repo = FakeTerminalRepository.callback(
          (_, _, _) {
            connectCount += 1;
            if (connectCount == 1) {
              return staleAux;
            }
            return reconnectGate.future;
          },
        );
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        final session = workspace.open(laptopHost);
        await session.connect();
        await pumpEventQueue();
        expect(session.isConnected, isTrue);
        expect(session.isSessionAlive, isTrue);

        // Simulate a dead OS-suspended transport while status is still connected.
        staleAux.alive = false;
        expect(session.isConnected, isTrue);
        expect(session.isSessionAlive, isFalse);

        final f1 = workspace.closeAgentTab(laptopHost, 'p-a');
        final f2 = workspace.closeAgentTab(laptopHost, 'p-b');
        await pumpEventQueue();

        // Only one reconnect dial is issued despite two concurrent closes.
        expect(repo.connectCalls, hasLength(2));
        expect(staleAux.closeCount, 1);

        reconnectGate.complete(freshAux);
        final results = await Future.wait([f1, f2]);
        expect(results, [true, true]);
        expect(repo.connectCalls, hasLength(2));
        expect(
          freshAux.tabActionCalls.map((call) => call.id),
          unorderedEquals(['p-a', 'p-b']),
        );
      },
    );
  });

  group('stale hostKey refresh', () {
    const freshKey = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFreshWokenHostKey';
    const rotatedKey = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIRotatedHostKey';

    test(
      'reused session adopts non-empty hostKey from open() after failed connect',
      () async {
        final seenHostKeys = <String>[];
        final repo = FakeTerminalRepository.callback((host, _, callIndex) {
          seenHostKeys.add(host.hostKey);
          if (callIndex == 0) {
            throw const AppFailure('Could not connect: host key rejected');
          }
          return FakeTerminalSession();
        });
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        final sleepingTarget = buildHost('now-box').copyWith(hostKey: '');
        final first = workspace.open(sleepingTarget);
        await first.connect();
        expect(first.status, TerminalConnectionStatus.failed);
        expect(seenHostKeys, ['']);

        final wokenTarget = sleepingTarget.copyWith(hostKey: freshKey);
        final reused = workspace.open(wokenTarget);
        expect(reused, same(first));

        await reused.connect();
        expect(reused.status, TerminalConnectionStatus.connected);
        expect(seenHostKeys, ['', freshKey]);
      },
    );

    test(
      'reconnect and reconnectOnUserIntent use hostKey pushed via syncRoomNodes',
      () async {
        final seenHostKeys = <String>[];
        final repo = FakeTerminalRepository.callback((host, _, callIndex) {
          seenHostKeys.add(host.hostKey);
          if (callIndex == 0) {
            throw const AppFailure('Could not connect: host key rejected');
          }
          return FakeTerminalSession();
        });
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        final target = RoomTarget(
          id: roomNodeHostId('now-box'),
          name: 'now-box',
          host: 'now-box.tunn',
          port: 22,
          privateKey: 'key',
        );
        final session = workspace.open(target);
        await session.connect();
        expect(session.status, TerminalConnectionStatus.failed);
        expect(seenHostKeys, ['']);

        workspace.syncRoomNodes([
          const RoomNode(
            name: 'now-box',
            status: NodeStatus.online,
            hostKey: freshKey,
          ),
        ]);

        expect(session.reconnectOnUserIntent(allowFailed: true), isTrue);
        await pumpEventQueue();
        expect(session.status, TerminalConnectionStatus.connected);
        expect(seenHostKeys, ['', freshKey]);
      },
    );

    test(
      'already-pinned live session does not silently adopt a rotated hostKey',
      () async {
        final seenHostKeys = <String>[];
        final repo = FakeTerminalRepository.callback((host, _, _) {
          seenHostKeys.add(host.hostKey);
          return FakeTerminalSession();
        });
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        final pinnedTarget = buildHost('now-box').copyWith(hostKey: freshKey);
        final session = workspace.open(pinnedTarget);
        await session.connect();
        expect(session.status, TerminalConnectionStatus.connected);

        final rotatedTarget = pinnedTarget.copyWith(hostKey: rotatedKey);
        final reused = workspace.open(rotatedTarget);
        expect(reused, same(session));
        expect(reused.host.hostKey, freshKey);

        await reused.reconnect();
        expect(seenHostKeys, [freshKey, freshKey]);
      },
    );
  });

  group('hidden terminal visibility and background-only guards', () {
    test(
      'close() skips notifyFocus when TerminalPage is hidden or newly exposed activeSession is background-only, and focuses when visible',
      () async {
        var terminalVisible = false;
        final auxA = ControllableAuxSession(state: const TermState(cwd: '/a'));
        final auxB = ControllableAuxSession(state: const TermState(cwd: '/b'));
        final auxBg = ControllableAuxSession(state: const TermState(cwd: '/bg'));
        final auxC = ControllableAuxSession(state: const TermState(cwd: '/c'));

        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.callback((host, _, _) {
            switch (host.id) {
              case 'node-a':
                return auxA;
              case 'node-b':
                return auxB;
              case 'node-bg':
                return auxBg;
              default:
                return auxC;
            }
          }),
          isTerminalVisible: () => terminalVisible,
        );
        addTearDown(workspace.dispose);

        final sessionA = workspace.open(buildHost('node-a'));
        final sessionB = workspace.open(buildHost('node-b'));
        await sessionA.connect();
        await sessionB.connect();
        await pumpEventQueue();
        sessionB.notifyBlur();
        final focusABefore = auxA.focusCalls;

        // Hidden terminal: closing active sessionB must NOT focus sessionA.
        await workspace.close(sessionB);
        await pumpEventQueue();
        expect(workspace.activeSession, same(sessionA));
        expect(auxA.focusCalls, focusABefore);

        // Visible terminal: closing active sessionA when the next exposed
        // session is background-only must NOT focus the background-only session.
        terminalVisible = true;
        final sessionBg = workspace.open(buildHost('node-bg'), activate: false);
        await sessionBg.connect(forceKeepSize: true);
        await pumpEventQueue();
        final focusBgBefore = auxBg.focusCalls;

        await workspace.close(sessionA);
        await pumpEventQueue();
        expect(workspace.activeSession, same(sessionBg));
        expect(auxBg.focusCalls, focusBgBefore);

        // Visible terminal with two normal sessions: closing active DOES focus
        // the newly exposed normal session.
        final sessionC = workspace.open(buildHost('node-c'));
        await sessionC.connect();
        await pumpEventQueue();
        // Activate sessionBg so it is no longer background-only, then re-open
        // a normal active session and close it.
        workspace.activate(sessionBg);
        await pumpEventQueue();
        final focusBgAfterActivate = auxBg.focusCalls;
        workspace.activate(sessionC);
        await pumpEventQueue();

        await workspace.close(sessionC);
        await pumpEventQueue();
        expect(workspace.activeSession, same(sessionBg));
        expect(auxBg.focusCalls, focusBgAfterActivate + 1);
      },
    );

    test(
      'handleAppResumed(isTerminalVisible: false) passes isActive: false to all sessions (no focus/resize on alive, parks disconnected, silently reconnects dead connected)',
      () async {
        final aliveAux = ControllableAuxSession(
          state: const TermState(muxer: 'rex', cwd: '/alive'),
        );
        final deadInitial = ControllableAuxSession(
          state: const TermState(muxer: 'rex', cwd: '/dead'),
        );
        final deadFresh = ControllableAuxSession(
          state: const TermState(muxer: 'rex', cwd: '/dead'),
        );
        final discInitial = ControllableAuxSession(
          state: const TermState(muxer: 'rex', cwd: '/disc'),
        );
        var deadAttempts = 0;
        var discAttempts = 0;

        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.callback((host, _, _) {
            switch (host.id) {
              case 'alive':
                return aliveAux;
              case 'dead':
                deadAttempts += 1;
                return deadAttempts == 1 ? deadInitial : deadFresh;
              default:
                discAttempts += 1;
                return discInitial;
            }
          }),
          inactiveResumeHeadStart: Duration.zero,
        );
        workspace.setAutoResize(true);
        addTearDown(workspace.dispose);

        final alive = workspace.open(buildHost('alive'));
        final dead = workspace.open(buildHost('dead'));
        final disc = workspace.open(buildHost('disc'));
        await alive.connect();
        await dead.connect();
        await disc.connect();
        workspace.activate(alive);
        await pumpEventQueue();

        // Simulate app paused + hidden terminal.
        workspace.handleAppPaused();
        await discInitial.close();
        await pumpEventQueue();
        deadInitial.alive = false;
        aliveAux.resizes.clear();
        final aliveFocusBefore = aliveAux.focusCalls;

        await workspace.handleAppResumed(isTerminalVisible: false);
        await pumpEventQueue();

        expect(aliveAux.focusCalls, aliveFocusBefore);
        expect(aliveAux.resizes, isEmpty);
        expect(discAttempts, 1);
        expect(disc.status, TerminalConnectionStatus.disconnected);
        expect(deadAttempts, 2);
        expect(dead.status, TerminalConnectionStatus.connected);
        expect(deadFresh.focusCalls, 0);
      },
    );
  });
}
