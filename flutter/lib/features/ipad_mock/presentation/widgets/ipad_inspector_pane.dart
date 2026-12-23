import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/ipad_mock/domain/ipad_mock_models.dart';

/// 336pt right-hand split inspector pane with segmented Files / Preview tabs.
class IpadInspectorPane extends StatelessWidget {
  const IpadInspectorPane({
    required this.controller,
    super.key,
    this.isOverlay = false,
  });

  static const double width = 336;

  final IpadWorkspaceMockController controller;
  final bool isOverlay;

  @override
  Widget build(BuildContext context) {
    final brightness = controller.brightness;
    final palette = controller.palette;
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final tab = controller.selectedTab;

    return Material(
      color: panel,
      elevation: isOverlay ? 16 : 0,
      child: Container(
        key: const Key('ipad_inspector_pane'),
        width: width,
        decoration: BoxDecoration(
          color: panel,
          border: Border(left: BorderSide(color: hairline)),
        ),
        child: Column(
          children: <Widget>[
            // Top bar with Files | Preview segmented control + close button
            Container(
              height: 52,
              padding: const EdgeInsets.symmetric(horizontal: 12),
              decoration: BoxDecoration(
                border: Border(bottom: BorderSide(color: hairline)),
              ),
              child: Row(
                children: <Widget>[
                  Expanded(
                    child: _InspectorSegmentBar(
                      selected: controller.inspectorTab,
                      palette: palette,
                      brightness: brightness,
                      onChanged: controller.selectInspectorTab,
                    ),
                  ),
                  const SizedBox(width: 8),
                  IconButton(
                    key: const Key('inspector_close_button'),
                    tooltip: 'Close Inspector',
                    icon: Icon(Icons.close_rounded, size: 18, color: muted),
                    onPressed: controller.closeInspector,
                    style: IconButton.styleFrom(
                      fixedSize: const Size.square(30),
                      minimumSize: const Size.square(30),
                      padding: EdgeInsets.zero,
                      tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                    ),
                  ),
                ],
              ),
            ),

            // Inspector body
            Expanded(
              child: controller.inspectorTab == IpadInspectorTab.files
                  ? _FilesInspectorBody(
                      tab: tab,
                      selectedFileIndex: controller.selectedFileIndex,
                      palette: palette,
                      brightness: brightness,
                      onSelectFile: controller.selectFileIndex,
                    )
                  : _PreviewInspectorBody(
                      node: controller.selectedNode,
                      tab: tab,
                      palette: palette,
                      brightness: brightness,
                    ),
            ),
          ],
        ),
      ),
    );
  }
}

class _InspectorSegmentBar extends StatelessWidget {
  const _InspectorSegmentBar({
    required this.selected,
    required this.palette,
    required this.brightness,
    required this.onChanged,
  });

  final IpadInspectorTab selected;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<IpadInspectorTab> onChanged;

  @override
  Widget build(BuildContext context) {
    final hairline = palette.hairlineFor(brightness);
    return Container(
      padding: const EdgeInsets.all(3),
      decoration: BoxDecoration(
        color: palette.canvasFor(brightness),
        borderRadius: BorderRadius.circular(TunnRadius.well),
        border: Border.all(color: hairline),
      ),
      child: Row(
        children: <Widget>[
          Expanded(
            child: _segment(
              key: const Key('inspector_tab_files'),
              label: 'Files',
              icon: Icons.difference_outlined,
              tab: IpadInspectorTab.files,
            ),
          ),
          Expanded(
            child: _segment(
              key: const Key('inspector_tab_preview'),
              label: 'Preview',
              icon: Icons.language_rounded,
              tab: IpadInspectorTab.preview,
            ),
          ),
        ],
      ),
    );
  }

  Widget _segment({
    required Key key,
    required String label,
    required IconData icon,
    required IpadInspectorTab tab,
  }) {
    final active = selected == tab;
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    return InkWell(
      key: key,
      borderRadius: BorderRadius.circular(6),
      onTap: () => onChanged(tab),
      child: Container(
        padding: const EdgeInsets.symmetric(vertical: 5),
        decoration: BoxDecoration(
          color: active
              ? palette.panelElevatedFor(brightness)
              : Colors.transparent,
          borderRadius: BorderRadius.circular(6),
        ),
        child: Row(
          mainAxisAlignment: MainAxisAlignment.center,
          children: <Widget>[
            Icon(icon, size: 14, color: active ? fg : muted),
            const SizedBox(width: 5),
            Text(
              label,
              style: TextStyle(
                color: active ? fg : muted,
                fontSize: 12,
                fontWeight: active ? FontWeight.w700 : FontWeight.w500,
              ),
            ),
          ],
        ),
      ),
    );
  }
}

class _FilesInspectorBody extends StatelessWidget {
  const _FilesInspectorBody({
    required this.tab,
    required this.selectedFileIndex,
    required this.palette,
    required this.brightness,
    required this.onSelectFile,
  });

  final MockIpadTab? tab;
  final int selectedFileIndex;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<int> onSelectFile;

  @override
  Widget build(BuildContext context) {
    final files = tab?.changedFiles ?? const <MockChangedFile>[];
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final accent = palette.accentFor(brightness);

    if (files.isEmpty) {
      return Center(
        child: Padding(
          padding: const EdgeInsets.all(24),
          child: Text(
            'No modified files in this session',
            textAlign: TextAlign.center,
            style: TextStyle(color: muted, fontSize: 13),
          ),
        ),
      );
    }

    final safeIndex = selectedFileIndex.clamp(0, files.length - 1);
    final selectedFile = files[safeIndex];

    return Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: <Widget>[
        Padding(
          padding: const EdgeInsets.fromLTRB(14, 12, 14, 8),
          child: Row(
            children: <Widget>[
              Expanded(
                child: TunnSectionLabel('Changed Files (${files.length})'),
              ),
              const SizedBox(width: 8),
              Flexible(
                child: Text(
                  tab?.gitBranch ?? '',
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(color: muted, fontSize: 11),
                ),
              ),
            ],
          ),
        ),
        ConstrainedBox(
          constraints: const BoxConstraints(maxHeight: 190),
          child: ListView.builder(
            shrinkWrap: true,
            padding: const EdgeInsets.symmetric(horizontal: 10),
            itemCount: files.length,
            itemBuilder: (context, index) {
              final file = files[index];
              final isSelected = index == safeIndex;
              final statusColor = switch (file.status) {
                'A' => palette.success,
                'D' => palette.dangerFor(brightness),
                _ => palette.warningFor(brightness),
              };
              final basename = file.path.split('/').last;
              return Padding(
                padding: const EdgeInsets.only(bottom: 4),
                child: Material(
                  color: isSelected
                      ? accent.withValues(alpha: 0.14)
                      : Colors.transparent,
                  borderRadius: BorderRadius.circular(TunnRadius.well),
                  child: InkWell(
                    key: Key('inspector_file_$index'),
                    borderRadius: BorderRadius.circular(TunnRadius.well),
                    onTap: () => onSelectFile(index),
                    child: Padding(
                      padding: const EdgeInsets.symmetric(
                        horizontal: 8,
                        vertical: 7,
                      ),
                      child: Row(
                        children: <Widget>[
                          Container(
                            width: 18,
                            height: 18,
                            alignment: Alignment.center,
                            decoration: BoxDecoration(
                              color: statusColor.withValues(alpha: 0.16),
                              borderRadius: BorderRadius.circular(4),
                            ),
                            child: Text(
                              file.status,
                              style: TextStyle(
                                color: statusColor,
                                fontSize: 10.5,
                                fontWeight: FontWeight.w700,
                              ),
                            ),
                          ),
                          const SizedBox(width: 8),
                          Expanded(
                            child: Column(
                              crossAxisAlignment: CrossAxisAlignment.start,
                              mainAxisSize: MainAxisSize.min,
                              children: <Widget>[
                                Text(
                                  basename,
                                  maxLines: 1,
                                  overflow: TextOverflow.ellipsis,
                                  style: TextStyle(
                                    color: fg,
                                    fontSize: 12.5,
                                    fontWeight: isSelected
                                        ? FontWeight.w700
                                        : FontWeight.w500,
                                  ),
                                ),
                                Text(
                                  file.path,
                                  maxLines: 1,
                                  overflow: TextOverflow.ellipsis,
                                  style: TextStyle(
                                    color: palette.subtleForegroundFor(
                                      brightness,
                                    ),
                                    fontSize: 10.5,
                                  ),
                                ),
                              ],
                            ),
                          ),
                          const SizedBox(width: 6),
                          Text(
                            '+${file.additions}',
                            style: TextStyle(
                              color: palette.success,
                              fontSize: 11,
                              fontWeight: FontWeight.w600,
                            ),
                          ),
                          if (file.deletions > 0) ...<Widget>[
                            const SizedBox(width: 4),
                            Text(
                              '-${file.deletions}',
                              style: TextStyle(
                                color: palette.dangerFor(brightness),
                                fontSize: 11,
                                fontWeight: FontWeight.w600,
                              ),
                            ),
                          ],
                        ],
                      ),
                    ),
                  ),
                ),
              );
            },
          ),
        ),
        const SizedBox(height: 8),
        Divider(height: 1, thickness: 1, color: hairline),
        Padding(
          padding: const EdgeInsets.fromLTRB(14, 10, 14, 6),
          child: Text(
            selectedFile.path,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: TextStyle(
              color: muted,
              fontSize: 11,
              fontFamily: 'IoskeleyMonoTermNerdFontMono',
              fontWeight: FontWeight.w600,
            ),
          ),
        ),
        Expanded(
          child: Container(
            margin: const EdgeInsets.fromLTRB(10, 0, 10, 12),
            padding: const EdgeInsets.all(10),
            decoration: BoxDecoration(
              color: palette.terminalThemeFor(brightness).background,
              borderRadius: BorderRadius.circular(TunnRadius.well),
              border: Border.all(color: hairline),
            ),
            child: ListView.builder(
              key: const Key('inspector_diff_preview'),
              itemCount: selectedFile.diffLines.length,
              itemBuilder: (context, index) {
                final line = selectedFile.diffLines[index];
                final isAdded = line.kind == MockTerminalLineKind.added;
                final isRemoved = line.kind == MockTerminalLineKind.removed;
                final bg = isAdded
                    ? palette.success.withValues(alpha: 0.14)
                    : (isRemoved
                          ? palette.dangerFor(brightness).withValues(alpha: 0.14)
                          : Colors.transparent);
                final textColor = isAdded
                    ? palette.success
                    : (isRemoved
                          ? palette.dangerFor(brightness)
                          : (line.kind == MockTerminalLineKind.info
                                ? palette.accentFor(brightness)
                                : fg));
                return Container(
                  padding: const EdgeInsets.symmetric(
                    horizontal: 6,
                    vertical: 2,
                  ),
                  color: bg,
                  child: Text(
                    line.text,
                    style: TextStyle(
                      color: textColor,
                      fontSize: 11.5,
                      height: 1.45,
                      fontFamily: 'IoskeleyMonoTermNerdFontMono',
                    ),
                  ),
                );
              },
            ),
          ),
        ),
      ],
    );
  }
}

class _PreviewInspectorBody extends StatelessWidget {
  const _PreviewInspectorBody({
    required this.node,
    required this.tab,
    required this.palette,
    required this.brightness,
  });

  final MockIpadNode node;
  final MockIpadTab? tab;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final preview = tab?.webPreview;
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final elevated = palette.panelElevatedFor(brightness);

    if (preview == null) {
      return Center(
        child: Padding(
          padding: const EdgeInsets.all(24),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: <Widget>[
              Icon(Icons.language_rounded, size: 28, color: muted),
              const SizedBox(height: 10),
              Text(
                'No loopback web server detected on this tab',
                textAlign: TextAlign.center,
                style: TextStyle(color: muted, fontSize: 13),
              ),
            ],
          ),
        ),
      );
    }

    return ListView(
      key: const Key('inspector_preview_body'),
      padding: const EdgeInsets.all(12),
      children: <Widget>[
        // URL bar
        Container(
          padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 7),
          decoration: BoxDecoration(
            color: palette.canvasFor(brightness),
            borderRadius: BorderRadius.circular(TunnRadius.well),
            border: Border.all(color: hairline),
          ),
          child: Row(
            children: <Widget>[
              Icon(Icons.lock_outline_rounded, size: 13, color: palette.success),
              const SizedBox(width: 6),
              Expanded(
                child: Text(
                  preview.url,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    color: fg,
                    fontSize: 11.5,
                    fontFamily: 'IoskeleyMonoTermNerdFontMono',
                  ),
                ),
              ),
              const SizedBox(width: 6),
              Icon(Icons.refresh_rounded, size: 15, color: muted),
              const SizedBox(width: 6),
              Icon(Icons.open_in_new_rounded, size: 14, color: muted),
            ],
          ),
        ),
        const SizedBox(height: 12),

        // Mock rendered web app card
        Container(
          padding: const EdgeInsets.all(14),
          decoration: BoxDecoration(
            color: elevated,
            borderRadius: BorderRadius.circular(TunnRadius.control),
            border: Border.all(color: hairline),
          ),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: <Widget>[
              Row(
                children: <Widget>[
                  const TunnGlyph(size: 20),
                  const SizedBox(width: 8),
                  Expanded(
                    child: Text(
                      preview.title,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: TextStyle(
                        color: fg,
                        fontSize: 13.5,
                        fontWeight: FontWeight.w700,
                      ),
                    ),
                  ),
                ],
              ),
              const SizedBox(height: 8),
              Wrap(
                spacing: 6,
                runSpacing: 6,
                children: <Widget>[
                  TunnStatusPill(
                    label: '${node.name}:${preview.port}',
                    color: palette.accentFor(brightness),
                    compact: true,
                  ),
                  TunnStatusPill(
                    label: preview.statusBadge,
                    color: palette.success,
                    compact: true,
                  ),
                ],
              ),
              const SizedBox(height: 14),
              Divider(height: 1, thickness: 1, color: hairline),
              const SizedBox(height: 10),
              for (final row in preview.previewRows) ...<Widget>[
                Padding(
                  padding: const EdgeInsets.only(bottom: 10),
                  child: Row(
                    children: <Widget>[
                      Expanded(
                        child: Column(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          children: <Widget>[
                            Text(
                              row.label,
                              style: TextStyle(
                                color: muted,
                                fontSize: 11,
                                fontWeight: FontWeight.w600,
                              ),
                            ),
                            const SizedBox(height: 2),
                            Text(
                              row.value,
                              style: TextStyle(
                                color: fg,
                                fontSize: 12.5,
                                fontWeight: FontWeight.w500,
                              ),
                            ),
                          ],
                        ),
                      ),
                      if (row.badge != null)
                        TunnStatusPill(
                          label: row.badge!,
                          color: palette.success,
                          compact: true,
                        ),
                    ],
                  ),
                ),
              ],
            ],
          ),
        ),
      ],
    );
  }
}
