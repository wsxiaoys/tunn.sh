import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_file_path_resolver.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';

/// What the user chose in [TerminalFileSheet].
enum TerminalFileActionKind { open, openFolder, copy }

class TerminalFileSheetResult {
  const TerminalFileSheetResult({
    required this.kind,
    required this.path,
    this.isDirectory = false,
  });

  final TerminalFileActionKind kind;
  final String path;
  final bool isDirectory;
}

typedef TerminalFileResolutionOutcome = ({
  ResolvedTerminalFile? resolved,
  Object? error,
});

/// Compact confirmation shown when a terminal tap lands on a remote file or
/// directory. Supports both an already-resolved entry and a pending OSC 8
/// `file://` resolution so the sheet opens immediately while `stat` runs.
class TerminalFileSheet extends StatefulWidget {
  const TerminalFileSheet({
    this.resolved,
    this.initialTarget,
    this.initialPath,
    this.initialDisplayPath,
    this.resolution,
    super.key,
  }) : assert(
         resolved != null ||
             (initialTarget != null &&
                 initialPath != null &&
                 initialDisplayPath != null &&
                 resolution != null),
       );

  final ResolvedTerminalFile? resolved;
  final TerminalFilePathTarget? initialTarget;
  final String? initialPath;
  final String? initialDisplayPath;
  final Future<TerminalFileResolutionOutcome>? resolution;

  @override
  State<TerminalFileSheet> createState() => _TerminalFileSheetState();
}

class _TerminalFileSheetState extends State<TerminalFileSheet> {
  ResolvedTerminalFile? _resolved;
  bool _pending = false;
  String? _statusMessage;

  @override
  void initState() {
    super.initState();
    _resolved = widget.resolved;
    final resolution = widget.resolution;
    if (_resolved == null && resolution != null) {
      _pending = true;
      unawaited(
        resolution.then(
          (outcome) {
            if (!mounted) {
              return;
            }
            setState(() {
              _pending = false;
              _resolved = outcome.resolved;
              if (outcome.error != null) {
                _statusMessage = 'Could not inspect file';
              } else if (outcome.resolved == null) {
                _statusMessage = 'File not found on node';
              }
            });
          },
          onError: (Object _, StackTrace _) {
            if (!mounted) {
              return;
            }
            setState(() {
              _pending = false;
              _resolved = null;
              _statusMessage = 'Could not inspect file';
            });
          },
        ),
      );
    }
  }

  IconData _iconFor(String name, {required bool isDirectory}) {
    if (isDirectory) {
      return Icons.folder_rounded;
    }
    return switch (terminalFileKind(name)) {
      TerminalFileKind.image => Icons.image_outlined,
      TerminalFileKind.video => Icons.movie_outlined,
      TerminalFileKind.markdown => Icons.description_outlined,
      TerminalFileKind.text => Icons.insert_drive_file_outlined,
    };
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final resolved = _resolved;
    final currentPath = resolved?.entry.path ?? widget.initialPath!;
    final currentDisplayPath =
        resolved?.displayPath ?? widget.initialDisplayPath!;
    final currentLine = resolved?.line ?? widget.initialTarget?.line;
    final isDirectory = resolved?.entry.isDirectory ?? false;
    final name = baseName(currentPath);
    final pathLabel = currentLine != null
        ? '$currentDisplayPath:$currentLine'
        : currentDisplayPath;
    final compactStyle = OutlinedButton.styleFrom(
      padding: const EdgeInsets.symmetric(horizontal: 10),
      minimumSize: const Size(0, 40),
    );
    final compactPrimaryStyle = FilledButton.styleFrom(
      padding: const EdgeInsets.symmetric(horizontal: 12),
      minimumSize: const Size(0, 40),
    );
    return SafeArea(
      child: Padding(
        padding: const EdgeInsets.fromLTRB(20, 8, 20, 20),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Row(
              children: [
                Icon(_iconFor(name, isDirectory: isDirectory), size: 20),
                const SizedBox(width: 8),
                Expanded(
                  child: Text(
                    name,
                    style: theme.textTheme.titleMedium,
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                  ),
                ),
              ],
            ),
            const SizedBox(height: 8),
            Text(
              pathLabel,
              style: theme.textTheme.bodyMedium?.copyWith(
                fontFamily: kMonospaceFontFamily,
                fontFamilyFallback: kMonospaceFontFallback,
              ),
              maxLines: 3,
              overflow: TextOverflow.ellipsis,
            ),
            if (_statusMessage != null) ...[
              const SizedBox(height: 6),
              Text(
                _statusMessage!,
                style: theme.textTheme.bodySmall?.copyWith(
                  color: theme.hintColor,
                ),
              ),
            ],
            const SizedBox(height: 16),
            if (_pending)
              Row(
                children: [
                  OutlinedButton.icon(
                    onPressed: () => Navigator.of(context).pop(
                      TerminalFileSheetResult(
                        kind: TerminalFileActionKind.copy,
                        path: currentPath,
                      ),
                    ),
                    icon: const Icon(Icons.copy_outlined),
                    label: const Text('Copy'),
                  ),
                  const SizedBox(width: 12),
                  Expanded(
                    child: FilledButton.icon(
                      onPressed: null,
                      icon: const SizedBox(
                        width: 14,
                        height: 14,
                        child: CircularProgressIndicator(strokeWidth: 2),
                      ),
                      label: const Text(
                        'Checking…',
                        maxLines: 1,
                        softWrap: false,
                        overflow: TextOverflow.ellipsis,
                      ),
                    ),
                  ),
                ],
              )
            else if (resolved == null)
              Row(
                children: [
                  OutlinedButton.icon(
                    onPressed: () => Navigator.of(context).pop(
                      TerminalFileSheetResult(
                        kind: TerminalFileActionKind.copy,
                        path: currentPath,
                      ),
                    ),
                    icon: const Icon(Icons.copy_outlined),
                    label: const Text('Copy'),
                  ),
                  const SizedBox(width: 12),
                  const Expanded(
                    child: FilledButton(
                      onPressed: null,
                      child: Text(
                        'Unavailable',
                        maxLines: 1,
                        softWrap: false,
                        overflow: TextOverflow.ellipsis,
                      ),
                    ),
                  ),
                ],
              )
            else if (isDirectory)
              Row(
                children: [
                  OutlinedButton.icon(
                    onPressed: () => Navigator.of(context).pop(
                      TerminalFileSheetResult(
                        kind: TerminalFileActionKind.copy,
                        path: resolved.entry.path,
                        isDirectory: true,
                      ),
                    ),
                    icon: const Icon(Icons.copy_outlined),
                    label: const Text('Copy'),
                  ),
                  const SizedBox(width: 12),
                  Expanded(
                    child: FilledButton.icon(
                      onPressed: () => Navigator.of(context).pop(
                        TerminalFileSheetResult(
                          kind: TerminalFileActionKind.openFolder,
                          path: resolved.entry.path,
                          isDirectory: true,
                        ),
                      ),
                      icon: const Icon(Icons.folder_open_outlined),
                      label: const Text(
                        'Open folder',
                        maxLines: 1,
                        softWrap: false,
                        overflow: TextOverflow.ellipsis,
                      ),
                    ),
                  ),
                ],
              )
            else
              Row(
                children: [
                  OutlinedButton.icon(
                    style: compactStyle,
                    onPressed: () => Navigator.of(context).pop(
                      TerminalFileSheetResult(
                        kind: TerminalFileActionKind.copy,
                        path: resolved.entry.path,
                      ),
                    ),
                    icon: const Icon(Icons.copy_outlined, size: 18),
                    label: const Text('Copy'),
                  ),
                  const SizedBox(width: 8),
                  OutlinedButton.icon(
                    style: compactStyle,
                    onPressed: () => Navigator.of(context).pop(
                      TerminalFileSheetResult(
                        kind: TerminalFileActionKind.openFolder,
                        path: resolved.entry.path,
                      ),
                    ),
                    icon: const Icon(Icons.folder_open_outlined, size: 18),
                    label: const Text('Folder'),
                  ),
                  const SizedBox(width: 8),
                  Expanded(
                    child: FilledButton.icon(
                      style: compactPrimaryStyle,
                      onPressed: () => Navigator.of(context).pop(
                        TerminalFileSheetResult(
                          kind: TerminalFileActionKind.open,
                          path: resolved.entry.path,
                        ),
                      ),
                      icon: const Icon(Icons.open_in_new, size: 18),
                      label: const Text(
                        'Open',
                        maxLines: 1,
                        softWrap: false,
                        overflow: TextOverflow.ellipsis,
                      ),
                    ),
                  ),
                ],
              ),
          ],
        ),
      ),
    );
  }
}
