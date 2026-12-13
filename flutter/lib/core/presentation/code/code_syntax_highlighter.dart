import 'package:flutter/foundation.dart';
import 'package:flutter/painting.dart';
import 'package:re_highlight/languages/bash.dart';
import 'package:re_highlight/languages/c.dart';
import 'package:re_highlight/languages/cpp.dart';
import 'package:re_highlight/languages/csharp.dart';
import 'package:re_highlight/languages/css.dart';
import 'package:re_highlight/languages/dart.dart';
import 'package:re_highlight/languages/dockerfile.dart';
import 'package:re_highlight/languages/go.dart';
import 'package:re_highlight/languages/ini.dart';
import 'package:re_highlight/languages/java.dart';
import 'package:re_highlight/languages/javascript.dart';
import 'package:re_highlight/languages/json.dart';
import 'package:re_highlight/languages/kotlin.dart';
import 'package:re_highlight/languages/makefile.dart';
import 'package:re_highlight/languages/markdown.dart';
import 'package:re_highlight/languages/objectivec.dart';
import 'package:re_highlight/languages/protobuf.dart';
import 'package:re_highlight/languages/python.dart';
import 'package:re_highlight/languages/ruby.dart';
import 'package:re_highlight/languages/rust.dart';
import 'package:re_highlight/languages/scss.dart';
import 'package:re_highlight/languages/shell.dart';
import 'package:re_highlight/languages/sql.dart';
import 'package:re_highlight/languages/swift.dart';
import 'package:re_highlight/languages/typescript.dart';
import 'package:re_highlight/languages/xml.dart';
import 'package:re_highlight/languages/yaml.dart';
import 'package:re_highlight/re_highlight.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// Maximum line count highlighted synchronously on the UI isolate.
/// Larger files/diffs render plain text immediately and upgrade via `compute`.
const int kSyncHighlightLineLimit = 300;

/// Semantic syntax token groups mapped onto [AppPalette]'s terminal theme.
enum CodeHighlightToken {
  plain,
  keyword,
  string,
  comment,
  number,
  type,
  function,
  attribute,
  meta,
}

/// Isolate-safe highlighted text slice within a single source line.
@immutable
class CodeHighlightSegment {
  const CodeHighlightSegment(this.text, this.token);

  final String text;
  final CodeHighlightToken token;

  @override
  bool operator ==(Object other) =>
      other is CodeHighlightSegment &&
      other.text == text &&
      other.token == token;

  @override
  int get hashCode => Object.hash(text, token);

  @override
  String toString() => 'CodeHighlightSegment(${token.name}, "$text")';
}

/// Resolved syntax colors for a given [AppPalette] and [Brightness].
@immutable
class CodeSyntaxTheme {
  const CodeSyntaxTheme({
    required this.plain,
    required this.keyword,
    required this.string,
    required this.comment,
    required this.number,
    required this.type,
    required this.function,
    required this.attribute,
    required this.meta,
  });

  factory CodeSyntaxTheme.fromPalette(
    AppPalette palette,
    Brightness brightness,
  ) {
    final terminal = palette.terminalThemeFor(brightness);
    return CodeSyntaxTheme(
      plain: palette.foregroundFor(brightness),
      keyword: terminal.magenta,
      string: terminal.green,
      comment: palette.mutedForegroundFor(brightness),
      number: terminal.yellow,
      type: terminal.cyan,
      function: terminal.blue,
      attribute: terminal.yellow,
      meta: terminal.red,
    );
  }

  final Color plain;
  final Color keyword;
  final Color string;
  final Color comment;
  final Color number;
  final Color type;
  final Color function;
  final Color attribute;
  final Color meta;

  Color colorFor(CodeHighlightToken token) => switch (token) {
    CodeHighlightToken.plain => plain,
    CodeHighlightToken.keyword => keyword,
    CodeHighlightToken.string => string,
    CodeHighlightToken.comment => comment,
    CodeHighlightToken.number => number,
    CodeHighlightToken.type => type,
    CodeHighlightToken.function => function,
    CodeHighlightToken.attribute => attribute,
    CodeHighlightToken.meta => meta,
  };

  TextStyle styleFor(CodeHighlightToken token, TextStyle baseStyle) {
    if (token == CodeHighlightToken.plain) {
      return baseStyle.copyWith(color: plain);
    }
    return baseStyle.copyWith(
      color: colorFor(token),
      fontStyle: token == CodeHighlightToken.comment ? FontStyle.italic : null,
    );
  }
}

/// Curated set of 27 high-frequency language IDs registered with `re_highlight`.
const Set<String> kRegisteredCodeLanguages = <String>{
  'go',
  'dart',
  'typescript',
  'javascript',
  'python',
  'rust',
  'swift',
  'kotlin',
  'java',
  'c',
  'cpp',
  'csharp',
  'objectivec',
  'bash',
  'shell',
  'json',
  'yaml',
  'ini',
  'markdown',
  'sql',
  'xml',
  'css',
  'scss',
  'dockerfile',
  'makefile',
  'protobuf',
  'ruby',
};

Highlight? _sharedHighlight;

Highlight _getHighlightEngine() {
  return _sharedHighlight ??= Highlight()
    ..registerLanguages(<String, Mode>{
      'go': langGo,
      'dart': langDart,
      'typescript': langTypescript,
      'javascript': langJavascript,
      'python': langPython,
      'rust': langRust,
      'swift': langSwift,
      'kotlin': langKotlin,
      'java': langJava,
      'c': langC,
      'cpp': langCpp,
      'csharp': langCsharp,
      'objectivec': langObjectivec,
      'bash': langBash,
      'shell': langShell,
      'json': langJson,
      'yaml': langYaml,
      'ini': langIni,
      'markdown': langMarkdown,
      'sql': langSql,
      'xml': langXml,
      'css': langCss,
      'scss': langScss,
      'dockerfile': langDockerfile,
      'makefile': langMakefile,
      'protobuf': langProtobuf,
      'ruby': langRuby,
    });
}

const Map<String, String> _basenameLanguageMap = <String, String>{
  'makefile': 'makefile',
  'gnumakefile': 'makefile',
  'bsdmakefile': 'makefile',
  'dockerfile': 'dockerfile',
  'containerfile': 'dockerfile',
  '.bashrc': 'bash',
  '.zshrc': 'bash',
  '.bash_profile': 'bash',
  '.zprofile': 'bash',
  '.profile': 'bash',
  '.zshenv': 'bash',
  '.bash_aliases': 'bash',
  '.bash_logout': 'bash',
  '.kshrc': 'bash',
  'bashrc': 'bash',
  'zshrc': 'bash',
  '.env': 'ini',
  'gemfile': 'ruby',
  'rakefile': 'ruby',
  'podfile': 'ruby',
  'fastfile': 'ruby',
  'vagrantfile': 'ruby',
};

const Map<String, String> _extensionLanguageMap = <String, String>{
  'go': 'go',
  'dart': 'dart',
  'ts': 'typescript',
  'tsx': 'typescript',
  'mts': 'typescript',
  'cts': 'typescript',
  'js': 'javascript',
  'jsx': 'javascript',
  'mjs': 'javascript',
  'cjs': 'javascript',
  'py': 'python',
  'pyw': 'python',
  'pyi': 'python',
  'rs': 'rust',
  'swift': 'swift',
  'kt': 'kotlin',
  'kts': 'kotlin',
  'java': 'java',
  'c': 'c',
  'h': 'c',
  'cc': 'cpp',
  'cpp': 'cpp',
  'cxx': 'cpp',
  'hpp': 'cpp',
  'hh': 'cpp',
  'hxx': 'cpp',
  'sh': 'bash',
  'bash': 'bash',
  'zsh': 'bash',
  'fish': 'bash',
  'json': 'json',
  'jsonc': 'json',
  'yaml': 'yaml',
  'yml': 'yaml',
  'toml': 'ini',
  'ini': 'ini',
  'cfg': 'ini',
  'conf': 'ini',
  'env': 'ini',
  'properties': 'ini',
  'md': 'markdown',
  'markdown': 'markdown',
  'mdx': 'markdown',
  'sql': 'sql',
  'xml': 'xml',
  'html': 'xml',
  'htm': 'xml',
  'svg': 'xml',
  'plist': 'xml',
  'xhtml': 'xml',
  'css': 'css',
  'scss': 'scss',
  'sass': 'scss',
  'dockerfile': 'dockerfile',
  'mk': 'makefile',
  'mak': 'makefile',
  'proto': 'protobuf',
  'rb': 'ruby',
  'gemspec': 'ruby',
  'rake': 'ruby',
};

/// Resolves a registered `re_highlight` language ID strictly from
/// [fileNameOrPath]'s basename or extension. Unknown files return `null`.
String? resolveCodeLanguage(String fileNameOrPath) {
  final trimmed = fileNameOrPath.trim();
  if (trimmed.isEmpty) {
    return null;
  }
  final slash = trimmed.lastIndexOf('/');
  final backslash = trimmed.lastIndexOf(r'\');
  final sep = slash > backslash ? slash : backslash;
  final base = (sep >= 0 ? trimmed.substring(sep + 1) : trimmed).toLowerCase();
  if (base.isEmpty) {
    return null;
  }

  final exact = _basenameLanguageMap[base];
  if (exact != null) {
    return exact;
  }
  if (base.startsWith('.env.')) {
    return 'ini';
  }
  if (base.startsWith('dockerfile.') || base.startsWith('containerfile.')) {
    return 'dockerfile';
  }

  final dot = base.lastIndexOf('.');
  if (dot <= 0 || dot == base.length - 1) {
    return null;
  }
  final ext = base.substring(dot + 1);
  return _extensionLanguageMap[ext];
}

const Map<String, String> _fenceLanguageAliasMap = <String, String>{
  'golang': 'go',
  'js': 'javascript',
  'jsx': 'javascript',
  'mjs': 'javascript',
  'cjs': 'javascript',
  'ts': 'typescript',
  'tsx': 'typescript',
  'py': 'python',
  'python3': 'python',
  'rs': 'rust',
  'kt': 'kotlin',
  'cs': 'csharp',
  'objc': 'objectivec',
  'sh': 'bash',
  'zsh': 'bash',
  'fish': 'bash',
  'console': 'shell',
  'yml': 'yaml',
  'toml': 'ini',
  'conf': 'ini',
  'cfg': 'ini',
  'properties': 'ini',
  'env': 'ini',
  'make': 'makefile',
  'jsonc': 'json',
  'json5': 'json',
  'html': 'xml',
  'htm': 'xml',
  'c++': 'cpp',
  'h': 'c',
  'cc': 'cpp',
  'cxx': 'cpp',
  'hpp': 'cpp',
  'md': 'markdown',
};

/// Resolves a Markdown fence info word (e.g. `sh`, `ts`, `golang`) to a
/// registered `re_highlight` language id, or `null` when it is not one we
/// highlight. A canonical id from [kRegisteredCodeLanguages] resolves to itself.
String? resolveFenceLanguage(String? infoWord) {
  if (infoWord == null) {
    return null;
  }
  final normalized = infoWord.trim().toLowerCase();
  if (normalized.isEmpty) {
    return null;
  }
  if (kRegisteredCodeLanguages.contains(normalized)) {
    return normalized;
  }
  return _fenceLanguageAliasMap[normalized];
}

/// Splits [source] into display lines, matching the code viewer's line model
/// (a single trailing newline does not produce an extra phantom empty line).
List<String> splitCodeLines(String source) {
  if (source.isEmpty) {
    return const <String>[''];
  }
  final lines = source.split('\n');
  if (source.endsWith('\n') && lines.length > 1) {
    lines.removeLast();
  }
  return lines;
}

/// Maps a `re_highlight` scope string (e.g. `keyword`, `title.function`,
/// `comment`, `string`, `attr`, `meta keyword`) to a semantic token group.
CodeHighlightToken? _tokenForScope(String? scope) {
  if (scope == null || scope.isEmpty) {
    return null;
  }
  if (scope.startsWith('language:')) {
    return null;
  }
  // Handle compound scopes like "title.function.invoke" or "meta keyword".
  final normalized = scope.split(' ').first;
  switch (normalized) {
    case 'comment' || 'quote' || 'doctag':
      return CodeHighlightToken.comment;
    case 'keyword' || 'selector-tag' || 'deletion' || 'template-tag':
      return CodeHighlightToken.keyword;
    case 'string' ||
        'regexp' ||
        'addition' ||
        'template-variable' ||
        'char.escape':
      return CodeHighlightToken.string;
    case 'number' || 'literal':
      return CodeHighlightToken.number;
    case 'type' || 'built_in' || 'class' || 'title.class' || 'selector-class':
      return CodeHighlightToken.type;
    case 'function' || 'title' || 'title.function' || 'section':
      return CodeHighlightToken.function;
    case 'attr' ||
        'attribute' ||
        'property' ||
        'name' ||
        'selector-attr' ||
        'selector-id' ||
        'selector-pseudo' ||
        'symbol' ||
        'bullet' ||
        'link':
      return CodeHighlightToken.attribute;
    case 'meta' || 'meta-keyword' || 'meta-string' || 'tag' || 'variable':
      return CodeHighlightToken.meta;
  }

  // Fallback on prefix before first '.' for dotted scopes like
  // "title.function.invoke", "title.class.inherited", "variable.language".
  final dot = normalized.indexOf('.');
  if (dot > 0) {
    final prefix = normalized.substring(0, dot);
    final rest = normalized.substring(dot + 1);
    if (prefix == 'title') {
      if (rest.startsWith('class')) {
        return CodeHighlightToken.type;
      }
      if (rest.startsWith('function')) {
        return CodeHighlightToken.function;
      }
    }
    if (prefix == 'variable') {
      if (rest.startsWith('language') || rest.startsWith('constant')) {
        return CodeHighlightToken.keyword;
      }
      return CodeHighlightToken.plain;
    }
    if (prefix == 'comment') {
      return CodeHighlightToken.comment;
    }
    if (prefix == 'string') {
      return CodeHighlightToken.string;
    }
    if (prefix == 'meta') {
      return CodeHighlightToken.meta;
    }
    if (prefix == 'char') {
      return CodeHighlightToken.string;
    }
  }
  return null;
}

class _LineSegmentRenderer implements HighlightRenderer {
  _LineSegmentRenderer() : lines = <List<CodeHighlightSegment>>[<CodeHighlightSegment>[]];

  final List<List<CodeHighlightSegment>> lines;
  final List<CodeHighlightToken> _tokenStack = <CodeHighlightToken>[
    CodeHighlightToken.plain,
  ];

  CodeHighlightToken get _currentToken => _tokenStack.last;

  void _appendChunk(String chunk, CodeHighlightToken token) {
    if (chunk.isEmpty) {
      return;
    }
    final currentLine = lines.last;
    if (currentLine.isNotEmpty && currentLine.last.token == token) {
      final prev = currentLine.removeLast();
      currentLine.add(CodeHighlightSegment(prev.text + chunk, token));
    } else {
      currentLine.add(CodeHighlightSegment(chunk, token));
    }
  }

  @override
  void addText(String text) {
    if (text.isEmpty) {
      return;
    }
    final token = _currentToken;
    var start = 0;
    while (true) {
      final nl = text.indexOf('\n', start);
      if (nl < 0) {
        _appendChunk(text.substring(start), token);
        break;
      }
      if (nl > start) {
        _appendChunk(text.substring(start, nl), token);
      }
      lines.add(<CodeHighlightSegment>[]);
      start = nl + 1;
    }
  }

  @override
  void openNode(DataNode node) {
    final mapped = _tokenForScope(node.scope);
    _tokenStack.add(mapped ?? _currentToken);
  }

  @override
  void closeNode(DataNode node) {
    if (_tokenStack.length > 1) {
      _tokenStack.removeLast();
    }
  }
}

List<List<CodeHighlightSegment>> _plainLines(List<String> lines) {
  return List<List<CodeHighlightSegment>>.generate(lines.length, (i) {
    final line = lines[i];
    if (line.isEmpty) {
      return const <CodeHighlightSegment>[];
    }
    return <CodeHighlightSegment>[
      CodeHighlightSegment(line, CodeHighlightToken.plain),
    ];
  }, growable: false);
}

/// Synchronously highlights an explicit list of [lines] (without trimming
/// trailing empty lines) using [language], returning exactly `lines.length`
/// segment lists.
List<List<CodeHighlightSegment>> highlightCodeLineList(
  List<String> lines,
  String? language,
) {
  if (lines.isEmpty) {
    return const <List<CodeHighlightSegment>>[];
  }
  if (language == null || !kRegisteredCodeLanguages.contains(language)) {
    return _plainLines(lines);
  }
  final normalized = lines.join('\n');
  if (normalized.isEmpty) {
    return _plainLines(lines);
  }
  try {
    final engine = _getHighlightEngine();
    final result = engine.highlight(code: normalized, language: language);
    final renderer = _LineSegmentRenderer();
    result.render(renderer);
    final highlighted = renderer.lines;
    if (highlighted.length == lines.length) {
      return highlighted;
    }
    return List<List<CodeHighlightSegment>>.generate(lines.length, (i) {
      if (i < highlighted.length) {
        return highlighted[i];
      }
      final fallback = lines[i];
      return fallback.isEmpty
          ? const <CodeHighlightSegment>[]
          : <CodeHighlightSegment>[
              CodeHighlightSegment(fallback, CodeHighlightToken.plain),
            ];
    }, growable: false);
  } catch (_) {
    return _plainLines(lines);
  }
}

/// Synchronously highlights [source] using the explicit [language] ID,
/// returning one segment list per line of `splitCodeLines(source)`.
///
/// Multiline comments and multiline strings preserve their token scope across
/// line breaks. Unknown or null languages return plain segments.
List<List<CodeHighlightSegment>> highlightCodeLines(
  String source,
  String? language,
) {
  return highlightCodeLineList(splitCodeLines(source), language);
}

List<List<CodeHighlightSegment>> _highlightCodeLinesEntry(
  (String, String?) args,
) {
  return highlightCodeLines(args.$1, args.$2);
}

/// Asynchronously highlights [source] in a background isolate via [compute].
Future<List<List<CodeHighlightSegment>>> highlightCodeLinesAsync(
  String source,
  String? language,
) {
  return compute(_highlightCodeLinesEntry, (source, language));
}

/// Builds a [TextSpan] for one highlighted code line.
TextSpan buildHighlightedCodeSpan({
  required List<CodeHighlightSegment> segments,
  required CodeSyntaxTheme theme,
  required TextStyle baseStyle,
}) {
  if (segments.isEmpty) {
    return TextSpan(text: ' ', style: baseStyle);
  }
  if (segments.length == 1) {
    final seg = segments.first;
    return TextSpan(
      text: seg.text.isEmpty ? ' ' : seg.text,
      style: theme.styleFor(seg.token, baseStyle),
    );
  }
  return TextSpan(
    style: baseStyle,
    children: <InlineSpan>[
      for (final seg in segments)
        TextSpan(
          text: seg.text,
          style: theme.styleFor(seg.token, baseStyle),
        ),
    ],
  );
}
