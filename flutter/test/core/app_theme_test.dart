import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';

void main() {
  group('AppTheme navigationBarTheme and secondaryContainer', () {
    for (final brightness in Brightness.values) {
      test(
        'configures minimal flat navigationBarTheme in ${brightness.name} mode',
        () {
          const palette = AppPalette.tunn;
          final theme = AppTheme.build(
            brightness: brightness,
            palette: palette,
          );
          final navTheme = theme.navigationBarTheme;
          final accent = palette.accentFor(brightness);
          final muted = palette.mutedForegroundFor(brightness);
          final panel = palette.panelFor(brightness);

          expect(navTheme.height, 60);
          expect(navTheme.backgroundColor, panel);
          expect(navTheme.surfaceTintColor, Colors.transparent);
          expect(navTheme.shadowColor, Colors.transparent);
          expect(navTheme.elevation, 0);
          expect(navTheme.indicatorColor, Colors.transparent);
          expect(
            navTheme.labelBehavior,
            NavigationDestinationLabelBehavior.alwaysShow,
          );

          final selectedIcon = navTheme.iconTheme?.resolve({
            WidgetState.selected,
          });
          final unselectedIcon = navTheme.iconTheme?.resolve({});
          expect(selectedIcon?.color, accent);
          expect(selectedIcon?.size, 22);
          expect(unselectedIcon?.color, muted);
          expect(unselectedIcon?.size, 22);

          final selectedLabel = navTheme.labelTextStyle?.resolve({
            WidgetState.selected,
          });
          final unselectedLabel = navTheme.labelTextStyle?.resolve({});
          expect(selectedLabel?.color, accent);
          expect(selectedLabel?.fontWeight, FontWeight.w600);
          expect(unselectedLabel?.color, muted);
          expect(unselectedLabel?.fontWeight, FontWeight.w500);

          expect(
            navTheme.overlayColor?.resolve({WidgetState.pressed}),
            Colors.transparent,
          );
          expect(navTheme.overlayColor?.resolve({}), Colors.transparent);
        },
      );

      test(
        'overrides secondaryContainer and onSecondaryContainer across all palettes in ${brightness.name} mode',
        () {
          for (final palette in AppPalette.values) {
            final theme = AppTheme.build(
              brightness: brightness,
              palette: palette,
            );
            final expectedContainer = Color.alphaBlend(
              palette.accentFor(brightness).withValues(alpha: 0.14),
              palette.panelFor(brightness),
            );

            expect(
              theme.colorScheme.secondaryContainer,
              expectedContainer,
              reason: '${palette.name} ${brightness.name} secondaryContainer',
            );
            expect(
              theme.colorScheme.onSecondaryContainer,
              palette.foregroundFor(brightness),
              reason: '${palette.name} ${brightness.name} onSecondaryContainer',
            );
          }
        },
      );
    }
  });

  group('AppTheme.build caching', () {
    test(
      'returns identical cached ThemeData for repeated calls with the same (palette, brightness)',
      () {
        for (final brightness in Brightness.values) {
          for (final palette in AppPalette.values) {
            final first = AppTheme.build(
              brightness: brightness,
              palette: palette,
            );
            final second = AppTheme.build(
              brightness: brightness,
              palette: palette,
            );
            expect(identical(first, second), isTrue);
            expect(second, equals(first));
          }
        }
      },
    );

    test(
      'returns distinct ThemeData for different palettes or brightnesses',
      () {
        final lightTunn = AppTheme.build(
          brightness: Brightness.light,
          palette: AppPalette.tunn,
        );
        final darkTunn = AppTheme.build(
          brightness: Brightness.dark,
          palette: AppPalette.tunn,
        );
        final lightNord = AppTheme.build(
          brightness: Brightness.light,
          palette: AppPalette.nord,
        );

        expect(identical(lightTunn, darkTunn), isFalse);
        expect(identical(lightTunn, lightNord), isFalse);
        expect(identical(darkTunn, lightNord), isFalse);
      },
    );

    test(
      'caches separately per defaultTargetPlatform so platform overrides are respected',
      () {
        final previous = debugDefaultTargetPlatformOverride;
        addTearDown(() => debugDefaultTargetPlatformOverride = previous);

        debugDefaultTargetPlatformOverride = TargetPlatform.android;
        final androidTheme = AppTheme.build(
          brightness: Brightness.dark,
          palette: AppPalette.tunn,
        );
        expect(androidTheme.platform, TargetPlatform.android);

        debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
        final iosTheme = AppTheme.build(
          brightness: Brightness.dark,
          palette: AppPalette.tunn,
        );
        expect(iosTheme.platform, TargetPlatform.iOS);
        expect(identical(androidTheme, iosTheme), isFalse);
        expect(
          identical(
            iosTheme,
            AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
          ),
          isTrue,
        );
      },
    );
  });
}
