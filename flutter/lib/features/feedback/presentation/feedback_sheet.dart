import 'dart:io';
import 'dart:typed_data' show BytesBuilder;

import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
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
  return showModalBottomSheet<bool>(
    context: context,
    isScrollControlled: true,
    useSafeArea: true,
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
  bool _includeDebugLog = true;
  bool _pickingImages = false;
  bool _editingImage = false;
  bool _hasMessageText = false;
  bool _submitting = false;
  String? _errorMessage;
  String? _diagnosticsPreviewCache;
  String? _debugLogPreviewCache;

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
  void didUpdateWidget(covariant FeedbackSheet oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.deviceInfo != widget.deviceInfo ||
        oldWidget.diagnostics != widget.diagnostics) {
      _diagnosticsPreviewCache = null;
    }
    if (oldWidget.debugLogAttachment != widget.debugLogAttachment) {
      _debugLogPreviewCache = null;
    }
  }

  @override
  void dispose() {
    _messageController.removeListener(_onMessageChanged);
    _messageController.dispose();
    _contactController.dispose();
    super.dispose();
  }

  void _onMessageChanged() {
    final hasText = _messageController.text.trim().isNotEmpty;
    if (_errorMessage != null || hasText != _hasMessageText) {
      setState(() {
        _hasMessageText = hasText;
        _errorMessage = null;
      });
    }
  }

  bool get _canSubmit =>
      !_submitting && (_hasMessageText || _screenshots.isNotEmpty);

  String get _diagnosticsPreview => _diagnosticsPreviewCache ??= widget
      .deviceInfo
      .formatDiagnosticsPreview(diagnostics: widget.diagnostics);

  String get _debugLogPreview {
    final attachment = widget.debugLogAttachment;
    if (attachment == null) return '';
    return _debugLogPreviewCache ??= redactFeedbackText(
      attachment.tailPreview(),
    );
  }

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

  InputDecoration _fieldDecoration(
    Brightness b, {
    required String labelText,
    required String hintText,
    bool? alignLabelWithHint,
    String? counterText,
  }) {
    final outline = OutlineInputBorder(
      borderRadius: BorderRadius.circular(12),
      borderSide: BorderSide(color: widget.palette.borderFor(b)),
    );
    return InputDecoration(
      labelText: labelText,
      hintText: hintText,
      alignLabelWithHint: alignLabelWithHint,
      counterText: counterText,
      filled: true,
      fillColor: widget.palette.panelElevatedFor(b),
      border: outline,
      enabledBorder: outline,
      focusedBorder: OutlineInputBorder(
        borderRadius: BorderRadius.circular(12),
        borderSide: BorderSide(color: widget.palette.accentFor(b), width: 1.5),
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final b = theme.brightness;
    final palette = widget.palette;
    final border = palette.borderFor(b);
    final fg = palette.foregroundFor(b);
    final muted = palette.mutedForegroundFor(b);
    final accent = palette.accentFor(b);
    final onAccent = palette.onAccentFor(b);
    final danger = palette.dangerFor(b);
    final cardTitleStyle = theme.textTheme.bodyMedium?.copyWith(
      color: fg,
      fontWeight: FontWeight.w500,
    );
    final monoSmall = theme.textTheme.bodySmall?.copyWith(
      fontFamily: kMonospaceFontFamily,
      fontFamilyFallback: kMonospaceFontFallback,
    );

    return Padding(
      padding: EdgeInsets.only(bottom: MediaQuery.viewInsetsOf(context).bottom),
      child: Container(
        key: const ValueKey('feedback-sheet-panel'),
        decoration: BoxDecoration(
          color: palette.panelFor(b),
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
                  palette: palette,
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
                  onTapOutside: (_) => FocusScope.of(context).unfocus(),
                  style: theme.textTheme.bodyMedium?.copyWith(color: fg),
                  decoration: _fieldDecoration(
                    b,
                    labelText: 'Feedback',
                    hintText: 'What happened or what could be better?',
                    alignLabelWithHint: true,
                  ),
                ),
                const SizedBox(height: 10),
                TextField(
                  key: const ValueKey('feedback-contact-field'),
                  controller: _contactController,
                  enabled: !_submitting,
                  maxLength: 200,
                  textInputAction: TextInputAction.done,
                  onTapOutside: (_) => FocusScope.of(context).unfocus(),
                  style: theme.textTheme.bodyMedium?.copyWith(color: fg),
                  decoration: _fieldDecoration(
                    b,
                    labelText: 'Contact (optional)',
                    hintText: 'Email, GitHub, or Discord handle',
                    counterText: '',
                  ),
                ),
                const SizedBox(height: 12),
                _ExpandableAttachmentCard(
                  checkboxKey: const ValueKey('feedback-diagnostics-switch'),
                  expandKey: const ValueKey('feedback-diagnostics-expand'),
                  previewKey: const ValueKey('feedback-diagnostics-preview'),
                  label: Text(
                    'Include diagnostics',
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: cardTitleStyle,
                  ),
                  labelPadding: const EdgeInsets.symmetric(vertical: 8),
                  checked: _includeDiagnostics,
                  disabled: _submitting,
                  palette: palette,
                  onChanged: (value) =>
                      setState(() => _includeDiagnostics = value),
                  previewBuilder: (_) => SelectableText(
                    _diagnosticsPreview,
                    style: monoSmall?.copyWith(color: fg),
                  ),
                ),
                if (widget.debugLogAttachment case final attachment?) ...[
                  const SizedBox(height: 8),
                  _ExpandableAttachmentCard(
                    cardKey: const ValueKey<String>('feedback-debug-log-card'),
                    checkboxKey: const ValueKey('feedback-debug-log-switch'),
                    expandKey: const ValueKey('feedback-debug-log-expand'),
                    previewKey: const ValueKey('feedback-debug-log-preview'),
                    label: Column(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        Text(
                          'Attach recent debug log',
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: cardTitleStyle,
                        ),
                        Text(
                          '${attachment.fileName} · ${formatDebugLogSize(attachment.sizeBytes)}',
                          key: const ValueKey('feedback-debug-log-subtitle'),
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: monoSmall?.copyWith(
                            color: muted,
                            fontSize: 11.5,
                          ),
                        ),
                      ],
                    ),
                    labelPadding: const EdgeInsets.symmetric(vertical: 6),
                    checked: _includeDebugLog,
                    disabled: _submitting,
                    palette: palette,
                    onChanged: (value) =>
                        setState(() => _includeDebugLog = value),
                    previewConstraints: const BoxConstraints(maxHeight: 160),
                    previewBuilder: (_) => SingleChildScrollView(
                      child: SelectableText(
                        _debugLogPreview,
                        style: monoSmall?.copyWith(
                          fontSize: 11,
                          height: 1.4,
                          color: fg,
                        ),
                      ),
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
    required this.palette,
    required this.disabled,
    required this.onTapEdit,
    required this.onRemove,
    required this.onAdd,
  });

  final List<Uint8List> screenshots;
  final AppPalette palette;
  final bool disabled;
  final ValueChanged<int> onTapEdit;
  final ValueChanged<int> onRemove;
  final VoidCallback onAdd;

  static const double _stripHeight = 168;
  static const double _tileWidth = 112;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final b = theme.brightness;
    final border = palette.borderFor(b);
    final muted = palette.mutedForegroundFor(b);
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
            return _buildScreenshotTile(index, border: border, muted: muted);
          }
          return _buildAddTile(
            theme: theme,
            panelElevated: palette.panelElevatedFor(b),
            border: border,
            fg: palette.foregroundFor(b),
            muted: muted,
            accent: palette.accentFor(b),
          );
        },
      ),
    );
  }

  Widget _buildScreenshotTile(
    int index, {
    required Color border,
    required Color muted,
  }) {
    return Container(
      key: ValueKey('feedback-screenshot-tile-$index'),
      width: _tileWidth,
      height: _stripHeight,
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
                onTap: disabled ? null : () => onTapEdit(index),
                child: Image.memory(
                  screenshots[index],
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
                    onTap: disabled ? null : () => onRemove(index),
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

  Widget _buildAddTile({
    required ThemeData theme,
    required Color panelElevated,
    required Color border,
    required Color fg,
    required Color muted,
    required Color accent,
  }) {
    return Material(
      key: const ValueKey('feedback-add-screenshot'),
      color: panelElevated,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(12),
        side: BorderSide(color: border),
      ),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: disabled ? null : onAdd,
        child: SizedBox(
          width: 96,
          height: _stripHeight,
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
                '${screenshots.length}/$maxFeedbackScreenshots',
                style: theme.textTheme.labelSmall?.copyWith(color: muted),
              ),
            ],
          ),
        ),
      ),
    );
  }
}

class _ExpandableAttachmentCard extends StatefulWidget {
  const _ExpandableAttachmentCard({
    this.cardKey,
    required this.checkboxKey,
    required this.expandKey,
    required this.previewKey,
    required this.label,
    required this.labelPadding,
    required this.checked,
    required this.disabled,
    required this.palette,
    required this.onChanged,
    this.previewConstraints,
    required this.previewBuilder,
  });

  final Key? cardKey;
  final Key checkboxKey;
  final Key expandKey;
  final Key previewKey;
  final Widget label;
  final EdgeInsetsGeometry labelPadding;
  final bool checked;
  final bool disabled;
  final AppPalette palette;
  final ValueChanged<bool> onChanged;
  final BoxConstraints? previewConstraints;
  final WidgetBuilder previewBuilder;

  @override
  State<_ExpandableAttachmentCard> createState() =>
      _ExpandableAttachmentCardState();
}

class _ExpandableAttachmentCardState extends State<_ExpandableAttachmentCard> {
  bool _showPreview = false;

  @override
  void didUpdateWidget(covariant _ExpandableAttachmentCard oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (!widget.checked && _showPreview) {
      _showPreview = false;
    }
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final b = theme.brightness;
    final border = widget.palette.borderFor(b);
    final accent = widget.palette.accentFor(b);

    return Material(
      key: widget.cardKey,
      color: widget.palette.panelElevatedFor(b),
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
                  key: widget.checkboxKey,
                  value: widget.checked,
                  onChanged: widget.disabled
                      ? null
                      : (value) => widget.onChanged(value ?? false),
                  visualDensity: VisualDensity.compact,
                  materialTapTargetSize: MaterialTapTargetSize.shrinkWrap,
                ),
                const SizedBox(width: 4),
                Expanded(
                  child: GestureDetector(
                    behavior: HitTestBehavior.opaque,
                    onTap: widget.disabled
                        ? null
                        : () => widget.onChanged(!widget.checked),
                    child: Padding(
                      padding: widget.labelPadding,
                      child: widget.label,
                    ),
                  ),
                ),
                if (widget.checked)
                  TextButton(
                    key: widget.expandKey,
                    onPressed: () =>
                        setState(() => _showPreview = !_showPreview),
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
                          _showPreview ? 'Hide' : 'Preview',
                          style: theme.textTheme.labelMedium?.copyWith(
                            color: accent,
                          ),
                        ),
                        const SizedBox(width: 2),
                        Icon(
                          _showPreview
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
          if (widget.checked && _showPreview) ...[
            Divider(height: 1, color: border),
            Padding(
              padding: const EdgeInsets.all(10),
              child: Container(
                key: widget.previewKey,
                constraints: widget.previewConstraints,
                padding: const EdgeInsets.all(10),
                decoration: BoxDecoration(
                  color: widget.palette.canvasFor(b),
                  borderRadius: BorderRadius.circular(8),
                  border: Border.all(color: border),
                ),
                child: widget.previewBuilder(context),
              ),
            ),
          ],
        ],
      ),
    );
  }
}
