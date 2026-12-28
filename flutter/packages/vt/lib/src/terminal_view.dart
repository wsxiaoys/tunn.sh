import 'dart:async' show Timer, scheduleMicrotask;
import 'dart:convert' show utf8;
import 'dart:math' as math;
import 'dart:ui' show Picture, PictureRecorder;

import 'package:flutter/foundation.dart';
import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter/scheduler.dart';
import 'package:flutter/services.dart';
import 'package:ghostty_dart/ghostty_dart.dart';
import 'package:vt/src/contrast.dart';
import 'package:vt/src/image_layer.dart';
import 'package:vt/src/input.dart';
import 'package:vt/src/local_echo.dart';
import 'package:vt/src/resize_hold_controller.dart';
import 'package:vt/src/terminal_painter.dart';
import 'package:vt/src/terminal_text_style.dart';
import 'package:vt/src/terminal_theme.dart';
import 'package:vt/src/text_input.dart';
import 'package:vt/src/viewport_model.dart';

part 'terminal_view_input.dart';
part 'terminal_view_resize_hold.dart';
part 'terminal_view_selection.dart';
part 'terminal_view_state.dart';
part 'viewport_render_object.dart';

/// How text selection spans across multiple rows.
enum VtSelectionMode {
  /// Linear selection that flows from the end of one row to the start of the
  /// next.
  line,

  /// Rectangular (block) selection bounded by the start and end columns.
  block,
}

/// 0-based column and row offset inside the visible terminal viewport.
@immutable
final class VtCellOffset {
  const VtCellOffset(this.x, this.y);

  /// 0-based column index.
  final int x;

  /// 0-based viewport row index.
  final int y;

  /// Converts this offset into a `ghostty_dart` viewport [GridPoint].
  GridPoint toGridPoint() => GridPoint.viewport(x, y);

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is VtCellOffset && other.x == x && other.y == y;

  @override
  int get hashCode => Object.hash(x, y);

  @override
  String toString() => 'VtCellOffset($x, $y)';
}

/// A vertical scroll gesture or pointer-scroll event observed while the
/// terminal is displaying the alternate screen buffer.
@immutable
final class VtAlternateScrollEvent {
  const VtAlternateScrollEvent({required this.rows, required this.cell});

  /// Signed whole cell rows of scroll travel. Positive moves toward older
  /// content (wheel up / arrow up); negative moves toward newer content
  /// (wheel down / arrow down).
  final int rows;

  /// 0-based viewport cell offset under the pointer when the scroll occurred.
  final VtCellOffset cell;

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is VtAlternateScrollEvent &&
          other.rows == rows &&
          other.cell == cell;

  @override
  int get hashCode => Object.hash(rows, cell);

  @override
  String toString() => 'VtAlternateScrollEvent(rows: $rows, cell: $cell)';
}

/// A tappable target resolved at a viewport cell.
@immutable
sealed class VtTapTarget {
  const VtTapTarget();
}

/// An `http://` or `https://` URL target resolved at a tapped cell.
final class VtUrlTapTarget extends VtTapTarget {
  const VtUrlTapTarget(this.url);

  final String url;

  @override
  bool operator ==(Object other) =>
      identical(this, other) || other is VtUrlTapTarget && other.url == url;

  @override
  int get hashCode => url.hashCode;

  @override
  String toString() => 'VtUrlTapTarget($url)';
}

/// A file or directory path target resolved at a tapped cell (from an OSC 8
/// `file://` hyperlink or a custom resolver).
final class VtFilePathTapTarget extends VtTapTarget {
  const VtFilePathTapTarget({
    required this.rawPath,
    required this.fromOsc8,
    this.line,
    this.column,
  });

  final String rawPath;
  final bool fromOsc8;
  final int? line;
  final int? column;

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is VtFilePathTapTarget &&
          other.rawPath == rawPath &&
          other.fromOsc8 == fromOsc8 &&
          other.line == line &&
          other.column == column;

  @override
  int get hashCode => Object.hash(rawPath, fromOsc8, line, column);

  @override
  String toString() =>
      'VtFilePathTapTarget(rawPath: $rawPath, fromOsc8: $fromOsc8, '
      'line: $line, column: $column)';
}

/// Resolves a [VtTapTarget] at [cell] inside [terminal], or returns `null` if
/// no tappable target sits under that cell.
typedef VtTapTargetResolver = VtTapTarget? Function(
  VtTerminal terminal,
  VtCellOffset cell,
);

/// Builds or customizes the [ContextMenuButtonItem] list shown in the
/// selection toolbar. Receives the default items (`Copy`, `Select All`),
/// the formatted [selectedText], and a [clearSelection] callback that hides
/// the toolbar and clears the terminal selection.
typedef VtSelectionContextMenuItemsBuilder =
    List<ContextMenuButtonItem> Function(
      List<ContextMenuButtonItem> defaultItems,
      String selectedText,
      VoidCallback clearSelection,
    );

const _kDefaultTheme = TerminalTheme(
  cursor: Color(0xFFFFFFFF),
  foreground: Color(0xFFE0E0E0),
  background: Color(0xFF101010),
);

/// Interactive terminal surface widget backed by `ghostty_dart`'s [VtTerminal]
/// and [VtViewport].
///
/// Renders frames through [TerminalPainter], drives scrollback through a
/// [ScrollController] + [VtViewport.scrollViewport], encodes keyboard events
/// through [VtKeyboard] / [VtKeyEventMapper], and drives engine-backed text
/// selection through [SelectionGesture] and [VtTerminalSelection].
class VtTerminalView extends StatefulWidget {
  const VtTerminalView(
    this.terminal, {
    super.key,
    this.viewport,
    this.imageLayer,
    this.localEcho,
    this.theme = _kDefaultTheme,
    this.textStyle = const TerminalStyle(),
    this.textScaler,
    this.padding,
    this.backgroundOpacity = 1.0,
    this.minimumContrastRatio = kDefaultMinimumContrastRatio,
    this.focusNode,
    this.autofocus = false,
    this.readOnly = false,
    this.keyboardType = TextInputType.text,
    this.keyboardAppearance = Brightness.dark,
    this.deleteDetection = false,
    this.hardwareKeyboardOnly = false,
    this.autoResize = true,
    this.lockMainBufferHeight = false,
    this.keyboardInset = 0.0,
    this.stableViewportHeight,
    this.alwaysShowCursor = false,
    this.mouseCursor = SystemMouseCursors.text,
    this.scrollController,
    this.scrollPhysics,
    this.scrollToBottomSignal,
    this.repaint,
    this.resizeHoldController,
    this.synchronizedOutputTimeout = const Duration(milliseconds: 1000),
    this.optionAsAlt = OptionAsAlt.none,
    this.selectionMode = VtSelectionMode.line,
    this.onResize,
    this.onInput,
    this.onTextInput,
    this.onSoftKey,
    this.onKeyEvent,
    this.onTapTerminal,
    this.onTapUrl,
    this.onTapFilePath,
    this.onTapUp,
    this.onAlternateScroll,
    this.tapTargetResolver,
    this.selectionContextMenuItemsBuilder,
  });

  /// The underlying `ghostty_dart` terminal rendered by this widget.
  final VtTerminal terminal;

  /// Optional external [VtViewport]. When omitted, the widget creates and owns
  /// its own [VtViewport] for [terminal].
  final VtViewport? viewport;

  /// Optional Kitty graphics image layer passed through to [TerminalPainter].
  final TerminalImageLayer? imageLayer;

  /// Optional speculative local echo engine whose [LocalEchoEngine.overlay]
  /// is rendered over the active line until confirmed by server output.
  final LocalEchoEngine? localEcho;

  /// Palette-driven theme for cursor, selection, and fallback colours.
  final TerminalTheme theme;

  /// Typography configuration for [TerminalPainter].
  final TerminalStyle textStyle;

  /// Optional [TextScaler]; defaults to `MediaQuery.textScalerOf(context)`.
  final TextScaler? textScaler;

  /// Padding around the inner scrollable viewport.
  final EdgeInsets? padding;

  /// Opacity multiplier for [TerminalTheme.background].
  final double backgroundOpacity;

  /// Minimum WCAG contrast ratio enforced by [TerminalPainter] for text on a
  /// program's own background (or under reverse video). Pass `1.0` to disable
  /// contrast adjustment.
  final double minimumContrastRatio;

  /// Optional focus node for keyboard input.
  final FocusNode? focusNode;

  /// Whether this widget requests focus automatically when mounted.
  final bool autofocus;

  /// When true, key input and paste are suppressed and taps never request
  /// focus.
  final bool readOnly;

  /// Soft keyboard input type requested when this view opens a [TextInput]
  /// connection.
  final TextInputType keyboardType;

  /// Brightness of the soft keyboard requested when this view opens a
  /// [TextInput] connection.
  final Brightness keyboardAppearance;

  /// When true, seeds the IME editing buffer with sentinel spaces so soft
  /// keyboard backspace presses on an empty buffer can be detected.
  final bool deleteDetection;

  /// When true, disables the [TextInputClient] soft-keyboard bridge and uses a
  /// plain [Focus] node for hardware keyboard events only.
  final bool hardwareKeyboardOnly;

  /// When true, layout size changes resize [terminal] to match the available
  /// cell grid.
  final bool autoResize;

  /// When true, height-only viewport shrinks while on the main buffer and a
  /// transient bottom inset is present (either from [stableViewportHeight] or
  /// [keyboardInset] > 0) clip/scroll the viewport locally without shrinking
  /// [VtTerminal.rows] or emitting a transient [onResize]. Non-transient
  /// orientation or window height changes, width changes, height growth, and
  /// alternate-screen buffers still resize immediately. `false` by default.
  final bool lockMainBufferHeight;

  /// Logical pixel height currently occluded by a soft keyboard (read above
  /// the Scaffold). Used as the transient bottom inset when
  /// [stableViewportHeight] is `null`, so keyboard-driven pane height changes
  /// do not reach the remote PTY while local clipping and scrolling still use
  /// the actual pane height.
  final double keyboardInset;

  /// Optional resting height of this widget in logical pixels (including
  /// [padding]) when transient bottom chrome (soft keyboard, compose input
  /// bar, expanded key drawer, blocked keypad) is collapsed. When non-null and
  /// [lockMainBufferHeight] is true on the primary screen, grid rows are
  /// computed against this resting height rather than the transiently shrunk
  /// layout height, while local clipping and scrolling still use the actual
  /// layout height.
  final double? stableViewportHeight;

  /// When true, the cursor is painted as focused even while unfocused.
  final bool alwaysShowCursor;

  /// Mouse cursor shown while hovering over the terminal surface.
  final MouseCursor mouseCursor;

  /// Scroll controller driving the inner [Scrollable] viewport.
  final ScrollController? scrollController;

  /// Optional scroll physics for the inner [Scrollable] viewport.
  final ScrollPhysics? scrollPhysics;

  /// Snap-to-bottom signal. Whenever it notifies, the view jumps to the bottom
  /// and re-arms follow-bottom even if already at the bottom.
  final ValueListenable<int>? scrollToBottomSignal;

  /// Optional listenable notified whenever [terminal] receives new output so
  /// the widget pulls a fresh [VtFrame] and repaints.
  final Listenable? repaint;

  /// Optional transport-agnostic handle that coordinates remote PTY resize
  /// dispatch and immediate hold release with the terminal viewport.
  final TerminalResizeHoldController? resizeHoldController;

  /// Safety timeout after which a DEC Mode 2026 (`?2026h`) synchronized-output
  /// render hold is automatically released if no matching `?2026l` arrives.
  final Duration synchronizedOutputTimeout;

  /// macOS/iOS Option-as-Alt policy forwarded to [VtKeyboard] and
  /// [VtKeyEventMapper].
  final OptionAsAlt optionAsAlt;

  /// Initial selection mode ([VtSelectionMode.line] or
  /// [VtSelectionMode.block]).
  final VtSelectionMode selectionMode;

  /// Invoked whenever the widget resizes the terminal or the effective
  /// physical pixel dimensions change (e.g. a `devicePixelRatio` change),
  /// carrying the grid dimensions and whole-window physical pixel dimensions.
  final void Function(int columns, int rows, int pixelWidth, int pixelHeight)?
  onResize;

  /// Called with encoded terminal bytes whenever a key event produces output.
  final ValueChanged<Uint8List>? onInput;

  /// Optional interceptor for soft-keyboard text insertion (for example, to
  /// turn a typed character into a latched Ctrl/Alt chord). Return `true` to
  /// consume the text and prevent default UTF-8 emission.
  final bool Function(String text)? onTextInput;

  /// Optional interceptor for soft-keyboard special keys ([VtKey.backspace],
  /// [VtKey.enter]) so callers can apply latched on-screen modifiers. Return
  /// `true` to consume the key and prevent default encoding.
  final bool Function(VtKey key)? onSoftKey;

  /// Optional high-priority key event interceptor run before [VtKeyboard].
  final FocusOnKeyEventCallback? onKeyEvent;

  /// Invoked on every primary tap on the terminal surface.
  final VoidCallback? onTapTerminal;

  /// Invoked with an `http://` / `https://` URL resolved under the tapped cell.
  final ValueChanged<String>? onTapUrl;

  /// Invoked with a file path target resolved under the tapped cell.
  final ValueChanged<VtFilePathTapTarget>? onTapFilePath;

  /// Invoked on a primary tap with the raw [TapUpDetails] and tapped viewport
  /// [VtCellOffset].
  final void Function(TapUpDetails details, VtCellOffset cell)? onTapUp;

  /// Invoked when a vertical drag or pointer scroll produces one or more whole
  /// cell rows of travel while the terminal is on the alternate screen buffer.
  final void Function(VtAlternateScrollEvent event)? onAlternateScroll;

  /// Optional custom tap-target resolver. When `null`, [VtTerminalView] falls
  /// back to reading OSC 8 `hyperlinkUri` from [terminal].
  final VtTapTargetResolver? tapTargetResolver;

  /// Optional customizer for the selection toolbar button items shown when
  /// text is selected.
  final VtSelectionContextMenuItemsBuilder? selectionContextMenuItemsBuilder;

  @override
  State<VtTerminalView> createState() => VtTerminalViewState();
}
