import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  group('TerminalSessionController foreground resume', () {
    test('a still-alive session is resized, not reconnected', () async {
      final session = TrackableTerminalSession();
      final repository = CountingTerminalRepository((_) => session);
      final controller = TerminalSessionController(
        host: buildHost('resume-alive'),
        repository: repository,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      expect(controller.status, TerminalConnectionStatus.connected);
      expect(repository.connectCount, 1);

      await controller.handleAppResumed();

      expect(repository.connectCount, 1);
      expect(controller.status, TerminalConnectionStatus.connected);
    });

    test('a dead session reconnects silently without a banner or replay', () async {
      final dead = TrackableTerminalSession()..alive = false;
      final fresh = TrackableTerminalSession();
      final repository = CountingTerminalRepository(
        (count) => count == 0 ? dead : fresh,
      );
      final controller = TerminalSessionController(
        host: buildHost('resume-dead'),
        repository: repository,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      expect(controller.status, TerminalConnectionStatus.connected);
      expect(repository.connectCount, 1);

      // A sentinel written into the on-screen buffer must survive the silent
      // reconnect: connect() must not clear the buffer on a silent reconnect.
      controller.terminal.write('SENTINEL-BUFFER\r\n');
      final bannersBefore = _countOccurrences(
        _terminalText(controller.terminal),
        'Connecting to',
      );
      expect(_terminalText(controller.terminal), contains('SENTINEL-BUFFER'));

      await controller.handleAppResumed();

      expect(repository.connectCount, 2);
      expect(fresh.sent, isEmpty);
      expect(controller.status, TerminalConnectionStatus.connected);
      expect(_terminalText(controller.terminal), contains('SENTINEL-BUFFER'));
      expect(
        _countOccurrences(_terminalText(controller.terminal), 'Connecting to'),
        bannersBefore,
      );
    });

    test('unexpected session drop auto-reconnects silently with backoff', () async {
      final first = TrackableTerminalSession();
      final second = TrackableTerminalSession();
      var attempts = 0;
      final repository = CountingTerminalRepository((_) {
        attempts += 1;
        if (attempts == 1) return first;
        if (attempts == 2) {
          throw Exception('network still down');
        }
        return second;
      });
      final controller = TerminalSessionController(
        host: buildHost('auto-reconnect'),
        repository: repository,
        reconnectInitialDelay: const Duration(milliseconds: 10),
        reconnectMaxDelay: const Duration(milliseconds: 20),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      controller.terminal.write('KEEP-ME\r\n');
      expect(controller.status, TerminalConnectionStatus.connected);

      // Simulate an unexpected remote/socket drop.
      await first.close();
      await Future<void>.delayed(const Duration(milliseconds: 80));

      expect(attempts, 3);
      expect(controller.status, TerminalConnectionStatus.connected);
      expect(_terminalText(controller.terminal), contains('KEEP-ME'));
    });

    test('explicit disconnect disables auto-reconnect and resume reconnect', () async {
      final first = TrackableTerminalSession();
      final repository = CountingTerminalRepository((_) => first);
      final controller = TerminalSessionController(
        host: buildHost('manual-disconnect'),
        repository: repository,
        reconnectInitialDelay: const Duration(milliseconds: 10),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await controller.disconnect();
      await Future<void>.delayed(const Duration(milliseconds: 30));
      await controller.handleAppResumed();

      expect(repository.connectCount, 1);
      expect(controller.status, TerminalConnectionStatus.disconnected);
    });

    test('handleAppResumed recovers a failed session with null _session', () async {
      final recovered = TrackableTerminalSession();
      var attempts = 0;
      final repository = CountingTerminalRepository((_) {
        attempts += 1;
        if (attempts == 1) {
          throw Exception('offline on initial connect');
        }
        return recovered;
      });
      final controller = TerminalSessionController(
        host: buildHost('resume-after-fail'),
        repository: repository,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      expect(controller.status, TerminalConnectionStatus.failed);

      await controller.handleAppResumed();

      expect(attempts, 2);
      expect(controller.status, TerminalConnectionStatus.connected);
    });

    test('auto-reconnect stops after maxAutoReconnectAttempts', () async {
      final first = TrackableTerminalSession();
      var attempts = 0;
      final repository = CountingTerminalRepository((_) {
        attempts += 1;
        if (attempts == 1) return first;
        throw Exception('still unreachable');
      });
      final controller = TerminalSessionController(
        host: buildHost('exhausted'),
        repository: repository,
        reconnectInitialDelay: const Duration(milliseconds: 5),
        reconnectMaxDelay: const Duration(milliseconds: 10),
        maxAutoReconnectAttempts: 2,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await first.close();
      await Future<void>.delayed(const Duration(milliseconds: 80));

      // 1 initial connect + 2 retries = 3 total attempts.
      expect(attempts, 3);
      expect(controller.status, TerminalConnectionStatus.failed);
      expect(_terminalText(controller.terminal), contains('Connection closed.'));
    });

    test('isReconnecting is true while an automatic retry is pending', () async {
      final first = TrackableTerminalSession();
      final repository = CountingTerminalRepository(
        (count) => count == 0 ? first : TrackableTerminalSession(),
      );
      final controller = TerminalSessionController(
        host: buildHost('pending'),
        repository: repository,
        reconnectInitialDelay: const Duration(milliseconds: 40),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await first.close();
      await Future<void>.delayed(Duration.zero);

      expect(controller.status, TerminalConnectionStatus.disconnected);
      expect(controller.isReconnecting, isTrue);
    });

    test('reconnect() tears down and connects again', () async {
      final sessions = <TrackableTerminalSession>[];
      final repository = CountingTerminalRepository((_) {
        final session = TrackableTerminalSession();
        sessions.add(session);
        return session;
      });
      final controller = TerminalSessionController(
        host: buildHost('retry'),
        repository: repository,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await controller.disconnect();
      expect(controller.isReconnecting, isFalse);

      await controller.reconnect();

      expect(controller.status, TerminalConnectionStatus.connected);
      expect(sessions.length, 2);
    });
  });
}

String _terminalText(Terminal terminal) {
  final lines = terminal.buffer.lines;
  final buffer = StringBuffer();
  for (var row = 0; row < lines.length; row += 1) {
    final line = lines[row];
    final codePoints = <int>[];
    for (var column = 0; column < line.length; column += 1) {
      final codePoint = line.getCodePoint(column);
      codePoints.add(codePoint == 0 ? 0x20 : codePoint);
    }
    buffer.writeln(String.fromCharCodes(codePoints));
  }
  return buffer.toString();
}

int _countOccurrences(String haystack, String needle) {
  var count = 0;
  var index = haystack.indexOf(needle);
  while (index != -1) {
    count += 1;
    index = haystack.indexOf(needle, index + needle.length);
  }
  return count;
}
