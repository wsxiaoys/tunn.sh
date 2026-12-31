import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';

/// Resolves the remote git branch for a shell's working directory over
/// [SshSessionAux], guarding against stale in-flight lookups across directory
/// changes and disconnects.
class RemoteGitBranchResolver {
  RemoteGitBranchResolver({
    required this._onBranchChanged,
    this.nodePlatform = '',
  });

  final VoidCallback _onBranchChanged;

  /// The node's platform in `os/arch` form (e.g. `windows/amd64`).
  final String nodePlatform;

  bool get _isWindows => isWindowsPlatform(nodePlatform);

  String? _gitBranch;
  int _epoch = 0;
  bool _disposed = false;

  /// The last resolved git branch (or short commit SHA for detached HEAD),
  /// or null outside a repository / before resolution completes.
  String? get gitBranch => _gitBranch;

  /// Clears the resolved branch and invalidates any in-flight lookups.
  void reset() {
    _epoch += 1;
    _gitBranch = null;
  }

  /// Resolves the git branch at [cwd] using [aux].
  ///
  /// When [isCurrent] is provided, the result is only applied if [isCurrent]
  /// still returns true once the remote commands finish.
  Future<void> resolve(
    SshSessionAux aux,
    String cwd, {
    bool Function()? isCurrent,
  }) async {
    if (_disposed) {
      return;
    }
    final epoch = ++_epoch;
    String? branch;
    try {
      final result = await aux.exec(
        gitCmd(cwd, 'rev-parse --abbrev-ref HEAD', isWindows: _isWindows),
      );
      if (_disposed || epoch != _epoch) {
        return;
      }
      if (result.exitCode == 0) {
        final name = result.stdout.trim();
        if (name.isNotEmpty) {
          final head = name.split('\n').first.trim();
          branch = head == 'HEAD' ? await _detachedHead(aux, cwd) : head;
        }
      }
    } catch (_) {
      // git missing or the folder is not a repository: no branch.
      branch = null;
    }
    if (_disposed || epoch != _epoch || (isCurrent != null && !isCurrent())) {
      return;
    }
    if (branch == _gitBranch) {
      return;
    }
    _gitBranch = branch;
    _onBranchChanged();
  }

  /// A detached HEAD's short commit id, or the literal `HEAD` when git cannot
  /// resolve one.
  Future<String?> _detachedHead(SshSessionAux aux, String cwd) async {
    try {
      final result = await aux.exec(
        gitCmd(cwd, 'rev-parse --short HEAD', isWindows: _isWindows),
      );
      if (result.exitCode == 0) {
        final sha = result.stdout.trim();
        if (sha.isNotEmpty) {
          return sha.split('\n').first.trim();
        }
      }
    } catch (_) {
      // Fall through to the literal label.
    }
    return 'HEAD';
  }

  void dispose() {
    _disposed = true;
    _epoch += 1;
    _gitBranch = null;
  }
}
