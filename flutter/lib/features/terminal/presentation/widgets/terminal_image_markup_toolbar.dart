import 'package:flutter/material.dart';
import 'package:tunn_app/features/terminal/domain/image_markup_model.dart';

/// Translucent floating top action bar for the image markup editor.
class TerminalImageMarkupTopBar extends StatelessWidget {
  const TerminalImageMarkupTopBar({
    required this.foregroundColor,
    required this.mutedColor,
    required this.canReset,
    required this.isZoomed,
    required this.saving,
    required this.showPickOther,
    required this.onCancel,
    required this.onReset,
    required this.onResetZoom,
    this.onPickOther,
    super.key,
  });

  final Color foregroundColor;
  final Color mutedColor;
  final bool canReset;
  final bool isZoomed;
  final bool saving;
  final bool showPickOther;
  final VoidCallback onCancel;
  final VoidCallback onReset;
  final VoidCallback onResetZoom;
  final VoidCallback? onPickOther;

  @override
  Widget build(BuildContext context) {
    return DecoratedBox(
      decoration: BoxDecoration(
        gradient: LinearGradient(
          begin: Alignment.topCenter,
          end: Alignment.bottomCenter,
          colors: <Color>[
            Colors.black.withValues(alpha: 0.62),
            Colors.black.withValues(alpha: 0.0),
          ],
        ),
      ),
      child: SafeArea(
        bottom: false,
        child: Padding(
          padding: const EdgeInsets.fromLTRB(12, 8, 12, 18),
          child: Row(
            children: [
              _FloatingCircleIconButton(
                buttonKey: const ValueKey('markup-cancel'),
                tooltip: 'Cancel',
                icon: Icons.close_rounded,
                color: foregroundColor,
                onPressed: saving ? null : onCancel,
              ),
              const Spacer(),
              if (isZoomed) ...[
                _FloatingCircleIconButton(
                  buttonKey: const ValueKey('markup-reset-zoom'),
                  tooltip: 'Reset zoom',
                  icon: Icons.fit_screen_rounded,
                  color: foregroundColor,
                  onPressed: saving ? null : onResetZoom,
                ),
                const SizedBox(width: 8),
              ],
              _FloatingCircleIconButton(
                buttonKey: const ValueKey('markup-reset'),
                tooltip: 'Reset',
                icon: Icons.refresh_rounded,
                color: (canReset && !saving) ? foregroundColor : mutedColor,
                onPressed: (canReset && !saving) ? onReset : null,
              ),
              if (showPickOther) ...[
                const SizedBox(width: 8),
                _FloatingCircleIconButton(
                  buttonKey: const ValueKey('markup-pick-other'),
                  tooltip: 'Pick photo',
                  icon: Icons.photo_library_outlined,
                  color: foregroundColor,
                  onPressed: saving ? null : onPickOther,
                ),
              ],
            ],
          ),
        ),
      ),
    );
  }
}

/// Subtle centered top pill displayed during crop mode showing the resulting
/// output pixel dimensions (e.g., `842 × 510`).
class TerminalImageMarkupCropTopBar extends StatelessWidget {
  const TerminalImageMarkupCropTopBar({
    required this.foregroundColor,
    required this.outputWidth,
    required this.outputHeight,
    super.key,
  });

  final Color foregroundColor;
  final int outputWidth;
  final int outputHeight;

  @override
  Widget build(BuildContext context) {
    return SafeArea(
      bottom: false,
      child: Padding(
        padding: const EdgeInsets.only(top: 12),
        child: Center(
          child: Container(
            padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 6),
            decoration: BoxDecoration(
              color: Colors.black.withValues(alpha: 0.62),
              borderRadius: BorderRadius.circular(999),
              border: Border.all(color: Colors.white.withValues(alpha: 0.14)),
            ),
            child: Text(
              '$outputWidth × $outputHeight',
              key: const ValueKey('markup-crop-dimensions'),
              style: TextStyle(
                color: foregroundColor,
                fontSize: 13,
                fontWeight: FontWeight.w500,
                fontFeatures: const <FontFeature>[FontFeature.tabularFigures()],
              ),
            ),
          ),
        ),
      ),
    );
  }
}

/// WeChat-style bottom dock shown while in crop & rotate mode.
class TerminalImageMarkupCropDock extends StatelessWidget {
  const TerminalImageMarkupCropDock({
    required this.foregroundColor,
    required this.mutedColor,
    required this.accentColor,
    required this.onAccentColor,
    required this.canReset,
    required this.onRotate,
    required this.onCancel,
    required this.onReset,
    required this.onDone,
    super.key,
  });

  final Color foregroundColor;
  final Color mutedColor;
  final Color accentColor;
  final Color onAccentColor;
  final bool canReset;
  final VoidCallback onRotate;
  final VoidCallback onCancel;
  final VoidCallback onReset;
  final VoidCallback onDone;

  @override
  Widget build(BuildContext context) {
    final pillBg = Colors.black.withValues(alpha: 0.68);
    final pillBorder = Colors.white.withValues(alpha: 0.14);

    return DecoratedBox(
      decoration: BoxDecoration(
        gradient: LinearGradient(
          begin: Alignment.bottomCenter,
          end: Alignment.topCenter,
          colors: <Color>[
            Colors.black.withValues(alpha: 0.82),
            Colors.black.withValues(alpha: 0.0),
          ],
        ),
      ),
      child: SafeArea(
        top: false,
        child: Center(
          child: ConstrainedBox(
            constraints: const BoxConstraints(maxWidth: 460),
            child: Padding(
              padding: const EdgeInsets.fromLTRB(16, 12, 16, 12),
              child: Column(
                mainAxisSize: MainAxisSize.min,
                children: [
                  Container(
                    decoration: BoxDecoration(
                      color: pillBg,
                      borderRadius: BorderRadius.circular(999),
                      border: Border.all(color: pillBorder),
                    ),
                    child: IconButton(
                      key: const ValueKey('markup-crop-rotate'),
                      tooltip: 'Rotate 90°',
                      onPressed: onRotate,
                      constraints: const BoxConstraints(
                        minWidth: 44,
                        minHeight: 40,
                      ),
                      icon: Icon(
                        Icons.rotate_right_rounded,
                        size: 22,
                        color: foregroundColor,
                      ),
                    ),
                  ),
                  const SizedBox(height: 10),
                  Row(
                    children: [
                      TextButton(
                        key: const ValueKey('markup-crop-cancel'),
                        onPressed: onCancel,
                        style: TextButton.styleFrom(
                          foregroundColor: foregroundColor,
                          minimumSize: const Size(64, 42),
                        ),
                        child: const Text('Cancel'),
                      ),
                      const Spacer(),
                      TextButton(
                        key: const ValueKey('markup-crop-reset'),
                        onPressed: canReset ? onReset : null,
                        style: TextButton.styleFrom(
                          foregroundColor: foregroundColor,
                          disabledForegroundColor: mutedColor.withValues(
                            alpha: 0.55,
                          ),
                          minimumSize: const Size(64, 42),
                        ),
                        child: const Text('Reset'),
                      ),
                      const Spacer(),
                      FilledButton(
                        key: const ValueKey('markup-crop-done'),
                        onPressed: onDone,
                        style: FilledButton.styleFrom(
                          backgroundColor: accentColor,
                          foregroundColor: onAccentColor,
                          shape: const StadiumBorder(),
                          padding: const EdgeInsets.symmetric(
                            horizontal: 20,
                            vertical: 10,
                          ),
                          minimumSize: const Size(64, 42),
                        ),
                        child: const Text('Done'),
                      ),
                    ],
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }
}

/// Translucent floating bottom dock containing the contextual palette/brush
/// pill (plus Undo/Redo) and the primary tool-selector + confirm row.
class TerminalImageMarkupBottomDock extends StatelessWidget {
  const TerminalImageMarkupBottomDock({
    required this.foregroundColor,
    required this.mutedColor,
    required this.accentColor,
    required this.onAccentColor,
    required this.activeTool,
    required this.activeColorValue,
    required this.mosaicWidthRatio,
    required this.activeToolUsesColor,
    required this.hasCropOrRotation,
    required this.canUndo,
    required this.canRedo,
    required this.canConfirm,
    required this.saving,
    required this.confirmLabel,
    required this.onSelectTool,
    required this.onEnterCrop,
    required this.onSelectColor,
    required this.onSelectMosaicWidthRatio,
    required this.onUndo,
    required this.onRedo,
    required this.onConfirm,
    super.key,
  });

  final Color foregroundColor;
  final Color mutedColor;
  final Color accentColor;
  final Color onAccentColor;
  final ImageMarkupTool activeTool;
  final int activeColorValue;
  final double mosaicWidthRatio;
  final bool activeToolUsesColor;
  final bool hasCropOrRotation;
  final bool canUndo;
  final bool canRedo;
  final bool canConfirm;
  final bool saving;
  final String confirmLabel;
  final ValueChanged<ImageMarkupTool> onSelectTool;
  final VoidCallback onEnterCrop;
  final ValueChanged<int> onSelectColor;
  final ValueChanged<double> onSelectMosaicWidthRatio;
  final VoidCallback onUndo;
  final VoidCallback onRedo;
  final VoidCallback onConfirm;

  static const double _rowHeight = 44;
  static const double _rowGap = 12;
  static const double _toolConfirmGap = 14;

  @override
  Widget build(BuildContext context) {
    return DecoratedBox(
      decoration: BoxDecoration(
        gradient: LinearGradient(
          begin: Alignment.bottomCenter,
          end: Alignment.topCenter,
          stops: const <double>[0.0, 0.72, 1.0],
          colors: <Color>[
            Colors.black.withValues(alpha: 0.86),
            Colors.black.withValues(alpha: 0.56),
            Colors.black.withValues(alpha: 0.0),
          ],
        ),
      ),
      child: SafeArea(
        top: false,
        child: Center(
          child: ConstrainedBox(
            constraints: const BoxConstraints(maxWidth: 460),
            child: Padding(
              padding: const EdgeInsets.fromLTRB(16, 20, 16, 12),
              child: Column(
                mainAxisSize: MainAxisSize.min,
                crossAxisAlignment: CrossAxisAlignment.stretch,
                children: [
                  // Row 1 (WeChat-style borderless contextual strip):
                  // color swatches (or mosaic brush sizes) on the left,
                  // subtle divider + Undo/Redo on the right.
                  SizedBox(
                    key: const ValueKey('markup-context-pill'),
                    height: _rowHeight,
                    child: Row(
                      children: [
                        Expanded(
                          child: Align(
                            alignment: AlignmentDirectional.centerStart,
                            child: FittedBox(
                              fit: BoxFit.scaleDown,
                              alignment: AlignmentDirectional.centerStart,
                              child: Row(
                                mainAxisSize: MainAxisSize.min,
                                children: [
                                  if (activeToolUsesColor)
                                    for (final colorValue
                                        in imageMarkupPaletteColors)
                                      _ColorSwatchButton(
                                        colorValue: colorValue,
                                        selected:
                                            activeColorValue == colorValue,
                                        onTap: saving
                                            ? null
                                            : () => onSelectColor(colorValue),
                                      )
                                  else
                                    for (
                                      var i = 0;
                                      i < imageMarkupMosaicWidthRatios.length;
                                      i++
                                    )
                                      _MosaicSizeButton(
                                        index: i,
                                        selected:
                                            mosaicWidthRatio ==
                                            imageMarkupMosaicWidthRatios[i],
                                        accent: accentColor,
                                        onTap: saving
                                            ? null
                                            : () => onSelectMosaicWidthRatio(
                                                imageMarkupMosaicWidthRatios[i],
                                              ),
                                      ),
                                ],
                              ),
                            ),
                          ),
                        ),
                        Container(
                          width: 1,
                          height: 18,
                          margin: const EdgeInsetsDirectional.only(
                            start: 8,
                            end: 4,
                          ),
                          color: Colors.white.withValues(alpha: 0.18),
                        ),
                        IconButton(
                          key: const ValueKey('markup-undo'),
                          tooltip: 'Undo',
                          visualDensity: VisualDensity.compact,
                          padding: EdgeInsets.zero,
                          constraints: const BoxConstraints(
                            minWidth: 36,
                            minHeight: 36,
                          ),
                          onPressed: (canUndo && !saving) ? onUndo : null,
                          icon: Icon(
                            Icons.undo_rounded,
                            size: 22,
                            color: (canUndo && !saving)
                                ? foregroundColor
                                : mutedColor.withValues(alpha: 0.5),
                          ),
                        ),
                        IconButton(
                          key: const ValueKey('markup-redo'),
                          tooltip: 'Redo',
                          visualDensity: VisualDensity.compact,
                          padding: EdgeInsets.zero,
                          constraints: const BoxConstraints(
                            minWidth: 36,
                            minHeight: 36,
                          ),
                          onPressed: (canRedo && !saving) ? onRedo : null,
                          icon: Icon(
                            Icons.redo_rounded,
                            size: 22,
                            color: (canRedo && !saving)
                                ? foregroundColor
                                : mutedColor.withValues(alpha: 0.5),
                          ),
                        ),
                      ],
                    ),
                  ),
                  const SizedBox(height: _rowGap),
                  // Row 2 (WeChat-style borderless tool bar + rounded-rect CTA):
                  // 5 evenly distributed icons aligned with Row 1's leading
                  // edge, paired with a compact accent Upload / Done button.
                  SizedBox(
                    height: _rowHeight,
                    child: Row(
                      children: [
                        Expanded(
                          child: SizedBox(
                            key: const ValueKey('markup-tools-pill'),
                            height: _rowHeight,
                            child: Row(
                              mainAxisAlignment: MainAxisAlignment.spaceBetween,
                              children: [
                                Flexible(
                                  child: FittedBox(
                                    fit: BoxFit.scaleDown,
                                    child: _ToolButton(
                                      buttonKey: const ValueKey(
                                        'markup-tool-pen',
                                      ),
                                      icon: Icons.edit_rounded,
                                      tooltip: 'Pen',
                                      selected:
                                          activeTool == ImageMarkupTool.pen,
                                      accent: accentColor,
                                      onTap: saving
                                          ? null
                                          : () => onSelectTool(
                                              ImageMarkupTool.pen,
                                            ),
                                    ),
                                  ),
                                ),
                                Flexible(
                                  child: FittedBox(
                                    fit: BoxFit.scaleDown,
                                    child: _ToolButton(
                                      buttonKey: const ValueKey(
                                        'markup-tool-arrow',
                                      ),
                                      icon: Icons.north_east_rounded,
                                      tooltip: 'Arrow',
                                      selected:
                                          activeTool == ImageMarkupTool.arrow,
                                      accent: accentColor,
                                      onTap: saving
                                          ? null
                                          : () => onSelectTool(
                                              ImageMarkupTool.arrow,
                                            ),
                                    ),
                                  ),
                                ),
                                Flexible(
                                  child: FittedBox(
                                    fit: BoxFit.scaleDown,
                                    child: _ToolButton(
                                      buttonKey: const ValueKey(
                                        'markup-tool-rectangle',
                                      ),
                                      icon: Icons.crop_square_rounded,
                                      tooltip: 'Rectangle',
                                      selected:
                                          activeTool ==
                                          ImageMarkupTool.rectangle,
                                      accent: accentColor,
                                      onTap: saving
                                          ? null
                                          : () => onSelectTool(
                                              ImageMarkupTool.rectangle,
                                            ),
                                    ),
                                  ),
                                ),
                                Flexible(
                                  child: FittedBox(
                                    fit: BoxFit.scaleDown,
                                    child: _ToolButton(
                                      buttonKey: const ValueKey(
                                        'markup-tool-mosaic',
                                      ),
                                      icon: Icons.grid_on_rounded,
                                      tooltip: 'Mosaic',
                                      selected:
                                          activeTool == ImageMarkupTool.mosaic,
                                      accent: accentColor,
                                      onTap: saving
                                          ? null
                                          : () => onSelectTool(
                                              ImageMarkupTool.mosaic,
                                            ),
                                    ),
                                  ),
                                ),
                                Flexible(
                                  child: FittedBox(
                                    fit: BoxFit.scaleDown,
                                    child: _ToolButton(
                                      buttonKey: const ValueKey(
                                        'markup-tool-crop',
                                      ),
                                      icon: Icons.crop_rounded,
                                      tooltip: 'Crop',
                                      selected: false,
                                      showActiveDot: hasCropOrRotation,
                                      accent: accentColor,
                                      onTap: (canConfirm && !saving)
                                          ? onEnterCrop
                                          : null,
                                    ),
                                  ),
                                ),
                              ],
                            ),
                          ),
                        ),
                        const SizedBox(width: _toolConfirmGap),
                        SizedBox(
                          height: 38,
                          child: FilledButton(
                            key: const ValueKey('markup-confirm'),
                            onPressed: (canConfirm && !saving)
                                ? onConfirm
                                : null,
                            style: FilledButton.styleFrom(
                              backgroundColor: accentColor,
                              foregroundColor: onAccentColor,
                              shape: RoundedRectangleBorder(
                                borderRadius: BorderRadius.circular(8),
                              ),
                              tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                              padding: const EdgeInsets.symmetric(
                                horizontal: 18,
                              ),
                              minimumSize: const Size(0, 38),
                            ),
                            child: saving
                                ? SizedBox(
                                    width: 16,
                                    height: 16,
                                    child: CircularProgressIndicator(
                                      strokeWidth: 2,
                                      color: onAccentColor,
                                    ),
                                  )
                                : Text(
                                    confirmLabel,
                                    style: const TextStyle(
                                      fontWeight: FontWeight.w600,
                                    ),
                                  ),
                          ),
                        ),
                      ],
                    ),
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }
}

class _FloatingCircleIconButton extends StatelessWidget {
  const _FloatingCircleIconButton({
    required this.buttonKey,
    required this.tooltip,
    required this.icon,
    required this.color,
    required this.onPressed,
  });

  final Key buttonKey;
  final String tooltip;
  final IconData icon;
  final Color color;
  final VoidCallback? onPressed;

  @override
  Widget build(BuildContext context) {
    return Container(
      decoration: BoxDecoration(
        color: Colors.black.withValues(alpha: 0.52),
        shape: BoxShape.circle,
        border: Border.all(color: Colors.white.withValues(alpha: 0.14)),
      ),
      child: IconButton(
        key: buttonKey,
        tooltip: tooltip,
        onPressed: onPressed,
        constraints: const BoxConstraints(minWidth: 38, minHeight: 38),
        padding: EdgeInsets.zero,
        icon: Icon(icon, size: 20, color: color),
      ),
    );
  }
}

class _ColorSwatchButton extends StatelessWidget {
  const _ColorSwatchButton({
    required this.colorValue,
    required this.selected,
    required this.onTap,
  });

  final int colorValue;
  final bool selected;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final swatch = Color(colorValue);
    return GestureDetector(
      key: ValueKey('markup-color-${colorValue.toRadixString(16)}'),
      behavior: HitTestBehavior.opaque,
      onTap: onTap,
      child: SizedBox(
        width: 36,
        height: 36,
        child: Center(
          child: AnimatedContainer(
            duration: const Duration(milliseconds: 120),
            width: selected ? 26 : 20,
            height: selected ? 26 : 20,
            decoration: BoxDecoration(
              color: swatch,
              shape: BoxShape.circle,
              border: Border.all(
                color: selected
                    ? Colors.white
                    : Colors.white.withValues(alpha: 0.78),
                width: selected ? 3.0 : 1.5,
              ),
              boxShadow: <BoxShadow>[
                BoxShadow(
                  color: Colors.black.withValues(alpha: selected ? 0.45 : 0.28),
                  blurRadius: selected ? 5 : 3,
                ),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

class _MosaicSizeButton extends StatelessWidget {
  const _MosaicSizeButton({
    required this.index,
    required this.selected,
    required this.accent,
    required this.onTap,
  });

  final int index;
  final bool selected;
  final Color accent;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final dotSize = switch (index) {
      0 => 9.0,
      1 => 14.0,
      _ => 19.0,
    };
    return GestureDetector(
      key: ValueKey('markup-mosaic-size-$index'),
      behavior: HitTestBehavior.opaque,
      onTap: onTap,
      child: SizedBox(
        width: 36,
        height: 34,
        child: Center(
          child: AnimatedContainer(
            duration: const Duration(milliseconds: 120),
            width: dotSize,
            height: dotSize,
            decoration: BoxDecoration(
              color: selected ? accent : Colors.white.withValues(alpha: 0.72),
              shape: BoxShape.circle,
              border: selected
                  ? Border.all(color: Colors.white, width: 1.8)
                  : null,
            ),
          ),
        ),
      ),
    );
  }
}

class _ToolButton extends StatelessWidget {
  const _ToolButton({
    required this.buttonKey,
    required this.icon,
    required this.tooltip,
    required this.selected,
    required this.accent,
    required this.onTap,
    this.showActiveDot = false,
  });

  final Key buttonKey;
  final IconData icon;
  final String tooltip;
  final bool selected;
  final bool showActiveDot;
  final Color accent;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final iconColor = selected
        ? accent
        : showActiveDot
        ? accent
        : Colors.white.withValues(alpha: 0.9);
    return Tooltip(
      message: tooltip,
      child: InkResponse(
        key: buttonKey,
        radius: 22,
        onTap: onTap,
        child: SizedBox(
          width: 36,
          height: 44,
          child: Center(
            child: SizedBox(
              width: 36,
              height: 36,
              child: Stack(
                alignment: Alignment.center,
                children: [
                  Icon(icon, size: 23, color: iconColor),
                  if (showActiveDot)
                    Positioned(
                      top: 5,
                      right: 4,
                      child: Container(
                        width: 5,
                        height: 5,
                        decoration: BoxDecoration(
                          color: accent,
                          shape: BoxShape.circle,
                        ),
                      ),
                    ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }
}
