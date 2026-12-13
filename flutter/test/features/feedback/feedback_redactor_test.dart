import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/feedback/domain/feedback_redactor.dart';

void main() {
  group('FeedbackRedactor', () {
    test(
      'aliases node names consistently across log patterns and knownNodes',
      () {
        final redactor = FeedbackRedactor(
          knownNodes: const ['workstation-a', 'build-01', 'dev'],
        );

        final diagnostics = redactor.redact(
          '10:00:00.000 ping workstation-a: peer-relay=16.0ms via build-01\n'
          '10:00:01.000 dial workstation-a: route=peer-relay rtt=16ms\n'
          '10:00:02.000 Shared diagnostics via Feedback (development mode)',
        );
        final debugLog = redactor.redact(
          '03:41:39.570 INF [workstation-a.tunn] peer-relay: dialing build-01\n'
          '03:41:39.910 INF peer-relay build-01: spliced to [workstation-a.tunn]\n'
          '03:41:40.000 INF [helper-z.tunn] fallback via relay from dev\n'
          '03:41:40.100 INF dev-tools should not match dev',
        );

        // workstation-a (len 13) -> node-1, build-01 (len 8) -> node-2,
        // dev (len 3) -> node-3, helper-z -> node-4.
        expect(diagnostics, contains('ping node-1: peer-relay=16.0ms via node-2'));
        expect(diagnostics, contains('dial node-1: route=peer-relay rtt=16ms'));
        expect(diagnostics, contains('via Feedback'));
        expect(diagnostics, contains('development'));
        expect(diagnostics, isNot(contains('workstation-a')));
        expect(diagnostics, isNot(contains('build-01')));

        expect(debugLog, contains('[node-1.tunn] peer-relay: dialing node-2'));
        expect(debugLog, contains('peer-relay node-2: spliced to [node-1.tunn]'));
        expect(debugLog, contains('[node-4.tunn] fallback via relay from node-3'));
        expect(debugLog, contains('dev-tools should not match node-3'));
        expect(debugLog, isNot(contains('workstation-a')));
        expect(debugLog, isNot(contains('build-01')));
        expect(debugLog, isNot(contains('helper-z')));
      },
    );

    test('is idempotent when run a second time on already-redacted text', () {
      final first = FeedbackRedactor(
        knownNodes: const ['workstation-a', 'build-01'],
      ).redact(
        '03:41:39.570 [workstation-a.tunn] peer-relay: dialing build-01 '
        'from 203.0.113.42:51820 to 192.168.1.48:22',
      );
      final second = FeedbackRedactor().redact(first);
      expect(second, first);
    });

    test('redacts private and public IPv4 while preserving ports and loopback', () {
      final redactor = FeedbackRedactor();
      final out = redactor.redact(
        'local=127.0.0.1:8080 unspec=0.0.0.0:0 '
        'lan1=192.168.1.48:51820 lan2=10.0.0.5:22 lan3=172.16.4.9:443 '
        'cgnat=100.64.0.12:3478 ll=169.254.1.2:9000 '
        'pub1=203.0.113.42:54321 pub2=198.51.100.12:51820 '
        'repeat_lan=192.168.1.48:2222 repeat_pub=203.0.113.42:443',
      );

      expect(out, contains('local=127.0.0.1:8080'));
      expect(out, contains('unspec=0.0.0.0:0'));
      expect(out, contains('lan1=<lan-v4-1>:51820'));
      expect(out, contains('lan2=<lan-v4-2>:22'));
      expect(out, contains('lan3=<lan-v4-3>:443'));
      expect(out, contains('cgnat=<lan-v4-4>:3478'));
      expect(out, contains('ll=<lan-v4-5>:9000'));
      expect(out, contains('pub1=<pub-v4-1>:54321'));
      expect(out, contains('pub2=<pub-v4-2>:51820'));
      expect(out, contains('repeat_lan=<lan-v4-1>:2222'));
      expect(out, contains('repeat_pub=<pub-v4-1>:443'));
    });

    test(
      'redacts ULA, link-local, and global IPv6 while preserving brackets, '
      'ports, unspecified/loopback, timestamps, and durations',
      () {
        final redactor = FeedbackRedactor();
        final out = redactor.redact(
          '03:41:39.570 rtt=194.495ms '
          'unspec=[::]:443 loop=[::1]:8080 bare_loop=::1 '
          'ula=[fd12:3456:789a::1]:51820 '
          'll=[fe80::1a2b:3c4d%en0]:53412 '
          'pub=[2001:db8::1]:443 '
          'pub_bare=2001:0db8::0001 '
          'full=2001:0db8:85a3:0000:0000:8a2e:0370:7334',
        );

        expect(out, contains('03:41:39.570'));
        expect(out, contains('rtt=194.495ms'));
        expect(out, contains('unspec=[::]:443'));
        expect(out, contains('loop=[::1]:8080'));
        expect(out, contains('bare_loop=::1'));
        expect(out, contains('ula=[<ula-v6-1>]:51820'));
        expect(out, contains('ll=[<ll-v6-1>]:53412'));
        expect(out, contains('pub=[<pub-v6-1>]:443'));
        expect(out, contains('pub_bare=<pub-v6-1>'));
        expect(out, contains('full=<pub-v6-2>'));
      },
    );

    test(
      'redacts unbracketed IPv6 with trailing colon and IPv4-mapped IPv6 '
      'without leaking octets',
      () {
        final redactor = FeedbackRedactor();
        final out = redactor.redact(
          '03:41:40.426 probe peer-relay '
          '2001:db8:8d5c:2a00:74:4a34:1f59:e440: context canceled\n'
          'peer 2001:db8::1: connected\n'
          'prefix 2001:db8:: ok\n'
          'mapped_bare=::ffff:192.168.1.48 '
          'mapped_bracket=[::ffff:203.0.113.42]:443',
        );

        expect(out, contains('03:41:40.426'));
        expect(
          out,
          contains('probe peer-relay <pub-v6-2>: context canceled'),
        );
        expect(out, contains('peer <pub-v6-3>: connected'));
        expect(out, contains('prefix <pub-v6-4> ok'));
        expect(out, contains('mapped_bare=<pub-v6-5>'));
        expect(out, contains('mapped_bracket=[<pub-v6-1>]:443'));
        expect(out, isNot(contains('192.168')));
        expect(out, isNot(contains('168.1.48')));
        expect(out, isNot(contains('203.0.113.42')));
        expect(out, isNot(contains('e440')));
      },
    );
  });
}
