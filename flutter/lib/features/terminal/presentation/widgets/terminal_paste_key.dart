import 'dart:async';
import 'dart:io' show Platform;

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar_layout.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_keyboard_bar_keys.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_keycap.dart';

/// Platform view type registered by `TunnPasteControl` in iOS `Runner`.
const terminalIosPasteControlViewType = 'sh.tunn/paste_control';

/// Per-view method channel name matching `TunnPasteControl.channelName(for:)`.
String terminalIosPasteControlChannelName(int viewId) =>
    '$terminalIosPasteControlViewType/$viewId';

/// Terminal keyboard bar Paste keycap.
///
/// On iOS, embeds a native `UIPasteControl` via [UiKitView] inside the shared
/// keycap border/lip decoration so tapping Paste authorizes pasteboard reads
/// directly without triggering the system "Allow Paste" confirmation dialog.
/// On Android, desktop, and non-iOS widget tests, renders the standard
/// [TerminalKeyboardKey] backed by [onFallbackPaste].
class TerminalPasteKey extends StatefulWidget {
  const TerminalPasteKey({
    required this.palette,
    required this.brightness,
    required this.onPasteText,
    required this.onFallbackPaste,
    this.useNativePasteControl,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;

  /// Invoked when the native iOS `UIPasteControl` delivers text (or null when
  /// the pasteboard has no plain-text content).
  final ValueChanged<String?> onPasteText;

  /// Invoked on non-iOS platforms (Android, tests) or if the native view
  /// requests the legacy `Clipboard.getData` fallback.
  final VoidCallback onFallbackPaste;

  /// Optional test override for whether to mount the iOS [UiKitView].
  /// Null defaults to `!kIsWeb && Platform.isIOS`.
  final bool? useNativePasteControl;

  @override
  State<TerminalPasteKey> createState() => _TerminalPasteKeyState();
}

class _TerminalPasteKeyState extends State<TerminalPasteKey> {
  // Inset inside the 1pt keycap border so UIPasteControl's rounded fill stays
  // flush with the outer 8pt keycap radius without bleeding past the border.
  static const double _innerCornerRadius = terminalKeyboardKeyRadius - 1;

  MethodChannel? _channel;
  Map<String, Object>? _creationParams;
  Map<String, Object>? _lastSentStyle;

  bool get _useNative =>
      widget.useNativePasteControl ?? (!kIsWeb && Platform.isIOS);

  Map<String, Object> _currentStyleParams() {
    final fg = widget.palette.foregroundFor(widget.brightness);
    final bg = terminalKeycapColor(widget.palette, widget.brightness);
    return <String, Object>{
      'foregroundColor': fg.toARGB32(),
      'backgroundColor': bg.toARGB32(),
      'cornerRadius': _innerCornerRadius,
      'isDark': widget.brightness == Brightness.dark,
    };
  }

  bool _sameStyle(Map<String, Object>? a, Map<String, Object> b) {
    if (a == null || a.length != b.length) {
      return false;
    }
    for (final entry in b.entries) {
      if (a[entry.key] != entry.value) {
        return false;
      }
    }
    return true;
  }

  void _handlePlatformViewCreated(int viewId) {
    _detachChannel();
    if (!mounted || !_useNative) {
      return;
    }
    final channel = MethodChannel(terminalIosPasteControlChannelName(viewId));
    channel.setMethodCallHandler(_handleNativeCall);
    _channel = channel;

    final currentStyle = _currentStyleParams();
    if (!_sameStyle(_lastSentStyle, currentStyle)) {
      unawaited(_pushStyle(currentStyle));
    }
  }

  Future<void> _handleNativeCall(MethodCall call) async {
    if (!mounted) {
      return;
    }
    switch (call.method) {
      case 'onPaste':
        final arg = call.arguments;
        widget.onPasteText(arg is String ? arg : null);
      case 'onFallbackPaste':
        widget.onFallbackPaste();
    }
  }

  Future<void> _pushStyle(Map<String, Object> style) async {
    final channel = _channel;
    if (channel == null) {
      return;
    }
    _lastSentStyle = style;
    try {
      await channel.invokeMethod<void>('updateStyle', style);
    } on MissingPluginException {
      // Safe no-op in tests or if the platform view is mid-teardown.
    } on PlatformException {
      // Safe no-op if the platform view was disposed concurrently.
    }
  }

  void _detachChannel() {
    _channel?.setMethodCallHandler(null);
    _channel = null;
  }

  @override
  void didUpdateWidget(covariant TerminalPasteKey oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (!_useNative) {
      _detachChannel();
      _creationParams = null;
      _lastSentStyle = null;
      return;
    }
    final nextStyle = _currentStyleParams();
    if (_channel != null && !_sameStyle(_lastSentStyle, nextStyle)) {
      unawaited(_pushStyle(nextStyle));
    }
  }

  @override
  void dispose() {
    _detachChannel();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    if (!_useNative) {
      return TerminalKeyboardKey(
        icon: Icons.content_paste_rounded,
        palette: widget.palette,
        brightness: widget.brightness,
        onPressed: widget.onFallbackPaste,
      );
    }

    final creationParams = _creationParams ??= _currentStyleParams();
    _lastSentStyle ??= creationParams;

    // Container automatically applies decoration.padding (1pt from Border.all),
    // giving the embedded UIPasteControl exact 42x34 bounds inside the 44x36
    // keycap hairline border and bottom lip.
    return Padding(
      padding: const EdgeInsets.symmetric(horizontal: 2),
      child: Container(
        width: terminalKeyboardIconKeyMinWidth,
        height: terminalKeyboardKeyHeight,
        decoration: terminalKeycapDecoration(
          widget.palette,
          widget.brightness,
        ),
        child: UiKitView(
          viewType: terminalIosPasteControlViewType,
          creationParams: creationParams,
          creationParamsCodec: const StandardMessageCodec(),
          onPlatformViewCreated: _handlePlatformViewCreated,
        ),
      ),
    );
  }
}
