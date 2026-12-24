import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';

/// Returns the icon representing [item]'s kind (Dev Preview, external browser,
/// git diff, image, markdown document, or code/text).
IconData terminalFloatingItemIcon(TerminalFloatingItem item) {
  if (item.isDevPreview || item.isBrowser) {
    return Icons.language_rounded;
  }
  if (item.isDiff) {
    return Icons.difference_rounded;
  }
  return switch (terminalFileKind(item.title)) {
    TerminalFileKind.image => Icons.image_outlined,
    TerminalFileKind.video => Icons.movie_outlined,
    TerminalFileKind.markdown => Icons.description_outlined,
    TerminalFileKind.text => Icons.code_rounded,
  };
}

class PipPreviewBody extends StatelessWidget {
  const PipPreviewBody({
    required this.item,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final TerminalFloatingItem item;
  final AppPalette palette;
  final Brightness brightness;

  Widget _placeholder(IconData icon) {
    return Center(
      child: Icon(
        icon,
        size: 28,
        color: palette.accentFor(brightness).withValues(alpha: 0.55),
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);

    final imageBytes = item.cachedImageBytes;
    if (imageBytes != null) {
      return Image.memory(
        imageBytes,
        fit: BoxFit.cover,
        width: double.infinity,
        height: double.infinity,
        errorBuilder: (_, _, _) => _placeholder(Icons.image_outlined),
      );
    }

    if (item.isDevPreview || item.isBrowser) {
      return _placeholder(terminalFloatingItemIcon(item));
    }

    if (item.isDiff) {
      return DiffPipThumbnail(
        item: item,
        palette: palette,
        brightness: brightness,
      );
    }

    if (item.cachedVideoPath != null ||
        terminalFileKind(item.title) == TerminalFileKind.video) {
      return VideoPipThumbnail(palette: palette, brightness: brightness);
    }

    final text = item.cachedText;
    if (text == null || text.trim().isEmpty) {
      return _placeholder(terminalFloatingItemIcon(item));
    }
    final isMarkdown =
        terminalFileKind(item.title) == TerminalFileKind.markdown;
    final lines = text.split('\n').take(9).toList(growable: false);
    return ClipRect(
      child: Padding(
        padding: const EdgeInsets.fromLTRB(6, 28, 6, 24),
        child: SingleChildScrollView(
          physics: const NeverScrollableScrollPhysics(),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            mainAxisSize: MainAxisSize.min,
            children: [
              for (final line in lines)
                Text(
                  line.isEmpty ? ' ' : line,
                  maxLines: 1,
                  softWrap: false,
                  overflow: TextOverflow.clip,
                  style: TextStyle(
                    fontFamily: isMarkdown ? null : kMonospaceFontFamily,
                    fontFamilyFallback: isMarkdown
                        ? null
                        : kMonospaceFontFallback,
                    fontSize: 7.5,
                    height: 1.35,
                    fontWeight: isMarkdown && line.trimLeft().startsWith('#')
                        ? FontWeight.w700
                        : FontWeight.w400,
                    color: isMarkdown && line.trimLeft().startsWith('#')
                        ? foreground
                        : muted,
                  ),
                ),
            ],
          ),
        ),
      ),
    );
  }
}

class VideoPipThumbnail extends StatelessWidget {
  const VideoPipThumbnail({
    required this.palette,
    required this.brightness,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final accent = palette.accentFor(brightness);
    return ColoredBox(
      color: palette.canvasFor(brightness),
      child: Stack(
        fit: StackFit.expand,
        children: [
          Center(
            child: Container(
              width: 38,
              height: 38,
              decoration: BoxDecoration(
                color: accent.withValues(alpha: dark ? 0.24 : 0.16),
                shape: BoxShape.circle,
                border: Border.all(
                  color: accent.withValues(alpha: 0.55),
                  width: 1.2,
                ),
              ),
              alignment: Alignment.center,
              child: Icon(
                Icons.play_arrow_rounded,
                size: 22,
                color: accent,
              ),
            ),
          ),
          Positioned(
            top: 6,
            right: 6,
            child: Container(
              padding: const EdgeInsets.symmetric(horizontal: 4, vertical: 1.5),
              decoration: BoxDecoration(
                color: accent.withValues(alpha: dark ? 0.28 : 0.16),
                borderRadius: BorderRadius.circular(4),
                border: Border.all(
                  color: accent.withValues(alpha: 0.55),
                  width: 0.75,
                ),
              ),
              child: Text(
                'VIDEO',
                style: TextStyle(
                  color: accent,
                  fontSize: 6.5,
                  fontWeight: FontWeight.w700,
                  height: 1.0,
                  letterSpacing: 0.3,
                  decoration: TextDecoration.none,
                ),
              ),
            ),
          ),
        ],
      ),
    );
  }
}

class DiffKindBadge extends StatelessWidget {
  const DiffKindBadge({
    required this.staged,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final bool staged;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final tint = staged ? palette.success : palette.accentFor(brightness);
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 4, vertical: 1.5),
      decoration: BoxDecoration(
        color: tint.withValues(alpha: dark ? 0.28 : 0.16),
        borderRadius: BorderRadius.circular(4),
        border: Border.all(color: tint.withValues(alpha: 0.55), width: 0.75),
      ),
      child: Text(
        staged ? 'STAGED' : 'DIFF',
        style: TextStyle(
          color: tint,
          fontSize: 6.5,
          fontWeight: FontWeight.w700,
          height: 1.0,
          letterSpacing: 0.3,
          decoration: TextDecoration.none,
        ),
      ),
    );
  }
}

class DiffPipThumbnail extends StatelessWidget {
  const DiffPipThumbnail({
    required this.item,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final TerminalFloatingItem item;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final text = item.cachedText;
    if (text == null || text.trim().isEmpty) {
      final tint = item.diffStaged
          ? palette.success
          : palette.accentFor(brightness);
      return Center(
        child: Icon(
          terminalFloatingItemIcon(item),
          size: 28,
          color: tint.withValues(alpha: 0.6),
        ),
      );
    }
    final muted = palette.mutedForegroundFor(brightness);
    final danger = palette.dangerFor(brightness);
    final accent = palette.accentFor(brightness);
    final lines = text.split('\n').take(9).toList(growable: false);
    return ClipRect(
      child: Padding(
        padding: const EdgeInsets.fromLTRB(5, 28, 5, 24),
        child: SingleChildScrollView(
          physics: const NeverScrollableScrollPhysics(),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            mainAxisSize: MainAxisSize.min,
            children: [
              for (final line in lines)
                Container(
                  padding: const EdgeInsets.symmetric(horizontal: 2),
                  color: _lineBackground(line, danger, accent),
                  child: Text(
                    line.isEmpty ? ' ' : line,
                    maxLines: 1,
                    softWrap: false,
                    overflow: TextOverflow.clip,
                    style: TextStyle(
                      fontFamily: kMonospaceFontFamily,
                      fontFamilyFallback: kMonospaceFontFallback,
                      fontSize: 7.0,
                      height: 1.35,
                      color: _lineForeground(line, muted, danger, accent),
                    ),
                  ),
                ),
            ],
          ),
        ),
      ),
    );
  }

  Color? _lineBackground(String line, Color danger, Color accent) {
    if (line.startsWith('+') && !line.startsWith('+++')) {
      return palette.success.withValues(alpha: 0.18);
    }
    if (line.startsWith('-') && !line.startsWith('---')) {
      return danger.withValues(alpha: 0.18);
    }
    if (line.startsWith('@@')) {
      return accent.withValues(alpha: 0.14);
    }
    return null;
  }

  Color _lineForeground(String line, Color muted, Color danger, Color accent) {
    if (line.startsWith('+') && !line.startsWith('+++')) {
      return palette.success;
    }
    if (line.startsWith('-') && !line.startsWith('---')) {
      return danger;
    }
    if (line.startsWith('@@')) {
      return accent;
    }
    return muted;
  }
}

class FloatingCommentCountBadge extends StatelessWidget {
  const FloatingCommentCountBadge({
    required this.count,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final int count;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final accent = palette.accentFor(brightness);
    final onAccent = palette.onAccentFor(brightness);
    final surface = palette.panelElevatedFor(brightness);
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 4.5, vertical: 1.5),
      decoration: BoxDecoration(
        color: accent,
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: surface, width: 1),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          Icon(Icons.chat_bubble_outline_rounded, size: 8.5, color: onAccent),
          const SizedBox(width: 2.5),
          Text(
            '$count',
            style: TextStyle(
              color: onAccent,
              fontSize: 8.5,
              fontWeight: FontWeight.w800,
              height: 1.0,
              decoration: TextDecoration.none,
            ),
          ),
        ],
      ),
    );
  }
}
