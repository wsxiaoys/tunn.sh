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
    this.debugLogAttachmentBuilder,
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

  /// Optional callback returning the latest debug log attachment when debug
  /// logging is enabled. May refresh from disk asynchronously before returning.
  final FutureOr<DebugLogAttachment?> Function()? debugLogAttachmentBuilder;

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

  /// Opens the feedback sheet with any [initialScreenshots], or empty when
  /// opened from an explicit menu entry.
  Future<void> openFeedbackSheet({List<Uint8List>? initialScreenshots}) async {
    if (!mounted || _sheetOpen) return;
    _dismissPill();
    _sheetOpen = true;
    try {
      final screenshots = initialScreenshots != null
          ? List<Uint8List>.from(initialScreenshots)
          : const <Uint8List>[];
      final deviceInfo = await widget.screenshotSignal.getDeviceInfo();
      if (!mounted) return;
      final debugLogAttachment = await widget.debugLogAttachmentBuilder?.call();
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
        debugLogAttachment: debugLogAttachment,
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

  static const double _maxWidth = 440;

  final AppPalette palette;
  final int screenshotCount;
  final VoidCallback onShare;
  final VoidCallback onDismiss;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final b = theme.brightness;
    final isDark = b == Brightness.dark;
    final panel = palette.panelElevatedFor(b);
    final border = palette.borderFor(b);
    final fg = palette.foregroundFor(b);
    final muted = palette.mutedForegroundFor(b);
    final accent = palette.accentFor(b);
    final onAccent = palette.onAccentFor(b);

    final cardBorder = Color.alphaBlend(
      accent.withValues(alpha: isDark ? 0.22 : 0.18),
      border,
    );
    final wellFill = Color.alphaBlend(
      accent.withValues(alpha: isDark ? 0.15 : 0.11),
      panel,
    );
    final dismissFill = Color.alphaBlend(
      fg.withValues(alpha: isDark ? 0.06 : 0.05),
      panel,
    );

    final label = screenshotCount <= 1
        ? 'Send feedback?'
        : 'Send $screenshotCount screenshots?';
    final subtitle = screenshotCount <= 1
        ? 'Screenshot captured'
        : 'Edit or add a note';

    return ConstrainedBox(
      constraints: const BoxConstraints(maxWidth: _maxWidth),
      child: DecoratedBox(
        decoration: BoxDecoration(
          borderRadius: BorderRadius.circular(16),
          boxShadow: [
            BoxShadow(
              color: palette.canvas.withValues(alpha: isDark ? 0.55 : 0.14),
              blurRadius: isDark ? 24 : 20,
              spreadRadius: -4,
              offset: const Offset(0, 8),
            ),
          ],
        ),
        child: Material(
          key: const ValueKey('feedback-screenshot-pill'),
          color: panel,
          surfaceTintColor: panel.withValues(alpha: 0),
          elevation: 0,
          shape: RoundedRectangleBorder(
            borderRadius: BorderRadius.circular(16),
            side: BorderSide(color: cardBorder),
          ),
          clipBehavior: Clip.antiAlias,
          child: Padding(
            padding: const EdgeInsets.all(16),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                Row(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Container(
                      width: 44,
                      height: 44,
                      alignment: Alignment.center,
                      decoration: BoxDecoration(
                        color: wellFill,
                        borderRadius: BorderRadius.circular(12),
                      ),
                      child: Icon(
                        Icons.rate_review_rounded,
                        size: 22,
                        color: accent,
                      ),
                    ),
                    const SizedBox(width: 12),
                    Expanded(
                      child: Padding(
                        padding: const EdgeInsets.only(top: 2),
                        child: Column(
                          mainAxisSize: MainAxisSize.min,
                          crossAxisAlignment: CrossAxisAlignment.start,
                          children: [
                            Text(
                              label,
                              maxLines: 2,
                              overflow: TextOverflow.ellipsis,
                              style: theme.textTheme.titleMedium?.copyWith(
                                color: fg,
                                fontWeight: FontWeight.w600,
                                height: 1.25,
                              ),
                            ),
                            const SizedBox(height: 2),
                            Text(
                              subtitle,
                              maxLines: 2,
                              overflow: TextOverflow.ellipsis,
                              style: theme.textTheme.bodySmall?.copyWith(
                                color: muted,
                                height: 1.3,
                              ),
                            ),
                          ],
                        ),
                      ),
                    ),
                    const SizedBox(width: 12),
                    Semantics(
                      label: 'Dismiss',
                      button: true,
                      child: IconButton(
                        key: const ValueKey('feedback-pill-dismiss'),
                        onPressed: onDismiss,
                        style: IconButton.styleFrom(
                          backgroundColor: dismissFill,
                          foregroundColor: muted,
                          fixedSize: const Size.square(44),
                          minimumSize: const Size.square(44),
                          padding: EdgeInsets.zero,
                          tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                          shape: RoundedRectangleBorder(
                            borderRadius: BorderRadius.circular(12),
                          ),
                        ),
                        icon: Icon(Icons.close_rounded, size: 20, color: muted),
                      ),
                    ),
                  ],
                ),
                const SizedBox(height: 14),
                FilledButton(
                  key: const ValueKey('feedback-pill-share'),
                  onPressed: onShare,
                  style: FilledButton.styleFrom(
                    backgroundColor: accent,
                    foregroundColor: onAccent,
                    elevation: 0,
                    minimumSize: const Size.fromHeight(48),
                    padding: const EdgeInsets.symmetric(
                      horizontal: 20,
                      vertical: 12,
                    ),
                    shape: RoundedRectangleBorder(
                      borderRadius: BorderRadius.circular(12),
                    ),
                    textStyle: theme.textTheme.titleSmall?.copyWith(
                      fontSize: 15,
                      fontWeight: FontWeight.w600,
                      letterSpacing: 0.1,
                    ),
                  ),
                  child: const Text('Share'),
                ),
              ],
            ),
          ),
        ),
      ),
    );
  }
}
