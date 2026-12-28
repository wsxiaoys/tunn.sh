import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/native/tunn_relay_exec.dart';

void main() {
  group('tunn_relay_exec', () {
    test('defaultRelayUsername matches tunn.sh', () {
      expect(defaultRelayUsername, 'tunn.sh');
    });

    test('parseTunnRelayExec returns stdout on ok:true', () {
      expect(
        parseTunnRelayExec(jsonEncode({'ok': true, 'stdout': 'hello\n'})),
        'hello\n',
      );
      expect(parseTunnRelayExec(jsonEncode({'ok': true})), '');
    });

    test('parseTunnRelayExec throws AppFailure on ok:false or malformed JSON', () {
      expect(
        () => parseTunnRelayExec(
          jsonEncode({'ok': false, 'error': 'permission denied'}),
        ),
        throwsA(
          isA<AppFailure>()
              .having((e) => e.message, 'message', 'The relay command failed.')
              .having((e) => e.cause, 'cause', 'permission denied'),
        ),
      );
      expect(
        () => parseTunnRelayExec(jsonEncode({'ok': false})),
        throwsA(isA<AppFailure>()),
      );
      expect(
        () => parseTunnRelayExec('not json'),
        throwsA(isA<AppFailure>()),
      );
      expect(
        () => parseTunnRelayExec('[]'),
        throwsA(isA<AppFailure>()),
      );
    });
  });
}
