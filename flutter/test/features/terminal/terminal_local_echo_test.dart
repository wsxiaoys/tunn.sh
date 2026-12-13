import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:vt/vt.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

class _InteractiveSession extends FakeTerminalSession {
  _InteractiveSession({super.tunnelRoute});

  final StreamController<List<int>> _stdout =
      StreamController<List<int>>.broadcast();

  @override
  Stream<List<int>> get stdout => _stdout.stream;

  void emitStdout(String text) {
    _stdout.add(utf8.encode(text));
  }

  @override
  Future<void> close() async {
    await _stdout.close();
    await super.close();
  }
}

void main() {
  group('TerminalSessionController speculative local echo integration', () {
    test(
      'high-RTT route activates local echo on direct keyboard input and confirms seamlessly on server echo',
      () async {
        var now = DateTime(2026, 12, 12, 10, 0, 0);
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: 'relay',
            rtt: Duration(milliseconds: 220),
          ),
        );
        final session = _InteractiveSession(tunnelRoute: route);
        final controller = TerminalSessionController(
          host: buildHost('node-a'),
          repository: FakeTerminalRepository.immediate(session),
          clock: () => now,
        );
        addTearDown(() async {
          controller.dispose();
          route.dispose();
        });

        await controller.connect();
        session.emitStdout(r'$ ');
        await Future<void>.delayed(Duration.zero);

        var repaintCount = 0;
        controller.terminalRepaint.addListener(() => repaintCount++);

        // Direct keyboard input bytes on high-RTT link -> immediate local echo.
        controller.sendInputBytes(Uint8List.fromList(utf8.encode('l')));
        controller.sendInputBytes(Uint8List.fromList(utf8.encode('s')));
        expect(controller.localEcho.isActive, isTrue);
        expect(
          controller.localEcho.overlay,
          LocalEchoOverlay(
            row: 0,
            cells: const [
              LocalEchoCell(col: 2, text: 'l'),
              LocalEchoCell(col: 3, text: 's'),
            ],
            cursorCol: 4,
            cursorRow: 0,
          ),
        );
        expect(repaintCount, greaterThanOrEqualTo(2));

        // Server echoes 'ls' after 200 ms -> confirmed and overlay cleared seamlessly.
        now = now.add(const Duration(milliseconds: 200));
        session.emitStdout('ls');
        await Future<void>.delayed(Duration.zero);

        expect(controller.localEcho.overlay, isNull);
        expect(controller.localEcho.pendingCount, 0);
        expect(controller.localEcho.isMuted, isFalse);

        // Speculative backspace on confirmed 's' -> erases col 3, cursor -> 3.
        controller.sendKey(VtKey.backspace);
        expect(
          controller.localEcho.overlay,
          LocalEchoOverlay(
            row: 0,
            cells: const [LocalEchoCell(col: 3, text: ' ', isErase: true)],
            cursorCol: 3,
            cursorRow: 0,
          ),
        );

        // Server echoes '\b \b' -> confirmed cleanly.
        session.emitStdout('\b \b');
        await Future<void>.delayed(Duration.zero);
        expect(controller.localEcho.overlay, isNull);
        expect(controller.localEcho.pendingCount, 0);
        expect(controller.localEcho.isMuted, isFalse);
      },
    );

    test(
      'compose input line (sendText + sendKey(enter)) leaves no lingering predictions',
      () async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: 'relay',
            rtt: Duration(milliseconds: 250),
          ),
        );
        final session = _InteractiveSession(tunnelRoute: route);
        final controller = TerminalSessionController(
          host: buildHost('node-b'),
          repository: FakeTerminalRepository.immediate(session),
        );
        addTearDown(() async {
          controller.dispose();
          route.dispose();
        });

        await controller.connect();
        session.emitStdout(r'$ ');
        await Future<void>.delayed(Duration.zero);

        controller.sendText('git status');
        expect(controller.localEcho.overlay, isNotNull);

        controller.sendKey(VtKey.enter);
        expect(controller.localEcho.overlay, isNull);
        expect(controller.localEcho.pendingCount, 0);
      },
    );

    test(
      'tab switch, resize, paste, alt-screen, and disconnect immediately clear predictions',
      () async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: 'relay',
            rtt: Duration(milliseconds: 250),
          ),
        );
        final session = _InteractiveSession(tunnelRoute: route);
        final controller = TerminalSessionController(
          host: buildHost('node-c'),
          repository: FakeTerminalRepository.immediate(session),
        );
        addTearDown(() async {
          controller.dispose();
          route.dispose();
        });

        await controller.connect();
        session.emitStdout(r'$ ');
        await Future<void>.delayed(Duration.zero);

        // Tab switch clears predictions.
        controller.sendText('abc');
        expect(controller.localEcho.overlay, isNotNull);
        controller.beginTabSwitch('tab-2');
        expect(controller.localEcho.overlay, isNull);
        controller.cancelTabSwitch();

        // Viewport resize clears predictions.
        controller.sendText('def');
        expect(controller.localEcho.overlay, isNotNull);
        controller.handleViewportResize(100, 30, 0, 0);
        expect(controller.localEcho.overlay, isNull);

        // Paste clears predictions.
        controller.sendText('ghi');
        expect(controller.localEcho.overlay, isNotNull);
        controller.paste('pasted');
        expect(controller.localEcho.overlay, isNull);

        // Alt-screen enter clears predictions and suppresses further typing.
        controller.sendText('vim');
        expect(controller.localEcho.overlay, isNotNull);
        session.emitStdout('\x1b[?1049h');
        await Future<void>.delayed(Duration.zero);
        expect(controller.localEcho.overlay, isNull);
        controller.sendText('j');
        expect(controller.localEcho.overlay, isNull);

        // Leave alt-screen -> predictions work again, disconnect clears them.
        session.emitStdout('\x1b[?1049l');
        await Future<void>.delayed(Duration.zero);
        controller.sendText('ls');
        expect(controller.localEcho.overlay, isNotNull);
        await controller.disconnect();
        expect(controller.localEcho.overlay, isNull);
      },
    );

    test(
      'password mismatch rolls back & mutes, and Enter unmutes for next prompt',
      () async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: 'relay',
            rtt: Duration(milliseconds: 250),
          ),
        );
        final session = _InteractiveSession(tunnelRoute: route);
        final controller = TerminalSessionController(
          host: buildHost('node-d'),
          repository: FakeTerminalRepository.immediate(session),
        );
        addTearDown(() async {
          controller.dispose();
          route.dispose();
        });

        await controller.connect();
        session.emitStdout('Password: ');
        await Future<void>.delayed(Duration.zero);

        controller.sendInputBytes(Uint8List.fromList(utf8.encode('p')));
        expect(controller.localEcho.overlay, isNotNull);

        // Server echoes '*' instead of 'p' -> immediate rollback & mute.
        session.emitStdout('*');
        await Future<void>.delayed(Duration.zero);
        expect(controller.localEcho.overlay, isNull);
        expect(controller.localEcho.isMuted, isTrue);

        // Further chars suppressed while muted.
        controller.sendInputBytes(Uint8List.fromList(utf8.encode('w')));
        expect(controller.localEcho.overlay, isNull);

        // Enter unmutes for the next command line.
        controller.sendKey(VtKey.enter);
        expect(controller.localEcho.isMuted, isFalse);

        session.emitStdout('\r\n\$ ');
        await Future<void>.delayed(Duration.zero);
        controller.sendInputBytes(Uint8List.fromList(utf8.encode('l')));
        expect(controller.localEcho.overlay?.cells, const [
          LocalEchoCell(col: 2, text: 'l'),
        ]);
      },
    );
  });
}
