import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';

/// Compact line-gutter badge showing how many inline comments are attached to
/// a single code or diff line.
class TerminalInlineLineCommentBadge extends StatelessWidget {
  const TerminalInlineLineCommentBadge({
    required this.count,
    required this.accent,
    required this.onAccent,
    super.key,
  });

  final int count;
  final Color accent;
  final Color onAccent;

  @override
  Widget build(BuildContext context) {
    return Container(
      padding: EdgeInsets.symmetric(horizontal: count > 1 ? 4 : 3, vertical: 1),
      decoration: BoxDecoration(
        color: accent,
        borderRadius: BorderRadius.circular(6),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          Icon(Icons.chat_bubble_outline_rounded, size: 8.5, color: onAccent),
          if (count > 1) ...[
            const SizedBox(width: 2),
            Text(
              '$count',
              style: TextStyle(
                color: onAccent,
                fontSize: 8,
                fontWeight: FontWeight.w800,
                height: 1.0,
              ),
            ),
          ],
        ],
      ),
    );
  }
}

/// Monospace text style shared across the file viewer's code and diff views.
TextStyle terminalViewerMonoStyle(
  Color color,
  double size, {
  bool tabularFigures = false,
  FontWeight? fontWeight,
}) => TextStyle(
  color: color,
  fontFamily: kMonospaceFontFamily,
  fontFamilyFallback: kMonospaceFontFallback,
  fontSize: size,
  fontWeight: fontWeight,
  fontFeatures: tabularFigures
      ? const <FontFeature>[FontFeature.tabularFigures()]
      : null,
  height: 1.35,
);

/// Estimates the rendered horizontal width of a monospace [line] given an
/// approximate single-column [charWidth].
double estimateTerminalViewerLineWidth(String line, double charWidth) {
  var units = 0;
  for (var i = 0; i < line.length; i++) {
    final codeUnit = line.codeUnitAt(i);
    if (codeUnit == 0x09) {
      units += 4;
    } else if (codeUnit > 0x7F) {
      units += 2;
    } else {
      units += 1;
    }
  }
  return units * charWidth;
}

/// Formats a byte count into a short human-readable string (`B`, `KB`, `MB`,
/// `GB`, `TB`).
String humanReadableFileSize(int bytes) {
  if (bytes < 1000) {
    return '$bytes B';
  }
  const units = ['KB', 'MB', 'GB', 'TB'];
  var value = bytes / 1000;
  var unit = 0;
  while (value >= 1000 && unit < units.length - 1) {
    value /= 1000;
    unit += 1;
  }
  return '${value < 10 ? value.toStringAsFixed(1) : value.round()} ${units[unit]}';
}

/// Confirmation card shown before manually downloading a video larger than the
/// auto-preview threshold.
class TerminalVideoConfirmCard extends StatelessWidget {
  const TerminalVideoConfirmCard({
    required this.palette,
    required this.brightness,
    required this.sizeBytes,
    required this.wasCancelled,
    required this.onDownload,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final int? sizeBytes;
  final bool wasCancelled;
  final VoidCallback onDownload;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final onAccent = palette.onAccentFor(brightness);
    final formattedSize = sizeBytes != null && sizeBytes! > 0
        ? humanReadableFileSize(sizeBytes!)
        : null;

    return ConstrainedBox(
      constraints: const BoxConstraints(maxWidth: 340),
      child: Container(
        padding: const EdgeInsets.all(24),
        decoration: BoxDecoration(
          color: palette.panelElevatedFor(brightness),
          borderRadius: BorderRadius.circular(14),
          border: Border.all(color: palette.hairlineFor(brightness)),
        ),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.movie_outlined, size: 40, color: accent),
            const SizedBox(height: 12),
            Text(
              wasCancelled
                  ? 'Download cancelled'
                  : (formattedSize ?? 'Video preview'),
              textAlign: TextAlign.center,
              style: TextStyle(
                color: foreground,
                fontSize: 15,
                fontWeight: FontWeight.w600,
              ),
            ),
            const SizedBox(height: 6),
            Text(
              wasCancelled
                  ? (formattedSize != null
                        ? '$formattedSize · Download to preview this video'
                        : 'Download to preview this video')
                  : 'Video exceeds 16 MB auto-preview limit',
              textAlign: TextAlign.center,
              style: TextStyle(color: muted, fontSize: 12.5, height: 1.35),
            ),
            const SizedBox(height: 18),
            FilledButton.icon(
              key: const ValueKey('terminal-file-viewer-video-download'),
              style: FilledButton.styleFrom(
                backgroundColor: accent,
                foregroundColor: onAccent,
                padding: const EdgeInsets.symmetric(
                  horizontal: 18,
                  vertical: 11,
                ),
              ),
              onPressed: onDownload,
              icon: const Icon(Icons.download_rounded, size: 18),
              label: const Text('Download & preview'),
            ),
          ],
        ),
      ),
    );
  }
}

/// Progress card shown while a remote video file is downloading over SFTP.
class TerminalVideoDownloadingCard extends StatelessWidget {
  const TerminalVideoDownloadingCard({
    required this.palette,
    required this.brightness,
    required this.bytesRead,
    required this.totalBytes,
    required this.onCancel,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final int bytesRead;
  final int? totalBytes;
  final VoidCallback onCancel;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final total = totalBytes;
    final hasTotal = total != null && total > 0;
    final fraction = hasTotal ? (bytesRead / total).clamp(0.0, 1.0) : null;

    final String progressLabel;
    if (hasTotal) {
      final percent = (fraction! * 100).round();
      progressLabel =
          '${humanReadableFileSize(bytesRead)} / ${humanReadableFileSize(total)} · $percent%';
    } else if (bytesRead > 0) {
      progressLabel = '${humanReadableFileSize(bytesRead)} downloaded';
    } else {
      progressLabel = 'Starting download…';
    }

    return ConstrainedBox(
      constraints: const BoxConstraints(maxWidth: 340),
      child: Container(
        padding: const EdgeInsets.all(24),
        decoration: BoxDecoration(
          color: palette.panelElevatedFor(brightness),
          borderRadius: BorderRadius.circular(14),
          border: Border.all(color: hairline),
        ),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.movie_outlined, size: 36, color: accent),
            const SizedBox(height: 12),
            Text(
              'Downloading video…',
              textAlign: TextAlign.center,
              style: TextStyle(
                color: foreground,
                fontSize: 15,
                fontWeight: FontWeight.w600,
              ),
            ),
            const SizedBox(height: 14),
            ClipRRect(
              borderRadius: BorderRadius.circular(4),
              child: LinearProgressIndicator(
                value: fraction,
                minHeight: 6,
                color: accent,
                backgroundColor: hairline,
              ),
            ),
            const SizedBox(height: 10),
            Text(
              progressLabel,
              textAlign: TextAlign.center,
              style: TextStyle(
                color: muted,
                fontSize: 12.5,
                fontFeatures: const [FontFeature.tabularFigures()],
              ),
            ),
            const SizedBox(height: 16),
            OutlinedButton(
              key: const ValueKey('terminal-file-viewer-video-cancel'),
              style: OutlinedButton.styleFrom(
                foregroundColor: foreground,
                side: BorderSide(color: hairline),
                padding: const EdgeInsets.symmetric(
                  horizontal: 18,
                  vertical: 9,
                ),
              ),
              onPressed: onCancel,
              child: const Text('Cancel'),
            ),
          ],
        ),
      ),
    );
  }
}

/// Centered empty/error/binary/oversized file notice inside the file viewer.
class TerminalViewerNotice extends StatelessWidget {
  const TerminalViewerNotice({
    required this.palette,
    required this.brightness,
    required this.message,
    this.detail,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final String message;
  final String? detail;

  @override
  Widget build(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.all(32),
      child: Column(
        mainAxisSize: MainAxisSize.min,
        children: [
          Icon(
            Icons.insert_drive_file_outlined,
            size: 40,
            color: palette.mutedForegroundFor(brightness),
          ),
          const SizedBox(height: 12),
          Text(
            message,
            textAlign: TextAlign.center,
            style: TextStyle(
              color: palette.foregroundFor(brightness),
              fontSize: 14,
              fontWeight: FontWeight.w600,
            ),
          ),
          if (detail != null) ...[
            const SizedBox(height: 4),
            Text(
              detail!,
              textAlign: TextAlign.center,
              style: TextStyle(
                color: palette.mutedForegroundFor(brightness),
                fontSize: 12,
              ),
            ),
          ],
        ],
      ),
    );
  }
}
