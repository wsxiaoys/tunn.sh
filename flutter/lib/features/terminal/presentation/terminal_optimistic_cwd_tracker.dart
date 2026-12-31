import 'dart:async';

import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/remote_git_branch_resolver.dart';

/// Tracks live and optimistic working-directory metadata, per-tab known cwds,
/// pre-switch/pre-optimistic rollback snapshots, and remote git branch lookup.
class TerminalOptimisticCwdTracker {
  TerminalOptimisticCwdTracker({
    required this.branchResolver,
    required this._isConnected,
    required this._getAux,
    required this._getStatusEpoch,
    required this._isDisposed,
    required this._onCwdChanged,
  });

  final RemoteGitBranchResolver branchResolver;
  final bool Function() _isConnected;
  final SshSessionAux? Function() _getAux;
  final int Function() _getStatusEpoch;
  final bool Function() _isDisposed;
  final void Function(String cwd) _onCwdChanged;

  String? _cwd;
  String? _cwdPlaceholder;
  final Map<String, String> _tabCwds = {};
  String? _branchResolvedForCwd;
  String? _lastNotifiedCwd;
  String? _preOptimisticCwd;
  String? _preOptimisticCwdPlaceholder;
  bool _hasPreOptimisticCwd = false;
  bool _preserveOptimisticCwdOnEmpty = false;
  String? _preSwitchCwd;
  String? _preSwitchCwdPlaceholder;
  bool _hasPreSwitchCwd = false;

  String? get cwd => _cwd;

  String? get cwdPlaceholder => _cwdPlaceholder;

  String? get gitBranch => branchResolver.gitBranch;

  static String? normalizeAbsolutePath(String? raw) {
    if (raw == null) {
      return null;
    }
    final normalized = normalizeFolderPath(raw);
    return normalized.isEmpty ? null : normalized;
  }

  void resetBranch() {
    _branchResolvedForCwd = null;
    branchResolver.reset();
  }

  void capturePreSwitchCwd() {
    if (!_hasPreSwitchCwd) {
      _preSwitchCwd = _cwd;
      _preSwitchCwdPlaceholder = _cwdPlaceholder;
      _hasPreSwitchCwd = true;
    }
    _preserveOptimisticCwdOnEmpty = false;
  }

  void capturePreOptimisticCwd() {
    if (_hasPreOptimisticCwd) {
      return;
    }
    if (_hasPreSwitchCwd) {
      _preOptimisticCwd = _preSwitchCwd;
      _preOptimisticCwdPlaceholder = _preSwitchCwdPlaceholder;
    } else {
      _preOptimisticCwd = _cwd;
      _preOptimisticCwdPlaceholder = _cwdPlaceholder;
    }
    _hasPreOptimisticCwd = true;
  }

  void clearPreOptimisticCwd() {
    _hasPreOptimisticCwd = false;
    _preOptimisticCwd = null;
    _preOptimisticCwdPlaceholder = null;
  }

  void clearPreSwitchCwd() {
    _hasPreSwitchCwd = false;
    _preSwitchCwd = null;
    _preSwitchCwdPlaceholder = null;
  }

  void clearOptimisticSnapshots() {
    clearPreOptimisticCwd();
    clearPreSwitchCwd();
  }

  void clearPreserveOptimisticCwdOnEmpty() {
    _preserveOptimisticCwdOnEmpty = false;
  }

  bool _setOptimisticFullCwd(String fullPath) {
    var changed = false;
    if (_cwdPlaceholder != null) {
      _cwdPlaceholder = null;
      changed = true;
    }
    if (fullPath != _cwd) {
      _cwd = fullPath;
      resetBranch();
      changed = true;
    }
    if (_isConnected() &&
        _getAux() != null &&
        _branchResolvedForCwd != fullPath) {
      resolveBranchFor(fullPath);
    }
    return changed;
  }

  bool _setOptimisticPlaceholder(String placeholder) {
    final hadBranch = branchResolver.gitBranch != null;
    final changed = _cwd != null || _cwdPlaceholder != placeholder || hadBranch;
    _cwd = null;
    _cwdPlaceholder = placeholder;
    resetBranch();
    return changed;
  }

  bool clearOptimisticDirectory() {
    final hadBranch = branchResolver.gitBranch != null;
    final changed = _cwd != null || _cwdPlaceholder != null || hadBranch;
    _cwd = null;
    _cwdPlaceholder = null;
    resetBranch();
    return changed;
  }

  bool applyOptimisticDirectoryForTab(String tabId, TerminalTab? tab) {
    final fullPath =
        normalizeAbsolutePath(_tabCwds[tabId]) ??
        normalizeAbsolutePath(tab?.cwd) ??
        normalizeAbsolutePath(tab?.workspace);
    if (fullPath != null) {
      return _setOptimisticFullCwd(fullPath);
    }
    final label = tab?.cwdLabel.trim() ?? '';
    if (label.isNotEmpty) {
      return _setOptimisticPlaceholder(label);
    }
    final rawCwd = tab?.cwd.trim() ?? '';
    if (rawCwd.isNotEmpty) {
      final base = baseName(rawCwd);
      if (base.isNotEmpty) {
        return _setOptimisticPlaceholder(base);
      }
    }
    return clearOptimisticDirectory();
  }

  bool applyOptimisticNewTabCwd(String? cwd) {
    final normalizedCwd = normalizeAbsolutePath(cwd);
    _preserveOptimisticCwdOnEmpty = true;
    return normalizedCwd != null
        ? _setOptimisticFullCwd(normalizedCwd)
        : _setOptimisticPlaceholder('~');
  }

  /// Restores the pre-switch directory snapshot when a tab switch is cancelled.
  /// Returns whether any visible directory or branch state changed.
  bool rollbackSwitchCwd() {
    var dirChanged = false;
    _preserveOptimisticCwdOnEmpty = false;
    if (_hasPreSwitchCwd) {
      final previousCwd = _cwd;
      final previousPlaceholder = _cwdPlaceholder;
      _cwd = _preSwitchCwd;
      _cwdPlaceholder = _preSwitchCwdPlaceholder;
      if (_cwd != previousCwd || _cwdPlaceholder != previousPlaceholder) {
        dirChanged = true;
      }
      if (_cwd != previousCwd) {
        if (branchResolver.gitBranch != null) {
          dirChanged = true;
        }
        resetBranch();
        if (_cwd != null && _cwd!.isNotEmpty) {
          resolveBranchFor(_cwd!);
        }
      } else if (_cwd != null &&
          _cwd!.isNotEmpty &&
          _branchResolvedForCwd != _cwd) {
        resolveBranchFor(_cwd!);
      }
    }
    return dirChanged;
  }

  /// Restores the pre-optimistic directory snapshot when the last in-flight tab
  /// action fails.
  void rollbackOptimisticCwd() {
    if (_hasPreOptimisticCwd) {
      final previousCwd = _cwd;
      _cwd = _preOptimisticCwd;
      _cwdPlaceholder = _preOptimisticCwdPlaceholder;
      clearPreOptimisticCwd();
      _preserveOptimisticCwdOnEmpty = false;
      if (_cwd != previousCwd) {
        resetBranch();
        if (_cwd != null && _cwd!.isNotEmpty) {
          resolveBranchFor(_cwd!);
        }
      } else if (_cwd != null &&
          _cwd!.isNotEmpty &&
          _branchResolvedForCwd != _cwd) {
        resolveBranchFor(_cwd!);
      }
    }
    clearPreSwitchCwd();
  }

  void pruneTabCwds(Iterable<String> liveIds) {
    final liveSet = liveIds.toSet();
    _tabCwds.removeWhere((id, _) => !liveSet.contains(id));
  }

  void recordLiveTabCwd(String tabId, String cwd) {
    final normalized = normalizeAbsolutePath(cwd);
    if (normalized != null) {
      _tabCwds[tabId] = normalized;
    } else {
      final trimmed = cwd.trim();
      if (trimmed.isNotEmpty && !isDisallowedWindowsUncOrDevicePath(trimmed)) {
        _tabCwds[tabId] = trimmed;
      }
    }
  }

  /// Applies a live [cwd] reported by `TermState`, normalizing native Windows
  /// drive paths (`C:\...`) to canonical SFTP `/C:/...` and returning whether
  /// any visible directory or branch state changed.
  bool applyLiveCwd(String cwd) {
    final trimmed = cwd.trim();
    final normalized = normalizeAbsolutePath(trimmed);
    final effective =
        normalized ??
        (isDisallowedWindowsUncOrDevicePath(trimmed) ? '' : trimmed);
    var changed = false;
    if (effective.isNotEmpty) {
      _preserveOptimisticCwdOnEmpty = false;
      if (_cwdPlaceholder != null) {
        _cwdPlaceholder = null;
        changed = true;
      }
      if (effective != _cwd) {
        _cwd = effective;
        resetBranch();
        changed = true;
      }
      if (_branchResolvedForCwd != effective) {
        resolveBranchFor(effective);
      }
      if (_lastNotifiedCwd != effective) {
        _lastNotifiedCwd = effective;
        _onCwdChanged(effective);
      }
    } else if (!_preserveOptimisticCwdOnEmpty) {
      if (_cwd != null ||
          _cwdPlaceholder != null ||
          branchResolver.gitBranch != null) {
        _cwd = null;
        _cwdPlaceholder = null;
        resetBranch();
        changed = true;
      }
    }
    return changed;
  }

  void resolveBranchFor(String cwd) {
    final aux = _getAux();
    if (aux == null || !_isConnected()) {
      return;
    }
    _branchResolvedForCwd = cwd;
    final epoch = _getStatusEpoch();
    unawaited(
      branchResolver.resolve(
        aux,
        cwd,
        isCurrent: () =>
            !_isDisposed() &&
            _isConnected() &&
            epoch == _getStatusEpoch() &&
            cwd == _cwd,
      ),
    );
  }

  void onConnectionFailed() {
    if (!_isConnected()) {
      _preserveOptimisticCwdOnEmpty = false;
      _cwd = null;
      _cwdPlaceholder = null;
      resetBranch();
    }
  }

  void clear() {
    _cwd = null;
    _cwdPlaceholder = null;
    _tabCwds.clear();
    _lastNotifiedCwd = null;
    _preserveOptimisticCwdOnEmpty = false;
    resetBranch();
  }
}
