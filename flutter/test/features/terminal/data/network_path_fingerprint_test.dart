import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/network_path_fingerprint.dart';

void main() {
  group('canonicalNetworkPathFingerprint', () {
    test('normalizes interface-list reordering to the same canonical string', () {
      const a = 'satisfied|if=en0:wifi,pdp_ip0:cellular|gw=192.168.1.1|exp=0,con=0';
      const b = 'satisfied|if=pdp_ip0:cellular,en0:wifi|gw=192.168.1.1|con=0,exp=0';

      expect(canonicalNetworkPathFingerprint(a), canonicalNetworkPathFingerprint(b));
      expect(
        canonicalNetworkPathFingerprint(a),
        'satisfied|con=0,exp=0|gw=192.168.1.1|if=en0:wifi,pdp_ip0:cellular',
      );
    });

    test('deduplicates repeated items and tokens', () {
      const withDupes =
          'satisfied|if=en0:wifi,en0:wifi,pdp_ip0:cellular|gw=192.168.1.1,192.168.1.1|exp=0,con=0,exp=0|exp=0,con=0';
      const clean = 'satisfied|if=en0:wifi,pdp_ip0:cellular|gw=192.168.1.1|exp=0,con=0';

      expect(
        canonicalNetworkPathFingerprint(withDupes),
        canonicalNetworkPathFingerprint(clean),
      );
    });

    test('drops link-local, multicast, and bare unspecified address literals', () {
      const baseline = 'satisfied|if=en0:wifi|gw=192.168.1.1|exp=0,con=0';
      const withLinkLocal =
          'satisfied|if=en0:wifi|gw=fe80::1,fe80::2%en0,[fe80::3%en0]:0,192.168.1.1|exp=0,con=0';
      const withMulticastAndUnspec =
          'satisfied|if=en0:wifi|gw=ff02::1,ff02::2%en0,::,[::]:0,192.168.1.1|exp=0,con=0';

      final expected = canonicalNetworkPathFingerprint(baseline);
      expect(canonicalNetworkPathFingerprint(withLinkLocal), expected);
      expect(canonicalNetworkPathFingerprint(withMulticastAndUnspec), expected);
    });

    test('drops gateway token completely when all gateways are non-actionable', () {
      const noGw = 'satisfied|if=en0:wifi|gw=|exp=0,con=0';
      const linkLocalOnly = 'satisfied|if=en0:wifi|gw=fe80::1%en0,ff02::1,::|exp=0,con=0';

      expect(
        canonicalNetworkPathFingerprint(linkLocalOnly),
        canonicalNetworkPathFingerprint(noGw),
      );
      expect(
        canonicalNetworkPathFingerprint(linkLocalOnly),
        'satisfied|con=0,exp=0|if=en0:wifi',
      );
    });

    test('preserves loopback ::1, IPv4, global IPv6, and non-address items', () {
      const fp = 'satisfied|if=en0:wifi,lo0:loopback|gw=::1,192.168.1.1,2001:db8::1|exp=0,con=1|udp';

      expect(
        canonicalNetworkPathFingerprint(fp),
        'satisfied|con=1,exp=0|gw=192.168.1.1,2001:db8::1,::1|if=en0:wifi,lo0:loopback|udp',
      );
    });

    test('canonicalizes and de-noises Android fingerprint grammar', () {
      const a =
          'net=42|if=wlan0|addr=192.168.1.5/24,fe80::1/64|rt=0.0.0.0/0->192.168.1.1@wlan0|cap=VALIDATED,INTERNET';
      const b =
          'net=42|cap=INTERNET,VALIDATED,INTERNET|rt=0.0.0.0/0->192.168.1.1@wlan0|addr=fe80::abcd/64,192.168.1.5/24|if=wlan0';

      expect(canonicalNetworkPathFingerprint(a), canonicalNetworkPathFingerprint(b));
      expect(
        canonicalNetworkPathFingerprint(a),
        'net=42|addr=192.168.1.5/24|cap=INTERNET,VALIDATED|if=wlan0|rt=0.0.0.0/0->192.168.1.1@wlan0',
      );
    });

    test('preserves primary interface priority while canonicalizing secondary interface reordering', () {
      const wifiPrimary =
          'satisfied|primary=en0:wifi|if=en0:wifi,pdp_ip0:cellular,utun0:other|gw=192.168.1.1|exp=0,con=0';
      const wifiPrimarySecondaryReordered =
          'satisfied|primary=en0:wifi|if=en0:wifi,utun0:other,pdp_ip0:cellular|gw=192.168.1.1|con=0,exp=0';
      const cellPrimary =
          'satisfied|primary=pdp_ip0:cellular|if=pdp_ip0:cellular,en0:wifi,utun0:other|gw=192.168.1.1|exp=0,con=0';

      // Benign reordering of secondary interfaces still collapses.
      expect(
        canonicalNetworkPathFingerprint(wifiPrimary),
        canonicalNetworkPathFingerprint(wifiPrimarySecondaryReordered),
      );
      // Primary interface switch changes the canonical fingerprint even when
      // the full interface set and flags are otherwise identical.
      expect(
        canonicalNetworkPathFingerprint(wifiPrimary),
        isNot(canonicalNetworkPathFingerprint(cellPrimary)),
      );
      expect(
        canonicalNetworkPathFingerprint(cellPrimary),
        contains('|primary=pdp_ip0:cellular'),
      );
    });

    test('handles unsatisfied, lost, empty, and malformed inputs without throwing', () {
      expect(canonicalNetworkPathFingerprint('unsatisfied'), 'unsatisfied');
      expect(canonicalNetworkPathFingerprint('lost'), 'lost');
      expect(canonicalNetworkPathFingerprint(''), '');
      expect(canonicalNetworkPathFingerprint('   '), '');
      expect(canonicalNetworkPathFingerprint('|||'), '');
      expect(
        canonicalNetworkPathFingerprint('weird|=foo|[]|[fe80::1|///'),
        'weird|///|=foo|[]|[fe80::1',
      );
    });
  });

  group('canonicalNetworkPathSnapshot', () {
    test('produces identical canonical string to string grammar for Apple paths', () {
      const legacy =
          'satisfied|primary=en0:wifi|if=en0:wifi,pdp_ip0:cellular|gw=fe80::1%en0,192.168.1.1,ff02::1,::|exp=0,con=1';
      final fromSnapshot = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        primaryInterface: 'en0:wifi',
        interfaces: const ['pdp_ip0:cellular', 'en0:wifi', 'en0:wifi'],
        gateways: const ['[fe80::1%en0]:0', '192.168.1.1', 'ff02::1', '::'],
        isExpensive: false,
        isConstrained: true,
      );

      expect(fromSnapshot, canonicalNetworkPathFingerprint(legacy));
      expect(
        fromSnapshot,
        'satisfied|con=1,exp=0|gw=192.168.1.1|if=en0:wifi,pdp_ip0:cellular|primary=en0:wifi',
      );
    });

    test('produces identical canonical string to string grammar for Android paths', () {
      const legacy =
          'net=42|if=wlan0|addr=192.168.1.5/24,fe80::1/64|rt=0.0.0.0/0->192.168.1.1@wlan0|cap=VALIDATED,INTERNET';
      final fromSnapshot = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        networkHandle: 42,
        interfaces: const ['wlan0'],
        linkAddresses: const ['fe80::abcd/64', '192.168.1.5/24'],
        routes: const ['0.0.0.0/0->192.168.1.1@wlan0'],
        capabilities: const ['VALIDATED', 'INTERNET', 'INTERNET'],
      );

      expect(fromSnapshot, canonicalNetworkPathFingerprint(legacy));
      expect(
        fromSnapshot,
        'net=42|addr=192.168.1.5/24|cap=INTERNET,VALIDATED|if=wlan0|rt=0.0.0.0/0->192.168.1.1@wlan0',
      );
    });

    test('preserves primary interface priority while collapsing secondary reorder', () {
      final wifiPrimary = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        primaryInterface: 'en0:wifi',
        interfaces: const ['en0:wifi', 'pdp_ip0:cellular', 'utun0:other'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      final wifiPrimaryReordered = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        primaryInterface: 'en0:wifi',
        interfaces: const ['en0:wifi', 'utun0:other', 'pdp_ip0:cellular'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      final cellPrimary = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        primaryInterface: 'pdp_ip0:cellular',
        interfaces: const ['pdp_ip0:cellular', 'en0:wifi', 'utun0:other'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );

      expect(wifiPrimary, wifiPrimaryReordered);
      expect(wifiPrimary, isNot(cellPrimary));
    });

    test('returns unsatisfied and lost markers directly regardless of extra fields', () {
      expect(
        canonicalNetworkPathSnapshot(
          status: 'unsatisfied',
          interfaces: const ['en0:wifi'],
        ),
        'unsatisfied',
      );
      expect(
        canonicalNetworkPathSnapshot(
          status: 'lost',
          networkHandle: 99,
        ),
        'lost',
      );
    });
  });

  group('NetworkPathChangeFilter', () {
    late DateTime now;
    late NetworkPathChangeFilter filter;

    setUp(() {
      now = DateTime.utc(2026, 1, 1, 12);
      filter = NetworkPathChangeFilter(clock: () => now);
    });

    test('first call is actionable; benign reorder/duplicate/link-local churn is suppressed', () {
      expect(
        filter.isActionable(
          'satisfied|if=en0:wifi,pdp_ip0:cellular|gw=192.168.1.1|exp=0,con=0',
        ),
        isTrue,
      );

      // Reordered interfaces + duplicates + link-local/multicast/:: churn.
      now = now.add(const Duration(milliseconds: 500));
      expect(
        filter.isActionable(
          'satisfied|if=pdp_ip0:cellular,en0:wifi,en0:wifi|gw=fe80::1%en0,ff02::1,::,192.168.1.1|con=0,exp=0',
        ),
        isFalse,
      );
    });

    test('genuinely different path (wifi -> cellular or global gateway change) is actionable', () {
      expect(
        filter.isActionable('satisfied|if=en0:wifi|gw=192.168.1.1|exp=0,con=0'),
        isTrue,
      );

      now = now.add(const Duration(milliseconds: 100));
      expect(
        filter.isActionable('satisfied|if=pdp_ip0:cellular|gw=10.0.0.1|exp=1,con=0'),
        isTrue,
      );

      // Global gateway change on the same interface is also actionable.
      now = now.add(const Duration(milliseconds: 100));
      expect(
        filter.isActionable('satisfied|if=pdp_ip0:cellular|gw=2001:db8::99|exp=1,con=0'),
        isTrue,
      );
    });

    test('exp/con flag changes remain actionable', () {
      expect(
        filter.isActionable('satisfied|if=en0:wifi|gw=192.168.1.1|exp=0,con=0'),
        isTrue,
      );

      now = now.add(const Duration(milliseconds: 200));
      expect(
        filter.isActionable('satisfied|if=en0:wifi|gw=192.168.1.1|exp=1,con=0'),
        isTrue,
      );

      now = now.add(const Duration(milliseconds: 200));
      expect(
        filter.isActionable('satisfied|if=en0:wifi|gw=192.168.1.1|exp=1,con=1'),
        isTrue,
      );
    });

    test('Android grammar de-noises within churn window and allows real change', () {
      expect(
        filter.isActionable(
          'net=42|if=wlan0|addr=192.168.1.5/24,fe80::1/64|rt=0.0.0.0/0->192.168.1.1@wlan0|cap=INTERNET,VALIDATED',
        ),
        isTrue,
      );

      now = now.add(const Duration(milliseconds: 300));
      expect(
        filter.isActionable(
          'net=42|if=wlan0|addr=fe80::9/64,192.168.1.5/24|rt=0.0.0.0/0->192.168.1.1@wlan0|cap=VALIDATED,INTERNET',
        ),
        isFalse,
      );

      now = now.add(const Duration(milliseconds: 300));
      expect(
        filter.isActionable(
          'net=43|if=rmnet0|addr=10.20.30.40/32|rt=0.0.0.0/0->10.20.30.1@rmnet0|cap=INTERNET,VALIDATED',
        ),
        isTrue,
      );
    });

    test('unsatisfied and lost markers reset baseline without emitting so following satisfied path is actionable', () {
      const wifi = 'satisfied|if=en0:wifi|gw=192.168.1.1|exp=0,con=0';

      expect(filter.isActionable('unsatisfied'), isFalse);
      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable(wifi), isTrue);

      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable('unsatisfied'), isFalse);
      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable(wifi), isTrue);

      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable('lost'), isFalse);
      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable(wifi), isTrue);
    });

    test('backward wall-clock step does not suppress subsequent fingerprint', () {
      const fp = 'satisfied|if=en0:wifi|gw=192.168.1.1|exp=0,con=0';
      expect(filter.isActionable(fp), isTrue);

      now = now.subtract(const Duration(seconds: 5));
      expect(filter.isActionable(fp), isTrue);
    });

    test('damps rapid A -> B -> A oscillation within churnWindow', () {
      const a = 'satisfied|if=en0:wifi|gw=192.168.1.1|exp=0,con=0';
      const b = 'satisfied|if=pdp_ip0:cellular|gw=10.0.0.1|exp=1,con=0';

      expect(filter.isActionable(a), isTrue);
      now = now.add(const Duration(milliseconds: 200));
      expect(filter.isActionable(b), isTrue);
      now = now.add(const Duration(milliseconds: 200));
      expect(filter.isActionable(a), isFalse);
      now = now.add(const Duration(milliseconds: 200));
      expect(filter.isActionable(b), isFalse);
    });

    test('identical canonical becomes actionable again once churnWindow elapses', () {
      const fp = 'satisfied|if=en0:wifi|gw=192.168.1.1|exp=0,con=0';
      expect(filter.isActionable(fp), isTrue);

      now = now.add(const Duration(milliseconds: 1999));
      expect(filter.isActionable(fp), isFalse);

      now = now.add(const Duration(milliseconds: 1));
      expect(filter.isActionable(fp), isTrue);
    });

    test('malformed and empty inputs fall back to plain comparison without throwing', () {
      expect(filter.isActionable('  unknown-junk  '), isTrue);
      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable('unknown-junk'), isFalse);
      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable('different-junk'), isTrue);
    });

    test('seedBaseline records initial path without emitting and suppresses benign refresh', () {
      const wifi = 'satisfied|if=en0:wifi|gw=192.168.1.1|exp=0,con=0';
      const cell = 'satisfied|if=pdp_ip0:cellular|gw=10.0.0.1|exp=1,con=0';

      filter.seedBaseline(wifi);
      now = now.add(const Duration(milliseconds: 200));
      expect(
        filter.isActionable(
          'satisfied|if=en0:wifi|gw=fe80::1%en0,192.168.1.1|con=0,exp=0',
        ),
        isFalse,
      );

      now = now.add(const Duration(milliseconds: 200));
      expect(filter.isActionable(cell), isTrue);
    });

    test('reset clears baseline so identical canonical is immediately actionable again', () {
      const fp = 'satisfied|if=en0:wifi|gw=192.168.1.1|exp=0,con=0';
      expect(filter.isActionable(fp), isTrue);
      expect(filter.isActionable(fp), isFalse);

      filter.reset();
      expect(filter.isActionable(fp), isTrue);
    });
  });
}
