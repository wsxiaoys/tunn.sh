import 'package:flutter_test/flutter_test.dart';

import 'qa_fault_test.dart';
import 'qa_harness.dart';
import 'qa_lifecycle_test.dart';
import 'qa_resilience_test.dart';
import 'qa_route_test.dart';

void main() {
  test('split QA scenario lists cover qaAllScenarios without duplicates', () {
    final allLists = <String, List<String>>{
      'qa_lifecycle_test.dart': qaLifecycleScenarios,
      'qa_route_test.dart': qaRouteScenarios,
      'qa_fault_test.dart': qaFaultScenarios,
      'qa_resilience_test.dart': qaResilienceScenarios,
    };

    final seen = <String, String>{};
    final duplicates = <String>[];
    for (final entry in allLists.entries) {
      for (final name in entry.value) {
        final previous = seen.putIfAbsent(name, () => entry.key);
        if (previous != entry.key) {
          duplicates.add('$name ($previous and ${entry.key})');
        }
      }
      // Also check for duplicates within the same file's list.
      expect(
        entry.value.toSet().length,
        entry.value.length,
        reason: 'Duplicate scenario inside ${entry.key}',
      );
    }

    expect(
      duplicates,
      isEmpty,
      reason: 'Scenarios duplicated across files: ${duplicates.join(', ')}',
    );
    expect(
      seen.keys.toSet(),
      equals(qaAllScenarios.toSet()),
      reason: 'Union of split scenario lists must match qaAllScenarios exactly',
    );
    expect(
      seen.length,
      qaAllScenarios.length,
      reason: 'Total scenario count must match qaAllScenarios.length',
    );
  });
}
