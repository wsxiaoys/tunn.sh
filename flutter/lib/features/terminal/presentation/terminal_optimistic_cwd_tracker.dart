import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';

/// Tracks live and optimistic working-directory metadata, bare-shell OSC 7/9/1337
/// CWD updates, per-tab known cwds, pre-switch/pre-optimistic rollback snapshots,
/// and remote git branch lookup backed by [TerminalFilesCache.loadGitStatus].
class TerminalOptimisticCwdTracker {
  TerminalOptimisticCwdTracker({
    required this._loadGitStatus,
    required this._onBranchChanged,
    required this._isConnected,
    required this._getAux,
    required this._getStatusEpoch,
    required this._isDisposed,
    required this._onCwdChanged,
  });

  final Future<CachedGitStatus> Function(String cwd, {bool force})
  _loadGitStatus;
  final VoidCallback _onBranchChanged;
  final bool Function() _isConnected;
  final SshSessionAux? Function() _getAux;
  final int Function() _getStatusEpoch;
  final bool Function() _isDisposed;
  final void Function(String cwd) _onCwdChanged;

  String? _cwd;
  String? _cwdPlaceholder;
  bool _hasBareShellCwd = false;
  final Map<String, String> _tabCwds = {};
  String? _gitBranch;
  int _branchEpoch = 0;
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

  String? get gitBranch => _gitBranch;

  static String? normalizeAbsolutePath(String? raw) {
    if (raw == null) {
      return null;
    }
    final normalized = normalizeFolderPath(raw);
    return normalized.isEmpty ? null : normalized;
  }

  void resetBranch() {
    _branchEpoch += 1;
    _branchResolvedForCwd = null;
    _gitBranch = null;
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
    final hadBranch = _gitBranch != null;
    final changed = _cwd != null || _cwdPlaceholder != placeholder || hadBranch;
    _cwd = null;
    _cwdPlaceholder = placeholder;
    resetBranch();
    return changed;
  }

  bool clearOptimisticDirectory() {
    final hadBranch = _gitBranch != null;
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
        if (_gitBranch != null) {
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

  /// Applies a bare-shell working directory reported by `ghostty_dart`
  /// (`terminal.onPwdChanged` / `terminal.onReset`). Returns whether visible
  /// directory or branch state changed.
  bool applyBareShellCwd(String? normalizedPath) {
    var changed = false;
    if (normalizedPath != null && normalizedPath.isNotEmpty) {
      _hasBareShellCwd = true;
      _preserveOptimisticCwdOnEmpty = false;
      if (_cwdPlaceholder != null) {
        _cwdPlaceholder = null;
        changed = true;
      }
      if (normalizedPath != _cwd) {
        _cwd = normalizedPath;
        resetBranch();
        changed = true;
      }
      if (_branchResolvedForCwd != normalizedPath) {
        resolveBranchFor(normalizedPath);
      }
      if (_lastNotifiedCwd != normalizedPath) {
        _lastNotifiedCwd = normalizedPath;
        _onCwdChanged(normalizedPath);
      }
      return changed;
    }
    if (_hasBareShellCwd) {
      _hasBareShellCwd = false;
      if (_cwd != null || _cwdPlaceholder != null || _gitBranch != null) {
        _cwd = null;
        _cwdPlaceholder = null;
        _lastNotifiedCwd = null;
        resetBranch();
        changed = true;
      }
    }
    return changed;
  }

  /// Applies a live [cwd] reported by `TermState`, normalizing native Windows
  /// drive paths (`C:\...`) to canonical SFTP `/C:/...` and returning whether
  /// any visible directory or branch state changed.
  ///
  /// When [hasMuxer] is false and [cwd] is empty, preserves any active
  /// bare-shell CWD reported by `terminal.onPwdChanged`.
  bool applyLiveCwd(String cwd, {bool hasMuxer = true}) {
    final trimmed = cwd.trim();
    final normalized = normalizeAbsolutePath(trimmed);
    final effective =
        normalized ??
        (isDisallowedWindowsUncOrDevicePath(trimmed) ? '' : trimmed);
    var changed = false;
    if (hasMuxer) {
      _hasBareShellCwd = false;
    }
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
    } else if (!_preserveOptimisticCwdOnEmpty &&
        (hasMuxer || !_hasBareShellCwd)) {
      if (_cwd != null || _cwdPlaceholder != null || _gitBranch != null) {
        _cwd = null;
        _cwdPlaceholder = null;
        resetBranch();
        changed = true;
      }
    }
    return changed;
  }

  void resolveBranchFor(String cwd, {bool force = false}) {
    final aux = _getAux();
    if (aux == null || !_isConnected() || _isDisposed()) {
      return;
    }
    _branchResolvedForCwd = cwd;
    final statusEpoch = _getStatusEpoch();
    final branchEpoch = ++_branchEpoch;
    unawaited(
      _resolveBranchAsync(
        cwd,
        force: force,
        statusEpoch: statusEpoch,
        branchEpoch: branchEpoch,
      ),
    );
  }

  Future<void> _resolveBranchAsync(
    String cwd, {
    required bool force,
    required int statusEpoch,
    required int branchEpoch,
  }) async {
    String? branch;
    try {
      final status = await _loadGitStatus(cwd, force: force);
      if (status.isRepo &&
          status.branch != null &&
          status.branch!.name.isNotEmpty) {
        branch = status.branch!.name;
      }
    } catch (_) {
      branch = null;
    }
    if (_isDisposed() ||
        branchEpoch != _branchEpoch ||
        !_isConnected() ||
        statusEpoch != _getStatusEpoch() ||
        cwd != _cwd) {
      return;
    }
    if (branch == _gitBranch) {
      return;
    }
    _gitBranch = branch;
    _onBranchChanged();
  }

  void onConnectionFailed() {
    if (!_isConnected()) {
      _preserveOptimisticCwdOnEmpty = false;
      _hasBareShellCwd = false;
      _cwd = null;
      _cwdPlaceholder = null;
      resetBranch();
    }
  }

  void clear() {
    _cwd = null;
    _cwdPlaceholder = null;
    _hasBareShellCwd = false;
    _tabCwds.clear();
    _lastNotifiedCwd = null;
    _preserveOptimisticCwdOnEmpty = false;
    resetBranch();
  }
}
