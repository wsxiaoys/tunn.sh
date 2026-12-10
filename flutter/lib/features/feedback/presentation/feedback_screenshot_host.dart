import 'dart:async';
import 'dart:math' as math;
import 'dart:ui' as ui;

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/feedback/presentation/feedback_sheet.dart';

/// Wraps app content in a [RepaintBoundary], listens for OS screenshot
/// notifications when [enabled] is true, and surfaces a compact non-intrusive
/// floating pill that opens [FeedbackSheet] with the captured PNG.
class FeedbackScreenshotHost extends StatefulWidget {
  const FeedbackScreenshotHost({
    required this.child,
    required this.enabled,
    required this.palette,
    required this.feedbackService,
    required this.screenshotSignal,
    this.diagnosticsBuilder,
    this.navigatorKey,
    this.pillDuration = const Duration(seconds: 5),
    this.captureOverride,
    this.pickScreenshotsOverride,
    super.key,
  });

  final Widget child;

  /// Must be `false` while the app lock screen is shown so screenshots on the
  /// lock screen never trigger the feedback pill.
  final bool enabled;

  final AppPalette palette;
  final FeedbackService feedbackService;
  final ScreenshotSignal screenshotSignal;

  /// Optional callback returning redacted runtime diagnostics (never terminal
  /// contents, room IDs, IPs, or keys).
  final String Function()? diagnosticsBuilder;

  /// Optional root [NavigatorState] key used when this host wraps a
  /// [MaterialApp]'s `builder` child (above the navigator), so modal sheets
  /// and snackbars open on the navigator's context.
  final GlobalKey<NavigatorState>? navigatorKey;

  final Duration pillDuration;

  /// Optional override for PNG capture (for deterministic unit/widget tests).
  final Future<Uint8List?> Function()? captureOverride;

  /// Optional override for picking additional screenshots from the device
  /// photo library (for deterministic unit/widget tests).
  final Future<List<Uint8List>> Function()? pickScreenshotsOverride;

  static FeedbackScreenshotHostState? maybeOf(BuildContext context) =>
      context.findAncestorStateOfType<FeedbackScreenshotHostState>();

  @override
  State<FeedbackScreenshotHost> createState() => FeedbackScreenshotHostState();
}

class FeedbackScreenshotHostState extends State<FeedbackScreenshotHost>
    with WidgetsBindingObserver {
  final GlobalKey _boundaryKey = GlobalKey();
  StreamSubscription<void>? _screenshotSub;
  Timer? _pillTimer;
  final List<Uint8List> _pendingScreenshots = <Uint8List>[];
  bool _sheetOpen = false;
  bool _capturing = false;

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    _syncSubscription();
  }

  @override
  void didUpdateWidget(covariant FeedbackScreenshotHost oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.screenshotSignal != widget.screenshotSignal ||
        oldWidget.enabled != widget.enabled) {
      if (!widget.enabled) {
        _dismissPill();
      }
      _syncSubscription();
    }
  }

  @override
  void dispose() {
    WidgetsBinding.instance.removeObserver(this);
    _pillTimer?.cancel();
    unawaited(_screenshotSub?.cancel());
    super.dispose();
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    if (state != AppLifecycleState.resumed) {
      _pillTimer?.cancel();
      _pillTimer = null;
      return;
    }
    if (_pendingScreenshots.isNotEmpty && widget.enabled && !_sheetOpen) {
      _pillTimer?.cancel();
      _pillTimer = Timer(widget.pillDuration, _dismissPill);
    }
  }

  void _syncSubscription() {
    unawaited(_screenshotSub?.cancel());
    _screenshotSub = null;
    if (!widget.enabled) return;
    _screenshotSub = widget.screenshotSignal.onScreenshot.listen(
      (_) => unawaited(_handleScreenshotEvent()),
      onError: (Object _) {},
    );
  }

  Future<void> _handleScreenshotEvent() async {
    if (!mounted || !widget.enabled || _sheetOpen || _capturing) {
      return;
    }
    _capturing = true;
    try {
      final pngBytes = await _capturePng();
      if (!mounted || !widget.enabled || _sheetOpen) return;
      if (pngBytes == null || pngBytes.isEmpty) return;

      _pillTimer?.cancel();
      setState(() {
        if (_pendingScreenshots.length < maxFeedbackScreenshots) {
          _pendingScreenshots.add(pngBytes);
        }
      });
      _pillTimer = Timer(widget.pillDuration, _dismissPill);
    } finally {
      _capturing = false;
    }
  }

  void _dismissPill() {
    _pillTimer?.cancel();
    _pillTimer = null;
    if (_pendingScreenshots.isNotEmpty && mounted) {
      setState(_pendingScreenshots.clear);
    } else {
      _pendingScreenshots.clear();
    }
  }

  Future<Uint8List?> _capturePng() async {
    if (widget.captureOverride != null) {
      return widget.captureOverride!();
    }
    final boundaryContext = _boundaryKey.currentContext;
    if (boundaryContext == null) return null;
    final renderObject = boundaryContext.findRenderObject();
    if (renderObject is! RenderRepaintBoundary) return null;
    if (!renderObject.hasSize || renderObject.size.isEmpty) return null;

    if (renderObject.debugNeedsPaint) {
      await WidgetsBinding.instance.endOfFrame;
      if (!mounted) return null;
    }

    const maxBytes = 2 * 1024 * 1024;
    final devicePixelRatio = MediaQuery.maybeDevicePixelRatioOf(context) ?? 1.0;
    final initialRatio = math.min(math.max(devicePixelRatio, 1.0), 2.0);
    try {
      Future<Uint8List?> renderAt(double ratio) async {
        final image = await renderObject.toImage(pixelRatio: ratio);
        try {
          final byteData = await image.toByteData(
            format: ui.ImageByteFormat.png,
          );
          return byteData?.buffer.asUint8List();
        } finally {
          image.dispose();
        }
      }

      final bytes = await renderAt(initialRatio);
      if (bytes != null && bytes.length > maxBytes && initialRatio > 1.0) {
        return await renderAt(1.0);
      }
      return bytes;
    } catch (_) {
      return null;
    }
  }

  /// Opens the feedback sheet, optionally capturing a fresh screenshot of the
  /// current screen (used by Settings' "Send feedback" entry).
  Future<void> openFeedbackSheet({
    List<Uint8List>? initialScreenshots,
    bool captureCurrentScreen = false,
  }) async {
    if (!mounted || _sheetOpen) return;
    _dismissPill();
    _sheetOpen = true;
    try {
      final List<Uint8List> screenshots;
      if (initialScreenshots != null) {
        screenshots = List<Uint8List>.from(initialScreenshots);
      } else if (captureCurrentScreen) {
        final captured = await _capturePng();
        screenshots = captured != null && captured.isNotEmpty
            ? <Uint8List>[captured]
            : const <Uint8List>[];
      } else {
        screenshots = const <Uint8List>[];
      }
      final deviceInfo = await widget.screenshotSignal.getDeviceInfo();
      if (!mounted) return;
      final sheetContext = widget.navigatorKey?.currentContext ?? context;
      if (!sheetContext.mounted) return;
      final diagnostics = widget.diagnosticsBuilder?.call();
      final submitted = await showFeedbackSheet(
        context: sheetContext,
        palette: widget.palette,
        feedbackService: widget.feedbackService,
        deviceInfo: deviceInfo,
        diagnostics: diagnostics,
        initialScreenshots: screenshots,
        pickScreenshotsOverride: widget.pickScreenshotsOverride,
      );
      if (submitted == true && mounted) {
        final messengerContext = widget.navigatorKey?.currentContext ?? context;
        if (messengerContext.mounted) {
          ScaffoldMessenger.maybeOf(messengerContext)
            ?..hideCurrentSnackBar()
            ..showSnackBar(
              const SnackBar(
                content: Text('Feedback sent. Thank you!'),
                duration: Duration(seconds: 3),
              ),
            );
        }
      }
    } finally {
      _sheetOpen = false;
    }
  }

  @override
  Widget build(BuildContext context) {
    final showPill =
        widget.enabled && _pendingScreenshots.isNotEmpty && !_sheetOpen;
    return Stack(
      children: [
        RepaintBoundary(key: _boundaryKey, child: widget.child),
        if (showPill)
          Positioned(
            left: 16,
            right: 16,
            bottom: 16,
            child: SafeArea(
              top: false,
              child: Center(
                child: _ScreenshotFeedbackPill(
                  palette: widget.palette,
                  screenshotCount: _pendingScreenshots.length,
                  onShare: () {
                    final bytes = List<Uint8List>.from(_pendingScreenshots);
                    unawaited(openFeedbackSheet(initialScreenshots: bytes));
                  },
                  onDismiss: _dismissPill,
                ),
              ),
            ),
          ),
      ],
    );
  }
}

class _ScreenshotFeedbackPill extends StatelessWidget {
  const _ScreenshotFeedbackPill({
    required this.palette,
    required this.screenshotCount,
    required this.onShare,
    required this.onDismiss,
  });

  final AppPalette palette;
  final int screenshotCount;
  final VoidCallback onShare;
  final VoidCallback onDismiss;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final b = theme.brightness;
    final panel = palette.panelElevatedFor(b);
    final border = palette.borderFor(b);
    final fg = palette.foregroundFor(b);
    final muted = palette.mutedForegroundFor(b);
    final accent = palette.accentFor(b);
    final onAccent = palette.onAccentFor(b);
    final label = screenshotCount <= 1
        ? 'Send feedback?'
        : 'Send $screenshotCount screenshots?';

    return Material(
      key: const ValueKey('feedback-screenshot-pill'),
      color: panel,
      elevation: 0,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(999),
        side: BorderSide(color: border),
      ),
      child: Padding(
        padding: const EdgeInsets.fromLTRB(18, 10, 12, 10),
        child: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.feedback_outlined, size: 22, color: accent),
            const SizedBox(width: 10),
            Flexible(
              child: Text(
                label,
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                style: theme.textTheme.bodyMedium?.copyWith(
                  color: fg,
                  fontWeight: FontWeight.w600,
                ),
              ),
            ),
            const SizedBox(width: 16),
            FilledButton(
              key: const ValueKey('feedback-pill-share'),
              onPressed: onShare,
              style: FilledButton.styleFrom(
                backgroundColor: accent,
                foregroundColor: onAccent,
                textStyle: theme.textTheme.labelLarge?.copyWith(
                  fontWeight: FontWeight.w600,
                ),
                padding: const EdgeInsets.symmetric(horizontal: 18),
                minimumSize: const Size(0, 44),
                shape: const StadiumBorder(),
              ),
              child: const Text('Share'),
            ),
            const SizedBox(width: 8),
            Semantics(
              label: 'Dismiss',
              button: true,
              child: IconButton(
                key: const ValueKey('feedback-pill-dismiss'),
                onPressed: onDismiss,
                padding: const EdgeInsets.all(8),
                constraints: const BoxConstraints(minWidth: 40, minHeight: 40),
                icon: Icon(Icons.close_rounded, size: 20, color: muted),
              ),
            ),
          ],
        ),
      ),
    );
  }
}
