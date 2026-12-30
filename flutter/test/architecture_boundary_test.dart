import 'dart:io';

import 'package:flutter_test/flutter_test.dart';

const String _packagePrefix = 'package:tunn_app/';

const Set<String> _forbiddenDomainFlutterPackages = <String>{
  'package:flutter/material.dart',
  'package:flutter/widgets.dart',
  'package:flutter/cupertino.dart',
};

const Set<String> _forbiddenDomainPackagePrefixes = <String>{
  'package:dartssh2/',
  'package:ffi/',
};

const Set<String> _forbiddenPresentationPackagePrefixes = <String>{
  'package:dartssh2/',
};

const Set<String> _forbiddenPresentationDartLibraries = <String>{
  'dart:ffi',
};

const Set<String> _forbiddenPresentationCorePrefixes = <String>{
  'core/ssh/',
  'core/storage/',
};

final RegExp _domainLayerPattern = RegExp(r'^(?:features/[^/]+|core)/domain/');
final RegExp _featurePresentationPattern = RegExp(
  r'^features/[^/]+/presentation/',
);
final RegExp _featureDataPattern = RegExp(r'^features/([^/]+)/data/');
final RegExp _strictDataLayerPattern = RegExp(
  r'^(?:features/[^/]+|core)/data/',
);
final RegExp _strictPresentationLayerPattern = RegExp(
  r'^(?:features/[^/]+|core)/presentation/',
);
final RegExp _dataLayerPattern = RegExp(r'(?:^|/)data/');
final RegExp _presentationLayerPattern = RegExp(r'(?:^|/)presentation/');
final RegExp _featureNamePattern = RegExp(r'^features/([^/]+)/');

void main() {
  group('Architecture boundaries', () {
    late final List<String> libFiles;
    late final Map<String, List<_ResolvedDirective>> directivesByFile;

    setUpAll(() {
      final libDir = _resolveLibDir();
      final files =
          libDir
              .listSync(recursive: true, followLinks: false)
              .whereType<File>()
              .where((file) => file.path.endsWith('.dart'))
              .toList()
            ..sort((a, b) => a.path.compareTo(b.path));

      expect(
        files,
        isNotEmpty,
        reason: 'Expected at least one .dart file under ${libDir.path}.',
      );

      final libPrefix = '${_toPosixPath(libDir.path)}/';
      final relativePaths = <String>[];
      final parsed = <String, List<_ResolvedDirective>>{};

      for (final file in files) {
        final posixPath = _toPosixPath(file.path);
        expect(
          posixPath.startsWith(libPrefix),
          isTrue,
          reason: 'Expected $posixPath to be inside $libPrefix.',
        );
        final relativePath = posixPath.substring(libPrefix.length);
        relativePaths.add(relativePath);
        parsed[relativePath] = _extractAndResolveDirectives(
          file.readAsStringSync(),
          relativePath,
        );
      }

      relativePaths.sort();
      libFiles = List<String>.unmodifiable(relativePaths);
      directivesByFile = Map<String, List<_ResolvedDirective>>.unmodifiable(
        parsed,
      );
    });

    test('zero files under lib/ import package:dartssh2', () {
      final violations = <String>[];
      for (final file in libFiles) {
        for (final directive in directivesByFile[file]!) {
          if (directive.rawUri.startsWith('package:dartssh2/')) {
            violations.add(
              '  $file -> ${directive.rawUri} (${directive.kind})',
            );
          }
        }
      }
      expect(
        violations,
        isEmpty,
        reason:
            'package:dartssh2 has been removed; all inner SSH/SFTP runs in cmd/libtunn:\n'
            '${violations.join('\n')}',
      );
    });

    test('core/ never depends on features/ or app/', () {
      final violations = <String>[];

      for (final file in libFiles) {
        if (!file.startsWith('core/')) continue;
        for (final directive in directivesByFile[file]!) {
          final target = directive.internalPath;
          if (target == null) continue;
          if (target.startsWith('features/') || target.startsWith('app/')) {
            violations.add(
              '  $file -> $target (${directive.kind} \'${directive.rawUri}\')',
            );
          }
        }
      }

      expect(
        violations,
        isEmpty,
        reason:
            'core/ must never depend on features/ or app/:\n'
            '${violations.join('\n')}',
      );
    });

    test(
      'domain/ (features/*/domain/ and core/domain/) never depends on data/, presentation/, Flutter UI, or transport/crypto/FFI packages',
      () {
        final violations = <String>[];

        for (final file in libFiles) {
          if (!_domainLayerPattern.hasMatch(file)) continue;
          for (final directive in directivesByFile[file]!) {
            final target = directive.internalPath;
            if (target != null) {
              if (_dataLayerPattern.hasMatch(target) ||
                  _presentationLayerPattern.hasMatch(target)) {
                violations.add(
                  '  $file -> $target (${directive.kind} \'${directive.rawUri}\')',
                );
              }
            } else if (_forbiddenDomainFlutterPackages.contains(
                  directive.rawUri,
                ) ||
                _forbiddenDomainPackagePrefixes.any(
                  directive.rawUri.startsWith,
                )) {
              violations.add(
                '  $file -> ${directive.rawUri} (${directive.kind})',
              );
            }
          }
        }

        expect(
          violations,
          isEmpty,
          reason:
              'domain/ (features/*/domain/ and core/domain/) must stay pure '
              'and must not depend on data/, presentation/, Flutter UI '
              'widget packages, or third-party transport/crypto/FFI packages '
              '(dartssh2, ffi):\n'
              '${violations.join('\n')}',
        );
      },
    );

    test(
      'features/*/presentation/ never directly depends on data/',
      () {
        final violations = <String>[];

        for (final file in libFiles) {
          if (!_featurePresentationPattern.hasMatch(file)) continue;
          for (final directive in directivesByFile[file]!) {
            final target = directive.internalPath;
            if (target == null || !_dataLayerPattern.hasMatch(target)) continue;
            violations.add(
              '  $file -> $target (${directive.kind} \'${directive.rawUri}\')',
            );
          }
        }

        expect(
          violations,
          isEmpty,
          reason:
              'features/*/presentation/ must not directly depend on data/:\n'
              '${violations.join('\n')}',
        );
      },
    );

    test(
      'features/*/presentation/ never depends on dartssh2, dart:ffi, core/ssh/, or core/storage/',
      () {
        final violations = <String>[];

        for (final file in libFiles) {
          if (!_featurePresentationPattern.hasMatch(file)) continue;
          for (final directive in directivesByFile[file]!) {
            final target = directive.internalPath;
            if (target != null) {
              if (_forbiddenPresentationCorePrefixes.any(target.startsWith)) {
                violations.add(
                  '  $file -> $target (${directive.kind} \'${directive.rawUri}\')',
                );
              }
            } else if (_forbiddenPresentationDartLibraries.contains(
                  directive.rawUri,
                ) ||
                _forbiddenPresentationPackagePrefixes.any(
                  directive.rawUri.startsWith,
                )) {
              violations.add(
                '  $file -> ${directive.rawUri} (${directive.kind})',
              );
            }
          }
        }

        expect(
          violations,
          isEmpty,
          reason:
              'features/*/presentation/ must not depend on dartssh2, dart:ffi, '
              'core/ssh/, or core/storage/:\n'
              '${violations.join('\n')}',
        );
      },
    );

    test(
      'data/ (features/*/data/ and core/data/) never depends on presentation/ (features/*/presentation/ or core/presentation/)',
      () {
        final violations = <String>[];

        for (final file in libFiles) {
          if (!_strictDataLayerPattern.hasMatch(file)) continue;
          for (final directive in directivesByFile[file]!) {
            final target = directive.internalPath;
            if (target == null) continue;
            if (_strictPresentationLayerPattern.hasMatch(target)) {
              violations.add(
                '  $file -> $target (${directive.kind} \'${directive.rawUri}\')',
              );
            }
          }
        }

        expect(
          violations,
          isEmpty,
          reason:
              'data/ must never depend on presentation/:\n'
              '${violations.join('\n')}',
        );
      },
    );

    test(
      'app/ (outside app_dependencies.dart) never directly imports features/*/data/ or core/ssh/',
      () {
        final violations = <String>[];

        for (final file in libFiles) {
          if (!file.startsWith('app/') || file == 'app/app_dependencies.dart') {
            continue;
          }
          for (final directive in directivesByFile[file]!) {
            final target = directive.internalPath;
            if (target == null) continue;
            if (_featureDataPattern.hasMatch(target) ||
                target.startsWith('core/ssh/')) {
              violations.add(
                '  $file -> $target (${directive.kind} \'${directive.rawUri}\')',
              );
            }
          }
        }

        expect(
          violations,
          isEmpty,
          reason:
              'Only app/app_dependencies.dart (composition root) may import '
              'features/*/data/ or core/ssh/:\n'
              '${violations.join('\n')}',
        );
      },
    );

    test(
      'features/*/data/ never directly imports another feature\'s data/',
      () {
        final violations = <String>[];

        for (final file in libFiles) {
          final srcMatch = _featureDataPattern.firstMatch(file);
          if (srcMatch == null) continue;
          final srcFeature = srcMatch.group(1)!;
          for (final directive in directivesByFile[file]!) {
            final target = directive.internalPath;
            if (target == null) continue;
            final dstMatch = _featureDataPattern.firstMatch(target);
            if (dstMatch != null && dstMatch.group(1) != srcFeature) {
              violations.add(
                '  $file -> $target (${directive.kind} \'${directive.rawUri}\')',
              );
            }
          }
        }

        expect(
          violations,
          isEmpty,
          reason:
              'features/*/data/ must not import another feature\'s data/ '
              'directly (decouple via domain interfaces or compose in '
              'app_dependencies.dart):\n'
              '${violations.join('\n')}',
        );
      },
    );

    test('file-level import/export graph in flutter/lib/ is strictly acyclic', () {
      final fileGraph = <String, Set<String>>{};
      for (final file in libFiles) {
        final targets = fileGraph.putIfAbsent(file, () => <String>{});
        for (final directive in directivesByFile[file]!) {
          final target = directive.internalPath;
          if (target == null || target == file) continue;
          targets.add(target);
          fileGraph.putIfAbsent(target, () => <String>{});
        }
      }

      final cycles = _findCycles(fileGraph);
      if (cycles.isNotEmpty) {
        final report = StringBuffer(
          'File-level Dart import cycle(s) detected in flutter/lib/:\n',
        );
        for (final path in cycles) {
          report.writeln('  Cycle: ${path.join(' -> ')}');
        }
        fail(report.toString());
      }
    });

    test('features/ never reverse-depends on app/', () {
      final violations = <String>[];

      for (final file in libFiles) {
        if (!file.startsWith('features/')) continue;
        for (final directive in directivesByFile[file]!) {
          final target = directive.internalPath;
          if (target != null && target.startsWith('app/')) {
            violations.add(
              '  $file -> $target (${directive.kind} \'${directive.rawUri}\')',
            );
          }
        }
      }

      expect(
        violations,
        isEmpty,
        reason:
            'features/ must never reverse-depend on app/:\n'
            '${violations.join('\n')}',
      );
    });

    test('features/browser/ never depends on features/terminal/', () {
      final violations = <String>[];

      for (final file in libFiles) {
        if (!file.startsWith('features/browser/')) continue;
        for (final directive in directivesByFile[file]!) {
          final target = directive.internalPath;
          if (target != null && target.startsWith('features/terminal/')) {
            violations.add(
              '  $file -> $target (${directive.kind} \'${directive.rawUri}\')',
            );
          }
        }
      }

      expect(
        violations,
        isEmpty,
        reason:
            'features/browser/ must never depend on features/terminal/:\n'
            '${violations.join('\n')}',
      );
    });

    test('features/push/ never depends on features/terminal/', () {
      final violations = <String>[];

      for (final file in libFiles) {
        if (!file.startsWith('features/push/')) continue;
        for (final directive in directivesByFile[file]!) {
          final target = directive.internalPath;
          if (target != null && target.startsWith('features/terminal/')) {
            violations.add(
              '  $file -> $target (${directive.kind} \'${directive.rawUri}\')',
            );
          }
        }
      }

      expect(
        violations,
        isEmpty,
        reason:
            'features/push/ must never depend on features/terminal/:\n'
            '${violations.join('\n')}',
      );
    });

    test('cross-feature dependency graph is strictly acyclic (DAG)', () {
      final featureGraph = <String, Set<String>>{};
      final fileEdgesByFeaturePair =
          <({String from, String to}), Set<String>>{};

      for (final file in libFiles) {
        final srcFeature = _extractFeatureName(file);
        if (srcFeature == null) continue;
        featureGraph.putIfAbsent(srcFeature, () => <String>{});

        for (final directive in directivesByFile[file]!) {
          final target = directive.internalPath;
          if (target == null) continue;
          final dstFeature = _extractFeatureName(target);
          if (dstFeature == null || dstFeature == srcFeature) continue;
          featureGraph[srcFeature]!.add(dstFeature);
          featureGraph.putIfAbsent(dstFeature, () => <String>{});

          final pair = (from: srcFeature, to: dstFeature);
          fileEdgesByFeaturePair
              .putIfAbsent(pair, () => <String>{})
              .add('$file -> $target');
        }
      }

      final cycles = _findCycles(featureGraph);
      if (cycles.isNotEmpty) {
        final report = StringBuffer(
          'Cross-feature dependency cycle(s) detected:\n',
        );
        for (final path in cycles) {
          report.writeln('Cycle: ${path.join(' -> ')}');
          report.writeln('  Offending file-level edges:');
          for (var i = 0; i < path.length - 1; i++) {
            final pair = (from: path[i], to: path[i + 1]);
            final edges =
                (fileEdgesByFeaturePair[pair] ?? const <String>{}).toList()
                  ..sort();
            for (final edge in edges) {
              report.writeln('    [${pair.from} -> ${pair.to}] $edge');
            }
          }
        }
        fail(report.toString());
      }
    });
  });
}

Directory _resolveLibDir() {
  final directLib = Directory('lib');
  if (directLib.existsSync() && File('pubspec.yaml').existsSync()) {
    return directLib;
  }
  final nestedLib = Directory('flutter/lib');
  if (nestedLib.existsSync() && File('flutter/pubspec.yaml').existsSync()) {
    return nestedLib;
  }
  fail(
    'Could not locate flutter/lib/ from working directory '
    '${Directory.current.path}.',
  );
}

String _toPosixPath(String path) => path.replaceAll(r'\', '/');

String? _extractFeatureName(String relativePath) =>
    _featureNamePattern.firstMatch(relativePath)?.group(1);

class _ResolvedDirective {
  const _ResolvedDirective({
    required this.kind,
    required this.rawUri,
    required this.internalPath,
  });

  final String kind;
  final String rawUri;
  final String? internalPath;
}

final RegExp _directivePattern = RegExp(
  r'''(?:^|\n)[ \t]*(import|export|part)\s+(['"])([^'"]+)\2([^;]*);''',
);
final RegExp _conditionalUriPattern = RegExp(
  r'''\bif\s*\([^)]*\)\s*(['"])([^'"]+)\1''',
);

String _stripComments(String source) =>
    source.replaceAll(RegExp(r'//[^\n]*|/\*[\s\S]*?\*/'), ' ');

List<_ResolvedDirective> _extractAndResolveDirectives(
  String source,
  String sourceRelativePath,
) {
  final stripped = _stripComments(source);
  final results = <_ResolvedDirective>[];
  for (final match in _directivePattern.allMatches(stripped)) {
    final kind = match.group(1)!;
    final uris = <String>[match.group(3)!];
    for (final cond in _conditionalUriPattern.allMatches(match.group(4)!)) {
      uris.add(cond.group(2)!);
    }
    for (final uri in uris) {
      results.add(
        _ResolvedDirective(
          kind: kind,
          rawUri: uri,
          internalPath: _resolveInternalLibPath(uri, sourceRelativePath),
        ),
      );
    }
  }
  return results;
}

String? _resolveInternalLibPath(String rawUri, String sourceRelativePath) {
  final cleanUri = rawUri.split('#').first.split('?').first;
  if (cleanUri.startsWith(_packagePrefix)) {
    return _normalizePosixPath(cleanUri.substring(_packagePrefix.length));
  }
  if (cleanUri.startsWith('package:') || cleanUri.startsWith('dart:')) {
    return null;
  }
  final lastSlash = sourceRelativePath.lastIndexOf('/');
  final sourceDir =
      lastSlash >= 0 ? sourceRelativePath.substring(0, lastSlash) : '';
  return _normalizePosixPath(
    sourceDir.isEmpty ? cleanUri : '$sourceDir/$cleanUri',
  );
}

String _normalizePosixPath(String path) {
  final parts = <String>[];
  for (final segment in path.split('/')) {
    if (segment.isEmpty || segment == '.') continue;
    if (segment == '..' && parts.isNotEmpty && parts.last != '..') {
      parts.removeLast();
    } else {
      parts.add(segment);
    }
  }
  return parts.join('/');
}

/// Finds cycles in `graph` via deterministic 3-color DFS and returns each
/// cycle as a node path `[a, ..., a]`.
List<List<String>> _findCycles(Map<String, Set<String>> graph) {
  final nodes = <String>{
    ...graph.keys,
    for (final targets in graph.values) ...targets,
  }.toList()..sort();

  final state = <String, int>{}; // 0/absent=unvisited, 1=visiting, 2=done
  final stack = <String>[];
  final cycles = <List<String>>[];

  void dfs(String node) {
    state[node] = 1;
    stack.add(node);
    final neighbors = (graph[node] ?? const <String>{}).toList()..sort();
    for (final neighbor in neighbors) {
      if (state[neighbor] == 1) {
        cycles.add(<String>[...stack.sublist(stack.indexOf(neighbor)), neighbor]);
      } else if ((state[neighbor] ?? 0) == 0) {
        dfs(neighbor);
      }
    }
    stack.removeLast();
    state[node] = 2;
  }

  for (final node in nodes) {
    if ((state[node] ?? 0) == 0) dfs(node);
  }
  return cycles;
}
