import 'dart:convert';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';

Map<String, Map<String, Object?>> _indexVectors(Object? rawList) {
  final list = rawList! as List<Object?>;
  final out = <String, Map<String, Object?>>{};
  for (final item in list) {
    final map = (item! as Map<Object?, Object?>).cast<String, Object?>();
    final name = map['name']! as String;
    if (out.containsKey(name)) {
      throw StateError('duplicate vector "$name"');
    }
    out[name] = (map['wire']! as Map<Object?, Object?>).cast<String, Object?>();
  }
  return out;
}

void main() {
  final doc =
      (jsonDecode(
                File(
                  '../testdata/contracts/netcheck_result.json',
                ).readAsStringSync(),
              )
              as Map<Object?, Object?>)
          .cast<String, Object?>();
  final cases = _indexVectors(doc['cases']);
  final edgeCases = _indexVectors(doc['edge_cases']);

  group('netcheck_result.json contract vectors', () {
    test('envelope metadata and case inventory match expected vectors', () {
      expect(doc['version'], 1);
      expect(doc['contract'], 'netcheck_result');
      expect(cases.keys.toList(), const [
        'full_healthy_cone',
        'port22_blocked_fallback443_with_notes',
        'degraded_unclassified_offline',
        'stun_disabled_and_zero_rtt',
        'udp_blocked_min_positive_rtt',
      ]);
      expect(edgeCases.keys.toList(), const [
        'bridge_error_object',
        'missing_relay_and_null_notes',
        'zero_rtt_and_wrong_types',
        'future_unknown_nat_and_ipv6_external',
      ]);
    });

    test('full_healthy_cone', () {
      final wire = cases['full_healthy_cone']!;
      final fromJson = NetcheckResult.fromJson(wire);
      final fromString = NetcheckResult.tryParse(jsonEncode(wire));
      expect(fromString, isNotNull);

      for (final result in [fromJson, fromString!]) {
        expect(result.nat, 'cone');
        expect(result.external, '198.51.100.42:54321');
        expect(result.relayRtt, const Duration(milliseconds: 18));
        expect(result.relayRegion, 'sjc');
        expect(result.notes, isEmpty);
      }
    });

    test('port22_blocked_fallback443_with_notes', () {
      final wire = cases['port22_blocked_fallback443_with_notes']!;
      final result = NetcheckResult.fromJson(wire);

      expect(result.nat, 'symmetric');
      expect(result.external, '192.0.2.55:41000');
      expect(result.relayRtt, isNull);
      expect(result.relayRegion, 'fra');
      expect(result.notes, const [
        'mapped address is not globally routable: 192.0.2.55:41000',
      ]);
    });

    test('degraded_unclassified_offline', () {
      final wire = cases['degraded_unclassified_offline']!;
      final result = NetcheckResult.fromJson(wire);

      expect(result.nat, isEmpty);
      expect(result.external, isEmpty);
      expect(result.relayRtt, isNull);
      expect(result.relayRegion, isEmpty);
      expect(result.notes, const [
        'udp socket: operation not permitted',
        'stun: context deadline exceeded',
      ]);
    });

    test('stun_disabled_and_zero_rtt', () {
      final wire = cases['stun_disabled_and_zero_rtt']!;
      final result = NetcheckResult.fromJson(wire);

      expect(result.nat, 'disabled');
      expect(result.external, isEmpty);
      expect(result.relayRtt, isNull);
      expect(result.relayRegion, 'local');
      expect(result.notes, isEmpty);
    });

    test('udp_blocked_min_positive_rtt', () {
      final wire = cases['udp_blocked_min_positive_rtt']!;
      final result = NetcheckResult.fromJson(wire);

      expect(result.nat, 'udp-blocked');
      expect(result.external, isEmpty);
      expect(result.relayRtt, const Duration(milliseconds: 1));
      expect(result.relayRegion, isEmpty);
      expect(result.notes, isEmpty);
    });

    test('edge: bridge_error_object', () {
      final wire = edgeCases['bridge_error_object']!;
      expect(
        () => NetcheckResult.fromJson(wire),
        throwsA(isA<FormatException>()),
      );
      expect(NetcheckResult.tryParse(jsonEncode(wire)), isNull);
    });

    test('edge: missing_relay_and_null_notes', () {
      final wire = edgeCases['missing_relay_and_null_notes']!;
      final result = NetcheckResult.fromJson(wire);
      expect(NetcheckResult.tryParse(jsonEncode(wire)), isNotNull);

      expect(result.nat, 'unknown');
      expect(result.external, isEmpty);
      expect(result.relayRtt, isNull);
      expect(result.relayRegion, isEmpty);
      expect(result.notes, isEmpty);
    });

    test('edge: zero_rtt_and_wrong_types', () {
      final wire = edgeCases['zero_rtt_and_wrong_types']!;
      final result = NetcheckResult.fromJson(wire);
      expect(NetcheckResult.tryParse(jsonEncode(wire)), isNotNull);

      expect(result.nat, 'cone');
      expect(result.external, isEmpty);
      expect(result.relayRtt, isNull);
      expect(result.relayRegion, isEmpty);
      expect(result.notes, const ['ok']);
    });

    test('edge: future_unknown_nat_and_ipv6_external', () {
      final wire = edgeCases['future_unknown_nat_and_ipv6_external']!;
      final result = NetcheckResult.fromJson(wire);

      expect(result.nat, 'carrier-grade-nat');
      expect(result.external, '[2001:db8::1]:44321');
      expect(result.relayRtt, const Duration(milliseconds: 26));
      expect(result.relayRegion, 'nrt');
      expect(result.notes, isEmpty);
    });
  });
}
