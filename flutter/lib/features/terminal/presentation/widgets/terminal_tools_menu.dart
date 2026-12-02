import 'package:conduit/core/theme/app_palette.dart';
import 'package:flutter/material.dart';

/// The tools menu button.
const terminalToolsMenuKey = Key('terminalToolsMenu');

/// The app-level tools that used to ride the keyboard strip as keys, gathered
/// into one compact menu so the key bar holds terminal keys only.
enum TerminalTool { upload }

/// A `⋯` menu with the terminal's app-level tools: upload a file. A tool whose
/// callback is null is left out (no upload target, for instance).
class TerminalToolsMenu extends StatelessWidget {
  const TerminalToolsMenu({
    required this.palette,
    required this.brightness,
    this.onUpload,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;

  /// Opens the upload sheet; null hides the entry.
  final VoidCallback? onUpload;

  @override
  Widget build(BuildContext context) {
    return PopupMenuButton<TerminalTool>(
      key: terminalToolsMenuKey,
      tooltip: 'Tools',
      icon: Icon(
        Icons.more_horiz_rounded,
        color: palette.foregroundFor(brightness),
      ),
      padding: EdgeInsets.zero,
      constraints: const BoxConstraints(minWidth: 180),
      onSelected: (tool) {
        switch (tool) {
          case TerminalTool.upload:
            onUpload?.call();
        }
      },
      itemBuilder: (context) => [
        if (onUpload != null)
          const PopupMenuItem(
            value: TerminalTool.upload,
            child: _ToolRow(icon: Icons.upload_file_rounded, label: 'Upload'),
          ),
      ],
    );
  }
}

class _ToolRow extends StatelessWidget {
  const _ToolRow({required this.icon, required this.label});

  final IconData icon;
  final String label;

  @override
  Widget build(BuildContext context) {
    return Row(
      children: [Icon(icon, size: 18), const SizedBox(width: 12), Text(label)],
    );
  }
}
