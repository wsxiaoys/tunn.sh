import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';

/// Embeddable Live Activity (iOS) / Live Status Notification (Android) settings
/// section for the Appearance sheet, with an Option A preview card and opt-in
/// toggle.
class LiveActivitySection extends StatelessWidget {
  const LiveActivitySection({required this.controller, super.key});

  final LiveActivityController controller;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        final isAndroid = controller.platform == 'android';
        final toggleTitle = isAndroid
            ? 'Live Status Notification'
            : 'Live Activity';
        final permissionDenied =
            controller.authorizationStatus == PushAuthorizationStatus.denied;

        return Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Row(
              children: [
                Expanded(
                  child: TunnSectionLabel(
                    isAndroid ? 'Live Status' : 'Live Activity',
                  ),
                ),
                const SizedBox(width: TunnSpace.sm),
                Text(
                  'Preview',
                  style: theme.textTheme.labelSmall?.copyWith(
                    color: scheme.onSurfaceVariant,
                  ),
                ),
              ],
            ),
            const SizedBox(height: 10),
            const LiveActivityOptionAPreviewCard(),
            const SizedBox(height: 12),
            Material(
              color: scheme.surface,
              clipBehavior: Clip.antiAlias,
              shape: RoundedRectangleBorder(
                borderRadius: BorderRadius.circular(TunnRadius.tile),
                side: BorderSide(color: scheme.outlineVariant),
              ),
              child: SwitchListTile.adaptive(
                key: const ValueKey('live-activity-toggle'),
                value: controller.isEnabled,
                onChanged: controller.isUpdating
                    ? null
                    : (value) => unawaited(controller.setEnabled(value)),
                contentPadding: const EdgeInsets.symmetric(
                  horizontal: TunnSpace.lg,
                  vertical: TunnSpace.xs,
                ),
                title: Text(
                  toggleTitle,
                  style: theme.textTheme.titleSmall?.copyWith(
                    fontSize: 15,
                    fontWeight: FontWeight.w600,
                  ),
                ),
                subtitle: Text(
                  controller.isEnabled
                      ? 'Syncing aggregate room counts'
                      : 'Off by default · Opt-in only',
                  style: theme.textTheme.bodySmall?.copyWith(
                    color: scheme.onSurfaceVariant,
                  ),
                ),
              ),
            ),
            if (permissionDenied) ...[
              const SizedBox(height: 12),
              Container(
                key: const ValueKey('live-activity-permission-denied'),
                padding: const EdgeInsets.fromLTRB(
                  TunnSpace.md,
                  TunnSpace.sm,
                  TunnSpace.sm,
                  TunnSpace.sm,
                ),
                decoration: BoxDecoration(
                  color: scheme.surface,
                  borderRadius: BorderRadius.circular(TunnRadius.tile),
                  border: Border.all(color: scheme.outlineVariant),
                ),
                child: Row(
                  children: [
                    Icon(
                      Icons.notifications_off_outlined,
                      size: 18,
                      color: scheme.onSurfaceVariant,
                    ),
                    const SizedBox(width: TunnSpace.sm),
                    Expanded(
                      child: Text(
                        'System notifications are disabled.',
                        style: theme.textTheme.bodySmall?.copyWith(
                          color: scheme.onSurfaceVariant,
                        ),
                      ),
                    ),
                    TextButton(
                      key: const ValueKey('live-activity-open-settings'),
                      onPressed: () =>
                          unawaited(controller.openSystemSettings()),
                      child: const Text('Open System Settings'),
                    ),
                  ],
                ),
              ),
            ],
          ],
        );
      },
    );
  }
}

/// Embedded preview of the Option A — Minimalist Numeric Pulse card, pinned to
/// `AppPalette.tunn` dark and light tokens so the user sees the exact Lock
/// Screen / notification aesthetic before opting in.
class LiveActivityOptionAPreviewCard extends StatelessWidget {
  const LiveActivityOptionAPreviewCard({super.key});

  static const Color _darkBg = Color(0xFF1C1C1C);
  static const Color _darkBorder = Color(0xFF2C2C2C);
  static const Color _darkText = Color(0xFFE4E4E4);
  static const Color _darkSubtitle = Color(0xFF8A8A8A);
  static const Color _darkBlocked = Color(0xFFED947E);

  static const Color _lightBg = Color(0xFFFFFFFF);
  static const Color _lightBorder = Color(0xFFDADAD6);
  static const Color _lightText = Color(0xFF1F1F1F);
  static const Color _lightSubtitle = Color(0xFF6B6B6B);
  static const Color _lightBlocked = Color(0xFFAD4B25);

  @override
  Widget build(BuildContext context) {
    final isDark = Theme.of(context).brightness == Brightness.dark;
    final bg = isDark ? _darkBg : _lightBg;
    final border = isDark ? _darkBorder : _lightBorder;
    final primaryText = isDark ? _darkText : _lightText;
    final subtitleText = isDark ? _darkSubtitle : _lightSubtitle;
    final blockedColor = isDark ? _darkBlocked : _lightBlocked;

    return Container(
      key: const ValueKey('live-activity-preview-card'),
      padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 13),
      decoration: BoxDecoration(
        color: bg,
        borderRadius: BorderRadius.circular(18),
        border: Border.all(color: border),
      ),
      child: Row(
        children: [
          TunnGlyph(size: 34, color: blockedColor),
          const SizedBox(width: 12),
          Expanded(
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Text(
                  '1 blocked  1 done  2 working',
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    color: primaryText,
                    fontSize: 15,
                    fontWeight: FontWeight.w600,
                    fontFeatures: const [FontFeature.tabularFigures()],
                  ),
                ),
                const SizedBox(height: 2),
                Text(
                  'Input needed, tap for Inbox',
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(color: subtitleText, fontSize: 12),
                ),
              ],
            ),
          ),
          const SizedBox(width: 10),
          TunnStatusPill(label: 'Blocked', color: blockedColor, compact: true),
        ],
      ),
    );
  }
}
