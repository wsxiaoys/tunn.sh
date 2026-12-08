import 'dart:convert';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';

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
                  '../testdata/contracts/node_stats.json',
                ).readAsStringSync(),
              )
              as Map<Object?, Object?>)
          .cast<String, Object?>();
  final cases = _indexVectors(doc['cases']);
  final edgeCases = _indexVectors(doc['edge_cases']);

  group('node_stats.json contract vectors', () {
    test('envelope metadata and case inventory match expected vectors', () {
      expect(doc['version'], 1);
      expect(doc['contract'], 'node_stats');
      expect(cases.keys.toList(), const [
        'typical_sample',
        'all_unavailable',
        'partial_metrics',
        'zero_boundaries',
        'max_boundaries',
      ]);
      expect(edgeCases.keys.toList(), const [
        'missing_all_fields',
        'null_and_wrong_types',
        'partial_missing_fields',
      ]);
    });

    test('typical_sample', () {
      final stats = NodeStats.fromJson(cases['typical_sample']!);
      expect(stats, const NodeStats(cpu: 24, mem: 61, disk: 48));
      expect(stats.hasAny, isTrue);
    });

    test('all_unavailable', () {
      final stats = NodeStats.fromJson(cases['all_unavailable']!);
      expect(stats, const NodeStats(cpu: -1, mem: -1, disk: -1));
      expect(stats.hasAny, isFalse);
    });

    test('partial_metrics', () {
      final stats = NodeStats.fromJson(cases['partial_metrics']!);
      expect(stats, const NodeStats(cpu: -1, mem: 42, disk: -1));
      expect(stats.hasAny, isTrue);
    });

    test('zero_boundaries', () {
      final stats = NodeStats.fromJson(cases['zero_boundaries']!);
      expect(stats, const NodeStats(cpu: 0, mem: 0, disk: 0));
      expect(stats.hasAny, isTrue);
    });

    test('max_boundaries', () {
      final stats = NodeStats.fromJson(cases['max_boundaries']!);
      expect(stats, const NodeStats(cpu: 100, mem: 100, disk: 100));
      expect(stats.hasAny, isTrue);
    });

    test('edge: missing_all_fields', () {
      final stats = NodeStats.fromJson(edgeCases['missing_all_fields']!);
      expect(stats, const NodeStats(cpu: -1, mem: -1, disk: -1));
      expect(stats.hasAny, isFalse);
    });

    test('edge: null_and_wrong_types', () {
      final stats = NodeStats.fromJson(edgeCases['null_and_wrong_types']!);
      expect(stats, const NodeStats(cpu: -1, mem: -1, disk: -1));
      expect(stats.hasAny, isFalse);
    });

    test('edge: partial_missing_fields', () {
      final stats = NodeStats.fromJson(edgeCases['partial_missing_fields']!);
      expect(stats, const NodeStats(cpu: 0, mem: -1, disk: -1));
      expect(stats.hasAny, isTrue);
    });
  });
}
