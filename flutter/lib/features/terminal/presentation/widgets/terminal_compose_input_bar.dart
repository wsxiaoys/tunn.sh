import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// Callback fired when the OS keyboard/clipboard inserts an image directly into
/// [TerminalComposeInputBar] via [ContentInsertionConfiguration].
typedef TerminalComposeImageInsertedCallback =
    void Function(Uint8List bytes, String mimeType, String? uri);

class TerminalComposeInputBar extends StatefulWidget {
  const TerminalComposeInputBar({
    required this.palette,
    required this.brightness,
    required this.controller,
    required this.onSend,
    required this.onInsert,
    required this.modifiersArmed,
    required this.onModifierChord,
    this.onImageInserted,
    this.queuedCommentCount = 0,
    this.onOpenComments,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;

  /// Owned by the parent terminal page so the unsent draft survives Input line
  /// toggles and external path insertions can update the field directly.
  final TextEditingController controller;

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

  /// Number of queued inline comments for the active terminal tab. When > 0
  /// and [onOpenComments] is provided, the Send button shows a badge and opens
  /// the inline comments review tray instead of sending the raw line directly.
  final int queuedCommentCount;

  /// Called when the user taps Send or submits with queued inline comments.
  final VoidCallback? onOpenComments;

  @override
  State<TerminalComposeInputBar> createState() =>
      _TerminalComposeInputBarState();
}

class _TerminalComposeInputBarState extends State<TerminalComposeInputBar> {
  final _focusNode = FocusNode();

  @override
  void dispose() {
    _focusNode.dispose();
    super.dispose();
  }

  bool get _hasQueuedComments =>
      widget.queuedCommentCount > 0 && widget.onOpenComments != null;

  void _send() {
    if (_hasQueuedComments) {
      widget.onOpenComments!();
      return;
    }
    final text = widget.controller.text.replaceAll(RegExp(r'[\r\n]'), '');
    widget.controller.clear();
    if (text.isEmpty) {
      return;
    }
    widget.onSend(text);
    _focusNode.requestFocus();
  }

  void _insert() {
    final text = widget.controller.text.replaceAll(RegExp(r'[\r\n]'), '');
    widget.controller.clear();
    if (text.isEmpty) {
      return;
    }
    widget.onInsert(text);
    _focusNode.requestFocus();
  }

  @override
  Widget build(BuildContext context) {
    return Material(
      color: widget.palette.panelFor(widget.brightness),
      child: Padding(
        padding: const EdgeInsets.fromLTRB(2, 6, 4, 6),
        child: Row(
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
                          if (content.hasData &&
                              data != null &&
                              data.isNotEmpty) {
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
                    final char = _singleInsertedChar(
                      oldValue.text,
                      newValue.text,
                    );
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
                  // Gboard's action key is inconsistent: sometimes 'Send' (fires
                  // onSubmitted), sometimes 'Enter' (inserts a newline into the
                  // field). Catch the newline-insert path here so submitting is
                  // deterministic regardless of which the IME chooses.
                  TextInputFormatter.withFunction((oldValue, newValue) {
                    if (newValue.text.contains('\n') ||
                        newValue.text.contains('\r')) {
                      WidgetsBinding.instance.addPostFrameCallback(
                        (_) => _send(),
                      );
                      final clean = newValue.text.replaceAll(
                        RegExp(r'[\r\n]'),
                        '',
                      );
                      return TextEditingValue(
                        text: clean,
                        selection: TextSelection.collapsed(
                          offset: clean.length,
                        ),
                      );
                    }
                    return newValue;
                  }),
                ],
                decoration: const InputDecoration(
                  isDense: true,
                  hintText: 'Type a line, Enter to send …',
                  border: OutlineInputBorder(),
                  contentPadding: EdgeInsets.symmetric(
                    horizontal: 10,
                    vertical: 8,
                  ),
                ),
              ),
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
        ),
      ),
    );
  }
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
