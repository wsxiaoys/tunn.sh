import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';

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
            // Upload and Enter are newer than the tracking set, so they are appended.
            TerminalKeyboardAction.upload,
            TerminalKeyboardAction.enter,
          ],
        );
      },
    );

    test(
      'a saved layout gains only the newly added Upload and Enter keys',
      () async {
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
              TerminalKeyboardItem.builtIn(TerminalKeyboardAction.enter),
            ],
          ),
        ]);
      },
    );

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
      // a live built-in again, so it survives in place, and Enter is appended.
      expect(
        preferences.terminalKeyboardRows.first.items.map((item) => item.action),
        [
          TerminalKeyboardAction.escape,
          TerminalKeyboardAction.upload,
          TerminalKeyboardAction.controlD,
          TerminalKeyboardAction.enter,
        ],
      );
    });

    test(
      'an existing layout picks Upload and Enter up appended at the tail',
      () async {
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
        // pre-tracking set — which predates Upload and Enter — and appends them.
        final preferences = await ThemePreferencesRepository(storage).load();

        expect(
          preferences.terminalKeyboardRows.first.items.map(
            (item) => item.action,
          ),
          [
            TerminalKeyboardAction.escape,
            TerminalKeyboardAction.control,
            TerminalKeyboardAction.upload,
            TerminalKeyboardAction.enter,
          ],
        );
      },
    );

    test('drops unknown built-ins from a saved layout', () async {
      final storage = MemoryKvStore();
      await storage.write(
        'tunn.terminal_keyboard_rows.v1',
        jsonEncode([
          {
            'height': 50.0,
            'items': [
              {'id': '', 'kind': 'builtIn', 'action': 'escape'},
              {'id': '', 'kind': 'builtIn', 'action': 'legacyPrefix'},
              {'id': '', 'kind': 'builtIn', 'action': 'legacyScrollback'},
              {'id': '', 'kind': 'builtIn', 'action': 'legacyMenu'},
              {'id': '', 'kind': 'builtIn', 'action': 'control'},
            ],
          },
        ]),
      );

      // A name that resolves to no action drops out cleanly; the surviving
      // layout is intact, and the newer Upload and Enter keys are appended.
      final preferences = await ThemePreferencesRepository(storage).load();

      expect(
        preferences.terminalKeyboardRows.first.items.map((item) => item.action),
        [
          TerminalKeyboardAction.escape,
          TerminalKeyboardAction.control,
          TerminalKeyboardAction.upload,
          TerminalKeyboardAction.enter,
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
      'maps legacy keyboard-bar v1 values to v2 semantics and migrates on save',
      () async {
        Future<ThemePreferences> load(
          String? key,
          String? value, {
          required bool isTablet,
        }) async {
          final storage = MemoryKvStore();
          if (key != null && value != null) {
            await storage.write(key, value);
          }
          return ThemePreferencesRepository(storage).load(isTablet: isTablet);
        }

        final phoneDefault = await load(null, null, isTablet: false);
        expect(phoneDefault.terminalShowKeyboardBar, isTrue);
        expect(phoneDefault.terminalShowKeyboardBarExplicit, isFalse);

        final tabletDefault = await load(null, null, isTablet: true);
        expect(tabletDefault.terminalShowKeyboardBar, isFalse);
        expect(tabletDefault.terminalShowKeyboardBarExplicit, isFalse);

        const legacyKey = 'tunn.terminal_show_keyboard_bar.v1';
        const v2Key = 'tunn.terminal_show_keyboard_bar.v2';

        final legacyOffPhone = await load(legacyKey, 'false', isTablet: false);
        expect(legacyOffPhone.terminalShowKeyboardBar, isFalse);
        expect(legacyOffPhone.terminalShowKeyboardBarExplicit, isTrue);

        final legacyOffTablet = await load(legacyKey, 'false', isTablet: true);
        expect(legacyOffTablet.terminalShowKeyboardBar, isFalse);
        expect(legacyOffTablet.terminalShowKeyboardBarExplicit, isTrue);

        final legacyOnPhone = await load(legacyKey, 'true', isTablet: false);
        expect(legacyOnPhone.terminalShowKeyboardBar, isTrue);
        expect(legacyOnPhone.terminalShowKeyboardBarExplicit, isTrue);

        // Legacy v1=true was auto-saved on iPad: map it to the new OFF default
        // instead of forcing the keyboard bar on.
        final legacyOnTablet = await load(legacyKey, 'true', isTablet: true);
        expect(legacyOnTablet.terminalShowKeyboardBar, isFalse);
        expect(legacyOnTablet.terminalShowKeyboardBarExplicit, isTrue);

        // A v2 value wins over a legacy v1 value.
        final storage = MemoryKvStore();
        await storage.write(legacyKey, 'true');
        await storage.write(v2Key, 'false');
        final repository = ThemePreferencesRepository(storage);
        final migrated = await repository.load();
        expect(migrated.terminalShowKeyboardBar, isFalse);
        expect(migrated.terminalShowKeyboardBarExplicit, isTrue);

        // Saving after a legacy load writes v2 and deletes the v1 key.
        final legacyStorage = MemoryKvStore();
        await legacyStorage.write(legacyKey, 'true');
        final legacyRepository = ThemePreferencesRepository(legacyStorage);
        final loadedLegacy = await legacyRepository.load(isTablet: true);
        expect(loadedLegacy.terminalShowKeyboardBar, isFalse);
        await legacyRepository.save(loadedLegacy);
        expect(await legacyStorage.read(legacyKey), isNull);
        expect(await legacyStorage.read(v2Key), 'false');
        final reloaded = await legacyRepository.load();
        expect(reloaded.terminalShowKeyboardBar, isFalse);
        expect(reloaded.terminalShowKeyboardBarExplicit, isTrue);
      },
    );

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

    test('defaults terminal auto-resize off and persists changes', () async {
      final storage = MemoryKvStore();
      final repository = ThemePreferencesRepository(storage);

      final defaults = await repository.load();
      expect(defaults.terminalAutoResize, isFalse);

      await repository.save(
        const ThemePreferences(
          themeMode: ThemeMode.dark,
          palette: AppPalette.synthwave,
          terminalAutoResize: true,
        ),
      );

      final enabled = await repository.load();
      expect(enabled.terminalAutoResize, isTrue);

      final controller = ThemeController(repository);
      await controller.load();
      expect(controller.terminalAutoResize, isTrue);

      await controller.setTerminalAutoResize(false);
      expect(controller.terminalAutoResize, isFalse);

      final disabled = await repository.load();
      expect(disabled.terminalAutoResize, isFalse);
    });

    test(
      'defaults terminal input line mode off and persists changes',
      () async {
        final storage = MemoryKvStore();
        final repository = ThemePreferencesRepository(storage);

        final defaults = await repository.load();
        expect(defaults.terminalInputLineMode, isFalse);

        await repository.save(
          const ThemePreferences(
            themeMode: ThemeMode.dark,
            palette: AppPalette.synthwave,
            terminalInputLineMode: true,
          ),
        );

        final enabled = await repository.load();
        expect(enabled.terminalInputLineMode, isTrue);

        final controller = ThemeController(repository);
        await controller.load();
        expect(controller.terminalInputLineMode, isTrue);

        await controller.setTerminalInputLineMode(false);
        expect(controller.terminalInputLineMode, isFalse);

        final disabled = await repository.load();
        expect(disabled.terminalInputLineMode, isFalse);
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

    test('defaults last harness to empty and persists changes', () async {
      final storage = MemoryKvStore();
      final repository = ThemePreferencesRepository(storage);

      final defaults = await repository.load();
      expect(defaults.terminalLastHarness, isEmpty);

      await repository.save(
        const ThemePreferences(
          themeMode: ThemeMode.dark,
          palette: AppPalette.synthwave,
          terminalLastHarness: 'codex',
        ),
      );

      final saved = await repository.load();
      expect(saved.terminalLastHarness, 'codex');

      await repository.save(
        const ThemePreferences(
          themeMode: ThemeMode.dark,
          palette: AppPalette.synthwave,
        ),
      );

      final cleared = await repository.load();
      expect(cleared.terminalLastHarness, isEmpty);
    });

    test(
      'persists per-node recent folders, filters transient paths, and keeps MRU',
      () async {
        final storage = MemoryKvStore();
        final repository = ThemePreferencesRepository(storage);

        final defaults = await repository.load();
        expect(defaults.terminalRecentFolders, isEmpty);

        await repository.save(
          const ThemePreferences(
            themeMode: ThemeMode.dark,
            palette: AppPalette.tunn,
            terminalRecentFolders: {
              'node-a': [
                '/home/u/Projects/tunn.sh/',
                '/tmp/scratch',
                '/home/u/.herdr/worktrees/tunn/feat-1',
                '/home/u/Projects/zealt',
                '/home/u/Projects/tunn.sh',
                'relative/ignored',
              ],
              'node-b': ['/srv/app'],
            },
          ),
        );

        final saved = await repository.load();
        expect(saved.terminalRecentFolders, {
          'node-a': ['/home/u/Projects/tunn.sh', '/home/u/Projects/zealt'],
          'node-b': ['/srv/app'],
        });

        // ThemeController MRU promotion and persistence.
        final controller = ThemeController(repository);
        await controller.load();
        expect(controller.terminalRecentFoldersFor('node-a'), [
          '/home/u/Projects/tunn.sh',
          '/home/u/Projects/zealt',
        ]);

        await controller.recordTerminalRecentFolder(
          'node-a',
          '/home/u/Projects/zealt/',
        );
        await controller.recordTerminalRecentFolder('node-a', '/tmp/ignored');
        expect(controller.terminalRecentFoldersFor('node-a'), [
          '/home/u/Projects/zealt',
          '/home/u/Projects/tunn.sh',
        ]);

        final reloaded = await repository.load();
        expect(reloaded.terminalRecentFolders['node-a'], [
          '/home/u/Projects/zealt',
          '/home/u/Projects/tunn.sh',
        ]);
      },
    );
  });
}
