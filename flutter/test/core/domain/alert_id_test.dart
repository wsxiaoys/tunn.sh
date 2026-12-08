import 'dart:convert';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/alert_id.dart';

void main() {
  group('computeAlertEnvelopeId', () {
    test('matches all Go alert_envelope golden vectors', () {
      final file = File('../testdata/envelopes/vectors.json');
      expect(file.existsSync(), isTrue, reason: 'expected ${file.path}');
      final doc = jsonDecode(file.readAsStringSync()) as Map<String, Object?>;
      final alertSection = doc['alert_envelope']! as Map<String, Object?>;
      final valid = alertSection['valid']! as List<Object?>;
      expect(valid.length, greaterThanOrEqualTo(5));

      for (final item in valid) {
        final vec = item! as Map<String, Object?>;
        final expectedAgent = vec['expected_agent']! as Map<String, Object?>;
        final got = computeAlertEnvelopeId(
          roomId: vec['room_id']! as String,
          nodeName: vec['node_name']! as String,
          tab: expectedAgent['tab']! as String,
          state: expectedAgent['state']! as String,
          since: (expectedAgent['since'] as String?) ?? '',
        );
        expect(got, vec['id'], reason: 'mismatch for ${vec['name']}');
        expect(got.length, 32);
      }
    });

    test('uses NUL field delimiters to prevent boundary collisions', () {
      final id1 = computeAlertEnvelopeId(
        roomId: 'room',
        nodeName: 'node',
        tab: 'tab-1',
        state: 'blocked',
        since: '2026-12-04T12:00:00Z',
      );
      final id2 = computeAlertEnvelopeId(
        roomId: 'roo',
        nodeName: 'mnode',
        tab: 'tab-1',
        state: 'blocked',
        since: '2026-12-04T12:00:00Z',
      );
      expect(id1, isNot(id2));
      expect(RegExp(r'^[0-9a-f]{32}$').hasMatch(id1), isTrue);
    });
  });
}
