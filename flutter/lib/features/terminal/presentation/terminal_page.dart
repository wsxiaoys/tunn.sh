import 'dart:async';

import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/sftp/domain/sftp_repository.dart';
import 'package:conduit/features/sftp/domain/upload_manifest.dart';
import 'package:conduit/features/sftp/presentation/sftp_browser_controller.dart'
    show SftpUploadFile;
import 'package:conduit/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/empty_terminal_state.dart';
import 'package:conduit/features/terminal/presentation/widgets/session_tabs.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_upload_sheet.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:wakelock_plus/wakelock_plus.dart';

/// Picks local files for upload; injectable so tests can avoid the native
/// file picker. Returns null when the user cancels.
typedef TerminalUploadFilePicker = Future<List<SftpUploadFile>?> Function();

class TerminalPage extends StatefulWidget {
  const TerminalPage({
    required this.workspace,
    required this.themeController,
    required this.sftpRepository,
    required this.uploadManifestRepository,
    this.uploadFilePicker,
    super.key,
  });

  final TerminalWorkspaceController workspace;
  final ThemeController themeController;
  final SftpRepository sftpRepository;
  final UploadManifestRepository uploadManifestRepository;
  final TerminalUploadFilePicker? uploadFilePicker;

  @override
  State<TerminalPage> createState() => _TerminalPageState();
}

class _TerminalPageState extends State<TerminalPage> {
  final _focusNode = FocusNode();
  TerminalSessionController? _focusedSession;
  bool _fullscreen = false;
  bool _tmuxScrollMode = false;
  // Input line mode (Web mobile's "Input line"): the soft keyboard stays hidden
  // while reading/scrolling, and a dedicated field composes lines. ON by default
  // so opening a terminal never pops the keyboard; the Compose key and the
  // header toggle switch to Direct keyboard mode.
  bool _inputLineMode = true;
  // Compose recall: recently SENT lines (deduped, oldest first, capped) so a
  // line sent into a mode that discarded it can be recalled; plus the current
  // UNSENT draft, preserved across close so closing compose can't lose it.
  static const int _composeHistoryLimit = 20;
  final List<String> _composeHistory = <String>[];
  String _composeDraft = '';

  @override
  void initState() {
    super.initState();
    unawaited(WakelockPlus.enable());
    widget.workspace.addListener(_handleWorkspaceChanged);
    WidgetsBinding.instance.addPostFrameCallback((_) {
      _focusedSession = widget.workspace.activeSession;
      _focusTerminalIfDirect();
    });
  }

  @override
  void dispose() {
    unawaited(WakelockPlus.disable());
    _setSystemUiFullscreen(false);
    widget.workspace.removeListener(_handleWorkspaceChanged);
    _focusNode.dispose();
    super.dispose();
  }

  void _handleWorkspaceChanged() {
    final active = widget.workspace.activeSession;
    if (active == null || active == _focusedSession) return;
    _focusedSession = active;
    if (_tmuxScrollMode) {
      setState(() => _tmuxScrollMode = false);
    }
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (mounted) _focusTerminalIfDirect();
    });
  }

  /// Focuses the terminal only in Direct keyboard mode; in Input line mode the
  /// soft keyboard stays hidden so the terminal is fully visible.
  void _focusTerminalIfDirect() {
    if (!_inputLineMode) {
      _focusNode.requestFocus();
    }
  }

  /// Hides the soft keyboard without touching the terminal's read-only focus.
  void _dismissKeyboard() {
    FocusManager.instance.primaryFocus?.unfocus();
  }

  void _toggleInputLineMode() {
    setState(() => _inputLineMode = !_inputLineMode);
    if (_inputLineMode) {
      // Back to Input line mode: hide the keyboard so the terminal is fully
      // visible until the user taps the input field.
      _dismissKeyboard();
    } else {
      // Direct keyboard mode: focus the terminal so typing goes straight to
      // the shell / TUI.
      _focusNode.requestFocus();
    }
  }

  void _toggleFullscreen() {
    setState(() => _fullscreen = !_fullscreen);
    _setSystemUiFullscreen(_fullscreen);
  }

  Future<List<SftpUploadFile>?> _pickUploadFiles() async {
    final custom = widget.uploadFilePicker;
    if (custom != null) {
      return custom();
    }
    // Web mobile opens an image picker for the terminal's attach flow
    // (`<input type="file" accept="image/*" multiple>`); match it so screenshots
    // and photos are one tap away. On iOS this is PHPicker (no photo
    // permission needed); arbitrary documents are still reachable from the
    // Files panel's own upload.
    final FilePickerResult? result = await FilePicker.pickFiles(
      type: FileType.image,
      allowMultiple: true,
      withReadStream: true,
    );
    if (result == null || result.files.isEmpty) {
      return null;
    }
    final files = <SftpUploadFile>[];
    for (final file in result.files) {
      final readStream = file.readStream;
      final path = file.path;
      if (readStream == null && path == null) {
        continue;
      }
      files.add(
        readStream == null
            ? SftpUploadFile.local(
                localPath: path!,
                name: file.name,
                size: file.size,
              )
            : SftpUploadFile(
                source: () => readStream,
                name: file.name,
                size: file.size,
              ),
      );
    }
    return files;
  }

  Future<void> _openUploadFlow(TerminalSessionController session) async {
    final List<SftpUploadFile>? files;
    try {
      files = await _pickUploadFiles();
    } catch (error) {
      if (mounted) {
        ScaffoldMessenger.of(context).showSnackBar(
          const SnackBar(content: Text('Could not read the selected files.')),
        );
      }
      return;
    }
    if (files == null || files.isEmpty || !mounted) {
      return;
    }
    final controller = TerminalUploadController(
      host: session.host,
      repository: widget.sftpRepository,
      manifest: widget.uploadManifestRepository,
    );
    controller.prepare(files);
    await showTerminalUploadSheet(
      context: context,
      controller: controller,
      // Insert without submitting so the user can add text around the paths.
      onInsert: session.sendText,
    );
    controller.dispose();
    _focusTerminalIfDirect();
  }

  Future<void> _openFilesPanel(TerminalSessionController session) async {
    await showTerminalFilesPanel(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
    );
    _focusTerminalIfDirect();
  }

  void _setSystemUiFullscreen(bool fullscreen) {
    SystemChrome.setEnabledSystemUIMode(
      fullscreen ? SystemUiMode.immersiveSticky : SystemUiMode.edgeToEdge,
    );
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: widget.themeController,
      builder: (context, _) {
        final palette = widget.themeController.palette;
        return Scaffold(
          body: ListenableBuilder(
            listenable: widget.workspace,
            builder: (context, _) {
              final activeSession = widget.workspace.activeSession;
              final brightness = Theme.of(context).brightness;
              if (activeSession == null) {
                return TunnBackdrop(
                  palette: palette,
                  child: SafeArea(
                    child: EmptyTerminalState(
                      onBack: () => Navigator.of(context).pop(),
                    ),
                  ),
                );
              }

              return SafeArea(
                top: !_fullscreen,
                left: !_fullscreen,
                right: !_fullscreen,
                child: Column(
                  children: [
                    if (!_fullscreen) ...[
                      TerminalHeader(
                        session: activeSession,
                        palette: palette,
                        brightness: brightness,
                        onBack: () => Navigator.of(context).pop(),
                        onOpenFiles: () =>
                            unawaited(_openFilesPanel(activeSession)),
                        inputLineActive: _inputLineMode,
                        onToggleInputLine: _toggleInputLineMode,
                        onReconnect: () async {
                          await activeSession.disconnect();
                          await activeSession.connect();
                          _focusTerminalIfDirect();
                        },
                      ),
                      SessionTabs(
                        workspace: widget.workspace,
                        activeSession: activeSession,
                        palette: palette,
                        brightness: brightness,
                        onChanged: _focusTerminalIfDirect,
                      ),
                      TerminalStatusBar(
                        session: activeSession,
                        palette: palette,
                        brightness: brightness,
                      ),
                    ],
                    Expanded(
                      child: Container(
                        color: palette.terminalBackgroundFor(brightness),
                        child: IndexedStack(
                          index: widget.workspace.sessions.indexOf(
                            activeSession,
                          ),
                          children: [
                            for (final session in widget.workspace.sessions)
                              TerminalSurface(
                                key: ValueKey(session.host.id),
                                session: session,
                                palette: palette,
                                brightness: brightness,
                                fontFamily: widget
                                    .themeController
                                    .terminalFont
                                    .fontFamily,
                                fontSize:
                                    widget.themeController.terminalFontSize,
                                onFontSizeChanged: (fontSize) {
                                  unawaited(
                                    widget.themeController.setTerminalFontSize(
                                      fontSize,
                                    ),
                                  );
                                },
                                terminalMouseInput:
                                    widget.themeController.terminalMouseInput,
                                focusNode: session == activeSession
                                    ? _focusNode
                                    : null,
                                tmuxScrollMode:
                                    session == activeSession && _tmuxScrollMode,
                                readOnly: _inputLineMode,
                                onTapTerminal: _inputLineMode
                                    ? _dismissKeyboard
                                    : null,
                                onExitTmuxScrollMode: () {
                                  setState(() => _tmuxScrollMode = false);
                                  _focusTerminalIfDirect();
                                },
                              ),
                          ],
                        ),
                      ),
                    ),
                    if (_inputLineMode)
                      _ComposeInputBar(
                        palette: palette,
                        brightness: brightness,
                        history: _composeHistory,
                        initialText: _composeDraft,
                        onSend: (line) {
                          // Send the line, then deliver Enter as a SEPARATE write a
                          // short moment later. Some remote TUIs (e.g. Claude Code
                          // and other Ink/readline apps) classify a single terminal
                          // read that contains a long line ending in CR as a *paste*
                          // and insert the trailing CR as a literal newline instead
                          // of submitting — so a wrapping compose line silently fails
                          // to send. Delivering Enter in its own read makes it an
                          // isolated keypress that submits regardless of line length.
                          activeSession.sendText(line);
                          Future.delayed(const Duration(milliseconds: 120), () {
                            activeSession.sendKey(TerminalKey.enter);
                          });
                          setState(() {
                            // De-duplicate: drop any earlier identical entry so the
                            // ring keeps distinct lines (re-sending a recalled line
                            // can't churn duplicates that evict good older ones).
                            _composeHistory.remove(line);
                            _composeHistory.add(line);
                            if (_composeHistory.length > _composeHistoryLimit) {
                              _composeHistory.removeAt(0);
                            }
                            _composeDraft = '';
                          });
                        },
                        // Insert without Enter: raw text, no trailing CR, so it can
                        // be completed before submitting (Web mobile's button).
                        onInsert: activeSession.sendText,
                        modifiersArmed: () =>
                            activeSession.keyboard.ctrl ||
                            activeSession.keyboard.alt,
                        onModifierChord: activeSession.sendModifierChord,
                        // Preserve the unsent draft across an Input line toggle.
                        onDraftChanged: (draft) => _composeDraft = draft,
                      ),
                    TerminalKeyboardBar(
                      controller: activeSession,
                      focusNode: _focusNode,
                      palette: palette,
                      brightness: brightness,
                      rows: widget.themeController.terminalKeyboardRows,
                      globalSnippets: widget.themeController.terminalSnippets,
                      fullscreen: _fullscreen,
                      onToggleFullscreen: _toggleFullscreen,
                      inputLineActive: _inputLineMode,
                      composeActive: _inputLineMode,
                      onToggleCompose: _toggleInputLineMode,
                      onUpload: () =>
                          unawaited(_openUploadFlow(activeSession)),
                      tmuxPrefixKey: activeSession.host.tmuxPrefixKey,
                      tmuxScrollMode: _tmuxScrollMode,
                      onEnterTmuxScrollMode: () {
                        setState(() => _tmuxScrollMode = true);
                        _focusTerminalIfDirect();
                      },
                      onExitTmuxScrollMode: () {
                        setState(() => _tmuxScrollMode = false);
                        _focusTerminalIfDirect();
                      },
                    ),
                  ],
                ),
              );
            },
          ),
        );
      },
    );
  }
}

class _ComposeInputBar extends StatefulWidget {
  const _ComposeInputBar({
    required this.palette,
    required this.brightness,
    required this.onSend,
    required this.onInsert,
    required this.onDraftChanged,
    required this.modifiersArmed,
    required this.onModifierChord,
    this.history = const <String>[],
    this.initialText = '',
  });

  final AppPalette palette;
  final Brightness brightness;

  /// Submits [text] as a line: the caller appends Enter.
  final ValueChanged<String> onSend;

  /// Sends [text] verbatim with no trailing Enter so it can be completed first
  /// (Web mobile's "Insert without Enter").
  final ValueChanged<String> onInsert;

  /// Reports the current (unsent) field text so the caller can preserve it
  /// across an Input line toggle without losing a draft.
  final ValueChanged<String> onDraftChanged;

  /// Whether a sticky Ctrl/Alt is latched in the key bar. When true, the next
  /// typed character is a chord for the shell, not text (Web mobile parity).
  final bool Function() modifiersArmed;

  /// Sends one typed character as a Ctrl/Alt chord and consumes the latch.
  final ValueChanged<String> onModifierChord;

  /// Recently sent lines, oldest first; shown most-recent-first in the recall
  /// menu. Deduplicated by the caller.
  final List<String> history;

  /// Draft text to restore into the field when compose reopens.
  final String initialText;

  @override
  State<_ComposeInputBar> createState() => _ComposeInputBarState();
}

class _ComposeInputBarState extends State<_ComposeInputBar> {
  final _controller = TextEditingController();
  final _focusNode = FocusNode();

  @override
  void initState() {
    super.initState();
    if (widget.initialText.isNotEmpty) {
      _controller.value = TextEditingValue(
        text: widget.initialText,
        selection: TextSelection.collapsed(offset: widget.initialText.length),
      );
    }
    _controller.addListener(_handleChanged);
    // No requestFocus here: the terminal opens with the soft keyboard hidden so
    // the full terminal is visible; the user taps the field to type.
  }

  @override
  void dispose() {
    _controller.removeListener(_handleChanged);
    _controller.dispose();
    _focusNode.dispose();
    super.dispose();
  }

  void _handleChanged() => widget.onDraftChanged(_controller.text);

  void _send() {
    final text = _controller.text.replaceAll(RegExp(r'[\r\n]'), '');
    _controller.clear();
    if (text.isEmpty) {
      return;
    }
    widget.onSend(text);
    _focusNode.requestFocus();
  }

  void _insert() {
    final text = _controller.text.replaceAll(RegExp(r'[\r\n]'), '');
    _controller.clear();
    if (text.isEmpty) {
      return;
    }
    widget.onInsert(text);
    _focusNode.requestFocus();
  }

  void _recall(String line) {
    _controller.value = TextEditingValue(
      text: line,
      selection: TextSelection.collapsed(offset: line.length),
    );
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
            PopupMenuButton<String>(
              icon: const Icon(Icons.history_rounded),
              tooltip: 'Recall a sent line',
              color: widget.palette.panelFor(widget.brightness),
              enabled: widget.history.isNotEmpty,
              onSelected: _recall,
              // Opening the menu takes focus off the field (hiding the soft
              // keyboard). _recall restores focus on select; do the same on
              // cancel so the keyboard always returns after the menu closes.
              onCanceled: _focusNode.requestFocus,
              itemBuilder: (context) => [
                for (final line in widget.history.reversed)
                  PopupMenuItem<String>(
                    value: line,
                    child: Text(
                      line,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                    ),
                  ),
              ],
            ),
            Expanded(
              child: TextField(
                controller: _controller,
                focusNode: _focusNode,
                // Left unfocused so the terminal opens with the soft keyboard
                // hidden and fully visible; the user taps the field to type.
                autocorrect: true,
                keyboardType: TextInputType.multiline,
                textInputAction: TextInputAction.send,
                minLines: 1,
                maxLines: 4,
                onSubmitted: (_) => _send(),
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
              valueListenable: _controller,
              builder: (context, value, _) => Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  IconButton(
                    icon: const Icon(Icons.subdirectory_arrow_right_rounded),
                    tooltip: 'Insert without Enter',
                    onPressed: value.text.trim().isEmpty ? null : _insert,
                  ),
                  IconButton(
                    icon: const Icon(Icons.send_rounded),
                    tooltip: 'Send',
                    onPressed: _send,
                  ),
                ],
              ),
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
