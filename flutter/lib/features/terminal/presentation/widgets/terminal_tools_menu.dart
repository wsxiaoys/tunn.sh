import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/snippets/domain/terminal_snippet.dart';
import 'package:flutter/material.dart';

/// The tools menu button.
const terminalToolsMenuKey = Key('terminalToolsMenu');

/// The app-level tools that used to ride the keyboard strip as keys, gathered
/// into one compact menu so the key bar holds terminal keys only.
enum TerminalTool { snippets, upload, fullscreen }

/// A `⋯` menu with the terminal's app-level tools: insert a snippet, upload a
/// file, and enter / leave fullscreen. A tool whose callback is null is left
/// out (no upload target, for instance).
class TerminalToolsMenu extends StatelessWidget {
  const TerminalToolsMenu({
    required this.palette,
    required this.brightness,
    required this.fullscreen,
    required this.onToggleFullscreen,
    required this.snippets,
    required this.onSendSnippet,
    this.onUpload,
    this.color,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final bool fullscreen;
  final VoidCallback onToggleFullscreen;

  /// The saved snippets; the Snippets entry opens a picker over them.
  final List<TerminalSnippet> snippets;
  final ValueChanged<TerminalSnippet> onSendSnippet;

  /// Opens the upload sheet; null hides the entry.
  final VoidCallback? onUpload;

  /// The glyph colour; defaults to the palette foreground.
  final Color? color;

  @override
  Widget build(BuildContext context) {
    return PopupMenuButton<TerminalTool>(
      key: terminalToolsMenuKey,
      tooltip: 'Tools',
      icon: Icon(
        Icons.more_horiz_rounded,
        color: color ?? palette.foregroundFor(brightness),
      ),
      padding: EdgeInsets.zero,
      constraints: const BoxConstraints(minWidth: 180),
      onSelected: (tool) {
        switch (tool) {
          case TerminalTool.snippets:
            _pickSnippet(context);
          case TerminalTool.upload:
            onUpload?.call();
          case TerminalTool.fullscreen:
            onToggleFullscreen();
        }
      },
      itemBuilder: (context) => [
        const PopupMenuItem(
          value: TerminalTool.snippets,
          child: _ToolRow(icon: Icons.code_rounded, label: 'Snippets'),
        ),
        if (onUpload != null)
          const PopupMenuItem(
            value: TerminalTool.upload,
            child: _ToolRow(icon: Icons.upload_file_rounded, label: 'Upload'),
          ),
        PopupMenuItem(
          value: TerminalTool.fullscreen,
          child: _ToolRow(
            icon: fullscreen
                ? Icons.fullscreen_exit_rounded
                : Icons.fullscreen_rounded,
            label: fullscreen ? 'Exit fullscreen' : 'Fullscreen',
          ),
        ),
      ],
    );
  }

  void _pickSnippet(BuildContext context) {
    final valid = snippets.where((snippet) => snippet.isValid).toList();
    showModalBottomSheet<void>(
      context: context,
      useSafeArea: true,
      showDragHandle: true,
      backgroundColor: palette.panelFor(brightness),
      builder: (context) {
        if (valid.isEmpty) {
          return const Padding(
            padding: EdgeInsets.fromLTRB(20, 0, 20, 32),
            child: Text('No snippets saved'),
          );
        }
        return ListView(
          shrinkWrap: true,
          padding: const EdgeInsets.only(bottom: 16),
          children: [
            for (final snippet in valid)
              ListTile(
                leading: Icon(
                  snippet.hidden
                      ? Icons.visibility_off_rounded
                      : Icons.code_rounded,
                  size: 18,
                ),
                title: Text(
                  snippet.label,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                ),
                subtitle: !snippet.hidden && snippet.text.isNotEmpty
                    ? Text(
                        snippet.submit
                            ? '${snippet.text} + Enter'
                            : snippet.text,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                      )
                    : null,
                onTap: () {
                  Navigator.of(context).pop();
                  onSendSnippet(snippet);
                },
              ),
          ],
        );
      },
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
