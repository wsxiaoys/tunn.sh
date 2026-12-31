/// POSIX path helpers shared by the files cache, files panel, and theme
/// preferences. Paths are the node's slash-separated SFTP view (including
/// canonical Windows drive paths such as `/C:/Users/Alice` and drive root
/// `/C:/`).
library;

final RegExp _sftpDriveRootRe = RegExp(r'^/[A-Za-z]:/?$');
final RegExp _sftpDrivePrefixRe = RegExp(r'^/([A-Za-z]):($|/.*)$');
final RegExp _windowsDrivePathRe = RegExp(r'^/?[A-Za-z]:($|[/\\].*)$');
final RegExp _ntObjectNamespaceRe = RegExp(r'^[/\\]\?\?(?:$|[/\\])');

/// Whether [path] is a filesystem root: POSIX `/` or a canonical SFTP Windows
/// drive root (`/C:/` or `/C:`).
bool isRootPath(String path) => path == '/' || _sftpDriveRootRe.hasMatch(path);

/// Whether [path] begins with a Windows drive prefix in either native
/// (`C:\...`, `C:/...`, `C:`) or leading-slash SFTP (`/C:/...`, `/C:\...`,
/// `/C:`) form.
bool isWindowsDrivePath(String path) => _windowsDrivePathRe.hasMatch(path);

/// Whether [path] is a Windows UNC share (`\\server\share`, `//server/share`,
/// `/\...`, `\/...`) or Win32/NT device namespace path (`\\?\...`,
/// `\\.\...`, `\??\...`, `/??/...`), matching the daemon's SFTP guard.
bool isDisallowedWindowsUncOrDevicePath(String path) {
  if (path.length >= 2) {
    final c0 = path.codeUnitAt(0);
    final c1 = path.codeUnitAt(1);
    final s0 = c0 == 0x2F || c0 == 0x5C;
    final s1 = c1 == 0x2F || c1 == 0x5C;
    if (s0 && s1) {
      return true;
    }
  }
  return _ntObjectNamespaceRe.hasMatch(path);
}

/// The final path segment, or the path itself when it has none. A trailing
/// slash is ignored and `/` is its own name.
String baseName(String path) {
  if (path.isEmpty) {
    return path;
  }
  var trimmed = path;
  while (trimmed.length > 1 && trimmed.endsWith('/')) {
    trimmed = trimmed.substring(0, trimmed.length - 1);
  }
  if (trimmed == '/') {
    return '/';
  }
  final slash = trimmed.lastIndexOf('/');
  return slash == -1 ? trimmed : trimmed.substring(slash + 1);
}

/// The folder holding [path]: `/` for a top-level POSIX entry, `/C:/` for a
/// top-level Windows SFTP drive entry or drive root, and `''` for a bare name
/// with no slash at all.
String dirName(String path) {
  if (_sftpDriveRootRe.hasMatch(path)) {
    return path.endsWith('/') ? path : '$path/';
  }
  final slash = path.lastIndexOf('/');
  if (slash < 0) {
    return '';
  }
  if (slash == 0) {
    return '/';
  }
  final dir = path.substring(0, slash);
  if (_sftpDriveRootRe.hasMatch(dir)) {
    return '$dir/';
  }
  return dir;
}

/// [name] under [parent], collapsing a trailing slash on the parent.
String joinPath(String parent, String name) {
  if (parent.isEmpty || parent == '/') {
    return '/$name';
  }
  final base = parent.endsWith('/')
      ? parent.substring(0, parent.length - 1)
      : parent;
  return '$base/$name';
}

/// The parent folder of [path], saturating at `/` (or `/C:/` for a canonical
/// SFTP Windows drive path).
String parentPath(String path) {
  if (path == '/') {
    return '/';
  }
  var trimmed = path;
  while (trimmed.length > 1 && trimmed.endsWith('/')) {
    trimmed = trimmed.substring(0, trimmed.length - 1);
  }
  if (_sftpDriveRootRe.hasMatch(trimmed)) {
    return '$trimmed/';
  }
  final slash = trimmed.lastIndexOf('/');
  if (slash <= 0) {
    return '/';
  }
  final parent = trimmed.substring(0, slash);
  if (_sftpDriveRootRe.hasMatch(parent)) {
    return '$parent/';
  }
  return parent;
}

/// [path] with the user's [home] shown as `~`. An empty or root [home] leaves
/// [path] unchanged.
String tildePath(String path, String home) {
  if (home.isEmpty || isRootPath(home)) {
    return path;
  }
  if (path == home) {
    return '~';
  }
  if (path.startsWith('$home/')) {
    return '~${path.substring(home.length)}';
  }
  return path;
}

/// Normalizes an absolute POSIX or canonical SFTP Windows directory [path]:
/// trims whitespace and strips trailing slashes while preserving `/` and
/// canonicalizing Windows drive roots (`/C:` / `/C:/`) to `/C:/`.
/// Returns `''` when [path] is not absolute.
String normalizeFolderPath(String path) {
  var trimmed = path.trim();
  if (trimmed.isEmpty || !trimmed.startsWith('/')) {
    return '';
  }
  while (trimmed.length > 1 && trimmed.endsWith('/')) {
    trimmed = trimmed.substring(0, trimmed.length - 1);
  }
  if (_sftpDriveRootRe.hasMatch(trimmed)) {
    return '$trimmed/';
  }
  return trimmed;
}

/// Normalizes an absolute POSIX or canonical SFTP Windows [path]: trims
/// whitespace, collapses repeated slashes and `.` segments, and resolves `..`
/// segments (clamping at `/` or `/C:/` without ever popping the drive letter).
/// Returns `''` when [path] is empty or does not start with `/`.
String normalizePosixPath(String path) {
  final trimmed = path.trim();
  if (trimmed.isEmpty || !trimmed.startsWith('/')) {
    return '';
  }
  final driveMatch = _sftpDrivePrefixRe.firstMatch(trimmed);
  final String prefix;
  final String body;
  if (driveMatch != null) {
    prefix = '/${driveMatch.group(1)!}:';
    body = driveMatch.group(2)!;
  } else {
    prefix = '';
    body = trimmed;
  }
  final segments = <String>[];
  for (final segment in body.split('/')) {
    if (segment.isEmpty || segment == '.') {
      continue;
    }
    if (segment == '..') {
      if (segments.isNotEmpty) {
        segments.removeLast();
      }
      continue;
    }
    segments.add(segment);
  }
  if (prefix.isNotEmpty) {
    return segments.isEmpty ? '$prefix/' : '$prefix/${segments.join('/')}';
  }
  return segments.isEmpty ? '/' : '/${segments.join('/')}';
}

/// Expands a leading `~` or `~/` using [home] and normalizes trailing slashes.
/// Returns the trimmed input unchanged when [home] is empty or [input] does not
/// start with `~`.
String expandTildePath(String input, String? home) {
  final trimmed = input.trim();
  if (trimmed.isEmpty) {
    return '';
  }
  final resolvedHome = home == null ? '' : normalizeFolderPath(home);
  if (resolvedHome.isNotEmpty) {
    if (trimmed == '~') {
      return resolvedHome;
    }
    if (trimmed.startsWith('~/')) {
      return normalizeFolderPath(joinPath(resolvedHome, trimmed.substring(2)));
    }
  }
  if (trimmed.startsWith('/')) {
    return normalizeFolderPath(trimmed);
  }
  return trimmed;
}

/// Whether [path] is a transient system/worktree folder that should not clutter
/// recent-directory suggestions (temp roots and herdr-managed worktrees).
bool isTransientFolderPath(String path) {
  final normalized = normalizeFolderPath(path);
  if (normalized.isEmpty) {
    return true;
  }
  if (normalized == '/tmp' ||
      normalized.startsWith('/tmp/') ||
      normalized == '/private/tmp' ||
      normalized.startsWith('/private/tmp/') ||
      normalized == '/var/tmp' ||
      normalized.startsWith('/var/tmp/') ||
      normalized == '/var/folders' ||
      normalized.startsWith('/var/folders/')) {
    return true;
  }
  if (normalized.endsWith('/.herdr/worktrees') ||
      normalized.contains('/.herdr/worktrees/')) {
    return true;
  }
  return false;
}

/// Normalizes, filters out empty/transient paths, deduplicates, and caps
/// recent-directory [candidates] to at most [maxCount] entries.
List<String> collectRecentFolderSuggestions(
  Iterable<String?> candidates, {
  int maxCount = 10,
}) {
  final seen = <String>{};
  final out = <String>[];
  for (final raw in candidates) {
    if (raw == null || raw.isEmpty) {
      continue;
    }
    final normalized = normalizeFolderPath(raw);
    if (normalized.isEmpty ||
        isTransientFolderPath(normalized) ||
        !seen.add(normalized)) {
      continue;
    }
    out.add(normalized);
    if (out.length >= maxCount) {
      break;
    }
  }
  return List<String>.unmodifiable(out);
}

/// Short chip labels for [paths]: `~` for [home], otherwise the folder's
/// [baseName], disambiguating colliding basenames with `<parent>/<base>`.
Map<String, String> disambiguatedFolderLabels(
  Iterable<String> paths, {
  String? home,
}) {
  final resolvedHome = home == null ? '' : normalizeFolderPath(home);
  final list = [for (final p in paths) normalizeFolderPath(p)]
      .where((p) => p.isNotEmpty)
      .toSet()
      .toList(growable: false);
  final counts = <String, int>{};
  for (final p in list) {
    final label = (resolvedHome.isNotEmpty && p == resolvedHome)
        ? '~'
        : baseName(p);
    counts[label] = (counts[label] ?? 0) + 1;
  }
  final out = <String, String>{};
  for (final p in list) {
    final short = (resolvedHome.isNotEmpty && p == resolvedHome)
        ? '~'
        : baseName(p);
    if ((counts[short] ?? 0) > 1 && !isRootPath(p) && short != '~') {
      final parent = baseName(parentPath(p));
      out[p] = parent.isNotEmpty && parent != '/' ? '$parent/$short' : p;
    } else {
      out[p] = short;
    }
  }
  return out;
}

/// Fish-style path shortening: returns [path] trimmed with trailing slashes
/// stripped (preserving `/` and `~`), abbreviating all intermediate directory
/// segments to their first Unicode rune (keeping leading dots plus the first
/// following rune for hidden directories, and leaving bare `.` / `..` intact),
/// while keeping any leading `~` or `/` prefix and the final segment intact.
String fishShortenPath(String path) {
  var trimmed = path.trim();
  if (trimmed.isEmpty) {
    return '';
  }
  while (trimmed.length > 1 && trimmed.endsWith('/')) {
    trimmed = trimmed.substring(0, trimmed.length - 1);
  }
  if (trimmed == '/' || trimmed == '~') {
    return trimmed;
  }

  final String prefix;
  final String body;
  if (trimmed.startsWith('~/')) {
    prefix = '~/';
    body = trimmed.substring(2);
  } else if (trimmed.startsWith('/')) {
    prefix = '/';
    body = trimmed.substring(1);
  } else {
    prefix = '';
    body = trimmed;
  }

  final segments = body
      .split('/')
      .where((segment) => segment.isNotEmpty)
      .toList(growable: false);
  if (segments.length <= 1) {
    return '$prefix${segments.isEmpty ? '' : segments.single}';
  }

  final shortened = <String>[
    for (var i = 0; i < segments.length - 1; i++)
      _abbreviatePathSegment(segments[i]),
    segments.last,
  ];
  return '$prefix${shortened.join('/')}';
}

String _abbreviatePathSegment(String segment) {
  if (segment.isEmpty) {
    return '';
  }
  var dotCount = 0;
  while (dotCount < segment.length && segment.codeUnitAt(dotCount) == 0x2e) {
    dotCount++;
  }
  if (dotCount == segment.length) {
    return segment;
  }
  final firstRune = segment.substring(dotCount).runes.first;
  return '${segment.substring(0, dotCount)}${String.fromCharCode(firstRune)}';
}
