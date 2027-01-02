import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';

import '../support/core_doubles.dart';

void main() {
  group('ThemeController.appThemeListenable', () {
    test(
      'notifies on setPalette, setThemeMode, and load() when app theme changes',
      () async {
        final repo = InMemoryThemePreferences(
          const ThemePreferences(
            themeMode: ThemeMode.dark,
            palette: AppPalette.nord,
            terminalInputLineMode: true,
          ),
        );
        final controller = ThemeController(repo);
        addTearDown(controller.dispose);

        expect(controller.appThemeListenable.value, (
          palette: AppPalette.tunn,
          themeMode: ThemeMode.system,
        ));

        var appThemeNotifications = 0;
        var allNotifications = 0;
        controller.appThemeListenable.addListener(
          () => appThemeNotifications += 1,
        );
        controller.addListener(() => allNotifications += 1);

        await controller.load();
        expect(appThemeNotifications, 1);
        expect(allNotifications, 1);
        expect(controller.appThemeListenable.value, (
          palette: AppPalette.nord,
          themeMode: ThemeMode.dark,
        ));

        // No-op updates do not notify either listenable.
        await controller.setPalette(AppPalette.nord);
        await controller.setThemeMode(ThemeMode.dark);
        expect(appThemeNotifications, 1);
        expect(allNotifications, 1);

        // Changing palette notifies both.
        await controller.setPalette(AppPalette.catppuccin);
        expect(appThemeNotifications, 2);
        expect(allNotifications, 2);
        expect(controller.appThemeListenable.value, (
          palette: AppPalette.catppuccin,
          themeMode: ThemeMode.dark,
        ));

        // Changing themeMode notifies both.
        await controller.setThemeMode(ThemeMode.light);
        expect(appThemeNotifications, 3);
        expect(allNotifications, 3);
        expect(controller.appThemeListenable.value, (
          palette: AppPalette.catppuccin,
          themeMode: ThemeMode.light,
        ));
      },
    );

    test(
      'does not notify on load() when stored palette and themeMode match current values',
      () async {
        final repo = InMemoryThemePreferences(
          const ThemePreferences(
            themeMode: ThemeMode.system,
            palette: AppPalette.tunn,
            terminalFontSize: 16,
            terminalInputLineMode: true,
            terminalLastHarness: 'claude',
          ),
        );
        final controller = ThemeController(repo);
        addTearDown(controller.dispose);

        var appThemeNotifications = 0;
        var allNotifications = 0;
        controller.appThemeListenable.addListener(
          () => appThemeNotifications += 1,
        );
        controller.addListener(() => allNotifications += 1);

        await controller.load();

        expect(appThemeNotifications, 0);
        expect(allNotifications, 1);
        expect(controller.terminalFontSize, 16);
        expect(controller.terminalInputLineMode, isTrue);
        expect(controller.terminalLastHarness, 'claude');
      },
    );

    test(
      'does not notify on terminal preference mutations while ThemeController still notifies',
      () async {
        final repo = InMemoryThemePreferences(
          const ThemePreferences(
            themeMode: ThemeMode.system,
            palette: AppPalette.tunn,
          ),
        );
        final controller = ThemeController(repo);
        addTearDown(controller.dispose);

        var appThemeNotifications = 0;
        var allNotifications = 0;
        controller.appThemeListenable.addListener(
          () => appThemeNotifications += 1,
        );
        controller.addListener(() => allNotifications += 1);

        await controller.setTerminalFont(TerminalFontOption.systemMonospace);
        await controller.setTerminalFontSize(17);
        await controller.setTerminalKeyboardRows([
          const TerminalKeyboardRow(
            items: [
              TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape),
            ],
          ),
        ]);
        await controller.setTerminalMouseInput(false);
        await controller.setTerminalAutoResize(true);
        await controller.setTerminalInputLineMode(true);
        await controller.setTerminalChatMode(true);
        await controller.setTerminalEnterSequence(TerminalEnterSequence.lf);
        await controller.setTerminalLastHarness('codex');
        await controller.recordTerminalRecentFolder('node-a', '/home/dev/app');

        expect(appThemeNotifications, 0);
        expect(allNotifications, 10);
      },
    );

    test(
      'terminalChatMode defaults false, persists via setTerminalChatMode, and does not notify appThemeListenable',
      () async {
        final repo = InMemoryThemePreferences(
          const ThemePreferences(
            themeMode: ThemeMode.system,
            palette: AppPalette.tunn,
          ),
        );
        final controller = ThemeController(repo);
        addTearDown(controller.dispose);

        expect(controller.terminalChatMode, isFalse);

        var appThemeNotifications = 0;
        var allNotifications = 0;
        controller.appThemeListenable.addListener(
          () => appThemeNotifications += 1,
        );
        controller.addListener(() => allNotifications += 1);

        // No-op when already false.
        await controller.setTerminalChatMode(false);
        expect(allNotifications, 0);
        expect(appThemeNotifications, 0);

        await controller.setTerminalChatMode(true);
        expect(controller.terminalChatMode, isTrue);
        expect(allNotifications, 1);
        expect(appThemeNotifications, 0);
        expect((await repo.load()).terminalChatMode, isTrue);

        // Reload into a fresh controller hydrates terminalChatMode without
        // firing appThemeListenable when palette/themeMode match defaults.
        final reloaded = ThemeController(repo);
        addTearDown(reloaded.dispose);
        var reloadedAppThemeNotifications = 0;
        reloaded.appThemeListenable.addListener(
          () => reloadedAppThemeNotifications += 1,
        );
        await reloaded.load();
        expect(reloaded.terminalChatMode, isTrue);
        expect(reloadedAppThemeNotifications, 0);

        await controller.setTerminalChatMode(false);
        expect(controller.terminalChatMode, isFalse);
        expect(allNotifications, 2);
        expect(appThemeNotifications, 0);
        expect((await repo.load()).terminalChatMode, isFalse);
      },
    );

    test(
      'showInboxTab defaults false, persists via setShowInboxTab, and does not notify appThemeListenable',
      () async {
        final repo = InMemoryThemePreferences(
          const ThemePreferences(
            themeMode: ThemeMode.system,
            palette: AppPalette.tunn,
          ),
        );
        final controller = ThemeController(repo);
        addTearDown(controller.dispose);

        expect(controller.showInboxTab, isFalse);

        var appThemeNotifications = 0;
        var allNotifications = 0;
        controller.appThemeListenable.addListener(
          () => appThemeNotifications += 1,
        );
        controller.addListener(() => allNotifications += 1);

        // No-op when already false.
        await controller.setShowInboxTab(false);
        expect(allNotifications, 0);
        expect(appThemeNotifications, 0);

        await controller.setShowInboxTab(true);
        expect(controller.showInboxTab, isTrue);
        expect(allNotifications, 1);
        expect(appThemeNotifications, 0);
        expect((await repo.load()).showInboxTab, isTrue);

        // Reload into a fresh controller hydrates showInboxTab without firing
        // appThemeListenable when palette/themeMode match defaults.
        final reloaded = ThemeController(repo);
        addTearDown(reloaded.dispose);
        var reloadedAppThemeNotifications = 0;
        reloaded.appThemeListenable.addListener(
          () => reloadedAppThemeNotifications += 1,
        );
        await reloaded.load();
        expect(reloaded.showInboxTab, isTrue);
        expect(reloadedAppThemeNotifications, 0);

        await controller.setShowInboxTab(false);
        expect(controller.showInboxTab, isFalse);
        expect(allNotifications, 2);
        expect(appThemeNotifications, 0);
        expect((await repo.load()).showInboxTab, isFalse);
      },
    );

    test(
      'recordTerminalRecentFolder normalizes Windows drive paths and rejects UNC/transient paths',
      () async {
        final controller = ThemeController(InMemoryThemePreferences());
        addTearDown(controller.dispose);

        await controller.recordTerminalRecentFolder(
          'win-node',
          r'C:\Users\Alice\my-repo',
        );
        await controller.recordTerminalRecentFolder(
          'win-node',
          '/C:/Users/Alice/my-repo/',
        );
        await controller.recordTerminalRecentFolder(
          'win-node',
          r'D:\work\api\',
        );
        await controller.recordTerminalRecentFolder(
          'win-node',
          r'\\server\share\repo',
        );
        await controller.recordTerminalRecentFolder(
          'win-node',
          r'C:\Users\Alice\.herdr\worktrees\feat',
        );

        expect(controller.terminalRecentFoldersFor('win-node'), [
          '/D:/work/api',
          '/C:/Users/Alice/my-repo',
        ]);
      },
    );

    test(
      'dispose() cleanly disposes internal notifier without throwing',
      () async {
        final controller = ThemeController(InMemoryThemePreferences());
        controller.dispose();

        // Post-dispose mutations are safe no-ops.
        await controller.setPalette(AppPalette.nord);
        await controller.setThemeMode(ThemeMode.dark);
        await controller.load();
      },
    );
  });
}
