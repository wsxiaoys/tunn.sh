import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter/scheduler.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_next_blocked_pill.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_pane_params.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_scroll_to_bottom_button.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';

export 'package:tunn_app/features/terminal/presentation/widgets/terminal_pane_params.dart';

/// The live terminal pane: surface with connection/switching overlays,
/// optional compose input line, and bottom keyboard bar.
class TerminalPane extends StatefulWidget {
  const TerminalPane({
    required this.session,
    required this.style,
    required this.input,
    required this.callbacks,
    this.nextBlocked = const TerminalPaneNextBlocked(),
    this.suppressSwitchingOverlay = false,
    this.onScrollToBottomVisibilityChanged,
    this.onBottomChromeHeightChanged,
    super.key,
  });

  final TerminalSessionController session;
  final TerminalPaneStyle style;
  final TerminalPaneInput input;
  final TerminalPaneCallbacks callbacks;
  final TerminalPaneNextBlocked nextBlocked;
  final bool suppressSwitchingOverlay;
  final ValueChanged<bool>? onScrollToBottomVisibilityChanged;
  final ValueChanged<double>? onBottomChromeHeightChanged;

  @override
  State<TerminalPane> createState() => _TerminalPaneState();
}

class _TerminalPaneState extends State<TerminalPane> {
  static const double _showScrollToBottomThreshold = 80;
  static const double _hideScrollToBottomThreshold = 16;

  bool _showScrollToBottom = false;
  bool _lastNotifiedScrollToBottom = false;
  bool _pendingVisibilitySync = false;

  @override
  void initState() {
    super.initState();
    widget.input.scrollController.addListener(_syncFromScrollController);
    WidgetsBinding.instance.addPostFrameCallback((_) {
      _syncFromScrollController();
    });
  }

  @override
  void didUpdateWidget(covariant TerminalPane oldWidget) {
    super.didUpdateWidget(oldWidget);
    final controllerChanged =
        oldWidget.input.scrollController != widget.input.scrollController;
    if (controllerChanged) {
      oldWidget.input.scrollController.removeListener(
        _syncFromScrollController,
      );
      widget.input.scrollController.addListener(_syncFromScrollController);
    }
    final sessionChanged = oldWidget.session != widget.session;
    if (sessionChanged) {
      _showScrollToBottom = false;
    }
    if (sessionChanged || controllerChanged) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted) {
          return;
        }
        _notifyScrollToBottomIfChanged();
        _syncFromScrollController();
      });
    }
  }

  @override
  void dispose() {
    widget.input.scrollController.removeListener(_syncFromScrollController);
    super.dispose();
  }

  void _syncFromScrollController() {
    if (!mounted) {
      return;
    }
    final controller = widget.input.scrollController;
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

  void _notifyScrollToBottomIfChanged() {
    if (_lastNotifiedScrollToBottom == _showScrollToBottom) {
      return;
    }
    _lastNotifiedScrollToBottom = _showScrollToBottom;
    widget.onScrollToBottomVisibilityChanged?.call(_showScrollToBottom);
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
          _notifyScrollToBottomIfChanged();
        });
      }
      return;
    }
    setState(() {
      _showScrollToBottom = next;
    });
    _notifyScrollToBottomIfChanged();
  }

  @override
  Widget build(BuildContext context) {
    final style = widget.style;
    final input = widget.input;
    final callbacks = widget.callbacks;
    final nextBlocked = widget.nextBlocked;
    final overlayState = resolveTerminalOverlayState(widget.session);
    final isLive = overlayState is TerminalOverlayLive;
    final collapsedKeyBarHeight = TerminalKeyboardBar.collapsedHeight(
      rows: input.keyboardRows,
      bottomSafePadding: MediaQuery.paddingOf(context).bottom,
    );

    return LayoutBuilder(
      builder: (context, constraints) {
        final stableSurfaceHeight = constraints.hasBoundedHeight
            ? math.max(
                0.0,
                (constraints.maxHeight + input.keyboardInset) -
                    collapsedKeyBarHeight,
              )
            : null;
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
                        color: style.palette.terminalBackgroundFor(
                          style.brightness,
                        ),
                        // One terminal page = one node. Only the active session
                        // is mounted; the VT buffer lives on the session's
                        // Terminal, so re-attaching repaints the scrollback.
                        child: TerminalSurface(
                          key: ValueKey(widget.session.host.id),
                          session: widget.session,
                          palette: style.palette,
                          brightness: style.brightness,
                          fontFamily: style.fontFamily,
                          fontSize: style.fontSize,
                          onFontSizeChanged: style.onFontSizeChanged,
                          terminalMouseInput: style.terminalMouseInput,
                          focusNode: input.focusNode,
                          scrollController: input.scrollController,
                          scrollToBottomSignal: input.scrollToBottomSignal,
                          readOnly: input.inputLineActive,
                          autoResize: style.autoResize,
                          keyboardInset: input.keyboardInset,
                          stableViewportHeight: stableSurfaceHeight,
                          onTapTerminal: callbacks.onTapTerminal,
                          onTapUrl: callbacks.onTapUrl,
                          onTapFilePath: callbacks.onTapFilePath,
                          onClaimPlainTextFilePath:
                              callbacks.onClaimPlainTextFilePath,
                          onInvalidateTapResolution:
                              callbacks.onInvalidateTapResolution,
                          onCommentSelection: callbacks.onCommentSelection,
                        ),
                      ),
                    ),
                  ),
                  if (isLive &&
                      nextBlocked.showPill &&
                      nextBlocked.targets.isNotEmpty &&
                      nextBlocked.onSelectTarget != null)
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
                          target: nextBlocked.targets.first,
                          remainingCount: nextBlocked.targets.length,
                          currentNodeName: widget.session.host.name,
                          palette: style.palette,
                          brightness: style.brightness,
                          onTap: nextBlocked.onSelectTarget!,
                          onDismiss: nextBlocked.onDismissPill ?? () {},
                        ),
                      ),
                    ),
                  if (isLive)
                    Positioned(
                      right: 12,
                      bottom: 12,
                      child: TerminalScrollToBottomButton(
                        visible: _showScrollToBottom,
                        palette: style.palette,
                        brightness: style.brightness,
                        onPressed: input.onScrollToBottom,
                      ),
                    ),
                  switch (overlayState) {
                    TerminalOverlayLive() => const SizedBox.shrink(),
                    TerminalOverlaySwitching()
                        when widget.suppressSwitchingOverlay =>
                      const SizedBox.shrink(),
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
                          palette: style.palette,
                          brightness: style.brightness,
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
                          palette: style.palette,
                          brightness: style.brightness,
                          onReconnect: () => widget.session
                              .reconnectOnUserIntent(allowFailed: true),
                        ),
                      ),
                  },
                ],
              ),
            ),
            _BottomChromeHeightObserver(
              onHeightChanged: widget.onBottomChromeHeightChanged,
              child: Column(
                mainAxisSize: MainAxisSize.min,
                children: [
                  if (input.inputLineActive)
                    TerminalComposeInputBar(
                      palette: style.palette,
                      brightness: style.brightness,
                      controller: input.composeController,
                      focusNode: input.composeFocusNode,
                      onSend: callbacks.onComposeSend,
                      onInsert: callbacks.onComposeInsert,
                      modifiersArmed: () =>
                          widget.session.keyboard.ctrl ||
                          widget.session.keyboard.alt,
                      onModifierChord: widget.session.sendModifierChord,
                      onImageInserted: callbacks.onComposeImageInserted,
                      onLargeTextPasted: callbacks.onComposeLargeTextPasted,
                      queuedCommentCount: input.queuedCommentCount,
                      onOpenComments: callbacks.onOpenComments,
                    ),
                  TerminalKeyboardBar(
                    controller: widget.session,
                    focusNode: input.focusNode,
                    palette: style.palette,
                    brightness: style.brightness,
                    rows: input.keyboardRows,
                    inputLineActive: input.inputLineActive,
                    keyboardUp: input.keyboardUp,
                    onOpenTabs: callbacks.onOpenTabs,
                    onDismissKeyboard: callbacks.onDismissKeyboard,
                    onDismissBlockedKeypad: callbacks.onDismissBlockedKeypad,
                    onShowBlockedKeyboard: callbacks.onShowBlockedKeyboard,
                    onUpload: callbacks.onUpload,
                    hasRecentScreenshot: input.hasRecentScreenshot,
                    onUploadLongPress: callbacks.onUploadLongPress,
                  ),
                ],
              ),
            ),
          ],
        );
      },
    );
  }
}

class _BottomChromeHeightObserver extends SingleChildRenderObjectWidget {
  const _BottomChromeHeightObserver({
    required this.onHeightChanged,
    required super.child,
  });

  final ValueChanged<double>? onHeightChanged;

  @override
  _RenderBottomChromeHeightObserver createRenderObject(BuildContext context) =>
      _RenderBottomChromeHeightObserver(onHeightChanged);

  @override
  void updateRenderObject(
    BuildContext context,
    _RenderBottomChromeHeightObserver renderObject,
  ) {
    renderObject.onHeightChanged = onHeightChanged;
  }
}

class _RenderBottomChromeHeightObserver extends RenderProxyBox {
  _RenderBottomChromeHeightObserver(this._onHeightChanged);

  ValueChanged<double>? _onHeightChanged;
  double? _lastReportedHeight;
  double? _latestHeight;
  bool _pendingReport = false;

  set onHeightChanged(ValueChanged<double>? value) {
    if (_onHeightChanged == value) {
      return;
    }
    _onHeightChanged = value;
    final latest = _latestHeight;
    if (value != null && latest != null) {
      _lastReportedHeight = null;
      _scheduleReport(latest);
    }
  }

  void _scheduleReport(double height) {
    _latestHeight = height;
    if (_pendingReport) {
      return;
    }
    _pendingReport = true;
    SchedulerBinding.instance.addPostFrameCallback((_) {
      _pendingReport = false;
      final next = _latestHeight;
      if (!attached || next == null) {
        return;
      }
      final prev = _lastReportedHeight;
      if (prev != null && (prev - next).abs() <= 0.01) {
        return;
      }
      _lastReportedHeight = next;
      _onHeightChanged?.call(next);
    });
  }

  @override
  void performLayout() {
    super.performLayout();
    final height = size.height;
    final prev = _lastReportedHeight;
    if (prev != null && (prev - height).abs() <= 0.01) {
      return;
    }
    _scheduleReport(height);
  }
}
