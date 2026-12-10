import 'dart:async';
import 'dart:io';
import 'dart:math' as math;
import 'dart:typed_data' show BytesBuilder;
import 'dart:ui' as ui;

import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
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
  List<Uint8List> initialScreenshots = const <Uint8List>[],
  Future<List<Uint8List>> Function()? pickScreenshotsOverride,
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
        initialScreenshots: initialScreenshots,
        pickScreenshotsOverride: pickScreenshotsOverride,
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
    this.initialScreenshots = const <Uint8List>[],
    this.pickScreenshotsOverride,
    super.key,
  });

  final AppPalette palette;
  final FeedbackService feedbackService;
  final DeviceFeedbackInfo deviceInfo;
  final String? diagnostics;
  final List<Uint8List> initialScreenshots;
  final Future<List<Uint8List>> Function()? pickScreenshotsOverride;

  @override
  State<FeedbackSheet> createState() => _FeedbackSheetState();
}

class _FeedbackSheetState extends State<FeedbackSheet> {
  final TextEditingController _messageController = TextEditingController();
  final TextEditingController _contactController = TextEditingController();

  late final List<Uint8List> _screenshots;
  bool _includeDiagnostics = true;
  bool _showDiagnosticsPreview = false;
  bool _pickingImages = false;
  bool _submitting = false;
  String? _errorMessage;

  @override
  void initState() {
    super.initState();
    _screenshots = widget.initialScreenshots
        .where((bytes) => bytes.isNotEmpty)
        .take(maxFeedbackScreenshots)
        .toList();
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
      !_submitting &&
      (_messageController.text.trim().isNotEmpty || _screenshots.isNotEmpty);

  Future<void> _openRedactionEditor(int index) async {
    if (index < 0 || index >= _screenshots.length) return;
    final bytes = _screenshots[index];
    final redacted = await Navigator.of(context).push<Uint8List>(
      MaterialPageRoute<Uint8List>(
        fullscreenDialog: true,
        builder: (_) => ScreenshotRedactionPage(
          pngBytes: bytes,
          palette: widget.palette,
        ),
      ),
    );
    if (!mounted || redacted == null || index >= _screenshots.length) return;
    setState(() {
      _screenshots[index] = redacted;
    });
  }

  Future<void> _pickMoreScreenshots() async {
    if (_submitting ||
        _pickingImages ||
        _screenshots.length >= maxFeedbackScreenshots) {
      return;
    }
    setState(() {
      _pickingImages = true;
      _errorMessage = null;
    });
    try {
      final List<Uint8List> pickedBytes;
      if (widget.pickScreenshotsOverride != null) {
        pickedBytes = await widget.pickScreenshotsOverride!();
      } else {
        pickedBytes = await _pickDeviceImages();
      }
      if (!mounted || pickedBytes.isEmpty) return;

      var skippedTooLarge = false;
      var skippedUnreadable = false;
      final remainingSlots = maxFeedbackScreenshots - _screenshots.length;
      final toAdd = <Uint8List>[];

      for (final bytes in pickedBytes) {
        if (toAdd.length >= remainingSlots) break;
        if (bytes.isEmpty) {
          skippedUnreadable = true;
          continue;
        }
        if (bytes.length > maxFeedbackScreenshotBytes) {
          skippedTooLarge = true;
          continue;
        }
        toAdd.add(bytes);
      }

      setState(() {
        _screenshots.addAll(toAdd);
        if (skippedTooLarge) {
          _errorMessage = 'Skipped image larger than 2 MiB.';
        } else if (skippedUnreadable && toAdd.isEmpty) {
          _errorMessage = 'Could not read selected image.';
        }
      });
    } catch (_) {
      if (!mounted) return;
      setState(() {
        _errorMessage = 'Could not read selected image.';
      });
    } finally {
      if (mounted) {
        setState(() => _pickingImages = false);
      }
    }
  }

  Future<List<Uint8List>> _pickDeviceImages() async {
    final List<PlatformFile> picked = await FilePicker.pickFiles(
      type: FileType.image,
    );
    if (picked.isEmpty) return const <Uint8List>[];
    final results = <Uint8List>[];
    for (final file in picked) {
      try {
        final path = file.path;
        if (path != null) {
          results.add(await File(path).readAsBytes());
        } else {
          final builder = BytesBuilder(copy: false);
          await for (final chunk in file.readAsByteStream()) {
            builder.add(chunk);
          }
          results.add(builder.takeBytes());
        }
      } catch (_) {
        results.add(Uint8List(0));
      }
    }
    return results;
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
      screenshots: List<Uint8List>.unmodifiable(_screenshots),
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
            physics: const AlwaysScrollableScrollPhysics(),
            keyboardDismissBehavior: ScrollViewKeyboardDismissBehavior.onDrag,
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
                    Expanded(
                      child: Text(
                        'Send feedback',
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: theme.textTheme.titleLarge?.copyWith(
                          color: fg,
                          fontWeight: FontWeight.w600,
                        ),
                      ),
                    ),
                    IconButton(
                      key: const ValueKey('feedback-dismiss-keyboard-button'),
                      tooltip: 'Hide keyboard',
                      onPressed: () => FocusScope.of(context).unfocus(),
                      icon: Icon(Icons.keyboard_hide_rounded, color: muted),
                    ),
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
                _ScreenshotStrip(
                  screenshots: _screenshots,
                  panelElevated: panelElevated,
                  border: border,
                  fg: fg,
                  muted: muted,
                  accent: accent,
                  disabled: _submitting || _pickingImages,
                  onTapRedact: _openRedactionEditor,
                  onRemove: (index) => setState(() {
                    _screenshots.removeAt(index);
                  }),
                  onAdd: _pickMoreScreenshots,
                ),
                const SizedBox(height: 6),
                Text(
                  'Tap a screenshot to redact · Take multiple screenshots or tap + to add (up to $maxFeedbackScreenshots)',
                  style: theme.textTheme.labelSmall?.copyWith(
                    color: muted,
                    height: 1.3,
                  ),
                ),
                const SizedBox(height: 14),
                TextField(
                  key: const ValueKey('feedback-message-field'),
                  controller: _messageController,
                  enabled: !_submitting,
                  maxLines: 4,
                  minLines: 3,
                  maxLength: 4000,
                  textInputAction: TextInputAction.newline,
                  onTapOutside: (PointerDownEvent event) =>
                      FocusScope.of(context).unfocus(),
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
                  onTapOutside: (PointerDownEvent event) =>
                      FocusScope.of(context).unfocus(),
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
                      Padding(
                        padding: const EdgeInsets.symmetric(
                          horizontal: 10,
                          vertical: 4,
                        ),
                        child: Row(
                          children: [
                            Checkbox(
                              key: const ValueKey('feedback-diagnostics-switch'),
                              value: _includeDiagnostics,
                              onChanged: _submitting
                                  ? null
                                  : (value) => setState(() {
                                      _includeDiagnostics = value ?? false;
                                      if (!_includeDiagnostics) {
                                        _showDiagnosticsPreview = false;
                                      }
                                    }),
                              visualDensity: VisualDensity.compact,
                              materialTapTargetSize:
                                  MaterialTapTargetSize.shrinkWrap,
                            ),
                            const SizedBox(width: 4),
                            Expanded(
                              child: GestureDetector(
                                behavior: HitTestBehavior.opaque,
                                onTap: _submitting
                                    ? null
                                    : () => setState(() {
                                        _includeDiagnostics =
                                            !_includeDiagnostics;
                                        if (!_includeDiagnostics) {
                                          _showDiagnosticsPreview = false;
                                        }
                                      }),
                                child: Padding(
                                  padding: const EdgeInsets.symmetric(
                                    vertical: 8,
                                  ),
                                  child: Text(
                                    'Include diagnostics',
                                    maxLines: 1,
                                    overflow: TextOverflow.ellipsis,
                                    style: theme.textTheme.bodyMedium?.copyWith(
                                      color: fg,
                                      fontWeight: FontWeight.w500,
                                    ),
                                  ),
                                ),
                              ),
                            ),
                            if (_includeDiagnostics)
                              TextButton(
                                key: const ValueKey(
                                  'feedback-diagnostics-expand',
                                ),
                                onPressed: () => setState(
                                  () => _showDiagnosticsPreview =
                                      !_showDiagnosticsPreview,
                                ),
                                style: TextButton.styleFrom(
                                  foregroundColor: accent,
                                  visualDensity: VisualDensity.compact,
                                  minimumSize: Size.zero,
                                  tapTargetSize:
                                      MaterialTapTargetSize.shrinkWrap,
                                  padding: const EdgeInsets.symmetric(
                                    horizontal: 8,
                                    vertical: 6,
                                  ),
                                ),
                                child: Row(
                                  mainAxisSize: MainAxisSize.min,
                                  children: [
                                    Text(
                                      _showDiagnosticsPreview
                                          ? 'Hide'
                                          : 'Preview',
                                      style: theme.textTheme.labelMedium
                                          ?.copyWith(color: accent),
                                    ),
                                    const SizedBox(width: 2),
                                    Icon(
                                      _showDiagnosticsPreview
                                          ? Icons.expand_less_rounded
                                          : Icons.expand_more_rounded,
                                      size: 16,
                                      color: accent,
                                    ),
                                  ],
                                ),
                              ),
                          ],
                        ),
                      ),
                      if (_includeDiagnostics && _showDiagnosticsPreview) ...[
                        Divider(height: 1, color: border),
                        Padding(
                          padding: const EdgeInsets.all(10),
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
                                fontFamily: kMonospaceFontFamily,
                                fontFamilyFallback: kMonospaceFontFallback,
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

class _ScreenshotStrip extends StatelessWidget {
  const _ScreenshotStrip({
    required this.screenshots,
    required this.panelElevated,
    required this.border,
    required this.fg,
    required this.muted,
    required this.accent,
    required this.disabled,
    required this.onTapRedact,
    required this.onRemove,
    required this.onAdd,
  });

  final List<Uint8List> screenshots;
  final Color panelElevated;
  final Color border;
  final Color fg;
  final Color muted;
  final Color accent;
  final bool disabled;
  final ValueChanged<int> onTapRedact;
  final ValueChanged<int> onRemove;
  final VoidCallback onAdd;

  static const double _stripHeight = 168;
  static const double _tileWidth = 112;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final canAddMore = screenshots.length < maxFeedbackScreenshots;
    final itemCount = screenshots.length + (canAddMore ? 1 : 0);

    return SizedBox(
      key: const ValueKey('feedback-screenshot-strip'),
      height: _stripHeight,
      child: ListView.separated(
        scrollDirection: Axis.horizontal,
        itemCount: itemCount,
        separatorBuilder: (_, _) => const SizedBox(width: 10),
        itemBuilder: (context, index) {
          if (index < screenshots.length) {
            return _ScreenshotTile(
              key: ValueKey('feedback-screenshot-tile-$index'),
              index: index,
              bytes: screenshots[index],
              width: _tileWidth,
              height: _stripHeight,
              border: border,
              muted: muted,
              disabled: disabled,
              onTap: () => onTapRedact(index),
              onRemove: () => onRemove(index),
            );
          }
          return _AddScreenshotTile(
            width: 96,
            height: _stripHeight,
            panelElevated: panelElevated,
            border: border,
            fg: fg,
            muted: muted,
            accent: accent,
            disabled: disabled,
            countLabel: '${screenshots.length}/$maxFeedbackScreenshots',
            theme: theme,
            onTap: onAdd,
          );
        },
      ),
    );
  }
}

class _ScreenshotTile extends StatelessWidget {
  const _ScreenshotTile({
    required this.index,
    required this.bytes,
    required this.width,
    required this.height,
    required this.border,
    required this.muted,
    required this.disabled,
    required this.onTap,
    required this.onRemove,
    super.key,
  });

  final int index;
  final Uint8List bytes;
  final double width;
  final double height;
  final Color border;
  final Color muted;
  final bool disabled;
  final VoidCallback onTap;
  final VoidCallback onRemove;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Container(
      width: width,
      height: height,
      decoration: BoxDecoration(
        borderRadius: BorderRadius.circular(12),
        border: Border.all(color: border),
      ),
      child: ClipRRect(
        borderRadius: BorderRadius.circular(11),
        child: Stack(
          fit: StackFit.expand,
          children: [
            GestureDetector(
              onTap: disabled ? null : onTap,
              child: Image.memory(
                bytes,
                fit: BoxFit.cover,
                gaplessPlayback: true,
                errorBuilder: (_, _, _) => Container(
                  color: border,
                  alignment: Alignment.center,
                  child: Icon(Icons.image_outlined, color: muted),
                ),
              ),
            ),
            Positioned(
              left: 6,
              right: 6,
              bottom: 6,
              child: IgnorePointer(
                child: Center(
                  child: Container(
                    padding: const EdgeInsets.symmetric(
                      horizontal: 7,
                      vertical: 3,
                    ),
                    decoration: BoxDecoration(
                      color: Colors.black.withValues(alpha: 0.72),
                      borderRadius: BorderRadius.circular(999),
                    ),
                    child: FittedBox(
                      fit: BoxFit.scaleDown,
                      child: Row(
                        mainAxisSize: MainAxisSize.min,
                        children: [
                          const Icon(
                            Icons.brush_rounded,
                            size: 12,
                            color: Colors.white,
                          ),
                          const SizedBox(width: 4),
                          Text(
                            'Redact',
                            maxLines: 1,
                            style: theme.textTheme.labelSmall?.copyWith(
                              color: Colors.white,
                              fontWeight: FontWeight.w500,
                            ),
                          ),
                        ],
                      ),
                    ),
                  ),
                ),
              ),
            ),
            Positioned(
              top: 6,
              right: 6,
              child: Semantics(
                label: 'Remove screenshot',
                button: true,
                child: Material(
                  color: Colors.black.withValues(alpha: 0.68),
                  shape: const CircleBorder(),
                  clipBehavior: Clip.antiAlias,
                  child: InkWell(
                    key: ValueKey('feedback-remove-screenshot-$index'),
                    onTap: disabled ? null : onRemove,
                    child: const Padding(
                      padding: EdgeInsets.all(4),
                      child: Icon(
                        Icons.close_rounded,
                        size: 14,
                        color: Colors.white,
                      ),
                    ),
                  ),
                ),
              ),
            ),
          ],
        ),
      ),
    );
  }
}

class _AddScreenshotTile extends StatelessWidget {
  const _AddScreenshotTile({
    required this.width,
    required this.height,
    required this.panelElevated,
    required this.border,
    required this.fg,
    required this.muted,
    required this.accent,
    required this.disabled,
    required this.countLabel,
    required this.theme,
    required this.onTap,
  });

  final double width;
  final double height;
  final Color panelElevated;
  final Color border;
  final Color fg;
  final Color muted;
  final Color accent;
  final bool disabled;
  final String countLabel;
  final ThemeData theme;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    return Material(
      key: const ValueKey('feedback-add-screenshot'),
      color: panelElevated,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(12),
        side: BorderSide(color: border),
      ),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: disabled ? null : onTap,
        child: SizedBox(
          width: width,
          height: height,
          child: Column(
            mainAxisAlignment: MainAxisAlignment.center,
            children: [
              Icon(Icons.add_photo_alternate_outlined, size: 24, color: accent),
              const SizedBox(height: 6),
              Text(
                'Add',
                style: theme.textTheme.labelMedium?.copyWith(
                  color: fg,
                  fontWeight: FontWeight.w500,
                ),
              ),
              const SizedBox(height: 2),
              Text(
                countLabel,
                style: theme.textTheme.labelSmall?.copyWith(color: muted),
              ),
            ],
          ),
        ),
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
