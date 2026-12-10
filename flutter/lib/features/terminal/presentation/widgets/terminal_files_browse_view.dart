import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_docs_view.dart';

/// Button in the Browse path bar that opens the New tab sheet in the current
/// folder.
const terminalFilesOpenTabKey = Key('terminalFilesOpenTab');

/// The Browse tab body of [TerminalFilesPanel]: current path bar with parent
/// navigation, optional "New tab here" trigger, hidden-files toggle, and the
/// directory listing.
class TerminalFilesBrowseView extends StatelessWidget {
  const TerminalFilesBrowseView({
    required this.cwd,
    required this.entries,
    required this.busy,
    required this.error,
    required this.showHidden,
    required this.scrollController,
    required this.palette,
    required this.brightness,
    required this.loadingBody,
    required this.onNavigate,
    required this.onOpenEntry,
    required this.onInsertPath,
    required this.onToggleHidden,
    this.onOpenNewTabHere,
    super.key,
  });

  final String cwd;
  final List<SftpEntry>? entries;
  final bool busy;
  final String? error;
  final bool showHidden;
  final ScrollController scrollController;
  final AppPalette palette;
  final Brightness brightness;
  final Widget loadingBody;
  final ValueChanged<String> onNavigate;
  final ValueChanged<SftpEntry> onOpenEntry;
  final ValueChanged<String> onInsertPath;
  final VoidCallback onToggleHidden;
  final VoidCallback? onOpenNewTabHere;

  @override
  Widget build(BuildContext context) {
    return Column(
      children: [
        _pathBar(context),
        Expanded(child: _browseList(context)),
      ],
    );
  }

  Widget _pathBar(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    return Padding(
      padding: const EdgeInsets.fromLTRB(8, 6, 4, 6),
      child: Row(
        children: [
          InkWell(
            onTap: cwd == '/' ? null : () => onNavigate(parentPath(cwd)),
            borderRadius: BorderRadius.circular(4),
            child: Padding(
              padding: const EdgeInsets.symmetric(horizontal: 8, vertical: 6),
              child: Text(
                '..',
                style: TextStyle(
                  color: cwd == '/' ? muted : foreground,
                  fontFamily: kMonospaceFontFamily,
                  fontFamilyFallback: kMonospaceFontFallback,
                  fontSize: 13,
                ),
              ),
            ),
          ),
          const SizedBox(width: 4),
          Expanded(
            child: Text(
              cwd,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: muted,
                fontFamily: kMonospaceFontFamily,
                fontFamilyFallback: kMonospaceFontFallback,
                fontSize: 12,
              ),
            ),
          ),
          if (onOpenNewTabHere != null)
            IconButton(
              key: terminalFilesOpenTabKey,
              tooltip: 'New tab here',
              color: foreground,
              visualDensity: VisualDensity.compact,
              icon: const Icon(Icons.add_rounded),
              onPressed: onOpenNewTabHere,
            ),
          IconButton(
            tooltip: showHidden ? 'Hide hidden files' : 'Show hidden files',
            color: foreground,
            visualDensity: VisualDensity.compact,
            icon: Icon(
              showHidden
                  ? Icons.visibility_rounded
                  : Icons.visibility_off_rounded,
            ),
            onPressed: onToggleHidden,
          ),
        ],
      ),
    );
  }

  Widget _browseList(BuildContext context) {
    if (busy && entries == null) {
      return loadingBody;
    }
    if (error != null) {
      return TerminalFilesEmptyState(
        icon: Icons.folder_off_rounded,
        message: error!,
        palette: palette,
        brightness: brightness,
      );
    }
    final list = entries ?? const <SftpEntry>[];
    final shown = [
      for (final entry in list)
        if (showHidden || !entry.name.startsWith('.')) entry,
    ];
    if (shown.isEmpty) {
      return TerminalFilesEmptyState(
        icon: Icons.folder_open_rounded,
        message: 'Empty folder',
        palette: palette,
        brightness: brightness,
      );
    }
    return ListView.builder(
      controller: scrollController,
      itemCount: shown.length,
      itemBuilder: (context, index) => _browseRow(context, shown[index]),
    );
  }

  Widget _browseRow(BuildContext context, SftpEntry entry) {
    final accent = palette.accentFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    return ListTile(
      dense: true,
      contentPadding: const EdgeInsets.only(left: 16, right: 4),
      leading: Icon(
        entry.isDirectory
            ? Icons.folder_rounded
            : Icons.insert_drive_file_outlined,
        size: 20,
        color: entry.isDirectory ? accent : muted,
      ),
      title: Text(
        entry.name,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: TextStyle(color: palette.foregroundFor(brightness)),
      ),
      trailing: IconButton(
        tooltip: 'Insert path',
        visualDensity: VisualDensity.compact,
        color: muted,
        icon: const Icon(Icons.input_rounded, size: 18),
        onPressed: () => onInsertPath(entry.path),
      ),
      onTap: () => onOpenEntry(entry),
    );
  }
}
