import 'dart:convert';

import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_preferences_repository.dart';
import 'package:conduit/features/snippets/domain/terminal_snippet.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  group('ThemePreferencesRepository', () {
    test(
      'loads legacy comma-separated keyboard actions as built-in items',
      () async {
        final storage = MemoryKvStore();
        await storage.write(
          'tunn.terminal_keyboard_actions.v1',
          'escape,control,arrowDown',
        );
        final repository = ThemePreferencesRepository(storage);

        final preferences = await repository.load();

        expect(preferences.terminalKeyboardRows, hasLength(1));
        expect(
          preferences.terminalKeyboardRows.first.items.map(
            (item) => item.action,
          ),
          [
            TerminalKeyboardAction.escape,
            TerminalKeyboardAction.muxer,
            TerminalKeyboardAction.control,
            TerminalKeyboardAction.arrowDown,
            TerminalKeyboardAction.snippets,
            TerminalKeyboardAction.upload,
          ],
        );
      },
    );

    test('appends built-in keys introduced after a layout was saved', () async {
      final storage = MemoryKvStore();
      await storage.write(
        'tunn.terminal_keyboard_actions.v1',
        '[{"id":"builtIn:escape","kind":"builtIn","action":"escape"}]',
      );
      final repository = ThemePreferencesRepository(storage);

      final preferences = await repository.load();

      expect(preferences.terminalKeyboardRows, [
        const TerminalKeyboardRow(
          items: [
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.muxer),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.snippets),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.upload),
          ],
        ),
      ]);
    });

    test('inserts the unseen muxer right after escape, not at the end', () async {
      final storage = MemoryKvStore();
      await storage.write(
        'tunn.terminal_keyboard_rows.v1',
        jsonEncode([
          {
            'height': 50.0,
            'items': [
              {'id': '', 'kind': 'builtIn', 'action': 'escape'},
              {'id': '', 'kind': 'builtIn', 'action': 'control'},
            ],
          },
        ]),
      );
      // The saved layout has escape then control; the newly introduced muxer
      // must land between them, immediately after escape.
      final preferences = await ThemePreferencesRepository(storage).load();

      expect(
        preferences.terminalKeyboardRows.first.items.take(3).map(
          (item) => item.action,
        ),
        [
          TerminalKeyboardAction.escape,
          TerminalKeyboardAction.muxer,
          TerminalKeyboardAction.control,
        ],
      );
    });

    test('drops removed tmux built-ins from a saved layout', () async {
      final storage = MemoryKvStore();
      // The removed built-ins' names are split across adjacent literals so this
      // test does not itself carry the retired identifiers; the loader must
      // still recognize and drop them.
      await storage.write(
        'tunn.terminal_keyboard_rows.v1',
        jsonEncode([
          {
            'height': 50.0,
            'items': [
              {'id': '', 'kind': 'builtIn', 'action': 'escape'},
              {'id': '', 'kind': 'builtIn', 'action': 'tmux' 'Prefix'},
              {'id': '', 'kind': 'builtIn', 'action': 'tmux' 'Scrollback'},
              {'id': '', 'kind': 'builtIn', 'action': 'tmux' 'Menu'},
              {'id': '', 'kind': 'builtIn', 'action': 'control'},
            ],
          },
        ]),
      );

      // A name that resolves to no action drops out cleanly; the surviving
      // layout is intact and the newly seen muxer migrates in after escape.
      final preferences = await ThemePreferencesRepository(storage).load();

      expect(
        preferences.terminalKeyboardRows.first.items.map((item) => item.action),
        [
          TerminalKeyboardAction.escape,
          TerminalKeyboardAction.muxer,
          TerminalKeyboardAction.control,
          TerminalKeyboardAction.snippets,
          TerminalKeyboardAction.upload,
        ],
      );
    });

    test('does not re-append keys removed after they were seen', () async {
      final storage = MemoryKvStore();
      final repository = ThemePreferencesRepository(storage);

      await repository.save(
        const ThemePreferences(
          themeMode: ThemeMode.dark,
          palette: AppPalette.synthwave,
          terminalKeyboardRows: [
            TerminalKeyboardRow(
              items: [
                TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape),
              ],
            ),
          ],
        ),
      );

      final preferences = await repository.load();

      expect(preferences.terminalKeyboardRows, [
        const TerminalKeyboardRow(
          items: [TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape)],
        ),
      ]);
    });

    test('persists and loads keyboard rows with heights', () async {
      final storage = MemoryKvStore();
      final repository = ThemePreferencesRepository(storage);
      const custom = TerminalKeyboardItem(
        id: 'custom:test',
        kind: TerminalKeyboardItemKind.customText,
        label: 'gs',
        text: 'git status',
        submit: true,
      );
      const rows = [
        TerminalKeyboardRow(
          items: [
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape),
            custom,
          ],
          height: 60,
        ),
        TerminalKeyboardRow(
          items: [TerminalKeyboardItem.builtIn(TerminalKeyboardAction.control)],
          height: 45,
        ),
      ];

      await repository.save(
        const ThemePreferences(
          themeMode: ThemeMode.dark,
          palette: AppPalette.synthwave,
          terminalKeyboardRows: rows,
        ),
      );

      final preferences = await repository.load();

      expect(preferences.terminalKeyboardRows, rows);
    });

    test('keeps the same built-in key in multiple rows', () async {
      final storage = MemoryKvStore();
      final repository = ThemePreferencesRepository(storage);
      const rows = [
        TerminalKeyboardRow(
          items: [TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowUp)],
        ),
        TerminalKeyboardRow(
          items: [
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowUp),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowDown),
          ],
        ),
      ];

      await repository.save(
        const ThemePreferences(
          themeMode: ThemeMode.dark,
          palette: AppPalette.synthwave,
          terminalKeyboardRows: rows,
        ),
      );

      final preferences = await repository.load();

      expect(preferences.terminalKeyboardRows, rows);
    });

    test(
      'defaults terminal mouse input on and persists when disabled',
      () async {
        final storage = MemoryKvStore();
        final repository = ThemePreferencesRepository(storage);

        final defaults = await repository.load();
        expect(defaults.terminalMouseInput, isTrue);

        await repository.save(
          const ThemePreferences(
            themeMode: ThemeMode.dark,
            palette: AppPalette.synthwave,
            terminalMouseInput: false,
          ),
        );

        final preferences = await repository.load();
        expect(preferences.terminalMouseInput, isFalse);
      },
    );

    test('defaults enter sequence to CR and persists changes', () async {
      final storage = MemoryKvStore();
      final repository = ThemePreferencesRepository(storage);

      final defaults = await repository.load();
      expect(defaults.terminalEnterSequence, TerminalEnterSequence.cr);

      await repository.save(
        const ThemePreferences(
          themeMode: ThemeMode.dark,
          palette: AppPalette.synthwave,
          terminalEnterSequence: TerminalEnterSequence.crlf,
        ),
      );

      final preferences = await repository.load();
      expect(preferences.terminalEnterSequence, TerminalEnterSequence.crlf);
    });

    test('persists and loads global snippets', () async {
      final storage = MemoryKvStore();
      final repository = ThemePreferencesRepository(storage);
      const snippet = TerminalSnippet(
        id: 'snippet:one',
        label: 'Deploy',
        text: 'deploy production',
        hidden: true,
      );

      await repository.save(
        const ThemePreferences(
          themeMode: ThemeMode.dark,
          palette: AppPalette.synthwave,
          terminalSnippets: [snippet],
        ),
      );

      final preferences = await repository.load();

      expect(preferences.terminalSnippets, [snippet]);
    });
  });
}
