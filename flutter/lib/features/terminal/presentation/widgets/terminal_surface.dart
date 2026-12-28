import 'dart:async';
import 'dart:convert';
import 'dart:math' as math;

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/shell_layout_class.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/domain/terminal_url_extractor.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:vt/vt.dart';

/// Outcome of attempting to claim a plain-text remote path tap before
/// forwarding the tap as a synthetic mouse click.
enum PlainTextFilePathClaim {
  /// The token resolved to a real remote file and the app took over the tap.
  claimed,

  /// The token genuinely did not resolve to a real remote file; safe to
  /// forward as a synthetic mouse click.
  notAFile,

  /// The tap was superseded, disconnected, or resolution failed; consume
  /// without forwarding a delayed click.
  superseded,
}

class TerminalSurface extends StatefulWidget {
  const TerminalSurface({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.fontFamily,
    required this.fontSize,
    required this.onFontSizeChanged,
    required this.terminalMouseInput,
    required this.focusNode,
    this.scrollController,
    this.scrollToBottomSignal,
    this.readOnly = false,
    this.autoResize = true,
    this.keyboardInset = 0,
    this.stableViewportHeight,
    this.onTapTerminal,
    this.onTapUrl,
    this.onTapFilePath,
    this.onClaimPlainTextFilePath,
    this.onInvalidateTapResolution,
    this.onCommentSelection,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final String fontFamily;
  final double fontSize;
  final ValueChanged<double> onFontSizeChanged;
  final bool terminalMouseInput;
  final FocusNode? focusNode;
  final ScrollController? scrollController;

  /// Notifies the inner [VtTerminalView] to snap to the bottom and re-arm
  /// follow-bottom, even when `pixels == maxScrollExtent` already.
  final ValueListenable<int>? scrollToBottomSignal;

  /// Input line mode: the terminal takes no soft-keyboard input, so a tap or
  /// scroll never pops the keyboard up.
  final bool readOnly;

  /// When true, the terminal resizes to fit the viewport width. When false,
  /// the terminal stays at its locked column width and pans horizontally.
  final bool autoResize;

  /// Raw bottom soft-keyboard inset read above the Scaffold, in logical pixels.
  /// Passed to [VtTerminalView] as fallback when [stableViewportHeight] is null.
  final double keyboardInset;

  /// Resting height of this surface in logical pixels when transient bottom
  /// chrome (soft keyboard, compose input bar, expanded key drawer, blocked
  /// keypad) is collapsed. Forwarded to [VtTerminalView.stableViewportHeight].
  final double? stableViewportHeight;

  /// Invoked on a terminal tap; used to dismiss the soft keyboard in Input line
  /// mode.
  final VoidCallback? onTapTerminal;

  /// Invoked with an `http://` / `https://` URL printed under the tapped cell,
  /// when a tap lands on one. Null disables URL detection.
  final ValueChanged<String>? onTapUrl;

  /// Invoked with a remote file or directory path printed under the tapped cell
  /// (from an OSC 8 `file://` link or plain text). Null disables file-path
  /// detection.
  final ValueChanged<TerminalFilePathTarget>? onTapFilePath;

  /// Resolves a plain-text path target; returns [PlainTextFilePathClaim.claimed]
  /// when it names a real remote file and the app has taken over the tap,
  /// [PlainTextFilePathClaim.notAFile] when it genuinely did not resolve to a
  /// file (safe to forward as a mouse click), or
  /// [PlainTextFilePathClaim.superseded] when the tap is stale or failed
  /// (consume with no mouse forward).
  final Future<PlainTextFilePathClaim> Function(TerminalFilePathTarget target)?
  onClaimPlainTextFilePath;

  /// Invoked synchronously at the start of any terminal tap so the page can
  /// supersede an in-flight plain-text path claim without running full
  /// [onTapTerminal] focus/keyboard side effects.
  final VoidCallback? onInvalidateTapResolution;

  /// Invoked when the user taps `Comment` in the terminal text-selection
  /// context menu, carrying the trimmed selected text.
  final ValueChanged<String>? onCommentSelection;

  @override
  State<TerminalSurface> createState() => _TerminalSurfaceState();
}

class _TerminalSurfaceState extends State<TerminalSurface> {
  GlobalKey<VtTerminalViewState> _terminalViewKey =
      GlobalKey<VtTerminalViewState>();
  final ScrollController _horizontalScrollController = ScrollController();
  final _pinchPointers = <int, Offset>{};
  double? _pinchStartDistance;
  double? _pinchStartFontSize;
  bool _allowAutofocus = false;

  @override
  void initState() {
    super.initState();
    _allowAutofocus =
        !widget.readOnly &&
        widget.focusNode != null &&
        !widget.session.isActiveTabBlocked;
    WidgetsBinding.instance.addPostFrameCallback((_) => _connectIfNeeded());
  }

  @override
  void dispose() {
    _horizontalScrollController.dispose();
    super.dispose();
  }

  @override
  void didUpdateWidget(covariant TerminalSurface oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.session != widget.session) {
      // Mount a fresh VtTerminalView for the new session so a disposed
      // previous session's VtTerminal is never dereferenced by the old
      // render box during build().
      _terminalViewKey = GlobalKey<VtTerminalViewState>();
      _allowAutofocus =
          !widget.readOnly &&
          widget.focusNode != null &&
          !widget.session.isActiveTabBlocked;
      WidgetsBinding.instance.addPostFrameCallback((_) => _connectIfNeeded());
    }
  }

  Future<void> _connectIfNeeded() async {
    if (!mounted || !widget.session.shouldConnect) return;
    await widget.session.connect();
  }

  void _handlePointerDown(PointerDownEvent event) {
    _pinchPointers[event.pointer] = event.localPosition;
    if (_pinchPointers.length == 2) {
      _pinchStartDistance = _pinchDistance;
      _pinchStartFontSize = widget.fontSize;
    }
  }

  void _handlePointerMove(PointerMoveEvent event) {
    if (!_pinchPointers.containsKey(event.pointer)) {
      return;
    }
    _pinchPointers[event.pointer] = event.localPosition;
    final startDistance = _pinchStartDistance;
    final startFontSize = _pinchStartFontSize;
    if (_pinchPointers.length != 2 ||
        startDistance == null ||
        startDistance == 0 ||
        startFontSize == null) {
      return;
    }
    widget.onFontSizeChanged(startFontSize * (_pinchDistance / startDistance));
  }

  void _handlePointerEnd(PointerEvent event) {
    _pinchPointers.remove(event.pointer);
    if (_pinchPointers.length < 2) {
      _pinchStartDistance = null;
      _pinchStartFontSize = null;
    }
  }

  double get _pinchDistance {
    final points = _pinchPointers.values.take(2).toList();
    if (points.length < 2) {
      return 0;
    }
    return (points[0] - points[1]).distance;
  }

  KeyEventResult _handleKeyEvent(FocusNode node, KeyEvent event) {
    if (widget.readOnly || !widget.session.keyboard.hasModifiers) {
      return KeyEventResult.ignored;
    }
    final bytes = widget.session.keyboard.encodeKeyEvent(event);
    if (bytes.isEmpty) {
      return KeyEventResult.ignored;
    }
    _terminalViewKey.currentState?.releaseResizeHold();
    _terminalViewKey.currentState?.scrollToBottom();
    widget.session.sendInputBytes(bytes);
    return KeyEventResult.handled;
  }

  bool _handleTextInput(String text) {
    if (widget.readOnly || !widget.session.keyboard.hasModifiers) {
      return false;
    }
    widget.session.sendModifierChord(text);
    return true;
  }

  bool _handleSoftKey(VtKey key) {
    if (widget.readOnly || !widget.session.keyboard.hasModifiers) {
      return false;
    }
    widget.session.sendKey(key);
    return true;
  }

  /// A tap on an unambiguous link (URL or explicit OSC 8 `file://` hyperlink)
  /// is the app's, not the pane's: it must not also reach a mouse-reporting
  /// program as a click, or the program (herdr, a TUI) opens the same link on
  /// the node's own host. Plain-text slash tokens (e.g. `/help`, `y/n`) are
  /// intentionally NOT reserved so TUI buttons stay interactive.
  bool _isReservedTapTarget(TerminalTapTarget? target) {
    return switch (target) {
      TerminalUrlTarget() => widget.onTapUrl != null,
      TerminalFilePathTarget(:final fromOsc8) =>
        fromOsc8 && widget.onTapFilePath != null,
      _ => false,
    };
  }

  bool get _mouseForwardingActive {
    final terminal = widget.session.terminal;
    return widget.terminalMouseInput &&
        !terminal.isDisposed &&
        terminal.isMouseTracking;
  }

  bool _tryForwardMouseTap(VtCellOffset cellOffset) {
    if (!_mouseForwardingActive) {
      return false;
    }
    final terminal = widget.session.terminal;
    final col = cellOffset.x + 1;
    final row = cellOffset.y + 1;
    if (terminal.isModeEnabled(TerminalMode.mouseFormatSgr)) {
      final press = utf8.encode('\x1b[<0;$col;${row}M');
      final release = utf8.encode('\x1b[<0;$col;${row}m');
      widget.session.sendInputBytes(Uint8List.fromList(press));
      widget.session.sendInputBytes(Uint8List.fromList(release));
      return true;
    }
    if (col <= 223 && row <= 223) {
      final press = Uint8List.fromList([
        0x1B,
        0x5B,
        0x4D,
        32,
        col + 32,
        row + 32,
      ]);
      final release = Uint8List.fromList([
        0x1B,
        0x5B,
        0x4D,
        35,
        col + 32,
        row + 32,
      ]);
      widget.session.sendInputBytes(press);
      widget.session.sendInputBytes(release);
      return true;
    }
    return false;
  }

  bool _tryForwardMouseWheel(VtAlternateScrollEvent event) {
    if (!_mouseForwardingActive) {
      return false;
    }
    // One report per row of finger travel — ≈17 logical px at the default
    // font size — so the pace matches the DEC 1007 arrow route below and the
    // program scrolls 3 rows (herdr's mouse_scroll_lines) per row of drag.
    // Device-calibrated: a coarser pace (one report per 3 rows) read as
    // "scrolls slowly" on a phone, so resist coarsening it untested.
    final terminal = widget.session.terminal;
    final button = event.rows > 0 ? 64 : 65;
    final col = event.cell.x + 1;
    final row = event.cell.y + 1;
    final count = event.rows.abs();
    if (terminal.isModeEnabled(TerminalMode.mouseFormatSgr)) {
      final report = Uint8List.fromList(
        utf8.encode('\x1b[<$button;$col;${row}M'),
      );
      for (var i = 0; i < count; i++) {
        widget.session.sendInputBytes(report);
      }
      return true;
    }
    if (col <= 223 && row <= 223) {
      final report = Uint8List.fromList([
        0x1B,
        0x5B,
        0x4D,
        32 + button,
        32 + col,
        32 + row,
      ]);
      for (var i = 0; i < count; i++) {
        widget.session.sendInputBytes(report);
      }
    }
    return true;
  }

  void _handleAlternateScroll(VtAlternateScrollEvent event) {
    if (event.rows == 0) {
      return;
    }
    if (_tryForwardMouseWheel(event)) {
      return;
    }
    final terminal = widget.session.terminal;
    if (terminal.isDisposed ||
        terminal.activeScreen != TerminalScreen.alternate ||
        !terminal.isModeEnabled(TerminalMode.mouseAlternateScroll)) {
      return;
    }
    final appCursor = terminal.isModeEnabled(TerminalMode.cursorKeys);
    final up = event.rows > 0;
    final bytes = Uint8List.fromList(
      appCursor
          ? (up ? const [0x1B, 0x4F, 0x41] : const [0x1B, 0x4F, 0x42])
          : (up ? const [0x1B, 0x5B, 0x41] : const [0x1B, 0x5B, 0x42]),
    );
    final count = event.rows.abs();
    for (var i = 0; i < count; i++) {
      widget.session.sendInputBytes(bytes);
    }
  }

  Future<void> _claimOrForwardPlainTextFilePath(
    Future<PlainTextFilePathClaim> Function(TerminalFilePathTarget target)
    claim,
    TerminalFilePathTarget target,
    VtCellOffset cellOffset,
  ) async {
    final result = await claim(target);
    if (result != PlainTextFilePathClaim.notAFile || !mounted) {
      return;
    }
    _tryForwardMouseTap(cellOffset);
  }

  void _handleTapUp(TapUpDetails details, VtCellOffset cellOffset) {
    widget.onInvalidateTapResolution?.call();
    TerminalTapTarget? target;
    if (widget.onTapUrl != null ||
        widget.onTapFilePath != null ||
        widget.onClaimPlainTextFilePath != null) {
      target = extractTerminalTapTargetAt(
        widget.session.terminal,
        cellOffset,
        frame: widget.session.viewport.update(),
      );
    }

    // A tap always keeps its existing job (e.g. notifying focus and dismissing
    // the soft keyboard in Input line mode), even when the tap is also
    // forwarded as a mouse click to a mouse-reporting TUI.
    widget.onTapTerminal?.call();

    final claimPlainText = widget.onClaimPlainTextFilePath;
    if (target is TerminalFilePathTarget &&
        !target.fromOsc8 &&
        !_isReservedTapTarget(target) &&
        _mouseForwardingActive &&
        isRemotePathShapedToken(target.rawPath) &&
        claimPlainText != null) {
      unawaited(
        _claimOrForwardPlainTextFilePath(claimPlainText, target, cellOffset),
      );
      return;
    }

    if (!_isReservedTapTarget(target) && _tryForwardMouseTap(cellOffset)) {
      return;
    }

    switch (target) {
      case TerminalUrlTarget(:final url):
        widget.onTapUrl?.call(url);
      case TerminalFilePathTarget():
        widget.onTapFilePath?.call(target);
      case null:
        break;
    }
  }

  @override
  Widget build(BuildContext context) {
    final appTheme = widget.palette.terminalThemeFor(widget.brightness);
    // Keep the terminal's reported colors and 16-color ANSI palette in sync so
    // rendered cells and OSC 10 / OSC 11 queries match what is on screen.
    appTheme.applyTo(widget.session.terminal);
    // Wide iPad terminals sit next to the sidebar divider (or the screen edge),
    // so they use the same 12dp gutter as the header meta row and input bar.
    // Phone/compact terminals remain edge-to-edge.
    final embeddedTablet =
        defaultTargetPlatform == TargetPlatform.iOS &&
        shellLayoutClassOf(context).isTablet;
    final textStyle = TerminalStyle(
      fontFamily: widget.fontFamily,
      fontSize: widget.fontSize,
    );
    final vtView = VtTerminalView(
      widget.session.terminal,
      key: _terminalViewKey,
      viewport: widget.session.viewport,
      imageLayer: widget.session.imageLayer,
      localEcho: widget.session.localEcho,
      repaint: widget.session.terminalRepaint,
      resizeHoldController: widget.session.resizeHold,
      scrollController: widget.scrollController,
      scrollToBottomSignal: widget.scrollToBottomSignal,
      autoResize: widget.autoResize,
      lockMainBufferHeight:
          widget.stableViewportHeight != null ||
          !widget.autoResize ||
          defaultTargetPlatform == TargetPlatform.iOS ||
          defaultTargetPlatform == TargetPlatform.android,
      keyboardInset: widget.keyboardInset,
      stableViewportHeight: widget.stableViewportHeight,
      focusNode: widget.focusNode,
      autofocus:
          _allowAutofocus &&
          !widget.readOnly &&
          widget.focusNode != null &&
          !widget.session.isActiveTabBlocked,
      readOnly: widget.readOnly,
      deleteDetection: true,
      keyboardType: TextInputType.visiblePassword,
      keyboardAppearance: widget.brightness,
      onResize: widget.session.handleViewportResize,
      onKeyEvent: _handleKeyEvent,
      onTextInput: _handleTextInput,
      onSoftKey: _handleSoftKey,
      onInput: widget.session.sendInputBytes,
      onTapUp:
          (widget.onTapTerminal == null &&
              widget.onTapUrl == null &&
              widget.onTapFilePath == null &&
              widget.onClaimPlainTextFilePath == null &&
              widget.onInvalidateTapResolution == null &&
              !widget.terminalMouseInput)
          ? null
          : _handleTapUp,
      onAlternateScroll: _handleAlternateScroll,
      selectionContextMenuItemsBuilder: widget.onCommentSelection == null
          ? null
          : (defaultItems, selectedText, clearSelection) {
              final quote = selectedText.trim();
              if (quote.isEmpty) {
                return defaultItems;
              }
              return <ContextMenuButtonItem>[
                ...defaultItems,
                ContextMenuButtonItem(
                  label: 'Comment',
                  onPressed: () {
                    clearSelection();
                    widget.onCommentSelection!(quote);
                  },
                ),
              ];
            },
      theme: appTheme.toVtTheme(),
      textStyle: textStyle,
      padding: embeddedTablet
          ? const EdgeInsets.fromLTRB(12, 6, 12, 4)
          : const EdgeInsets.fromLTRB(0, 6, 0, 4),
      alwaysShowCursor: true,
    );

    final Widget surfaceChild = widget.autoResize
        ? vtView
        : LayoutBuilder(
            builder: (context, constraints) {
              final textScaler =
                  MediaQuery.maybeTextScalerOf(context) ?? TextScaler.noScaling;
              final cellWidth = TerminalPainter.measureCellSize(
                textStyle,
                textScaler: textScaler,
              ).width;
              final lockedCols = widget.session.lockedColumns;
              final contentWidth = math.max(
                constraints.maxWidth,
                (lockedCols * cellWidth).ceilToDouble(),
              );
              return RawScrollbar(
                controller: _horizontalScrollController,
                thumbVisibility: true,
                thickness: 3,
                radius: const Radius.circular(2),
                thumbColor: widget.palette
                    .mutedForegroundFor(widget.brightness)
                    .withValues(alpha: 0.45),
                scrollbarOrientation: ScrollbarOrientation.bottom,
                notificationPredicate: (notification) =>
                    notification.metrics.axis == Axis.horizontal,
                child: SingleChildScrollView(
                  controller: _horizontalScrollController,
                  scrollDirection: Axis.horizontal,
                  physics: const ClampingScrollPhysics(),
                  child: SizedBox(
                    width: contentWidth,
                    height: constraints.hasBoundedHeight
                        ? constraints.maxHeight
                        : null,
                    child: vtView,
                  ),
                ),
              );
            },
          );

    return ClipRect(
      child: Listener(
        behavior: HitTestBehavior.translucent,
        onPointerDown: _handlePointerDown,
        onPointerMove: _handlePointerMove,
        onPointerUp: _handlePointerEnd,
        onPointerCancel: _handlePointerEnd,
        child: surfaceChild,
      ),
    );
  }
}
