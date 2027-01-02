import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/ssh/ssh_error_formatter.dart';
import 'package:tunn_app/core/ssh/tunn_ssh_protocol.dart';

void main() {
  group('tunn_ssh_protocol parsers', () {
    test(
      'parseTunnSshEvent parses status, ready, stderr, closed, and ignores malformed',
      () {
        final status = parseTunnSshEvent(
          jsonEncode({
            'event': 'status',
            'state': 'ready',
            'route': 'peer-relay',
            'rtt_ms': 42,
            'amp': true,
            'link': 'down',
            'reconnect_phase': 'dialing',
            'reconnect_attempt': 3,
            'reconnect_error': 'i/o timeout',
          }),
        );
        expect(status, isA<TunnSshStatusEvent>());
        final route = (status! as TunnSshStatusEvent).route!;
        expect(route.kind, 'peer-relay');
        expect(route.rtt, const Duration(milliseconds: 42));
        expect(route.amp, isTrue);
        expect(route.link, TunnelLink.down);
        expect(route.reconnect?.phase, 'dialing');
        expect(route.reconnect?.attempt, 3);
        expect(route.reconnect?.lastError, 'i/o timeout');

        final pending = parseTunnSshEvent(
          '{"event":"status","state":"pending"}',
        );
        expect((pending! as TunnSshStatusEvent).route, isNull);

        final readyTerm =
            parseTunnSshEvent('{"event":"ready","initial_tab_accepted":true}')!
                as TunnSshReadyEvent;
        expect(readyTerm.initialTabAccepted, isTrue);
        expect(readyTerm.sftpId, isNull);

        final readySftp = parseTunnSshEvent('{"event":"ready","sftp_id":7}');
        expect((readySftp! as TunnSshReadyEvent).sftpId, 7);

        final stderrEv = parseTunnSshEvent(
          jsonEncode({
            'event': 'stderr',
            'data_b64': base64Encode(utf8.encode('err\n')),
          }),
        );
        expect(stderrEv, isA<TunnSshStderrEvent>());
        expect(utf8.decode((stderrEv! as TunnSshStderrEvent).bytes), 'err\n');

        final closed =
            parseTunnSshEvent(
                  '{"event":"closed","code":"host_key_mismatch","error":"mismatch"}',
                )!
                as TunnSshClosedEvent;
        expect(closed.code, 'host_key_mismatch');
        expect(closed.error, 'mismatch');

        expect(parseTunnSshEvent('not-json'), isNull);
        expect(parseTunnSshEvent('{"event":"unknown"}'), isNull);
      },
    );

    test(
      'envelope parsers extract ids and throw structured TunnSshException on error',
      () {
        expect(parseTunnSshConnect('{"id":42}'), 42);
        expect(
          () => parseTunnSshConnect(
            '{"error":"host_keys must be non-empty","code":"invalid_request"}',
          ),
          throwsA(
            isA<TunnSshException>()
                .having((e) => e.code, 'code', 'invalid_request')
                .having(
                  (e) => e.message,
                  'message',
                  'host_keys must be non-empty',
                ),
          ),
        );
        expect(
          () => parseTunnSshConnect('{"id":0}'),
          throwsA(isA<AppFailure>()),
        );

        expect(() => parseTunnSshUnixHttpStart('{"ok":true}'), returnsNormally);
        final httpReply = parseTunnSshUnixHttpReply(
          '{"status":200,"body_b64":"aGk=","content_type":"text/plain"}',
        );
        expect(httpReply.status, 200);
        expect(httpReply.bodyText, 'hi');
        expect(httpReply.contentType, 'text/plain');
        expect(
          () => parseTunnSshPtyRequestStart('{"ok":true}'),
          returnsNormally,
        );
        final ptyReply = parseTunnSshPtyRequestReply(
          '{"ok":true,"accepted":true}',
        );
        expect(ptyReply, (ok: true, accepted: true));
        expect(parseTunnSshSftpOpen('{"sftp_id":11}'), 11);
        expect(parseTunnSshSftpTransferStart('{"transfer_id":13}'), 13);

        expect(
          () => parseTunnSshSftpOp(
            '{"error":"too big","code":"too_large","bytes_read":2048,"max_bytes":1024}',
          ),
          throwsA(
            isA<TunnSshException>()
                .having((e) => e.code, 'code', 'too_large')
                .having((e) => e.bytesRead, 'bytesRead', 2048)
                .having((e) => e.maxBytes, 'maxBytes', 1024),
          ),
        );
      },
    );

    test(
      'parseTunnSshSftpTransferEvent parses progress, done, and error events',
      () {
        final p =
            parseTunnSshSftpTransferEvent(
                  '{"event":"progress","bytes":1024,"total":4096}',
                )!
                as TunnSshSftpTransferProgressEvent;
        expect(p.bytes, 1024);
        expect(p.total, 4096);

        final d = parseTunnSshSftpTransferEvent(
          '{"event":"done","bytes":4096}',
        );
        expect((d! as TunnSshSftpTransferDoneEvent).bytes, 4096);

        final err = parseTunnSshSftpTransferEvent(
          '{"event":"error","code":"too_large","error":"big","bytes_read":5000,"max_bytes":4096}',
        );
        expect(err, isA<TunnSshSftpTransferErrorEvent>());
        final e = err! as TunnSshSftpTransferErrorEvent;
        expect(e.code, 'too_large');
        expect(e.bytesRead, 5000);
        expect(e.maxBytes, 4096);

        expect(parseTunnSshSftpTransferEvent('[]'), isNull);
      },
    );

    test('formatRelayAddress omits port 22 and defaults empty host', () {
      expect(formatRelayAddress('tunn.sh', 22), 'tunn.sh');
      expect(
        formatRelayAddress('relay.example.com', 2222),
        'relay.example.com:2222',
      );
      expect(formatRelayAddress('', 22), 'tunn.sh');
    });
  });
}
