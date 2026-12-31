/// Pure helpers for building safe remote upload paths.
library;

import 'package:tunn_app/core/paths/posix_paths.dart';

/// Default remote directory (under the user's home) that uploads land in,
/// with one dated subdirectory per day.
const defaultUploadDirectoryName = '.cache/tunn.sh/uploads';

/// Formats the dated subdirectory for an upload batch: `yyyy-mm-dd`.
String uploadDateDirectory(DateTime now) {
  String pad(int value) => value.toString().padLeft(2, '0');
  return '${now.year.toString().padLeft(4, '0')}-'
      '${pad(now.month)}-${pad(now.day)}';
}

final RegExp _winDriveRe = RegExp(r'^/?([A-Za-z]):($|/.*)$');

String _canonicalizeSftpDrivePath(String path) {
  final normalized = path.trim().replaceAll('\\', '/');
  final match = _winDriveRe.firstMatch(normalized);
  if (match == null) {
    return normalized;
  }
  final drive = match.group(1)!.toUpperCase();
  final rest = match.group(2)!;
  return normalizePosixPath('/$drive:${rest.isEmpty ? '/' : rest}');
}

/// Resolves the absolute remote upload directory for a host.
///
/// [home] is the server-resolved home directory. A [custom] directory from
/// host settings may be absolute, `~/`-relative, or home-relative; on Windows
/// hosts (when [isWindows] is true or [home] is a Windows drive path), Windows
/// drive paths (`D:\uploads`, `C:/temp`) and tilde paths (`~\incoming`,
/// `~/incoming`) are also resolved to canonical SFTP `/X:/...` form.
///
/// Priority: [custom] (used as-is, no dated subdirectory appended), else the
/// cache default `$home/.cache/tunn.sh/uploads/<yyyy-mm-dd>`.
String resolveUploadDirectory({
  required String home,
  required DateTime now,
  String? custom,
  bool isWindows = false,
}) {
  final base = custom?.trim();
  final trimmedHome = home.trim();
  final windows = isWindows || isWindowsDrivePath(trimmedHome);
  if (windows) {
    final root = isWindowsDrivePath(trimmedHome)
        ? _canonicalizeSftpDrivePath(trimmedHome)
        : (trimmedHome.isEmpty
              ? '/'
              : _stripTrailingSlash(trimmedHome.replaceAll('\\', '/')));
    if (base == null || base.isEmpty) {
      return joinPath(
        root,
        '$defaultUploadDirectoryName/${uploadDateDirectory(now)}',
      );
    }
    if (isWindowsDrivePath(base)) {
      return _canonicalizeSftpDrivePath(base);
    }
    if (base == '~' || base == '~/' || base == r'~\') {
      return root;
    }
    if (base.startsWith('~/') || base.startsWith(r'~\')) {
      final rel = base.substring(2).replaceAll('\\', '/');
      return normalizePosixPath(joinPath(root, rel));
    }
    if (base.startsWith('/')) {
      return normalizeFolderPath(base);
    }
    final rel = base.replaceAll('\\', '/');
    return normalizePosixPath(joinPath(root, rel));
  }

  final root = home.endsWith('/') ? home.substring(0, home.length - 1) : home;
  if (base == null || base.isEmpty) {
    return '$root/$defaultUploadDirectoryName/${uploadDateDirectory(now)}';
  }
  if (base.startsWith('/')) {
    return _stripTrailingSlash(base);
  }
  if (base == '~') {
    return root;
  }
  if (base.startsWith('~/')) {
    return _stripTrailingSlash('$root/${base.substring(2)}');
  }
  return _stripTrailingSlash('$root/$base');
}

String _stripTrailingSlash(String path) {
  return path.length > 1 && path.endsWith('/')
      ? path.substring(0, path.length - 1)
      : path;
}

/// Makes a picked filename safe to use as a single remote path segment.
///
/// Path separators and control characters are removed so a hostile or odd
/// filename cannot escape the upload directory; everything else — spaces,
/// Unicode, punctuation — is preserved for recognizability because inserted
/// paths are always shell-quoted separately.
String sanitizeUploadFileName(String name) {
  var base = name.split('/').last.split(r'\').last;
  base = base.replaceAll(RegExp(r'[\x00-\x1f\x7f]'), '').trim();
  if (base.isEmpty || base == '.' || base == '..') {
    return 'file';
  }
  return base;
}

/// Picks a name that does not collide with [existing] entries, preserving
/// the extension: `photo.jpg` becomes `photo-143502.jpg` (upload time), and
/// `photo-143502-2.jpg` if even that is taken.
String resolveUploadCollision(String name, Set<String> existing, DateTime now) {
  if (!existing.contains(name)) {
    return name;
  }
  final dot = name.lastIndexOf('.');
  final stem = dot > 0 ? name.substring(0, dot) : name;
  final extension = dot > 0 ? name.substring(dot) : '';
  String pad(int value) => value.toString().padLeft(2, '0');
  final stamp = '${pad(now.hour)}${pad(now.minute)}${pad(now.second)}';
  var candidate = '$stem-$stamp$extension';
  var counter = 2;
  while (existing.contains(candidate)) {
    candidate = '$stem-$stamp-$counter$extension';
    counter += 1;
  }
  return candidate;
}

const _posixSafePattern = r'^[A-Za-z0-9._/\-]+$';

/// Quotes [value] for safe literal use in a POSIX shell command line.
///
/// Values made only of unambiguously safe characters pass through unquoted;
/// everything else is wrapped in single quotes with embedded single quotes
/// escaped as `'\''`, which keeps spaces, quotes, `$`, parentheses, newlines,
/// and globs literal in sh/bash/zsh/fish.
String posixShellQuote(String value) {
  if (value.isNotEmpty &&
      !value.startsWith('-') &&
      RegExp(_posixSafePattern).hasMatch(value)) {
    return value;
  }
  return "'${value.replaceAll("'", "'\\''")}'";
}

/// Quotes a remote path for insertion into a shell command line, keeping a
/// leading `~/` unquoted so the shell still expands it: `~/a b/c.png` becomes
/// `~/'a b'/c.png`. Paths that are not home-relative fall back to
/// [posixShellQuote].
String posixShellQuotePath(String path) {
  if (!path.startsWith('~/')) {
    return posixShellQuote(path);
  }
  final rest = path.substring(2);
  if (rest.isEmpty) {
    return path;
  }
  final quotedSegments = rest
      .split('/')
      .map(_posixShellQuotePathSegment)
      .join('/');
  return '~/$quotedSegments';
}

String _posixShellQuotePathSegment(String segment) {
  if (segment.isEmpty) {
    return '';
  }
  if (RegExp(_posixSafePattern).hasMatch(segment)) {
    return segment;
  }
  return "'${segment.replaceAll("'", "'\\''")}'";
}
