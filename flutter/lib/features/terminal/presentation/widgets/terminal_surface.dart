import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/domain/terminal_url_extractor.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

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
    this.onTapTerminal,
    this.onTapUrl,
    this.onTapFilePath,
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

  /// Notifies the inner [TerminalView] to snap to the bottom and re-arm
  /// follow-bottom, even when `pixels == maxScrollExtent` already.
  final ValueListenable<int>? scrollToBottomSignal;

  /// Input line mode: the terminal takes no soft-keyboard input, so a tap or
  /// scroll never pops the keyboard up.
  final bool readOnly;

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

  @override
  State<TerminalSurface> createState() => _TerminalSurfaceState();
}

class _TerminalSurfaceState extends State<TerminalSurface> {
  final _terminalViewKey = GlobalKey<TerminalViewState>();
  final _pinchPointers = <int, Offset>{};
  double? _pinchStartDistance;
  double? _pinchStartFontSize;
  late final TerminalController _terminalController;

  static PointerInputs _pointerInputsFor(bool terminalMouseInput) {
    return terminalMouseInput
        ? const PointerInputs({PointerInput.tap})
        : const PointerInputs.none();
  }

  @override
  void initState() {
    super.initState();
    _terminalController = TerminalController(
      pointerInputs: _pointerInputsFor(widget.terminalMouseInput),
    );
    widget.scrollToBottomSignal?.addListener(_handleScrollToBottomSignal);
    WidgetsBinding.instance.addPostFrameCallback((_) => _connectIfNeeded());
  }

  @override
  void didUpdateWidget(covariant TerminalSurface oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.terminalMouseInput != widget.terminalMouseInput) {
      _terminalController.setPointerInputs(
        _pointerInputsFor(widget.terminalMouseInput),
      );
    }
    if (oldWidget.scrollToBottomSignal != widget.scrollToBottomSignal) {
      oldWidget.scrollToBottomSignal?.removeListener(
        _handleScrollToBottomSignal,
      );
      widget.scrollToBottomSignal?.addListener(_handleScrollToBottomSignal);
    }
    if (oldWidget.session != widget.session) {
      WidgetsBinding.instance.addPostFrameCallback((_) => _connectIfNeeded());
    }
  }

  @override
  void dispose() {
    widget.scrollToBottomSignal?.removeListener(_handleScrollToBottomSignal);
    _terminalController.dispose();
    super.dispose();
  }

  void _handleScrollToBottomSignal() {
    _terminalViewKey.currentState?.scrollToBottom();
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

  void _handleTapUp(TapUpDetails details, CellOffset cellOffset) {
    // A tap always keeps its existing job (e.g. dismissing the soft keyboard in
    // Input line mode); link and file-path detection is additive.
    widget.onTapTerminal?.call();
    if (widget.onTapUrl != null || widget.onTapFilePath != null) {
      final target = extractTerminalTapTargetAt(
        widget.session.terminal,
        cellOffset,
      );
      switch (target) {
        case TerminalUrlTarget(:final url):
          widget.onTapUrl?.call(url);
        case TerminalFilePathTarget():
          widget.onTapFilePath?.call(target);
        case null:
          break;
      }
    }
  }

  /// A tap on an unambiguous link (URL or explicit OSC 8 `file://` hyperlink)
  /// is the app's, not the pane's: it must not also reach a mouse-reporting
  /// program as a click, or the program (herdr, a TUI) opens the same link on
  /// the node's own host. Plain-text slash tokens (e.g. `/help`, `y/n`) are
  /// intentionally NOT reserved at press time so TUI buttons stay interactive.
  bool _reservesTap(CellOffset cellOffset) {
    final target = extractTerminalTapTargetAt(
      widget.session.terminal,
      cellOffset,
    );
    return switch (target) {
      TerminalUrlTarget() => widget.onTapUrl != null,
      TerminalFilePathTarget(:final fromOsc8) =>
        fromOsc8 && widget.onTapFilePath != null,
      _ => false,
    };
  }

  @override
  Widget build(BuildContext context) {
    final terminalTheme = widget.palette.terminalThemeFor(widget.brightness);
    // Keep the terminal's reported colors in sync so OSC 10 / OSC 11 queries
    // from remote programs match what is on screen.
    widget.session.terminal
      ..foregroundColor = terminalTheme.foreground
      ..backgroundColor = terminalTheme.background;
    return ClipRect(
      child: Listener(
        behavior: HitTestBehavior.translucent,
        onPointerDown: _handlePointerDown,
        onPointerMove: _handlePointerMove,
        onPointerUp: _handlePointerEnd,
        onPointerCancel: _handlePointerEnd,
        child: TerminalView(
              widget.session.terminal,
              key: _terminalViewKey,
              controller: _terminalController,
              resizeHoldController: widget.session.resizeHold,
              scrollController: widget.scrollController,
              lockMainBufferHeight:
                  defaultTargetPlatform == TargetPlatform.iOS ||
                  defaultTargetPlatform == TargetPlatform.android,
              focusNode: widget.focusNode,
              autofocus:
                  !widget.readOnly &&
                  widget.focusNode != null &&
                  !widget.session.isActiveTabBlocked,
              readOnly: widget.readOnly,
              onTapUp:
                  (widget.onTapTerminal == null &&
                      widget.onTapUrl == null &&
                      widget.onTapFilePath == null)
                  ? null
                  : _handleTapUp,
              reservesTap:
                  (widget.onTapUrl == null && widget.onTapFilePath == null)
                  ? null
                  : _reservesTap,
              deleteDetection: true,
              keyboardType: TextInputType.visiblePassword,
              theme: terminalTheme,
              textStyle: TerminalStyle(
                fontFamily: widget.fontFamily,
                fontSize: widget.fontSize,
              ),
              padding: const EdgeInsets.fromLTRB(0, 6, 0, 4),
              alwaysShowCursor: true,
            ),
      ),
    );
  }
}
