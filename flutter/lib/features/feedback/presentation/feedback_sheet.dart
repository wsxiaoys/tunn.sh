import 'dart:async';
import 'dart:math' as math;
import 'dart:ui' as ui;

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';

/// Opens the unified in-app feedback modal bottom sheet.
///
/// Returns `true` when feedback was successfully submitted, or `false`/`null`
/// when dismissed without submitting.
Future<bool?> showFeedbackSheet({
  required BuildContext context,
  required AppPalette palette,
  required FeedbackService feedbackService,
  required DeviceFeedbackInfo deviceInfo,
  String? diagnostics,
  Uint8List? initialScreenshotPngBytes,
}) {
  return showModalBottomSheet<bool>(
    context: context,
    isScrollControlled: true,
    useSafeArea: true,
    backgroundColor: Colors.transparent,
    builder: (sheetContext) => AnnotatedRegion<SystemUiOverlayStyle>(
      value: AppTheme.systemUiOverlayStyle(Theme.of(sheetContext).brightness),
      child: FeedbackSheet(
        palette: palette,
        feedbackService: feedbackService,
        deviceInfo: deviceInfo,
        diagnostics: diagnostics,
        initialScreenshotPngBytes: initialScreenshotPngBytes,
      ),
    ),
  );
}

class FeedbackSheet extends StatefulWidget {
  const FeedbackSheet({
    required this.palette,
    required this.feedbackService,
    required this.deviceInfo,
    this.diagnostics,
    this.initialScreenshotPngBytes,
    super.key,
  });

  final AppPalette palette;
  final FeedbackService feedbackService;
  final DeviceFeedbackInfo deviceInfo;
  final String? diagnostics;
  final Uint8List? initialScreenshotPngBytes;

  @override
  State<FeedbackSheet> createState() => _FeedbackSheetState();
}

class _FeedbackSheetState extends State<FeedbackSheet> {
  final TextEditingController _messageController = TextEditingController();
  final TextEditingController _contactController = TextEditingController();

  Uint8List? _screenshotBytes;
  bool _includeDiagnostics = true;
  bool _showDiagnosticsPreview = false;
  bool _submitting = false;
  String? _errorMessage;

  @override
  void initState() {
    super.initState();
    _screenshotBytes = widget.initialScreenshotPngBytes;
    _messageController.addListener(_onMessageChanged);
  }

  @override
  void dispose() {
    _messageController.removeListener(_onMessageChanged);
    _messageController.dispose();
    _contactController.dispose();
    super.dispose();
  }

  void _onMessageChanged() {
    if (_errorMessage != null) {
      setState(() => _errorMessage = null);
    } else {
      setState(() {});
    }
  }

  bool get _canSubmit =>
      !_submitting && _messageController.text.trim().isNotEmpty;

  Future<void> _openRedactionEditor() async {
    final bytes = _screenshotBytes;
    if (bytes == null) return;
    final redacted = await Navigator.of(context).push<Uint8List>(
      MaterialPageRoute<Uint8List>(
        fullscreenDialog: true,
        builder: (_) => ScreenshotRedactionPage(
          pngBytes: bytes,
          palette: widget.palette,
        ),
      ),
    );
    if (!mounted || redacted == null) return;
    setState(() {
      _screenshotBytes = redacted;
    });
  }

  Future<void> _submit() async {
    if (!_canSubmit) return;
    setState(() {
      _submitting = true;
      _errorMessage = null;
    });

    final contact = _contactController.text.trim();
    final submission = FeedbackSubmission(
      message: _messageController.text.trim(),
      contact: contact.isEmpty ? null : contact,
      deviceInfo: _includeDiagnostics ? widget.deviceInfo : null,
      diagnostics: _includeDiagnostics ? widget.diagnostics : null,
      screenshotPngBytes: _screenshotBytes,
    );

    try {
      await widget.feedbackService.submit(submission);
      if (!mounted) return;
      Navigator.of(context).pop(true);
    } on FeedbackException catch (error) {
      if (!mounted) return;
      setState(() {
        _submitting = false;
        _errorMessage = error.message;
      });
    } catch (_) {
      if (!mounted) return;
      setState(() {
        _submitting = false;
        _errorMessage = 'Could not send feedback. Please try again.';
      });
    }
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final b = theme.brightness;
    final palette = widget.palette;
    final panel = palette.panelFor(b);
    final panelElevated = palette.panelElevatedFor(b);
    final border = palette.borderFor(b);
    final fg = palette.foregroundFor(b);
    final muted = palette.mutedForegroundFor(b);
    final accent = palette.accentFor(b);
    final onAccent = palette.onAccentFor(b);
    final danger = palette.dangerFor(b);
    final bottomInset = MediaQuery.viewInsetsOf(context).bottom;

    return Padding(
      padding: EdgeInsets.only(bottom: bottomInset),
      child: Container(
        decoration: BoxDecoration(
          color: panel,
          borderRadius: const BorderRadius.vertical(top: Radius.circular(20)),
          border: Border(top: BorderSide(color: border)),
        ),
        child: SafeArea(
          top: false,
          child: SingleChildScrollView(
            padding: const EdgeInsets.fromLTRB(20, 12, 20, 20),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                Center(
                  child: Container(
                    width: 36,
                    height: 4,
                    decoration: BoxDecoration(
                      color: border,
                      borderRadius: BorderRadius.circular(2),
                    ),
                  ),
                ),
                const SizedBox(height: 12),
                Row(
                  children: [
                    Text(
                      'Send feedback',
                      style: theme.textTheme.titleLarge?.copyWith(
                        color: fg,
                        fontWeight: FontWeight.w600,
                      ),
                    ),
                    const Spacer(),
                    IconButton(
                      key: const ValueKey('feedback-close-button'),
                      tooltip: 'Close',
                      onPressed: _submitting
                          ? null
                          : () => Navigator.of(context).pop(false),
                      icon: Icon(Icons.close_rounded, color: muted),
                    ),
                  ],
                ),
                Text(
                  'Triaged automatically by a coding agent and reviewed fast — '
                  'most bugs are fixed and shipped within a day.',
                  style: theme.textTheme.bodySmall?.copyWith(
                    color: muted,
                    height: 1.35,
                  ),
                ),
                const SizedBox(height: 14),
                if (_screenshotBytes != null) ...[
                  _ScreenshotPreviewCard(
                    bytes: _screenshotBytes!,
                    panelElevated: panelElevated,
                    border: border,
                    fg: fg,
                    muted: muted,
                    accent: accent,
                    disabled: _submitting,
                    onRedact: _openRedactionEditor,
                    onRemove: () => setState(() => _screenshotBytes = null),
                  ),
                  const SizedBox(height: 14),
                ],
                TextField(
                  key: const ValueKey('feedback-message-field'),
                  controller: _messageController,
                  enabled: !_submitting,
                  maxLines: 4,
                  minLines: 3,
                  maxLength: 4000,
                  textInputAction: TextInputAction.newline,
                  style: theme.textTheme.bodyMedium?.copyWith(color: fg),
                  decoration: InputDecoration(
                    labelText: 'Feedback',
                    hintText: 'What happened or what could be better?',
                    alignLabelWithHint: true,
                    filled: true,
                    fillColor: panelElevated,
                    border: OutlineInputBorder(
                      borderRadius: BorderRadius.circular(12),
                      borderSide: BorderSide(color: border),
                    ),
                    enabledBorder: OutlineInputBorder(
                      borderRadius: BorderRadius.circular(12),
                      borderSide: BorderSide(color: border),
                    ),
                    focusedBorder: OutlineInputBorder(
                      borderRadius: BorderRadius.circular(12),
                      borderSide: BorderSide(color: accent, width: 1.5),
                    ),
                  ),
                ),
                const SizedBox(height: 10),
                TextField(
                  key: const ValueKey('feedback-contact-field'),
                  controller: _contactController,
                  enabled: !_submitting,
                  maxLength: 200,
                  textInputAction: TextInputAction.done,
                  style: theme.textTheme.bodyMedium?.copyWith(color: fg),
                  decoration: InputDecoration(
                    labelText: 'Contact (optional)',
                    hintText: 'Email, GitHub, or Discord handle',
                    counterText: '',
                    filled: true,
                    fillColor: panelElevated,
                    border: OutlineInputBorder(
                      borderRadius: BorderRadius.circular(12),
                      borderSide: BorderSide(color: border),
                    ),
                    enabledBorder: OutlineInputBorder(
                      borderRadius: BorderRadius.circular(12),
                      borderSide: BorderSide(color: border),
                    ),
                    focusedBorder: OutlineInputBorder(
                      borderRadius: BorderRadius.circular(12),
                      borderSide: BorderSide(color: accent, width: 1.5),
                    ),
                  ),
                ),
                const SizedBox(height: 12),
                Material(
                  color: panelElevated,
                  shape: RoundedRectangleBorder(
                    borderRadius: BorderRadius.circular(12),
                    side: BorderSide(color: border),
                  ),
                  clipBehavior: Clip.antiAlias,
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.stretch,
                    children: [
                      SwitchListTile.adaptive(
                        key: const ValueKey('feedback-diagnostics-switch'),
                        value: _includeDiagnostics,
                        onChanged: _submitting
                            ? null
                            : (value) =>
                                  setState(() => _includeDiagnostics = value),
                        title: Text(
                          'Include diagnostics',
                          style: theme.textTheme.bodyMedium?.copyWith(
                            color: fg,
                            fontWeight: FontWeight.w500,
                          ),
                        ),
                        subtitle: Text(
                          'App version, OS, device, and connection summary. '
                          'Never includes terminal output, room IDs, IPs, or keys.',
                          style: theme.textTheme.bodySmall?.copyWith(
                            color: muted,
                          ),
                        ),
                        contentPadding: const EdgeInsets.symmetric(
                          horizontal: 14,
                          vertical: 4,
                        ),
                      ),
                      if (_includeDiagnostics) ...[
                        Divider(height: 1, color: border),
                        InkWell(
                          key: const ValueKey('feedback-diagnostics-expand'),
                          onTap: () => setState(
                            () => _showDiagnosticsPreview =
                                !_showDiagnosticsPreview,
                          ),
                          child: Padding(
                            padding: const EdgeInsets.symmetric(
                              horizontal: 14,
                              vertical: 10,
                            ),
                            child: Row(
                              children: [
                                Text(
                                  _showDiagnosticsPreview
                                      ? 'Hide diagnostics preview'
                                      : 'Preview diagnostics',
                                  style: theme.textTheme.labelMedium?.copyWith(
                                    color: accent,
                                  ),
                                ),
                                const Spacer(),
                                Icon(
                                  _showDiagnosticsPreview
                                      ? Icons.expand_less_rounded
                                      : Icons.expand_more_rounded,
                                  size: 18,
                                  color: muted,
                                ),
                              ],
                            ),
                          ),
                        ),
                        if (_showDiagnosticsPreview)
                          Padding(
                            padding: const EdgeInsets.fromLTRB(14, 0, 14, 12),
                            child: Container(
                              key: const ValueKey(
                                'feedback-diagnostics-preview',
                              ),
                              padding: const EdgeInsets.all(10),
                              decoration: BoxDecoration(
                                color: palette.canvasFor(b),
                                borderRadius: BorderRadius.circular(8),
                                border: Border.all(color: border),
                              ),
                              child: SelectableText(
                                widget.deviceInfo.formatDiagnosticsPreview(
                                  diagnostics: widget.diagnostics,
                                ),
                                style: theme.textTheme.bodySmall?.copyWith(
                                  fontFamily: 'monospace',
                                  color: fg,
                                ),
                              ),
                            ),
                          ),
                      ],
                    ],
                  ),
                ),
                if (_errorMessage != null) ...[
                  const SizedBox(height: 12),
                  Container(
                    key: const ValueKey('feedback-error-text'),
                    padding: const EdgeInsets.all(10),
                    decoration: BoxDecoration(
                      color: danger.withValues(alpha: 0.12),
                      borderRadius: BorderRadius.circular(10),
                      border: Border.all(color: danger.withValues(alpha: 0.4)),
                    ),
                    child: Text(
                      _errorMessage!,
                      style: theme.textTheme.bodySmall?.copyWith(color: danger),
                    ),
                  ),
                ],
                const SizedBox(height: 16),
                FilledButton(
                  key: const ValueKey('feedback-submit-button'),
                  onPressed: _canSubmit ? _submit : null,
                  style: FilledButton.styleFrom(
                    backgroundColor: accent,
                    foregroundColor: onAccent,
                    minimumSize: const Size.fromHeight(48),
                    shape: RoundedRectangleBorder(
                      borderRadius: BorderRadius.circular(12),
                    ),
                  ),
                  child: _submitting
                      ? SizedBox(
                          width: 20,
                          height: 20,
                          child: CircularProgressIndicator(
                            strokeWidth: 2,
                            color: onAccent,
                          ),
                        )
                      : const Text('Send feedback'),
                ),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

class _ScreenshotPreviewCard extends StatelessWidget {
  const _ScreenshotPreviewCard({
    required this.bytes,
    required this.panelElevated,
    required this.border,
    required this.fg,
    required this.muted,
    required this.accent,
    required this.disabled,
    required this.onRedact,
    required this.onRemove,
  });

  final Uint8List bytes;
  final Color panelElevated;
  final Color border;
  final Color fg;
  final Color muted;
  final Color accent;
  final bool disabled;
  final VoidCallback onRedact;
  final VoidCallback onRemove;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Container(
      key: const ValueKey('feedback-screenshot-card'),
      padding: const EdgeInsets.all(10),
      decoration: BoxDecoration(
        color: panelElevated,
        borderRadius: BorderRadius.circular(12),
        border: Border.all(color: border),
      ),
      child: Row(
        children: [
          Container(
            decoration: BoxDecoration(
              borderRadius: BorderRadius.circular(8),
              border: Border.all(color: border),
            ),
            child: ClipRRect(
              borderRadius: BorderRadius.circular(7),
              child: Image.memory(
                bytes,
                width: 64,
                height: 92,
                fit: BoxFit.cover,
                gaplessPlayback: true,
                errorBuilder: (_, _, _) => Container(
                  width: 64,
                  height: 92,
                  color: border,
                  alignment: Alignment.center,
                  child: Icon(Icons.image_outlined, color: muted),
                ),
              ),
            ),
          ),
          const SizedBox(width: 12),
          Expanded(
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Text(
                  'Screenshot attached',
                  style: theme.textTheme.bodyMedium?.copyWith(
                    color: fg,
                    fontWeight: FontWeight.w500,
                  ),
                ),
                const SizedBox(height: 4),
                Text(
                  'Draw over sensitive terminal text before sending.',
                  style: theme.textTheme.bodySmall?.copyWith(color: muted),
                ),
                const SizedBox(height: 8),
                Wrap(
                  spacing: 8,
                  runSpacing: 4,
                  children: [
                    OutlinedButton.icon(
                      key: const ValueKey('feedback-redact-button'),
                      onPressed: disabled ? null : onRedact,
                      icon: const Icon(Icons.brush_rounded, size: 16),
                      label: const Text('Redact'),
                      style: OutlinedButton.styleFrom(
                        foregroundColor: accent,
                        side: BorderSide(color: border),
                        visualDensity: VisualDensity.compact,
                      ),
                    ),
                    TextButton.icon(
                      key: const ValueKey('feedback-remove-screenshot'),
                      onPressed: disabled ? null : onRemove,
                      icon: const Icon(Icons.delete_outline_rounded, size: 16),
                      label: const Text('Remove'),
                      style: TextButton.styleFrom(
                        foregroundColor: muted,
                        visualDensity: VisualDensity.compact,
                      ),
                    ),
                  ],
                ),
              ],
            ),
          ),
        ],
      ),
    );
  }
}

/// Full-screen lightweight redaction editor that lets the user draw opaque
/// black strokes over sensitive screenshot regions and rasterizes them onto
/// the PNG via [ui.PictureRecorder].
class ScreenshotRedactionPage extends StatefulWidget {
  const ScreenshotRedactionPage({
    required this.pngBytes,
    required this.palette,
    super.key,
  });

  final Uint8List pngBytes;
  final AppPalette palette;

  @override
  State<ScreenshotRedactionPage> createState() =>
      _ScreenshotRedactionPageState();
}

class _ScreenshotRedactionPageState extends State<ScreenshotRedactionPage> {
  ui.Image? _image;
  final List<List<Offset>> _strokes = <List<Offset>>[];
  List<Offset>? _activeStroke;
  bool _saving = false;

  @override
  void initState() {
    super.initState();
    unawaited(_decodeImage());
  }

  @override
  void dispose() {
    _image?.dispose();
    super.dispose();
  }

  Future<void> _decodeImage() async {
    try {
      final codec = await ui.instantiateImageCodec(widget.pngBytes);
      final frame = await codec.getNextFrame();
      codec.dispose();
      if (!mounted) {
        frame.image.dispose();
        return;
      }
      setState(() {
        _image = frame.image;
      });
    } catch (_) {
      if (mounted) {
        Navigator.of(context).pop();
      }
    }
  }

  Rect _fittedImageRect(Size canvasSize, ui.Image image) {
    final imageSize = Size(image.width.toDouble(), image.height.toDouble());
    final fitted = applyBoxFit(BoxFit.contain, imageSize, canvasSize);
    return Alignment.center.inscribe(fitted.destination, Offset.zero & canvasSize);
  }

  Offset? _toImagePoint(Offset localPos, Size canvasSize, ui.Image image) {
    final rect = _fittedImageRect(canvasSize, image);
    if (rect.width <= 0 || rect.height <= 0) return null;
    final dx = ((localPos.dx - rect.left) / rect.width).clamp(0.0, 1.0);
    final dy = ((localPos.dy - rect.top) / rect.height).clamp(0.0, 1.0);
    return Offset(dx * image.width, dy * image.height);
  }

  double _imageStrokeWidth(ui.Image image) =>
      math.max(image.width, image.height) * 0.035;

  void _clearStrokes() {
    setState(_strokes.clear);
  }

  Future<void> _saveAndClose() async {
    final image = _image;
    if (image == null || _saving) return;
    if (_strokes.isEmpty) {
      Navigator.of(context).pop(widget.pngBytes);
      return;
    }

    setState(() => _saving = true);
    try {
      final recorder = ui.PictureRecorder();
      final canvas = Canvas(
        recorder,
        Rect.fromLTWH(0, 0, image.width.toDouble(), image.height.toDouble()),
      );
      canvas.drawImage(image, Offset.zero, Paint());

      final strokeWidth = _imageStrokeWidth(image);
      _paintImageStrokes(canvas, _strokes, strokeWidth);

      final picture = recorder.endRecording();
      final rendered = await picture.toImage(image.width, image.height);
      picture.dispose();
      final byteData = await rendered.toByteData(
        format: ui.ImageByteFormat.png,
      );
      rendered.dispose();

      if (!mounted) return;
      Navigator.of(
        context,
      ).pop(byteData?.buffer.asUint8List() ?? widget.pngBytes);
    } finally {
      if (mounted) {
        setState(() => _saving = false);
      }
    }
  }

  @override
  Widget build(BuildContext context) {
    final b = Theme.of(context).brightness;
    final palette = widget.palette;
    final canvasBg = palette.canvasFor(b);
    final fg = palette.foregroundFor(b);
    final accent = palette.accentFor(b);

    return Scaffold(
      backgroundColor: canvasBg,
      appBar: AppBar(
        backgroundColor: palette.panelFor(b),
        foregroundColor: fg,
        title: const Text('Redact screenshot'),
        actions: [
          IconButton(
            key: const ValueKey('redaction-undo'),
            tooltip: 'Undo',
            onPressed: _strokes.isEmpty || _saving
                ? null
                : () => setState(_strokes.removeLast),
            icon: const Icon(Icons.undo_rounded),
          ),
          IconButton(
            key: const ValueKey('redaction-clear'),
            tooltip: 'Clear',
            onPressed: _strokes.isEmpty || _saving ? null : _clearStrokes,
            icon: const Icon(Icons.delete_sweep_rounded),
          ),
          TextButton(
            key: const ValueKey('redaction-done'),
            onPressed: _image == null || _saving ? null : _saveAndClose,
            child: Text(
              'Done',
              style: TextStyle(color: accent, fontWeight: FontWeight.w600),
            ),
          ),
        ],
      ),
      body: SafeArea(
        child: _image == null
            ? const Center(child: CircularProgressIndicator())
            : Padding(
                padding: const EdgeInsets.all(16),
                child: LayoutBuilder(
                  builder: (context, constraints) {
                    final canvasSize = constraints.biggest;
                    final image = _image!;
                    return GestureDetector(
                      key: const ValueKey('redaction-canvas'),
                      onPanStart: (details) {
                        final point = _toImagePoint(
                          details.localPosition,
                          canvasSize,
                          image,
                        );
                        if (point == null) return;
                        setState(() {
                          final stroke = <Offset>[point];
                          _activeStroke = stroke;
                          _strokes.add(stroke);
                        });
                      },
                      onPanUpdate: (details) {
                        final stroke = _activeStroke;
                        if (stroke == null) return;
                        final point = _toImagePoint(
                          details.localPosition,
                          canvasSize,
                          image,
                        );
                        if (point == null) return;
                        setState(() {
                          stroke.add(point);
                        });
                      },
                      onPanEnd: (_) {
                        _activeStroke = null;
                      },
                      child: CustomPaint(
                        size: canvasSize,
                        painter: _RedactionPainter(
                          image: image,
                          strokes: _strokes,
                          imageStrokeWidth: _imageStrokeWidth(image),
                        ),
                      ),
                    );
                  },
                ),
              ),
      ),
    );
  }
}

void _paintImageStrokes(
  Canvas canvas,
  List<List<Offset>> strokes,
  double strokeWidth,
) {
  final strokePaint = Paint()
    ..color = Colors.black
    ..style = PaintingStyle.stroke
    ..strokeWidth = strokeWidth
    ..strokeCap = StrokeCap.round
    ..strokeJoin = StrokeJoin.round;

  final dotPaint = Paint()
    ..color = Colors.black
    ..style = PaintingStyle.fill;

  for (final stroke in strokes) {
    if (stroke.isEmpty) continue;
    if (stroke.length == 1) {
      canvas.drawCircle(stroke.first, strokeWidth / 2, dotPaint);
      continue;
    }
    final path = Path()..moveTo(stroke.first.dx, stroke.first.dy);
    for (var i = 1; i < stroke.length; i++) {
      path.lineTo(stroke[i].dx, stroke[i].dy);
    }
    canvas.drawPath(path, strokePaint);
  }
}

class _RedactionPainter extends CustomPainter {
  const _RedactionPainter({
    required this.image,
    required this.strokes,
    required this.imageStrokeWidth,
  });

  final ui.Image image;
  final List<List<Offset>> strokes;
  final double imageStrokeWidth;

  @override
  void paint(Canvas canvas, Size size) {
    final imageSize = Size(image.width.toDouble(), image.height.toDouble());
    final fitted = applyBoxFit(BoxFit.contain, imageSize, size);
    final dst = Alignment.center.inscribe(fitted.destination, Offset.zero & size);
    final src = Offset.zero & imageSize;

    canvas.drawImageRect(image, src, dst, Paint());

    if (strokes.isEmpty) return;

    canvas.save();
    canvas.clipRect(dst);
    canvas.translate(dst.left, dst.top);
    canvas.scale(dst.width / image.width, dst.height / image.height);
    _paintImageStrokes(canvas, strokes, imageStrokeWidth);
    canvas.restore();
  }

  @override
  bool shouldRepaint(covariant _RedactionPainter oldDelegate) => true;
}
