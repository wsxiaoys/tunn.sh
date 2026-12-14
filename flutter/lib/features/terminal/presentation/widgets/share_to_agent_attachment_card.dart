import 'package:flutter/material.dart';
import 'package:tunn_app/features/terminal/domain/share_to_agent_model.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet_keys.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_upload_sheet.dart'
    show formatUploadSize;

class ShareToAgentAttachmentCard extends StatelessWidget {
  const ShareToAgentAttachmentCard({
    required this.attachment,
    required this.foreground,
    required this.muted,
    required this.hairline,
    required this.panelElevated,
    required this.accent,
    required this.disabled,
    required this.onAnnotate,
    required this.onRemove,
    super.key,
  });

  final ShareToAgentAttachment attachment;
  final Color foreground;
  final Color muted;
  final Color hairline;
  final Color panelElevated;
  final Color accent;
  final bool disabled;
  final VoidCallback? onAnnotate;
  final VoidCallback onRemove;

  @override
  Widget build(BuildContext context) {
    return Container(
      constraints: const BoxConstraints(maxWidth: 280),
      padding: const EdgeInsets.fromLTRB(8, 8, 6, 8),
      decoration: BoxDecoration(
        color: panelElevated,
        borderRadius: BorderRadius.circular(10),
        border: Border.all(
          color: attachment.markupApplied
              ? accent.withValues(alpha: 0.6)
              : hairline,
        ),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          _buildPreview(),
          const SizedBox(width: 8),
          Flexible(
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Text(
                  attachment.fileName,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    color: foreground,
                    fontSize: 12,
                    fontWeight: FontWeight.w600,
                  ),
                ),
                const SizedBox(height: 2),
                Wrap(
                  spacing: 6,
                  runSpacing: 2,
                  crossAxisAlignment: WrapCrossAlignment.center,
                  children: [
                    Text(
                      formatUploadSize(attachment.sizeBytes),
                      style: TextStyle(color: muted, fontSize: 11),
                    ),
                    if (attachment.markupApplied)
                      Container(
                        padding: const EdgeInsets.symmetric(
                          horizontal: 5,
                          vertical: 1,
                        ),
                        decoration: BoxDecoration(
                          color: accent.withValues(alpha: 0.16),
                          borderRadius: BorderRadius.circular(4),
                        ),
                        child: Text(
                          'Marked up',
                          style: TextStyle(
                            color: accent,
                            fontSize: 10,
                            fontWeight: FontWeight.w700,
                          ),
                        ),
                      ),
                  ],
                ),
              ],
            ),
          ),
          if (onAnnotate != null) ...[
            const SizedBox(width: 4),
            IconButton(
              key: shareToAgentAttachmentAnnotateKey(attachment.id),
              tooltip: 'Markup image',
              visualDensity: VisualDensity.compact,
              constraints: const BoxConstraints.tightFor(width: 28, height: 28),
              padding: EdgeInsets.zero,
              iconSize: 16,
              color: attachment.markupApplied ? accent : muted,
              icon: const Icon(Icons.edit_outlined),
              onPressed: disabled ? null : onAnnotate,
            ),
          ],
          IconButton(
            key: shareToAgentAttachmentRemoveKey(attachment.id),
            tooltip: 'Remove',
            visualDensity: VisualDensity.compact,
            constraints: const BoxConstraints.tightFor(width: 28, height: 28),
            padding: EdgeInsets.zero,
            iconSize: 16,
            color: muted,
            icon: const Icon(Icons.close_rounded),
            onPressed: disabled ? null : onRemove,
          ),
        ],
      ),
    );
  }

  Widget _buildPreview() {
    if (attachment.isImage && attachment.thumbnailBytes != null) {
      return ClipRRect(
        borderRadius: BorderRadius.circular(6),
        child: Image.memory(
          attachment.thumbnailBytes!,
          width: 38,
          height: 38,
          fit: BoxFit.cover,
          errorBuilder: (_, _, _) => _placeholderIcon(),
        ),
      );
    }
    return _placeholderIcon();
  }

  Widget _placeholderIcon() {
    return Container(
      width: 38,
      height: 38,
      decoration: BoxDecoration(
        color: foreground.withValues(alpha: 0.08),
        borderRadius: BorderRadius.circular(6),
      ),
      child: Icon(
        attachment.isImage
            ? Icons.image_outlined
            : Icons.insert_drive_file_outlined,
        size: 18,
        color: muted,
      ),
    );
  }
}
