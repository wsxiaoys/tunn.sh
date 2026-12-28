/// POSIX path helpers shared by the files cache, files panel, and theme
/// preferences. Every path is the node's absolute, slash-separated view —
/// never a Windows path.
library;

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

/// The folder holding [path]: `/` for a top-level entry and `''` for a bare
/// name with no slash at all.
String dirName(String path) {
  final slash = path.lastIndexOf('/');
  if (slash < 0) {
    return '';
  }
  if (slash == 0) {
    return '/';
  }
  return path.substring(0, slash);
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

/// The parent folder of [path], saturating at `/`.
String parentPath(String path) {
  if (path == '/') {
    return '/';
  }
  var trimmed = path;
  while (trimmed.length > 1 && trimmed.endsWith('/')) {
    trimmed = trimmed.substring(0, trimmed.length - 1);
  }
  final slash = trimmed.lastIndexOf('/');
  if (slash <= 0) {
    return '/';
  }
  return trimmed.substring(0, slash);
}

/// [path] with the user's [home] shown as `~`. An empty or root [home] leaves
/// [path] unchanged.
String tildePath(String path, String home) {
  if (home.isEmpty || home == '/') {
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

/// Normalizes an absolute POSIX directory [path]: trims whitespace and strips
/// trailing slashes (preserving `/`). Returns `''` when [path] is not absolute.
String normalizeFolderPath(String path) {
  var trimmed = path.trim();
  if (trimmed.isEmpty || !trimmed.startsWith('/')) {
    return '';
  }
  while (trimmed.length > 1 && trimmed.endsWith('/')) {
    trimmed = trimmed.substring(0, trimmed.length - 1);
  }
  return trimmed;
}

/// Normalizes an absolute POSIX [path]: trims whitespace, collapses repeated
/// slashes and `.` segments, and resolves `..` segments (clamping at `/`).
/// Returns `''` when [path] is empty or does not start with `/`.
String normalizePosixPath(String path) {
  final trimmed = path.trim();
  if (trimmed.isEmpty || !trimmed.startsWith('/')) {
    return '';
  }
  final segments = <String>[];
  for (final segment in trimmed.split('/')) {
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
    if ((counts[short] ?? 0) > 1 && p != '/' && short != '~') {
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
