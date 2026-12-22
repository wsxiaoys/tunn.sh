import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';

/// Maximum number of recent folders kept per node.
const int maxTerminalRecentFoldersPerNode = 12;

/// Maximum number of nodes tracked in recent-folder persistence.
const int maxTerminalRecentFolderNodes = 32;

class ThemePreferences {
  const ThemePreferences({
    required this.themeMode,
    required this.palette,
    this.terminalFont = TerminalFontOption.ioskeleyNerdFont,
    this.terminalFontSize = terminalFontSizeDefault,
    this.terminalKeyboardRows = defaultTerminalKeyboardRows,
    this.terminalMouseInput = true,
    this.terminalAutoResize = false,
    this.terminalInputLineMode = false,
    this.terminalShowKeyboardBar = true,
    this.terminalShowKeyboardBarExplicit = true,
    this.terminalEnterSequence = TerminalEnterSequence.cr,
    this.terminalLastHarness = '',
    this.terminalRecentFolders = const {},
  });

  final ThemeMode themeMode;
  final AppPalette palette;
  final TerminalFontOption terminalFont;
  final double terminalFontSize;
  final List<TerminalKeyboardRow> terminalKeyboardRows;
  final bool terminalMouseInput;
  final bool terminalAutoResize;
  final bool terminalInputLineMode;
  final bool terminalShowKeyboardBar;

  /// Whether [terminalShowKeyboardBar] is a user-saved preference rather than
  /// a form-factor default. Defaults stay responsive to the current iPad/phone
  /// window until the user explicitly changes the keyboard-bar switch.
  final bool terminalShowKeyboardBarExplicit;
  final TerminalEnterSequence terminalEnterSequence;
  final String terminalLastHarness;
  final Map<String, List<String>> terminalRecentFolders;
}

class ThemePreferencesRepository {
  const ThemePreferencesRepository(this._storage);

  static const _themeModeKey = 'tunn.theme_mode.v1';
  static const _paletteKey = 'tunn.palette.v1';
  static const _terminalFontKey = 'tunn.terminal_font.v1';
  static const _terminalFontSizeKey = 'tunn.terminal_font_size.v1';
  static const _terminalKeyboardActionsKey =
      'tunn.terminal_keyboard_actions.v1';
  static const _terminalKeyboardRowsKey = 'tunn.terminal_keyboard_rows.v1';
  static const _terminalKeyboardSeenActionsKey =
      'tunn.terminal_keyboard_seen_actions.v1';
  static const _terminalMouseInputKey = 'tunn.terminal_mouse_input.v1';
  static const _terminalAutoResizeKey = 'tunn.terminal_auto_resize.v1';
  static const _terminalInputLineModeKey = 'tunn.terminal_input_line_mode.v1';
  static const _terminalShowKeyboardBarKey =
      'tunn.terminal_show_keyboard_bar.v2';
  static const _terminalShowKeyboardBarLegacyKey =
      'tunn.terminal_show_keyboard_bar.v1';
  static const _terminalEnterSequenceKey = 'tunn.terminal_enter_sequence.v1';
  static const _terminalLastHarnessKey = 'tunn.terminal_last_harness.v1';
  static const _terminalRecentFoldersKey = 'tunn.terminal_recent_folders.v1';

  final KvStore _storage;

  /// Loads persisted preferences. iPhones and other mobile platforms keep the
  /// on-screen keyboard bar on, while iPad tablets default it off (the iPad
  /// can use the header keyboard icon as a quick toggle). Explicitly saved
  /// values always win.
  Future<ThemePreferences> load({bool isTablet = false}) async {
    final rawMode = await _storage.read(_themeModeKey);
    final rawPalette = await _storage.read(_paletteKey);
    final rawTerminalFont = await _storage.read(_terminalFontKey);
    final rawTerminalFontSize = await _storage.read(_terminalFontSizeKey);
    final rawTerminalKeyboardActions = await _storage.read(
      _terminalKeyboardActionsKey,
    );
    final rawTerminalKeyboardRows = await _storage.read(
      _terminalKeyboardRowsKey,
    );
    final rawTerminalKeyboardSeenActions = await _storage.read(
      _terminalKeyboardSeenActionsKey,
    );
    final rawTerminalMouseInput = await _storage.read(_terminalMouseInputKey);
    final rawTerminalAutoResize = await _storage.read(_terminalAutoResizeKey);
    final rawTerminalInputLineMode = await _storage.read(
      _terminalInputLineModeKey,
    );
    final rawTerminalShowKeyboardBar = await _storage.read(
      _terminalShowKeyboardBarKey,
    );
    final legacyTerminalShowKeyboardBar = rawTerminalShowKeyboardBar == null
        ? await _storage.read(_terminalShowKeyboardBarLegacyKey)
        : null;
    final terminalShowKeyboardBarExplicit =
        rawTerminalShowKeyboardBar != null ||
        legacyTerminalShowKeyboardBar != null;
    final rawTerminalEnterSequence = await _storage.read(
      _terminalEnterSequenceKey,
    );
    final rawTerminalLastHarness = await _storage.read(_terminalLastHarnessKey);
    final rawTerminalRecentFolders = await _storage.read(
      _terminalRecentFoldersKey,
    );
    final terminalFontSize = double.tryParse(rawTerminalFontSize ?? '');
    final terminalKeyboardRows = _appendUnseenBuiltIns(
      _parseTerminalKeyboardRows(
        rawTerminalKeyboardRows,
        rawTerminalKeyboardActions,
      ),
      _parseSeenActionNames(rawTerminalKeyboardSeenActions),
    );

    return ThemePreferences(
      themeMode: ThemeMode.values.firstWhere(
        (mode) => mode.name == rawMode,
        orElse: () => ThemeMode.system,
      ),
      palette: AppPalette.values.firstWhere(
        (palette) => palette.name == rawPalette,
        orElse: () => AppPalette.tunn,
      ),
      terminalFont: TerminalFontOption.values.firstWhere(
        (font) => font.name == rawTerminalFont,
        orElse: () => TerminalFontOption.ioskeleyNerdFont,
      ),
      terminalFontSize: terminalFontSize == null
          ? terminalFontSizeDefault
          : clampTerminalFontSize(terminalFontSize),
      terminalKeyboardRows: terminalKeyboardRows,
      terminalMouseInput: rawTerminalMouseInput == null
          ? true
          : rawTerminalMouseInput == 'true',
      terminalAutoResize: rawTerminalAutoResize == 'true',
      terminalInputLineMode: rawTerminalInputLineMode == 'true',
      terminalShowKeyboardBar: rawTerminalShowKeyboardBar != null
          ? rawTerminalShowKeyboardBar == 'true'
          : legacyTerminalShowKeyboardBar == 'false'
          ? false
          : legacyTerminalShowKeyboardBar == 'true' && !isTablet
          ? true
          : !isTablet,
      terminalShowKeyboardBarExplicit: terminalShowKeyboardBarExplicit,
      terminalEnterSequence: TerminalEnterSequence.values.firstWhere(
        (sequence) => sequence.name == rawTerminalEnterSequence,
        orElse: () => TerminalEnterSequence.cr,
      ),
      terminalLastHarness: rawTerminalLastHarness?.trim() ?? '',
      terminalRecentFolders: _parseTerminalRecentFolders(
        rawTerminalRecentFolders,
      ),
    );
  }

  Future<void> save(ThemePreferences preferences) async {
    await _storage.write(_themeModeKey, preferences.themeMode.name);
    await _storage.write(_paletteKey, preferences.palette.name);
    await _storage.write(_terminalFontKey, preferences.terminalFont.name);
    await _storage.write(
      _terminalFontSizeKey,
      preferences.terminalFontSize.toStringAsFixed(1),
    );
    await _storage.write(
      _terminalKeyboardRowsKey,
      jsonEncode([
        for (final row in preferences.terminalKeyboardRows)
          {
            'height': row.height,
            'items': row.items.map(_keyboardItemToJson).toList(),
          },
      ]),
    );
    await _storage.write(
      _terminalKeyboardSeenActionsKey,
      TerminalKeyboardAction.values.map((action) => action.name).join(','),
    );
    await _storage.write(
      _terminalMouseInputKey,
      preferences.terminalMouseInput.toString(),
    );
    await _storage.write(
      _terminalAutoResizeKey,
      preferences.terminalAutoResize.toString(),
    );
    await _storage.write(
      _terminalInputLineModeKey,
      preferences.terminalInputLineMode.toString(),
    );
    if (preferences.terminalShowKeyboardBarExplicit) {
      await _storage.write(
        _terminalShowKeyboardBarKey,
        preferences.terminalShowKeyboardBar.toString(),
      );
      await _storage.delete(_terminalShowKeyboardBarLegacyKey);
    }
    await _storage.write(
      _terminalEnterSequenceKey,
      preferences.terminalEnterSequence.name,
    );
    if (preferences.terminalLastHarness.isEmpty) {
      await _storage.delete(_terminalLastHarnessKey);
    } else {
      await _storage.write(
        _terminalLastHarnessKey,
        preferences.terminalLastHarness,
      );
    }
    final recentFolders = _sanitizeTerminalRecentFolders(
      preferences.terminalRecentFolders,
    );
    if (recentFolders.isEmpty) {
      await _storage.delete(_terminalRecentFoldersKey);
    } else {
      await _storage.write(
        _terminalRecentFoldersKey,
        jsonEncode(recentFolders),
      );
    }
  }

  Map<String, List<String>> _parseTerminalRecentFolders(String? raw) {
    if (raw == null || raw.trim().isEmpty) {
      return const {};
    }
    try {
      final decoded = jsonDecode(raw);
      if (decoded is! Map) {
        return const {};
      }
      final parsed = <String, List<String>>{};
      for (final entry in decoded.entries) {
        final nodeId = entry.key;
        final value = entry.value;
        if (nodeId is! String || nodeId.trim().isEmpty || value is! List) {
          continue;
        }
        final folders = <String>[];
        for (final item in value) {
          if (item is String) {
            folders.add(item);
          }
        }
        parsed[nodeId.trim()] = folders;
      }
      return _sanitizeTerminalRecentFolders(parsed);
    } catch (_) {
      return const {};
    }
  }

  Map<String, List<String>> _sanitizeTerminalRecentFolders(
    Map<String, List<String>> input,
  ) {
    final result = <String, List<String>>{};
    for (final entry in input.entries) {
      if (result.length >= maxTerminalRecentFolderNodes) {
        break;
      }
      final nodeId = entry.key.trim();
      if (nodeId.isEmpty) {
        continue;
      }
      final seen = <String>{};
      final clean = <String>[];
      for (final rawPath in entry.value) {
        final normalized = normalizeFolderPath(rawPath);
        if (normalized.isEmpty ||
            isTransientFolderPath(normalized) ||
            !seen.add(normalized)) {
          continue;
        }
        clean.add(normalized);
        if (clean.length >= maxTerminalRecentFoldersPerNode) {
          break;
        }
      }
      if (clean.isNotEmpty) {
        result[nodeId] = List.unmodifiable(clean);
      }
    }
    return Map.unmodifiable(result);
  }

  List<TerminalKeyboardRow> _parseTerminalKeyboardRows(
    String? rawRows,
    String? rawLegacyItems,
  ) {
    if (rawRows == null || rawRows.trim().isEmpty) {
      return [
        TerminalKeyboardRow(items: _parseTerminalKeyboardItems(rawLegacyItems)),
      ];
    }
    try {
      final decoded = jsonDecode(rawRows);
      if (decoded is! List) {
        return defaultTerminalKeyboardRows;
      }
      final rows = <TerminalKeyboardRow>[];
      for (final rawRow in decoded) {
        if (rawRow is! Map) {
          continue;
        }
        final rawItems = rawRow['items'];
        if (rawItems is! List) {
          continue;
        }
        final rawHeight = rawRow['height'];
        final height = rawHeight is num
            ? clampTerminalKeyboardRowHeight(rawHeight.toDouble())
            : terminalKeyboardRowHeightDefault;
        // A single row saved as exactly the previous shipped default was never
        // customised: load the current (slimmer) default instead of carrying
        // the old strip forward minus the keys that no longer exist.
        if (decoded.length == 1 && _isPreviousDefault(rawItems)) {
          return [
            TerminalKeyboardRow(
              items: defaultTerminalKeyboardItems,
              height: height,
            ),
          ];
        }
        final seenBuiltIns = <TerminalKeyboardAction>{};
        final items = <TerminalKeyboardItem>[];
        for (final rawItem in rawItems) {
          if (rawItem is! Map) {
            continue;
          }
          final item = _keyboardItemFromJson(
            Map<String, Object?>.from(rawItem),
          );
          if (item == null) {
            continue;
          }
          final action = item.action;
          if (item.kind == TerminalKeyboardItemKind.builtIn &&
              action != null &&
              !seenBuiltIns.add(action)) {
            continue;
          }
          items.add(item);
        }
        if (items.isEmpty) {
          continue;
        }
        rows.add(TerminalKeyboardRow(items: items, height: height));
      }
      return rows.isEmpty ? defaultTerminalKeyboardRows : rows;
    } catch (_) {
      return defaultTerminalKeyboardRows;
    }
  }

  /// Whether [rawItems] is the previous shipped default layout, saved
  /// untouched: every entry a built-in, in exactly that order.
  bool _isPreviousDefault(List<Object?> rawItems) {
    if (rawItems.length != previousDefaultTerminalKeyboardActionNames.length) {
      return false;
    }
    for (var i = 0; i < rawItems.length; i++) {
      final raw = rawItems[i];
      if (raw is! Map ||
          raw['kind'] != TerminalKeyboardItemKind.builtIn.name ||
          raw['action'] != previousDefaultTerminalKeyboardActionNames[i]) {
        return false;
      }
    }
    return true;
  }

  List<TerminalKeyboardItem> _parseTerminalKeyboardItems(String? raw) {
    if (raw == null || raw.trim().isEmpty) {
      return defaultTerminalKeyboardItems;
    }

    final trimmed = raw.trim();
    if (trimmed.startsWith('[')) {
      try {
        final decoded = jsonDecode(trimmed);
        if (decoded is List) {
          final items = <TerminalKeyboardItem>[];
          final seenBuiltIns = <TerminalKeyboardAction>{};
          for (final rawItem in decoded) {
            if (rawItem is! Map) {
              continue;
            }
            final item = _keyboardItemFromJson(
              Map<String, Object?>.from(rawItem),
            );
            if (item == null) {
              continue;
            }
            final action = item.action;
            if (item.kind == TerminalKeyboardItemKind.builtIn &&
                action != null &&
                !seenBuiltIns.add(action)) {
              continue;
            }
            items.add(item);
          }
          if (items.isNotEmpty) {
            return items;
          }
        }
      } catch (_) {
        return defaultTerminalKeyboardItems;
      }
    }

    final actions = <TerminalKeyboardAction>[];
    for (final name in trimmed.split(',')) {
      TerminalKeyboardAction? action;
      for (final candidate in TerminalKeyboardAction.values) {
        if (candidate.name == name.trim()) {
          action = candidate;
          break;
        }
      }
      if (action != null && !actions.contains(action)) {
        actions.add(action);
      }
    }

    if (actions.isEmpty ||
        _sameActions(actions, legacyDefaultTerminalKeyboardActions)) {
      return defaultTerminalKeyboardItems;
    }
    return [for (final action in actions) TerminalKeyboardItem.builtIn(action)];
  }

  Set<String> _parseSeenActionNames(String? raw) {
    if (raw == null || raw.trim().isEmpty) {
      return preTrackingTerminalKeyboardActionNames;
    }
    return raw.split(',').map((name) => name.trim()).toSet();
  }

  List<TerminalKeyboardRow> _appendUnseenBuiltIns(
    List<TerminalKeyboardRow> rows,
    Set<String> seenActionNames,
  ) {
    final present = <TerminalKeyboardAction>{
      for (final row in rows)
        for (final item in row.items)
          if (item.action != null) item.action!,
    };
    final unseen = TerminalKeyboardAction.values
        .where(
          (action) =>
              !seenActionNames.contains(action.name) &&
              !present.contains(action),
        )
        .toList(growable: false);
    if (unseen.isEmpty || rows.isEmpty) {
      return rows;
    }
    final first = rows.first;
    return [
      first.copyWith(
        items: [
          ...first.items,
          for (final action in unseen) TerminalKeyboardItem.builtIn(action),
        ],
      ),
      ...rows.skip(1),
    ];
  }

  Map<String, Object?> _keyboardItemToJson(TerminalKeyboardItem item) {
    return {
      'id': item.id,
      'kind': item.kind.name,
      'label': item.label,
      'action': item.action?.name,
      'text': item.text,
      'controlKey': item.controlKey,
      'submit': item.submit,
    };
  }

  TerminalKeyboardItem? _keyboardItemFromJson(Map<String, Object?> json) {
    final kindName = json['kind'];
    final id = json['id'];
    if (kindName is! String || id is! String) {
      return null;
    }
    final kind = TerminalKeyboardItemKind.values
        .where((candidate) => candidate.name == kindName)
        .firstOrNull;
    if (kind == null) {
      return null;
    }
    switch (kind) {
      case TerminalKeyboardItemKind.builtIn:
        final actionName = json['action'];
        if (actionName is! String) {
          return null;
        }
        final action = TerminalKeyboardAction.values
            .where((candidate) => candidate.name == actionName)
            .firstOrNull;
        return action == null ? null : TerminalKeyboardItem.builtIn(action);
      case TerminalKeyboardItemKind.customText:
        final label = json['label'];
        final text = json['text'];
        if (id.trim().isEmpty ||
            label is! String ||
            text is! String ||
            label.trim().isEmpty) {
          return null;
        }
        return TerminalKeyboardItem(
          id: id,
          kind: kind,
          label: label,
          text: text,
          submit: json['submit'] == true,
        );
      case TerminalKeyboardItemKind.customControl:
        final label = json['label'];
        final controlKey = json['controlKey'];
        if (id.trim().isEmpty ||
            label is! String ||
            controlKey is! String ||
            label.trim().isEmpty ||
            !terminalKeyboardControlKeys.contains(controlKey)) {
          return null;
        }
        return TerminalKeyboardItem(
          id: id,
          kind: kind,
          label: label,
          controlKey: controlKey,
        );
    }
  }

  bool _sameActions(
    List<TerminalKeyboardAction> first,
    List<TerminalKeyboardAction> second,
  ) {
    if (first.length != second.length) {
      return false;
    }
    for (var index = 0; index < first.length; index += 1) {
      if (first[index] != second[index]) {
        return false;
      }
    }
    return true;
  }
}
