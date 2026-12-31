import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_prompt_delivery.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import '../../../support/room_doubles.dart';
import '../../../support/terminal_doubles.dart';

void main() {
  ({
    FakeTerminalSession session,
    TerminalSessionController controller,
  })
  connectSync(FakeAsync async) {
    final session = FakeTerminalSession();
    final controller = TerminalSessionController(
      host: buildHost('node-a'),
      repository: FakeTerminalRepository.immediate(session),
    );
    unawaited(controller.connect());
    async.flushMicrotasks();
    expect(controller.isConnected, isTrue);
    return (session: session, controller: controller);
  }

  group('sendTerminalLineWithDelayedEnter', () {
    test('sends single-line text via sendText even with DEC Mode 2004 enabled, followed by 120ms Enter', () {
      fakeAsync((async) {
        final h = connectSync(async);
        try {
          h.controller.writeTerminal('\x1b[?2004h');

          var timerFired = false;
          sendTerminalLineWithDelayedEnter(
            h.controller,
            'echo hello',
            onEnterTimerFired: () => timerFired = true,
          );

          expect(h.session.sentStrings, ['echo hello']);
          expect(timerFired, isFalse);

          async.elapse(const Duration(milliseconds: 119));
          expect(h.session.sentStrings, ['echo hello']);
          expect(timerFired, isFalse);

          async.elapse(const Duration(milliseconds: 1));
          expect(timerFired, isTrue);
          expect(h.session.sentStrings, ['echo hello', '\r']);
        } finally {
          h.controller.dispose();
        }
      });
    });

    test('wraps multi-line text in DEC Mode 2004 bracketed paste markers when enabled, followed by 120ms Enter', () {
      fakeAsync((async) {
        final h = connectSync(async);
        try {
          h.controller.writeTerminal('\x1b[?2004h');
          const payload = 'Inline comments on main.dart:\n1. [Line 2] "final a = 1;": Rename a';

          sendTerminalLineWithDelayedEnter(h.controller, payload);

          expect(h.session.sentStrings, ['\x1b[200~$payload\x1b[201~']);

          async.elapse(const Duration(milliseconds: 119));
          expect(h.session.sentStrings, ['\x1b[200~$payload\x1b[201~']);

          async.elapse(const Duration(milliseconds: 1));
          expect(
            h.session.sentStrings,
            ['\x1b[200~$payload\x1b[201~', '\r'],
          );
        } finally {
          h.controller.dispose();
        }
      });
    });

    test('sends multi-line text as raw bytes preserving newlines when DEC Mode 2004 is off', () {
      fakeAsync((async) {
        final h = connectSync(async);
        try {
          const payload = 'line one\nline two\n\nsummary';

          sendTerminalLineWithDelayedEnter(h.controller, payload);

          // Bare bytes without rejection and with \n preserved verbatim.
          expect(h.session.sentStrings, [payload]);

          async.elapse(const Duration(milliseconds: 120));
          expect(h.session.sentStrings, [payload, '\r']);
        } finally {
          h.controller.dispose();
        }
      });
    });

    test('sends unbracketed text when bracketedMultiline is explicitly false even with DEC Mode 2004 enabled', () {
      fakeAsync((async) {
        final h = connectSync(async);
        try {
          h.controller.writeTerminal('\x1b[?2004h');
          const payload = 'line one\nline two';

          sendTerminalLineWithDelayedEnter(
            h.controller,
            payload,
            bracketedMultiline: false,
          );

          expect(h.session.sentStrings, [payload]);
          async.elapse(const Duration(milliseconds: 120));
          expect(h.session.sentStrings, [payload, '\r']);
        } finally {
          h.controller.dispose();
        }
      });
    });

    test('suppresses delayed Enter when shouldSubmitEnter returns false or timer is cancelled', () {
      fakeAsync((async) {
        final h = connectSync(async);
        try {
          h.controller.writeTerminal('\x1b[?2004h');

          var fired = 0;
          sendTerminalLineWithDelayedEnter(
            h.controller,
            'a\nb',
            shouldSubmitEnter: () => false,
            onEnterTimerFired: () => fired += 1,
          );
          async.elapse(const Duration(milliseconds: 120));
          expect(fired, 1);
          expect(h.session.sentStrings, ['\x1b[200~a\nb\x1b[201~']);

          h.session.sent.clear();
          final timer = sendTerminalLineWithDelayedEnter(
            h.controller,
            'c\nd',
            onEnterTimerFired: () => fired += 1,
          );
          timer.cancel();
          async.elapse(const Duration(milliseconds: 200));
          expect(fired, 1);
          expect(h.session.sentStrings, ['\x1b[200~c\nd\x1b[201~']);
        } finally {
          h.controller.dispose();
        }
      });
    });

    test('suppresses delayed Enter if session disconnects before timer fires', () {
      fakeAsync((async) {
        final h = connectSync(async);
        try {
          h.controller.writeTerminal('\x1b[?2004h');
          sendTerminalLineWithDelayedEnter(h.controller, 'a\nb');
          expect(h.session.sentStrings, ['\x1b[200~a\nb\x1b[201~']);

          unawaited(h.controller.disconnect());
          async.flushMicrotasks();
          expect(h.controller.isConnected, isFalse);

          async.elapse(const Duration(milliseconds: 150));
          expect(h.session.sentStrings, ['\x1b[200~a\nb\x1b[201~']);
        } finally {
          h.controller.dispose();
        }
      });
    });
  });
}
