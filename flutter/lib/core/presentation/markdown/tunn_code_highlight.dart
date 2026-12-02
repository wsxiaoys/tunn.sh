/// A small, dependency-free syntax highlighter for fenced code blocks.
///
/// `markdown_engine_flutter` draws code blocks as plain monospace text and
/// leaves colouring to a `codeBlockBuilder`, so the shared Markdown renderer
/// tokenises the block here: comments, strings, numbers, keywords, literals
/// and capitalised type names. It is a lexer, not a parser — good enough to
/// make a reply's snippet readable, never wrong enough to hide text.
library;

/// What a run of code is, for colouring.
enum CodeTokenKind { plain, keyword, literal, type, string, number, comment }

/// One coloured run of a code block.
typedef CodeToken = ({String text, CodeTokenKind kind});

class _Grammar {
  const _Grammar({
    this.keywords = const {},
    this.literals = const {},
    this.lineComments = const [],
    this.blockComment,
    this.quotes = '"\'',
    this.types = true,
  });

  final Set<String> keywords;
  final Set<String> literals;
  final List<String> lineComments;
  final (String, String)? blockComment;
  final String quotes;

  /// Whether a capitalised identifier reads as a type name.
  final bool types;
}

const _cLiterals = {'true', 'false', 'null', 'nil', 'None', 'True', 'False'};

const _dart = _Grammar(
  keywords: {
    'abstract',
    'as',
    'assert',
    'async',
    'await',
    'base',
    'break',
    'case',
    'catch',
    'class',
    'const',
    'continue',
    'default',
    'do',
    'dynamic',
    'else',
    'enum',
    'export',
    'extends',
    'extension',
    'external',
    'factory',
    'final',
    'finally',
    'for',
    'get',
    'if',
    'implements',
    'import',
    'in',
    'interface',
    'is',
    'late',
    'library',
    'mixin',
    'new',
    'on',
    'operator',
    'part',
    'required',
    'rethrow',
    'return',
    'sealed',
    'set',
    'static',
    'super',
    'switch',
    'this',
    'throw',
    'try',
    'typedef',
    'var',
    'void',
    'when',
    'while',
    'with',
    'yield',
    'int',
    'double',
    'bool',
    'num',
  },
  literals: _cLiterals,
  lineComments: ['//'],
  blockComment: ('/*', '*/'),
);

const _go = _Grammar(
  keywords: {
    'break',
    'case',
    'chan',
    'const',
    'continue',
    'default',
    'defer',
    'else',
    'fallthrough',
    'for',
    'func',
    'go',
    'goto',
    'if',
    'import',
    'interface',
    'map',
    'package',
    'range',
    'return',
    'select',
    'struct',
    'switch',
    'type',
    'var',
    'string',
    'int',
    'int64',
    'uint',
    'byte',
    'rune',
    'error',
    'bool',
    'any',
    'float64',
  },
  literals: {'true', 'false', 'nil', 'iota'},
  lineComments: ['//'],
  blockComment: ('/*', '*/'),
  quotes: '"\'`',
);

const _js = _Grammar(
  keywords: {
    'as',
    'async',
    'await',
    'break',
    'case',
    'catch',
    'class',
    'const',
    'continue',
    'default',
    'delete',
    'do',
    'else',
    'enum',
    'export',
    'extends',
    'finally',
    'for',
    'from',
    'function',
    'if',
    'implements',
    'import',
    'in',
    'instanceof',
    'interface',
    'let',
    'new',
    'of',
    'private',
    'protected',
    'public',
    'readonly',
    'return',
    'static',
    'super',
    'switch',
    'this',
    'throw',
    'try',
    'type',
    'typeof',
    'var',
    'void',
    'while',
    'yield',
    'string',
    'number',
    'boolean',
  },
  literals: {'true', 'false', 'null', 'undefined'},
  lineComments: ['//'],
  blockComment: ('/*', '*/'),
  quotes: '"\'`',
);

const _cLike = _Grammar(
  keywords: {
    'auto',
    'break',
    'case',
    'catch',
    'char',
    'class',
    'const',
    'continue',
    'default',
    'do',
    'double',
    'else',
    'enum',
    'extern',
    'final',
    'float',
    'fn',
    'for',
    'fun',
    'func',
    'guard',
    'if',
    'impl',
    'import',
    'int',
    'let',
    'long',
    'match',
    'mod',
    'mut',
    'namespace',
    'new',
    'override',
    'package',
    'private',
    'protected',
    'pub',
    'public',
    'return',
    'self',
    'short',
    'static',
    'struct',
    'switch',
    'this',
    'throw',
    'trait',
    'try',
    'typedef',
    'unsafe',
    'use',
    'val',
    'var',
    'void',
    'when',
    'where',
    'while',
  },
  literals: _cLiterals,
  lineComments: ['//'],
  blockComment: ('/*', '*/'),
);

const _python = _Grammar(
  keywords: {
    'and',
    'as',
    'assert',
    'async',
    'await',
    'break',
    'class',
    'continue',
    'def',
    'del',
    'elif',
    'else',
    'except',
    'finally',
    'for',
    'from',
    'global',
    'if',
    'import',
    'in',
    'is',
    'lambda',
    'nonlocal',
    'not',
    'or',
    'pass',
    'raise',
    'return',
    'try',
    'while',
    'with',
    'yield',
    'self',
  },
  literals: {'True', 'False', 'None'},
  lineComments: ['#'],
);

const _shell = _Grammar(
  keywords: {
    'if',
    'then',
    'else',
    'elif',
    'fi',
    'for',
    'in',
    'do',
    'done',
    'while',
    'until',
    'case',
    'esac',
    'function',
    'return',
    'export',
    'local',
    'set',
    'unset',
    'cd',
    'echo',
    'exit',
    'sudo',
    'source',
  },
  literals: {'true', 'false'},
  lineComments: ['#'],
  types: false,
);

const _data = _Grammar(
  literals: {'true', 'false', 'null', 'yes', 'no', 'on', 'off'},
  lineComments: ['#'],
  types: false,
);

const _json = _Grammar(literals: {'true', 'false', 'null'}, types: false);

const _sql = _Grammar(
  keywords: {
    'select',
    'from',
    'where',
    'and',
    'or',
    'not',
    'insert',
    'into',
    'values',
    'update',
    'set',
    'delete',
    'create',
    'table',
    'index',
    'drop',
    'alter',
    'join',
    'left',
    'right',
    'inner',
    'outer',
    'on',
    'group',
    'by',
    'order',
    'limit',
    'as',
    'distinct',
    'having',
    'primary',
    'key',
    'SELECT',
    'FROM',
    'WHERE',
    'AND',
    'OR',
    'NOT',
    'INSERT',
    'INTO',
    'VALUES',
    'UPDATE',
    'SET',
    'DELETE',
    'CREATE',
    'TABLE',
    'INDEX',
    'DROP',
    'ALTER',
    'JOIN',
    'LEFT',
    'RIGHT',
    'INNER',
    'OUTER',
    'ON',
    'GROUP',
    'BY',
    'ORDER',
    'LIMIT',
    'AS',
    'DISTINCT',
    'HAVING',
    'PRIMARY',
    'KEY',
  },
  literals: {'NULL', 'null', 'TRUE', 'FALSE', 'true', 'false'},
  lineComments: ['--'],
  blockComment: ('/*', '*/'),
  types: false,
);

/// Strings and numbers only: an unknown language gets no keyword guesses.
const _plain = _Grammar(types: false);

_Grammar _grammarFor(String? language) {
  switch (language?.toLowerCase()) {
    case 'dart':
      return _dart;
    case 'go' || 'golang':
      return _go;
    case 'js' ||
        'jsx' ||
        'javascript' ||
        'ts' ||
        'tsx' ||
        'typescript' ||
        'mjs' ||
        'cjs':
      return _js;
    case 'c' ||
        'h' ||
        'cpp' ||
        'c++' ||
        'cc' ||
        'hpp' ||
        'java' ||
        'kotlin' ||
        'kt' ||
        'swift' ||
        'rust' ||
        'rs' ||
        'cs' ||
        'csharp' ||
        'objc' ||
        'zig':
      return _cLike;
    case 'py' || 'python' || 'python3':
      return _python;
    case 'sh' || 'bash' || 'zsh' || 'shell' || 'console' || 'fish':
      return _shell;
    case 'yaml' ||
        'yml' ||
        'toml' ||
        'ini' ||
        'conf' ||
        'dockerfile' ||
        'makefile' ||
        'make':
      return _data;
    case 'json' || 'jsonc' || 'json5':
      return _json;
    case 'sql':
      return _sql;
    default:
      return _plain;
  }
}

bool _isDigit(int c) => c >= 0x30 && c <= 0x39;

bool _isIdentStart(int c) =>
    (c >= 0x41 && c <= 0x5A) || (c >= 0x61 && c <= 0x7A) || c == 0x5F;

bool _isIdent(int c) => _isIdentStart(c) || _isDigit(c);

/// Splits [code] into coloured runs for [language] (a fence's info word).
/// Concatenating every token's text gives [code] back unchanged.
List<CodeToken> highlightCode(String code, String? language) {
  final grammar = _grammarFor(language);
  final tokens = <CodeToken>[];
  final plain = StringBuffer();

  void flush() {
    if (plain.isNotEmpty) {
      tokens.add((text: plain.toString(), kind: CodeTokenKind.plain));
      plain.clear();
    }
  }

  void emit(String text, CodeTokenKind kind) {
    flush();
    tokens.add((text: text, kind: kind));
  }

  final len = code.length;
  var i = 0;
  outer:
  while (i < len) {
    final c = code.codeUnitAt(i);

    for (final marker in grammar.lineComments) {
      // A shell `#` only opens a comment at a word boundary (`a#b` is not one).
      if (code.startsWith(marker, i) &&
          (marker != '#' ||
              i == 0 ||
              code.codeUnitAt(i - 1) == 0x20 ||
              code.codeUnitAt(i - 1) == 0x09 ||
              code.codeUnitAt(i - 1) == 0x0A)) {
        final nl = code.indexOf('\n', i);
        final end = nl < 0 ? len : nl;
        emit(code.substring(i, end), CodeTokenKind.comment);
        i = end;
        continue outer;
      }
    }

    final block = grammar.blockComment;
    if (block != null && code.startsWith(block.$1, i)) {
      final close = code.indexOf(block.$2, i + block.$1.length);
      final end = close < 0 ? len : close + block.$2.length;
      emit(code.substring(i, end), CodeTokenKind.comment);
      i = end;
      continue;
    }

    if (grammar.quotes.contains(String.fromCharCode(c))) {
      var j = i + 1;
      while (j < len) {
        final d = code.codeUnitAt(j);
        if (d == 0x5C && j + 1 < len) {
          j += 2;
          continue;
        }
        j++;
        // Backtick strings may span lines; the others end at a newline.
        if (d == c || (d == 0x0A && c != 0x60)) {
          break;
        }
      }
      emit(code.substring(i, j), CodeTokenKind.string);
      i = j;
      continue;
    }

    if (_isDigit(c) && (i == 0 || !_isIdent(code.codeUnitAt(i - 1)))) {
      var j = i + 1;
      while (j < len) {
        final d = code.codeUnitAt(j);
        if (_isIdent(d) || d == 0x2E) {
          j++;
        } else {
          break;
        }
      }
      emit(code.substring(i, j), CodeTokenKind.number);
      i = j;
      continue;
    }

    if (_isIdentStart(c)) {
      var j = i + 1;
      while (j < len && _isIdent(code.codeUnitAt(j))) {
        j++;
      }
      final word = code.substring(i, j);
      if (grammar.keywords.contains(word)) {
        emit(word, CodeTokenKind.keyword);
      } else if (grammar.literals.contains(word)) {
        emit(word, CodeTokenKind.literal);
      } else if (grammar.types && c >= 0x41 && c <= 0x5A && word.length > 1) {
        emit(word, CodeTokenKind.type);
      } else {
        plain.write(word);
      }
      i = j;
      continue;
    }

    plain.writeCharCode(c);
    i++;
  }
  flush();
  return tokens;
}
