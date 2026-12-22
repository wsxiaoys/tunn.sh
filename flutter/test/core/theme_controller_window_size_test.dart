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
      'follows iPad/phone size changes until the keyboard bar is explicitly saved',
      () async {
        final storage = MemoryKvStore();
        final repository = ThemePreferencesRepository(storage);
        final controller = ThemeController(
          repository,
          windowSize: const Size(500, 800),
        );
        await controller.load();

        // Phone-width launch: mobile default is keyboard bar ON.
        expect(controller.terminalShowKeyboardBar, isTrue);

        // Expanding into an iPad window switches the unsaved default to OFF.
        controller.updateWindowSize(const Size(1194, 834));
        expect(controller.terminalShowKeyboardBar, isFalse);

        // Saving an unrelated preference must not freeze that default into v2.
        await controller.setPalette(AppPalette.synthwave);
        expect(
          await storage.read('tunn.terminal_show_keyboard_bar.v2'),
          isNull,
        );
        final reloadedOnTablet = await repository.load(isTablet: true);
        expect(reloadedOnTablet.terminalShowKeyboardBar, isFalse);
        expect(reloadedOnTablet.terminalShowKeyboardBarExplicit, isFalse);

        // Shrinking back to phone width flips the default back ON.
        controller.updateWindowSize(const Size(500, 800));
        expect(controller.terminalShowKeyboardBar, isTrue);

        // An explicit user preference wins and persists across size changes.
        await controller.setTerminalShowKeyboardBar(false);
        controller.updateWindowSize(const Size(1194, 834));
        expect(controller.terminalShowKeyboardBar, isFalse);
        expect(
          await storage.read('tunn.terminal_show_keyboard_bar.v2'),
          'false',
        );
        final saved = await repository.load(isTablet: false);
        expect(saved.terminalShowKeyboardBar, isFalse);
        expect(saved.terminalShowKeyboardBarExplicit, isTrue);
      },
    );
  });
}
