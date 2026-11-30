/// POSIX path helpers shared by the files cache and the files panel. Every
/// path is the node's absolute, slash-separated view — never a Windows path.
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
