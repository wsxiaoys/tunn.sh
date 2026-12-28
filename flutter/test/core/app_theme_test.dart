import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';

void main() {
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
