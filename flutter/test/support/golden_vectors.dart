import 'dart:convert';
import 'dart:io';

/// Loads and decodes a contract golden JSON file from
/// `../testdata/contracts/<contractName>.json`.
Map<String, Object?> loadGoldenContractDoc(String contractName) {
  return (jsonDecode(
            File('../testdata/contracts/$contractName.json').readAsStringSync(),
          )
          as Map<Object?, Object?>)
      .cast<String, Object?>();
}

/// Indexes a list of `{name, wire}` contract vectors by `name`, throwing a
/// [StateError] if duplicate vector names are encountered.
Map<String, Map<String, Object?>> indexGoldenVectors(Object? rawList) {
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
