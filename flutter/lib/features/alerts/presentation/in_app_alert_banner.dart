import 'dart:async';

import 'package:conduit/core/domain/agent_display.dart';
import 'package:conduit/core/presentation/agent_harness_icon.dart';
import 'package:conduit/core/presentation/agent_status_dot.dart';
import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/alerts/domain/agent_alert_event.dart';
import 'package:conduit/features/room/presentation/agent_widgets.dart';
import 'package:flutter/material.dart';

/// Floating top notification banner for live `blocked` / `error` coding-agent
/// alerts.
///
/// Designed to be mounted in a root [Overlay] without stealing focus from
/// terminal or text inputs. Swiping up dismisses immediately without modifying
/// Inbox acknowledgements.
class InAppAlertBanner extends StatefulWidget {
  const InAppAlertBanner({
    required this.alert,
    required this.overflowCount,
    required this.palette,
    required this.onTapAlert,
    required this.onTapOverflow,
    required this.onDismiss,
    super.key,
  });

  final AgentAlertEvent? alert;
  final int overflowCount;
  final AppPalette palette;
  final ValueChanged<AgentAlertEvent> onTapAlert;
  final VoidCallback onTapOverflow;
  final VoidCallback onDismiss;

  @override
  State<InAppAlertBanner> createState() => _InAppAlertBannerState();
}

class _InAppAlertBannerState extends State<InAppAlertBanner>
    with SingleTickerProviderStateMixin {
  static const _enterDuration = Duration(milliseconds: 220);
  static const _exitDuration = Duration(milliseconds: 180);
  static const _maxWidth = 520.0;

  late final AnimationController _animController;
  late final Animation<Offset> _slideAnimation;
  late final Animation<double> _fadeAnimation;

  AgentAlertEvent? _displayedAlert;
  int _displayedOverflowCount = 0;
  bool _dismissedBySwipe = false;
  int _dismissGeneration = 0;

  @override
  void initState() {
    super.initState();
    _animController = AnimationController(
      vsync: this,
      duration: _enterDuration,
      reverseDuration: _exitDuration,
    )..addStatusListener(_handleAnimationStatus);
    _slideAnimation = Tween<Offset>(
      begin: const Offset(0, -1),
      end: Offset.zero,
    ).animate(
      CurvedAnimation(
        parent: _animController,
        curve: Curves.easeOutCubic,
        reverseCurve: Curves.easeInCubic,
      ),
    );
    _fadeAnimation = CurvedAnimation(
      parent: _animController,
      curve: Curves.easeOut,
      reverseCurve: Curves.easeIn,
    );

    if (widget.alert != null) {
      _displayedAlert = widget.alert;
      _displayedOverflowCount = widget.overflowCount;
      unawaited(_animController.forward());
    }
  }

  @override
  void didUpdateWidget(covariant InAppAlertBanner oldWidget) {
    super.didUpdateWidget(oldWidget);
    final nextAlert = widget.alert;
    final prevAlert = oldWidget.alert;

    if (nextAlert != null) {
      final isFreshEntry =
          _displayedAlert == null ||
          _animController.status == AnimationStatus.dismissed;
      _dismissedBySwipe = false;
      _displayedAlert = nextAlert;
      _displayedOverflowCount = widget.overflowCount;
      if (isFreshEntry) {
        _dismissGeneration += 1;
        unawaited(_animController.forward(from: 0));
      } else if (_animController.status != AnimationStatus.forward &&
          _animController.status != AnimationStatus.completed) {
        unawaited(_animController.forward());
      }
      return;
    }

    if (prevAlert != null || _displayedAlert != null) {
      if (_dismissedBySwipe) {
        _dismissedBySwipe = false;
        _animController.value = 0;
        _displayedAlert = null;
        _displayedOverflowCount = 0;
      } else {
        unawaited(_animController.reverse());
      }
    }
  }

  void _handleAnimationStatus(AnimationStatus status) {
    if (status == AnimationStatus.dismissed &&
        widget.alert == null &&
        _displayedAlert != null &&
        mounted) {
      setState(() {
        _displayedAlert = null;
        _displayedOverflowCount = 0;
      });
    }
  }

  @override
  void dispose() {
    _animController.removeStatusListener(_handleAnimationStatus);
    _animController.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final alert = _displayedAlert;
    if (alert == null) {
      return const SizedBox.shrink();
    }

    return ExcludeFocus(
      child: IgnorePointer(
        ignoring: widget.alert == null,
        child: SafeArea(
          bottom: false,
          child: Align(
            alignment: Alignment.topCenter,
            child: ConstrainedBox(
              constraints: const BoxConstraints(maxWidth: _maxWidth),
              child: Padding(
                padding: const EdgeInsets.fromLTRB(
                  TunnSpace.md,
                  TunnSpace.sm,
                  TunnSpace.md,
                  0,
                ),
                child: SlideTransition(
                  position: _slideAnimation,
                  child: FadeTransition(
                    opacity: _fadeAnimation,
                    child: Dismissible(
                      key: ValueKey(
                        'in-app-alert-dismiss:${alert.dedupKey}:$_dismissGeneration',
                      ),
                      direction: DismissDirection.up,
                      onDismissed: (_) {
                        setState(() {
                          _dismissedBySwipe = true;
                          _displayedAlert = null;
                          _displayedOverflowCount = 0;
                          _animController.value = 0;
                        });
                        widget.onDismiss();
                      },
                      child: _AlertBannerCard(
                        alert: alert,
                        overflowCount: _displayedOverflowCount,
                        palette: widget.palette,
                        onTapAlert: () => widget.onTapAlert(alert),
                        onTapOverflow: widget.onTapOverflow,
                      ),
                    ),
                  ),
                ),
              ),
            ),
          ),
        ),
      ),
    );
  }
}

class _AlertBannerCard extends StatelessWidget {
  const _AlertBannerCard({
    required this.alert,
    required this.overflowCount,
    required this.palette,
    required this.onTapAlert,
    required this.onTapOverflow,
  });

  final AgentAlertEvent alert;
  final int overflowCount;
  final AppPalette palette;
  final VoidCallback onTapAlert;
  final VoidCallback onTapOverflow;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final brightness = theme.brightness;
    final isDark = brightness == Brightness.dark;
    final statusColor = agentStatusColor(alert.state, palette, brightness);
    final displayColor = statusColor ?? scheme.onSurfaceVariant;

    final surfaceColor = palette.panelElevatedFor(brightness);
    final borderColor = Color.alphaBlend(
      displayColor.withValues(alpha: isDark ? 0.36 : 0.30),
      palette.borderFor(brightness),
    );

    final primaryText = _resolveBannerPrimaryText(alert);
    final location = _resolveBannerLocation(alert, primaryText);
    final pillLabel = agentStatusPillLabel(alert.status);

    final leading = TunnIconWell(
      tint: statusColor,
      size: 36,
      child: alert.app.isNotEmpty
          ? AgentHarnessIcon(
              harness: alert.app,
              color: displayColor,
              size: 18,
            )
          : AgentStatusDot(color: displayColor, size: 10),
    );

    return Material(
      color: surfaceColor,
      surfaceTintColor: Colors.transparent,
      elevation: isDark ? 6 : 4,
      shadowColor: Colors.black.withValues(alpha: isDark ? 0.48 : 0.14),
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(TunnRadius.tile),
        side: BorderSide(color: borderColor, width: 1),
      ),
      clipBehavior: Clip.antiAlias,
      child: Row(
        children: [
          Expanded(
            child: InkWell(
              key: const ValueKey('in-app-alert-card'),
              canRequestFocus: false,
              onTap: onTapAlert,
              child: Padding(
                padding: EdgeInsets.fromLTRB(
                  TunnSpace.md,
                  10,
                  overflowCount > 0 ? TunnSpace.sm : TunnSpace.md,
                  10,
                ),
                child: Row(
                  children: [
                    leading,
                    const SizedBox(width: TunnSpace.md),
                    Expanded(
                      child: Column(
                        mainAxisSize: MainAxisSize.min,
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Text(
                            primaryText,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: theme.textTheme.titleSmall?.copyWith(
                              fontSize: 14,
                              fontWeight: FontWeight.w600,
                              color: palette.foregroundFor(brightness),
                            ),
                          ),
                          const SizedBox(height: 4),
                          Row(
                            children: [
                              Expanded(
                                child: AgentLocationText(
                                  nodeName: alert.nodeName,
                                  location: location,
                                ),
                              ),
                              const SizedBox(width: TunnSpace.sm),
                              ConstrainedBox(
                                constraints: const BoxConstraints(maxWidth: 96),
                                child: FittedBox(
                                  fit: BoxFit.scaleDown,
                                  alignment: Alignment.centerRight,
                                  child: TunnStatusPill(
                                    label: pillLabel,
                                    color: displayColor,
                                    compact: true,
                                  ),
                                ),
                              ),
                            ],
                          ),
                        ],
                      ),
                    ),
                  ],
                ),
              ),
            ),
          ),
          if (overflowCount > 0)
            Padding(
              padding: const EdgeInsets.only(right: TunnSpace.sm),
              child: ConstrainedBox(
                constraints: const BoxConstraints(maxWidth: 52),
                child: Material(
                  color: scheme.surfaceContainerHigh,
                  shape: RoundedRectangleBorder(
                    borderRadius: BorderRadius.circular(TunnRadius.well),
                    side: BorderSide(
                      color: scheme.outlineVariant.withValues(alpha: 0.7),
                      width: 0.75,
                    ),
                  ),
                  clipBehavior: Clip.antiAlias,
                  child: InkWell(
                    key: const ValueKey('in-app-alert-overflow'),
                    canRequestFocus: false,
                    onTap: onTapOverflow,
                    child: Padding(
                      padding: const EdgeInsets.symmetric(
                        horizontal: 8,
                        vertical: 6,
                      ),
                      child: FittedBox(
                        fit: BoxFit.scaleDown,
                        child: Text(
                          '+$overflowCount',
                          style: theme.textTheme.labelMedium?.copyWith(
                            color: scheme.onSurfaceVariant,
                            fontWeight: FontWeight.w600,
                            fontFeatures: const [FontFeature.tabularFigures()],
                          ),
                        ),
                      ),
                    ),
                  ),
                ),
              ),
            ),
        ],
      ),
    );
  }
}

String _resolveBannerPrimaryText(AgentAlertEvent alert) {
  final subtitle = agentStatusSubtitle(alert.status);
  if (subtitle != null && subtitle.isNotEmpty) {
    return subtitle;
  }
  final display = resolveAgentRowDisplay(
    title: alert.title,
    app: alert.app,
    status: alert.status,
    fallbackId: alert.tab,
    cwd: alert.cwd,
    cwdLabel: alert.cwdLabel,
    workspaceLabel: alert.workspaceLabel,
  );
  return display.primaryText;
}

String _resolveBannerLocation(AgentAlertEvent alert, String primaryText) {
  final location = resolveAgentLocationLabel(
    workspaceLabel: alert.workspaceLabel,
    cwd: alert.cwd,
    cwdLabel: alert.cwdLabel,
    primaryText: primaryText,
  );
  if (location.isNotEmpty) {
    return location;
  }
  final trimmedTitle = alert.title.trim();
  if (trimmedTitle.isNotEmpty &&
      trimmedTitle != primaryText &&
      !isGenericAgentTitle(trimmedTitle, alert.app)) {
    return trimmedTitle;
  }
  return '';
}
