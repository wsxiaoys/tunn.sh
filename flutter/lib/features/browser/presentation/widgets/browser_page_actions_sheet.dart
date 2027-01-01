import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';

/// The actions the page-actions (`⋮`) sheet can pop.
enum BrowserPageAction {
  reload,
  stopLoading,
  toggleStandalone,
  exitToHub,
  floatToTerminal,
  toggleCommentMode,
  toggleRewriteHost,
  copyUrl,
  findInPage,
  zoomIn,
  zoomOut,
  resetZoom,
  clearSiteData,
}

/// The compact `⋮` page-actions sheet: reload or stop loading the current page,
/// copy the current URL, find in page, step the page zoom up / down / back to
/// 100%, enter or leave fullscreen, or clear the site data. Each tile pops
/// its [BrowserPageAction] (or is disabled when the page has nothing to act on).
class BrowserPageActionsSheet extends StatelessWidget {
  const BrowserPageActionsSheet({
    required this.canCopyUrl,
    required this.canUsePage,
    required this.pageZoom,
    required this.canZoomIn,
    required this.canZoomOut,
    required this.standalone,
    required this.pageTitle,
    required this.pageUrl,
    this.showStopAction = false,
    this.showBackToWeb = false,
    this.showRewriteHost = false,
    this.canRewriteHost = false,
    this.rewriteHostEnabled = false,
    this.rewriteHostTarget,
    this.showFloatToTerminal = false,
    this.showCommentMode = false,
    this.commentModeEnabled = false,
    this.commentCount = 0,
    super.key,
  });

  /// The active page's title and URL, named in the sheet's header so the
  /// actions say which page they act on (both empty without a page).
  final String pageTitle;
  final String pageUrl;

  /// Whether there is a non-empty URL to copy.
  final bool canCopyUrl;

  /// Whether the active tab has a page (find / zoom / app need one).
  final bool canUsePage;

  /// The active tab's current page zoom (1.0 is 100%).
  final double pageZoom;

  /// Whether zooming in / out is still possible.
  final bool canZoomIn;
  final bool canZoomOut;

  /// Whether the active tab is already in fullscreen (standalone) mode.
  final bool standalone;

  /// Whether the active page is currently loading and should offer "Stop
  /// loading" instead of "Reload".
  final bool showStopAction;

  /// Whether to show the fallback "Back to Web" escape row (shown on Bookmark
  /// tabs when `onExitToHub` is wired).
  final bool showBackToWeb;

  /// Whether to show the "Rewrite Host to localhost" toggle row (shown on
  /// `*.tunn` hosts, whether `http://` or `https://`).
  final bool showRewriteHost;

  /// Whether Host rewriting can be toggled (`http://*.tunn` only).
  final bool canRewriteHost;

  /// Whether Host rewriting is currently active for the page's origin.
  final bool rewriteHostEnabled;

  /// Display target for the rewritten `Host` header (e.g. `localhost:5173`).
  final String? rewriteHostTarget;

  /// Whether to show the "Minimize to floating window" row (shown when opened
  /// from a terminal session).
  final bool showFloatToTerminal;

  /// Whether to show the "Comment mode" toggle row (shown when opened from a
  /// terminal session with agent comment handoff wired).
  final bool showCommentMode;

  /// Whether Comment mode is currently enabled on the active tab.
  final bool commentModeEnabled;

  /// Number of queued comments currently attached to the active tab.
  final int commentCount;

  /// The zoom rendered as a whole percent, e.g. `100%`.
  String get _zoomLabel => '${(pageZoom * 100).round()}%';

  @override
  Widget build(BuildContext context) {
    final pageLabel = pageTitle.isNotEmpty
        ? pageTitle
        : (browserHostOf(pageUrl) ?? 'No page open');
    return BrowserSheetBody(
      scrollable: true,
      children: [
        BrowserSheetHeader(
          leading: TunnIconWell.icon(Icons.language_rounded),
          title: pageLabel,
          subtitle: pageUrl.isEmpty ? null : formatBrowserDisplayUrl(pageUrl),
        ),
        _SheetActionTile(
          key: const ValueKey('page-action-reload'),
          enabled: canUsePage,
          icon: showStopAction ? Icons.close_rounded : Icons.refresh_rounded,
          label: showStopAction ? 'Stop loading' : 'Reload',
          onTap: canUsePage
              ? () => Navigator.of(context).pop(
                  showStopAction
                      ? BrowserPageAction.stopLoading
                      : BrowserPageAction.reload,
                )
              : null,
        ),
        _SheetActionTile(
          enabled: canUsePage,
          icon: Icons.link_rounded,
          label: 'Copy URL',
          onTap: canCopyUrl
              ? () => Navigator.of(context).pop(BrowserPageAction.copyUrl)
              : null,
        ),
        _SheetActionTile(
          enabled: canUsePage,
          icon: Icons.search_rounded,
          label: 'Find in page',
          onTap: canUsePage
              ? () => Navigator.of(context).pop(BrowserPageAction.findInPage)
              : null,
        ),
        _SheetActionTile(
          enabled: canUsePage,
          icon: Icons.text_fields_rounded,
          label: 'Page zoom',
          trailing: _ZoomStepper(
            label: _zoomLabel,
            canReset: canUsePage,
            canZoomIn: canUsePage && canZoomIn,
            canZoomOut: canUsePage && canZoomOut,
            onZoomOut: () =>
                Navigator.of(context).pop(BrowserPageAction.zoomOut),
            onReset: () =>
                Navigator.of(context).pop(BrowserPageAction.resetZoom),
            onZoomIn: () =>
                Navigator.of(context).pop(BrowserPageAction.zoomIn),
          ),
          onTap: canUsePage
              ? () => Navigator.of(context).pop(BrowserPageAction.resetZoom)
              : null,
        ),
        _SheetActionTile(
          key: const ValueKey('page-action-standalone'),
          enabled: canUsePage,
          icon: standalone
              ? Icons.fullscreen_exit_rounded
              : Icons.fullscreen_rounded,
          label: standalone ? 'Exit fullscreen' : 'Fullscreen',
          onTap: canUsePage
              ? () =>
                  Navigator.of(context).pop(BrowserPageAction.toggleStandalone)
              : null,
        ),
        if (showBackToWeb)
          _SheetActionTile(
            key: const ValueKey('page-action-back-to-web'),
            icon: Icons.arrow_back_rounded,
            label: 'Back to Web',
            onTap: () => Navigator.of(context).pop(BrowserPageAction.exitToHub),
          ),
        if (showFloatToTerminal)
          _SheetActionTile(
            key: const ValueKey('page-action-float'),
            enabled: canCopyUrl,
            icon: Icons.picture_in_picture_alt_rounded,
            label: 'Minimize to floating window',
            onTap: canCopyUrl
                ? () => Navigator.of(
                    context,
                  ).pop(BrowserPageAction.floatToTerminal)
                : null,
          ),
        if (showCommentMode)
          _SheetActionTile(
            key: const ValueKey('page-action-comment-mode'),
            enabled: canUsePage,
            icon: Icons.chat_bubble_outline_rounded,
            label: 'Comment mode',
            subtitle: commentCount > 0
                ? '$commentCount queued comment${commentCount == 1 ? '' : 's'}'
                : 'Annotate page & send to agent',
            trailing: Switch.adaptive(
              key: const ValueKey('page-action-comment-mode-switch'),
              value: canUsePage && commentModeEnabled,
              onChanged: canUsePage
                  ? (_) => Navigator.of(
                      context,
                    ).pop(BrowserPageAction.toggleCommentMode)
                  : null,
            ),
            onTap: canUsePage
                ? () => Navigator.of(
                    context,
                  ).pop(BrowserPageAction.toggleCommentMode)
                : null,
          ),
        if (showRewriteHost)
          _SheetActionTile(
            key: const ValueKey('page-action-rewrite-host'),
            enabled: canRewriteHost,
            icon: Icons.swap_horiz_rounded,
            label: 'Rewrite Host to localhost',
            subtitle: !canRewriteHost
                ? 'Only available for http:// pages'
                : rewriteHostEnabled
                ? 'Sending Host: ${rewriteHostTarget ?? 'localhost'}'
                : 'Bypass dev server host checks',
            trailing: Switch.adaptive(
              key: const ValueKey('page-action-rewrite-host-switch'),
              value: canRewriteHost && rewriteHostEnabled,
              onChanged: canRewriteHost
                  ? (_) => Navigator.of(
                      context,
                    ).pop(BrowserPageAction.toggleRewriteHost)
                  : null,
            ),
            onTap: canRewriteHost
                ? () => Navigator.of(
                    context,
                  ).pop(BrowserPageAction.toggleRewriteHost)
                : null,
          ),
        const BrowserSheetDivider(key: ValueKey('page-actions-divider')),
        _SheetActionTile(
          icon: Icons.delete_outline_rounded,
          label: 'Clear site data',
          labelKey: const ValueKey('clear-site-data-label'),
          destructive: true,
          onTap: () =>
              Navigator.of(context).pop(BrowserPageAction.clearSiteData),
        ),
      ],
    );
  }
}

/// The `A− / 100% / A+` page-zoom stepper: one bounded capsule holding two
/// 40×40 controls around a compact, tappable percentage (which resets to 100%).
class _ZoomStepper extends StatelessWidget {
  const _ZoomStepper({
    required this.label,
    required this.canReset,
    required this.canZoomIn,
    required this.canZoomOut,
    required this.onZoomOut,
    required this.onReset,
    required this.onZoomIn,
  });

  /// The zoom rendered as a whole percent, e.g. `100%`.
  final String label;
  final bool canReset;
  final bool canZoomIn;
  final bool canZoomOut;
  final VoidCallback onZoomOut;
  final VoidCallback onReset;
  final VoidCallback onZoomIn;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return Container(
      key: const ValueKey('page-zoom-stepper'),
      decoration: BoxDecoration(
        color: scheme.surfaceContainerLowest,
        borderRadius: BorderRadius.circular(TunnRadius.control),
        border: Border.all(color: scheme.outlineVariant),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          _ZoomStepButton(
            tooltip: 'Zoom out',
            icon: Icons.text_decrease_rounded,
            onPressed: canZoomOut ? onZoomOut : null,
          ),
          TextButton(
            key: const ValueKey('page-zoom-reset'),
            onPressed: canReset ? onReset : null,
            style: TextButton.styleFrom(
              foregroundColor: scheme.onSurface,
              minimumSize: const Size(52, 40),
              padding: const EdgeInsets.symmetric(horizontal: TunnSpace.xs),
              tapTargetSize: MaterialTapTargetSize.shrinkWrap,
              visualDensity: VisualDensity.compact,
            ),
            child: Text(
              label,
              key: const ValueKey('page-zoom-label'),
              style: theme.textTheme.labelLarge?.copyWith(
                fontFeatures: const [FontFeature.tabularFigures()],
              ),
            ),
          ),
          _ZoomStepButton(
            tooltip: 'Zoom in',
            icon: Icons.text_increase_rounded,
            onPressed: canZoomIn ? onZoomIn : null,
          ),
        ],
      ),
    );
  }
}

/// One 40×40 control of the [_ZoomStepper]'s bounded pill.
class _ZoomStepButton extends StatelessWidget {
  const _ZoomStepButton({
    required this.tooltip,
    required this.icon,
    required this.onPressed,
  });

  final String tooltip;
  final IconData icon;
  final VoidCallback? onPressed;

  @override
  Widget build(BuildContext context) {
    return IconButton(
      tooltip: tooltip,
      icon: Icon(icon, size: 20),
      onPressed: onPressed,
      style: IconButton.styleFrom(
        minimumSize: const Size(40, 40),
        padding: EdgeInsets.zero,
        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
      ),
    );
  }
}

/// One action row in a browser sheet: a muted 22pt glyph, a 15pt label and an
/// optional trailing widget, at one row height. [destructive]
/// tints the glyph and label with the danger colour.
class _SheetActionTile extends StatelessWidget {
  const _SheetActionTile({
    required this.icon,
    required this.label,
    required this.onTap,
    this.subtitle,
    this.enabled = true,
    this.trailing,
    this.destructive = false,
    this.labelKey,
    super.key,
  });

  final IconData icon;
  final String label;
  final String? subtitle;
  final VoidCallback? onTap;
  final bool enabled;
  final Widget? trailing;
  final bool destructive;
  final Key? labelKey;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final danger = scheme.error;
    return ListTile(
      enabled: enabled,
      minTileHeight: 52,
      contentPadding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
      horizontalTitleGap: TunnSpace.lg,
      minLeadingWidth: 24,
      leading: Icon(
        icon,
        size: 22,
        color: destructive ? danger : scheme.onSurfaceVariant,
      ),
      title: Text(
        label,
        key: labelKey,
        style: theme.textTheme.bodyLarge?.copyWith(
          fontSize: 15,
          color: destructive ? danger : null,
        ),
      ),
      subtitle: subtitle == null
          ? null
          : Text(
              subtitle!,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: theme.textTheme.bodySmall?.copyWith(
                color: scheme.onSurfaceVariant,
              ),
            ),
      trailing: trailing,
      onTap: onTap,
    );
  }
}

/// The hairline that separates groups inside a browser sheet, inset to the
/// rows' content edges.
class BrowserSheetDivider extends StatelessWidget {
  const BrowserSheetDivider({super.key});

  @override
  Widget build(BuildContext context) {
    return const Padding(
      padding: EdgeInsets.symmetric(vertical: TunnSpace.xs),
      child: Divider(height: 1, indent: TunnSpace.lg, endIndent: TunnSpace.lg),
    );
  }
}
