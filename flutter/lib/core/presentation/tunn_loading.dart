import 'package:flutter/material.dart';

/// Identifies who triggered an active refresh so competing indicators (for
/// example a pull-to-refresh [RefreshIndicator] vs an AppBar refresh button)
/// never spin at the same time.
enum RefreshTrigger {
  /// No refresh is currently in flight.
  none,

  /// Initial/cold-start sync while cached content is already on screen.
  initial,

  /// Explicit user tap on a refresh button.
  manual,

  /// Pull-to-refresh gesture owned by a [RefreshIndicator].
  pull,
}

/// Shared refresh icon button that swaps its glyph for an inline spinner and
/// disables repeat taps while [busy].
///
/// When [suppressed] is true (e.g. a [RefreshIndicator] already owns the active
/// pull-to-refresh animation), the button stays disabled without showing a
/// second spinner.
class TunnRefreshButton extends StatelessWidget {
  const TunnRefreshButton({
    required this.busy,
    required this.onPressed,
    this.suppressed = false,
    this.tooltip = 'Refresh',
    this.color,
    this.iconSize = 20,
    this.spinnerSize = 16,
    this.spinnerStrokeWidth = 2,
    this.style,
    this.visualDensity,
    super.key,
  });

  final bool busy;
  final bool suppressed;
  final VoidCallback? onPressed;
  final String tooltip;
  final Color? color;
  final double iconSize;
  final double spinnerSize;
  final double spinnerStrokeWidth;
  final ButtonStyle? style;
  final VisualDensity? visualDensity;

  @override
  Widget build(BuildContext context) {
    final showSpinner = busy && !suppressed;
    return IconButton(
      tooltip: tooltip,
      color: color,
      visualDensity: visualDensity,
      style: style,
      onPressed: busy ? null : onPressed,
      icon: showSpinner
          ? SizedBox.square(
              dimension: spinnerSize,
              child: CircularProgressIndicator(
                strokeWidth: spinnerStrokeWidth,
                color: color,
              ),
            )
          : Icon(Icons.refresh_rounded, size: iconSize),
    );
  }
}

/// Shared full-surface status/loading layout used across Terminal, Browser, and
/// cold-start states so transitions between adjacent loading phases (e.g. proxy
/// startup -> page connecting, or reconnecting -> tab switching) stay visually
/// coherent with at most one spinner.
class TunnSurfaceOverlay extends StatelessWidget {
  const TunnSurfaceOverlay({
    required this.title,
    this.titleKey,
    this.subtitle,
    this.subtitleKey,
    this.loading = false,
    this.indicator,
    this.framedIndicator = false,
    this.spinnerSize = 22,
    this.spinnerStrokeWidth = 2.2,
    this.spinnerColor,
    this.backgroundColor,
    this.titleStyle,
    this.subtitleStyle,
    this.body,
    this.actions = const [],
    this.maxWidth = 340,
    super.key,
  });

  final String title;
  final Key? titleKey;
  final String? subtitle;
  final Key? subtitleKey;
  final bool loading;
  final Widget? indicator;
  final bool framedIndicator;
  final double spinnerSize;
  final double spinnerStrokeWidth;
  final Color? spinnerColor;
  final Color? backgroundColor;
  final TextStyle? titleStyle;
  final TextStyle? subtitleStyle;
  final Widget? body;
  final List<Widget> actions;
  final double maxWidth;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final resolvedIndicator =
        indicator ??
        (loading
            ? SizedBox.square(
                dimension: spinnerSize,
                child: CircularProgressIndicator(
                  strokeWidth: spinnerStrokeWidth,
                  color: spinnerColor,
                ),
              )
            : null);

    Widget? badge = resolvedIndicator;
    if (badge != null && framedIndicator) {
      badge = Container(
        width: 56,
        height: 56,
        decoration: BoxDecoration(
          color: scheme.surfaceContainerHigh,
          shape: BoxShape.circle,
          border: Border.all(
            color: scheme.outlineVariant.withValues(alpha: 0.6),
          ),
        ),
        alignment: Alignment.center,
        child: badge,
      );
    }

    final resolvedTitleStyle =
        titleStyle ??
        theme.textTheme.titleMedium?.copyWith(fontWeight: FontWeight.w700);
    final resolvedSubtitleStyle =
        subtitleStyle ??
        theme.textTheme.bodySmall?.copyWith(
          color: scheme.onSurfaceVariant,
          height: 1.35,
        );

    final content = Center(
      child: SingleChildScrollView(
        padding: const EdgeInsets.symmetric(horizontal: 28, vertical: 24),
        child: ConstrainedBox(
          constraints: BoxConstraints(maxWidth: maxWidth),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              if (badge != null) badge,
              if (title.isNotEmpty) ...[
                if (badge != null) SizedBox(height: framedIndicator ? 16 : 12),
                Text(
                  title,
                  key: titleKey,
                  textAlign: TextAlign.center,
                  maxLines: 2,
                  overflow: TextOverflow.ellipsis,
                  style: resolvedTitleStyle,
                ),
              ],
              if (subtitle != null && subtitle!.isNotEmpty) ...[
                SizedBox(
                  height: title.isNotEmpty ? 6 : (badge != null ? 12 : 0),
                ),
                Text(
                  subtitle!,
                  key: subtitleKey,
                  textAlign: TextAlign.center,
                  style: resolvedSubtitleStyle,
                ),
              ],
              if (body != null) ...[
                const SizedBox(height: 16),
                body!,
              ],
              if (actions.isNotEmpty) ...[
                const SizedBox(height: 18),
                Wrap(
                  spacing: 10,
                  runSpacing: 8,
                  alignment: WrapAlignment.center,
                  children: actions,
                ),
              ],
            ],
          ),
        ),
      ),
    );

    if (backgroundColor != null) {
      return ColoredBox(color: backgroundColor!, child: content);
    }
    return content;
  }
}

/// Wrapper for floating/non-blocking banners (such as the terminal reconnecting
/// banner) that automatically suppresses itself whenever [suppressed] is true
/// or another modal route (such as a bottom sheet or dialog) covers the
/// enclosing route.
///
/// This prevents a background page's spinner from remaining visible above a
/// modal sheet that is displaying its own loading indicator.
class TunnTransientBanner extends StatelessWidget {
  const TunnTransientBanner({
    required this.child,
    this.suppressed = false,
    super.key,
  });

  final Widget child;
  final bool suppressed;

  @override
  Widget build(BuildContext context) {
    final routeIsCurrent = ModalRoute.of(context)?.isCurrent ?? true;
    if (suppressed || !routeIsCurrent) {
      return const SizedBox.shrink();
    }
    return child;
  }
}
