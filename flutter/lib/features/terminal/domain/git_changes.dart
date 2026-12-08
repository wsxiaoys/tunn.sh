import 'package:tunn_app/features/terminal/domain/node_status.dart';

/// Git reads for the files panel: the command lines for one node `exec`, and
/// what `git status --porcelain` prints as records. Pure logic — no widgets,
/// no session. Ported from the web client (`web/app/src/views/changes.ts`).

/// One `exec` that reads the repo root and the status together: `rev-parse`
/// prints the root, a NUL, then `git status`. A NUL cannot appear in a path,
/// so it is the one safe separator (stderr is not NUL-delimited).
String statusCmd(String from) {
  final root = gitCmd(from, 'rev-parse --show-toplevel');
  final status = gitCmd(from, 'status --porcelain=v1 -z -b');
  return 'r=\$($root) && printf \'%s\\0\' "\$r" && $status';
}

/// The combined `exec`'s answer: the repo root, then the porcelain status.
({String repo, String status})? parseStatus(String stdout) {
  final nul = stdout.indexOf('\u0000');
  if (nul < 0) {
    return null;
  }
  return (repo: stdout.substring(0, nul), status: stdout.substring(nul + 1));
}

/// What `git status -b` says about the checked-out branch.
class GitBranch {
  const GitBranch({
    required this.name,
    this.upstream,
    this.ahead = 0,
    this.behind = 0,
    this.detached = false,
    this.unborn = false,
  });

  final String name;
  final String? upstream;
  final int ahead;
  final int behind;
  final bool detached;

  /// A repository with no commit yet.
  final bool unborn;

  @override
  bool operator ==(Object other) =>
      other is GitBranch &&
      other.name == name &&
      other.upstream == upstream &&
      other.ahead == ahead &&
      other.behind == behind &&
      other.detached == detached &&
      other.unborn == unborn;

  @override
  int get hashCode =>
      Object.hash(name, upstream, ahead, behind, detached, unborn);

  @override
  String toString() =>
      'GitBranch(name: $name, upstream: $upstream, ahead: $ahead, '
      'behind: $behind, detached: $detached, unborn: $unborn)';
}

/// One working-tree change: git's index (`x`) and work-tree (`y`) status
/// letters, the path relative to the repo root, and the original path of a
/// rename or copy.
class GitChange {
  const GitChange({
    required this.x,
    required this.y,
    required this.path,
    this.from,
  });

  final String x;
  final String y;
  final String path;
  final String? from;

  @override
  bool operator ==(Object other) =>
      other is GitChange &&
      other.x == x &&
      other.y == y &&
      other.path == path &&
      other.from == from;

  @override
  int get hashCode => Object.hash(x, y, path, from);

  @override
  String toString() => 'GitChange(x: $x, y: $y, path: $path, from: $from)';
}

/// The `##` header `git status -b -z` prints first, parsed. `git status`
/// prints paths relative to the repository root and the header alongside
/// them, so one call answers both the branch and the list.
GitBranch? parseBranch(String porcelainZ) {
  String? header;
  for (final rec in porcelainZ.split('\u0000')) {
    if (rec.startsWith('## ')) {
      header = rec;
      break;
    }
  }
  if (header == null) {
    return null;
  }
  var name = header.substring(3);
  var unborn = false;
  const unbornPrefix = 'No commits yet on ';
  if (name.startsWith(unbornPrefix)) {
    name = name.substring(unbornPrefix.length);
    unborn = true;
  }
  if (name == 'HEAD (no branch)') {
    return GitBranch(name: 'HEAD', detached: true, unborn: unborn);
  }
  String? upstream;
  var ahead = 0;
  var behind = 0;
  final dots = name.indexOf('...');
  if (dots >= 0) {
    final rest = name.substring(dots + 3);
    name = name.substring(0, dots);
    final bracket = rest.indexOf(' [');
    upstream = bracket >= 0 ? rest.substring(0, bracket) : rest;
    final tail = bracket >= 0 ? rest.substring(bracket) : '';
    final a = RegExp(r'ahead (\d+)').firstMatch(tail);
    final b = RegExp(r'behind (\d+)').firstMatch(tail);
    ahead = a == null ? 0 : int.parse(a.group(1)!);
    behind = b == null ? 0 : int.parse(b.group(1)!);
  }
  return GitBranch(
    name: name,
    upstream: upstream,
    ahead: ahead,
    behind: behind,
    unborn: unborn,
  );
}

/// A repository larger than this answers with its first slice.
const int maxChanges = 2000;

/// `git status --porcelain=v1 -z` as records; nothing is quoted, so names are
/// verbatim. A rename or copy is `XY path` then the original path; every other
/// record stands alone. The `##` branch header is skipped.
List<GitChange> parseChanges(String porcelainZ) {
  final out = <GitChange>[];
  final parts = porcelainZ.split('\u0000');
  for (var i = 0; i < parts.length && out.length < maxChanges; i++) {
    final rec = parts[i];
    if (rec.isEmpty || rec.startsWith('##')) {
      continue;
    }
    final x = rec.isNotEmpty ? rec[0] : ' ';
    final y = rec.length > 1 ? rec[1] : ' ';
    final path = rec.length > 3 ? rec.substring(3) : '';
    final isRename = x == 'R' || x == 'C';
    final from = isRename && i + 1 < parts.length ? parts[++i] : null;
    out.add(GitChange(x: x, y: y, path: path, from: from));
  }
  return out;
}

/// git's letter for a change, one per row.
String changeMark(GitChange c) {
  if (c.x == '?' && c.y == '?') {
    return '?';
  }
  if (c.x == 'U' ||
      c.y == 'U' ||
      (c.x == 'A' && c.y == 'A') ||
      (c.x == 'D' && c.y == 'D')) {
    return 'U';
  }
  for (final ch in [c.x, c.y]) {
    if (ch == 'D' || ch == 'R' || ch == 'C' || ch == 'A' || ch == 'T') {
      return ch;
    }
  }
  return 'M';
}

/// The changes as the three sections the panel lists, in a fixed order. A file
/// with both index and work-tree changes appears in both `staged` and
/// `changes`, so neither side hides the other.
class GitChangeGroup {
  const GitChangeGroup({
    required this.staged,
    required this.changes,
    required this.untracked,
  });

  final List<GitChange> staged;
  final List<GitChange> changes;
  final List<GitChange> untracked;
}

GitChangeGroup groupChanges(List<GitChange> list) {
  final staged = <GitChange>[];
  final changes = <GitChange>[];
  final untracked = <GitChange>[];
  for (final c in list) {
    if (c.x == '?' && c.y == '?') {
      untracked.add(c);
      continue;
    }
    if (c.x != ' ' && c.x != '?') {
      staged.add(c);
    }
    if (c.y != ' ' && c.y != '?') {
      changes.add(c);
    }
  }
  return GitChangeGroup(
    staged: staged,
    changes: changes,
    untracked: untracked,
  );
}

/// One change's read-only diff command, rooted at the repository root. The
/// index is diffed against `HEAD` when [staged], else the work tree against
/// the index.
String diffCmd(String repo, GitChange change, {required bool staged}) {
  final args = staged
      ? 'diff --cached --no-color -- ${shellQuote(change.path)}'
      : 'diff --no-color -- ${shellQuote(change.path)}';
  return gitCmd(repo, args);
}
