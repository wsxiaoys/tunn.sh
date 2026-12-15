import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';

/// Debug log controls card: opt-in switch and entry points into the debug log
/// viewer and dial recorder.
class DebugLogCard extends StatelessWidget {
  const DebugLogCard({
    required this.store,
    required this.palette,
    required this.onViewLogs,
    required this.onOpenDialRecorder,
    super.key,
  });

  final DebugLogStore store;
  final AppPalette palette;
  final VoidCallback onViewLogs;
  final VoidCallback onOpenDialRecorder;

  String _summaryLabel(List<DebugLogFile> files, int totalBytes) {
    if (files.isEmpty) {
      return 'No logs yet';
    }
    final count = files.length == 1 ? '1 file' : '${files.length} files';
    return '$count · ${formatDebugLogSize(totalBytes)}';
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final b = theme.brightness;
    final accent = palette.accentFor(b);
    final muted = theme.textTheme.bodySmall?.copyWith(
      color: scheme.onSurfaceVariant,
    );

    return ListenableBuilder(
      listenable: store,
      builder: (context, _) {
        final files = store.files;
        final summary = _summaryLabel(files, store.totalSizeBytes);
        return Card(
          key: const ValueKey('room-info-debug-log-card'),
          elevation: 0,
          color: scheme.surfaceContainerHighest,
          clipBehavior: Clip.antiAlias,
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              InkWell(
                onTap: () => store.setEnabled(!store.enabled),
                child: Padding(
                  padding: const EdgeInsets.fromLTRB(
                    TunnSpace.md,
                    TunnSpace.md,
                    TunnSpace.md,
                    TunnSpace.md,
                  ),
                  child: Row(
                    children: [
                      TunnIconWell.icon(
                        Icons.bug_report_outlined,
                        tint: store.enabled ? accent : null,
                      ),
                      const SizedBox(width: TunnSpace.md),
                      Expanded(
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            Text(
                              'Enable debug log',
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: TunnListRow.titleStyleOf(context),
                            ),
                            const SizedBox(height: 2),
                            Text(
                              'Capture tunnel diagnostics · auto-rotates 3 × 512 KB',
                              maxLines: 2,
                              overflow: TextOverflow.ellipsis,
                              style: muted,
                            ),
                          ],
                        ),
                      ),
                      const SizedBox(width: TunnSpace.sm),
                      Switch.adaptive(
                        key: const ValueKey('room-info-debug-log-switch'),
                        value: store.enabled,
                        activeThumbColor: accent,
                        activeTrackColor: accent.withValues(alpha: 0.45),
                        materialTapTargetSize: MaterialTapTargetSize.shrinkWrap,
                        onChanged: store.setEnabled,
                      ),
                    ],
                  ),
                ),
              ),
              Divider(height: 1, thickness: 1, color: scheme.outlineVariant),
              InkWell(
                key: const ValueKey('room-info-view-logs'),
                onTap: onViewLogs,
                child: Padding(
                  padding: const EdgeInsets.fromLTRB(
                    TunnSpace.md,
                    TunnSpace.md,
                    TunnSpace.xs,
                    TunnSpace.md,
                  ),
                  child: Row(
                    children: [
                      TunnIconWell.icon(Icons.article_outlined),
                      const SizedBox(width: TunnSpace.md),
                      Expanded(
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            Text(
                              'View logs',
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: TunnListRow.titleStyleOf(context),
                            ),
                            const SizedBox(height: 2),
                            Text(
                              summary,
                              key: const ValueKey(
                                'room-info-debug-log-summary',
                              ),
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: muted,
                            ),
                          ],
                        ),
                      ),
                      SizedBox.square(
                        dimension: tunnRowActionExtent,
                        child: Icon(
                          Icons.chevron_right_rounded,
                          size: 20,
                          color: scheme.onSurfaceVariant,
                        ),
                      ),
                    ],
                  ),
                ),
              ),
              Divider(height: 1, thickness: 1, color: scheme.outlineVariant),
              InkWell(
                key: const ValueKey('room-info-dial-recorder'),
                onTap: onOpenDialRecorder,
                child: Padding(
                  padding: const EdgeInsets.fromLTRB(
                    TunnSpace.md,
                    TunnSpace.md,
                    TunnSpace.xs,
                    TunnSpace.md,
                  ),
                  child: Row(
                    children: [
                      TunnIconWell.icon(Icons.radar_outlined),
                      const SizedBox(width: TunnSpace.md),
                      Expanded(
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            Text(
                              'Network diagnostic',
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: TunnListRow.titleStyleOf(context),
                            ),
                            const SizedBox(height: 2),
                            Text(
                              'Run full network check & share logs',
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: muted,
                            ),
                          ],
                        ),
                      ),
                      SizedBox.square(
                        dimension: tunnRowActionExtent,
                        child: Icon(
                          Icons.chevron_right_rounded,
                          size: 20,
                          color: scheme.onSurfaceVariant,
                        ),
                      ),
                    ],
                  ),
                ),
              ),
            ],
          ),
        );
      },
    );
  }
}
