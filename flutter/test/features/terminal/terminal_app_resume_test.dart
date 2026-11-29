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
