import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';

/// The three views of the files panel.
enum TerminalFilesTab { browse, changes, docs }

/// The Docs tab body of [TerminalFilesPanel]: discovered documents under the
/// current folder, with an early-stop note when a huge tree was truncated.
class TerminalFilesDocsView extends StatelessWidget {
  const TerminalFilesDocsView({
    required this.docs,
    required this.busy,
    required this.partial,
    required this.home,
    required this.scrollController,
    required this.palette,
    required this.brightness,
    required this.loadingBody,
    required this.onOpenDoc,
    super.key,
  });

  final List<TerminalDoc> docs;
  final bool busy;
  final bool partial;
  final String? home;
  final ScrollController scrollController;
  final AppPalette palette;
  final Brightness brightness;
  final Widget loadingBody;
  final ValueChanged<TerminalDoc> onOpenDoc;

  @override
  Widget build(BuildContext context) {
    if (busy && docs.isEmpty) {
      return loadingBody;
    }
    if (docs.isEmpty) {
      return TerminalFilesEmptyState(
        icon: Icons.description_outlined,
        message: 'No documents found',
        palette: palette,
        brightness: brightness,
      );
    }
    return Column(
      children: [
        if (partial) _docsNote(context),
        Expanded(
          child: ListView.builder(
            controller: scrollController,
            itemCount: docs.length,
            itemBuilder: (context, index) => _docRow(context, docs[index]),
          ),
        ),
      ],
    );
  }

  /// The note a cut scan leaves: what the panel lists is its first slice.
  Widget _docsNote(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.fromLTRB(16, 10, 16, 4),
      child: Text(
        'Stopped early: these are the first documents of a big tree. '
        'Browse into a project for all of it.',
        style: TextStyle(
          color: palette.mutedForegroundFor(brightness),
          fontSize: 11,
        ),
      ),
    );
  }

  Widget _docRow(BuildContext context, TerminalDoc doc) {
    final muted = palette.mutedForegroundFor(brightness);
    return ListTile(
      dense: true,
      leading: Icon(Icons.description_outlined, size: 20, color: muted),
      title: Text(
        doc.name,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: TextStyle(color: palette.foregroundFor(brightness)),
      ),
      subtitle: Text(
        tildePath(doc.dir, home ?? ''),
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: TextStyle(color: muted, fontSize: 11),
      ),
      onTap: () => onOpenDoc(doc),
    );
  }
}

/// The Browse | Changes | Docs segmented control.
class TerminalFilesSegmentBar extends StatelessWidget {
  const TerminalFilesSegmentBar({
    required this.selected,
    required this.onSelect,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final TerminalFilesTab selected;
  final ValueChanged<TerminalFilesTab> onSelect;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    return Container(
      decoration: BoxDecoration(
        color: palette.canvasFor(brightness),
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: palette.hairlineFor(brightness)),
      ),
      padding: const EdgeInsets.all(2),
      child: Row(
        children: [
          for (final tab in TerminalFilesTab.values)
            Expanded(
              child: _segment(
                context,
                tab,
                switch (tab) {
                  TerminalFilesTab.browse => 'Browse',
                  TerminalFilesTab.changes => 'Changes',
                  TerminalFilesTab.docs => 'Docs',
                },
              ),
            ),
        ],
      ),
    );
  }

  Widget _segment(BuildContext context, TerminalFilesTab tab, String label) {
    final active = tab == selected;
    final foreground = active
        ? palette.onAccentFor(brightness)
        : palette.mutedForegroundFor(brightness);
    return GestureDetector(
      onTap: () => onSelect(tab),
      child: AnimatedContainer(
        duration: const Duration(milliseconds: 120),
        alignment: Alignment.center,
        padding: const EdgeInsets.symmetric(vertical: 7),
        decoration: BoxDecoration(
          color: active ? palette.accentFor(brightness) : Colors.transparent,
          borderRadius: BorderRadius.circular(6),
        ),
        child: Text(
          label,
          maxLines: 1,
          overflow: TextOverflow.ellipsis,
          style: TextStyle(
            color: foreground,
            fontSize: 12.5,
            fontWeight: FontWeight.w600,
          ),
        ),
      ),
    );
  }
}

/// Centered icon + message empty/error placeholder shared across files tabs.
class TerminalFilesEmptyState extends StatelessWidget {
  const TerminalFilesEmptyState({
    required this.icon,
    required this.message,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final IconData icon;
  final String message;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final muted = palette.mutedForegroundFor(brightness);
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(24),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(icon, size: 40, color: muted),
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
          ],
        ),
      ),
    );
  }
}

/// Top header bar of [TerminalFilesPanel]: segmented tab switcher, refresh
/// button, and close button.
class TerminalFilesTopBar extends StatelessWidget {
  const TerminalFilesTopBar({
    required this.selected,
    required this.onSelectTab,
    required this.manualRefreshing,
    required this.showsBodySpinner,
    required this.onRefresh,
    required this.onClose,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final TerminalFilesTab selected;
  final ValueChanged<TerminalFilesTab> onSelectTab;
  final bool manualRefreshing;
  final bool showsBodySpinner;
  final VoidCallback onRefresh;
  final VoidCallback onClose;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    return Container(
      padding: const EdgeInsets.fromLTRB(8, 8, 4, 8),
      decoration: BoxDecoration(
        border: Border(
          bottom: BorderSide(color: palette.hairlineFor(brightness)),
        ),
      ),
      child: Row(
        children: [
          Expanded(
            child: TerminalFilesSegmentBar(
              selected: selected,
              onSelect: onSelectTab,
              palette: palette,
              brightness: brightness,
            ),
          ),
          TunnRefreshButton(
            color: foreground,
            visualDensity: VisualDensity.compact,
            busy: manualRefreshing,
            suppressed: showsBodySpinner,
            onPressed: onRefresh,
          ),
          IconButton(
            tooltip: 'Close',
            color: foreground,
            visualDensity: VisualDensity.compact,
            icon: const Icon(Icons.close_rounded),
            onPressed: onClose,
          ),
        ],
      ),
    );
  }
}

/// Loading spinner overlay shared across files panel tabs and initial open.
class TerminalFilesLoadingBody extends StatelessWidget {
  const TerminalFilesLoadingBody({
    required this.waitingOnLink,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final bool waitingOnLink;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    return TunnSurfaceOverlay(
      loading: true,
      spinnerColor: palette.accentFor(brightness),
      title: waitingOnLink ? 'Waiting for link to reconnect…' : '',
      titleStyle: TextStyle(
        color: palette.mutedForegroundFor(brightness),
        fontSize: 13,
        fontWeight: FontWeight.w500,
      ),
    );
  }
}
