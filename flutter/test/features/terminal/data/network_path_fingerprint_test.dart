import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/network_path_fingerprint.dart';

void main() {
  group('canonicalNetworkPathSnapshot', () {
    test('normalizes interface-list reordering and deduplicates items', () {
      final a = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi', 'pdp_ip0:cellular'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      final b = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['pdp_ip0:cellular', 'en0:wifi', 'en0:wifi'],
        gateways: const ['192.168.1.1', '192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );

      expect(a, b);
      expect(
        a,
        'satisfied|con=0,exp=0|gw=192.168.1.1|if=en0:wifi,pdp_ip0:cellular',
      );
    });

    test('drops link-local, multicast, and bare unspecified address literals', () {
      final baseline = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      final withLinkLocal = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const [
          'fe80::1',
          'fe80::2%en0',
          '[fe80::3%en0]:0',
          '192.168.1.1',
        ],
        isExpensive: false,
        isConstrained: false,
      );
      final withMulticastAndUnspec = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const [
          'ff02::1',
          'ff02::2%en0',
          '::',
          '[::]:0',
          '192.168.1.1',
        ],
        isExpensive: false,
        isConstrained: false,
      );

      expect(withLinkLocal, baseline);
      expect(withMulticastAndUnspec, baseline);
    });

    test('drops gateway token completely when all gateways are non-actionable', () {
      final noGw = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        isExpensive: false,
        isConstrained: false,
      );
      final linkLocalOnly = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['fe80::1%en0', 'ff02::1', '::'],
        isExpensive: false,
        isConstrained: false,
      );

      expect(linkLocalOnly, noGw);
      expect(linkLocalOnly, 'satisfied|con=0,exp=0|if=en0:wifi');
    });

    test('preserves loopback ::1, IPv4, global IPv6, and primary interface on Apple paths', () {
      final snap = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        primaryInterface: 'en0:wifi',
        interfaces: const ['pdp_ip0:cellular', 'en0:wifi', 'lo0:loopback'],
        gateways: const ['::1', '192.168.1.1', '2001:db8::1', '[fe80::1%en0]:0'],
        isExpensive: false,
        isConstrained: true,
      );

      expect(
        snap,
        'satisfied|con=1,exp=0|gw=192.168.1.1,2001:db8::1,::1|if=en0:wifi,lo0:loopback,pdp_ip0:cellular|primary=en0:wifi',
      );
    });

    test('canonicalizes and de-noises Android snapshots', () {
      final a = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        networkHandle: 42,
        interfaces: const ['wlan0'],
        linkAddresses: const ['192.168.1.5/24', 'fe80::1/64'],
        routes: const ['0.0.0.0/0->192.168.1.1@wlan0'],
        capabilities: const ['VALIDATED', 'INTERNET'],
      );
      final b = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        networkHandle: 42,
        interfaces: const ['wlan0'],
        linkAddresses: const ['fe80::abcd/64', '192.168.1.5/24'],
        routes: const ['0.0.0.0/0->192.168.1.1@wlan0'],
        capabilities: const ['INTERNET', 'VALIDATED', 'INTERNET'],
      );

      expect(a, b);
      expect(
        a,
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
      expect(cellPrimary, contains('|primary=pdp_ip0:cellular'));
    });

    test('handles unsatisfied, lost, empty, and malformed address literals without throwing', () {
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
      expect(canonicalNetworkPathSnapshot(status: ''), '');
      expect(canonicalNetworkPathSnapshot(status: '   '), '');
      expect(
        canonicalNetworkPathSnapshot(
          status: 'satisfied',
          gateways: const ['[]', '[fe80::1', '///', '  '],
        ),
        'satisfied|gw=///,[],[fe80::1',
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
      final first = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi', 'pdp_ip0:cellular'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      final benignRefresh = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['pdp_ip0:cellular', 'en0:wifi', 'en0:wifi'],
        gateways: const ['fe80::1%en0', 'ff02::1', '::', '192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );

      expect(filter.isActionable(first), isTrue);

      now = now.add(const Duration(milliseconds: 500));
      expect(filter.isActionable(benignRefresh), isFalse);
    });

    test('genuinely different path (wifi -> cellular or global gateway change) is actionable', () {
      final wifi = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      final cell = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['pdp_ip0:cellular'],
        gateways: const ['10.0.0.1'],
        isExpensive: true,
        isConstrained: false,
      );
      final cellNewGw = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['pdp_ip0:cellular'],
        gateways: const ['2001:db8::99'],
        isExpensive: true,
        isConstrained: false,
      );

      expect(filter.isActionable(wifi), isTrue);

      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable(cell), isTrue);

      // Global gateway change on the same interface is also actionable.
      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable(cellNewGw), isTrue);
    });

    test('exp/con flag changes remain actionable', () {
      final base = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      final expensive = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['192.168.1.1'],
        isExpensive: true,
        isConstrained: false,
      );
      final constrained = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['192.168.1.1'],
        isExpensive: true,
        isConstrained: true,
      );

      expect(filter.isActionable(base), isTrue);

      now = now.add(const Duration(milliseconds: 200));
      expect(filter.isActionable(expensive), isTrue);

      now = now.add(const Duration(milliseconds: 200));
      expect(filter.isActionable(constrained), isTrue);
    });

    test('Android snapshots de-noise within churn window and allow real change', () {
      final wlanA = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        networkHandle: 42,
        interfaces: const ['wlan0'],
        linkAddresses: const ['192.168.1.5/24', 'fe80::1/64'],
        routes: const ['0.0.0.0/0->192.168.1.1@wlan0'],
        capabilities: const ['INTERNET', 'VALIDATED'],
      );
      final wlanB = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        networkHandle: 42,
        interfaces: const ['wlan0'],
        linkAddresses: const ['fe80::9/64', '192.168.1.5/24'],
        routes: const ['0.0.0.0/0->192.168.1.1@wlan0'],
        capabilities: const ['VALIDATED', 'INTERNET'],
      );
      final cellular = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        networkHandle: 43,
        interfaces: const ['rmnet0'],
        linkAddresses: const ['10.20.30.40/32'],
        routes: const ['0.0.0.0/0->10.20.30.1@rmnet0'],
        capabilities: const ['INTERNET', 'VALIDATED'],
      );

      expect(filter.isActionable(wlanA), isTrue);

      now = now.add(const Duration(milliseconds: 300));
      expect(filter.isActionable(wlanB), isFalse);

      now = now.add(const Duration(milliseconds: 300));
      expect(filter.isActionable(cellular), isTrue);
    });

    test('unsatisfied and lost markers reset baseline without emitting so following satisfied path is actionable', () {
      final wifi = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      final unsatisfied = canonicalNetworkPathSnapshot(status: 'unsatisfied');
      final lost = canonicalNetworkPathSnapshot(status: 'lost');

      expect(filter.isActionable(unsatisfied), isFalse);
      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable(wifi), isTrue);

      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable(unsatisfied), isFalse);
      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable(wifi), isTrue);

      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable(lost), isFalse);
      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable(wifi), isTrue);
    });

    test('backward wall-clock step does not suppress subsequent fingerprint', () {
      final fp = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      expect(filter.isActionable(fp), isTrue);

      now = now.subtract(const Duration(seconds: 5));
      expect(filter.isActionable(fp), isTrue);
    });

    test('damps rapid A -> B -> A oscillation within churnWindow', () {
      final a = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      final b = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['pdp_ip0:cellular'],
        gateways: const ['10.0.0.1'],
        isExpensive: true,
        isConstrained: false,
      );

      expect(filter.isActionable(a), isTrue);
      now = now.add(const Duration(milliseconds: 200));
      expect(filter.isActionable(b), isTrue);
      now = now.add(const Duration(milliseconds: 200));
      expect(filter.isActionable(a), isFalse);
      now = now.add(const Duration(milliseconds: 200));
      expect(filter.isActionable(b), isFalse);
    });

    test('identical canonical becomes actionable again once churnWindow elapses', () {
      final fp = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      expect(filter.isActionable(fp), isTrue);

      now = now.add(const Duration(milliseconds: 1999));
      expect(filter.isActionable(fp), isFalse);

      now = now.add(const Duration(milliseconds: 1));
      expect(filter.isActionable(fp), isTrue);
    });

    test('handles whitespace-padded and arbitrary canonical strings without throwing', () {
      expect(filter.isActionable('  unknown-junk  '), isTrue);
      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable('unknown-junk'), isFalse);
      now = now.add(const Duration(milliseconds: 100));
      expect(filter.isActionable('different-junk'), isTrue);
    });

    test('seedBaseline records initial path without emitting and suppresses benign refresh', () {
      final wifi = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      final wifiRefresh = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['fe80::1%en0', '192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      final cell = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['pdp_ip0:cellular'],
        gateways: const ['10.0.0.1'],
        isExpensive: true,
        isConstrained: false,
      );

      filter.seedBaseline(wifi);
      now = now.add(const Duration(milliseconds: 200));
      expect(filter.isActionable(wifiRefresh), isFalse);

      now = now.add(const Duration(milliseconds: 200));
      expect(filter.isActionable(cell), isTrue);
    });

    test('reset clears baseline so identical canonical is immediately actionable again', () {
      final fp = canonicalNetworkPathSnapshot(
        status: 'satisfied',
        interfaces: const ['en0:wifi'],
        gateways: const ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      );
      expect(filter.isActionable(fp), isTrue);
      expect(filter.isActionable(fp), isFalse);

      filter.reset();
      expect(filter.isActionable(fp), isTrue);
    });
  });
}
