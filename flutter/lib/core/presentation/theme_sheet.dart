import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/adaptive_modal_sheet.dart';
import 'package:tunn_app/core/presentation/keyboard_bar_editor.dart';
import 'package:tunn_app/core/presentation/shell_layout_class.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';

Future<void> showThemeSheet({
  required BuildContext context,
  required ThemeController controller,
  Widget? extraSection,
}) {
  return showTunnAdaptiveSheet<void>(
    context: context,
    useSafeArea: false,
    maxWidth: 520,
    maxHeight: 680,
    wideSurfaceKey: const ValueKey('appearance-wide-dialog'),
    compactBuilder: (context) => AnnotatedRegion<SystemUiOverlayStyle>(
      value: AppTheme.systemUiOverlayStyle(Theme.of(context).brightness),
      child: _ThemeSheet(controller: controller, extraSection: extraSection),
    ),
    builder: (context) => ListenableBuilder(
      listenable: controller,
      builder: (context, _) => _ThemeSheetBody(
        controller: controller,
        extraSection: extraSection,
        showCloseButton: true,
      ),
    ),
  );
}

class _ThemeSheet extends StatelessWidget {
  const _ThemeSheet({required this.controller, this.extraSection});

  final ThemeController controller;
  final Widget? extraSection;

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        return DraggableScrollableSheet(
          expand: false,
          initialChildSize: 0.7,
          minChildSize: 0.4,
          maxChildSize: 0.92,
          builder: (context, scrollController) {
            return SafeArea(
              child: _ThemeSheetBody(
                controller: controller,
                extraSection: extraSection,
                scrollController: scrollController,
              ),
            );
          },
        );
      },
    );
  }
}

class _ThemeSheetBody extends StatelessWidget {
  const _ThemeSheetBody({
    required this.controller,
    this.extraSection,
    this.scrollController,
    this.showCloseButton = false,
  });

  final ThemeController controller;
  final Widget? extraSection;
  final ScrollController? scrollController;
  final bool showCloseButton;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return ListView(
      controller: scrollController,
      padding: EdgeInsets.fromLTRB(22, showCloseButton ? 18 : 8, 22, 28),
      children: [
        Row(
          children: [
            Text('Appearance', style: theme.textTheme.headlineSmall),
            const Spacer(),
            const TunnGlyph(size: 24),
            if (showCloseButton) ...[
              const SizedBox(width: 8),
              IconButton(
                key: const ValueKey('appearance-dialog-close'),
                tooltip: 'Close',
                onPressed: () => Navigator.of(context).pop(),
                icon: const Icon(Icons.close_rounded, size: 20),
              ),
            ],
          ],
        ),
        const SizedBox(height: 6),
        Text(
          'Pick a developer palette. The home screen, editor, and dialogs share the same look.',
          style: theme.textTheme.bodySmall?.copyWith(
            color: theme.colorScheme.onSurfaceVariant,
          ),
        ),
        const SizedBox(height: 18),
        const TunnSectionLabel('Mode'),
        const SizedBox(height: 10),
        _ModeSelector(controller: controller),
        const SizedBox(height: 22),
        const TunnSectionLabel('Terminal'),
        const SizedBox(height: 10),
        _TerminalAppearanceControls(controller: controller),
        const SizedBox(height: 22),
        if (extraSection != null) ...[
          extraSection!,
          const SizedBox(height: 22),
        ],
        const TunnSectionLabel('Palette'),
        const SizedBox(height: 10),
        GridView.builder(
          shrinkWrap: true,
          physics: const NeverScrollableScrollPhysics(),
          gridDelegate: const SliverGridDelegateWithFixedCrossAxisCount(
            crossAxisCount: 2,
            crossAxisSpacing: 12,
            mainAxisSpacing: 12,
            childAspectRatio: 1.25,
          ),
          itemCount: AppPalette.values.length,
          itemBuilder: (context, index) {
            final palette = AppPalette.values[index];
            return _PaletteCard(
              palette: palette,
              selected: controller.palette == palette,
              onTap: () => controller.setPalette(palette),
            );
          },
        ),
      ],
    );
  }
}

class _ModeSelector extends StatelessWidget {
  const _ModeSelector({required this.controller});

  final ThemeController controller;

  @override
  Widget build(BuildContext context) {
    return SegmentedButton<ThemeMode>(
      segments: const [
        ButtonSegment(
          value: ThemeMode.system,
          icon: Icon(Icons.brightness_auto),
          label: Text('System'),
        ),
        ButtonSegment(
          value: ThemeMode.dark,
          icon: Icon(Icons.dark_mode),
          label: Text('Dark'),
        ),
        ButtonSegment(
          value: ThemeMode.light,
          icon: Icon(Icons.light_mode),
          label: Text('Light'),
        ),
      ],
      selected: {controller.themeMode},
      onSelectionChanged: (selection) =>
          controller.setThemeMode(selection.single),
    );
  }
}

class _TerminalAppearanceControls extends StatelessWidget {
  const _TerminalAppearanceControls({required this.controller});

  final ThemeController controller;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        SegmentedButton<TerminalFontOption>(
          segments: [
            for (final font in TerminalFontOption.values)
              ButtonSegment(
                value: font,
                icon: Icon(
                  font == TerminalFontOption.ioskeleyNerdFont
                      ? Icons.extension_rounded
                      : Icons.terminal_rounded,
                ),
                label: Text(font.label),
              ),
          ],
          selected: {controller.terminalFont},
          onSelectionChanged: (selection) =>
              controller.setTerminalFont(selection.single),
        ),
        const SizedBox(height: 14),
        Container(
          padding: const EdgeInsets.fromLTRB(14, 12, 14, 14),
          decoration: BoxDecoration(
            color: colorScheme.surface,
            borderRadius: BorderRadius.circular(14),
            border: Border.all(color: colorScheme.outlineVariant),
          ),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              Row(
                children: [
                  const Icon(Icons.format_size_rounded, size: 18),
                  const SizedBox(width: 8),
                  Text('Font size', style: theme.textTheme.labelLarge),
                  const Spacer(),
                  Text(
                    controller.terminalFontSize.toStringAsFixed(1),
                    style: theme.textTheme.labelLarge?.copyWith(
                      color: colorScheme.primary,
                      fontWeight: FontWeight.w800,
                    ),
                  ),
                ],
              ),
              Slider(
                min: terminalFontSizeMin,
                max: terminalFontSizeMax,
                divisions: terminalFontSizeDivisions,
                value: clampTerminalFontSize(controller.terminalFontSize),
                label: controller.terminalFontSize.toStringAsFixed(1),
                onChanged: controller.setTerminalFontSize,
              ),
            ],
          ),
        ),
        const SizedBox(height: 14),
        Container(
          height: 72,
          padding: const EdgeInsets.all(10),
          decoration: BoxDecoration(
            color: colorScheme.surface,
            borderRadius: BorderRadius.circular(14),
            border: Border.all(color: colorScheme.outlineVariant),
          ),
          child: Text(
            r'  ~/tunn  ❯ git status',
            style: TextStyle(
              fontFamily: controller.terminalFont.fontFamily,
              fontFamilyFallback: controller.terminalFont.fontFamilyFallback,
              fontSize: controller.terminalFontSize,
              color: colorScheme.onSurface,
              letterSpacing: 0,
              height: 1.2,
            ),
          ),
        ),
        const SizedBox(height: 12),
        Container(
          padding: const EdgeInsets.fromLTRB(14, 12, 14, 12),
          decoration: BoxDecoration(
            color: colorScheme.surface,
            borderRadius: BorderRadius.circular(14),
            border: Border.all(color: colorScheme.outlineVariant),
          ),
          child: Row(
            children: [
              const Icon(Icons.keyboard_command_key_rounded, size: 18),
              const SizedBox(width: 8),
              Expanded(
                child: Text('Key rows', style: theme.textTheme.labelLarge),
              ),
              Text(
                '${controller.terminalKeyboardRows.length}',
                style: theme.textTheme.labelLarge?.copyWith(
                  color: colorScheme.primary,
                  fontWeight: FontWeight.w800,
                ),
              ),
              const SizedBox(width: 10),
              TextButton.icon(
                onPressed: () => showKeyboardRowsEditor(context, controller),
                icon: const Icon(Icons.tune_rounded, size: 17),
                label: const Text('Edit'),
              ),
            ],
          ),
        ),
        const SizedBox(height: 14),
        Material(
          color: colorScheme.surface,
          shape: RoundedRectangleBorder(
            side: BorderSide(color: colorScheme.outlineVariant),
            borderRadius: BorderRadius.circular(14),
          ),
          clipBehavior: Clip.antiAlias,
          child: Padding(
            padding: const EdgeInsets.fromLTRB(16, 14, 16, 16),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Row(
                  children: [
                    const Icon(Icons.keyboard_return_rounded, size: 20),
                    const SizedBox(width: 10),
                    Text('Enter sends', style: theme.textTheme.titleSmall),
                  ],
                ),
                const SizedBox(height: 6),
                Text(
                  controller.terminalEnterSequence.description,
                  style: theme.textTheme.bodySmall?.copyWith(
                    color: colorScheme.onSurfaceVariant,
                  ),
                ),
                const SizedBox(height: 12),
                SizedBox(
                  width: double.infinity,
                  child: SegmentedButton<TerminalEnterSequence>(
                    segments: [
                      for (final sequence in TerminalEnterSequence.values)
                        ButtonSegment<TerminalEnterSequence>(
                          value: sequence,
                          label: Text(sequence.label),
                        ),
                    ],
                    selected: {controller.terminalEnterSequence},
                    onSelectionChanged: (selection) {
                      unawaited(
                        controller.setTerminalEnterSequence(selection.single),
                      );
                    },
                  ),
                ),
              ],
            ),
          ),
        ),
        const SizedBox(height: 14),
        Material(
          color: colorScheme.surface,
          shape: RoundedRectangleBorder(
            side: BorderSide(color: colorScheme.outlineVariant),
            borderRadius: BorderRadius.circular(14),
          ),
          clipBehavior: Clip.antiAlias,
          child: SwitchListTile(
            secondary: const Icon(Icons.mouse_rounded),
            title: const Text('Send mouse taps'),
            subtitle: Text(
              'Forward terminal taps as mouse clicks when apps enable mouse tracking.',
              style: theme.textTheme.bodySmall?.copyWith(
                color: colorScheme.onSurfaceVariant,
              ),
            ),
            value: controller.terminalMouseInput,
            onChanged: controller.setTerminalMouseInput,
          ),
        ),
        if (shellLayoutClassOf(context).isTablet) ...[
          const SizedBox(height: 12),
          Material(
            color: colorScheme.surface,
            shape: RoundedRectangleBorder(
              side: BorderSide(color: colorScheme.outlineVariant),
              borderRadius: BorderRadius.circular(14),
            ),
            clipBehavior: Clip.antiAlias,
            child: Column(
              children: [
                SwitchListTile(
                  secondary: const Icon(Icons.edit_note_rounded),
                  title: const Text('Input line mode'),
                  subtitle: Text(
                    'Compose commands in a separate input line above the terminal.',
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: colorScheme.onSurfaceVariant,
                    ),
                  ),
                  value: controller.terminalInputLineMode,
                  onChanged: controller.setTerminalInputLineMode,
                ),
                Divider(height: 1, color: colorScheme.outlineVariant),
                SwitchListTile(
                  secondary: const Icon(Icons.keyboard_alt_outlined),
                  title: const Text('Show virtual keyboard bar'),
                  subtitle: Text(
                    'Display the on-screen shortcut key strip below the terminal.',
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: colorScheme.onSurfaceVariant,
                    ),
                  ),
                  value: controller.terminalShowKeyboardBar,
                  onChanged: controller.setTerminalShowKeyboardBar,
                ),
              ],
            ),
          ),
        ],
      ],
    );
  }
}

class _PaletteCard extends StatelessWidget {
  const _PaletteCard({
    required this.palette,
    required this.selected,
    required this.onTap,
  });

  final AppPalette palette;
  final bool selected;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    final brightness = theme.brightness;
    return Padding(
      padding: const EdgeInsets.all(1.5),
      child: Material(
        color: Colors.transparent,
        child: InkWell(
          borderRadius: BorderRadius.circular(14),
          onTap: onTap,
          child: Container(
            decoration: BoxDecoration(
              color: palette.panelFor(brightness),
              borderRadius: BorderRadius.circular(14),
            ),
            foregroundDecoration: BoxDecoration(
              borderRadius: BorderRadius.circular(14),
              border: Border.all(
                color: selected
                    ? palette.accent
                    : palette.hairlineFor(brightness),
                width: selected ? 1.5 : 1,
              ),
            ),
            clipBehavior: Clip.antiAlias,
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                Expanded(
                  child: Stack(
                    fit: StackFit.expand,
                    children: [
                      DecoratedBox(
                        decoration: BoxDecoration(
                          gradient: LinearGradient(
                            begin: Alignment.topLeft,
                            end: Alignment.bottomRight,
                            colors: [palette.canvas, palette.panelElevated],
                          ),
                        ),
                      ),
                      Positioned(
                        top: -30,
                        right: -30,
                        child: Container(
                          width: 80,
                          height: 80,
                          decoration: BoxDecoration(
                            shape: BoxShape.circle,
                            gradient: RadialGradient(
                              colors: [
                                palette.accent.withValues(alpha: 0.55),
                                palette.accent.withValues(alpha: 0),
                              ],
                            ),
                          ),
                        ),
                      ),
                      Padding(
                        padding: const EdgeInsets.all(12),
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          children: [
                            TunnGlyph(size: 22, color: palette.accent),
                            const Spacer(),
                            Row(
                              children: [
                                _Swatch(color: palette.accent),
                                const SizedBox(width: 4),
                                _Swatch(color: palette.accentSecondary),
                                const SizedBox(width: 4),
                                _Swatch(color: palette.success),
                                const SizedBox(width: 4),
                                _Swatch(color: palette.warning),
                                const SizedBox(width: 4),
                                _Swatch(color: palette.danger),
                              ],
                            ),
                          ],
                        ),
                      ),
                    ],
                  ),
                ),
                Container(
                  color: palette.panelElevated,
                  padding: const EdgeInsets.fromLTRB(10, 9, 10, 9),
                  child: Row(
                    children: [
                      Expanded(
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          children: [
                            Text(
                              palette.label,
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: TextStyle(
                                color: palette.foreground,
                                fontWeight: FontWeight.w800,
                                fontSize: 13,
                              ),
                            ),
                            const SizedBox(height: 1),
                            Text(
                              palette.caption,
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: TextStyle(
                                color: palette.mutedForeground,
                                fontSize: 10.5,
                                fontWeight: FontWeight.w600,
                              ),
                            ),
                          ],
                        ),
                      ),
                      if (selected)
                        Icon(
                          Icons.check_circle_rounded,
                          color: colorScheme.primary,
                          size: 18,
                        ),
                    ],
                  ),
                ),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

class _Swatch extends StatelessWidget {
  const _Swatch({required this.color});

  final Color color;

  @override
  Widget build(BuildContext context) {
    return Container(
      width: 14,
      height: 14,
      decoration: BoxDecoration(
        color: color,
        borderRadius: BorderRadius.circular(4),
      ),
    );
  }
}
