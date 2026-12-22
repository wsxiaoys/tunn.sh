import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// Empty workspace placeholder rendered in the right pane of the wide iPad
/// shell when no terminal session is currently active.
class WideEmptyWorkspace extends StatelessWidget {
  const WideEmptyWorkspace({
    required this.palette,
    this.onQuickSwitch,
    this.onOpenAppearance,
    this.onRefresh,
    this.workspaceNav,
    this.showShortcutHints,
    super.key,
  });

  final AppPalette palette;
  final VoidCallback? onQuickSwitch;
  final VoidCallback? onOpenAppearance;
  final VoidCallback? onRefresh;

  /// Leading workspace nav cluster (sidebar toggle + Inbox button) rendered in
  /// the top-left corner whenever the sidebar is not shown inline.
  final Widget? workspaceNav;

  /// Whether to show hardware-keyboard shortcut labels in the empty workspace
  /// (iPad with a hardware keyboard attached).
  final bool? showShortcutHints;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final brightness = theme.brightness;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final panel = palette.panelFor(brightness);
    final border = palette.borderFor(brightness);
    final accent = palette.accentFor(brightness);
    final showShortcuts = showShortcutHints ?? false;

    return TunnBackdrop(
      palette: palette,
      child: Stack(
        children: [
          Center(
            key: const ValueKey('wide-empty-workspace'),
            child: ConstrainedBox(
              constraints: const BoxConstraints(maxWidth: 420),
              child: Padding(
                padding: const EdgeInsets.all(TunnSpace.xl),
                child: Column(
                  mainAxisSize: MainAxisSize.min,
                  children: [
                    Container(
                      width: 56,
                      height: 56,
                      decoration: BoxDecoration(
                        color: panel,
                        borderRadius: BorderRadius.circular(TunnRadius.tile),
                        border: Border.all(color: border),
                      ),
                      alignment: Alignment.center,
                      child: Icon(
                        Icons.terminal_rounded,
                        size: 26,
                        color: accent.withValues(alpha: 0.85),
                      ),
                    ),
                    const SizedBox(height: TunnSpace.lg),
                    Text(
                      'Select a node to open a terminal',
                      textAlign: TextAlign.center,
                      style: theme.textTheme.titleMedium?.copyWith(
                        color: foreground,
                        fontWeight: FontWeight.w700,
                        letterSpacing: -0.2,
                      ),
                    ),
                    const SizedBox(height: TunnSpace.xs),
                    Text(
                      showShortcuts
                          ? 'Choose an online machine from the sidebar or jump straight in with a shortcut.'
                          : 'Choose an online machine from the sidebar, or tap one of the actions below.',
                      textAlign: TextAlign.center,
                      style: theme.textTheme.bodySmall?.copyWith(
                        color: muted,
                        height: 1.4,
                      ),
                    ),
                    const SizedBox(height: TunnSpace.xl),
                    Wrap(
                      spacing: TunnSpace.sm,
                      runSpacing: TunnSpace.sm,
                      alignment: WrapAlignment.center,
                      children: [
                        _ShortcutHintChip(
                          shortcut: showShortcuts ? '⌘K' : null,
                          label: 'Switch node',
                          palette: palette,
                          brightness: brightness,
                          onTap: onQuickSwitch,
                        ),
                        _ShortcutHintChip(
                          shortcut: showShortcuts ? '⌘,' : null,
                          label: 'Appearance',
                          palette: palette,
                          brightness: brightness,
                          onTap: onOpenAppearance,
                        ),
                        _ShortcutHintChip(
                          shortcut: showShortcuts ? '⌘R' : null,
                          label: 'Refresh',
                          palette: palette,
                          brightness: brightness,
                          onTap: onRefresh,
                        ),
                      ],
                    ),
                  ],
                ),
              ),
            ),
          ),
          if (workspaceNav != null)
            Positioned(
              top: 4,
              left: 4,
              child: SafeArea(
                bottom: false,
                right: false,
                child: workspaceNav!,
              ),
            ),
        ],
      ),
    );
  }
}

class _ShortcutHintChip extends StatefulWidget {
  const _ShortcutHintChip({
    required this.shortcut,
    required this.label,
    required this.palette,
    required this.brightness,
    this.onTap,
  });

  final String? shortcut;
  final String label;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onTap;

  @override
  State<_ShortcutHintChip> createState() => _ShortcutHintChipState();
}

class _ShortcutHintChipState extends State<_ShortcutHintChip> {
  bool _hovered = false;

  @override
  Widget build(BuildContext context) {
    final panel = widget.palette.panelFor(widget.brightness);
    final panelElevated = widget.palette.panelElevatedFor(widget.brightness);
    final border = widget.palette.borderFor(widget.brightness);
    final foreground = widget.palette.foregroundFor(widget.brightness);
    final muted = widget.palette.mutedForegroundFor(widget.brightness);

    return MouseRegion(
      cursor: widget.onTap != null
          ? SystemMouseCursors.click
          : SystemMouseCursors.basic,
      onEnter: (_) => setState(() => _hovered = true),
      onExit: (_) => setState(() => _hovered = false),
      child: GestureDetector(
        onTap: widget.onTap,
        child: AnimatedContainer(
          duration: const Duration(milliseconds: 120),
          padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 6),
          decoration: BoxDecoration(
            color: _hovered && widget.onTap != null ? panelElevated : panel,
            borderRadius: BorderRadius.circular(TunnRadius.control),
            border: Border.all(color: border),
          ),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              if (widget.shortcut != null) ...[
                Container(
                  padding: const EdgeInsets.symmetric(
                    horizontal: 5,
                    vertical: 1,
                  ),
                  decoration: BoxDecoration(
                    color: foreground.withValues(alpha: 0.08),
                    borderRadius: BorderRadius.circular(4),
                  ),
                  child: Text(
                    widget.shortcut!,
                    style: TextStyle(
                      color: foreground,
                      fontSize: 11,
                      fontWeight: FontWeight.w700,
                      fontFeatures: const [FontFeature.tabularFigures()],
                    ),
                  ),
                ),
                const SizedBox(width: 6),
              ],
              Text(
                widget.label,
                style: TextStyle(
                  color: muted,
                  fontSize: 12,
                  fontWeight: FontWeight.w500,
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}
