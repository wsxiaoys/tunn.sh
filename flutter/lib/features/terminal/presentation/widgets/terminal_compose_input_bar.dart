import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// Character count above which a single paste into [TerminalComposeInputBar]
/// is intercepted and uploaded as a `.txt` file instead of flooding the field.
const int composeLargePasteCharThreshold = 500;

/// Line count (inclusive) at which a single paste into [TerminalComposeInputBar]
/// is intercepted and uploaded as a `.txt` file instead of flooding the field.
const int composeLargePasteLineThreshold = 10;

/// Returns whether [text] exceeds the inline compose paste thresholds
/// ([composeLargePasteCharThreshold] characters or
/// [composeLargePasteLineThreshold] lines, counting `\r\n`, `\n`, and `\r`
/// line breaks).
bool isLargeComposePaste(String text) {
  if (text.length > composeLargePasteCharThreshold) {
    return true;
  }
  var lines = 1;
  for (var i = 0; i < text.length; i++) {
    final unit = text.codeUnitAt(i);
    if (unit == 0x0D) {
      lines += 1;
      if (i + 1 < text.length && text.codeUnitAt(i + 1) == 0x0A) {
        i += 1;
      }
    } else if (unit == 0x0A) {
      lines += 1;
    }
    if (lines >= composeLargePasteLineThreshold) {
      return true;
    }
  }
  return false;
}

/// Callback fired when the OS keyboard/clipboard inserts an image directly into
/// [TerminalComposeInputBar] via [ContentInsertionConfiguration].
typedef TerminalComposeImageInsertedCallback =
    void Function(Uint8List bytes, String mimeType, String? uri);

enum _ComposeUploadAction { photo, file }

class TerminalComposeInputBar extends StatefulWidget {
  const TerminalComposeInputBar({
    required this.palette,
    required this.brightness,
    required this.controller,
    required this.onSend,
    required this.onInsert,
    required this.modifiersArmed,
    required this.onModifierChord,
    this.focusNode,
    this.onImageInserted,
    this.onLargeTextPasted,
    this.queuedCommentCount = 0,
    this.onOpenComments,
    this.onUpload,
    this.onUploadFile,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;

  /// Owned by the parent terminal page so the unsent draft survives Input line
  /// toggles and external path insertions can update the field directly.
  final TextEditingController controller;

  /// Optional external focus node owned by the parent. When omitted, the bar
  /// creates and disposes its own internal [FocusNode].
  final FocusNode? focusNode;

  /// Submits [text] as a line: the caller appends Enter.
  final ValueChanged<String> onSend;

  /// Sends [text] verbatim with no trailing Enter so it can be completed first
  /// (Web mobile's "Insert without Enter").
  final ValueChanged<String> onInsert;

  /// Whether a sticky Ctrl/Alt is latched in the key bar. When true, the next
  /// typed character is a chord for the shell, not text (Web mobile parity).
  final bool Function() modifiersArmed;

  /// Sends one typed character as a Ctrl/Alt chord and consumes the latch.
  final ValueChanged<String> onModifierChord;

  /// Called when an image is pasted/inserted directly via the keyboard or
  /// clipboard (invisible; adds no extra buttons to the compose bar).
  final TerminalComposeImageInsertedCallback? onImageInserted;

  /// Called when a single edit inserts large text (matching
  /// [isLargeComposePaste]) so the caller can upload it as a `.txt` file and
  /// insert the remote path instead of flooding the compose field.
  final ValueChanged<String>? onLargeTextPasted;

  /// Number of queued inline comments for the active terminal tab. When > 0
  /// and [onOpenComments] is provided, the Send button shows a badge and opens
  /// the inline comments review tray instead of sending the raw line directly.
  final int queuedCommentCount;

  /// Called when the user taps Send or submits with queued inline comments.
  final VoidCallback? onOpenComments;

  /// Uploads a photo or the recent app screenshot (iPad/wide Input line
  /// attachment entry). Null hides the upload menu entry.
  final VoidCallback? onUpload;

  /// Opens the local file picker for uploading arbitrary files. Null hides the
  /// upload menu entry.
  final VoidCallback? onUploadFile;

  @override
  State<TerminalComposeInputBar> createState() =>
      _TerminalComposeInputBarState();
}

class _TerminalComposeInputBarState extends State<TerminalComposeInputBar> {
  FocusNode? _ownedFocusNode;

  FocusNode get _focusNode =>
      widget.focusNode ?? (_ownedFocusNode ??= FocusNode());

  @override
  void dispose() {
    _ownedFocusNode?.dispose();
    super.dispose();
  }

  bool get _hasQueuedComments =>
      widget.queuedCommentCount > 0 && widget.onOpenComments != null;

  void _send() {
    if (_hasQueuedComments) {
      widget.onOpenComments!();
      return;
    }
    final raw = widget.controller.text;
    widget.controller.clear();
    if (raw.replaceAll(RegExp(r'[\r\n]'), '').isEmpty) {
      return;
    }
    final text = raw.replaceFirst(RegExp(r'[\r\n]+$'), '');
    widget.onSend(text);
    _focusNode.requestFocus();
  }

  void _insert() {
    final raw = widget.controller.text;
    widget.controller.clear();
    if (raw.replaceAll(RegExp(r'[\r\n]'), '').isEmpty) {
      return;
    }
    final text = raw.replaceFirst(RegExp(r'[\r\n]+$'), '');
    widget.onInsert(text);
    _focusNode.requestFocus();
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    final showWideUpload =
        widget.onUpload != null || widget.onUploadFile != null;
    final content = Row(
      children: [
        Expanded(
          child: TextField(
            controller: widget.controller,
            focusNode: _focusNode,
            // Left unfocused so the terminal opens with the soft keyboard
            // hidden and fully visible; the user taps the field to type.
            autocorrect: true,
            keyboardType: TextInputType.multiline,
            textInputAction: TextInputAction.send,
            minLines: 1,
            maxLines: 4,
            onSubmitted: (_) => _send(),
            contentInsertionConfiguration: widget.onImageInserted == null
                ? null
                : ContentInsertionConfiguration(
                    allowedMimeTypes: const <String>[
                      'image/png',
                      'image/jpeg',
                      'image/webp',
                      'image/gif',
                      'image/heic',
                    ],
                    onContentInserted: (KeyboardInsertedContent content) {
                      final data = content.data;
                      if (content.hasData && data != null && data.isNotEmpty) {
                        widget.onImageInserted!(
                          data,
                          content.mimeType,
                          content.uri,
                        );
                      }
                    },
                  ),
            inputFormatters: [
              // Armed Ctrl/Alt: the next typed character is a shell chord,
              // not text (Web mobile's input-line onBeforeInput). Send it and
              // keep the field unchanged instead of inserting the character.
              TextInputFormatter.withFunction((oldValue, newValue) {
                if (newValue.composing.isValid &&
                    !newValue.composing.isCollapsed) {
                  return newValue;
                }
                if (!widget.modifiersArmed()) {
                  return newValue;
                }
                final char = _singleInsertedChar(oldValue.text, newValue.text);
                if (char == null) {
                  return newValue;
                }
                // Defer the send: mutating the terminal (and clearing the
                // latch) from inside an input formatter is unsafe.
                WidgetsBinding.instance.addPostFrameCallback(
                  (_) => widget.onModifierChord(char),
                );
                return oldValue;
              }),
              // Large text paste: intercept before it floods the compose
              // field (or triggers newline submission) and hand the pasted
              // substring to the caller for `.txt` upload.
              TextInputFormatter.withFunction((oldValue, newValue) {
                if (newValue.composing.isValid &&
                    !newValue.composing.isCollapsed) {
                  return newValue;
                }
                if (widget.onLargeTextPasted == null) {
                  return newValue;
                }
                final inserted = _insertedText(oldValue, newValue);
                if (inserted.isNotEmpty && isLargeComposePaste(inserted)) {
                  WidgetsBinding.instance.addPostFrameCallback((_) {
                    if (!mounted) {
                      return;
                    }
                    widget.onLargeTextPasted?.call(inserted);
                  });
                  return oldValue;
                }
                return newValue;
              }),
              // Gboard's action key is inconsistent: sometimes 'Send' (fires
              // onSubmitted), sometimes 'Enter' (inserts a newline into the
              // field). Catch only a single newline insertion here so
              // submitting is deterministic while small multi-line pastes
              // remain editable in the compose field without auto-sending.
              TextInputFormatter.withFunction((oldValue, newValue) {
                if (newValue.composing.isValid &&
                    !newValue.composing.isCollapsed) {
                  return newValue;
                }
                final inserted = _insertedText(oldValue, newValue);
                if (inserted == '\n' ||
                    inserted == '\r' ||
                    inserted == '\r\n') {
                  WidgetsBinding.instance.addPostFrameCallback((_) {
                    if (!mounted) {
                      return;
                    }
                    _send();
                  });
                  return oldValue;
                }
                return newValue;
              }),
            ],
            decoration: const InputDecoration(
              isDense: true,
              hintText: 'Type a line, Enter to send …',
              border: OutlineInputBorder(),
              contentPadding: EdgeInsets.symmetric(horizontal: 10, vertical: 8),
            ),
          ),
        ),
        if (showWideUpload)
          PopupMenuButton<_ComposeUploadAction>(
            key: const ValueKey('terminal_compose_upload_button'),
            tooltip: 'Upload',
            padding: EdgeInsets.zero,
            icon: const Icon(Icons.add_photo_alternate_outlined),
            onSelected: (action) {
              switch (action) {
                case _ComposeUploadAction.photo:
                  widget.onUpload?.call();
                case _ComposeUploadAction.file:
                  widget.onUploadFile?.call();
              }
            },
            itemBuilder: (context) => [
              if (widget.onUpload != null)
                const PopupMenuItem<_ComposeUploadAction>(
                  key: ValueKey('terminal_compose_upload_photo'),
                  value: _ComposeUploadAction.photo,
                  child: Row(
                    children: [
                      Icon(Icons.add_photo_alternate_outlined, size: 20),
                      SizedBox(width: 10),
                      Flexible(child: Text('Photo / Screenshot')),
                    ],
                  ),
                ),
              if (widget.onUploadFile != null)
                const PopupMenuItem<_ComposeUploadAction>(
                  key: ValueKey('terminal_compose_upload_file'),
                  value: _ComposeUploadAction.file,
                  child: Row(
                    children: [
                      Icon(Icons.attach_file_rounded, size: 20),
                      SizedBox(width: 10),
                      Flexible(child: Text('Choose File')),
                    ],
                  ),
                ),
            ],
          ),
        ValueListenableBuilder<TextEditingValue>(
          valueListenable: widget.controller,
          builder: (context, value, _) {
            final isEmpty = value.text
                .replaceAll(RegExp(r'[\r\n]'), '')
                .isEmpty;
            final hasComments = _hasQueuedComments;
            final accent = widget.palette.accentFor(widget.brightness);
            final onAccent = widget.palette.onAccentFor(widget.brightness);
            final Widget sendIcon = hasComments
                ? Badge.count(
                    count: widget.queuedCommentCount,
                    backgroundColor: accent,
                    textColor: onAccent,
                    child: const Icon(Icons.send_rounded),
                  )
                : const Icon(Icons.send_rounded);
            return Row(
              mainAxisSize: MainAxisSize.min,
              children: [
                IconButton(
                  icon: const Icon(Icons.subdirectory_arrow_right_rounded),
                  tooltip: 'Insert without Enter',
                  onPressed: value.text.trim().isEmpty ? null : _insert,
                ),
                IconButton(
                  icon: sendIcon,
                  tooltip: 'Send',
                  onPressed: (isEmpty && !hasComments) ? null : _send,
                ),
              ],
            );
          },
        ),
      ],
    );
    if (!showWideUpload) {
      // Preserve the original phone/compact Input line chrome; the wider
      // bordered treatment exists to host the iPad/wide upload entry.
      return Material(
        color: widget.palette.panelFor(widget.brightness),
        child: Padding(
          padding: const EdgeInsets.fromLTRB(2, 6, 4, 6),
          child: content,
        ),
      );
    }
    return DecoratedBox(
      decoration: BoxDecoration(
        color: colorScheme.surfaceContainerLow,
        border: Border(
          top: BorderSide(color: theme.dividerColor.withValues(alpha: 0.45)),
        ),
      ),
      child: Material(
        type: MaterialType.transparency,
        child: Padding(
          padding: const EdgeInsets.fromLTRB(12, 8, 8, 8),
          child: content,
        ),
      ),
    );
  }
}

/// Extracts the substring inserted when transforming [oldValue] into [newValue].
/// When [oldValue.selection] is valid and its surrounding text is preserved in
/// [newValue.text], uses the exact replaced/inserted slice so leading or
/// trailing characters shared with adjacent or replaced text are never trimmed
/// or rotated. Otherwise falls back to non-overlapping common prefix and suffix
/// lengths.
String _insertedText(TextEditingValue oldValue, TextEditingValue newValue) {
  final oldText = oldValue.text;
  final newText = newValue.text;
  final selection = oldValue.selection;
  if (selection.isValid) {
    final start = selection.start.clamp(0, oldText.length);
    final end = selection.end.clamp(0, oldText.length);
    final before = oldText.substring(0, start);
    final after = oldText.substring(end);
    if (newText.length >= before.length + after.length &&
        newText.startsWith(before) &&
        newText.endsWith(after)) {
      return newText.substring(before.length, newText.length - after.length);
    }
  }
  var prefix = 0;
  final minLen = oldText.length < newText.length
      ? oldText.length
      : newText.length;
  while (prefix < minLen &&
      oldText.codeUnitAt(prefix) == newText.codeUnitAt(prefix)) {
    prefix += 1;
  }
  var suffix = 0;
  final maxSuffix = minLen - prefix;
  while (suffix < maxSuffix &&
      oldText.codeUnitAt(oldText.length - 1 - suffix) ==
          newText.codeUnitAt(newText.length - 1 - suffix)) {
    suffix += 1;
  }
  return newText.substring(prefix, newText.length - suffix);
}

/// The single character an edit inserted, or null when the edit is not a
/// one-character insertion (a deletion, a paste, a replacement, or no change).
/// Used to turn an armed Ctrl/Alt into a chord instead of inserting the char.
String? _singleInsertedChar(String oldText, String newText) {
  if (newText.length != oldText.length + 1) {
    return null;
  }
  var i = 0;
  while (i < oldText.length && oldText.codeUnitAt(i) == newText.codeUnitAt(i)) {
    i += 1;
  }
  // Everything before i matches; the remainder after the inserted char must too.
  if (newText.substring(i + 1) != oldText.substring(i)) {
    return null;
  }
  return newText[i];
}
