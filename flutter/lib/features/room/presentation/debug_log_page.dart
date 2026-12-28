import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';

/// Full-screen viewer for rotated tunnel debug log files.
class DebugLogPage extends StatefulWidget {
  const DebugLogPage({
    required this.store,
    required this.palette,
    this.clock = DateTime.now,
    super.key,
  });

  final DebugLogStore store;
  final AppPalette palette;
  final DateTime Function() clock;

  @override
  State<DebugLogPage> createState() => _DebugLogPageState();
}

class _DebugLogPageState extends State<DebugLogPage> {
  final TextEditingController _filterController = TextEditingController();
  int _selectedIndex = 0;

  @override
  void initState() {
    super.initState();
    _filterController.addListener(_onFilterChanged);
    unawaited(widget.store.refresh());
  }

  @override
  void dispose() {
    _filterController.removeListener(_onFilterChanged);
    _filterController.dispose();
    super.dispose();
  }

  void _onFilterChanged() {
    setState(() {});
  }

  Future<void> _copyActiveFile(DebugLogFile file) async {
    await Clipboard.setData(ClipboardData(text: file.content));
    if (!mounted) return;
    showTunnToast(context, 'Copied ${file.name}');
  }

  Future<void> _confirmClear() async {
    final confirmed = await showDialog<bool>(
      context: context,
      builder: (dialogContext) => AlertDialog(
        title: const Text('Clear debug logs?'),
        content: const Text(
          'This removes all rotated log files from this device.',
        ),
        actions: [
          TextButton(
            key: const ValueKey('debug-log-clear-cancel'),
            onPressed: () => Navigator.of(dialogContext).pop(false),
            child: const Text('Cancel'),
          ),
          TextButton(
            key: const ValueKey('debug-log-clear-confirm'),
            onPressed: () => Navigator.of(dialogContext).pop(true),
            child: Text(
              'Clear',
              style: TextStyle(
                color: widget.palette.dangerFor(
                  Theme.of(dialogContext).brightness,
                ),
              ),
            ),
          ),
        ],
      ),
    );
    if (confirmed != true || !mounted) return;
    widget.store.clear();
    setState(() => _selectedIndex = 0);
    showTunnToast(context, 'Debug logs cleared');
  }

  String _formatUpdatedAgo(DateTime updatedAt) {
    final diff = widget.clock().difference(updatedAt);
    if (diff.inSeconds < 60) return 'just now';
    if (diff.inMinutes < 60) return '${diff.inMinutes}m ago';
    if (diff.inHours < 24) return '${diff.inHours}h ago';
    return '${diff.inDays}d ago';
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: widget.store,
      builder: (context, _) {
        final files = widget.store.files;
        final safeIndex = files.isEmpty
            ? 0
            : _selectedIndex.clamp(0, files.length - 1);
        final activeFile = files.isEmpty ? null : files[safeIndex];

        return Scaffold(
          appBar: AppBar(
            title: const Text('Debug log'),
            actions: [
              IconButton(
                key: const ValueKey('debug-log-refresh'),
                tooltip: 'Refresh logs',
                onPressed: () => unawaited(widget.store.refresh()),
                icon: const Icon(Icons.refresh, size: 20),
              ),
              IconButton(
                key: const ValueKey('debug-log-copy'),
                tooltip: 'Copy active log',
                onPressed: activeFile == null
                    ? null
                    : () => unawaited(_copyActiveFile(activeFile)),
                icon: const Icon(Icons.copy_rounded, size: 20),
              ),
              IconButton(
                key: const ValueKey('debug-log-clear'),
                tooltip: 'Clear logs',
                onPressed: files.isEmpty
                    ? null
                    : () => unawaited(_confirmClear()),
                icon: const Icon(Icons.delete_outline_rounded, size: 20),
              ),
            ],
          ),
          body: TunnBackdrop(
            palette: widget.palette,
            child: SafeArea(
              child: activeFile == null
                  ? _EmptyLogState(
                      enabled: widget.store.enabled,
                      palette: widget.palette,
                    )
                  : _LogViewerBody(
                      files: files,
                      selectedIndex: safeIndex,
                      activeFile: activeFile,
                      palette: widget.palette,
                      filterController: _filterController,
                      updatedLabel: _formatUpdatedAgo(activeFile.updatedAt),
                      onSelectFile: (index) =>
                          setState(() => _selectedIndex = index),
                    ),
            ),
          ),
        );
      },
    );
  }
}

class _LogViewerBody extends StatelessWidget {
  const _LogViewerBody({
    required this.files,
    required this.selectedIndex,
    required this.activeFile,
    required this.palette,
    required this.filterController,
    required this.updatedLabel,
    required this.onSelectFile,
  });

  final List<DebugLogFile> files;
  final int selectedIndex;
  final DebugLogFile activeFile;
  final AppPalette palette;
  final TextEditingController filterController;
  final String updatedLabel;
  final ValueChanged<int> onSelectFile;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final b = theme.brightness;
    final accent = palette.accentFor(b);
    final panel = palette.panelFor(b);
    final panelElevated = palette.panelElevatedFor(b);
    final border = palette.borderFor(b);
    final muted = palette.mutedForegroundFor(b);
    final fg = palette.foregroundFor(b);

    final query = filterController.text.trim();
    final lowerQuery = query.toLowerCase();
    final visibleLines = lowerQuery.isEmpty
        ? activeFile.lines
        : activeFile.lines
              .where((line) => line.toLowerCase().contains(lowerQuery))
              .toList(growable: false);

    final lineSummary = lowerQuery.isEmpty
        ? '${activeFile.lines.length} lines'
        : '${visibleLines.length} of ${activeFile.lines.length} lines';

    return Padding(
      padding: const EdgeInsets.fromLTRB(
        TunnSpace.lg,
        TunnSpace.sm,
        TunnSpace.lg,
        TunnSpace.lg,
      ),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          SingleChildScrollView(
            scrollDirection: Axis.horizontal,
            child: Row(
              spacing: TunnSpace.sm,
              children: [
                for (var i = 0; i < files.length; i++)
                  _FilePill(
                    key: ValueKey('debug-log-file-${files[i].name}'),
                    name: files[i].name,
                    selected: i == selectedIndex,
                    accent: accent,
                    panelElevated: panelElevated,
                    border: border,
                    muted: muted,
                    onTap: () => onSelectFile(i),
                  ),
              ],
            ),
          ),
          const SizedBox(height: TunnSpace.sm),
          Text(
            '${formatDebugLogSize(activeFile.sizeBytes)} · $lineSummary · Updated $updatedLabel',
            key: const ValueKey('debug-log-meta'),
            style: theme.textTheme.bodySmall?.copyWith(color: muted),
          ),
          const SizedBox(height: TunnSpace.md),
          TextField(
            key: const ValueKey('debug-log-filter'),
            controller: filterController,
            textInputAction: TextInputAction.search,
            style: theme.textTheme.bodyMedium?.copyWith(
              color: fg,
              fontFamily: kMonospaceFontFamily,
              fontFamilyFallback: kMonospaceFontFallback,
              fontSize: 13,
            ),
            decoration: InputDecoration(
              hintText: 'Filter logs…',
              isDense: true,
              contentPadding: const EdgeInsets.symmetric(
                horizontal: TunnSpace.md,
                vertical: 10,
              ),
              prefixIcon: Icon(Icons.search_rounded, size: 18, color: muted),
              prefixIconConstraints: const BoxConstraints(
                minWidth: 38,
                minHeight: 36,
              ),
              suffixIcon: query.isEmpty
                  ? null
                  : IconButton(
                      key: const ValueKey('debug-log-filter-clear'),
                      tooltip: 'Clear filter',
                      onPressed: filterController.clear,
                      icon: Icon(Icons.close_rounded, size: 18, color: muted),
                    ),
              suffixIconConstraints: const BoxConstraints(
                minWidth: 36,
                minHeight: 36,
              ),
            ),
          ),
          const SizedBox(height: TunnSpace.md),
          Expanded(
            child: DecoratedBox(
              decoration: BoxDecoration(
                color: panel,
                borderRadius: BorderRadius.circular(TunnRadius.control),
                border: Border.all(color: border),
              ),
              child: ClipRRect(
                borderRadius: BorderRadius.circular(TunnRadius.control),
                child: visibleLines.isEmpty
                    ? Center(
                        child: Padding(
                          padding: const EdgeInsets.all(TunnSpace.xl),
                          child: Text(
                            query.isEmpty
                                ? 'This log file is empty'
                                : 'No log lines matching "$query"',
                            key: const ValueKey('debug-log-no-matches'),
                            textAlign: TextAlign.center,
                            style: theme.textTheme.bodySmall?.copyWith(
                              color: muted,
                            ),
                          ),
                        ),
                      )
                    : SelectionArea(
                        child: ListView.separated(
                          key: const ValueKey('debug-log-list'),
                          padding: const EdgeInsets.symmetric(
                            horizontal: TunnSpace.md,
                            vertical: TunnSpace.sm,
                          ),
                          itemCount: visibleLines.length,
                          separatorBuilder: (_, _) => const SizedBox(height: 6),
                          itemBuilder: (context, index) => _LogLineRow(
                            line: visibleLines[index],
                            palette: palette,
                          ),
                        ),
                      ),
              ),
            ),
          ),
        ],
      ),
    );
  }
}

class _FilePill extends StatelessWidget {
  const _FilePill({
    required this.name,
    required this.selected,
    required this.accent,
    required this.panelElevated,
    required this.border,
    required this.muted,
    required this.onTap,
    super.key,
  });

  final String name;
  final bool selected;
  final Color accent;
  final Color panelElevated;
  final Color border;
  final Color muted;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final bg = selected ? accent.withValues(alpha: 0.14) : panelElevated;
    final stroke = selected ? accent.withValues(alpha: 0.5) : border;
    final textColor = selected ? accent : muted;

    return Semantics(
      selected: selected,
      button: true,
      child: Material(
        color: bg,
        shape: RoundedRectangleBorder(
          borderRadius: BorderRadius.circular(TunnRadius.pill),
          side: BorderSide(color: stroke),
        ),
        clipBehavior: Clip.antiAlias,
        child: InkWell(
          onTap: onTap,
          child: Padding(
            padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 7),
            child: Text(
              name,
              style: TextStyle(
                fontFamily: kMonospaceFontFamily,
                fontFamilyFallback: kMonospaceFontFallback,
                fontSize: 12,
                fontWeight: selected ? FontWeight.w600 : FontWeight.w400,
                color: textColor,
              ),
            ),
          ),
        ),
      ),
    );
  }
}

class _LogLineRow extends StatelessWidget {
  const _LogLineRow({required this.line, required this.palette});

  final String line;
  final AppPalette palette;

  static final RegExp _linePattern = RegExp(
    r'^(\d{2}:\d{2}:\d{2}\.\d{3})\s+(INF|DBG|WRN|ERR)\s+(.*)$',
  );

  static final RegExp _targetLinePattern = RegExp(
    r'^(\d{2}:\d{2}:\d{2}\.\d{3})\s+(\[[^\]]+\])\s+(.*)$',
  );

  @override
  Widget build(BuildContext context) {
    final b = Theme.of(context).brightness;
    final fg = palette.foregroundFor(b);
    final muted = palette.mutedForegroundFor(b);
    final subtle = palette.subtleForegroundFor(b);
    final accent = palette.accentFor(b);
    final warning = palette.warningFor(b);
    final danger = palette.dangerFor(b);

    const baseStyle = TextStyle(
      fontFamily: kMonospaceFontFamily,
      fontFamilyFallback: kMonospaceFontFallback,
      fontSize: 11.5,
      height: 1.45,
    );

    final match = _linePattern.firstMatch(line);
    if (match != null) {
      final timestamp = match.group(1)!;
      final level = match.group(2)!;
      final body = match.group(3)!;

      final isHighlight =
          body.startsWith('upgrade:') || body.startsWith('peer-relay:');

      final Color levelColor = switch (level) {
        'ERR' => danger,
        'WRN' => warning,
        'INF' => isHighlight ? accent : muted,
        _ => subtle,
      };

      final Color bodyColor = switch (level) {
        'ERR' => danger,
        'WRN' => warning,
        _ when isHighlight => accent,
        'DBG' => muted,
        _ => fg,
      };

      return Text.rich(
        TextSpan(
          style: baseStyle,
          children: [
            TextSpan(
              text: '$timestamp ',
              style: TextStyle(color: subtle),
            ),
            TextSpan(
              text: '$level ',
              style: TextStyle(color: levelColor, fontWeight: FontWeight.w600),
            ),
            TextSpan(
              text: body,
              style: TextStyle(color: bodyColor),
            ),
          ],
        ),
      );
    }

    final targetMatch = _targetLinePattern.firstMatch(line);
    if (targetMatch != null) {
      final timestamp = targetMatch.group(1)!;
      final target = targetMatch.group(2)!;
      final body = targetMatch.group(3)!;

      final isWarn =
          body.contains('rejected') ||
          body.contains('failed') ||
          body.contains('downgraded');
      final isHighlight =
          !isWarn &&
          (body.startsWith('upgrade:') ||
              body.startsWith('upgraded ') ||
              body.startsWith('peer-relay:'));

      final Color bodyColor = isWarn
          ? warning
          : isHighlight
          ? accent
          : fg;

      return Text.rich(
        TextSpan(
          style: baseStyle,
          children: [
            TextSpan(
              text: '$timestamp ',
              style: TextStyle(color: subtle),
            ),
            TextSpan(
              text: '$target ',
              style: TextStyle(color: muted, fontWeight: FontWeight.w600),
            ),
            TextSpan(
              text: body,
              style: TextStyle(color: bodyColor),
            ),
          ],
        ),
      );
    }

    return Text(line, style: baseStyle.copyWith(color: fg));
  }
}

class _EmptyLogState extends StatelessWidget {
  const _EmptyLogState({required this.enabled, required this.palette});

  final bool enabled;
  final AppPalette palette;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final b = theme.brightness;
    final muted = palette.mutedForegroundFor(b);

    return Center(
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.xl),
        child: Column(
          key: const ValueKey('debug-log-empty-state'),
          mainAxisSize: MainAxisSize.min,
          children: [
            TunnIconWell.icon(Icons.article_outlined, size: 48),
            const SizedBox(height: TunnSpace.md),
            Text('No debug logs yet', style: theme.textTheme.titleMedium),
            const SizedBox(height: TunnSpace.xs),
            Text(
              enabled
                  ? 'Tunnel connection, hole-punch, and route upgrade events will appear here.'
                  : 'Enable debug logging in Network diagnostics to capture tunnel diagnostics.',
              textAlign: TextAlign.center,
              style: theme.textTheme.bodySmall?.copyWith(color: muted),
            ),
          ],
        ),
      ),
    );
  }
}
