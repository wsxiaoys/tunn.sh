import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';

void main() {
  group('PairingLink.parse', () {
    test('a hosted link uses the default relay', () {
      final link = PairingLink.parse(
        'https://app.tunn.sh/#t=0123456789abcdef0123456789abcdef',
      );
      expect(link.secret, '0123456789abcdef0123456789abcdef');
      expect(link.origin, 'https://app.tunn.sh');
      expect(link.pairUri.toString(), 'wss://tunn.sh/v1/pair');
      expect(link.relayHost, 'tunn.sh');
    });

    test('a custom &relay= replaces the relay and keeps its port', () {
      final link = PairingLink.parse(
        'https://app.tunn.sh/#t=s3cret&relay=ws%3A%2F%2F127.0.0.1%3A8080',
      );
      expect(link.secret, 's3cret');
      expect(link.origin, 'https://app.tunn.sh');
      expect(link.pairUri.toString(), 'ws://127.0.0.1:8080/v1/pair');
      expect(link.relayHost, '127.0.0.1:8080');
    });

    test('an unescaped relay and a default port are both accepted', () {
      final link = PairingLink.parse(
        '  https://app.tunn.sh:443/#relay=wss://relay.example.com:443/&t=abc \n',
      );
      expect(link.secret, 'abc');
      expect(link.origin, 'https://app.tunn.sh');
      expect(
        link.pairUri.toString(),
        'wss://relay.example.com:443/v1/pair',
      );
      // The Host header omits the scheme's default port.
      expect(link.relayHost, 'relay.example.com');
    });

    test('a non-default origin port is kept', () {
      final link = PairingLink.parse('https://app.tunn.sh:8443/#t=x');
      expect(link.origin, 'https://app.tunn.sh:8443');
    });

    test('an empty path without trailing slash is accepted', () {
      final link = PairingLink.parse('https://app.tunn.sh#t=abc');
      expect(link.secret, 'abc');
      expect(link.origin, 'https://app.tunn.sh');
    });

    for (final bad in [
      '',
      '   ',
      'not a link',
      'ssh tunn.sh',
      'ftp://app.tunn.sh/#t=abc',
      'http://app.tunn.sh/#t=abc',
      'http://localhost:5173/app#t=abc',
      'https://tunn.sh/app#t=abc',
      'https://tunn.sh/app/#t=abc',
      'https://tunn.sh/#t=abc',
      'https://app.tunn.sh/app#t=abc',
      'https://app.tunn.sh/other#t=abc',
      'https://app.tunn.sh/pair#t=abc',
      'https://app.example.com/#t=abc',
      'https:///#t=abc',
    ]) {
      test('rejects ${bad.isEmpty ? 'an empty paste' : '"$bad"'}', () {
        expect(
          () => PairingLink.parse(bad),
          throwsA(isA<PairingLinkException>()),
        );
      });
    }

    test('rejects a link with no secret', () {
      for (final bad in [
        'https://app.tunn.sh',
        'https://app.tunn.sh/',
        'https://app.tunn.sh/#',
        'https://app.tunn.sh/#t=',
        'https://app.tunn.sh/#relay=wss://r.example.com',
      ]) {
        expect(
          () => PairingLink.parse(bad),
          throwsA(
            isA<PairingLinkException>().having(
              (e) => e.message,
              'message',
              contains('missing its secret'),
            ),
          ),
          reason: bad,
        );
      }
    });

    test('rejects a relay that is not a WebSocket address', () {
      expect(
        () => PairingLink.parse(
          'https://app.tunn.sh/#t=abc&relay=https://tunn.sh',
        ),
        throwsA(
          isA<PairingLinkException>().having(
            (e) => e.message,
            'message',
            contains('invalid relay'),
          ),
        ),
      );
    });
  });

  test('hostHeader brackets IPv6 and drops default ports', () {
    expect(hostHeader(Uri.parse('wss://[::1]:9000/v1/pair')), '[::1]:9000');
    expect(
      hostHeader(Uri.parse('ws://example.com:80/v1/pair')),
      'example.com',
    );
    expect(
      hostHeader(Uri.parse('wss://example.com/v1/pair')),
      'example.com',
    );
  });
}
