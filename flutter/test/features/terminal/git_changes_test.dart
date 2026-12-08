import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';

void main() {
  group('statusCmd', () {
    test('reads the root and the status in one exec', () {
      final cmd = statusCmd('/repo');
      expect(cmd, startsWith('r=\$('));
      expect(cmd, contains(gitCmd('/repo', 'rev-parse --show-toplevel')));
      expect(cmd, contains(gitCmd('/repo', 'status --porcelain=v1 -z -b')));
      expect(cmd, contains("printf '%s\\0' \"\$r\""));
    });
  });

  group('parseStatus', () {
    test('splits the repo root from the porcelain status', () {
      final parsed = parseStatus('/repo\u0000## main\u0000 M a.txt\u0000');
      expect(parsed, isNotNull);
      expect(parsed!.repo, '/repo');
      expect(parsed.status, '## main\u0000 M a.txt\u0000');
    });

    test('returns null without the NUL separator', () {
      expect(parseStatus('fatal: not a git repository'), isNull);
    });
  });

  group('parseBranch', () {
    test('a plain branch has no upstream', () {
      final branch = parseBranch('## main\u0000');
      expect(branch, isNotNull);
      expect(branch!.name, 'main');
      expect(branch.upstream, isNull);
      expect(branch.ahead, 0);
      expect(branch.behind, 0);
      expect(branch.detached, isFalse);
      expect(branch.unborn, isFalse);
    });

    test('parses upstream, ahead and behind', () {
      final branch = parseBranch('## main...origin/main [ahead 2, behind 1]\u0000');
      expect(branch!.name, 'main');
      expect(branch.upstream, 'origin/main');
      expect(branch.ahead, 2);
      expect(branch.behind, 1);
    });

    test('parses ahead without behind', () {
      final branch = parseBranch('## feat...origin/feat [ahead 3]\u0000');
      expect(branch!.upstream, 'origin/feat');
      expect(branch.ahead, 3);
      expect(branch.behind, 0);
    });

    test('detects a detached HEAD', () {
      final branch = parseBranch('## HEAD (no branch)\u0000');
      expect(branch!.name, 'HEAD');
      expect(branch.detached, isTrue);
    });

    test('detects an unborn branch', () {
      final branch = parseBranch('## No commits yet on main\u0000');
      expect(branch!.name, 'main');
      expect(branch.unborn, isTrue);
    });

    test('returns null without a header', () {
      expect(parseBranch(' M a.txt\u0000'), isNull);
    });
  });

  group('parseChanges', () {
    test('reads a modified work-tree file', () {
      final changes = parseChanges(' M a.txt\u0000');
      expect(changes, hasLength(1));
      expect(changes.single.x, ' ');
      expect(changes.single.y, 'M');
      expect(changes.single.path, 'a.txt');
      expect(changes.single.from, isNull);
    });

    test('reads a staged and unstaged file', () {
      final changes = parseChanges('MM b.txt\u0000');
      expect(changes.single.x, 'M');
      expect(changes.single.y, 'M');
      expect(changes.single.path, 'b.txt');
    });

    test('reads an added file', () {
      final changes = parseChanges('A  c.txt\u0000');
      expect(changes.single.x, 'A');
      expect(changes.single.y, ' ');
      expect(changes.single.path, 'c.txt');
    });

    test('reads a rename NUL pair', () {
      final changes = parseChanges('R  new.txt\u0000old.txt\u0000');
      expect(changes, hasLength(1));
      expect(changes.single.x, 'R');
      expect(changes.single.path, 'new.txt');
      expect(changes.single.from, 'old.txt');
    });

    test('reads a copy NUL pair', () {
      final changes = parseChanges('C  copy.txt\u0000src.txt\u0000');
      expect(changes.single.x, 'C');
      expect(changes.single.path, 'copy.txt');
      expect(changes.single.from, 'src.txt');
    });

    test('reads an untracked file and skips the branch header', () {
      final changes = parseChanges('## main\u0000?? u.txt\u0000');
      expect(changes, hasLength(1));
      expect(changes.single.x, '?');
      expect(changes.single.y, '?');
      expect(changes.single.path, 'u.txt');
    });

    test('caps a huge repository at maxChanges', () {
      final buffer = StringBuffer();
      for (var i = 0; i < maxChanges + 500; i++) {
        buffer.write(' M f$i.txt\u0000');
      }
      expect(parseChanges(buffer.toString()), hasLength(maxChanges));
    });
  });

  group('changeMark', () {
    GitChange change(String x, String y) => GitChange(x: x, y: y, path: 'p');

    test('maps each status letter', () {
      expect(changeMark(change('?', '?')), '?');
      expect(changeMark(change('U', 'U')), 'U');
      expect(changeMark(change('D', ' ')), 'D');
      expect(changeMark(change('R', ' ')), 'R');
      expect(changeMark(change('C', ' ')), 'C');
      expect(changeMark(change('A', ' ')), 'A');
      expect(changeMark(change('T', ' ')), 'T');
      expect(changeMark(change('M', 'M')), 'M');
      expect(changeMark(change(' ', 'M')), 'M');
    });
  });

  group('groupChanges', () {
    test('splits staged, work-tree and untracked', () {
      final groups = groupChanges([
        const GitChange(x: 'A', y: ' ', path: 'added.txt'),
        const GitChange(x: ' ', y: 'M', path: 'modified.txt'),
        const GitChange(x: '?', y: '?', path: 'untracked.txt'),
      ]);
      expect(groups.staged.map((c) => c.path), ['added.txt']);
      expect(groups.changes.map((c) => c.path), ['modified.txt']);
      expect(groups.untracked.map((c) => c.path), ['untracked.txt']);
    });

    test('a file with both index and work-tree changes is in both', () {
      final groups = groupChanges([
        const GitChange(x: 'M', y: 'M', path: 'both.txt'),
      ]);
      expect(groups.staged.map((c) => c.path), ['both.txt']);
      expect(groups.changes.map((c) => c.path), ['both.txt']);
      expect(groups.untracked, isEmpty);
    });
  });

  group('diffCmd', () {
    test('staged diff reads the index against HEAD', () {
      const change = GitChange(x: 'M', y: ' ', path: 'a b.txt');
      expect(
        diffCmd('/repo', change, staged: true),
        gitCmd('/repo', "diff --cached --no-color -- 'a b.txt'"),
      );
    });

    test('unstaged diff reads the work tree against the index', () {
      const change = GitChange(x: ' ', y: 'M', path: 'a.txt');
      expect(
        diffCmd('/repo', change, staged: false),
        gitCmd('/repo', 'diff --no-color -- a.txt'),
      );
    });
  });
}
