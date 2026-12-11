import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/remote_git_branch_resolver.dart';

class _FakeAux implements SshSessionAux {
  _FakeAux(this.onExec);

  final Future<ExecOutput> Function(String command) onExec;
  final List<String> commands = [];

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) {
    commands.add(command);
    return onExec(command);
  }

  @override
  Future<TermState?> fetchState({
    Duration timeout = const Duration(seconds: 4),
  }) async => null;

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    Duration timeout = const Duration(seconds: 5),
  }) async => null;

  @override
  Future<void> focus({Duration timeout = const Duration(seconds: 2)}) async {}

  @override
  Future<void> blur({Duration timeout = const Duration(seconds: 2)}) async {}

  @override
  Future<void> releaseSize() async {}

  @override
  void resetCtrlBackoff() {}

  @override
  Future<SftpSession> openSftp() => throw UnimplementedError();
}

void main() {
  test('resolves named branch and notifies once on change', () async {
    var notifications = 0;
    final resolver = RemoteGitBranchResolver(
      onBranchChanged: () => notifications += 1,
    );
    final aux = _FakeAux(
      (_) async => const ExecOutput(exitCode: 0, stdout: 'main\n', stderr: ''),
    );

    await resolver.resolve(aux, '/repo');
    expect(resolver.gitBranch, 'main');
    expect(notifications, 1);

    // Identical result does not notify again.
    await resolver.resolve(aux, '/repo');
    expect(resolver.gitBranch, 'main');
    expect(notifications, 1);

    resolver.dispose();
  });

  test('falls back to short commit SHA on detached HEAD', () async {
    var notifications = 0;
    final resolver = RemoteGitBranchResolver(
      onBranchChanged: () => notifications += 1,
    );
    final aux = _FakeAux((cmd) async {
      if (cmd.contains('--abbrev-ref')) {
        return const ExecOutput(exitCode: 0, stdout: 'HEAD\n', stderr: '');
      }
      return const ExecOutput(exitCode: 0, stdout: 'abc1234\n', stderr: '');
    });

    await resolver.resolve(aux, '/repo');
    expect(resolver.gitBranch, 'abc1234');
    expect(notifications, 1);
    expect(aux.commands.length, 2);

    resolver.dispose();
  });

  test('falls back to literal HEAD when detached short SHA fails', () async {
    final resolver = RemoteGitBranchResolver(onBranchChanged: () {});
    final aux = _FakeAux((cmd) async {
      if (cmd.contains('--abbrev-ref')) {
        return const ExecOutput(exitCode: 0, stdout: 'HEAD\n', stderr: '');
      }
      return const ExecOutput(exitCode: 128, stdout: '', stderr: 'fatal');
    });

    await resolver.resolve(aux, '/repo');
    expect(resolver.gitBranch, 'HEAD');
    resolver.dispose();
  });

  test('ignores stale in-flight resolution after reset or newer resolve', () async {
    var notifications = 0;
    final resolver = RemoteGitBranchResolver(
      onBranchChanged: () => notifications += 1,
    );
    final firstCompleter = Completer<ExecOutput>();
    var call = 0;
    final aux = _FakeAux((_) {
      call += 1;
      if (call == 1) {
        return firstCompleter.future;
      }
      return Future.value(
        const ExecOutput(exitCode: 0, stdout: 'feature\n', stderr: ''),
      );
    });

    final firstFuture = resolver.resolve(aux, '/repo-a');
    await resolver.resolve(aux, '/repo-b');
    expect(resolver.gitBranch, 'feature');
    expect(notifications, 1);

    // Late completion of first lookup must not overwrite 'feature'.
    firstCompleter.complete(
      const ExecOutput(exitCode: 0, stdout: 'stale\n', stderr: ''),
    );
    await firstFuture;
    expect(resolver.gitBranch, 'feature');
    expect(notifications, 1);

    // Reset clears branch and invalidates any subsequent late completion.
    resolver.reset();
    expect(resolver.gitBranch, isNull);
    resolver.dispose();
  });

  test('respects isCurrent predicate', () async {
    var current = true;
    final resolver = RemoteGitBranchResolver(onBranchChanged: () {});
    final completer = Completer<ExecOutput>();
    final aux = _FakeAux((_) => completer.future);

    final future = resolver.resolve(aux, '/repo', isCurrent: () => current);
    current = false;
    completer.complete(
      const ExecOutput(exitCode: 0, stdout: 'main\n', stderr: ''),
    );
    await future;

    expect(resolver.gitBranch, isNull);
    resolver.dispose();
  });
}
