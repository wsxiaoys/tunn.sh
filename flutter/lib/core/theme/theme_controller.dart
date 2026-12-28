import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/presentation/shell_layout_class.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';

class ThemeController extends ChangeNotifier {
  ThemeController(this._repository, {Size? windowSize})
    : _isTablet = isTabletShellWindow(
        windowSize ?? Size.zero,
        defaultTargetPlatform,
      );

  final ThemePreferencesRepository _repository;
  bool _isTablet;
  bool _keyboardBarExplicit = false;

  ThemeMode _themeMode = ThemeMode.system;
  AppPalette _palette = AppPalette.tunn;
  TerminalFontOption _terminalFont = TerminalFontOption.ioskeleyNerdFont;
  double _terminalFontSize = terminalFontSizeDefault;
  List<TerminalKeyboardRow> _terminalKeyboardRows = defaultTerminalKeyboardRows;
  bool _terminalMouseInput = true;
  bool _terminalAutoResize = false;
  bool _terminalInputLineMode = false;
  bool _terminalShowKeyboardBar = false;
  TerminalEnterSequence _terminalEnterSequence = TerminalEnterSequence.cr;
  String _terminalLastHarness = '';
  Map<String, List<String>> _terminalRecentFolders = <String, List<String>>{};
  bool _disposed = false;

  final ValueNotifier<({AppPalette palette, ThemeMode themeMode})>
  _appThemeNotifier = ValueNotifier<({AppPalette palette, ThemeMode themeMode})>(
    (palette: AppPalette.tunn, themeMode: ThemeMode.system),
  );

  /// Notifies only when app-wide visual theme fields ([palette] or
  /// [themeMode]) change, ignoring terminal-only preference mutations.
  ValueListenable<({AppPalette palette, ThemeMode themeMode})>
  get appThemeListenable => _appThemeNotifier;

  void _syncAppThemeNotifier() {
    if (!_disposed) {
      _appThemeNotifier.value = (palette: _palette, themeMode: _themeMode);
    }
  }

  void _notify() {
    if (!_disposed) {
      notifyListeners();
    }
  }

  @override
  void dispose() {
    _disposed = true;
    _appThemeNotifier.dispose();
    super.dispose();
  }

  ThemeMode get themeMode => _themeMode;
  AppPalette get palette => _palette;
  TerminalFontOption get terminalFont => _terminalFont;
  double get terminalFontSize => _terminalFontSize;
  List<TerminalKeyboardRow> get terminalKeyboardRows =>
      List.unmodifiable(_terminalKeyboardRows);
  bool get terminalMouseInput => _terminalMouseInput;
  bool get terminalAutoResize => _terminalAutoResize;
  bool get terminalInputLineMode => _terminalInputLineMode;
  bool get terminalShowKeyboardBar => _terminalShowKeyboardBar;

  /// Whether the current window is an iPad tablet shell window.
  bool get isTabletShell => _isTablet;
  TerminalEnterSequence get terminalEnterSequence => _terminalEnterSequence;
  String get terminalLastHarness => _terminalLastHarness;

  /// Recently used folders for [nodeId] in MRU order.
  List<String> terminalRecentFoldersFor(String nodeId) {
    final key = nodeId.trim();
    if (key.isEmpty) {
      return const [];
    }
    final list = _terminalRecentFolders[key];
    return list == null ? const [] : List.unmodifiable(list);
  }

  Future<void> load() async {
    final preferences = await _repository.load();
    if (_disposed) {
      return;
    }
    _themeMode = preferences.themeMode;
    _palette = preferences.palette;
    _terminalFont = preferences.terminalFont;
    _terminalFontSize = preferences.terminalFontSize;
    _terminalKeyboardRows = List.of(preferences.terminalKeyboardRows);
    _terminalMouseInput = preferences.terminalMouseInput;
    _terminalAutoResize = preferences.terminalAutoResize;
    _terminalInputLineMode = preferences.terminalInputLineMode;
    _keyboardBarExplicit = preferences.terminalShowKeyboardBarExplicit;
    _terminalShowKeyboardBar = _keyboardBarExplicit
        ? preferences.terminalShowKeyboardBar
        : false;
    _terminalEnterSequence = preferences.terminalEnterSequence;
    _terminalLastHarness = preferences.terminalLastHarness;
    _terminalRecentFolders = {
      for (final entry in preferences.terminalRecentFolders.entries)
        entry.key: List<String>.of(entry.value),
    };
    _syncAppThemeNotifier();
    _notify();
  }

  Future<void> setThemeMode(ThemeMode mode) async {
    if (_disposed || _themeMode == mode) {
      return;
    }
    _themeMode = mode;
    _syncAppThemeNotifier();
    _notify();
    await _save();
  }

  Future<void> setPalette(AppPalette palette) async {
    if (_disposed || _palette == palette) {
      return;
    }
    _palette = palette;
    _syncAppThemeNotifier();
    _notify();
    await _save();
  }

  Future<void> setTerminalFont(TerminalFontOption font) async {
    if (_disposed || _terminalFont == font) {
      return;
    }
    _terminalFont = font;
    _notify();
    await _save();
  }

  Future<void> setTerminalFontSize(double size) async {
    if (_disposed) {
      return;
    }
    final normalized = normalizeTerminalFontSize(size);
    if (_terminalFontSize == normalized) {
      return;
    }
    _terminalFontSize = normalized;
    _notify();
    await _save();
  }

  Future<void> setTerminalKeyboardRows(List<TerminalKeyboardRow> rows) async {
    if (_disposed) {
      return;
    }
    final normalized = <TerminalKeyboardRow>[];
    for (final row in rows) {
      final seen = <TerminalKeyboardAction>{};
      final items = <TerminalKeyboardItem>[];
      for (final item in row.items) {
        final action = item.action;
        if (item.kind == TerminalKeyboardItemKind.builtIn && action != null) {
          if (seen.add(action)) {
            items.add(item);
          }
        } else {
          items.add(item);
        }
      }
      if (items.isEmpty) {
        continue;
      }
      normalized.add(
        TerminalKeyboardRow(
          items: items,
          height: clampTerminalKeyboardRowHeight(row.height),
        ),
      );
    }
    final next = normalized.isEmpty ? defaultTerminalKeyboardRows : normalized;
    if (_listEquals(_terminalKeyboardRows, next)) {
      return;
    }
    _terminalKeyboardRows = List.of(next);
    _notify();
    await _save();
  }

  Future<void> resetTerminalKeyboardRows() {
    return setTerminalKeyboardRows(defaultTerminalKeyboardRows);
  }

  Future<void> setTerminalMouseInput(bool enabled) async {
    if (_disposed || _terminalMouseInput == enabled) {
      return;
    }
    _terminalMouseInput = enabled;
    _notify();
    await _save();
  }

  Future<void> setTerminalAutoResize(bool enabled) async {
    if (_disposed || _terminalAutoResize == enabled) {
      return;
    }
    _terminalAutoResize = enabled;
    _notify();
    await _save();
  }

  Future<void> setTerminalInputLineMode(bool enabled) async {
    if (_disposed || _terminalInputLineMode == enabled) {
      return;
    }
    _terminalInputLineMode = enabled;
    _notify();
    await _save();
  }

  /// Re-evaluates the iPad form factor when the app window changes size
  /// (Split View, Stage Manager, rotation). The iPad keyboard-bar preference
  /// defaults off unless the user explicitly saved it; compact layouts ignore
  /// the preference and always keep the bar.
  void updateWindowSize(Size windowSize) {
    final nextIsTablet = isTabletShellWindow(windowSize, defaultTargetPlatform);
    if (nextIsTablet == _isTablet) {
      return;
    }
    _isTablet = nextIsTablet;
    if (_keyboardBarExplicit || !_terminalShowKeyboardBar) {
      return;
    }
    _terminalShowKeyboardBar = false;
    notifyListeners();
  }

  Future<void> setTerminalShowKeyboardBar(bool enabled) async {
    if (_terminalShowKeyboardBar == enabled) {
      return;
    }
    _keyboardBarExplicit = true;
    _terminalShowKeyboardBar = enabled;
    notifyListeners();
    await _save();
  }

  Future<void> setTerminalEnterSequence(TerminalEnterSequence sequence) async {
    if (_disposed || _terminalEnterSequence == sequence) {
      return;
    }
    _terminalEnterSequence = sequence;
    _notify();
    await _save();
  }

  Future<void> setTerminalLastHarness(String harness) async {
    if (_disposed) {
      return;
    }
    final normalized = harness.trim();
    if (normalized.isEmpty || _terminalLastHarness == normalized) {
      return;
    }
    _terminalLastHarness = normalized;
    _notify();
    await _save();
  }

  /// Records [path] at the head of [nodeId]'s recent folders, ignoring
  /// non-absolute or transient paths (`/tmp`, herdr worktrees, etc.).
  Future<void> recordTerminalRecentFolder(String nodeId, String path) async {
    if (_disposed) {
      return;
    }
    final key = nodeId.trim();
    final normalized = normalizeFolderPath(path);
    if (key.isEmpty ||
        normalized.isEmpty ||
        isTransientFolderPath(normalized)) {
      return;
    }
    final existing = _terminalRecentFolders[key] ?? const <String>[];
    if (existing.isNotEmpty && existing.first == normalized) {
      return;
    }
    final updated = <String>[
      normalized,
      for (final item in existing)
        if (item != normalized) item,
    ];
    if (updated.length > maxTerminalRecentFoldersPerNode) {
      updated.removeRange(maxTerminalRecentFoldersPerNode, updated.length);
    }
    // Move the updated node to the front so LRU eviction drops the oldest node.
    final next = <String, List<String>>{key: updated};
    for (final entry in _terminalRecentFolders.entries) {
      if (entry.key == key) {
        continue;
      }
      if (next.length >= maxTerminalRecentFolderNodes) {
        break;
      }
      next[entry.key] = entry.value;
    }
    _terminalRecentFolders = next;
    _notify();
    await _save();
  }

  Future<void> _save() {
    return _repository.save(
      ThemePreferences(
        themeMode: _themeMode,
        palette: _palette,
        terminalFont: _terminalFont,
        terminalFontSize: _terminalFontSize,
        terminalKeyboardRows: _terminalKeyboardRows,
        terminalMouseInput: _terminalMouseInput,
        terminalAutoResize: _terminalAutoResize,
        terminalInputLineMode: _terminalInputLineMode,
        terminalShowKeyboardBar: _terminalShowKeyboardBar,
        terminalShowKeyboardBarExplicit: _keyboardBarExplicit,
        terminalEnterSequence: _terminalEnterSequence,
        terminalLastHarness: _terminalLastHarness,
        terminalRecentFolders: _terminalRecentFolders,
      ),
    );
  }

  bool _listEquals<T>(List<T> a, List<T> b) {
    if (a.length != b.length) {
      return false;
    }
    for (var i = 0; i < a.length; i += 1) {
      if (a[i] != b[i]) {
        return false;
      }
    }
    return true;
  }
}
