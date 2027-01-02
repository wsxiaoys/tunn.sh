/// Git domain types and JSON decoders for the node `/ext/app/v1/git/*` HTTP endpoints.
/// Pure logic — no widgets, no session.

/// What `GET /ext/app/v1/git/status` says about the checked-out branch.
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

  static GitBranch? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final name = json['name'];
    if (name is! String || name.isEmpty) {
      return null;
    }
    final rawUpstream = json['upstream'];
    final upstream = rawUpstream is String && rawUpstream.isNotEmpty
        ? rawUpstream
        : null;
    final ahead = json['ahead'];
    final behind = json['behind'];
    return GitBranch(
      name: name,
      upstream: upstream,
      ahead: ahead is int && ahead > 0 ? ahead : 0,
      behind: behind is int && behind > 0 ? behind : 0,
      detached: json['detached'] == true,
      unborn: json['unborn'] == true,
    );
  }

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

  static GitChange? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final x = json['x'];
    final y = json['y'];
    final path = json['path'];
    if (x is! String || y is! String || path is! String || path.isEmpty) {
      return null;
    }
    final rawOrig = json['orig_path'];
    final from = rawOrig is String && rawOrig.isNotEmpty ? rawOrig : null;
    return GitChange(x: x, y: y, path: path, from: from);
  }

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
  return GitChangeGroup(staged: staged, changes: changes, untracked: untracked);
}

/// Wire payload decoded from `GET /ext/app/v1/git/status`.
class NodeGitStatus {
  const NodeGitStatus({
    required this.isRepo,
    required this.gitAvailable,
    this.repo = '',
    this.branch,
    this.changes = const [],
  });

  final bool isRepo;
  final bool gitAvailable;
  final String repo;
  final GitBranch? branch;
  final List<GitChange> changes;

  static NodeGitStatus? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final rawRepo = json['repo'];
    final rawChanges = json['changes'];
    return NodeGitStatus(
      isRepo: json['is_repo'] == true,
      gitAvailable: json['git_available'] != false,
      repo: rawRepo is String ? rawRepo : '',
      branch: GitBranch.fromJson(json['branch']),
      changes: rawChanges is List
          ? List<GitChange>.unmodifiable(
              rawChanges.map(GitChange.fromJson).nonNulls,
            )
          : const [],
    );
  }
}

/// Wire payload decoded from `GET /ext/app/v1/git/diff`.
class NodeGitDiff {
  const NodeGitDiff({required this.diff, this.truncated = false});

  final String diff;
  final bool truncated;

  static NodeGitDiff? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final diff = json['diff'];
    if (diff is! String) {
      return null;
    }
    return NodeGitDiff(diff: diff, truncated: json['truncated'] == true);
  }
}

/// One markdown document returned by `GET /ext/app/v1/git/docs`.
class NodeGitDoc {
  const NodeGitDoc({required this.path, required this.name, required this.dir});

  final String path;
  final String name;
  final String dir;

  static NodeGitDoc? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final path = json['path'];
    final name = json['name'];
    final dir = json['dir'];
    if (path is! String || path.isEmpty || name is! String || name.isEmpty) {
      return null;
    }
    return NodeGitDoc(path: path, name: name, dir: dir is String ? dir : '');
  }
}

/// Wire payload decoded from `GET /ext/app/v1/git/docs`.
class NodeGitDocs {
  const NodeGitDocs({this.docs = const [], this.partial = false});

  final List<NodeGitDoc> docs;
  final bool partial;

  static NodeGitDocs? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final rawDocs = json['docs'];
    return NodeGitDocs(
      docs: rawDocs is List
          ? List<NodeGitDoc>.unmodifiable(
              rawDocs.map(NodeGitDoc.fromJson).nonNulls,
            )
          : const [],
      partial: json['partial'] == true,
    );
  }
}
