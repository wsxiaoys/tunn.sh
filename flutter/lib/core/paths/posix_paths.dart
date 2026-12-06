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
