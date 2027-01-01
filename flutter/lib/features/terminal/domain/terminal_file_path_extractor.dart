import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:vt/vt.dart' show decodePercentEncodedPath;

/// A tappable target extracted from a terminal cell: either an `http://` /
/// `https://` URL or a file/directory path (from an OSC 8 `file://` hyperlink
/// or plain terminal text).
abstract class TerminalTapTarget {
  const TerminalTapTarget();
}

/// A remote file or directory path target extracted from an OSC 8 `file://`
/// hyperlink or plain terminal text.
final class TerminalFilePathTarget extends TerminalTapTarget {
  const TerminalFilePathTarget({
    required this.rawPath,
    required this.fromOsc8,
    this.line,
    this.column,
  });

  final String rawPath;
  final bool fromOsc8;
  final int? line;
  final int? column;

  @override
  bool operator ==(Object other) =>
      other is TerminalFilePathTarget &&
      other.rawPath == rawPath &&
      other.fromOsc8 == fromOsc8 &&
      other.line == line &&
      other.column == column;

  @override
  int get hashCode => Object.hash(rawPath, fromOsc8, line, column);

  @override
  String toString() =>
      'TerminalFilePathTarget(rawPath: $rawPath, fromOsc8: $fromOsc8, '
      'line: $line, column: $column)';
}

/// Characters that commonly trail a URL or file path in terminal output —
/// `done (see http://localhost:3000).` or `-> "docs/README.md"` — and must not
/// be treated as part of the target.
const _trailingPunctuation = '.,;:!?)]"\'>';

/// Matches candidate plain-text POSIX or Windows file paths with an optional
/// trailing `#L<line>(-L?<end>)` or `:<line>(:<col>)` anchor:
/// - Windows absolute drive: `C:\...`, `C:/...` (only at a genuine left
///   boundary so `error:/foo/bar.go:10` still extracts `/foo/bar.go:10`)
/// - Home-relative: `~/...`, `~\...`
/// - POSIX absolute: `/...` (not starting with `//`)
/// - Explicit relative: `./...`, `../...`, `.\...`, `..\...`
/// - Bare multi-segment relative: `seg1/seg2...`, `seg1\seg2...`
final _filePathPattern = RegExp(
  r'(?:'
  r'(?<=^|[\t\n\r "\x27(,;:<=\[`{]|[^\x00-\x7F])[A-Za-z]:[/\\][A-Za-z0-9._~+\-@%$()\[\]][A-Za-z0-9._~+\-@%$()\[\]/\\]*'
  r'|~[/\\](?:[A-Za-z0-9._~+\-@%$()\[\]][A-Za-z0-9._~+\-@%$()\[\]/\\]*)'
  r'|/(?!/)[A-Za-z0-9._~+\-@%$()\[\]][A-Za-z0-9._~+\-@%$()\[\]/]*'
  r'|\.\.?/[A-Za-z0-9._~+\-@%$()\[\]][A-Za-z0-9._~+\-@%$()\[\]/]*'
  r'|\.\.?\\[A-Za-z0-9._~+\-@%$()\[\]][A-Za-z0-9._~+\-@%$()\[\]/\\]*'
  r'|[A-Za-z0-9._@\-+][A-Za-z0-9._~+\-@%$]*/[A-Za-z0-9._~+\-@%$()\[\]][A-Za-z0-9._~+\-@%$()\[\]/]*'
  r'|[A-Za-z0-9._@\-+][A-Za-z0-9._~+\-@%$]*\\[A-Za-z0-9._~+\-@%$()\[\]][A-Za-z0-9._~+\-@%$()\[\]/\\]*'
  r')(?:(?:#L\d+(?:-L?\d+)?)|(?::\d+(?::\d+)?))?',
);

final _osc8LineFragmentPattern = RegExp(r'^L(\d+)(?:(?:-L?\d+)|(?::(\d+)))?$');
final _trailingHashLinePattern = RegExp(r'#L(\d+)(?:-L?\d+)?$');
final _trailingLineColPattern = RegExp(r':(\d+)(?::(\d+))?$');
final _digitsOnlyPattern = RegExp(r'^[0-9]+$');
final _winDriveLeadingPattern = RegExp(r'^[A-Za-z]:[/\\]');
final _winDriveColonPattern = RegExp(r'^[A-Za-z]:');
final _sftpDriveColonPattern = RegExp(r'^/[A-Za-z]:');
final _pathSeparatorPattern = RegExp(r'[/\\]');

/// Minimum index at which a `:line(:col)` suffix may begin so we never strip a
/// Windows drive colon (`C:` or `/C:`).
int _minLineColStart(String path) {
  if (_winDriveColonPattern.hasMatch(path)) {
    return 3;
  }
  if (_sftpDriveColonPattern.hasMatch(path)) {
    return 4;
  }
  return 1;
}

/// True when a `file://` [uri] carries an explicit path segment in [raw] rather
/// than an empty authority-only string (`file://`, `file://host`, `file://#a`).
bool hasExplicitFileUriPath(String raw, Uri uri) {
  final afterScheme = raw.indexOf('://');
  if (afterScheme < 0) return false;
  final rest = raw.substring(afterScheme + 3);
  final slash = rest.indexOf('/');
  if (slash < 0) return false;
  final query = rest.indexOf('?');
  final frag = rest.indexOf('#');
  if (query >= 0 && query < slash) return false;
  if (frag >= 0 && frag < slash) return false;
  return uri.path.isNotEmpty;
}

/// Parses an OSC 8 `file://` [uri] into a [TerminalFilePathTarget], decoding
/// percent-encoded path segments and extracting optional line/column anchors.
TerminalFilePathTarget? parseOsc8FileUri(Uri uri) {
  final rawUriPath = uri.host == '~' ? '~${uri.path}' : uri.path;
  var decodedPath = decodePercentEncodedPath(rawUriPath);
  if (decodedPath.isEmpty || isDisallowedWindowsUncOrDevicePath(decodedPath)) {
    return null;
  }

  int? line;
  int? column;
  final fragment = uri.fragment;
  if (fragment.isNotEmpty) {
    final fragMatch = _osc8LineFragmentPattern.firstMatch(fragment);
    if (fragMatch != null) {
      line = int.tryParse(fragMatch.group(1)!);
      final colGroup = fragMatch.group(2);
      if (colGroup != null) {
        column = int.tryParse(colGroup);
      }
    }
  }

  final lineColMatch = _trailingLineColPattern.firstMatch(decodedPath);
  if (lineColMatch != null &&
      lineColMatch.start >= _minLineColStart(decodedPath)) {
    decodedPath = decodedPath.substring(0, lineColMatch.start);
    line ??= int.tryParse(lineColMatch.group(1)!);
    final colGroup = lineColMatch.group(2);
    if (colGroup != null) {
      column ??= int.tryParse(colGroup);
    }
  }

  if (decodedPath.isEmpty) {
    return null;
  }
  return TerminalFilePathTarget(
    rawPath: decodedPath,
    fromOsc8: true,
    line: line,
    column: column,
  );
}

/// Extracts a plain-text POSIX file path covering [tappedIndex] inside [text],
/// or null when no valid file path sits at that position.
TerminalFilePathTarget? extractPlainTextFilePathAt(
  String text,
  int tappedIndex,
) {
  for (final match in _filePathPattern.allMatches(text)) {
    if (tappedIndex < match.start || tappedIndex >= match.end) {
      continue;
    }
    if (match.start > 0 &&
        !_isPathLeftBoundary(text.codeUnitAt(match.start - 1))) {
      continue;
    }
    if (_isInsideUriScheme(text, match.start) ||
        _isInsideUncOrDevicePath(text, match.start)) {
      continue;
    }

    final trimmed = trimTrailingTargetPunctuation(match.group(0)!);
    if (trimmed.isEmpty) {
      continue;
    }
    if (tappedIndex >= match.start + trimmed.length) {
      continue;
    }

    var path = trimmed;
    int? line;
    int? column;

    final hashMatch = _trailingHashLinePattern.firstMatch(path);
    if (hashMatch != null) {
      line = int.tryParse(hashMatch.group(1)!);
      path = path.substring(0, hashMatch.start);
    } else {
      final lineColMatch = _trailingLineColPattern.firstMatch(path);
      if (lineColMatch != null &&
          lineColMatch.start >= _minLineColStart(path)) {
        line = int.tryParse(lineColMatch.group(1)!);
        final colGroup = lineColMatch.group(2);
        if (colGroup != null) {
          column = int.tryParse(colGroup);
        }
        path = path.substring(0, lineColMatch.start);
      }
    }

    path = trimTrailingTargetPunctuation(path);
    if (!_isValidPlainTextPath(path)) {
      continue;
    }

    return TerminalFilePathTarget(
      rawPath: path,
      fromOsc8: false,
      line: line,
      column: column,
    );
  }
  return null;
}

/// True when a plain-text token is shaped like a remote *file path* rather than
/// an interactive TUI token (`/help`, `y/n`, `foo/bar`): an absolute path with at
/// least two non-empty segments (`/tmp/a.txt`), or a home-relative path with at
/// least one segment after `~/` (`~/.cache/tunn.sh/uploads/2026-12-10/a.png`).
bool isRemotePathShapedToken(String rawPath) {
  if (isDisallowedWindowsUncOrDevicePath(rawPath)) {
    return false;
  }
  if (rawPath.startsWith('~/') || rawPath.startsWith(r'~\')) {
    return rawPath
        .substring(2)
        .split(_pathSeparatorPattern)
        .any((segment) => segment.isNotEmpty);
  }
  if (_winDriveLeadingPattern.hasMatch(rawPath)) {
    return rawPath
        .substring(3)
        .split(_pathSeparatorPattern)
        .any((segment) => segment.isNotEmpty);
  }
  if (rawPath.startsWith('/') && !rawPath.startsWith('//')) {
    final segments = rawPath.split('/').where((segment) => segment.isNotEmpty);
    return segments.length >= 2;
  }
  return false;
}

/// Strips prose punctuation that commonly trails a URL or file path in terminal
/// output while preserving balanced `()` / `[]` pairs that belong to the token.
String trimTrailingTargetPunctuation(String token) {
  var end = token.length;
  while (end > 0) {
    final char = token[end - 1];
    if (!_trailingPunctuation.contains(char)) {
      break;
    }
    // Keep a closing bracket/quote pair that belongs to the token itself, e.g.
    // the `]` in `http://[::1]:5173`; strip one that merely follows the link,
    // e.g. the `)` in `see http://localhost:3000).`.
    if (char == ')') {
      if (_countChar(token, '(', end) >= _countChar(token, ')', end)) {
        break;
      }
    } else if (char == ']') {
      if (_countChar(token, '[', end) >= _countChar(token, ']', end)) {
        break;
      }
    }
    end--;
  }
  return token.substring(0, end);
}

bool _isPathLeftBoundary(int codeUnit) {
  if (codeUnit > 0x7F) {
    return true;
  }
  switch (codeUnit) {
    case 0x09: // \t
    case 0x0A: // \n
    case 0x0D: // \r
    case 0x20: // space
    case 0x22: // "
    case 0x27: // '
    case 0x28: // (
    case 0x2C: // ,
    case 0x3A: // :
    case 0x3B: // ;
    case 0x3C: // <
    case 0x3D: // =
    case 0x5B: // [
    case 0x60: // `
    case 0x7B: // {
      return true;
    default:
      return false;
  }
}

/// True when [index] sits inside the body of a `<scheme>://...` URI token
/// (e.g. `ftp://host:21/dir/file.txt` where `:` precedes `21/dir/file.txt`).
bool _isInsideUriScheme(String text, int index) {
  var i = index - 1;
  while (i >= 0) {
    final cu = text.codeUnitAt(i);
    if (cu <= 0x20 ||
        cu > 0x7F ||
        cu == 0x22 /* '"' */ ||
        cu == 0x27 /* "'" */ ||
        cu == 0x28 /* '(' */ ||
        cu == 0x29 /* ')' */ ||
        cu == 0x2C /* ',' */ ||
        cu == 0x3B /* ';' */ ||
        cu == 0x3C /* '<' */ ||
        cu == 0x3D /* '=' */ ||
        cu == 0x3E /* '>' */ ||
        cu == 0x5B /* '[' */ ||
        cu == 0x5D /* ']' */ ||
        cu == 0x60 /* '`' */ ||
        cu == 0x7B /* '{' */ ||
        cu == 0x7D /* '}' */ ) {
      break;
    }
    if (cu == 0x3A /* ':' */ &&
        i + 2 < text.length &&
        text.codeUnitAt(i + 1) == 0x2F /* '/' */ &&
        text.codeUnitAt(i + 2) == 0x2F /* '/' */ ) {
      return true;
    }
    i--;
  }
  return false;
}

/// True when [index] sits inside a UNC (`\\server\share\...`, `//server/...`)
/// or Win32/NT device namespace (`\\?\...`, `\\.\...`, `\??\...`) token.
bool _isInsideUncOrDevicePath(String text, int index) {
  var start = index;
  while (start > 0) {
    final cu = text.codeUnitAt(start - 1);
    if (cu <= 0x20 ||
        cu > 0x7F ||
        cu == 0x22 /* '"' */ ||
        cu == 0x27 /* "\'" */ ||
        cu == 0x28 /* '(' */ ||
        cu == 0x29 /* ')' */ ||
        cu == 0x2C /* ',' */ ||
        cu == 0x3B /* ';' */ ||
        cu == 0x3C /* '<' */ ||
        cu == 0x3D /* '=' */ ||
        cu == 0x3E /* '>' */ ||
        cu == 0x5B /* '[' */ ||
        cu == 0x5D /* ']' */ ||
        cu == 0x60 /* '`' */ ||
        cu == 0x7B /* '{' */ ||
        cu == 0x7D /* '}' */ ) {
      break;
    }
    start--;
  }
  return isDisallowedWindowsUncOrDevicePath(text.substring(start));
}

bool _isValidPlainTextPath(String path) {
  if (path.isEmpty || path == '/' || isDisallowedWindowsUncOrDevicePath(path)) {
    return false;
  }
  if (_winDriveLeadingPattern.hasMatch(path)) {
    return path
        .substring(3)
        .split(_pathSeparatorPattern)
        .any((s) => s.isNotEmpty);
  }
  if (path.startsWith('~/') || path.startsWith(r'~\')) {
    if (path.length <= 2) {
      return false;
    }
  } else if (path.startsWith('./') || path.startsWith(r'.\')) {
    if (path.length <= 2) {
      return false;
    }
  } else if (path.startsWith('../') || path.startsWith(r'..\')) {
    if (path.length <= 3) {
      return false;
    }
  } else if (!path.startsWith('/')) {
    final segments = path
        .split(_pathSeparatorPattern)
        .where((s) => s.isNotEmpty)
        .toList();
    if (segments.length < 2) {
      return false;
    }
  }
  return !_isAllNumericPathSegments(path);
}

bool _isAllNumericPathSegments(String path) {
  final segments = path.split(_pathSeparatorPattern).where((s) => s.isNotEmpty);
  if (segments.isEmpty) {
    return true;
  }
  for (final segment in segments) {
    if (!_digitsOnlyPattern.hasMatch(segment)) {
      return false;
    }
  }
  return true;
}

int _countChar(String text, String char, int end) {
  var count = 0;
  for (var i = 0; i < end; i++) {
    if (text[i] == char) {
      count++;
    }
  }
  return count;
}
