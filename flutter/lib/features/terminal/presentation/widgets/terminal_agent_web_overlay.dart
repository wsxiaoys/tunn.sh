import 'dart:async';
import 'dart:math' as math;
import 'dart:ui';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page_deps.dart';

/// Actions exposed by the Standalone Chat WebView pill quick-actions sheet.
enum TerminalAgentWebAction {
  switchToTerminal,
  reloadPage,
  openInBrowser,
  backToRoom,
}

String _displayChatSubtitle(TerminalAgentWebViewRequest request) {
  final uri = Uri.tryParse(request.url);
  if (uri != null && uri.host.isNotEmpty) {
    final port = uri.hasPort ? ':${uri.port}' : '';
    return '${uri.host}$port${uri.path}';
  }
  return request.url;
}

/// Chromeless Standalone PWA-style full-screen container for a terminal tab's
/// paired `tunn-sh-chat` mobile embed UI.
///
/// Renders zero browser chrome (no address bar, no bottom browser toolbar) so
/// `tunn-sh-chat` owns 100% of the safe-area viewport, paired with a compact
/// right-edge docked Return-to-Terminal floating pill that can be dragged
/// vertically out of the way of any web-app controls.
class TerminalAgentWebOverlay extends StatefulWidget {
  const TerminalAgentWebOverlay({
    required this.request,
    required this.palette,
    required this.brightness,
    required this.pillVerticalFraction,
    required this.onPillVerticalFractionChanged,
    required this.onReturnToTerminal,
    required this.onReload,
    required this.onBackToRoom,
    this.onOpenInBrowser,
    this.agentStatus,
    this.webViewBuilder,
    super.key,
  });

  static const Key overlayKey = Key('terminal_agent_web_overlay');
  static const Key returnPillKey = Key('terminal_agent_web_return_pill');
  static const Key returnPillTapKey = Key('terminal_agent_web_return_pill_tap');
  static const Key returnPillMoreKey = Key(
    'terminal_agent_web_return_pill_more',
  );
  static const Key actionsSheetKey = Key('terminal_agent_web_actions_sheet');
  static const Key actionTerminalKey = Key(
    'terminal_agent_web_action_terminal',
  );
  static const Key actionReloadKey = Key('terminal_agent_web_action_reload');
  static const Key actionOpenBrowserKey = Key(
    'terminal_agent_web_action_open_browser',
  );
  static const Key actionBackToRoomKey = Key(
    'terminal_agent_web_action_back_to_room',
  );

  /// Default vertical dock position along the right safe-area edge: comfortably
  /// thumb-reachable and well above `tunn-sh-chat`'s bottom composer.
  static const double defaultPillVerticalFraction = 0.78;
  static const double pillWidth = 44.0;
  static const double pillHeight = 76.0;
  static const double pillTopMargin = 16.0;
  static const double pillBottomMargin = 16.0;

  final TerminalAgentWebViewRequest request;
  final AppPalette palette;
  final Brightness brightness;
  final double pillVerticalFraction;
  final ValueChanged<double> onPillVerticalFractionChanged;
  final VoidCallback onReturnToTerminal;
  final VoidCallback onReload;
  final VoidCallback? onOpenInBrowser;
  final VoidCallback onBackToRoom;
  final AgentStatus? agentStatus;
  final TerminalAgentWebViewBuilder? webViewBuilder;

  @override
  State<TerminalAgentWebOverlay> createState() =>
      _TerminalAgentWebOverlayState();
}

class _TerminalAgentWebOverlayState extends State<TerminalAgentWebOverlay> {
  bool _dragging = false;
  double? _dragTop;

  double _trackSpan(double viewportHeight) {
    return math.max(
      0.0,
      viewportHeight -
          TerminalAgentWebOverlay.pillTopMargin -
          TerminalAgentWebOverlay.pillBottomMargin -
          TerminalAgentWebOverlay.pillHeight,
    );
  }

  double _topForFraction(double fraction, double viewportHeight) {
    final span = _trackSpan(viewportHeight);
    return TerminalAgentWebOverlay.pillTopMargin +
        fraction.clamp(0.0, 1.0) * span;
  }

  double _fractionForTop(double top, double viewportHeight) {
    final span = _trackSpan(viewportHeight);
    if (span <= 0) {
      return TerminalAgentWebOverlay.defaultPillVerticalFraction;
    }
    return ((top - TerminalAgentWebOverlay.pillTopMargin) / span).clamp(
      0.0,
      1.0,
    );
  }

  void _handleDragStart(double initialTop) {
    setState(() {
      _dragging = true;
      _dragTop = initialTop;
    });
  }

  void _handleDragUpdate(DragUpdateDetails details, double viewportHeight) {
    final currentTop = _dragTop;
    if (currentTop == null) {
      return;
    }
    const minTop = TerminalAgentWebOverlay.pillTopMargin;
    final maxTop = math.max(
      minTop,
      viewportHeight -
          TerminalAgentWebOverlay.pillBottomMargin -
          TerminalAgentWebOverlay.pillHeight,
    );
    setState(() {
      _dragTop = (currentTop + details.delta.dy).clamp(minTop, maxTop);
    });
  }

  void _handleDragEnd(double viewportHeight) {
    final finalTop = _dragTop;
    setState(() {
      _dragging = false;
      _dragTop = null;
    });
    if (finalTop == null) {
      return;
    }
    widget.onPillVerticalFractionChanged(
      _fractionForTop(finalTop, viewportHeight),
    );
  }

  void _handleDragCancel() {
    if (!_dragging && _dragTop == null) {
      return;
    }
    setState(() {
      _dragging = false;
      _dragTop = null;
    });
  }

  Future<void> _openActionsSheet() async {
    unawaited(HapticFeedback.selectionClick());
    final action = await showTerminalAgentWebActionsSheet(
      context: context,
      request: widget.request,
      palette: widget.palette,
      brightness: widget.brightness,
      agentStatus: widget.agentStatus,
      canOpenInBrowser: widget.onOpenInBrowser != null,
    );
    if (!mounted || action == null) {
      return;
    }
    switch (action) {
      case TerminalAgentWebAction.switchToTerminal:
        widget.onReturnToTerminal();
      case TerminalAgentWebAction.reloadPage:
        widget.onReload();
      case TerminalAgentWebAction.openInBrowser:
        widget.onOpenInBrowser?.call();
      case TerminalAgentWebAction.backToRoom:
        widget.onBackToRoom();
    }
  }

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final surface =
        widget.webViewBuilder?.call(context, widget.request) ??
        _DefaultStandaloneAgentWebSurface(
          request: widget.request,
          palette: palette,
          brightness: brightness,
          onReturnToTerminal: widget.onReturnToTerminal,
          onOpenInBrowser: widget.onOpenInBrowser,
        );

    return ColoredBox(
      key: TerminalAgentWebOverlay.overlayKey,
      color: palette.canvasFor(brightness),
      child: LayoutBuilder(
        builder: (context, constraints) {
          final viewportHeight = constraints.maxHeight.isFinite
              ? constraints.maxHeight
              : MediaQuery.sizeOf(context).height;
          final dockedTop = _topForFraction(
            widget.pillVerticalFraction,
            viewportHeight,
          );
          final effectiveTop = _dragging && _dragTop != null
              ? _dragTop!
              : dockedTop;

          return Stack(
            fit: StackFit.expand,
            children: [
              surface,
              Positioned(
                right: 0,
                top: effectiveTop,
                width: TerminalAgentWebOverlay.pillWidth,
                height: TerminalAgentWebOverlay.pillHeight,
                child: GestureDetector(
                  key: TerminalAgentWebOverlay.returnPillKey,
                  behavior: HitTestBehavior.opaque,
                  onVerticalDragStart: (_) => _handleDragStart(dockedTop),
                  onVerticalDragUpdate: (details) =>
                      _handleDragUpdate(details, viewportHeight),
                  onVerticalDragEnd: (_) => _handleDragEnd(viewportHeight),
                  onVerticalDragCancel: _handleDragCancel,
                  onLongPress: () => unawaited(_openActionsSheet()),
                  child: _EdgeDockedReturnPill(
                    palette: palette,
                    brightness: brightness,
                    agentStatus: widget.agentStatus,
                    dragging: _dragging,
                    onTapReturn: widget.onReturnToTerminal,
                    onTapMore: () => unawaited(_openActionsSheet()),
                  ),
                ),
              ),
            ],
          );
        },
      ),
    );
  }
}

class _EdgeDockedReturnPill extends StatelessWidget {
  const _EdgeDockedReturnPill({
    required this.palette,
    required this.brightness,
    required this.agentStatus,
    required this.dragging,
    required this.onTapReturn,
    required this.onTapMore,
  });

  final AppPalette palette;
  final Brightness brightness;
  final AgentStatus? agentStatus;
  final bool dragging;
  final VoidCallback onTapReturn;
  final VoidCallback onTapMore;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final surfaceBase = palette.panelElevatedFor(brightness);
    final surface = surfaceBase.withValues(alpha: dark ? 0.88 : 0.92);
    final hairline = dragging
        ? palette.accentFor(brightness).withValues(alpha: 0.65)
        : palette.borderFor(brightness);
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final urgentStatus =
        agentStatus != null &&
        (agentStatus!.state == AgentState.blocked ||
            agentStatus!.state == AgentState.error);
    final statusColor = urgentStatus
        ? agentStatusColor(agentStatus!.state, palette, brightness)
        : null;
    const radius = BorderRadius.horizontal(left: Radius.circular(18));

    return AnimatedScale(
      scale: dragging ? 1.04 : 1.0,
      duration: const Duration(milliseconds: 120),
      curve: Curves.easeOut,
      child: DecoratedBox(
        decoration: BoxDecoration(
          borderRadius: radius,
          boxShadow: [
            BoxShadow(
              color: Colors.black.withValues(alpha: dark ? 0.42 : 0.16),
              blurRadius: 14,
              offset: const Offset(-2, 4),
            ),
          ],
        ),
        child: ClipRRect(
          borderRadius: radius,
          child: BackdropFilter(
            filter: ImageFilter.blur(sigmaX: 12, sigmaY: 12),
            child: DecoratedBox(
              decoration: BoxDecoration(
                color: surface,
                borderRadius: radius,
                border: Border(
                  top: BorderSide(color: hairline),
                  left: BorderSide(color: hairline),
                  bottom: BorderSide(color: hairline),
                ),
              ),
              child: Material(
                type: MaterialType.transparency,
                child: Column(
                  children: [
                    Expanded(
                      flex: 45,
                      child: Semantics(
                        button: true,
                        label: 'Switch to Terminal',
                        child: Tooltip(
                          message: 'Terminal view',
                          triggerMode: TooltipTriggerMode.manual,
                          child: InkWell(
                            key: TerminalAgentWebOverlay.returnPillTapKey,
                            onTap: onTapReturn,
                            onLongPress: onTapMore,
                            child: Center(
                              child: Stack(
                                clipBehavior: Clip.none,
                                children: [
                                  Icon(
                                    Icons.terminal_rounded,
                                    size: 20,
                                    color: foreground,
                                  ),
                                  if (statusColor != null)
                                    Positioned(
                                      right: -4,
                                      top: -3,
                                      child: AgentStatusDot(
                                        color: statusColor,
                                        size: 7.5,
                                        ring: surfaceBase,
                                      ),
                                    ),
                                ],
                              ),
                            ),
                          ),
                        ),
                      ),
                    ),
                    Padding(
                      padding: const EdgeInsets.symmetric(horizontal: 10),
                      child: Divider(
                        height: 1,
                        thickness: 1,
                        color: palette.hairlineFor(brightness),
                      ),
                    ),
                    Expanded(
                      flex: 30,
                      child: Semantics(
                        button: true,
                        label: 'Chat view actions',
                        child: Tooltip(
                          message: 'More actions',
                          triggerMode: TooltipTriggerMode.manual,
                          child: InkWell(
                            key: TerminalAgentWebOverlay.returnPillMoreKey,
                            onTap: onTapMore,
                            onLongPress: onTapMore,
                            child: Center(
                              child: Icon(
                                Icons.more_horiz_rounded,
                                size: 16,
                                color: muted,
                              ),
                            ),
                          ),
                        ),
                      ),
                    ),
                  ],
                ),
              ),
            ),
          ),
        ),
      ),
    );
  }
}

/// Opens the compact Standalone Chat WebView quick-actions bottom sheet.
Future<TerminalAgentWebAction?> showTerminalAgentWebActionsSheet({
  required BuildContext context,
  required TerminalAgentWebViewRequest request,
  required AppPalette palette,
  required Brightness brightness,
  AgentStatus? agentStatus,
  bool canOpenInBrowser = true,
}) {
  return showModalBottomSheet<TerminalAgentWebAction>(
    context: context,
    backgroundColor: Colors.transparent,
    isScrollControlled: true,
    showDragHandle: false,
    useSafeArea: true,
    builder: (sheetContext) => TerminalAgentWebActionsSheet(
      request: request,
      palette: palette,
      brightness: brightness,
      agentStatus: agentStatus,
      canOpenInBrowser: canOpenInBrowser,
      onSelect: (action) => Navigator.of(sheetContext).pop(action),
    ),
  );
}

/// Lightweight quick-actions sheet triggered by long-pressing the edge-docked
/// Return Pill or tapping its compact `···` target.
class TerminalAgentWebActionsSheet extends StatelessWidget {
  const TerminalAgentWebActionsSheet({
    required this.request,
    required this.palette,
    required this.brightness,
    required this.onSelect,
    this.agentStatus,
    this.canOpenInBrowser = true,
    super.key,
  });

  final TerminalAgentWebViewRequest request;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<TerminalAgentWebAction> onSelect;
  final AgentStatus? agentStatus;
  final bool canOpenInBrowser;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final subtle = palette.subtleForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final statusColor = agentStatus == null
        ? null
        : agentStatusColor(agentStatus!.state, palette, brightness);
    final headerTitle = request.tabTitle.trim().isNotEmpty
        ? request.tabTitle.trim()
        : request.nodeName;

    return Material(
      key: TerminalAgentWebOverlay.actionsSheetKey,
      color: palette.panelFor(brightness),
      shape: RoundedRectangleBorder(
        borderRadius: const BorderRadius.vertical(top: Radius.circular(18)),
        side: BorderSide(color: hairline),
      ),
      clipBehavior: Clip.antiAlias,
      child: SafeArea(
        top: false,
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            const SizedBox(height: 8),
            Container(
              width: 34,
              height: 4,
              decoration: BoxDecoration(
                color: subtle.withValues(alpha: 0.45),
                borderRadius: BorderRadius.circular(2),
              ),
            ),
            Padding(
              padding: const EdgeInsets.fromLTRB(16, 12, 16, 12),
              child: Row(
                children: [
                  if (statusColor != null) ...[
                    AgentStatusDot(color: statusColor, size: 8),
                    const SizedBox(width: 8),
                  ],
                  Expanded(
                    child: Column(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        Text(
                          headerTitle,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(
                            color: foreground,
                            fontSize: 15,
                            fontWeight: FontWeight.w700,
                          ),
                        ),
                        const SizedBox(height: 2),
                        Text(
                          _displayChatSubtitle(request),
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(
                            color: muted,
                            fontSize: 12,
                            fontFamily: 'IoskeleyMonoTermNerdFontMono',
                          ),
                        ),
                      ],
                    ),
                  ),
                ],
              ),
            ),
            Divider(height: 1, thickness: 1, color: hairline),
            Padding(
              padding: const EdgeInsets.symmetric(vertical: 4),
              child: Column(
                mainAxisSize: MainAxisSize.min,
                children: [
                  _ActionTile(
                    key: TerminalAgentWebOverlay.actionTerminalKey,
                    icon: Icons.terminal_rounded,
                    iconColor: accent,
                    label: 'Switch to Terminal',
                    labelColor: foreground,
                    onTap: () =>
                        onSelect(TerminalAgentWebAction.switchToTerminal),
                  ),
                  _ActionTile(
                    key: TerminalAgentWebOverlay.actionReloadKey,
                    icon: Icons.refresh_rounded,
                    iconColor: foreground,
                    label: 'Reload page',
                    labelColor: foreground,
                    onTap: () => onSelect(TerminalAgentWebAction.reloadPage),
                  ),
                  _ActionTile(
                    key: TerminalAgentWebOverlay.actionOpenBrowserKey,
                    icon: Icons.open_in_browser_rounded,
                    iconColor: canOpenInBrowser ? foreground : subtle,
                    label: 'Open in Browser',
                    labelColor: canOpenInBrowser ? foreground : subtle,
                    onTap: canOpenInBrowser
                        ? () => onSelect(TerminalAgentWebAction.openInBrowser)
                        : null,
                  ),
                  _ActionTile(
                    key: TerminalAgentWebOverlay.actionBackToRoomKey,
                    icon: Icons.arrow_back_rounded,
                    iconColor: muted,
                    label: 'Back to Room',
                    labelColor: foreground,
                    onTap: () => onSelect(TerminalAgentWebAction.backToRoom),
                  ),
                ],
              ),
            ),
          ],
        ),
      ),
    );
  }
}

class _ActionTile extends StatelessWidget {
  const _ActionTile({
    super.key,
    required this.icon,
    required this.iconColor,
    required this.label,
    required this.labelColor,
    required this.onTap,
  });

  final IconData icon;
  final Color iconColor;
  final String label;
  final Color labelColor;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    return ListTile(
      dense: true,
      visualDensity: const VisualDensity(vertical: 0),
      leading: Icon(icon, size: 20, color: iconColor),
      title: Text(
        label,
        style: TextStyle(
          color: labelColor,
          fontSize: 14,
          fontWeight: FontWeight.w600,
        ),
      ),
      onTap: onTap,
    );
  }
}

class _DefaultStandaloneAgentWebSurface extends StatelessWidget {
  const _DefaultStandaloneAgentWebSurface({
    required this.request,
    required this.palette,
    required this.brightness,
    required this.onReturnToTerminal,
    required this.onOpenInBrowser,
  });

  final TerminalAgentWebViewRequest request;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onReturnToTerminal;
  final VoidCallback? onOpenInBrowser;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final accent = palette.accentFor(brightness);

    return Center(
      child: Padding(
        padding: const EdgeInsets.all(24),
        child: Container(
          constraints: const BoxConstraints(maxWidth: 320),
          padding: const EdgeInsets.all(18),
          decoration: BoxDecoration(
            color: panel,
            borderRadius: BorderRadius.circular(14),
            border: Border.all(color: hairline),
          ),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              Icon(Icons.forum_outlined, size: 28, color: accent),
              const SizedBox(height: 10),
              Text(
                request.tabTitle.isNotEmpty
                    ? request.tabTitle
                    : 'Standalone Chat View',
                textAlign: TextAlign.center,
                style: TextStyle(
                  color: foreground,
                  fontSize: 15,
                  fontWeight: FontWeight.w700,
                ),
              ),
              const SizedBox(height: 6),
              Text(
                request.url,
                textAlign: TextAlign.center,
                style: TextStyle(
                  color: muted,
                  fontSize: 12,
                  fontFamily: 'IoskeleyMonoTermNerdFontMono',
                ),
              ),
              const SizedBox(height: 14),
              Row(
                mainAxisAlignment: MainAxisAlignment.center,
                children: [
                  OutlinedButton(
                    onPressed: onReturnToTerminal,
                    child: const Text('Terminal'),
                  ),
                  if (onOpenInBrowser != null) ...[
                    const SizedBox(width: 10),
                    FilledButton(
                      onPressed: onOpenInBrowser,
                      child: const Text('Open in Browser'),
                    ),
                  ],
                ],
              ),
            ],
          ),
        ),
      ),
    );
  }
}
