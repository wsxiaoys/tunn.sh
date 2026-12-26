import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';

import '../../app/app_shell_test_support.dart';
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

void main() {
  setUp(() {
    addTearDown(installNoopWakelock());
  });

  group('TerminalSessionController last-tab close', () {
    test(
      'closing the last tab with empty TermState reply sets lastTabClosed, disconnects, and does not auto-reconnect',
      () {
        fakeAsync((fake) {
          final session = ControllableAuxSession(
            holdTabActions: true,
            state: const TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [TerminalTab(id: 't1', title: 'only', active: true)],
            ),
          );
          final repo = FakeTerminalRepository.counting((_) => session);
          final controller = TerminalSessionController(
            host: buildHost('node-a'),
            repository: repo,
            reconnectInitialDelay: const Duration(milliseconds: 100),
          );
          addTearDown(controller.dispose);

          unawaited(controller.connect());
          fake.flushMicrotasks();
          expect(controller.isConnected, isTrue);
          expect(controller.tabs, hasLength(1));

          bool? closeResult;
          unawaited(controller.closeTab('t1').then((v) => closeResult = v));
          fake.flushMicrotasks();

          // Optimistic exit fires BEFORE the reply, without disconnecting.
          expect(closeResult, isNull);
          expect(controller.lastTabClosed, isTrue);
          expect(controller.isLastTabCloseConfirmed, isFalse);
          expect(controller.shouldConnect, isFalse);
          expect(controller.isConnected, isTrue);
          expect(controller.status, TerminalConnectionStatus.connected);
          expect(controller.tabs, isEmpty);

          // Release reply with empty tab list.
          session.releaseNextTabAction(
            overrideState: const TermState(cwd: '/home/dev', muxer: 'herdr'),
          );
          fake.flushMicrotasks();

          expect(closeResult, isTrue);
          expect(controller.lastTabClosed, isTrue);
          expect(controller.isLastTabCloseConfirmed, isTrue);
          expect(controller.status, TerminalConnectionStatus.disconnected);
          expect(controller.isReconnecting, isFalse);
          expect(controller.shouldConnect, isFalse);

          // Even if session.done fires afterward and time elapses, no reconnect.
          session.triggerDrop();
          fake.elapse(const Duration(seconds: 10));
          expect(repo.connectCount, 1);
          expect(controller.isReconnecting, isFalse);

          // App resume also must not reconnect.
          unawaited(controller.handleAppResumed());
          fake.elapse(const Duration(seconds: 5));
          expect(repo.connectCount, 1);
          expect(controller.isReconnecting, isFalse);
        });
      },
    );

    test(
      'closing the last tab when session.done fires in flight sets lastTabClosed and does not auto-reconnect',
      () {
        fakeAsync((fake) {
          final events = <TerminalEvent>[];
          final session = ControllableAuxSession(
            holdTabActions: true,
            state: const TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [TerminalTab(id: 't1', title: 'only', active: true)],
            ),
          );
          final repo = FakeTerminalRepository.counting((_) => session);
          final controller = TerminalSessionController(
            host: buildHost('node-a'),
            repository: repo,
            reconnectInitialDelay: const Duration(milliseconds: 100),
            eventSink: events.add,
          );
          addTearDown(controller.dispose);

          unawaited(controller.connect());
          fake.flushMicrotasks();
          expect(controller.isConnected, isTrue);
          expect(controller.tabs, hasLength(1));

          // Start closing the last tab; tabAction is still in flight.
          unawaited(controller.closeTab('t1'));
          fake.flushMicrotasks();

          // Remote muxer exits and closes the SSH session before replying.
          session.triggerDrop();
          fake.flushMicrotasks();

          expect(controller.lastTabClosed, isTrue);
          expect(controller.status, TerminalConnectionStatus.disconnected);
          expect(controller.isReconnecting, isFalse);
          expect(
            events.any(
              (e) =>
                  e.kind == 'status' &&
                  e.fields['to'] == 'disconnected' &&
                  e.fields['reason'] == 'last_tab_closed',
            ),
            isTrue,
          );

          // Let the in-flight tabAction settle later and advance timers.
          session.releaseNextTabAction(refuse: true);
          fake.elapse(const Duration(seconds: 10));
          expect(repo.connectCount, 1);
          expect(controller.isReconnecting, isFalse);
          expect(controller.lastTabClosed, isTrue);

          unawaited(controller.handleAppResumed());
          fake.elapse(const Duration(seconds: 5));
          expect(repo.connectCount, 1);
        });
      },
    );

    test(
      'closing the last tab when a stream error fires in flight sets lastTabClosed and does not auto-reconnect',
      () {
        fakeAsync((fake) {
          final session = ControllableAuxSession(
            holdTabActions: true,
            state: const TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [TerminalTab(id: 't1', title: 'only', active: true)],
            ),
          );
          final repo = FakeTerminalRepository.counting((_) => session);
          final controller = TerminalSessionController(
            host: buildHost('node-a'),
            repository: repo,
            reconnectInitialDelay: const Duration(milliseconds: 100),
          );
          addTearDown(controller.dispose);

          unawaited(controller.connect());
          fake.flushMicrotasks();
          expect(controller.isConnected, isTrue);

          unawaited(controller.closeTab('t1'));
          fake.flushMicrotasks();

          // Stream errors while closeTab is still in flight.
          session.emitStdoutError(StateError('EOF'));
          fake.flushMicrotasks();

          expect(controller.lastTabClosed, isTrue);
          expect(controller.status, TerminalConnectionStatus.disconnected);
          expect(controller.isReconnecting, isFalse);

          fake.elapse(const Duration(seconds: 10));
          expect(repo.connectCount, 1);
          expect(controller.isReconnecting, isFalse);
        });
      },
    );

    test(
      'refused closeTab on the last tab rolls back, keeps lastTabClosed false, and stays connected',
      () {
        fakeAsync((fake) {
          final session = ControllableAuxSession(
            holdTabActions: true,
            state: const TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [TerminalTab(id: 't1', title: 'only', active: true)],
            ),
          );
          final repo = FakeTerminalRepository.counting((_) => session);
          String? failureAtRollback;
          final controller = TerminalSessionController(
            host: buildHost('node-a'),
            repository: repo,
            onLastTabCloseRolledBack: () {
              // Captured synchronously before the post-refusal reconcile poll
              // clears tabActionFailure.
              failureAtRollback = 'observed';
            },
          );
          addTearDown(controller.dispose);
          String? observedFailure;
          controller.addListener(() {
            observedFailure ??= controller.tabActionFailure;
          });

          unawaited(controller.connect());
          fake.flushMicrotasks();
          expect(controller.tabs, hasLength(1));

          bool? closeResult;
          unawaited(controller.closeTab('t1').then((v) => closeResult = v));
          fake.flushMicrotasks();

          // Optimistically removed and marked lastTabClosed while in flight.
          expect(controller.tabs, isEmpty);
          expect(controller.lastTabClosed, isTrue);
          expect(controller.isLastTabCloseConfirmed, isFalse);
          expect(controller.isConnected, isTrue);

          // Node refuses the close while staying connected.
          session.releaseNextTabAction(refuse: true);
          fake.flushMicrotasks();

          expect(closeResult, isFalse);
          expect(controller.lastTabClosed, isFalse);
          expect(controller.isLastTabCloseConfirmed, isFalse);
          expect(controller.isConnected, isTrue);
          expect(controller.tabs.map((t) => t.id), ['t1']);
          expect(failureAtRollback, 'observed');
          expect(observedFailure, 'Could not close tab.');

          // Auto-reconnect was re-enabled on rollback: a genuine stream error
          // later still schedules reconnect.
          session.emitStdoutError(Exception('stream reset'));
          fake.flushMicrotasks();
          expect(controller.isReconnecting, isTrue);
        });
      },
    );

    test('closing a non-last tab keeps lastTabClosed false', () {
      fakeAsync((fake) {
        final session = ControllableAuxSession(
          holdTabActions: true,
          applyTabActionOnRelease: true,
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 't1', title: 'one', active: true),
              TerminalTab(id: 't2', title: 'two'),
            ],
          ),
        );
        final repo = FakeTerminalRepository.counting((_) => session);
        final controller = TerminalSessionController(
          host: buildHost('node-a'),
          repository: repo,
        );
        addTearDown(controller.dispose);

        unawaited(controller.connect());
        fake.flushMicrotasks();
        expect(controller.tabs, hasLength(2));

        bool? closeResult;
        unawaited(controller.closeTab('t1').then((v) => closeResult = v));
        fake.flushMicrotasks();

        session.releaseNextTabAction();
        fake.flushMicrotasks();

        expect(closeResult, isTrue);
        expect(controller.lastTabClosed, isFalse);
        expect(controller.isConnected, isTrue);
        expect(controller.tabs.map((t) => t.id), ['t2']);
      });
    });

    test(
      'unexpected stream error (not closing last tab) still schedules auto-reconnect',
      () async {
        final fake = FakeAsync();
        final first = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 't1', title: 'only', active: true)],
          ),
        );
        final second = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 't1', title: 'only', active: true)],
          ),
        );
        final repo = FakeTerminalRepository.counting(
          (count) => count == 0 ? first : second,
        );
        final controller = fake.run(
          (_) => TerminalSessionController(
            host: buildHost('node-a'),
            repository: repo,
            reconnectInitialDelay: const Duration(milliseconds: 50),
          ),
        );
        addTearDown(() => fake.run((_) => controller.dispose()));

        fake.run((_) => unawaited(controller.connect()));
        await pumpFakeMicrotasks(fake);
        expect(controller.isConnected, isTrue);

        fake.run((_) => first.emitStdoutError(Exception('stream reset')));
        await pumpFakeMicrotasks(fake);

        expect(controller.lastTabClosed, isFalse);
        expect(controller.status, TerminalConnectionStatus.failed);
        expect(controller.isReconnecting, isTrue);

        fake.run((async) => async.elapse(const Duration(milliseconds: 50)));
        await pumpFakeMicrotasks(fake);
        expect(repo.connectCount, 2);
        expect(controller.isConnected, isTrue);
      },
    );

    test(
      'rapidly closing 2 tabs in sequence sets lastTabClosed cleanly on empty final reply',
      () {
        fakeAsync((fake) {
          final session = ControllableAuxSession(
            holdTabActions: true,
            applyTabActionOnRelease: true,
            state: const TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [
                TerminalTab(id: 't1', title: 'one', active: true),
                TerminalTab(id: 't2', title: 'two'),
              ],
            ),
          );
          final repo = FakeTerminalRepository.counting((_) => session);
          final controller = TerminalSessionController(
            host: buildHost('node-a'),
            repository: repo,
            reconnectInitialDelay: const Duration(milliseconds: 100),
          );
          addTearDown(controller.dispose);

          unawaited(controller.connect());
          fake.flushMicrotasks();
          expect(controller.tabs, hasLength(2));

          bool? firstResult;
          bool? secondResult;
          unawaited(controller.closeTab('t1').then((v) => firstResult = v));
          unawaited(controller.closeTab('t2').then((v) => secondResult = v));
          fake.flushMicrotasks();

          // Release first reply (still 1 tab left on server), then second (0 tabs).
          // Because closeTab('t2') already emptied the optimistic tab list,
          // lastTabClosed is true optimistically while still connected.
          session.releaseNextTabAction();
          fake.flushMicrotasks();
          expect(firstResult, isTrue);
          expect(controller.lastTabClosed, isTrue);
          expect(controller.isLastTabCloseConfirmed, isFalse);
          expect(controller.isConnected, isTrue);

          session.releaseNextTabAction();
          fake.flushMicrotasks();
          expect(secondResult, isTrue);
          expect(controller.lastTabClosed, isTrue);
          expect(controller.isLastTabCloseConfirmed, isTrue);
          expect(controller.status, TerminalConnectionStatus.disconnected);
          expect(controller.isReconnecting, isFalse);

          fake.elapse(const Duration(seconds: 5));
          expect(repo.connectCount, 1);
        });
      },
    );

    test(
      'closing last tab with latched Ctrl modifier and immediate workspace.close while session.close is pending does not throw',
      () async {
        final closeGate = Completer<void>();
        final session = ControllableAuxSession(
          closeGate: closeGate,
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 't1', title: 'only', active: true)],
          ),
        );
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(session),
        );
        addTearDown(workspace.dispose);

        final host = buildHost('node-a');
        final controller = workspace.open(host);
        await controller.connect();
        controller.keyboard.ctrl = true;
        expect(controller.keyboard.ctrl, isTrue);

        // Defer automatic close slightly, then close last tab and immediately
        // trigger workspace.close while session.close() is still pending.
        workspace.deferCloseUntil(controller, Completer<void>().future);
        await controller.closeTab('t1');
        expect(controller.lastTabClosed, isTrue);

        final closeFuture = workspace.close(controller);
        // Release the underlying SSH close gate after disposal starts.
        await Future<void>.delayed(Duration.zero);
        closeGate.complete();
        await closeFuture;

        expect(workspace.sessions, isEmpty);
      },
    );
  });

  group('TerminalOverlayState', () {
    test('lastTabClosed resolves to TerminalOverlayLive', () {
      fakeAsync((fake) {
        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 't1', title: 'only', active: true)],
          ),
        );
        final controller = TerminalSessionController(
          host: buildHost('node-a'),
          repository: FakeTerminalRepository.immediate(session),
        );
        addTearDown(controller.dispose);

        unawaited(controller.connect());
        fake.flushMicrotasks();

        unawaited(controller.closeTab('t1'));
        fake.flushMicrotasks();

        expect(controller.lastTabClosed, isTrue);
        expect(controller.status, TerminalConnectionStatus.disconnected);
        expect(
          resolveTerminalOverlayState(controller),
          isA<TerminalOverlayLive>(),
        );
      });
    });
  });

  group('TerminalWorkspaceController', () {
    test(
      'open(host) replaces a lastTabClosed session with a fresh idle session',
      () {
        fakeAsync((fake) {
          final session = ControllableAuxSession(
            state: const TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [TerminalTab(id: 't1', title: 'only', active: true)],
            ),
          );
          final workspace = TerminalWorkspaceController(
            FakeTerminalRepository.immediate(session),
          );
          addTearDown(workspace.dispose);

          final host = buildHost('node-a');
          final first = workspace.open(host);
          unawaited(first.connect());
          fake.flushMicrotasks();

          // Keep `first` in workspace as if a popping route deferred its close.
          workspace.deferCloseUntil(first, Completer<void>().future);
          unawaited(first.closeTab('t1'));
          fake.flushMicrotasks();
          expect(first.lastTabClosed, isTrue);
          expect(workspace.sessions, [first]);

          final reopened = workspace.open(host);
          fake.flushMicrotasks();

          expect(identical(reopened, first), isFalse);
          expect(reopened.status, TerminalConnectionStatus.idle);
          expect(reopened.lastTabClosed, isFalse);
          expect(workspace.sessions, [reopened]);
          expect(workspace.activeSession, same(reopened));
        });
      },
    );

    test(
      'open(host) does not dispose a session whose last-tab close RPC is still in flight',
      () {
        fakeAsync((fake) {
          final session = ControllableAuxSession(
            holdTabActions: true,
            state: const TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [TerminalTab(id: 't1', title: 'only', active: true)],
            ),
          );
          final workspace = TerminalWorkspaceController(
            FakeTerminalRepository.immediate(session),
          );
          addTearDown(workspace.dispose);

          final host = buildHost('node-a');
          final first = workspace.open(host);
          unawaited(first.connect());
          fake.flushMicrotasks();

          unawaited(first.closeTab('t1'));
          fake.flushMicrotasks();
          expect(first.lastTabClosed, isTrue);
          expect(first.isLastTabCloseConfirmed, isFalse);
          expect(first.isConnected, isTrue);

          // Re-opening while the close RPC is still in flight keeps `first`
          // alive so settlement / refusal rollback can still complete.
          final reopened = workspace.open(host);
          fake.flushMicrotasks();
          expect(identical(reopened, first), isTrue);
          expect(first.isConnected, isTrue);
          expect(workspace.sessions, [first]);

          // Once the close RPC confirms, the workspace closes the session.
          session.releaseNextTabAction(
            overrideState: const TermState(cwd: '/home/dev', muxer: 'herdr'),
          );
          fake.flushMicrotasks();
          expect(first.isLastTabCloseConfirmed, isTrue);
          expect(workspace.sessions, isEmpty);
        });
      },
    );
  });

  group('TerminalPage & AppShell exit on last tab close', () {
    testWidgets(
      'closing the last tab from the tab selector pops sheet and TerminalPage back to previous route without reconnecting',
      (tester) async {
        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();

        final sessions = <ControllableAuxSession>[];
        final repo = FakeTerminalRepository.counting((count) {
          final s = ControllableAuxSession(
            state: TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [TerminalTab(id: 't$count', title: 'shell', active: true)],
            ),
          );
          sessions.add(s);
          return s;
        });
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        final host = buildHost('node-a');

        await tester.pumpWidget(
          MaterialApp(
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    key: const Key('open-terminal'),
                    onPressed: () {
                      workspace.open(host);
                      unawaited(
                        Navigator.of(context).push(
                          MaterialPageRoute<void>(
                            builder: (_) => TerminalPage(
                              workspace: workspace,
                              themeController: theme,
                              sftpRepository: NoNetworkSftpRepository(),
                            ),
                          ),
                        ),
                      );
                    },
                    child: const Text('Rooms Home'),
                  ),
                ),
              ),
            ),
          ),
        );

        // Open TerminalPage from Rooms Home.
        await tester.tap(find.byKey(const Key('open-terminal')));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(repo.connectCount, 1);

        // Open the tab selector sheet and close the last tab.
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalTabSelectorKey), findsOneWidget);

        await tester.tap(find.byKey(terminalTabCloseKey('t0')));
        await tester.pumpAndSettle();

        // Both the sheet and TerminalPage popped back to Rooms Home.
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('Rooms Home'), findsOneWidget);
        expect(workspace.sessions, isEmpty);
        expect(repo.connectCount, 1);

        // Re-opening the same node starts a fresh session.
        await tester.tap(find.byKey(const Key('open-terminal')));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(repo.connectCount, 2);
        expect(workspace.activeSession?.isConnected, isTrue);
        expect(workspace.activeSession?.lastTabClosed, isFalse);
      },
    );

    testWidgets(
      'closing the last tab with another node session open returns to previous route instead of switching nodes',
      (tester) async {
        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();

        final hostA = buildHost('node-a');
        final hostB = buildHost('node-b');
        final sessionA = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 'a1', title: 'alpha', active: true)],
          ),
        );
        final sessionB = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 'b1', title: 'beta', active: true)],
          ),
        );
        final repo = FakeTerminalRepository.mapped({
          hostA.id: sessionA,
          hostB.id: sessionB,
        });
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        // Pre-open node-b in the workspace.
        final ctrlB = workspace.open(hostB);
        await tester.runAsync(ctrlB.connect);

        await tester.pumpWidget(
          MaterialApp(
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    key: const Key('open-node-a'),
                    onPressed: () {
                      workspace.open(hostA);
                      unawaited(
                        Navigator.of(context).push(
                          MaterialPageRoute<void>(
                            builder: (_) => TerminalPage(
                              workspace: workspace,
                              themeController: theme,
                              sftpRepository: NoNetworkSftpRepository(),
                            ),
                          ),
                        ),
                      );
                    },
                    child: const Text('Rooms Home'),
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.byKey(const Key('open-node-a')));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(workspace.sessions, hasLength(2));
        expect(workspace.activeSession?.host.id, hostA.id);

        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabCloseKey('a1')));
        await tester.pumpAndSettle();

        // Returned to Rooms Home; node-a removed, node-b remains intact.
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('Rooms Home'), findsOneWidget);
        expect(workspace.sessions, [ctrlB]);
        expect(ctrlB.isConnected, isTrue);
      },
    );

    testWidgets(
      'AppShell returns to Rooms when closing the last tab and starts fresh on reopen',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        var connectCalls = 0;
        final terminalRepo = FakeTerminalRepository.callback((
          host,
          initialTabId,
          index,
        ) {
          connectCalls += 1;
          return ControllableAuxSession(
            state: TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [
                TerminalTab(id: 'tab-$index', title: 'shell', active: true),
              ],
            ),
          );
        });

        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
          ),
        );
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          client,
        );
        addTearDown(roomController.dispose);
        final inboxRepo = KvInboxRepository(MemoryKvStore());

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            terminalRepository: terminalRepo,
            inboxRepository: inboxRepo,
            clock: () => DateTime.utc(2026, 12, 15, 10),
          ),
        );
        await settleAppShell(tester, frames: 15);

        // Switch to Rooms tab and open laptop.
        await tester.tap(find.text('Room'));
        await settleAppShell(tester, frames: 10);
        await tester.tap(find.text('laptop'));
        await settleAppShell(tester, frames: 15);

        expect(find.byType(TerminalPage), findsOneWidget);
        expect(connectCalls, 1);

        // Open tab selector and close the only tab.
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabCloseKey('tab-0')));
        await tester.pumpAndSettle();

        // Back on Room screen; no auto-reconnect.
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('laptop'), findsOneWidget);
        expect(connectCalls, 1);

        // Re-open laptop -> starts a fresh connection.
        await tester.tap(find.text('laptop'));
        await settleAppShell(tester, frames: 15);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(connectCalls, 2);
      },
    );

    testWidgets(
      'popping TerminalPage manually while closeTab is in flight still removes and disposes the session when closeTab succeeds',
      (tester) async {
        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();

        final session = ControllableAuxSession(
          holdTabActions: true,
          applyTabActionOnRelease: true,
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 't1', title: 'only', active: true)],
          ),
        );
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(session),
        );
        addTearDown(workspace.dispose);

        final host = buildHost('node-a');

        await tester.pumpWidget(
          MaterialApp(
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    key: const Key('open-terminal'),
                    onPressed: () {
                      workspace.open(host);
                      unawaited(
                        Navigator.of(context).push(
                          MaterialPageRoute<void>(
                            builder: (_) => TerminalPage(
                              workspace: workspace,
                              themeController: theme,
                              sftpRepository: NoNetworkSftpRepository(),
                            ),
                          ),
                        ),
                      );
                    },
                    child: const Text('Rooms Home'),
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.byKey(const Key('open-terminal')));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(workspace.sessions, hasLength(1));

        final activeController = workspace.activeSession!;
        unawaited(activeController.closeTab('t1'));
        await tester.pump();
        await tester.pumpAndSettle();

        // Optimistic close already popped TerminalPage, while keeping the
        // session alive in the workspace until the close RPC settles.
        expect(find.byType(TerminalPage), findsNothing);
        expect(workspace.sessions, hasLength(1));
        expect(activeController.isConnected, isTrue);

        // Now the in-flight closeTab completes with empty tabs: workspace must
        // automatically remove and dispose the session without leaking it.
        session.releaseNextTabAction();
        await tester.pumpAndSettle();

        expect(activeController.lastTabClosed, isTrue);
        expect(activeController.isLastTabCloseConfirmed, isTrue);
        expect(workspace.sessions, isEmpty);
      },
    );

    testWidgets(
      'closing the last tab from the tab selector pops sheet and TerminalPage immediately before the closeTab reply arrives, then closes session on reply',
      (tester) async {
        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();

        final session = ControllableAuxSession(
          holdTabActions: true,
          applyTabActionOnRelease: true,
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 't0', title: 'shell', active: true)],
          ),
        );
        final repo = FakeTerminalRepository.counting((_) => session);
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        final host = buildHost('node-a');

        await tester.pumpWidget(
          MaterialApp(
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    key: const Key('open-terminal'),
                    onPressed: () {
                      workspace.open(host);
                      unawaited(
                        Navigator.of(context).push(
                          MaterialPageRoute<void>(
                            builder: (_) => TerminalPage(
                              workspace: workspace,
                              themeController: theme,
                              sftpRepository: NoNetworkSftpRepository(),
                            ),
                          ),
                        ),
                      );
                    },
                    child: const Text('Rooms Home'),
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.byKey(const Key('open-terminal')));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsOneWidget);

        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalTabSelectorKey), findsOneWidget);

        // Tap close on the only tab while the closeTab RPC is held.
        await tester.tap(find.byKey(terminalTabCloseKey('t0')));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));

        // Both the sheet and TerminalPage popped BEFORE any RPC reply.
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('Rooms Home'), findsOneWidget);
        // Session stays alive and connected while the close RPC is in flight.
        expect(workspace.sessions, hasLength(1));
        expect(workspace.sessions.single.lastTabClosed, isTrue);
        expect(workspace.sessions.single.isLastTabCloseConfirmed, isFalse);
        expect(workspace.sessions.single.isConnected, isTrue);

        // Releasing the reply confirms teardown and closes the workspace session.
        session.releaseNextTabAction();
        await tester.pumpAndSettle();
        expect(workspace.sessions, isEmpty);
        expect(repo.connectCount, 1);
      },
    );

    testWidgets(
      'AppShell re-pushes TerminalPage with restored tab and failure toast when a held last-tab close is refused',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        var connectCalls = 0;
        late ControllableAuxSession auxSession;
        final terminalRepo = FakeTerminalRepository.callback((
          host,
          initialTabId,
          index,
        ) {
          connectCalls += 1;
          auxSession = ControllableAuxSession(
            holdTabActions: true,
            applyTabActionOnRelease: true,
            state: const TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [TerminalTab(id: 'tab-0', title: 'shell', active: true)],
            ),
          );
          return auxSession;
        });

        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
          ),
        );
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          client,
        );
        addTearDown(roomController.dispose);
        final workspace = TerminalWorkspaceController(terminalRepo);
        addTearDown(workspace.dispose);
        final inboxRepo = KvInboxRepository(MemoryKvStore());

        await tester.pumpWidget(
          buildAppShell(
            roomController: roomController,
            workspaceController: workspace,
            terminalRepository: terminalRepo,
            inboxRepository: inboxRepo,
            clock: () => DateTime.utc(2026, 12, 15, 10),
          ),
        );
        await settleAppShell(tester, frames: 15);

        // Switch to Room tab and open laptop.
        await tester.tap(find.text('Room'));
        await settleAppShell(tester, frames: 10);
        await tester.tap(find.text('laptop'));
        await settleAppShell(tester, frames: 15);

        expect(find.byType(TerminalPage), findsOneWidget);
        expect(connectCalls, 1);
        final sessionCtrl = workspace.activeSession!;

        // Open tab selector and tap close on the only tab (RPC held).
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabCloseKey('tab-0')));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));

        // Sheet and TerminalPage popped optimistically before the RPC settles.
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
        expect(find.byType(TerminalPage), findsNothing);
        expect(workspace.sessions, [sessionCtrl]);
        expect(sessionCtrl.lastTabClosed, isTrue);
        expect(sessionCtrl.isConnected, isTrue);

        // Node refuses the closeTab RPC -> rollback restores TerminalPage,
        // tab list, and shows the failure toast without reconnecting.
        auxSession.releaseNextTabAction(refuse: true);
        await settleAppShell(tester, frames: 15);

        expect(find.byType(TerminalPage), findsOneWidget);
        expect(sessionCtrl.lastTabClosed, isFalse);
        expect(sessionCtrl.isConnected, isTrue);
        expect(sessionCtrl.isReconnecting, isFalse);
        expect(sessionCtrl.tabs.map((t) => t.id), ['tab-0']);
        expect(connectCalls, 1);
        expect(
          find.descendant(
            of: find.byType(TerminalPage),
            matching: find.text('Could not close tab.'),
          ),
          findsOneWidget,
        );
      },
    );
  });
}
