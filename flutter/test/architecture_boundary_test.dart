import 'dart:io';
import 'dart:math' as math;

import 'package:flutter_test/flutter_test.dart';

const String _packagePrefix = 'package:tunn_app/';

const Set<String> _forbiddenDomainFlutterPackages = <String>{
  'package:flutter/material.dart',
  'package:flutter/widgets.dart',
  'package:flutter/cupertino.dart',
};

/// Minimal, documented whitelist for presentation -> data imports.
///
/// `DemoTerminalPage` instantiates self-contained demo repositories directly so
/// the offline demo flow can run without wiring live SSH/SFTP providers.
/// Every entry here must remain actively used; stale entries fail the test.
const Set<({String from, String to})> _presentationToDataWhitelist =
    <({String from, String to})>{
      (
        from: 'features/demo/presentation/demo_terminal_page.dart',
        to: 'features/sftp/data/demo_sftp_repository.dart',
      ),
      (
        from: 'features/demo/presentation/demo_terminal_page.dart',
        to: 'features/terminal/data/demo_ssh_terminal_repository.dart',
      ),
    };

final RegExp _domainLayerPattern = RegExp(r'^(?:features/[^/]+|core)/domain/');
final RegExp _featurePresentationPattern = RegExp(
  r'^features/[^/]+/presentation/',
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
        final source = file.readAsStringSync();
        parsed[relativePath] = _extractAndResolveDirectives(
          source,
          relativePath,
        );
      }

      relativePaths.sort();
      libFiles = List<String>.unmodifiable(relativePaths);
      directivesByFile = Map<String, List<_ResolvedDirective>>.unmodifiable(
        parsed,
      );
    });

    test('core/ never depends on features/ or app/', () {
      final violations = <String>[];

      for (final file in libFiles) {
        if (!file.startsWith('core/')) {
          continue;
        }
        for (final directive in directivesByFile[file]!) {
          final target = directive.internalPath;
          if (target == null) {
            continue;
          }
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
      'domain/ (features/*/domain/ and core/domain/) never depends on data/, presentation/, or Flutter UI packages',
      () {
        final violations = <String>[];

        for (final file in libFiles) {
          if (!_domainLayerPattern.hasMatch(file)) {
            continue;
          }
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
              'and must not depend on data/, presentation/, or Flutter UI '
              'widget packages:\n'
              '${violations.join('\n')}',
        );
      },
    );

    test(
      'features/*/presentation/ never directly depends on data/ (except active whitelist)',
      () {
        final violations = <String>[];
        final matchedWhitelist = <({String from, String to})>{};

        for (final file in libFiles) {
          if (!_featurePresentationPattern.hasMatch(file)) {
            continue;
          }
          for (final directive in directivesByFile[file]!) {
            final target = directive.internalPath;
            if (target == null || !_dataLayerPattern.hasMatch(target)) {
              continue;
            }
            final edge = (from: file, to: target);
            if (_presentationToDataWhitelist.contains(edge)) {
              matchedWhitelist.add(edge);
              continue;
            }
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

        final unusedWhitelist =
            _presentationToDataWhitelist.difference(matchedWhitelist).toList()
              ..sort((a, b) {
                final fromCmp = a.from.compareTo(b.from);
                return fromCmp != 0 ? fromCmp : a.to.compareTo(b.to);
              });

        expect(
          unusedWhitelist,
          isEmpty,
          reason:
              'Stale entries found in _presentationToDataWhitelist; remove '
              'them once no longer needed:\n'
              '${unusedWhitelist.map((e) => '  ${e.from} -> ${e.to}').join('\n')}',
        );
      },
    );

    test('features/ never reverse-depends on app/', () {
      final violations = <String>[];

      for (final file in libFiles) {
        if (!file.startsWith('features/')) {
          continue;
        }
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

    test('features/push/ never depends on features/terminal/', () {
      final violations = <String>[];

      for (final file in libFiles) {
        if (!file.startsWith('features/push/')) {
          continue;
        }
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
        if (srcFeature == null) {
          continue;
        }
        featureGraph.putIfAbsent(srcFeature, () => <String>{});

        for (final directive in directivesByFile[file]!) {
          final target = directive.internalPath;
          if (target == null) {
            continue;
          }
          final dstFeature = _extractFeatureName(target);
          if (dstFeature == null || dstFeature == srcFeature) {
            continue;
          }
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
        for (final cycle in cycles) {
          report.writeln('Cycle: ${_formatCyclePath(cycle.path)}');
          report.writeln('  SCC members: ${cycle.scc.join(', ')}');
          report.writeln('  Offending file-level edges:');
          for (var i = 0; i < cycle.path.length - 1; i++) {
            final pair = (from: cycle.path[i], to: cycle.path[i + 1]);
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

  group('Directive parser and path resolver self-tests', () {
    test('parses package:tunn_app, external, relative, and export directives', () {
      const source = '''
import 'package:tunn_app/core/logging/logger.dart';
import 'package:flutter/material.dart';
import './local_helper.dart';
import '../domain/model.dart' as model;
export '../../shared/types.dart' show Foo;
''';

      final directives = _extractAndResolveDirectives(
        source,
        'features/demo/presentation/page.dart',
      );

      expect(
        directives
            .map((d) => (kind: d.kind, raw: d.rawUri, internal: d.internalPath))
            .toList(),
        equals(<({String kind, String raw, String? internal})>[
          (
            kind: 'import',
            raw: 'package:tunn_app/core/logging/logger.dart',
            internal: 'core/logging/logger.dart',
          ),
          (
            kind: 'import',
            raw: 'package:flutter/material.dart',
            internal: null,
          ),
          (
            kind: 'import',
            raw: './local_helper.dart',
            internal: 'features/demo/presentation/local_helper.dart',
          ),
          (
            kind: 'import',
            raw: '../domain/model.dart',
            internal: 'features/demo/domain/model.dart',
          ),
          (
            kind: 'export',
            raw: '../../shared/types.dart',
            internal: 'features/shared/types.dart',
          ),
        ]),
      );
    });

    test('parses conditional import and export URIs', () {
      const source = '''
import 'stub_client.dart'
    if (dart.library.io) '../data/io_client.dart'
    if (dart.library.js_interop == 'true') 'package:tunn_app/features/demo/data/web_client.dart'
    as client;

export 'base.dart'
    if (dart.library.io) './io_base.dart';
''';

      final directives = _extractAndResolveDirectives(
        source,
        'features/demo/presentation/screen.dart',
      );

      expect(
        directives
            .map((d) => (kind: d.kind, internal: d.internalPath))
            .toList(),
        equals(<({String kind, String? internal})>[
          (kind: 'import', internal: 'features/demo/presentation/stub_client.dart'),
          (kind: 'import', internal: 'features/demo/data/io_client.dart'),
          (kind: 'import', internal: 'features/demo/data/web_client.dart'),
          (kind: 'export', internal: 'features/demo/presentation/base.dart'),
          (kind: 'export', internal: 'features/demo/presentation/io_base.dart'),
        ]),
      );
    });

    test('ignores directives inside comments and string literals', () {
      const source = r'''
// import 'package:tunn_app/app/app.dart';
/*
  import 'package:tunn_app/features/room/data/repo.dart';
  /* nested comment: export '../data/nested.dart'; */
  export 'package:tunn_app/app/router.dart';
*/
import 'package:tunn_app/core/result.dart';

const String singleQuoted = "import 'package:tunn_app/app/fake1.dart';";
const String doubleQuoted = 'export "package:tunn_app/app/fake2.dart";';
const String rawTriple = r"""
import 'package:tunn_app/app/fake3.dart';
export '../data/fake4.dart';
""";

String buildSnippet(String name) {
  final interpolated = 'header ${name.isEmpty ? "import 'package:tunn_app/app/fake5.dart';" : name}';
  return interpolated;
}
''';

      final directives = _extractAndResolveDirectives(
        source,
        'features/demo/domain/entity.dart',
      );

      expect(
        directives.map((d) => d.internalPath).toList(),
        equals(<String?>['core/result.dart']),
      );
    });

    test('parses adjacent string literal URIs, annotations, and part directives', () {
      const source = '''
@Deprecated('use v2')
import 'package:tunn_app/' 'app/app.dart' deferred as app;
import 'stub.dart'
    if (dart.library.io) '../data/' 'io_impl.dart';
part '../data/part_file.dart';
part of 'parent.dart';
''';

      final directives = _extractAndResolveDirectives(
        source,
        'features/demo/presentation/page.dart',
      );

      expect(
        directives
            .map((d) => (kind: d.kind, internal: d.internalPath))
            .toList(),
        equals(<({String kind, String? internal})>[
          (kind: 'import', internal: 'app/app.dart'),
          (kind: 'import', internal: 'features/demo/presentation/stub.dart'),
          (kind: 'import', internal: 'features/demo/data/io_impl.dart'),
          (kind: 'part', internal: 'features/demo/data/part_file.dart'),
        ]),
      );
    });

    test('does not treat top-level variables or getters named import/export as directives', () {
      const source = '''
const export = '../data/foo.dart';
String get import => '../data/bar.dart';
const part = '../data/baz.dart';
''';

      final directives = _extractAndResolveDirectives(
        source,
        'features/demo/presentation/page.dart',
      );

      expect(directives, isEmpty);
    });

    test('layer patterns match core/presentation/, core/data/, and core/domain/', () {
      expect(
        _presentationLayerPattern.hasMatch('core/presentation/theme_sheet.dart'),
        isTrue,
      );
      expect(
        _dataLayerPattern.hasMatch('core/data/storage.dart'),
        isTrue,
      );
      expect(
        _domainLayerPattern.hasMatch('core/domain/entity.dart'),
        isTrue,
      );
      expect(
        _domainLayerPattern.hasMatch('features/room/domain/node.dart'),
        isTrue,
      );
      expect(
        _domainLayerPattern.hasMatch('features/room/presentation/page.dart'),
        isFalse,
      );
    });
  });

  group('Tarjan SCC and cycle detector self-tests', () {
    test('returns no cycles for an acyclic DAG', () {
      final graph = <String, Set<String>>{
        'alerts': <String>{'room'},
        'browser': <String>{'room'},
        'demo': <String>{'sftp', 'terminal'},
        'push': <String>{'room'},
        'room': <String>{},
        'sftp': <String>{},
        'terminal': <String>{'room', 'sftp'},
      };

      expect(_findCycles(graph), isEmpty);
    });

    test('detects a 2-node cycle and formats concrete cycle path', () {
      final graph = <String, Set<String>>{
        'alpha': <String>{'beta', 'gamma'},
        'beta': <String>{'alpha'},
        'gamma': <String>{},
      };

      final cycles = _findCycles(graph);
      expect(cycles, hasLength(1));
      expect(cycles.single.scc, equals(<String>['alpha', 'beta']));
      expect(
        _formatCyclePath(cycles.single.path),
        equals('alpha -> beta -> alpha'),
      );
    });

    test('detects a 3-node cycle and formats concrete cycle path', () {
      final graph = <String, Set<String>>{
        'root': <String>{'a'},
        'a': <String>{'b'},
        'b': <String>{'c', 'leaf'},
        'c': <String>{'a'},
        'leaf': <String>{},
      };

      final cycles = _findCycles(graph);
      expect(cycles, hasLength(1));
      expect(cycles.single.scc, equals(<String>['a', 'b', 'c']));
      expect(
        _formatCyclePath(cycles.single.path),
        equals('a -> b -> c -> a'),
      );
    });

    test('detects multiple disjoint SCCs deterministically', () {
      final graph = <String, Set<String>>{
        'x': <String>{'y'},
        'y': <String>{'x', 'bridge'},
        'bridge': <String>{'a'},
        'a': <String>{'b'},
        'b': <String>{'c'},
        'c': <String>{'a'},
      };

      final cycles = _findCycles(graph);
      expect(cycles, hasLength(2));
      expect(cycles[0].scc, equals(<String>['a', 'b', 'c']));
      expect(_formatCyclePath(cycles[0].path), equals('a -> b -> c -> a'));
      expect(cycles[1].scc, equals(<String>['x', 'y']));
      expect(_formatCyclePath(cycles[1].path), equals('x -> y -> x'));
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

String? _extractFeatureName(String relativePath) {
  final match = _featureNamePattern.firstMatch(relativePath);
  return match?.group(1);
}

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

List<_ResolvedDirective> _extractAndResolveDirectives(
  String source,
  String sourceRelativePath,
) {
  final tokens = _tokenizeDart(source);
  final results = <_ResolvedDirective>[];

  var depth = 0;
  var i = 0;

  while (i < tokens.length) {
    final token = tokens[i];
    if (token.kind == _TokenKind.punctuation) {
      if (token.value == '{' || token.value == '(' || token.value == '[') {
        depth++;
      } else if (token.value == '}' ||
          token.value == ')' ||
          token.value == ']') {
        if (depth > 0) {
          depth--;
        }
      }
      i++;
      continue;
    }

    if (depth == 0 &&
        token.kind == _TokenKind.identifier &&
        (token.value == 'import' ||
            token.value == 'export' ||
            token.value == 'part') &&
        i + 1 < tokens.length &&
        tokens[i + 1].kind == _TokenKind.string) {
      final kind = token.value;
      final primaryUri = _readAdjacentStrings(tokens, i + 1);
      final uris = <String>[primaryUri.value];
      i = primaryUri.nextIndex;

      var directiveParenDepth = 0;
      while (i < tokens.length) {
        final current = tokens[i];
        if (current.kind == _TokenKind.punctuation &&
            current.value == ';' &&
            directiveParenDepth == 0) {
          i++;
          break;
        }
        if (directiveParenDepth == 0 &&
            current.kind == _TokenKind.identifier &&
            current.value == 'if' &&
            i + 1 < tokens.length &&
            tokens[i + 1].kind == _TokenKind.punctuation &&
            tokens[i + 1].value == '(') {
          i += 2;
          var condDepth = 1;
          while (i < tokens.length && condDepth > 0) {
            final condTok = tokens[i];
            if (condTok.kind == _TokenKind.punctuation) {
              if (condTok.value == '(') {
                condDepth++;
              } else if (condTok.value == ')') {
                condDepth--;
              }
            }
            i++;
          }
          if (i < tokens.length && tokens[i].kind == _TokenKind.string) {
            final condUri = _readAdjacentStrings(tokens, i);
            uris.add(condUri.value);
            i = condUri.nextIndex;
          }
          continue;
        }
        if (current.kind == _TokenKind.punctuation) {
          if (current.value == '(') {
            directiveParenDepth++;
          } else if (current.value == ')' && directiveParenDepth > 0) {
            directiveParenDepth--;
          }
        }
        i++;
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
      continue;
    }

    i++;
  }

  return results;
}

({String value, int nextIndex}) _readAdjacentStrings(
  List<_Token> tokens,
  int startIndex,
) {
  final buffer = StringBuffer();
  var index = startIndex;
  while (index < tokens.length && tokens[index].kind == _TokenKind.string) {
    buffer.write(tokens[index].value);
    index++;
  }
  return (value: buffer.toString(), nextIndex: index);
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
  final combined = sourceDir.isEmpty ? cleanUri : '$sourceDir/$cleanUri';
  return _normalizePosixPath(combined);
}

String _normalizePosixPath(String path) {
  final parts = <String>[];
  for (final segment in path.split('/')) {
    if (segment.isEmpty || segment == '.') {
      continue;
    }
    if (segment == '..') {
      if (parts.isNotEmpty && parts.last != '..') {
        parts.removeLast();
      } else {
        parts.add('..');
      }
    } else {
      parts.add(segment);
    }
  }
  return parts.join('/');
}

enum _TokenKind { identifier, string, punctuation, other }

class _Token {
  const _Token(this.kind, this.value);

  final _TokenKind kind;
  final String value;
}

List<_Token> _tokenizeDart(String source) {
  final tokens = <_Token>[];
  final length = source.length;
  var i = 0;

  while (i < length) {
    final code = source.codeUnitAt(i);

    // Whitespace.
    if (code <= 0x20) {
      i++;
      continue;
    }

    // Line comment.
    if (code == 0x2F /* / */ &&
        i + 1 < length &&
        source.codeUnitAt(i + 1) == 0x2F) {
      i += 2;
      while (i < length && source.codeUnitAt(i) != 0x0A /* \n */) {
        i++;
      }
      continue;
    }

    // Nested block comment.
    if (code == 0x2F /* / */ &&
        i + 1 < length &&
        source.codeUnitAt(i + 1) == 0x2A /* * */) {
      i += 2;
      var commentDepth = 1;
      while (i < length && commentDepth > 0) {
        if (source.codeUnitAt(i) == 0x2F &&
            i + 1 < length &&
            source.codeUnitAt(i + 1) == 0x2A) {
          commentDepth++;
          i += 2;
        } else if (source.codeUnitAt(i) == 0x2A &&
            i + 1 < length &&
            source.codeUnitAt(i + 1) == 0x2F) {
          commentDepth--;
          i += 2;
        } else {
          i++;
        }
      }
      continue;
    }

    // Raw string literal: r'...', r"...", r'''...''', r"""...""".
    if (code == 0x72 /* r */ &&
        i + 1 < length &&
        (source.codeUnitAt(i + 1) == 0x27 /* ' */ ||
            source.codeUnitAt(i + 1) == 0x22 /* " */)) {
      final scanned = _scanStringLiteral(source, i + 1, isRaw: true);
      tokens.add(_Token(_TokenKind.string, scanned.value));
      i = scanned.nextIndex;
      continue;
    }

    // Standard string literal: '...', "...", '''...''', """...""".
    if (code == 0x27 /* ' */ || code == 0x22 /* " */) {
      final scanned = _scanStringLiteral(source, i, isRaw: false);
      tokens.add(_Token(_TokenKind.string, scanned.value));
      i = scanned.nextIndex;
      continue;
    }

    // Identifier.
    if (_isIdentStart(code)) {
      final start = i;
      i++;
      while (i < length && _isIdentPart(source.codeUnitAt(i))) {
        i++;
      }
      tokens.add(_Token(_TokenKind.identifier, source.substring(start, i)));
      continue;
    }

    // Relevant punctuation and other symbols.
    final ch = source[i];
    if (ch == ';' ||
        ch == '{' ||
        ch == '}' ||
        ch == '(' ||
        ch == ')' ||
        ch == '[' ||
        ch == ']') {
      tokens.add(_Token(_TokenKind.punctuation, ch));
    } else {
      tokens.add(_Token(_TokenKind.other, ch));
    }
    i++;
  }

  return tokens;
}

({String value, int nextIndex}) _scanStringLiteral(
  String source,
  int quoteStart, {
  required bool isRaw,
}) {
  final length = source.length;
  final quote = source.codeUnitAt(quoteStart);
  final isTriple =
      quoteStart + 2 < length &&
      source.codeUnitAt(quoteStart + 1) == quote &&
      source.codeUnitAt(quoteStart + 2) == quote;

  var i = quoteStart + (isTriple ? 3 : 1);
  final contentStart = i;

  while (i < length) {
    final code = source.codeUnitAt(i);
    if (!isRaw && code == 0x5C /* \ */) {
      i += 2;
      continue;
    }
    if (!isRaw &&
        code == 0x24 /* $ */ &&
        i + 1 < length &&
        source.codeUnitAt(i + 1) == 0x7B /* { */) {
      i = _skipBalancedBraces(source, i + 2);
      continue;
    }
    if (code == quote) {
      if (isTriple) {
        if (i + 2 < length &&
            source.codeUnitAt(i + 1) == quote &&
            source.codeUnitAt(i + 2) == quote) {
          return (value: source.substring(contentStart, i), nextIndex: i + 3);
        }
      } else {
        return (value: source.substring(contentStart, i), nextIndex: i + 1);
      }
    }
    i++;
  }

  return (value: source.substring(contentStart), nextIndex: length);
}

int _skipBalancedBraces(String source, int startIndex) {
  final length = source.length;
  var i = startIndex;
  var braceDepth = 1;

  while (i < length && braceDepth > 0) {
    final code = source.codeUnitAt(i);
    if (code == 0x2F /* / */ &&
        i + 1 < length &&
        source.codeUnitAt(i + 1) == 0x2F) {
      i += 2;
      while (i < length && source.codeUnitAt(i) != 0x0A) {
        i++;
      }
      continue;
    }
    if (code == 0x2F /* / */ &&
        i + 1 < length &&
        source.codeUnitAt(i + 1) == 0x2A) {
      i += 2;
      var commentDepth = 1;
      while (i < length && commentDepth > 0) {
        if (source.codeUnitAt(i) == 0x2F &&
            i + 1 < length &&
            source.codeUnitAt(i + 1) == 0x2A) {
          commentDepth++;
          i += 2;
        } else if (source.codeUnitAt(i) == 0x2A &&
            i + 1 < length &&
            source.codeUnitAt(i + 1) == 0x2F) {
          commentDepth--;
          i += 2;
        } else {
          i++;
        }
      }
      continue;
    }
    if (code == 0x72 /* r */ &&
        i + 1 < length &&
        (source.codeUnitAt(i + 1) == 0x27 ||
            source.codeUnitAt(i + 1) == 0x22)) {
      i = _scanStringLiteral(source, i + 1, isRaw: true).nextIndex;
      continue;
    }
    if (code == 0x27 || code == 0x22) {
      i = _scanStringLiteral(source, i, isRaw: false).nextIndex;
      continue;
    }
    if (code == 0x7B /* { */) {
      braceDepth++;
    } else if (code == 0x7D /* } */) {
      braceDepth--;
    }
    i++;
  }

  return i;
}

bool _isIdentStart(int code) =>
    (code >= 0x41 && code <= 0x5A) ||
    (code >= 0x61 && code <= 0x7A) ||
    code == 0x5F ||
    code == 0x24;

bool _isIdentPart(int code) =>
    _isIdentStart(code) || (code >= 0x30 && code <= 0x39);

class _CycleReport {
  const _CycleReport({required this.scc, required this.path});

  final List<String> scc;
  final List<String> path;
}

/// Uses Tarjan's strongly connected components algorithm deterministically to
/// find every SCC with size > 1 and reconstructs a concrete cycle path for each.
List<_CycleReport> _findCycles(Map<String, Set<String>> graph) {
  final nodes = <String>{...graph.keys};
  for (final targets in graph.values) {
    nodes.addAll(targets);
  }
  final sortedNodes = nodes.toList()..sort();

  var nextIndex = 0;
  final indexByNode = <String, int>{};
  final lowLinkByNode = <String, int>{};
  final onStack = <String>{};
  final stack = <String>[];
  final cyclicSccs = <List<String>>[];

  void strongConnect(String node) {
    indexByNode[node] = nextIndex;
    lowLinkByNode[node] = nextIndex;
    nextIndex++;
    stack.add(node);
    onStack.add(node);

    final neighbors = (graph[node] ?? const <String>{}).toList()..sort();
    for (final neighbor in neighbors) {
      if (!indexByNode.containsKey(neighbor)) {
        strongConnect(neighbor);
        lowLinkByNode[node] = math.min(
          lowLinkByNode[node]!,
          lowLinkByNode[neighbor]!,
        );
      } else if (onStack.contains(neighbor)) {
        lowLinkByNode[node] = math.min(
          lowLinkByNode[node]!,
          indexByNode[neighbor]!,
        );
      }
    }

    if (lowLinkByNode[node] == indexByNode[node]) {
      final component = <String>[];
      while (true) {
        final member = stack.removeLast();
        onStack.remove(member);
        component.add(member);
        if (member == node) {
          break;
        }
      }
      if (component.length > 1) {
        component.sort();
        cyclicSccs.add(component);
      }
    }
  }

  for (final node in sortedNodes) {
    if (!indexByNode.containsKey(node)) {
      strongConnect(node);
    }
  }

  cyclicSccs.sort((a, b) => a.first.compareTo(b.first));

  return cyclicSccs
      .map(
        (scc) => _CycleReport(
          scc: scc,
          path: _reconstructCyclePath(scc, graph),
        ),
      )
      .toList();
}

/// Finds a deterministic shortest cycle starting and ending at `scc.first`
/// within the given strongly connected component.
List<String> _reconstructCyclePath(
  List<String> scc,
  Map<String, Set<String>> graph,
) {
  final sccSet = scc.toSet();
  final start = scc.first;
  final parent = <String, String>{};
  final queue = <String>[];

  final initialNeighbors =
      (graph[start] ?? const <String>{}).where(sccSet.contains).toList()
        ..sort();

  for (final neighbor in initialNeighbors) {
    if (neighbor == start) {
      return <String>[start, start];
    }
    parent[neighbor] = start;
    queue.add(neighbor);
  }

  var head = 0;
  while (head < queue.length) {
    final current = queue[head++];
    final neighbors =
        (graph[current] ?? const <String>{}).where(sccSet.contains).toList()
          ..sort();
    for (final neighbor in neighbors) {
      if (neighbor == start) {
        final path = <String>[start];
        var cursor = current;
        while (cursor != start) {
          path.add(cursor);
          cursor = parent[cursor]!;
        }
        path.add(start);
        return path.reversed.toList();
      }
      if (!parent.containsKey(neighbor)) {
        parent[neighbor] = current;
        queue.add(neighbor);
      }
    }
  }

  return <String>[...scc, start];
}

String _formatCyclePath(List<String> path) => path.join(' -> ');
