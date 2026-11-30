import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/material.dart';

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
    required this.tmuxScrollMode,
    required this.onExitTmuxScrollMode,
    this.readOnly = false,
    this.onTapTerminal,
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
  final bool tmuxScrollMode;
  final VoidCallback onExitTmuxScrollMode;

  /// Input line mode: the terminal takes no soft-keyboard input, so a tap or
  /// scroll never pops the keyboard up.
  final bool readOnly;

  /// Invoked on a terminal tap; used to dismiss the soft keyboard in Input line
  /// mode.
  final VoidCallback? onTapTerminal;

  @override
  State<TerminalSurface> createState() => _TerminalSurfaceState();
}

class _TerminalSurfaceState extends State<TerminalSurface> {
  final _pinchPointers = <int, Offset>{};
  double? _pinchStartDistance;
  double? _pinchStartFontSize;
  double _tmuxScrollDelta = 0;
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
    if (oldWidget.session != widget.session) {
      WidgetsBinding.instance.addPostFrameCallback((_) => _connectIfNeeded());
    }
  }

  @override
  void dispose() {
    _terminalController.dispose();
    super.dispose();
  }

  Future<void> _connectIfNeeded() async {
    if (!mounted || !widget.session.shouldConnect) return;
    await widget.session.connect();
  }

  void _handlePointerDown(PointerDownEvent event) {
    if (widget.tmuxScrollMode) {
      return;
    }
    _pinchPointers[event.pointer] = event.localPosition;
    if (_pinchPointers.length == 2) {
      _pinchStartDistance = _pinchDistance;
      _pinchStartFontSize = widget.fontSize;
    }
  }

  void _handlePointerMove(PointerMoveEvent event) {
    if (widget.tmuxScrollMode) {
      return;
    }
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
    if (widget.tmuxScrollMode) {
      return;
    }
    _pinchPointers.remove(event.pointer);
    if (_pinchPointers.length < 2) {
      _pinchStartDistance = null;
      _pinchStartFontSize = null;
    }
  }

  void _handleTmuxScrollDrag(DragUpdateDetails details) {
    _tmuxScrollDelta += details.primaryDelta ?? 0;
    const step = 12.0;
    while (_tmuxScrollDelta.abs() >= step) {
      if (_tmuxScrollDelta > 0) {
        widget.session.sendKey(TerminalKey.arrowUp);
        _tmuxScrollDelta -= step;
      } else {
        widget.session.sendKey(TerminalKey.arrowDown);
        _tmuxScrollDelta += step;
      }
    }
  }

  void _handleTmuxScrollEnd(DragEndDetails details) {
    _tmuxScrollDelta = 0;
  }

  double get _pinchDistance {
    final points = _pinchPointers.values.take(2).toList();
    if (points.length < 2) {
      return 0;
    }
    return (points[0] - points[1]).distance;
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
        child: Stack(
          children: [
            TerminalView(
              widget.session.terminal,
              controller: _terminalController,
              focusNode: widget.focusNode,
              autofocus: !widget.readOnly && widget.focusNode != null,
              readOnly: widget.readOnly,
              onTapUp: widget.onTapTerminal == null
                  ? null
                  : (_, _) => widget.onTapTerminal!(),
              deleteDetection: true,
              keyboardType: TextInputType.visiblePassword,
              theme: terminalTheme,
              textStyle: TerminalStyle(
                fontFamily: widget.fontFamily,
                fontSize: widget.fontSize,
              ),
              padding: const EdgeInsets.fromLTRB(0, 6, 0, 4),
              alwaysShowCursor: true,
              simulateScroll: !widget.tmuxScrollMode,
            ),
            if (widget.tmuxScrollMode)
              Positioned.fill(
                child: GestureDetector(
                  behavior: HitTestBehavior.translucent,
                  onVerticalDragUpdate: _handleTmuxScrollDrag,
                  onVerticalDragEnd: _handleTmuxScrollEnd,
                  child: const SizedBox.expand(),
                ),
              ),
          ],
        ),
      ),
    );
  }
}
