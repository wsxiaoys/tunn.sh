import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/share_to_agent_model.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_form_sections.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet_components.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet_keys.dart';

class ShareToAgentSheetBody extends StatelessWidget {
  const ShareToAgentSheetBody({
    required this.palette,
    required this.brightness,
    required this.nodes,
    required this.selectedNode,
    required this.selectedHarness,
    required this.attachments,
    required this.uploadDirDisplay,
    required this.dirController,
    required this.dirFocusNode,
    required this.promptController,
    required this.editingDir,
    required this.annotating,
    required this.uploading,
    required this.uploadFraction,
    required this.uploadStatusText,
    required this.submitError,
    required this.hasContent,
    required this.canSubmit,
    required this.onClose,
    required this.onSelectNode,
    required this.onAnnotateAttachment,
    required this.onRemoveAttachment,
    required this.onSelectHarness,
    required this.onStartEditingDir,
    required this.onDirChanged,
    required this.onDirSubmitted,
    required this.onSelectRecentDir,
    required this.onSubmit,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final List<ShareToAgentNodeOption> nodes;
  final ShareToAgentNodeOption? selectedNode;
  final String selectedHarness;
  final List<ShareToAgentAttachment> attachments;
  final String uploadDirDisplay;
  final TextEditingController dirController;
  final FocusNode dirFocusNode;
  final TextEditingController promptController;
  final bool editingDir;
  final bool annotating;
  final bool uploading;
  final double? uploadFraction;
  final String? uploadStatusText;
  final String? submitError;
  final bool hasContent;
  final bool canSubmit;
  final VoidCallback onClose;
  final ValueChanged<ShareToAgentNodeOption> onSelectNode;
  final ValueChanged<ShareToAgentAttachment> onAnnotateAttachment;
  final ValueChanged<String> onRemoveAttachment;
  final ValueChanged<String> onSelectHarness;
  final VoidCallback onStartEditingDir;
  final VoidCallback onDirChanged;
  final VoidCallback onDirSubmitted;
  final ValueChanged<String> onSelectRecentDir;
  final VoidCallback onSubmit;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final panelElevated = palette.panelElevatedFor(brightness);
    final accent = palette.accentFor(brightness);

    final node = selectedNode;
    final harnesses = node?.codingAgentHarnesses ?? const <String>[];
    final selectedLabel = shareToAgentHarnessLabel(selectedHarness);

    return PopScope(
      canPop: !uploading,
      child: Column(
        key: shareToAgentSheetKey,
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          Padding(
            padding: const EdgeInsets.fromLTRB(20, 0, 8, 6),
            child: Row(
              children: [
                Expanded(
                  child: Text(
                    'Share to new agent',
                    style: TextStyle(
                      color: foreground,
                      fontSize: 15,
                      fontWeight: FontWeight.w800,
                    ),
                  ),
                ),
                IconButton(
                  key: shareToAgentCloseKey,
                  tooltip: 'Close',
                  visualDensity: VisualDensity.compact,
                  color: muted,
                  icon: const Icon(Icons.close_rounded, size: 20),
                  onPressed: uploading ? null : onClose,
                ),
              ],
            ),
          ),
          Flexible(
            child: SingleChildScrollView(
              padding: const EdgeInsets.fromLTRB(16, 4, 16, 12),
              child: Column(
                mainAxisSize: MainAxisSize.min,
                crossAxisAlignment: CrossAxisAlignment.stretch,
                children: [
                  AnimatedOpacity(
                    opacity: uploading ? 0.55 : 1.0,
                    duration: const Duration(milliseconds: 150),
                    child: Column(
                      mainAxisSize: MainAxisSize.min,
                      crossAxisAlignment: CrossAxisAlignment.stretch,
                      children: [
                        if (nodes.isNotEmpty) ...[
                          ShareToAgentSectionLabel(label: 'Node', color: muted),
                          const SizedBox(height: 6),
                          SingleChildScrollView(
                            scrollDirection: Axis.horizontal,
                            child: Row(
                              children: [
                                for (var i = 0; i < nodes.length; i += 1) ...[
                                  if (i > 0) const SizedBox(width: 8),
                                  ShareToAgentNodeChip(
                                    key: shareToAgentNodeKey(nodes[i].name),
                                    node: nodes[i],
                                    selected:
                                        node != null &&
                                        node.name == nodes[i].name,
                                    palette: palette,
                                    brightness: brightness,
                                    onTap: nodes[i].isSelectable && !uploading
                                        ? () => onSelectNode(nodes[i])
                                        : null,
                                  ),
                                ],
                              ],
                            ),
                          ),
                        ],
                        if (node == null) ...[
                          if (nodes.isNotEmpty) const SizedBox(height: 10),
                          ShareToAgentNoOnlineNodesBanner(
                            foreground: foreground,
                            muted: muted,
                            hairline: hairline,
                            panelElevated: panelElevated,
                          ),
                        ],
                        if (attachments.isNotEmpty) ...[
                          const SizedBox(height: 12),
                          ShareToAgentAttachmentsSection(
                            attachments: attachments,
                            uploadDirDisplay: uploadDirDisplay,
                            foreground: foreground,
                            muted: muted,
                            hairline: hairline,
                            panelElevated: panelElevated,
                            accent: accent,
                            disabled: uploading || annotating,
                            onAnnotateAttachment: onAnnotateAttachment,
                            onRemoveAttachment: onRemoveAttachment,
                          ),
                        ],
                        if (node != null && harnesses.isNotEmpty) ...[
                          const SizedBox(height: 12),
                          ShareToAgentHarnessSection(
                            harnesses: harnesses,
                            selectedHarness: selectedHarness,
                            palette: palette,
                            brightness: brightness,
                            uploading: uploading,
                            onSelectHarness: onSelectHarness,
                          ),
                        ] else if (node != null) ...[
                          const SizedBox(height: 12),
                          ShareToAgentNoAgentsBanner(
                            nodeName: node.name,
                            foreground: foreground,
                            muted: muted,
                            hairline: hairline,
                            panelElevated: panelElevated,
                          ),
                        ],
                        if (node != null && node.supportsCwd) ...[
                          const SizedBox(height: 12),
                          ShareToAgentDirectorySection(
                            node: node,
                            dirController: dirController,
                            dirFocusNode: dirFocusNode,
                            editingDir: editingDir,
                            uploading: uploading,
                            palette: palette,
                            brightness: brightness,
                            onStartEditing: onStartEditingDir,
                            onChanged: onDirChanged,
                            onSubmitted: onDirSubmitted,
                            onSelectRecentDir: onSelectRecentDir,
                          ),
                        ],
                        const SizedBox(height: 12),
                        ShareToAgentPromptField(
                          controller: promptController,
                          hasAttachments: attachments.isNotEmpty,
                          selectedLabel: selectedLabel,
                          uploading: uploading,
                          foreground: foreground,
                          muted: muted,
                          hairline: hairline,
                          panelElevated: panelElevated,
                        ),
                      ],
                    ),
                  ),
                  if (uploading) ...[
                    const SizedBox(height: 12),
                    ShareToAgentUploadingBanner(
                      count: attachments.length,
                      uploadDirDisplay: uploadDirDisplay,
                      selectedLabel: selectedLabel,
                      fraction: uploadFraction,
                      statusText: uploadStatusText,
                      foreground: foreground,
                      muted: muted,
                      hairline: hairline,
                      panelElevated: panelElevated,
                      accent: accent,
                    ),
                  ],
                ],
              ),
            ),
          ),
          Divider(height: 1, color: hairline),
          ShareToAgentSubmitFooter(
            uploading: uploading,
            submitError: submitError,
            hasSelectedNode: node != null,
            hasHarnesses: harnesses.isNotEmpty,
            hasContent: hasContent,
            hasAttachments: attachments.isNotEmpty,
            canSubmit: canSubmit,
            selectedLabel: selectedLabel,
            palette: palette,
            brightness: brightness,
            onSubmit: onSubmit,
          ),
        ],
      ),
    );
  }
}

class ShareToAgentSubmitFooter extends StatelessWidget {
  const ShareToAgentSubmitFooter({
    required this.uploading,
    required this.submitError,
    required this.hasSelectedNode,
    required this.hasHarnesses,
    required this.hasContent,
    required this.hasAttachments,
    required this.canSubmit,
    required this.selectedLabel,
    required this.palette,
    required this.brightness,
    required this.onSubmit,
    super.key,
  });

  final bool uploading;
  final String? submitError;
  final bool hasSelectedNode;
  final bool hasHarnesses;
  final bool hasContent;
  final bool hasAttachments;
  final bool canSubmit;
  final String selectedLabel;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onSubmit;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final canvas = palette.canvasFor(brightness);
    final danger = palette.dangerFor(brightness);

    return SafeArea(
      top: false,
      child: Padding(
        padding: const EdgeInsets.fromLTRB(16, 10, 16, 10),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            if (!uploading && submitError != null) ...[
              ShareToAgentSubmitErrorBanner(
                message: submitError!,
                danger: danger,
                foreground: foreground,
              ),
              const SizedBox(height: 8),
            ],
            if (!uploading && hasSelectedNode && hasHarnesses && !hasContent) ...[
              Padding(
                padding: const EdgeInsets.only(bottom: 8),
                child: Text(
                  'Add a prompt or attachment to start.',
                  textAlign: TextAlign.center,
                  style: TextStyle(color: muted, fontSize: 12),
                ),
              ),
            ],
            FilledButton(
              key: shareToAgentSubmitKey,
              onPressed: canSubmit ? onSubmit : null,
              style: FilledButton.styleFrom(
                backgroundColor: foreground,
                foregroundColor: canvas,
                disabledBackgroundColor: foreground.withValues(alpha: 0.14),
                disabledForegroundColor: muted,
                minimumSize: const Size.fromHeight(44),
                shape: RoundedRectangleBorder(
                  borderRadius: BorderRadius.circular(10),
                ),
              ),
              child: _buildSubmitLabel(muted: muted),
            ),
          ],
        ),
      ),
    );
  }

  Widget _buildSubmitLabel({required Color muted}) {
    if (uploading) {
      return Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          SizedBox(
            width: 14,
            height: 14,
            child: CircularProgressIndicator(strokeWidth: 2, color: muted),
          ),
          const SizedBox(width: 8),
          Text(
            hasAttachments ? 'Uploading…' : 'Starting…',
            style: TextStyle(fontWeight: FontWeight.w700, color: muted),
          ),
        ],
      );
    }
    final label = hasAttachments
        ? 'Upload & Start $selectedLabel'
        : 'Start $selectedLabel';
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        Flexible(
          child: Text(
            label,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: const TextStyle(fontWeight: FontWeight.w700),
          ),
        ),
        const SizedBox(width: 6),
        Icon(
          hasAttachments ? Icons.upload_rounded : Icons.arrow_upward_rounded,
          size: 16,
        ),
      ],
    );
  }
}
