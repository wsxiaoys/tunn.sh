import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/ipad_mock/domain/ipad_mock_models.dart';

/// 348pt right-hand split inspector pane dedicated to changed files & diffs.
class IpadInspectorPane extends StatelessWidget {
  const IpadInspectorPane({
    required this.controller,
    super.key,
    this.isOverlay = false,
  });

  static const double width = 348;

  final IpadWorkspaceMockController controller;
  final bool isOverlay;

  @override
  Widget build(BuildContext context) {
    final brightness = controller.brightness;
    final palette = controller.palette;
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final tab = controller.selectedTab;
    final fileCount = tab?.changedFiles.length ?? 0;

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
            // Dedicated Files & Changes header + close button
            Container(
              height: 52,
              padding: const EdgeInsets.symmetric(horizontal: 14),
              decoration: BoxDecoration(
                border: Border(bottom: BorderSide(color: hairline)),
              ),
              child: Row(
                children: <Widget>[
                  Icon(Icons.difference_outlined, size: 16, color: muted),
                  const SizedBox(width: 8),
                  Text(
                    'Files',
                    style: TextStyle(
                      color: fg,
                      fontSize: 13.5,
                      fontWeight: FontWeight.w700,
                    ),
                  ),
                  if (fileCount > 0) ...<Widget>[
                    const SizedBox(width: 7),
                    Container(
                      padding: const EdgeInsets.symmetric(
                        horizontal: 6,
                        vertical: 2,
                      ),
                      decoration: BoxDecoration(
                        color: palette.panelElevatedFor(brightness),
                        borderRadius: BorderRadius.circular(999),
                        border: Border.all(color: hairline),
                      ),
                      child: Text(
                        '$fileCount',
                        style: TextStyle(
                          color: muted,
                          fontSize: 10.5,
                          fontWeight: FontWeight.w600,
                        ),
                      ),
                    ),
                  ],
                  const Spacer(),
                  IconButton(
                    key: const Key('inspector_close_button'),
                    tooltip: 'Close Files Inspector',
                    icon: Icon(Icons.close_rounded, size: 18, color: muted),
                    onPressed: controller.closeFilesInspector,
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

            // Files & Diff body
            Expanded(
              child: _FilesInspectorBody(
                tab: tab,
                selectedFileIndex: controller.selectedFileIndex,
                palette: palette,
                brightness: brightness,
                onSelectFile: controller.selectFileIndex,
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

