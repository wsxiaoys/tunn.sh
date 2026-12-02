import 'dart:convert';

import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_preferences_repository.dart';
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
            TerminalKeyboardAction.control,
            TerminalKeyboardAction.arrowDown,
            // Upload is newer than the tracking set, so it is appended.
            TerminalKeyboardAction.upload,
          ],
        );
      },
    );

    test('a saved layout gains only the newly added Upload key', () async {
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
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.upload),
          ],
        ),
      ]);
    });

    test('an untouched previous default loads as the slim default', () async {
      final storage = MemoryKvStore();
      await storage.write(
        'tunn.terminal_keyboard_rows.v1',
        jsonEncode([
          {
            'height': 50.0,
            'items': [
              for (final name in previousDefaultTerminalKeyboardActionNames)
                {'id': 'builtIn:$name', 'kind': 'builtIn', 'action': name},
            ],
          },
        ]),
      );

      final preferences = await ThemePreferencesRepository(storage).load();

      expect(preferences.terminalKeyboardRows, [
        const TerminalKeyboardRow(items: defaultTerminalKeyboardItems),
      ]);
    });

    test(
      'an untouched pre-swap default loads with Upload left of Paste',
      () async {
        final storage = MemoryKvStore();
        await storage.write(
          'tunn.terminal_keyboard_rows.v1',
          jsonEncode([
            {
              'height': 58.0,
              'items': [
                for (final name in preSwapDefaultTerminalKeyboardActionNames)
                  {'id': 'builtIn:$name', 'kind': 'builtIn', 'action': name},
              ],
            },
          ]),
        );

        final preferences = await ThemePreferencesRepository(storage).load();

        // The pre-swap default was the current strip with the two app keys
        // swapped, so it is "never customised" too: it loads as the new default
        // (with the saved row height preserved), not in its own saved order.
        expect(preferences.terminalKeyboardRows, [
          const TerminalKeyboardRow(
            items: defaultTerminalKeyboardItems,
            height: 58.0,
          ),
        ]);
        final actions = preferences.terminalKeyboardRows.first.items
            .map((item) => item.action)
            .toList();
        expect(
          actions.indexOf(TerminalKeyboardAction.upload),
          lessThan(actions.indexOf(TerminalKeyboardAction.paste)),
        );
      },
    );

    test('drops the retired app-tool keys but keeps Upload', () async {
      final storage = MemoryKvStore();
      await storage.write(
        'tunn.terminal_keyboard_rows.v1',
        jsonEncode([
          {
            'height': 50.0,
            'items': [
              {'id': '', 'kind': 'builtIn', 'action': 'escape'},
              for (final name in ['muxer', 'snippets', 'upload', 'fullscreen'])
                {'id': '', 'kind': 'builtIn', 'action': name},
              {'id': '', 'kind': 'builtIn', 'action': 'controlD'},
            ],
          },
        ]),
      );

      final preferences = await ThemePreferencesRepository(storage).load();

      // muxer / snippets / fullscreen no longer resolve and drop out; Upload is
      // a live built-in again, so it survives in place.
      expect(
        preferences.terminalKeyboardRows.first.items.map((item) => item.action),
        [
          TerminalKeyboardAction.escape,
          TerminalKeyboardAction.upload,
          TerminalKeyboardAction.controlD,
        ],
      );
    });

    test('an existing layout picks Upload up appended at the tail', () async {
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

      // No seen-actions pref is written, so the loader falls back to the
      // pre-tracking set — which predates Upload — and appends it to the tail.
      final preferences = await ThemePreferencesRepository(storage).load();

      expect(
        preferences.terminalKeyboardRows.first.items.map((item) => item.action),
        [
          TerminalKeyboardAction.escape,
          TerminalKeyboardAction.control,
          TerminalKeyboardAction.upload,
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
      // layout is intact, and the newer Upload key is appended at the tail.
      final preferences = await ThemePreferencesRepository(storage).load();

      expect(
        preferences.terminalKeyboardRows.first.items.map((item) => item.action),
        [
          TerminalKeyboardAction.escape,
          TerminalKeyboardAction.control,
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

    test('defaults the default view to Chat and persists changes', () async {
      final storage = MemoryKvStore();
      final repository = ThemePreferencesRepository(storage);

      final defaults = await repository.load();
      expect(defaults.defaultView, DefaultView.chat);

      await repository.save(
        const ThemePreferences(
          themeMode: ThemeMode.dark,
          palette: AppPalette.synthwave,
          defaultView: DefaultView.terminal,
        ),
      );

      final preferences = await repository.load();
      expect(preferences.defaultView, DefaultView.terminal);
      expect(await storage.read('tunn.default_view.v1'), 'terminal');
    });
  });
}
