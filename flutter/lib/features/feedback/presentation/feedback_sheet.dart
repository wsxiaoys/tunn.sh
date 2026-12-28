import 'dart:io';
import 'dart:typed_data' show BytesBuilder;

import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/adaptive_modal_sheet.dart';
import 'package:tunn_app/core/presentation/image_markup/image_markup_page.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_redactor.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';

typedef PickedFeedbackImagesResult = ({
  List<Uint8List> images,
  bool skippedTooLarge,
  bool skippedUnreadable,
});

/// Reads picked [PlatformFile]s without buffering oversized images into RAM.
///
/// Checks `file.lengthSync() ?? await file.length()` (and `File(path).length()`
/// when reading from disk) before reading bytes, and aborts stream reads as
/// soon as accumulated bytes exceed [maxBytes].
@visibleForTesting
Future<PickedFeedbackImagesResult> readBoundedFeedbackImages(
  Iterable<PlatformFile> picked, {
  int maxBytes = maxFeedbackScreenshotBytes,
}) async {
  final images = <Uint8List>[];
  var skippedTooLarge = false;
  var skippedUnreadable = false;
  for (final file in picked) {
    try {
      final knownLength = file.lengthSync() ?? await file.length();
      if (knownLength != null && knownLength > maxBytes) {
        skippedTooLarge = true;
        continue;
      }
      final path = file.path;
      if (path != null) {
        final diskFile = File(path);
        final diskLength = await diskFile.length();
        if (diskLength > maxBytes) {
          skippedTooLarge = true;
          continue;
        }
        final bytes = await diskFile.readAsBytes();
        if (bytes.isEmpty) {
          skippedUnreadable = true;
          continue;
        }
        if (bytes.length > maxBytes) {
          skippedTooLarge = true;
          continue;
        }
        images.add(bytes);
      } else {
        final builder = BytesBuilder(copy: false);
        var tooLarge = false;
        await for (final chunk in file.readAsByteStream()) {
          if (builder.length + chunk.length > maxBytes) {
            tooLarge = true;
            break;
          }
          builder.add(chunk);
        }
        if (tooLarge) {
          skippedTooLarge = true;
          continue;
        }
        final bytes = builder.takeBytes();
        if (bytes.isEmpty) {
          skippedUnreadable = true;
          continue;
        }
        images.add(bytes);
      }
    } catch (_) {
      skippedUnreadable = true;
    }
  }
  return (
    images: images,
    skippedTooLarge: skippedTooLarge,
    skippedUnreadable: skippedUnreadable,
  );
}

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
  DebugLogAttachment? debugLogAttachment,
  List<Uint8List> initialScreenshots = const <Uint8List>[],
  Future<List<Uint8List>> Function()? pickScreenshotsOverride,
}) {
  final brightness = Theme.of(context).brightness;
  return showTunnAdaptiveSheet<bool>(
    context: context,
    maxWidth: 520,
    backgroundColor: palette.panelFor(brightness),
    builder: (sheetContext) => AnnotatedRegion<SystemUiOverlayStyle>(
      value: AppTheme.systemUiOverlayStyle(Theme.of(sheetContext).brightness),
      child: FeedbackSheet(
        palette: palette,
        feedbackService: feedbackService,
        deviceInfo: deviceInfo,
        diagnostics: diagnostics,
        debugLogAttachment: debugLogAttachment,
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
    this.debugLogAttachment,
    this.initialScreenshots = const <Uint8List>[],
    this.pickScreenshotsOverride,
    super.key,
  });

  final AppPalette palette;
  final FeedbackService feedbackService;
  final DeviceFeedbackInfo deviceInfo;
  final String? diagnostics;
  final DebugLogAttachment? debugLogAttachment;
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
  bool _includeDebugLog = true;
  bool _showDebugLogPreview = false;
  bool _pickingImages = false;
  bool _editingImage = false;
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

  Future<void> _openImageEditor(int index) async {
    if (_submitting ||
        _pickingImages ||
        _editingImage ||
        index < 0 ||
        index >= _screenshots.length) {
      return;
    }
    final bytes = _screenshots[index];
    setState(() => _editingImage = true);
    try {
      final result = await showTerminalImageMarkupPage(
        context: context,
        imageBytes: bytes,
        palette: widget.palette,
      );
      if (!mounted ||
          index >= _screenshots.length ||
          !identical(_screenshots[index], bytes)) {
        return;
      }
      final edited = result?.pngBytes;
      if (edited == null || edited.isEmpty) return;
      if (edited.length > maxFeedbackScreenshotBytes) {
        setState(() {
          _errorMessage = 'Edited image exceeds 2 MiB limit.';
        });
        return;
      }
      setState(() {
        _screenshots[index] = edited;
        _errorMessage = null;
      });
    } finally {
      if (mounted) {
        setState(() => _editingImage = false);
      }
    }
  }

  Future<void> _pickMoreScreenshots() async {
    if (_submitting ||
        _pickingImages ||
        _editingImage ||
        _screenshots.length >= maxFeedbackScreenshots) {
      return;
    }
    setState(() {
      _pickingImages = true;
      _errorMessage = null;
    });
    try {
      final List<Uint8List> pickedBytes;
      var skippedTooLarge = false;
      var skippedUnreadable = false;
      if (widget.pickScreenshotsOverride != null) {
        pickedBytes = await widget.pickScreenshotsOverride!();
      } else {
        final result = await _pickDeviceImages();
        pickedBytes = result.images;
        skippedTooLarge = result.skippedTooLarge;
        skippedUnreadable = result.skippedUnreadable;
      }
      if (!mounted) return;
      if (pickedBytes.isEmpty && !skippedTooLarge && !skippedUnreadable) {
        return;
      }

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

  Future<PickedFeedbackImagesResult> _pickDeviceImages() async {
    final List<PlatformFile> picked = await FilePicker.pickFiles(
      type: FileType.image,
    );
    if (picked.isEmpty) {
      return (
        images: const <Uint8List>[],
        skippedTooLarge: false,
        skippedUnreadable: false,
      );
    }
    return readBoundedFeedbackImages(picked);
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
      debugLog: _includeDebugLog ? widget.debugLogAttachment : null,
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
        key: const ValueKey('feedback-sheet-panel'),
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
                  disabled: _submitting || _pickingImages || _editingImage,
                  onTapEdit: _openImageEditor,
                  onRemove: (index) => setState(() {
                    _screenshots.removeAt(index);
                  }),
                  onAdd: _pickMoreScreenshots,
                ),
                const SizedBox(height: 6),
                Text(
                  'Tap a screenshot to edit · Take multiple screenshots or tap + to add (up to $maxFeedbackScreenshots)',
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
                if (widget.debugLogAttachment != null) ...[
                  const SizedBox(height: 8),
                  _DebugLogAttachmentCard(
                    attachment: widget.debugLogAttachment!,
                    checked: _includeDebugLog,
                    showPreview: _showDebugLogPreview,
                    submitting: _submitting,
                    palette: palette,
                    brightness: b,
                    onToggleChecked: () => setState(() {
                      _includeDebugLog = !_includeDebugLog;
                      if (!_includeDebugLog) {
                        _showDebugLogPreview = false;
                      }
                    }),
                    onSetChecked: (value) => setState(() {
                      _includeDebugLog = value;
                      if (!_includeDebugLog) {
                        _showDebugLogPreview = false;
                      }
                    }),
                    onTogglePreview: () => setState(
                      () => _showDebugLogPreview = !_showDebugLogPreview,
                    ),
                  ),
                ],
                const SizedBox(height: 8),
                Padding(
                  padding: const EdgeInsets.symmetric(horizontal: 4),
                  child: Text(
                    'Node names and IP addresses in diagnostics and debug logs '
                    'are anonymized before upload.',
                    key: const ValueKey('feedback-debug-log-redaction-note'),
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: muted,
                      fontSize: 11.5,
                      height: 1.35,
                    ),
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
    required this.onTapEdit,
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
  final ValueChanged<int> onTapEdit;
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
              onTap: () => onTapEdit(index),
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
            Semantics(
              label: 'Edit screenshot ${index + 1}',
              button: true,
              enabled: !disabled,
              child: GestureDetector(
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

class _DebugLogAttachmentCard extends StatelessWidget {
  const _DebugLogAttachmentCard({
    required this.attachment,
    required this.checked,
    required this.showPreview,
    required this.submitting,
    required this.palette,
    required this.brightness,
    required this.onToggleChecked,
    required this.onSetChecked,
    required this.onTogglePreview,
  });

  final DebugLogAttachment attachment;
  final bool checked;
  final bool showPreview;
  final bool submitting;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onToggleChecked;
  final ValueChanged<bool> onSetChecked;
  final VoidCallback onTogglePreview;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final panelElevated = palette.panelElevatedFor(brightness);
    final border = palette.borderFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final subtitle =
        '${attachment.fileName} · ${formatDebugLogSize(attachment.sizeBytes)}';

    return Material(
      key: const ValueKey('feedback-debug-log-card'),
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
            padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 4),
            child: Row(
              children: [
                Checkbox(
                  key: const ValueKey('feedback-debug-log-switch'),
                  value: checked,
                  onChanged: submitting
                      ? null
                      : (value) => onSetChecked(value ?? false),
                  visualDensity: VisualDensity.compact,
                  materialTapTargetSize: MaterialTapTargetSize.shrinkWrap,
                ),
                const SizedBox(width: 4),
                Expanded(
                  child: GestureDetector(
                    behavior: HitTestBehavior.opaque,
                    onTap: submitting ? null : onToggleChecked,
                    child: Padding(
                      padding: const EdgeInsets.symmetric(vertical: 6),
                      child: Column(
                        crossAxisAlignment: CrossAxisAlignment.start,
                        mainAxisSize: MainAxisSize.min,
                        children: [
                          Text(
                            'Attach recent debug log',
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: theme.textTheme.bodyMedium?.copyWith(
                              color: fg,
                              fontWeight: FontWeight.w500,
                            ),
                          ),
                          Text(
                            subtitle,
                            key: const ValueKey('feedback-debug-log-subtitle'),
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: theme.textTheme.bodySmall?.copyWith(
                              color: muted,
                              fontFamily: kMonospaceFontFamily,
                              fontFamilyFallback: kMonospaceFontFallback,
                              fontSize: 11.5,
                            ),
                          ),
                        ],
                      ),
                    ),
                  ),
                ),
                if (checked)
                  TextButton(
                    key: const ValueKey('feedback-debug-log-expand'),
                    onPressed: onTogglePreview,
                    style: TextButton.styleFrom(
                      foregroundColor: accent,
                      visualDensity: VisualDensity.compact,
                      minimumSize: Size.zero,
                      tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                      padding: const EdgeInsets.symmetric(
                        horizontal: 8,
                        vertical: 6,
                      ),
                    ),
                    child: Row(
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        Text(
                          showPreview ? 'Hide' : 'Preview',
                          style: theme.textTheme.labelMedium?.copyWith(
                            color: accent,
                          ),
                        ),
                        const SizedBox(width: 2),
                        Icon(
                          showPreview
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
          if (checked && showPreview) ...[
            Divider(height: 1, color: border),
            Padding(
              padding: const EdgeInsets.all(10),
              child: Container(
                key: const ValueKey('feedback-debug-log-preview'),
                constraints: const BoxConstraints(maxHeight: 160),
                padding: const EdgeInsets.all(10),
                decoration: BoxDecoration(
                  color: palette.canvasFor(brightness),
                  borderRadius: BorderRadius.circular(8),
                  border: Border.all(color: border),
                ),
                child: SingleChildScrollView(
                  child: SelectableText(
                    redactFeedbackText(attachment.tailPreview()),
                    style: theme.textTheme.bodySmall?.copyWith(
                      fontFamily: kMonospaceFontFamily,
                      fontFamilyFallback: kMonospaceFontFallback,
                      fontSize: 11,
                      height: 1.4,
                      color: fg,
                    ),
                  ),
                ),
              ),
            ),
          ],
        ],
      ),
    );
  }
}
