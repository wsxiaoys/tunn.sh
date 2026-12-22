import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/adaptive_modal_sheet.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_upload_controller.dart';

const Set<String> _editableImageExtensions = <String>{
  '.png',
  '.jpg',
  '.jpeg',
  '.webp',
  '.gif',
  '.heic',
  '.bmp',
};

/// Returns true when [fileName] has a raster image extension that can be opened
/// in the terminal image markup editor.
bool isUploadImageFileName(String fileName) {
  final lower = fileName.toLowerCase();
  for (final ext in _editableImageExtensions) {
    if (lower.endsWith(ext)) {
      return true;
    }
  }
  return false;
}

/// Formats a byte count for display: `532 B`, `1.4 MB`, `2.1 GB`.
String formatUploadSize(int bytes) {
  if (bytes < 1024) {
    return '$bytes B';
  }
  const units = ['KB', 'MB', 'GB', 'TB'];
  var value = bytes.toDouble();
  var unit = -1;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit += 1;
  }
  return '${value.toStringAsFixed(value >= 100 ? 0 : 1)} ${units[unit]}';
}

/// Shows the confirm → progress → result flow for one upload batch.
///
/// The sheet drives [controller]; nothing uploads until the user confirms.
/// On success, the shell-quoted remote paths are automatically passed to
/// [onInsert] and the sheet closes. On failure or cancellation the sheet stays
/// open so the user can inspect the error or copy/insert any already-uploaded
/// paths.
Future<void> showTerminalUploadSheet({
  required BuildContext context,
  required TerminalUploadController controller,
  required ValueChanged<String> onInsert,
}) {
  return showTunnAdaptiveSheet<void>(
    context: context,
    isDismissible: false,
    enableDrag: false,
    builder: (context) =>
        TerminalUploadSheet(controller: controller, onInsert: onInsert),
  );
}

class TerminalUploadSheet extends StatefulWidget {
  const TerminalUploadSheet({
    required this.controller,
    required this.onInsert,
    super.key,
  });

  final TerminalUploadController controller;
  final ValueChanged<String> onInsert;

  @override
  State<TerminalUploadSheet> createState() => _TerminalUploadSheetState();
}

class _TerminalUploadSheetState extends State<TerminalUploadSheet> {
  bool _autoInserted = false;

  @override
  void initState() {
    super.initState();
    widget.controller.addListener(_handleControllerChanged);
    if (widget.controller.phase == TerminalUploadPhase.success) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          _handleControllerChanged();
        }
      });
    }
  }

  @override
  void didUpdateWidget(TerminalUploadSheet oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.controller != widget.controller) {
      oldWidget.controller.removeListener(_handleControllerChanged);
      _autoInserted = false;
      widget.controller.addListener(_handleControllerChanged);
      if (widget.controller.phase == TerminalUploadPhase.success) {
        WidgetsBinding.instance.addPostFrameCallback((_) {
          if (mounted) {
            _handleControllerChanged();
          }
        });
      }
    }
  }

  @override
  void dispose() {
    widget.controller.removeListener(_handleControllerChanged);
    super.dispose();
  }

  void _handleControllerChanged() {
    if (widget.controller.phase != TerminalUploadPhase.success ||
        _autoInserted) {
      return;
    }
    _autoInserted = true;
    final paths = widget.controller.quotedPathsForInsertion;
    if (paths.isNotEmpty) {
      widget.onInsert(paths);
    }
    if (!mounted) {
      return;
    }
    final navigator = Navigator.maybeOf(context);
    if (navigator != null && navigator.canPop()) {
      navigator.pop();
    }
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final controller = widget.controller;
    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        final activeUploadIndex =
            controller.phase == TerminalUploadPhase.uploading
            ? controller.items.indexWhere((item) => !item.done)
            : -1;
        return SafeArea(
          // The modal sheet's surface bleeds behind the home indicator, so the
          // content insets its own bottom to keep the action row clear of it.
          top: false,
          child: Padding(
            padding: const EdgeInsets.fromLTRB(16, 12, 16, 16),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                Text(_title, style: theme.textTheme.titleMedium),
                const SizedBox(height: 8),
                if (controller.phase == TerminalUploadPhase.connecting) ...[
                  const LinearProgressIndicator(
                    key: ValueKey('terminal-upload-connecting-progress'),
                  ),
                  const SizedBox(height: 8),
                ],
                if (controller.destination != null) ...[
                  Text(
                    controller.destination!,
                    style: theme.textTheme.bodySmall?.copyWith(
                      fontFamily: kMonospaceFontFamily,
                      fontFamilyFallback: kMonospaceFontFallback,
                    ),
                  ),
                  const SizedBox(height: 8),
                ],
                Flexible(
                  child: ListView(
                    shrinkWrap: true,
                    children: [
                      for (var i = 0; i < controller.items.length; i++)
                        _UploadItemTile(
                          item: controller.items[i],
                          phase: controller.phase,
                          isActive: i == activeUploadIndex,
                        ),
                    ],
                  ),
                ),
                if (controller.phase == TerminalUploadPhase.failed) ...[
                  const SizedBox(height: 8),
                  Text(
                    'Upload failed. Nothing was inserted; already-uploaded '
                    'files stay on the server.',
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: theme.colorScheme.error,
                    ),
                  ),
                ],
                const SizedBox(height: 12),
                _buildActions(context),
              ],
            ),
          ),
        );
      },
    );
  }

  String get _title {
    return switch (widget.controller.phase) {
      TerminalUploadPhase.confirming => 'Upload to server',
      TerminalUploadPhase.connecting => 'Connecting…',
      TerminalUploadPhase.uploading => 'Uploading…',
      TerminalUploadPhase.success => 'Uploaded',
      TerminalUploadPhase.failed => 'Upload failed',
      TerminalUploadPhase.cancelled => 'Upload cancelled',
    };
  }

  Widget _buildActions(BuildContext context) {
    final controller = widget.controller;
    switch (controller.phase) {
      case TerminalUploadPhase.confirming:
        return Row(
          children: [
            TextButton(
              onPressed: () => Navigator.of(context).pop(),
              child: const Text('Cancel'),
            ),
            const Spacer(),
            FilledButton.icon(
              onPressed: controller.uploadAll,
              icon: const Icon(Icons.upload_rounded),
              label: const Text('Upload'),
            ),
          ],
        );
      case TerminalUploadPhase.connecting:
      case TerminalUploadPhase.uploading:
        return Row(
          children: [
            const Spacer(),
            TextButton(
              onPressed: controller.cancel,
              child: const Text('Cancel'),
            ),
          ],
        );
      case TerminalUploadPhase.success:
      case TerminalUploadPhase.cancelled:
      case TerminalUploadPhase.failed:
        final paths = controller.quotedPathsForInsertion;
        return Row(
          children: [
            TextButton(
              onPressed: () => Navigator.of(context).pop(),
              child: const Text('Close'),
            ),
            const Spacer(),
            if (paths.isNotEmpty) ...[
              IconButton(
                tooltip: 'Copy paths',
                icon: const Icon(Icons.copy_rounded),
                onPressed: () {
                  unawaited(Clipboard.setData(ClipboardData(text: paths)));
                  showTunnToast(context, 'Remote paths copied.');
                },
              ),
              const SizedBox(width: 6),
              FilledButton.icon(
                onPressed: () {
                  widget.onInsert(paths);
                  Navigator.of(context).pop();
                },
                icon: const Icon(Icons.keyboard_return_rounded),
                label: const Text('Insert path'),
              ),
            ],
          ],
        );
    }
  }
}

class _UploadItemTile extends StatelessWidget {
  const _UploadItemTile({
    required this.item,
    required this.phase,
    required this.isActive,
  });

  final TerminalUploadItem item;
  final TerminalUploadPhase phase;
  final bool isActive;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final isQueued =
        phase == TerminalUploadPhase.uploading && !item.done && !isActive;
    final subtitle = item.done
        ? item.remotePath ?? formatUploadSize(item.file.size)
        : isQueued
        ? 'Queued'
        : '${formatUploadSize(item.bytesSent)} of '
              '${formatUploadSize(item.file.size)}';
    return Padding(
      padding: const EdgeInsets.symmetric(vertical: 4),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          Row(
            children: [
              Icon(
                item.done
                    ? Icons.check_circle_rounded
                    : isQueued
                    ? Icons.schedule_rounded
                    : Icons.insert_drive_file_outlined,
                size: 18,
                color: item.done
                    ? theme.colorScheme.primary
                    : theme.colorScheme.onSurfaceVariant,
              ),
              const SizedBox(width: 8),
              Expanded(
                child: Text(
                  item.file.name,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                ),
              ),
              Text(
                formatUploadSize(item.file.size),
                style: theme.textTheme.bodySmall,
              ),
            ],
          ),
          if (phase == TerminalUploadPhase.uploading &&
              isActive &&
              !item.done) ...[
            const SizedBox(height: 4),
            LinearProgressIndicator(value: item.fraction),
          ],
          if (item.done ||
              (phase != TerminalUploadPhase.confirming &&
                  phase != TerminalUploadPhase.connecting))
            Padding(
              padding: const EdgeInsets.only(left: 26, top: 2),
              child: Text(
                subtitle,
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                style: theme.textTheme.bodySmall?.copyWith(
                  fontFamily: isQueued ? null : kMonospaceFontFamily,
                  fontFamilyFallback: isQueued ? null : kMonospaceFontFallback,
                  color: isQueued ? theme.colorScheme.onSurfaceVariant : null,
                ),
              ),
            ),
        ],
      ),
    );
  }
}
