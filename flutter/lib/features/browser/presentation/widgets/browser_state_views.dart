import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// The shortcut list the load-error view's `Shortcuts` escape opens.
class BrowserNodesSheet extends StatelessWidget {
  const BrowserNodesSheet({required this.nodes, super.key});

  final List<RoomNode> nodes;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return BrowserSheetBody(
      scrollable: true,
      children: [
        const BrowserSheetHeader(
          title: 'Shortcuts',
          subtitle: 'Open a port on one of the room’s nodes',
        ),
        if (nodes.isEmpty)
          Padding(
            padding: const EdgeInsets.fromLTRB(
              TunnSpace.lg,
              0,
              TunnSpace.lg,
              TunnSpace.lg,
            ),
            child: Text(
              'No nodes are online in this room yet.',
              style: theme.textTheme.bodyMedium?.copyWith(
                color: theme.colorScheme.onSurfaceVariant,
              ),
            ),
          )
        else
          for (final node in nodes)
            ListTile(
              minTileHeight: tunnRowMinHeight,
              contentPadding: const EdgeInsets.symmetric(
                horizontal: TunnSpace.lg,
              ),
              horizontalTitleGap: TunnSpace.md,
              leading: TunnIconWell.icon(Icons.computer_rounded),
              title: Text(node.name, style: TunnListRow.titleStyleOf(context)),
              subtitle: Text(
                '${node.name}.tunn:<port>',
                style: theme.textTheme.bodySmall?.copyWith(
                  color: theme.colorScheme.onSurfaceVariant,
                ),
              ),
              trailing: Icon(
                Icons.chevron_right_rounded,
                color: theme.colorScheme.onSurfaceVariant,
              ),
              onTap: () => Navigator.of(context).pop(node),
            ),
      ],
    );
  }
}

/// The one layout every full-page browser state uses (load error, connecting,
/// proxy unavailable): on the page canvas, a 56pt round badge, a title, an
/// optional muted message, the actions, and an optional fine-print detail —
/// always at the same spacing and type scale.
class BrowserStateView extends StatelessWidget {
  const BrowserStateView({
    required this.badge,
    required this.title,
    this.titleKey,
    this.message,
    this.messageKey,
    this.actions = const <Widget>[],
    this.detail,
    this.detailKey,
    this.badgeColor,
    super.key,
  });

  /// The glyph (or spinner) inside the round badge.
  final Widget badge;

  /// Tints the badge (e.g. danger for a broken engine); null is neutral.
  final Color? badgeColor;
  final String title;
  final Key? titleKey;
  final String? message;
  final Key? messageKey;
  final List<Widget> actions;
  final String? detail;
  final Key? detailKey;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final message = this.message;
    final detail = this.detail;
    final tint = badgeColor;
    return ColoredBox(
      color: theme.scaffoldBackgroundColor,
      child: Center(
        child: SingleChildScrollView(
          padding: const EdgeInsets.symmetric(
            horizontal: TunnSpace.xxl,
            vertical: TunnSpace.xl,
          ),
          child: ConstrainedBox(
            constraints: const BoxConstraints(maxWidth: 320),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              children: [
                Container(
                  width: 56,
                  height: 56,
                  alignment: Alignment.center,
                  decoration: BoxDecoration(
                    shape: BoxShape.circle,
                    color: tint != null
                        ? tint.withValues(alpha: 0.12)
                        : scheme.surfaceContainerHighest,
                    border: Border.all(
                      color: tint != null
                          ? tint.withValues(alpha: 0.3)
                          : scheme.outlineVariant,
                    ),
                  ),
                  child: IconTheme.merge(
                    data: IconThemeData(
                      size: 26,
                      color: tint ?? scheme.onSurfaceVariant,
                    ),
                    child: badge,
                  ),
                ),
                const SizedBox(height: TunnSpace.lg),
                Text(
                  title,
                  key: titleKey,
                  textAlign: TextAlign.center,
                  style: theme.textTheme.titleMedium,
                ),
                if (message != null && message.isNotEmpty) ...[
                  const SizedBox(height: TunnSpace.sm),
                  Text(
                    message,
                    key: messageKey,
                    textAlign: TextAlign.center,
                    style: theme.textTheme.bodyMedium?.copyWith(
                      color: scheme.onSurfaceVariant,
                    ),
                  ),
                ],
                if (actions.isNotEmpty) ...[
                  const SizedBox(height: TunnSpace.xl),
                  for (var i = 0; i < actions.length; i++) ...[
                    if (i > 0) const SizedBox(height: TunnSpace.sm),
                    SizedBox(width: 200, child: actions[i]),
                  ],
                ],
                if (detail != null && detail.isNotEmpty) ...[
                  const SizedBox(height: TunnSpace.xl),
                  Text(
                    detail,
                    key: detailKey,
                    textAlign: TextAlign.center,
                    maxLines: 3,
                    overflow: TextOverflow.ellipsis,
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: scheme.onSurfaceVariant.withValues(alpha: 0.8),
                    ),
                  ),
                ],
              ],
            ),
          ),
        ),
      ),
    );
  }
}

/// The full-page load-failure state shown over the web view: the concise
/// headline, the actionable hint, `Retry` plus a `Shortcuts` escape, and the muted
/// technical detail, so a failed navigation is a calm page on the canvas rather
/// than a blinding white `WKWebView`.
class BrowserLoadErrorView extends StatelessWidget {
  const BrowserLoadErrorView({
    required this.title,
    required this.hint,
    required this.message,
    required this.offline,
    this.sleeping = false,
    required this.onRetry,
    required this.onNodes,
    super.key,
  });

  /// The concise headline, e.g. `Can't reach gpu.tunn`, `gpu is sleeping`, or
  /// `gpu is offline`.
  final String title;

  /// The actionable advice for the failure, or null when there is none.
  final String? hint;

  /// The technical error detail, shown muted beneath the actions.
  final String message;

  /// Whether the failing host is a room node the room reports as offline, which
  /// swaps the icon from a generic unreachable page to a severed connection.
  final bool offline;

  /// Whether the failing host is a room node the room reports as sleeping,
  /// which shows a sleep icon instead of a severed connection.
  final bool sleeping;

  final VoidCallback onRetry;
  final VoidCallback onNodes;

  @override
  Widget build(BuildContext context) {
    final icon = sleeping
        ? Icons.bedtime_rounded
        : offline
        ? Icons.wifi_off_rounded
        : Icons.cloud_off_rounded;
    return BrowserStateView(
      badge: Icon(icon),
      title: title,
      titleKey: const ValueKey('load-error-title'),
      message: hint,
      messageKey: const ValueKey('load-error-hint'),
      actions: [
        FilledButton.icon(
          key: const ValueKey('load-error-retry'),
          onPressed: onRetry,
          style: FilledButton.styleFrom(minimumSize: const Size.fromHeight(46)),
          icon: const Icon(Icons.refresh_rounded, size: 18),
          label: const Text('Retry'),
        ),
        TextButton.icon(
          key: const ValueKey('load-error-nodes'),
          onPressed: onNodes,
          style: TextButton.styleFrom(minimumSize: const Size.fromHeight(46)),
          icon: const Icon(Icons.computer_rounded, size: 18),
          label: const Text('Shortcuts'),
        ),
      ],
      detail: message,
      detailKey: const ValueKey('load-error-detail'),
    );
  }
}

/// The connecting state shown on a fresh load before the page has painted
/// anything: the same badge with a spinner in it and `Connecting to <host>…`,
/// so the viewport never looks like a frozen black screen.
class BrowserConnectingOverlay extends StatelessWidget {
  const BrowserConnectingOverlay({required this.host, super.key});

  /// The host being dialed, or `""` when the tab has no host yet.
  final String host;

  @override
  Widget build(BuildContext context) {
    return TunnSurfaceOverlay(
      backgroundColor: Theme.of(context).colorScheme.surface,
      loading: true,
      framedIndicator: true,
      title: host.isEmpty ? 'Connecting…' : 'Connecting to $host…',
      titleKey: const ValueKey('connecting-label'),
    );
  }
}

/// The proxy could not start (native engine missing or a bridge error).
class BrowserUnavailableState extends StatelessWidget {
  const BrowserUnavailableState({
    required this.message,
    required this.onRetry,
    super.key,
  });

  final String message;
  final VoidCallback onRetry;

  @override
  Widget build(BuildContext context) {
    return BrowserStateView(
      badge: const Icon(Icons.public_off_rounded),
      badgeColor: Theme.of(context).colorScheme.error,
      title: 'Browsing is unavailable',
      message: message,
      actions: [
        FilledButton.icon(
          onPressed: onRetry,
          style: FilledButton.styleFrom(minimumSize: const Size.fromHeight(46)),
          icon: const Icon(Icons.refresh_rounded, size: 18),
          label: const Text('Retry'),
        ),
      ],
    );
  }
}

/// Rendered where no native platform view is available (a test, or a build
/// without a native WebView factory).
class UnsupportedBrowserBody extends StatelessWidget {
  const UnsupportedBrowserBody({super.key});

  @override
  Widget build(BuildContext context) {
    return const Center(
      child: Text(
        'Browsing is available on iOS and Android.',
        textAlign: TextAlign.center,
      ),
    );
  }
}
