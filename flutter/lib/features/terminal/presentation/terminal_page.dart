import 'dart:async';

import 'package:conduit/core/platform/external_url_opener.dart';
import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/sftp/domain/sftp_repository.dart';
import 'package:conduit/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:conduit/features/sftp/domain/upload_manifest.dart';
import 'package:conduit/features/terminal/domain/terminal_url_extractor.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/empty_terminal_state.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_conversation_view.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_opening_view.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_reconnecting_notice.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_tab_selector.dart';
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
    this.onOpenBrowserUrl,
    super.key,
  });

  final TerminalWorkspaceController workspace;
  final ThemeController themeController;
  final SftpRepository sftpRepository;
  final UploadManifestRepository uploadManifestRepository;
  final TerminalUploadFilePicker? uploadFilePicker;

  /// Opens [url] in the room Browser. Null disables the tap-to-open flow, so a
  /// tap on a printed URL does nothing.
  final ValueChanged<String>? onOpenBrowserUrl;

  @override
  State<TerminalPage> createState() => _TerminalPageState();
}

class _TerminalPageState extends State<TerminalPage> {
  final _focusNode = FocusNode();
  final ScrollController _terminalScrollController = ScrollController();
  TerminalSessionController? _focusedSession;
  // Input line mode (Web mobile's "Input line"): the soft keyboard stays hidden
  // while reading/scrolling, and a dedicated field composes lines. ON by default
  // so opening a terminal never pops the keyboard; the Compose key and the
  // header toggle switch to Direct keyboard mode.
  bool _inputLineMode = true;
  // Set when the user explicitly toggles Input line mode back ON while viewing
  // a blocked agent; resets as soon as the agent unblocks or the focused
  // session/tab changes, so any blocked agent automatically yields the bottom
  // bar to the 2-row quick-reply keypad.
  bool _allowInputLineWhileBlocked = false;
  String? _blockedScopeKey;
  // The current UNSENT compose draft, preserved across close so closing the
  // input line cannot lose it.
  String _composeDraft = '';

  @override
  void initState() {
    super.initState();
    unawaited(WakelockPlus.enable());
    widget.workspace.addListener(_handleWorkspaceChanged);
    // A session decides which view it opens in from this preference, so the
    // workspace has to carry the current one before the first connect lands.
    widget.themeController.addListener(_syncDefaultView);
    _syncDefaultView();
    WidgetsBinding.instance.addPostFrameCallback((_) {
      _focusedSession = widget.workspace.activeSession;
      _focusTerminalIfDirect();
    });
  }

  @override
  void dispose() {
    unawaited(WakelockPlus.disable());
    widget.themeController.removeListener(_syncDefaultView);
    widget.workspace.removeListener(_handleWorkspaceChanged);
    _terminalScrollController.dispose();
    _focusNode.dispose();
    super.dispose();
  }

  /// Keeps the workspace's Default view preference in step with the Appearance
  /// setting, so a terminal that opens — or one still waiting on its first
  /// state poll — lands where the user asked.
  void _syncDefaultView() {
    widget.workspace.setDefaultView(widget.themeController.defaultView);
  }

  String _scopeKeyOf(TerminalSessionController session) =>
      '${session.host.id}:${session.activeTab?.id ?? ''}';

  bool _effectiveInputLineMode(TerminalSessionController? session) {
    if (!_inputLineMode) {
      return false;
    }
    final blocked = session?.conversationStatus?.isBlocked ?? false;
    return !blocked || _allowInputLineWhileBlocked;
  }

  void _handleWorkspaceChanged() {
    final active = widget.workspace.activeSession;
    if (active == null) return;
    final blocked = active.conversationStatus?.isBlocked ?? false;
    final scopeKey = _scopeKeyOf(active);
    if (_allowInputLineWhileBlocked &&
        (!blocked || scopeKey != _blockedScopeKey)) {
      setState(() {
        _allowInputLineWhileBlocked = false;
        _blockedScopeKey = null;
      });
    }
    if (active == _focusedSession) return;
    _focusedSession = active;
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (mounted) _focusTerminalIfDirect();
    });
  }

  void _scrollTerminalToBottom() {
    if (!mounted || !_terminalScrollController.hasClients) return;
    _terminalScrollController.jumpTo(
      _terminalScrollController.position.maxScrollExtent,
    );
  }

  /// Focuses the terminal only in Direct keyboard mode; in Input line mode (or
  /// while a blocked agent owns the quick-reply keypad) the soft keyboard stays
  /// hidden so the terminal is fully visible.
  void _focusTerminalIfDirect() {
    final active = widget.workspace.activeSession;
    if (!_effectiveInputLineMode(active) &&
        !(active?.conversationStatus?.isBlocked ?? false)) {
      _focusNode.requestFocus();
    }
  }

  /// Hides the soft keyboard without touching the terminal's read-only focus.
  void _dismissKeyboard() {
    FocusManager.instance.primaryFocus?.unfocus();
  }

  /// A tap landed on an `http://` / `https://` link in the terminal — a URL
  /// printed as text, or an OSC 8 hyperlink whose label is just `#376`.
  ///
  /// Routing by target: a loopback host (`localhost`, `127.0.0.1`, …) is the
  /// node's own dev server, so it is rewritten to the node's room name and
  /// opened in the in-app Browser through the room. Every other link opens in
  /// the system browser on this device. Either way the user confirms first —
  /// a tap in Input line mode is usually meant to dismiss the keyboard, not to
  /// navigate.
  Future<void> _handleTerminalUrlTap(String rawUrl) async {
    final onOpenBrowserUrl = widget.onOpenBrowserUrl;
    if (onOpenBrowserUrl == null) {
      return;
    }
    final inApp = isLoopbackUrl(rawUrl);
    final nodeName = widget.workspace.activeSession?.host.name ?? '';
    final resolvedUrl = inApp
        ? rewriteLoopbackForNode(rawUrl, nodeName)
        : rawUrl;
    final action = await showModalBottomSheet<_TerminalUrlAction>(
      context: context,
      showDragHandle: true,
      builder: (context) => _TerminalUrlSheet(
        url: resolvedUrl,
        rewrittenFrom: resolvedUrl == rawUrl ? null : rawUrl,
        external: !inApp,
      ),
    );
    if (!mounted || action == null) {
      return;
    }
    if (action == _TerminalUrlAction.open) {
      if (inApp) {
        onOpenBrowserUrl(resolvedUrl);
        return;
      }
      final opened = await openExternalUrl(resolvedUrl);
      if (!opened && mounted) {
        ScaffoldMessenger.of(
          context,
        ).showSnackBar(const SnackBar(content: Text('Could not open link')));
      }
      return;
    }
    await Clipboard.setData(ClipboardData(text: resolvedUrl));
    if (!mounted) {
      return;
    }
    ScaffoldMessenger.of(
      context,
    ).showSnackBar(const SnackBar(content: Text('URL copied')));
  }

  /// The header's input-line toggle: shows the Input line when it is hidden,
  /// and hides it when it is shown. Turning it ON dismisses the soft keyboard
  /// so the Input line's own field does not fight it; turning it OFF
  /// deliberately does not focus the terminal, so the keyboard stays down until
  /// the user taps the terminal.
  void _handleKeyboardComposeToggle() {
    final active = widget.workspace.activeSession;
    active?.cancelReturnToChat();
    final blocked = active?.conversationStatus?.isBlocked ?? false;
    if (_effectiveInputLineMode(active)) {
      setState(() {
        _inputLineMode = false;
        _allowInputLineWhileBlocked = false;
        _blockedScopeKey = null;
      });
    } else {
      setState(() {
        _inputLineMode = true;
        _allowInputLineWhileBlocked = blocked;
        _blockedScopeKey =
            blocked && active != null ? _scopeKeyOf(active) : null;
      });
      _dismissKeyboard();
    }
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

  Future<void> _openUploadFlow(
    TerminalSessionController session, {
    ValueChanged<String>? onInsert,
    bool focusTerminalAfter = true,
  }) async {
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
      onInsert: onInsert ?? session.sendText,
    );
    controller.dispose();
    if (focusTerminalAfter) {
      _focusTerminalIfDirect();
    }
  }

  Future<void> _openTabSelector(TerminalSessionController session) async {
    await showTerminalTabSelector(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
    );
    _focusTerminalIfDirect();
  }

  /// Switches between the terminal and the Chat view. The terminal stays
  /// mounted underneath, so the session, its size and scrollback are
  /// untouched by the switch.
  void _toggleChatView(TerminalSessionController session) {
    _dismissKeyboard();
    if (session.isChatView) {
      session.cancelReturnToChat();
      if (_allowInputLineWhileBlocked) {
        setState(() {
          _allowInputLineWhileBlocked = false;
          _blockedScopeKey = null;
        });
      }
      session.closeChatView();
      _focusTerminalIfDirect();
      WidgetsBinding.instance.addPostFrameCallback(
        (_) => _scrollTerminalToBottom(),
      );
    } else {
      if (_allowInputLineWhileBlocked) {
        setState(() {
          _allowInputLineWhileBlocked = false;
          _blockedScopeKey = null;
        });
      }
      session.openChatView();
    }
  }

  void _openTerminalFromChat(TerminalSessionController session) {
    _dismissKeyboard();
    final blocked = session.conversationStatus?.isBlocked ?? false;
    if (_allowInputLineWhileBlocked) {
      setState(() {
        _allowInputLineWhileBlocked = false;
        _blockedScopeKey = null;
      });
    }
    session.closeChatView(returnOnUnblock: blocked);
    if (!blocked) {
      _focusTerminalIfDirect();
    }
    WidgetsBinding.instance.addPostFrameCallback(
      (_) => _scrollTerminalToBottom(),
    );
  }

  Future<void> _openFilesPanel(TerminalSessionController session) async {
    await showTerminalFilesPanel(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      onOpenLink: widget.onOpenBrowserUrl == null
          ? null
          : _handleTerminalUrlTap,
    );
    _focusTerminalIfDirect();
  }

  /// The live terminal: the surface with its overlays, the compose line and
  /// the key bar.
  List<Widget> _buildTerminalPane(
    TerminalSessionController activeSession,
    AppPalette palette,
    Brightness brightness,
    bool keyboardUp,
    bool inputLineActive,
  ) {
    return [
      Expanded(
        child: Stack(
          children: [
            Container(
              color: palette.terminalBackgroundFor(brightness),
              // One terminal page = one node. Only the active session
              // is mounted; the VT buffer lives on the session's
              // Terminal, so re-attaching repaints the scrollback.
              child: TerminalSurface(
                key: ValueKey(activeSession.host.id),
                session: activeSession,
                palette: palette,
                brightness: brightness,
                fontFamily: widget
                    .themeController
                    .terminalFont
                    .fontFamily,
                fontSize: widget.themeController.terminalFontSize,
                onFontSizeChanged: (fontSize) {
                  unawaited(
                    widget.themeController.setTerminalFontSize(
                      fontSize,
                    ),
                  );
                },
                terminalMouseInput:
                    widget.themeController.terminalMouseInput,
                focusNode: _focusNode,
                scrollController: _terminalScrollController,
                readOnly: inputLineActive,
                onTapTerminal: inputLineActive
                    ? _dismissKeyboard
                    : null,
                onTapUrl: widget.onOpenBrowserUrl == null
                    ? null
                    : _handleTerminalUrlTap,
              ),
            ),
            // The opening view is not decided yet, so the surface is covered:
            // the user sees the spinner and the host, never a blank terminal
            // (and never a flash of the terminal before the Chat view opens).
            if (activeSession.isOpeningViewPending)
              Positioned.fill(
                child: TerminalOpeningView(
                  key: terminalOpeningViewKey,
                  hostName: activeSession.host.name,
                  palette: palette,
                  brightness: brightness,
                ),
              ),
            // The resume link is detached but the session is
            // intact: a banner, not a takeover — the engine is
            // redialing, the shell keeps running, and the compose
            // input below stays usable (buffered keystrokes replay
            // on reattach), so it must not intercept pointers.
            if (activeSession.linkReconnecting)
              Positioned(
                top: 0,
                left: 0,
                right: 0,
                child: IgnorePointer(
                  child: TerminalReconnectingNotice(
                    palette: palette,
                    brightness: brightness,
                  ),
                ),
              ),
            if (activeSession.status ==
                    TerminalConnectionStatus.disconnected ||
                activeSession.status ==
                    TerminalConnectionStatus.failed)
              Positioned.fill(
                child: TerminalDisconnectedOverlay(
                  isReconnecting: activeSession.isReconnecting,
                  failed:
                      activeSession.status ==
                      TerminalConnectionStatus.failed,
                  palette: palette,
                  brightness: brightness,
                  onReconnect: () =>
                      unawaited(activeSession.reconnect()),
                ),
              ),
          ],
        ),
      ),
      if (inputLineActive)
        _ComposeInputBar(
          palette: palette,
          brightness: brightness,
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
        inputLineActive: inputLineActive,
        keyboardUp: keyboardUp,
        onOpenTabs: () => unawaited(_openTabSelector(activeSession)),
        onDismissKeyboard: _dismissKeyboard,
        onUpload: () => unawaited(_openUploadFlow(activeSession)),
      ),
    ];
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: widget.themeController,
      builder: (context, _) {
        final palette = widget.themeController.palette;
        // Read the raw view insets above the Scaffold: the Scaffold strips the
        // bottom inset from its body, so a descendant would always read 0.
        final keyboardUp = MediaQuery.viewInsetsOf(context).bottom > 0;
        return Scaffold(
          body: ListenableBuilder(
            listenable: widget.workspace,
            builder: (context, _) {
              final activeSession = widget.workspace.activeSession;
              final brightness = Theme.of(context).brightness;
              final chatView = activeSession?.isChatView ?? false;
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

              final inputLineActive = _effectiveInputLineMode(activeSession);
              return SafeArea(
                child: Column(
                  children: [
                    TerminalHeader(
                      session: activeSession,
                      palette: palette,
                      brightness: brightness,
                      onBack: () => Navigator.of(context).pop(),
                      onOpenFiles: () =>
                          unawaited(_openFilesPanel(activeSession)),
                      onOpenTabs: () =>
                          unawaited(_openTabSelector(activeSession)),
                      inputLineActive: inputLineActive,
                      onToggleKeyboardCompose: chatView
                          ? null
                          : _handleKeyboardComposeToggle,
                      onToggleChat: () => _toggleChatView(activeSession),
                    ),
                    Expanded(
                      child: Stack(
                        children: [
                          // The terminal, its compose line and key bar stay
                          // mounted and laid out under the Chat view, so
                          // switching views never resizes the pty; they only
                          // stop taking focus and pointers.
                          ExcludeFocus(
                            excluding: chatView,
                            child: IgnorePointer(
                              ignoring: chatView,
                              child: Column(
                                children: _buildTerminalPane(
                                  activeSession,
                                  palette,
                                  brightness,
                                  keyboardUp,
                                  inputLineActive,
                                ),
                              ),
                            ),
                          ),
                          if (chatView)
                            Positioned.fill(
                              child: TerminalConversationView(
                                key: ValueKey('chat:${activeSession.host.id}'),
                                session: activeSession,
                                palette: palette,
                                brightness: brightness,
                                codeFontFamily: widget
                                    .themeController
                                    .terminalFont
                                    .fontFamily,
                                onOpenTerminal: () =>
                                    _openTerminalFromChat(activeSession),
                                onOpenTabs: () =>
                                    unawaited(_openTabSelector(activeSession)),
                                onOpenLink: widget.onOpenBrowserUrl == null
                                    ? null
                                    : _handleTerminalUrlTap,
                                onUploadImage: (insert) => unawaited(
                                  _openUploadFlow(
                                    activeSession,
                                    onInsert: insert,
                                    focusTerminalAfter: false,
                                  ),
                                ),
                              ),
                            ),
                        ],
                      ),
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

/// What the user chose in [_TerminalUrlSheet].
enum _TerminalUrlAction { open, copy }

/// Compact confirmation shown when a terminal tap lands on a URL.
class _TerminalUrlSheet extends StatelessWidget {
  const _TerminalUrlSheet({
    required this.url,
    this.rewrittenFrom,
    this.external = false,
  });

  final String url;

  /// True when the primary action leaves the app for the system browser;
  /// false when it opens the in-app Browser through the room.
  final bool external;

  /// The URL as printed in the terminal, when it differed — a loopback host
  /// rewritten to the node's room name. Null when no rewrite happened.
  final String? rewrittenFrom;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return SafeArea(
      child: Padding(
        padding: const EdgeInsets.fromLTRB(20, 8, 20, 20),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Text('Open link', style: theme.textTheme.titleMedium),
            const SizedBox(height: 8),
            Text(
              url,
              style: theme.textTheme.bodyMedium,
              maxLines: 3,
              overflow: TextOverflow.ellipsis,
            ),
            if (rewrittenFrom != null) ...[
              const SizedBox(height: 4),
              Text(
                'Rewritten from $rewrittenFrom',
                style: theme.textTheme.bodySmall?.copyWith(
                  color: theme.hintColor,
                ),
              ),
            ],
            const SizedBox(height: 16),
            Row(
              children: [
                // `Copy` is sized to its own content, so the primary
                // `Open in Browser` action keeps the rest of the row and stays
                // on one line at a phone width.
                OutlinedButton.icon(
                  onPressed: () =>
                      Navigator.of(context).pop(_TerminalUrlAction.copy),
                  icon: const Icon(Icons.copy_outlined),
                  label: const Text('Copy'),
                ),
                const SizedBox(width: 12),
                Expanded(
                  child: FilledButton.icon(
                    onPressed: () =>
                        Navigator.of(context).pop(_TerminalUrlAction.open),
                    icon: Icon(external ? Icons.launch : Icons.open_in_new),
                    label: Text(
                      external ? 'Open' : 'Open in Browser',
                      maxLines: 1,
                      softWrap: false,
                      overflow: TextOverflow.ellipsis,
                    ),
                  ),
                ),
              ],
            ),
          ],
        ),
      ),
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
