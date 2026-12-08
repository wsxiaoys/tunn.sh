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
            accent.withValues(alpha: 0.08),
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
}
