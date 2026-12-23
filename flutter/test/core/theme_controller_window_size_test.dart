import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';

void main() {
  group('ThemeController window-size keyboard-bar default', () {
    setUp(() {
      debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
    });

    tearDown(() {
      debugDefaultTargetPlatformOverride = null;
    });

    test(
      'defaults the iPad keyboard-bar preference off and preserves explicit choices across window sizes',
      () async {
        final storage = MemoryKvStore();
        final repository = ThemePreferencesRepository(storage);
        final controller = ThemeController(
          repository,
          windowSize: const Size(500, 800),
        );
        await controller.load();

        // iPad preference default is OFF (compact layouts ignore it and always show the bar).
        expect(controller.terminalShowKeyboardBar, isFalse);
        controller.updateWindowSize(const Size(1194, 834));
        expect(controller.terminalShowKeyboardBar, isFalse);

        // Saving an unrelated preference must not freeze the default into v2.
        await controller.setPalette(AppPalette.synthwave);
        expect(
          await storage.read('tunn.terminal_show_keyboard_bar.v2'),
          isNull,
        );
        final reloadedDefaults = await repository.load();
        expect(reloadedDefaults.terminalShowKeyboardBar, isFalse);
        expect(reloadedDefaults.terminalShowKeyboardBarExplicit, isFalse);

        controller.updateWindowSize(const Size(500, 800));
        expect(controller.terminalShowKeyboardBar, isFalse);

        // An explicit ON preference persists across size changes.
        await controller.setTerminalShowKeyboardBar(true);
        controller.updateWindowSize(const Size(1194, 834));
        expect(controller.terminalShowKeyboardBar, isTrue);
        expect(
          await storage.read('tunn.terminal_show_keyboard_bar.v2'),
          'true',
        );
        final saved = await repository.load();
        expect(saved.terminalShowKeyboardBar, isTrue);
        expect(saved.terminalShowKeyboardBarExplicit, isTrue);

        controller.updateWindowSize(const Size(500, 800));
        expect(controller.terminalShowKeyboardBar, isTrue);
      },
    );
  });
}
