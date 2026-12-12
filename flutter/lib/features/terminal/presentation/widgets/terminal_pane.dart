import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/scheduler.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_next_blocked_pill.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_scroll_to_bottom_button.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';

/// The live terminal pane: surface with connection/switching overlays,
/// optional compose input line, and bottom keyboard bar.
class TerminalPane extends StatefulWidget {
  const TerminalPane({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.fontFamily,
    required this.fontSize,
    required this.onFontSizeChanged,
    required this.terminalMouseInput,
    required this.keyboardRows,
    required this.focusNode,
    required this.scrollController,
    required this.scrollToBottomSignal,
    required this.onScrollToBottom,
    required this.composeController,
    required this.inputLineActive,
    required this.keyboardUp,
    this.keyboardInset = 0,
    required this.onTapTerminal,
    required this.onTapUrl,
    required this.onTapFilePath,
    this.onClaimPlainTextFilePath,
    this.onInvalidateTapResolution,
    required this.onComposeSend,
    required this.onComposeInsert,
    required this.onOpenTabs,
    required this.onDismissKeyboard,
    required this.onUpload,
    this.autoResize = true,
    this.blockedTargets = const <BlockedAgentTarget>[],
    this.showNextBlockedPill = false,
    this.onSelectBlockedTarget,
    this.onDismissNextBlockedPill,
    this.floatingItems = const [],
    this.floatingDockEdge = TerminalFloatingDockEdge.right,
    this.floatingVerticalFraction = 0.38,
    this.floatingTucked = true,
    this.onDockPositionChanged,
    this.onFloatingTuckedChanged,
    this.onRestoreFloatingItem,
    this.onOpenFloatingSwitcher,
    this.onDismissFloatingItem,
    this.onDismissFloatingItems,
    this.hasRecentScreenshot = false,
    this.onUploadLongPress,
    this.onComposeImageInserted,
    this.onComposeLargeTextPasted,
    this.onCommentSelection,
    this.queuedCommentCount = 0,
    this.onOpenComments,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final String fontFamily;
  final double fontSize;
  final ValueChanged<double> onFontSizeChanged;
  final bool terminalMouseInput;
  final List<TerminalKeyboardRow> keyboardRows;
  final FocusNode focusNode;
  final ScrollController scrollController;
  final ValueListenable<int> scrollToBottomSignal;
  final VoidCallback onScrollToBottom;
  final TextEditingController composeController;
  final bool inputLineActive;
  final bool keyboardUp;
  final double keyboardInset;
  final VoidCallback onTapTerminal;
  final ValueChanged<String>? onTapUrl;
  final ValueChanged<TerminalFilePathTarget> onTapFilePath;
  final Future<PlainTextFilePathClaim> Function(TerminalFilePathTarget target)?
  onClaimPlainTextFilePath;
  final VoidCallback? onInvalidateTapResolution;
  final ValueChanged<String> onComposeSend;
  final ValueChanged<String> onComposeInsert;
  final VoidCallback onOpenTabs;
  final VoidCallback onDismissKeyboard;
  final VoidCallback onUpload;
  final bool autoResize;
  final List<BlockedAgentTarget> blockedTargets;
  final bool showNextBlockedPill;
  final ValueChanged<BlockedAgentTarget>? onSelectBlockedTarget;
  final VoidCallback? onDismissNextBlockedPill;
  final List<TerminalFloatingItem> floatingItems;
  final TerminalFloatingDockEdge floatingDockEdge;
  final double floatingVerticalFraction;
  final bool floatingTucked;
  final void Function(TerminalFloatingDockEdge edge, double verticalFraction)?
  onDockPositionChanged;
  final ValueChanged<bool>? onFloatingTuckedChanged;
  final ValueChanged<TerminalFloatingItem>? onRestoreFloatingItem;
  final VoidCallback? onOpenFloatingSwitcher;
  final ValueChanged<TerminalFloatingItem>? onDismissFloatingItem;
  final VoidCallback? onDismissFloatingItems;
  final bool hasRecentScreenshot;
  final VoidCallback? onUploadLongPress;
  final TerminalComposeImageInsertedCallback? onComposeImageInserted;
  final ValueChanged<String>? onComposeLargeTextPasted;
  final ValueChanged<String>? onCommentSelection;
  final int queuedCommentCount;
  final VoidCallback? onOpenComments;

  @override
  State<TerminalPane> createState() => _TerminalPaneState();
}

class _TerminalPaneState extends State<TerminalPane> {
  static const double _showScrollToBottomThreshold = 80;
  static const double _hideScrollToBottomThreshold = 16;

  bool _showScrollToBottom = false;
  bool _pendingVisibilitySync = false;

  @override
  void initState() {
    super.initState();
    widget.scrollController.addListener(_syncFromScrollController);
    WidgetsBinding.instance.addPostFrameCallback((_) {
      _syncFromScrollController();
    });
  }

  @override
  void didUpdateWidget(covariant TerminalPane oldWidget) {
    super.didUpdateWidget(oldWidget);
    final controllerChanged =
        oldWidget.scrollController != widget.scrollController;
    if (controllerChanged) {
      oldWidget.scrollController.removeListener(_syncFromScrollController);
      widget.scrollController.addListener(_syncFromScrollController);
    }
    final sessionChanged = oldWidget.session != widget.session;
    if (sessionChanged) {
      _showScrollToBottom = false;
    }
    if (sessionChanged || controllerChanged) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        _syncFromScrollController();
      });
    }
  }

  @override
  void dispose() {
    widget.scrollController.removeListener(_syncFromScrollController);
    super.dispose();
  }

  void _syncFromScrollController() {
    if (!mounted) {
      return;
    }
    final controller = widget.scrollController;
    if (controller.positions.length != 1) {
      return;
    }
    final position = controller.position;
    if (!position.hasPixels || !position.hasContentDimensions) {
      return;
    }
    _updateScrollMetrics(position);
  }

  void _updateScrollMetrics(ScrollMetrics metrics) {
    final bool next;
    if (metrics.maxScrollExtent <= 0) {
      next = false;
    } else {
      final clampedPixels = metrics.pixels.clamp(
        metrics.minScrollExtent,
        metrics.maxScrollExtent,
      );
      final distanceFromBottom = metrics.maxScrollExtent - clampedPixels;
      next = _showScrollToBottom
          ? distanceFromBottom > _hideScrollToBottomThreshold
          : distanceFromBottom >= _showScrollToBottomThreshold;
    }
    _setShowScrollToBottom(next);
  }

  void _setShowScrollToBottom(bool next) {
    if (_showScrollToBottom == next) {
      return;
    }
    if (SchedulerBinding.instance.schedulerPhase ==
        SchedulerPhase.persistentCallbacks) {
      _showScrollToBottom = next;
      if (!_pendingVisibilitySync) {
        _pendingVisibilitySync = true;
        WidgetsBinding.instance.addPostFrameCallback((_) {
          _pendingVisibilitySync = false;
          if (!mounted) {
            return;
          }
          setState(() {});
        });
      }
      return;
    }
    setState(() {
      _showScrollToBottom = next;
    });
  }

  @override
  Widget build(BuildContext context) {
    final overlayState = resolveTerminalOverlayState(widget.session);
    final isLive = overlayState is TerminalOverlayLive;

    return Column(
      children: [
        Expanded(
          child: Stack(
            children: [
              NotificationListener<ScrollNotification>(
                onNotification: (notification) {
                  if (notification.metrics.axis == Axis.vertical) {
                    _updateScrollMetrics(notification.metrics);
                  }
                  return false;
                },
                child: NotificationListener<ScrollMetricsNotification>(
                  onNotification: (notification) {
                    if (notification.metrics.axis == Axis.vertical) {
                      _updateScrollMetrics(notification.metrics);
                    }
                    return false;
                  },
                  child: Container(
                    color: widget.palette.terminalBackgroundFor(
                      widget.brightness,
                    ),
                    // One terminal page = one node. Only the active session
                    // is mounted; the VT buffer lives on the session's
                    // Terminal, so re-attaching repaints the scrollback.
                    child: TerminalSurface(
                      key: ValueKey(widget.session.host.id),
                      session: widget.session,
                      palette: widget.palette,
                      brightness: widget.brightness,
                      fontFamily: widget.fontFamily,
                      fontSize: widget.fontSize,
                      onFontSizeChanged: widget.onFontSizeChanged,
                      terminalMouseInput: widget.terminalMouseInput,
                      focusNode: widget.focusNode,
                      scrollController: widget.scrollController,
                      scrollToBottomSignal: widget.scrollToBottomSignal,
                      readOnly: widget.inputLineActive,
                      autoResize: widget.autoResize,
                      keyboardInset: widget.keyboardInset,
                      onTapTerminal: widget.onTapTerminal,
                      onTapUrl: widget.onTapUrl,
                      onTapFilePath: widget.onTapFilePath,
                      onClaimPlainTextFilePath: widget.onClaimPlainTextFilePath,
                      onInvalidateTapResolution:
                          widget.onInvalidateTapResolution,
                      onCommentSelection: widget.onCommentSelection,
                    ),
                  ),
                ),
              ),
              if (isLive &&
                  widget.showNextBlockedPill &&
                  widget.blockedTargets.isNotEmpty &&
                  widget.onSelectBlockedTarget != null)
                Positioned(
                  left: 12,
                  right: _showScrollToBottom
                      ? 12 + TerminalScrollToBottomButton.size + 10
                      : 12,
                  bottom: 12,
                  child: Align(
                    alignment: _showScrollToBottom
                        ? Alignment.bottomLeft
                        : Alignment.bottomCenter,
                    child: TerminalNextBlockedPill(
                      target: widget.blockedTargets.first,
                      remainingCount: widget.blockedTargets.length,
                      currentNodeName: widget.session.host.name,
                      palette: widget.palette,
                      brightness: widget.brightness,
                      onTap: widget.onSelectBlockedTarget!,
                      onDismiss: widget.onDismissNextBlockedPill ?? () {},
                    ),
                  ),
                ),
              if (isLive)
                Positioned(
                  right: 12,
                  bottom: 12,
                  child: TerminalScrollToBottomButton(
                    visible: _showScrollToBottom,
                    palette: widget.palette,
                    brightness: widget.brightness,
                    onPressed: widget.onScrollToBottom,
                  ),
                ),
              if (isLive && widget.floatingItems.isNotEmpty)
                Positioned.fill(
                  child: TerminalFloatingDock(
                    items: widget.floatingItems,
                    edge: widget.floatingDockEdge,
                    verticalFraction: widget.floatingVerticalFraction,
                    tucked: widget.floatingTucked,
                    avoidBottomRightButton: _showScrollToBottom,
                    palette: widget.palette,
                    brightness: widget.brightness,
                    onDockPositionChanged: (edge, fraction) =>
                        widget.onDockPositionChanged?.call(edge, fraction),
                    onTuckedChanged: (tucked) =>
                        widget.onFloatingTuckedChanged?.call(tucked),
                    onRestoreItem: (item) =>
                        widget.onRestoreFloatingItem?.call(item),
                    onOpenSwitcher: () => widget.onOpenFloatingSwitcher?.call(),
                    onDismissItem: (item) =>
                        widget.onDismissFloatingItem?.call(item),
                    onDismissAll: () => widget.onDismissFloatingItems?.call(),
                  ),
                ),
              switch (overlayState) {
                TerminalOverlayLive() => const SizedBox.shrink(),
                TerminalOverlaySwitching(
                  :final tabTitle,
                  :final blocker,
                  :final isCreating,
                  :final previewSnippet,
                  :final previewTimestamp,
                  :final previewAlertState,
                ) =>
                  Positioned.fill(
                    child: TerminalSwitchingOverlay(
                      palette: widget.palette,
                      brightness: widget.brightness,
                      tabTitle: tabTitle,
                      blocker: blocker,
                      isCreating: isCreating,
                      previewSnippet: previewSnippet,
                      previewTimestamp: previewTimestamp,
                      previewAlertState: previewAlertState,
                    ),
                  ),
                TerminalOverlayDisconnected(
                  :final isReconnecting,
                  :final failed,
                ) =>
                  Positioned.fill(
                    child: TerminalDisconnectedOverlay(
                      isReconnecting: isReconnecting,
                      failed: failed,
                      palette: widget.palette,
                      brightness: widget.brightness,
                      onReconnect: () => unawaited(widget.session.reconnect()),
                    ),
                  ),
              },
            ],
          ),
        ),
        if (widget.inputLineActive)
          TerminalComposeInputBar(
            palette: widget.palette,
            brightness: widget.brightness,
            controller: widget.composeController,
            onSend: widget.onComposeSend,
            onInsert: widget.onComposeInsert,
            modifiersArmed: () =>
                widget.session.keyboard.ctrl || widget.session.keyboard.alt,
            onModifierChord: widget.session.sendModifierChord,
            onImageInserted: widget.onComposeImageInserted,
            onLargeTextPasted: widget.onComposeLargeTextPasted,
            queuedCommentCount: widget.queuedCommentCount,
            onOpenComments: widget.onOpenComments,
          ),
        TerminalKeyboardBar(
          controller: widget.session,
          focusNode: widget.focusNode,
          palette: widget.palette,
          brightness: widget.brightness,
          rows: widget.keyboardRows,
          inputLineActive: widget.inputLineActive,
          keyboardUp: widget.keyboardUp,
          onOpenTabs: widget.onOpenTabs,
          onDismissKeyboard: widget.onDismissKeyboard,
          onUpload: widget.onUpload,
          hasRecentScreenshot: widget.hasRecentScreenshot,
          onUploadLongPress: widget.onUploadLongPress,
        ),
      ],
    );
  }
}
