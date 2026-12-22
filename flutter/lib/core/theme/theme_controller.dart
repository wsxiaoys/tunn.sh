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
      ) {
    _terminalShowKeyboardBar = !_isTablet;
  }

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
  bool _terminalShowKeyboardBar = true;
  TerminalEnterSequence _terminalEnterSequence = TerminalEnterSequence.cr;
  String _terminalLastHarness = '';
  Map<String, List<String>> _terminalRecentFolders = <String, List<String>>{};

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
    final preferences = await _repository.load(isTablet: _isTablet);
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
        : !_isTablet;
    _terminalEnterSequence = preferences.terminalEnterSequence;
    _terminalLastHarness = preferences.terminalLastHarness;
    _terminalRecentFolders = {
      for (final entry in preferences.terminalRecentFolders.entries)
        entry.key: List<String>.of(entry.value),
    };
    notifyListeners();
  }

  Future<void> setThemeMode(ThemeMode mode) async {
    if (_themeMode == mode) {
      return;
    }
    _themeMode = mode;
    notifyListeners();
    await _save();
  }

  Future<void> setPalette(AppPalette palette) async {
    if (_palette == palette) {
      return;
    }
    _palette = palette;
    notifyListeners();
    await _save();
  }

  Future<void> setTerminalFont(TerminalFontOption font) async {
    if (_terminalFont == font) {
      return;
    }
    _terminalFont = font;
    notifyListeners();
    await _save();
  }

  Future<void> setTerminalFontSize(double size) async {
    final normalized = normalizeTerminalFontSize(size);
    if (_terminalFontSize == normalized) {
      return;
    }
    _terminalFontSize = normalized;
    notifyListeners();
    await _save();
  }

  Future<void> setTerminalKeyboardRows(List<TerminalKeyboardRow> rows) async {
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
    notifyListeners();
    await _save();
  }

  Future<void> resetTerminalKeyboardRows() {
    return setTerminalKeyboardRows(defaultTerminalKeyboardRows);
  }

  Future<void> setTerminalMouseInput(bool enabled) async {
    if (_terminalMouseInput == enabled) {
      return;
    }
    _terminalMouseInput = enabled;
    notifyListeners();
    await _save();
  }

  Future<void> setTerminalAutoResize(bool enabled) async {
    if (_terminalAutoResize == enabled) {
      return;
    }
    _terminalAutoResize = enabled;
    notifyListeners();
    await _save();
  }

  Future<void> setTerminalInputLineMode(bool enabled) async {
    if (_terminalInputLineMode == enabled) {
      return;
    }
    _terminalInputLineMode = enabled;
    notifyListeners();
    await _save();
  }

  /// Re-evaluates the iPad form factor when the app window changes size
  /// (Split View, Stage Manager, rotation). Until the user explicitly saves the
  /// keyboard-bar switch, its default follows the current form factor.
  void updateWindowSize(Size windowSize) {
    final nextIsTablet = isTabletShellWindow(windowSize, defaultTargetPlatform);
    if (nextIsTablet == _isTablet) {
      return;
    }
    _isTablet = nextIsTablet;
    if (_keyboardBarExplicit) {
      return;
    }
    final next = !_isTablet;
    if (_terminalShowKeyboardBar == next) {
      return;
    }
    _terminalShowKeyboardBar = next;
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
    if (_terminalEnterSequence == sequence) {
      return;
    }
    _terminalEnterSequence = sequence;
    notifyListeners();
    await _save();
  }

  Future<void> setTerminalLastHarness(String harness) async {
    final normalized = harness.trim();
    if (normalized.isEmpty || _terminalLastHarness == normalized) {
      return;
    }
    _terminalLastHarness = normalized;
    notifyListeners();
    await _save();
  }

  /// Records [path] at the head of [nodeId]'s recent folders, ignoring
  /// non-absolute or transient paths (`/tmp`, herdr worktrees, etc.).
  Future<void> recordTerminalRecentFolder(String nodeId, String path) async {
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
    notifyListeners();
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
