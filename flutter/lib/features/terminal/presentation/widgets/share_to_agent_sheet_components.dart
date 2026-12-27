import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/share_to_agent_model.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet_keys.dart';

class ShareToAgentSectionLabel extends StatelessWidget {
  const ShareToAgentSectionLabel({
    required this.label,
    required this.color,
    super.key,
  });

  final String label;
  final Color color;

  @override
  Widget build(BuildContext context) {
    return Text(
      label,
      style: TextStyle(
        color: color,
        fontSize: 11,
        fontWeight: FontWeight.w700,
        letterSpacing: 0.3,
      ),
    );
  }
}

class ShareToAgentNodeChip extends StatelessWidget {
  const ShareToAgentNodeChip({
    required this.node,
    required this.selected,
    required this.palette,
    required this.brightness,
    required this.onTap,
    super.key,
  });

  final ShareToAgentNodeOption node;
  final bool selected;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final enabled = node.isSelectable && onTap != null;
    final textColor = !node.isSelectable
        ? muted.withValues(alpha: 0.5)
        : (selected ? foreground : muted);

    return Material(
      color: selected
          ? foreground.withValues(alpha: 0.14)
          : palette.panelElevatedFor(brightness),
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(8),
        side: BorderSide(
          color: selected ? foreground.withValues(alpha: 0.65) : hairline,
        ),
      ),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: enabled ? onTap : null,
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 11, vertical: 8),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              Container(
                width: 7,
                height: 7,
                decoration: BoxDecoration(
                  shape: BoxShape.circle,
                  color: node.isOnline
                      ? palette.success
                      : node.isSleeping
                      ? palette.warningFor(brightness)
                      : muted.withValues(alpha: 0.4),
                ),
              ),
              const SizedBox(width: 7),
              Text(
                node.name,
                style: TextStyle(
                  color: textColor,
                  fontSize: 13,
                  fontWeight: selected ? FontWeight.w700 : FontWeight.w500,
                ),
              ),
              if (!node.isOnline) ...[
                const SizedBox(width: 5),
                Text(
                  node.isSleeping ? 'sleeping' : 'offline',
                  style: TextStyle(
                    color: node.isSleeping
                        ? (selected
                              ? foreground.withValues(alpha: 0.7)
                              : muted.withValues(alpha: 0.75))
                        : muted.withValues(alpha: 0.45),
                    fontSize: 11,
                  ),
                ),
              ],
              if (selected) ...[
                const SizedBox(width: 5),
                Icon(Icons.check_rounded, size: 15, color: foreground),
              ],
            ],
          ),
        ),
      ),
    );
  }
}

class ShareToAgentNoOnlineNodesBanner extends StatelessWidget {
  const ShareToAgentNoOnlineNodesBanner({
    required this.foreground,
    required this.muted,
    required this.hairline,
    required this.panelElevated,
    super.key,
  });

  final Color foreground;
  final Color muted;
  final Color hairline;
  final Color panelElevated;

  @override
  Widget build(BuildContext context) {
    return Container(
      key: shareToAgentNoOnlineNodesKey,
      padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 10),
      decoration: BoxDecoration(
        color: panelElevated,
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: hairline),
      ),
      child: Row(
        children: [
          Icon(Icons.cloud_off_rounded, size: 18, color: muted),
          const SizedBox(width: 10),
          Expanded(
            child: Text(
              'No online nodes available. Bring a machine online to start a new agent tab.',
              style: TextStyle(color: foreground, fontSize: 12, height: 1.35),
            ),
          ),
        ],
      ),
    );
  }
}

class ShareToAgentNoAgentsBanner extends StatelessWidget {
  const ShareToAgentNoAgentsBanner({
    required this.nodeName,
    required this.foreground,
    required this.muted,
    required this.hairline,
    required this.panelElevated,
    super.key,
  });

  final String nodeName;
  final Color foreground;
  final Color muted;
  final Color hairline;
  final Color panelElevated;

  @override
  Widget build(BuildContext context) {
    return Container(
      key: shareToAgentNoAgentsKey,
      padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 10),
      decoration: BoxDecoration(
        color: panelElevated,
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: hairline),
      ),
      child: Row(
        children: [
          Icon(Icons.smart_toy_outlined, size: 18, color: muted),
          const SizedBox(width: 10),
          Expanded(
            child: Text(
              'No coding agents available on $nodeName.',
              style: TextStyle(color: foreground, fontSize: 12, height: 1.35),
            ),
          ),
        ],
      ),
    );
  }
}

class ShareToAgentUploadingBanner extends StatelessWidget {
  const ShareToAgentUploadingBanner({
    required this.count,
    required this.uploadDirDisplay,
    required this.selectedLabel,
    required this.fraction,
    required this.statusText,
    required this.foreground,
    required this.muted,
    required this.hairline,
    required this.panelElevated,
    required this.accent,
    super.key,
  });

  final int count;
  final String uploadDirDisplay;
  final String selectedLabel;
  final double? fraction;
  final String? statusText;
  final Color foreground;
  final Color muted;
  final Color hairline;
  final Color panelElevated;
  final Color accent;

  @override
  Widget build(BuildContext context) {
    final fileWord = count == 1 ? 'file' : 'files';
    final headline = (statusText != null && statusText!.trim().isNotEmpty)
        ? statusText!.trim()
        : (count > 0
              ? 'Uploading $count $fileWord…'
              : 'Starting $selectedLabel…');
    return Container(
      key: shareToAgentUploadingBannerKey,
      padding: const EdgeInsets.all(10),
      decoration: BoxDecoration(
        color: panelElevated,
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: hairline),
      ),
      child: Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          Text(
            headline,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: TextStyle(
              color: foreground,
              fontSize: 12,
              fontWeight: FontWeight.w600,
            ),
          ),
          if (count > 0) ...[
            const SizedBox(height: 2),
            Text(
              uploadDirDisplay,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: muted,
                fontSize: 11,
                fontFamily: kMonospaceFontFamily,
                fontFamilyFallback: kMonospaceFontFallback,
              ),
            ),
          ],
          const SizedBox(height: 8),
          ClipRRect(
            borderRadius: BorderRadius.circular(4),
            child: LinearProgressIndicator(
              value: fraction,
              minHeight: 4,
              color: accent,
              backgroundColor: muted.withValues(alpha: 0.2),
            ),
          ),
        ],
      ),
    );
  }
}

class ShareToAgentSubmitErrorBanner extends StatelessWidget {
  const ShareToAgentSubmitErrorBanner({
    required this.message,
    required this.danger,
    required this.foreground,
    super.key,
  });

  final String message;
  final Color danger;
  final Color foreground;

  @override
  Widget build(BuildContext context) {
    return Container(
      key: shareToAgentErrorBannerKey,
      padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 8),
      decoration: BoxDecoration(
        color: danger.withValues(alpha: 0.12),
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: danger.withValues(alpha: 0.45)),
      ),
      child: Row(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Padding(
            padding: const EdgeInsets.only(top: 1),
            child: Icon(Icons.error_outline_rounded, size: 16, color: danger),
          ),
          const SizedBox(width: 8),
          Expanded(
            child: Text(
              message,
              style: TextStyle(color: foreground, fontSize: 12, height: 1.35),
            ),
          ),
        ],
      ),
    );
  }
}

class ShareToAgentChoiceChip extends StatelessWidget {
  const ShareToAgentChoiceChip({
    required this.label,
    required this.selected,
    required this.palette,
    required this.brightness,
    required this.onTap,
    this.leading,
    this.compact = false,
    super.key,
  });

  final Widget? leading;
  final String label;
  final bool selected;
  final bool compact;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    return Material(
      color: selected
          ? foreground.withValues(alpha: 0.14)
          : palette.panelElevatedFor(brightness),
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(8),
        side: BorderSide(
          color: selected ? foreground.withValues(alpha: 0.65) : hairline,
        ),
      ),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: onTap,
        child: Padding(
          padding: EdgeInsets.symmetric(
            horizontal: compact ? 10 : 12,
            vertical: compact ? 6 : 8,
          ),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              if (leading != null) ...[
                leading!,
                const SizedBox(width: 7),
              ],
              Text(
                label,
                style: TextStyle(
                  color: selected ? foreground : muted,
                  fontSize: compact ? 12 : 13,
                  fontWeight: selected ? FontWeight.w700 : FontWeight.w500,
                ),
              ),
              if (selected && !compact) ...[
                const SizedBox(width: 5),
                Icon(Icons.check_rounded, size: 15, color: foreground),
              ],
            ],
          ),
        ),
      ),
    );
  }
}
