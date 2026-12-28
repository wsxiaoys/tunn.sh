import 'package:flutter/material.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/share_to_agent_model.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/agent_launcher_widgets.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_attachment_card.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet_components.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet_keys.dart';

class ShareToAgentAttachmentsSection extends StatelessWidget {
  const ShareToAgentAttachmentsSection({
    required this.attachments,
    required this.uploadDirDisplay,
    required this.foreground,
    required this.muted,
    required this.hairline,
    required this.panelElevated,
    required this.accent,
    required this.disabled,
    required this.onAnnotateAttachment,
    required this.onRemoveAttachment,
    super.key,
  });

  final List<ShareToAgentAttachment> attachments;
  final String uploadDirDisplay;
  final Color foreground;
  final Color muted;
  final Color hairline;
  final Color panelElevated;
  final Color accent;
  final bool disabled;
  final ValueChanged<ShareToAgentAttachment> onAnnotateAttachment;
  final ValueChanged<String> onRemoveAttachment;

  @override
  Widget build(BuildContext context) {
    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        SingleChildScrollView(
          scrollDirection: Axis.horizontal,
          child: Row(
            children: [
              for (var i = 0; i < attachments.length; i += 1) ...[
                if (i > 0) const SizedBox(width: 8),
                ShareToAgentAttachmentCard(
                  key: shareToAgentAttachmentKey(attachments[i].id),
                  attachment: attachments[i],
                  foreground: foreground,
                  muted: muted,
                  hairline: hairline,
                  panelElevated: panelElevated,
                  accent: accent,
                  disabled: disabled,
                  onAnnotate: attachments[i].isImage
                      ? () => onAnnotateAttachment(attachments[i])
                      : null,
                  onRemove: () => onRemoveAttachment(attachments[i].id),
                ),
              ],
            ],
          ),
        ),
        const SizedBox(height: 6),
        Row(
          key: shareToAgentUploadHintKey,
          children: [
            Icon(Icons.upload_outlined, size: 13, color: muted),
            const SizedBox(width: 5),
            Expanded(
              child: Text(
                'Uploads to $uploadDirDisplay',
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                style: TextStyle(
                  color: muted,
                  fontSize: 11,
                  fontFamily: kMonospaceFontFamily,
                  fontFamilyFallback: kMonospaceFontFallback,
                ),
              ),
            ),
          ],
        ),
      ],
    );
  }
}

class ShareToAgentHarnessSection extends StatelessWidget {
  const ShareToAgentHarnessSection({
    required this.harnesses,
    required this.selectedHarness,
    required this.palette,
    required this.brightness,
    required this.uploading,
    required this.onSelectHarness,
    super.key,
  });

  final List<String> harnesses;
  final String selectedHarness;
  final AppPalette palette;
  final Brightness brightness;
  final bool uploading;
  final ValueChanged<String> onSelectHarness;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        ShareToAgentSectionLabel(label: 'Agent', color: muted),
        const SizedBox(height: 6),
        SingleChildScrollView(
          scrollDirection: Axis.horizontal,
          child: Row(
            children: [
              for (var i = 0; i < harnesses.length; i += 1) ...[
                if (i > 0) const SizedBox(width: 8),
                AgentLauncherChoiceChip(
                  key: shareToAgentHarnessKey(harnesses[i]),
                  leading: AgentHarnessIcon(
                    harness: harnesses[i],
                    size: 15,
                    color: selectedHarness == harnesses[i] ? foreground : muted,
                  ),
                  label: shareToAgentHarnessLabel(harnesses[i]),
                  selected: selectedHarness == harnesses[i],
                  palette: palette,
                  brightness: brightness,
                  onTap: uploading
                      ? null
                      : () => onSelectHarness(harnesses[i]),
                ),
              ],
            ],
          ),
        ),
      ],
    );
  }
}

class ShareToAgentDirectorySection extends StatelessWidget {
  const ShareToAgentDirectorySection({
    required this.node,
    required this.dirController,
    required this.dirFocusNode,
    required this.editingDir,
    required this.uploading,
    required this.palette,
    required this.brightness,
    required this.onStartEditing,
    required this.onChanged,
    required this.onSubmitted,
    required this.onSelectRecentDir,
    super.key,
  });

  final ShareToAgentNodeOption node;
  final TextEditingController dirController;
  final FocusNode dirFocusNode;
  final bool editingDir;
  final bool uploading;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onStartEditing;
  final VoidCallback onChanged;
  final VoidCallback onSubmitted;
  final ValueChanged<String> onSelectRecentDir;

  @override
  Widget build(BuildContext context) {
    final recentDirs = node.recentDirs;
    final currentExpandedDir = expandTildePath(dirController.text, node.home);

    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        AgentLauncherDirectoryField(
          fieldKey: shareToAgentDirectoryFieldKey,
          pillKey: shareToAgentDirectoryPillKey,
          dirController: dirController,
          dirFocusNode: dirFocusNode,
          editingDir: editingDir,
          enabled: !uploading,
          home: node.home,
          palette: palette,
          brightness: brightness,
          onStartEditing: onStartEditing,
          onChanged: onChanged,
          onSubmitted: onSubmitted,
        ),
        if (recentDirs.isNotEmpty) ...[
          const SizedBox(height: 8),
          AgentLauncherRecentDirsRow(
            recentDirs: recentDirs,
            home: node.home,
            currentExpandedDir: currentExpandedDir,
            keyForDir: shareToAgentRecentDirKey,
            palette: palette,
            brightness: brightness,
            enabled: !uploading,
            onSelectDir: onSelectRecentDir,
          ),
        ],
      ],
    );
  }
}

class ShareToAgentPromptField extends StatelessWidget {
  const ShareToAgentPromptField({
    required this.controller,
    required this.hasAttachments,
    required this.selectedLabel,
    required this.uploading,
    required this.foreground,
    required this.muted,
    required this.hairline,
    required this.panelElevated,
    super.key,
  });

  final TextEditingController controller;
  final bool hasAttachments;
  final String selectedLabel;
  final bool uploading;
  final Color foreground;
  final Color muted;
  final Color hairline;
  final Color panelElevated;

  @override
  Widget build(BuildContext context) {
    return AgentLauncherPromptField(
      fieldKey: shareToAgentPromptFieldKey,
      controller: controller,
      hintText: hasAttachments
          ? 'Add instructions (optional)…'
          : 'Prompt for $selectedLabel…',
      enabled: !uploading,
      foreground: foreground,
      muted: muted,
      hairline: hairline,
      panelElevated: panelElevated,
    );
  }
}

