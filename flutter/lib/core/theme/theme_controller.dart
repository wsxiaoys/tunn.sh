import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_preferences_repository.dart';
import 'package:flutter/material.dart';

class ThemeController extends ChangeNotifier {
  ThemeController(this._repository);

  final ThemePreferencesRepository _repository;

  ThemeMode _themeMode = ThemeMode.system;
  AppPalette _palette = AppPalette.tunn;
  TerminalFontOption _terminalFont = TerminalFontOption.atkynsonNerdFont;
  double _terminalFontSize = terminalFontSizeDefault;
  List<TerminalKeyboardRow> _terminalKeyboardRows = defaultTerminalKeyboardRows;
  bool _terminalMouseInput = true;
  TerminalEnterSequence _terminalEnterSequence = TerminalEnterSequence.cr;
  DefaultView _defaultView = DefaultView.chat;

  ThemeMode get themeMode => _themeMode;
  AppPalette get palette => _palette;
  TerminalFontOption get terminalFont => _terminalFont;
  double get terminalFontSize => _terminalFontSize;
  List<TerminalKeyboardRow> get terminalKeyboardRows =>
      List.unmodifiable(_terminalKeyboardRows);
  bool get terminalMouseInput => _terminalMouseInput;
  TerminalEnterSequence get terminalEnterSequence => _terminalEnterSequence;

  /// Which view a terminal opens in: the Chat view when the focused tab runs a
  /// coding agent, or the terminal. Read by the terminal as it opens.
  DefaultView get defaultView => _defaultView;

  Future<void> load() async {
    final preferences = await _repository.load();
    _themeMode = preferences.themeMode;
    _palette = preferences.palette;
    _terminalFont = preferences.terminalFont;
    _terminalFontSize = preferences.terminalFontSize;
    _terminalKeyboardRows = List.of(preferences.terminalKeyboardRows);
    _terminalMouseInput = preferences.terminalMouseInput;
    _terminalEnterSequence = preferences.terminalEnterSequence;
    _defaultView = preferences.defaultView;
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

  Future<void> setTerminalEnterSequence(TerminalEnterSequence sequence) async {
    if (_terminalEnterSequence == sequence) {
      return;
    }
    _terminalEnterSequence = sequence;
    notifyListeners();
    await _save();
  }

  Future<void> setDefaultView(DefaultView view) async {
    if (_defaultView == view) {
      return;
    }
    _defaultView = view;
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
        terminalEnterSequence: _terminalEnterSequence,
        defaultView: _defaultView,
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
