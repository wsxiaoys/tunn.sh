import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

String _terminalText(VtTerminal terminal) {
  final buffer = StringBuffer();
  for (var row = 0; row < terminal.rows; row++) {
    for (var col = 0; col < terminal.cols; col++) {
      final text = terminal.gridRef(GridPoint.active(col, row))?.text ?? ' ';
      buffer.write(text.isEmpty ? ' ' : text);
    }
    buffer.writeln();
  }
  return buffer.toString();
}

void main() {
  group('clean stream_closed behavior', () {
    test(
      'clean stream_closed parks at disconnected without auto-reconnect, preserves output, stops polling, and allows explicit reconnect',
      () async {
        final fake = FakeAsync();
        final first = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'hc',
            tabs: [TerminalTab(id: 't1', title: 'main', active: true)],
          ),
        );
        final second = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'hc',
            tabs: [TerminalTab(id: 't1', title: 'main', active: true)],
          ),
        );
        var attempts = 0;
        final repo = FakeTerminalRepository.counting((_) {
          attempts += 1;
          return attempts == 1 ? first : second;
        });

        late final TerminalSessionController controller;
        fake.run((_) {
          controller = TerminalSessionController(
            host: buildHost('clean-close'),
            repository: repo,
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(milliseconds: 50),
            ),
            reconnectInitialDelay: const Duration(milliseconds: 10),
            reconnectMaxDelay: const Duration(milliseconds: 20),
          );
        });
        addTearDown(() => fake.run((_) => controller.dispose()));

        fake.run((_) => unawaited(controller.connect()));
        await pumpFakeMicrotasks(fake);
        expect(controller.status, TerminalConnectionStatus.connected);
        controller.writeTerminal('SENTINEL-KEEP-OUTPUT\r\n');

        // Confirm polling is active before stream close.
        fake.run((async) => async.elapse(const Duration(milliseconds: 60)));
        await pumpFakeMicrotasks(fake);
        final pollsBeforeClose = first.fetchStateCalls;
        expect(pollsBeforeClose, greaterThanOrEqualTo(1));

        // Clean stream close (session.done completes without error).
        fake.run((_) => first.triggerDrop());
        await pumpFakeMicrotasks(fake);

        expect(controller.status, TerminalConnectionStatus.disconnected);
        expect(controller.isReconnecting, isFalse);
        expect(_terminalText(controller.terminal), contains('SENTINEL-KEEP-OUTPUT'));

        // Advance well past reconnect backoff and polling cadence: no
        // auto-reconnect timer fires and control polling stays stopped.
        fake.run((async) => async.elapse(const Duration(seconds: 5)));
        await pumpFakeMicrotasks(fake);

        expect(attempts, 1);
        expect(controller.status, TerminalConnectionStatus.disconnected);
        expect(controller.isReconnecting, isFalse);
        expect(first.fetchStateCalls, pollsBeforeClose);
        expect(_terminalText(controller.terminal), contains('SENTINEL-KEEP-OUTPUT'));

        // Subsequent explicit reconnect still works (userDisconnected latch was
        // not set on clean stream_closed).
        fake.run((_) => unawaited(controller.reconnect()));
        await pumpFakeMicrotasks(fake);

        expect(attempts, 2);
        expect(controller.status, TerminalConnectionStatus.connected);
      },
    );

    test(
      'real stream error still schedules auto-reconnect',
      () async {
        final fake = FakeAsync();
        final first = FakeTerminalSession();
        final second = FakeTerminalSession();
        var attempts = 0;
        final repo = FakeTerminalRepository.counting((_) {
          attempts += 1;
          return attempts == 1 ? first : second;
        });

        late final TerminalSessionController controller;
        fake.run((_) {
          controller = TerminalSessionController(
            host: buildHost('stream-error'),
            repository: repo,
            reconnectInitialDelay: const Duration(milliseconds: 10),
            reconnectMaxDelay: const Duration(milliseconds: 20),
          );
        });
        addTearDown(() => fake.run((_) => controller.dispose()));

        fake.run((_) => unawaited(controller.connect()));
        await pumpFakeMicrotasks(fake);
        expect(controller.status, TerminalConnectionStatus.connected);

        fake.run((_) => first.triggerStreamError('reset by peer'));
        await pumpFakeMicrotasks(fake);

        expect(controller.status, TerminalConnectionStatus.failed);
        expect(controller.isReconnecting, isTrue);

        fake.run((async) => async.elapse(const Duration(milliseconds: 10)));
        await pumpFakeMicrotasks(fake);

        expect(attempts, 2);
        expect(controller.status, TerminalConnectionStatus.connected);
      },
    );
  });

  group('foreground resume active vs inactive disconnected tabs', () {
    test(
      'workspace handleAppResumed reconnects active disconnected tab but leaves inactive disconnected tab parked',
      () async {
        final sessionsByHost = <String, List<FakeTerminalSession>>{
          'inactive-node': [],
          'active-node': [],
        };
        final repo = FakeTerminalRepository.callback((host, _, _) {
          final session = FakeTerminalSession();
          sessionsByHost[host.id]!.add(session);
          return session;
        });

        final workspace = TerminalWorkspaceController(
          repo,
          inactiveResumeHeadStart: Duration.zero,
        );
        addTearDown(workspace.dispose);

        final inactive = workspace.open(buildHost('inactive-node'));
        final active = workspace.open(buildHost('active-node'));
        await inactive.connect();
        await active.connect();
        expect(workspace.activeSession, same(active));

        // Clean stream close on both tabs -> both park at disconnected.
        await sessionsByHost['inactive-node']!.first.close();
        await sessionsByHost['active-node']!.first.close();
        await Future<void>.delayed(Duration.zero);

        expect(inactive.status, TerminalConnectionStatus.disconnected);
        expect(active.status, TerminalConnectionStatus.disconnected);
        expect(inactive.isReconnecting, isFalse);
        expect(active.isReconnecting, isFalse);

        await workspace.handleAppResumed();

        expect(active.status, TerminalConnectionStatus.connected);
        expect(sessionsByHost['active-node'], hasLength(2));

        expect(inactive.status, TerminalConnectionStatus.disconnected);
        expect(inactive.isReconnecting, isFalse);
        expect(sessionsByHost['inactive-node'], hasLength(1));
      },
    );
  });

  group('reconnect on explicit user intent while disconnected', () {
    testWidgets(
      'real pointer tap on disconnected terminal outside Reconnect button triggers exactly one reconnect',
      (tester) async {
        addTearDown(installNoopWakelock());
        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();

        var attempts = 0;
        late FakeTerminalSession first;
        final secondCompleter = Completer<SshTerminalSession>();

        final (
          :controller,
          workspace: _,
          themeController: _,
        ) = await pumpTerminalPage(
          tester,
          repository: FakeTerminalRepository.callback((_, _, _) {
            attempts += 1;
            if (attempts == 1) {
              first = FakeTerminalSession();
              return Future.value(first);
            }
            return secondCompleter.future;
          }),
          themeController: theme,
          settleDuration: const Duration(milliseconds: 50),
        );

        await first.close();
        await tester.pump();
        await tester.pump();
        expect(controller.status, TerminalConnectionStatus.disconnected);
        expect(controller.isReconnecting, isFalse);
        expect(attempts, 1);
        expect(find.byType(TerminalDisconnectedOverlay), findsOneWidget);
        expect(find.text('Reconnect'), findsOneWidget);

        // Tap the disconnected terminal area strictly outside the Reconnect button.
        final surfaceRect = tester.getRect(find.byType(TerminalSurface));
        final scrimTapPoint = surfaceRect.topLeft + const Offset(16, 16);
        expect(
          tester.getRect(find.text('Reconnect')).contains(scrimTapPoint),
          isFalse,
        );

        await tester.tapAt(scrimTapPoint);
        await tester.tapAt(scrimTapPoint);
        await tester.pump();

        expect(attempts, 2);
        expect(controller.status, TerminalConnectionStatus.connecting);

        // Another tap while still connecting is a no-op.
        await tester.tapAt(scrimTapPoint);
        await tester.pump();
        expect(attempts, 2);

        secondCompleter.complete(FakeTerminalSession());
        await tester.pump();
        await tester.pump();
        expect(controller.status, TerminalConnectionStatus.connected);
        expect(attempts, 2);

        // Tapping while connected is a no-op.
        await tester.tapAt(scrimTapPoint);
        await tester.pump(const Duration(milliseconds: 400));
        expect(attempts, 2);
      },
    );

    testWidgets(
      'real pointer tap on Reconnect button fires exactly one reconnect without double-firing from scrim',
      (tester) async {
        addTearDown(installNoopWakelock());
        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();

        var attempts = 0;
        late FakeTerminalSession first;
        final secondCompleter = Completer<SshTerminalSession>();

        final (
          :controller,
          workspace: _,
          themeController: _,
        ) = await pumpTerminalPage(
          tester,
          repository: FakeTerminalRepository.callback((_, _, _) {
            attempts += 1;
            if (attempts == 1) {
              first = FakeTerminalSession();
              return Future.value(first);
            }
            return secondCompleter.future;
          }),
          themeController: theme,
          settleDuration: const Duration(milliseconds: 50),
        );

        await first.close();
        await tester.pump();
        await tester.pump();
        expect(controller.status, TerminalConnectionStatus.disconnected);
        expect(find.text('Reconnect'), findsOneWidget);

        await tester.tap(find.text('Reconnect'));
        await tester.pump();
        expect(attempts, 2);
        expect(controller.status, TerminalConnectionStatus.connecting);

        secondCompleter.complete(FakeTerminalSession());
        await tester.pump();
        await tester.pump();
        expect(controller.status, TerminalConnectionStatus.connected);
        expect(attempts, 2);
      },
    );

    test(
      'typing / user input entry points on disconnected terminal each trigger exactly one reconnect, while writeTerminal does not',
      () async {
        final inputs = <({String name, void Function(TerminalSessionController) send})>[
          (
            name: 'sendInputBytes',
            send: (c) => c.sendInputBytes(Uint8List.fromList(utf8.encode('a'))),
          ),
          (name: 'sendText', send: (c) => c.sendText('hello')),
          (name: 'sendKey', send: (c) => c.sendKey(VtKey.enter)),
          (name: 'sendControl', send: (c) => c.sendControl(VtKey.c)),
          (name: 'sendModifierChord', send: (c) => c.sendModifierChord('c')),
          (name: 'paste', send: (c) => c.paste('pasted')),
        ];

        for (final entry in inputs) {
          var attempts = 0;
          late FakeTerminalSession first;
          final secondGate = Completer<SshTerminalSession>();

          final repo = FakeTerminalRepository.callback((_, _, _) {
            attempts += 1;
            if (attempts == 1) {
              first = FakeTerminalSession();
              return first;
            }
            return secondGate.future;
          });
          final controller = TerminalSessionController(
            host: buildHost('input-${entry.name}'),
            repository: repo,
          );
          addTearDown(controller.dispose);

          await controller.connect();
          await first.close();
          await Future<void>.delayed(Duration.zero);
          expect(controller.status, TerminalConnectionStatus.disconnected);

          // Programmatic writeTerminal must NOT trigger reconnect.
          controller.writeTerminal('status line\r\n');
          await Future<void>.delayed(Duration.zero);
          expect(attempts, 1, reason: '${entry.name}: writeTerminal should not reconnect');

          // Two rapid inputs in the same synchronous turn trigger exactly one reconnect.
          entry.send(controller);
          entry.send(controller);
          await Future<void>.delayed(Duration.zero);
          expect(attempts, 2, reason: '${entry.name}: should trigger once');
          expect(controller.status, TerminalConnectionStatus.connecting);

          // Input while connecting does not stack another connect.
          entry.send(controller);
          await Future<void>.delayed(Duration.zero);
          expect(attempts, 2, reason: '${entry.name}: no-op while connecting');

          secondGate.complete(FakeTerminalSession());
          await Future<void>.delayed(Duration.zero);
          expect(controller.status, TerminalConnectionStatus.connected);
          expect(attempts, 2);

          // Input while connected does not reconnect.
          entry.send(controller);
          await Future<void>.delayed(Duration.zero);
          expect(attempts, 2, reason: '${entry.name}: no-op while connected');
        }
      },
    );

    test(
      'becoming the active/focused tab while disconnected triggers exactly one reconnect',
      () async {
        final attemptsByHost = <String, int>{'node-a': 0, 'node-b': 0};
        final firstSessions = <String, FakeTerminalSession>{};
        final reconnectGate = Completer<SshTerminalSession>();

        final repo = FakeTerminalRepository.callback((host, _, _) {
          attemptsByHost[host.id] = (attemptsByHost[host.id] ?? 0) + 1;
          final attempt = attemptsByHost[host.id]!;
          if (attempt == 1) {
            final s = FakeTerminalSession();
            firstSessions[host.id] = s;
            return s;
          }
          return reconnectGate.future;
        });

        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        final tabA = workspace.open(buildHost('node-a'));
        final tabB = workspace.open(buildHost('node-b'));
        await tabA.connect();
        await tabB.connect();
        expect(workspace.activeSession, same(tabB));

        // Clean stream close on inactive tabA -> stays disconnected.
        await firstSessions['node-a']!.close();
        await Future<void>.delayed(Duration.zero);
        expect(tabA.status, TerminalConnectionStatus.disconnected);
        expect(attemptsByHost['node-a'], 1);

        // Switching to tabA activates and focuses it -> triggers ONE reconnect.
        workspace.activate(tabA);
        // Simulate a redundant focus call right after activation (as TerminalPage
        // listener does).
        tabA.notifyFocus();
        await Future<void>.delayed(Duration.zero);

        expect(attemptsByHost['node-a'], 2);
        expect(tabA.status, TerminalConnectionStatus.connecting);

        reconnectGate.complete(FakeTerminalSession());
        await Future<void>.delayed(Duration.zero);
        expect(tabA.status, TerminalConnectionStatus.connected);
        expect(attemptsByHost['node-a'], 2);
      },
    );

    test(
      'user intent is a no-op when idle, connecting, connected, or disposed',
      () async {
        var attempts = 0;
        final pending = Completer<SshTerminalSession>();
        final repo = FakeTerminalRepository.callback((_, _, _) {
          attempts += 1;
          return pending.future;
        });
        final controller = TerminalSessionController(
          host: buildHost('noop-states'),
          repository: repo,
        );

        // Idle: notifyFocus and input do not start a connect.
        expect(controller.status, TerminalConnectionStatus.idle);
        controller.notifyFocus(force: true);
        controller.sendText('x');
        await Future<void>.delayed(Duration.zero);
        expect(attempts, 0);

        // Connecting: notifyFocus and input do not start a second connect.
        unawaited(controller.connect());
        expect(controller.status, TerminalConnectionStatus.connecting);
        expect(attempts, 1);
        controller.notifyFocus(force: true);
        controller.sendText('x');
        await Future<void>.delayed(Duration.zero);
        expect(attempts, 1);

        // Connected: notifyFocus and input do not reconnect.
        pending.complete(FakeTerminalSession());
        await Future<void>.delayed(Duration.zero);
        expect(controller.status, TerminalConnectionStatus.connected);
        controller.notifyFocus(force: true);
        controller.sendText('x');
        await Future<void>.delayed(Duration.zero);
        expect(attempts, 1);

        // Disposed: notifyFocus, input, and overlay reconnect are safe no-ops.
        controller.dispose();
        controller.notifyFocus(force: true);
        controller.sendText('x');
        expect(controller.reconnectOnUserIntent(allowFailed: true), isFalse);
        await Future<void>.delayed(Duration.zero);
        expect(attempts, 1);
      },
    );

    test(
      'user-intent reconnect from a focused session re-sends focus over control channel',
      () async {
        final first = ControllableAuxSession();
        final second = ControllableAuxSession();
        var attempts = 0;
        final repo = FakeTerminalRepository.counting((_) {
          attempts += 1;
          return attempts == 1 ? first : second;
        });

        final controller = TerminalSessionController(
          host: buildHost('focus-resend'),
          repository: repo,
        );
        addTearDown(controller.dispose);

        await controller.connect();
        controller.notifyFocus();
        await Future<void>.delayed(Duration.zero);
        expect(first.focusCalls, 1);

        // Clean stream close parks at disconnected without clearing focus.
        first.triggerDrop();
        await Future<void>.delayed(Duration.zero);
        expect(controller.status, TerminalConnectionStatus.disconnected);

        // User-intent reconnect preserves focused state across disconnect()
        // and re-sends {"op":"focus"} once the new session connects.
        controller.sendText('ls');
        await Future<void>.delayed(Duration.zero);
        await Future<void>.delayed(Duration.zero);

        expect(attempts, 2);
        expect(controller.status, TerminalConnectionStatus.connected);
        expect(second.focusCalls, 1);
      },
    );
  });
}
