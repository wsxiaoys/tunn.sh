import 'dart:async';

import 'package:conduit/core/paths/posix_paths.dart';
import 'package:conduit/core/platform/external_url_opener.dart';
import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/presentation/tunn_loading.dart';
import 'package:conduit/core/presentation/tunn_toast.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/sftp/domain/sftp_repository.dart';
import 'package:conduit/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:conduit/features/terminal/domain/compose_draft_store.dart';
import 'package:conduit/features/terminal/domain/terminal_url_extractor.dart';
import 'package:conduit/features/terminal/presentation/terminal_file_path_resolver.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:conduit/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/empty_terminal_state.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_ctrl_degraded_notice.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_reconnecting_notice.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_switching_overlay.dart';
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

/// Inserts [token] into [current] at the active selection (or at the end when
/// the selection is invalid), adding a single leading space when adjacent to
/// non-whitespace text and a single trailing space unless whitespace already
/// follows, so consecutive inserts and follow-up typing never collide.
TextEditingValue insertSpacedToken(TextEditingValue current, String token) {
  final trimmed = token.trim();
  if (trimmed.isEmpty) {
    return current;
  }
  final length = current.text.length;
  final int start;
  final int end;
  if (current.selection.isValid) {
    start = current.selection.start.clamp(0, length);
    end = current.selection.end.clamp(0, length);
  } else {
    start = length;
    end = length;
  }
  final before = current.text.substring(0, start);
  final after = current.text.substring(end);
  final needsLeadingSpace =
      before.isNotEmpty && !RegExp(r'\s$').hasMatch(before);
  final needsTrailingSpace =
      after.isEmpty || !RegExp(r'^\s').hasMatch(after);
  final insertion =
      '${needsLeadingSpace ? ' ' : ''}$trimmed${needsTrailingSpace ? ' ' : ''}';
  return TextEditingValue(
    text: '$before$insertion$after',
    selection: TextSelection.collapsed(
      offset: before.length + insertion.length,
    ),
  );
}

class TerminalPage extends StatefulWidget {
  const TerminalPage({
    required this.workspace,
    required this.themeController,
    required this.sftpRepository,
    this.draftStore,
    this.uploadFilePicker,
    this.onOpenBrowserUrl,
    super.key,
  });

  final TerminalWorkspaceController workspace;
  final ThemeController themeController;
  final SftpRepository sftpRepository;
  final ComposeDraftStore? draftStore;
  final TerminalUploadFilePicker? uploadFilePicker;

  /// Opens [url] in the room Browser. Null disables the tap-to-open flow, so a
  /// tap on a printed URL does nothing.
  final ValueChanged<String>? onOpenBrowserUrl;

  @override
  State<TerminalPage> createState() => _TerminalPageState();
}

class _TerminalPageState extends State<TerminalPage>
    with WidgetsBindingObserver {
  final _focusNode = FocusNode();
  final _composeController = TextEditingController();
  final ScrollController _terminalScrollController = ScrollController();
  final ValueNotifier<int> _scrollToBottomSignal = ValueNotifier<int>(0);
  late ComposeDraftStore _draftStore;
  late bool _ownsDraftStore;
  TerminalSessionController? _focusedSession;
  String? _lastScopeKey;
  String? _draftScopeKey;
  String? _draftHostId;
  String? _draftTabId;
  String _lastComposeText = '';
  bool _applyingDraft = false;
  bool _hasEditedCurrentScope = false;
  TerminalSessionController? _lastSnapSession;
  int _lastSnapToBottomRevision = 0;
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
  // Last (nodeId, cwd) recorded into recent folders, so 3s state polls don't
  // redundantly re-run persistence.
  String? _lastRecordedFolderKey;
  // Monotonic counter incremented on every terminal tap and session/tab switch
  // so stale in-flight SFTP stat lookups are discarded.
  int _tapResolutionGeneration = 0;

  void _initDraftStore() {
    final provided = widget.draftStore;
    _ownsDraftStore = provided == null;
    _draftStore = provided ?? ComposeDraftStore();
    _draftStore.addClearListener(_handleDraftStoreCleared);
  }

  void _handleDraftStoreCleared() {
    _hasEditedCurrentScope = false;
    _applyDraftText('');
  }

  bool _isTransientTabId(String tabId) =>
      tabId.isEmpty || TerminalSessionController.isPendingTabId(tabId);

  void _applyDraftText(String text) {
    _applyingDraft = true;
    try {
      _lastComposeText = text;
      _composeController.value = TextEditingValue(
        text: text,
        selection: TextSelection.collapsed(offset: text.length),
      );
    } finally {
      _applyingDraft = false;
    }
  }

  Future<void> _hydrateInitialDrafts() async {
    final store = _draftStore;
    await store.load();
    if (!mounted || !identical(store, _draftStore)) {
      return;
    }
    final scopeKey = _draftScopeKey;
    if (scopeKey == null || _hasEditedCurrentScope) {
      return;
    }
    final saved = store.draftFor(scopeKey);
    if (saved != null && saved != _composeController.text) {
      _applyDraftText(saved);
    }
  }

  void _handleComposeTextChanged() {
    if (_applyingDraft) {
      return;
    }
    final text = _composeController.text;
    if (text == _lastComposeText) {
      return;
    }
    _lastComposeText = text;
    _hasEditedCurrentScope = true;
    final scopeKey = _draftScopeKey;
    if (scopeKey != null) {
      _draftStore.setDraft(scopeKey, text);
    }
  }

  void _syncDraftScope(TerminalSessionController active) {
    final nextHostId = active.host.id;
    final nextTabId = active.effectiveActiveTabId ?? '';
    final nextScopeKey = _scopeKeyOf(active);
    final prevScopeKey = _draftScopeKey;
    final prevHostId = _draftHostId;
    final prevTabId = _draftTabId ?? '';

    if (prevScopeKey == null) {
      _draftScopeKey = nextScopeKey;
      _draftHostId = nextHostId;
      _draftTabId = nextTabId;
      _hasEditedCurrentScope = false;
      if (_draftStore.isLoaded) {
        _applyDraftText(_draftStore.draftFor(nextScopeKey) ?? '');
      } else {
        unawaited(_hydrateInitialDrafts());
      }
      return;
    }

    if (nextScopeKey == prevScopeKey) {
      return;
    }

    // Transient disconnect or silent foreground-resume reconnect clears
    // TermState tabs until the new connection re-fetches them. Stay anchored
    // on the last confirmed tab scope so the compose box does not wipe and
    // in-flight edits stay bound to the right tab.
    if (prevHostId == nextHostId &&
        !_isTransientTabId(prevTabId) &&
        nextTabId.isEmpty &&
        (!active.isConnected || active.isReconnecting)) {
      return;
    }

    final isTransientHydration =
        prevHostId == nextHostId &&
        _isTransientTabId(prevTabId) &&
        !_isTransientTabId(nextTabId);

    _draftScopeKey = nextScopeKey;
    _draftHostId = nextHostId;
    _draftTabId = nextTabId;

    if (isTransientHydration && _composeController.text.trim().isNotEmpty) {
      final migrated = _draftStore.migrateDraft(
        fromScopeKey: prevScopeKey,
        toScopeKey: nextScopeKey,
        liveText: _composeController.text,
      );
      if (migrated) {
        // Keep the user's live text, cursor, and IME composing state untouched.
        // If disk hasn't finished loading yet, leave `_hasEditedCurrentScope`
        // false until a post-hydration edit occurs so an existing saved draft
        // on disk for `nextScopeKey` can still restore on load completion.
        _hasEditedCurrentScope = _draftStore.isLoaded;
      } else {
        // Target tab already has a saved draft; drop the transient placeholder
        // scope so it never lingers as a zombie draft on next reopen.
        _draftStore.removeDraft(prevScopeKey);
        _hasEditedCurrentScope = false;
        _applyDraftText(_draftStore.draftFor(nextScopeKey) ?? '');
      }
      return;
    }

    if (isTransientHydration) {
      _draftStore.removeDraft(prevScopeKey);
    } else {
      _draftStore.setDraft(prevScopeKey, _composeController.text);
    }
    _hasEditedCurrentScope = false;
    _applyDraftText(_draftStore.draftFor(nextScopeKey) ?? '');
  }

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    _initDraftStore();
    unawaited(WakelockPlus.enable());
    _composeController.addListener(_handleComposeTextChanged);
    _focusNode.addListener(_handleFocusNodeChanged);
    widget.workspace.addListener(_handleWorkspaceChanged);
    final initial = widget.workspace.activeSession;
    if (initial != null) {
      _syncDraftScope(initial);
    } else if (!_draftStore.isLoaded) {
      unawaited(_draftStore.load());
    }
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted) return;
      final active = widget.workspace.activeSession;
      _focusedSession = active;
      _focusedSession?.notifyFocus();
      _lastScopeKey = active == null ? null : _scopeKeyOf(active);
      if (_draftScopeKey == null && active != null) {
        _syncDraftScope(active);
      }
      if (active != null && _takePendingSnapToBottom(active)) {
        _snapTerminalToBottom();
      }
      _focusTerminalIfDirect();
    });
  }

  @override
  void didUpdateWidget(covariant TerminalPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.workspace != widget.workspace) {
      oldWidget.workspace.removeListener(_handleWorkspaceChanged);
      widget.workspace.addListener(_handleWorkspaceChanged);
      _handleWorkspaceChanged();
    }
    if (oldWidget.draftStore != widget.draftStore) {
      _draftStore.removeClearListener(_handleDraftStoreCleared);
      _draftStore.flush().ignore();
      if (_ownsDraftStore) {
        _draftStore.dispose();
      }
      _initDraftStore();
      _hasEditedCurrentScope = false;
      final scopeKey = _draftScopeKey;
      if (scopeKey != null) {
        if (_draftStore.isLoaded) {
          _applyDraftText(_draftStore.draftFor(scopeKey) ?? '');
        } else {
          _applyDraftText('');
          unawaited(_hydrateInitialDrafts());
        }
      } else if (!_draftStore.isLoaded) {
        unawaited(_draftStore.load());
      }
    }
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    switch (state) {
      case AppLifecycleState.inactive:
      case AppLifecycleState.paused:
      case AppLifecycleState.hidden:
      case AppLifecycleState.detached:
        _draftStore.flush().ignore();
      case AppLifecycleState.resumed:
        break;
    }
  }

  @override
  void dispose() {
    WidgetsBinding.instance.removeObserver(this);
    unawaited(WakelockPlus.disable());
    _composeController.removeListener(_handleComposeTextChanged);
    _focusNode.removeListener(_handleFocusNodeChanged);
    widget.workspace.removeListener(_handleWorkspaceChanged);
    _draftStore.removeClearListener(_handleDraftStoreCleared);
    _draftStore.flush().ignore();
    if (_ownsDraftStore) {
      _draftStore.dispose();
    }
    _focusedSession?.notifyBlur();
    _scrollToBottomSignal.dispose();
    _terminalScrollController.dispose();
    _composeController.dispose();
    _focusNode.dispose();
    super.dispose();
  }

  void _handleFocusNodeChanged() {
    if (_focusNode.hasFocus) {
      widget.workspace.activeSession?.notifyFocus();
    }
  }

  String _scopeKeyOf(TerminalSessionController session) =>
      '${session.host.id}:${session.effectiveActiveTabId ?? ''}';

  bool _takePendingSnapToBottom(TerminalSessionController session) {
    final revision = session.snapToBottomRevision;
    if (identical(session, _lastSnapSession) &&
        revision == _lastSnapToBottomRevision) {
      return false;
    }
    _lastSnapSession = session;
    _lastSnapToBottomRevision = revision;
    return revision > 0;
  }

  void _snapTerminalToBottom() {
    if (!mounted) return;
    _scrollToBottomSignal.value += 1;
  }

  bool _effectiveInputLineMode(TerminalSessionController? session) {
    if (!_inputLineMode) {
      return false;
    }
    final blocked = session?.isActiveTabBlocked ?? false;
    return !blocked || _allowInputLineWhileBlocked;
  }

  void _handleWorkspaceChanged() {
    final active = widget.workspace.activeSession;
    if (active == null) {
      if (_draftScopeKey != null) {
        _draftStore.flush().ignore();
        _draftScopeKey = null;
        _draftHostId = null;
        _draftTabId = null;
        _hasEditedCurrentScope = false;
        _applyDraftText('');
      }
      return;
    }
    final cwd = active.cwd;
    if (cwd != null && cwd.startsWith('/')) {
      final folderKey = '${active.host.id}:$cwd';
      if (folderKey != _lastRecordedFolderKey) {
        _lastRecordedFolderKey = folderKey;
        unawaited(
          widget.themeController.recordTerminalRecentFolder(
            active.host.id,
            cwd,
          ),
        );
      }
    }
    final blocked = active.isActiveTabBlocked;
    final scopeKey = _scopeKeyOf(active);
    if (_allowInputLineWhileBlocked &&
        (!blocked || scopeKey != _blockedScopeKey)) {
      setState(() {
        _allowInputLineWhileBlocked = false;
        _blockedScopeKey = null;
      });
    }
    _syncDraftScope(active);
    final scopeChanged = _lastScopeKey != null && scopeKey != _lastScopeKey;
    _lastScopeKey = scopeKey;
    if (scopeChanged || active != _focusedSession) {
      _tapResolutionGeneration += 1;
    }
    final snapRequested = _takePendingSnapToBottom(active);
    if (scopeChanged || snapRequested) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        _snapTerminalToBottom();
      });
    }
    if (active == _focusedSession) return;
    _focusedSession?.notifyBlur();
    _focusedSession = active;
    active.notifyFocus();
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (mounted) _focusTerminalIfDirect();
    });
  }

  /// Focuses the terminal only in Direct keyboard mode; in Input line mode (or
  /// while a blocked agent owns the quick-reply keypad) the soft keyboard stays
  /// hidden so the terminal is fully visible.
  void _focusTerminalIfDirect() {
    final active = widget.workspace.activeSession;
    if (!_effectiveInputLineMode(active) &&
        !(active?.isActiveTabBlocked ?? false)) {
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
    _tapResolutionGeneration += 1;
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
        showTunnToast(context, 'Could not open link');
      }
      return;
    }
    await Clipboard.setData(ClipboardData(text: resolvedUrl));
    if (!mounted) {
      return;
    }
    showTunnToast(context, 'URL copied');
  }

  String _bestEffortInitialPath(
    String rawPath, {
    required String? cwd,
    required String? home,
  }) {
    final trimmed = rawPath.trim();
    if (trimmed == '~' || trimmed.startsWith('~/')) {
      if (home != null && home.isNotEmpty) {
        final normalized = normalizePosixPath(expandTildePath(trimmed, home));
        if (normalized.isNotEmpty) {
          return normalized;
        }
      }
      return trimmed;
    }
    if (trimmed.startsWith('/')) {
      final normalized = normalizePosixPath(trimmed);
      return normalized.isEmpty ? trimmed : normalized;
    }
    if (cwd != null && cwd.startsWith('/')) {
      final normalized = normalizePosixPath(joinPath(cwd, trimmed));
      if (normalized.isNotEmpty) {
        return normalized;
      }
    }
    return trimmed;
  }

  /// A tap landed on an OSC 8 `file://` hyperlink or plain-text POSIX path in
  /// the terminal.
  ///
  /// - Explicit OSC 8 `file://` links open the confirmation sheet immediately
  ///   (0 ms) — already resolved on a fresh browse-cache hit, or resolving
  ///   concurrently with the sheet animation while keeping `Copy` enabled.
  /// - Plain-text paths confirm existence first (0-RTT positive cache fast-path
  ///   or parallel `stat`) so non-existent prose tokens stay completely silent.
  Future<void> _handleTerminalFilePathTap(
    TerminalSessionController session,
    TerminalFilePathTarget target,
  ) async {
    final generation = ++_tapResolutionGeneration;
    if (!session.isConnected) {
      if (target.fromOsc8 &&
          mounted &&
          ModalRoute.of(context)?.isCurrent == true) {
        showTunnToast(context, 'Not connected');
      }
      return;
    }

    final _TerminalFileSheetResult? result;
    if (target.fromOsc8) {
      if (!mounted || ModalRoute.of(context)?.isCurrent != true) {
        return;
      }
      final cached = peekResolvedTerminalFilePath(
        target: target,
        filesCache: session.filesCache,
        cwd: session.cwd,
      );
      if (cached != null) {
        result = await showModalBottomSheet<_TerminalFileSheetResult>(
          context: context,
          showDragHandle: true,
          builder: (context) => _TerminalFileSheet(resolved: cached),
        );
      } else {
        final home = session.filesCache.peekHome;
        final initialPath = _bestEffortInitialPath(
          target.rawPath,
          cwd: session.cwd,
          home: home,
        );
        final initialDisplayPath = home != null && home.isNotEmpty
            ? tildePath(initialPath, home)
            : initialPath;
        final resolution = resolveTerminalFilePath(
          target: target,
          filesCache: session.filesCache,
          cwd: session.cwd,
        ).then<_TerminalFileResolutionOutcome>(
          (resolved) => (resolved: resolved, error: null),
          onError: (Object error, StackTrace _) =>
              (resolved: null, error: error),
        );
        result = await showModalBottomSheet<_TerminalFileSheetResult>(
          context: context,
          showDragHandle: true,
          builder: (context) => _TerminalFileSheet(
            initialTarget: target,
            initialPath: initialPath,
            initialDisplayPath: initialDisplayPath,
            resolution: resolution,
          ),
        );
      }
    } else {
      final ResolvedTerminalFile? resolved;
      try {
        resolved = await resolveTerminalFilePath(
          target: target,
          filesCache: session.filesCache,
          cwd: session.cwd,
        );
      } catch (_) {
        return;
      }
      if (!mounted ||
          generation != _tapResolutionGeneration ||
          widget.workspace.activeSession != session ||
          ModalRoute.of(context)?.isCurrent != true ||
          resolved == null) {
        return;
      }
      result = await showModalBottomSheet<_TerminalFileSheetResult>(
        context: context,
        showDragHandle: true,
        builder: (context) => _TerminalFileSheet(resolved: resolved!),
      );
    }

    if (!mounted || result == null) {
      return;
    }
    switch (result.kind) {
      case _TerminalFileActionKind.copy:
        await Clipboard.setData(ClipboardData(text: result.path));
        if (!mounted) {
          return;
        }
        showTunnToast(context, 'Path copied');
      case _TerminalFileActionKind.openFolder:
        final dir = result.isDirectory ? result.path : dirName(result.path);
        await _openFilesPanel(
          session,
          initialDirectory: dir.isEmpty ? '/' : dir,
        );
      case _TerminalFileActionKind.open:
        await _openFilesPanel(session, initialFile: result.path);
    }
  }

  /// The header's input-line toggle: shows the Input line when it is hidden,
  /// and hides it when it is shown. Turning it ON dismisses the soft keyboard
  /// so the Input line's own field does not fight it; turning it OFF
  /// deliberately does not focus the terminal, so the keyboard stays down until
  /// the user taps the terminal.
  void _handleKeyboardComposeToggle() {
    final active = widget.workspace.activeSession;
    final blocked = active?.isActiveTabBlocked ?? false;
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

  void _insertQuotedPaths(
    TerminalSessionController session,
    String quotedPaths,
  ) {
    final token = quotedPaths.trim();
    if (token.isEmpty) {
      return;
    }
    if (_effectiveInputLineMode(session)) {
      _composeController.value = insertSpacedToken(
        _composeController.value,
        token,
      );
    } else {
      session.sendText('$token ');
    }
  }

  Future<void> _openUploadFlow(
    TerminalSessionController session, {
    ValueChanged<String>? onInsert,
    bool focusTerminalAfter = true,
  }) async {
    _tapResolutionGeneration += 1;
    final List<SftpUploadFile>? files;
    try {
      files = await _pickUploadFiles();
    } catch (error) {
      if (mounted) {
        showTunnToast(context, 'Could not read the selected files.');
      }
      return;
    }
    if (files == null || files.isEmpty || !mounted) {
      return;
    }
    final controller = TerminalUploadController(
      host: session.host,
      repository: widget.sftpRepository,
    );
    controller.prepare(files);
    await showTerminalUploadSheet(
      context: context,
      controller: controller,
      // Insert without submitting so the user can add text around the paths.
      onInsert: onInsert ?? (paths) => _insertQuotedPaths(session, paths),
    );
    controller.dispose();
    if (focusTerminalAfter) {
      _focusTerminalIfDirect();
    }
  }

  Future<void> _openTabSelector(TerminalSessionController session) async {
    _tapResolutionGeneration += 1;
    await showTerminalTabSelector(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      lastUsedHarness: widget.themeController.terminalLastHarness,
      onHarnessSelected: (harness) {
        unawaited(widget.themeController.setTerminalLastHarness(harness));
      },
      recentFolders: widget.themeController.terminalRecentFoldersFor(
        session.host.id,
      ),
      onDirectorySelected: (dir) {
        unawaited(
          widget.themeController.recordTerminalRecentFolder(
            session.host.id,
            dir,
          ),
        );
      },
    );
    _focusTerminalIfDirect();
  }

  Future<void> _openNewTabInDirectory(
    TerminalSessionController session,
    String directory,
  ) async {
    await showTerminalNewTabSheet(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      initialDirectory: directory,
      lastUsedHarness: widget.themeController.terminalLastHarness,
      onHarnessSelected: (harness) {
        unawaited(widget.themeController.setTerminalLastHarness(harness));
      },
      recentFolders: widget.themeController.terminalRecentFoldersFor(
        session.host.id,
      ),
      onDirectorySelected: (dir) {
        unawaited(
          widget.themeController.recordTerminalRecentFolder(
            session.host.id,
            dir,
          ),
        );
      },
    );
    _focusTerminalIfDirect();
  }

  Future<void> _openFilesPanel(
    TerminalSessionController session, {
    String? initialDirectory,
    String? initialFile,
  }) async {
    _tapResolutionGeneration += 1;
    String? openTabDir;
    await showTerminalFilesPanel(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      initialDirectory: initialDirectory,
      initialFile: initialFile,
      onOpenLink: widget.onOpenBrowserUrl == null
          ? null
          : _handleTerminalUrlTap,
      onOpenNewTabInDirectory: (dir) => openTabDir = dir,
      onInsertPath: (quoted) => _insertQuotedPaths(session, quoted),
    );
    if (openTabDir != null && mounted) {
      await _openNewTabInDirectory(session, openTabDir!);
      return;
    }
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
                scrollToBottomSignal: _scrollToBottomSignal,
                readOnly: inputLineActive,
                onTapTerminal: () {
                  _tapResolutionGeneration += 1;
                  activeSession.notifyFocus();
                  if (inputLineActive) {
                    _dismissKeyboard();
                  }
                },
                onTapUrl: widget.onOpenBrowserUrl == null
                    ? null
                    : _handleTerminalUrlTap,
                onTapFilePath: (target) =>
                    unawaited(_handleTerminalFilePathTap(activeSession, target)),
              ),
            ),
            switch (resolveTerminalOverlayState(activeSession)) {
              TerminalOverlayLive() => const SizedBox.shrink(),
              TerminalOverlaySwitching(
                :final tabTitle,
                :final blocker,
                :final previewSnippet,
                :final previewTimestamp,
                :final previewAlertState,
              ) =>
                Positioned.fill(
                  child: TerminalSwitchingOverlay(
                    palette: palette,
                    brightness: brightness,
                    tabTitle: tabTitle,
                    blocker: blocker,
                    previewSnippet: previewSnippet,
                    previewTimestamp: previewTimestamp,
                    previewAlertState: previewAlertState,
                  ),
                ),
              // The resume link is detached but the session is intact: a
              // banner, not a takeover — the engine is redialing, the shell
              // keeps running, and the compose input below stays usable
              // (buffered keystrokes replay on reattach), so it must not
              // intercept pointers. Wrapped in TunnTransientBanner so it
              // yields automatically while a modal sheet covers the terminal.
              TerminalOverlayReconnectingBanner() => Positioned(
                top: 0,
                left: 0,
                right: 0,
                child: TunnTransientBanner(
                  child: IgnorePointer(
                    child: TerminalReconnectingNotice(
                      palette: palette,
                      brightness: brightness,
                    ),
                  ),
                ),
              ),
              TerminalOverlayCtrlDegradedBanner(:final usingSnapshotTabs) =>
                Positioned(
                  top: 0,
                  left: 0,
                  right: 0,
                  child: TunnTransientBanner(
                    child: IgnorePointer(
                      child: TerminalCtrlDegradedNotice(
                        palette: palette,
                        brightness: brightness,
                        usingSnapshotTabs: usingSnapshotTabs,
                      ),
                    ),
                  ),
                ),
              TerminalOverlayDisconnected(
                :final isReconnecting,
                :final failed,
              ) =>
                Positioned.fill(
                  child: TerminalDisconnectedOverlay(
                    isReconnecting: isReconnecting,
                    failed: failed,
                    palette: palette,
                    brightness: brightness,
                    onReconnect: () =>
                        unawaited(activeSession.reconnect()),
                  ),
                ),
            },
          ],
        ),
      ),
      if (inputLineActive)
        _ComposeInputBar(
          palette: palette,
          brightness: brightness,
          controller: _composeController,
          onSend: (line) {
            _draftStore
                .deleteImmediately(_draftScopeKey ?? _scopeKeyOf(activeSession))
                .ignore();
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
          },
          // Insert without Enter: raw text, no trailing CR, so it can
          // be completed before submitting (Web mobile's button).
          onInsert: (text) {
            _draftStore
                .deleteImmediately(_draftScopeKey ?? _scopeKeyOf(activeSession))
                .ignore();
            activeSession.sendText(text);
          },
          modifiersArmed: () =>
              activeSession.keyboard.ctrl ||
              activeSession.keyboard.alt,
          onModifierChord: activeSession.sendModifierChord,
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
                      onToggleKeyboardCompose: _handleKeyboardComposeToggle,
                    ),
                    Expanded(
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

/// What the user chose in [_TerminalFileSheet].
enum _TerminalFileActionKind { open, openFolder, copy }

class _TerminalFileSheetResult {
  const _TerminalFileSheetResult({
    required this.kind,
    required this.path,
    this.isDirectory = false,
  });

  final _TerminalFileActionKind kind;
  final String path;
  final bool isDirectory;
}

typedef _TerminalFileResolutionOutcome = ({
  ResolvedTerminalFile? resolved,
  Object? error,
});

/// Compact confirmation shown when a terminal tap lands on a remote file or
/// directory. Supports both an already-resolved entry and a pending OSC 8
/// `file://` resolution so the sheet opens immediately while `stat` runs.
class _TerminalFileSheet extends StatefulWidget {
  const _TerminalFileSheet({
    this.resolved,
    this.initialTarget,
    this.initialPath,
    this.initialDisplayPath,
    this.resolution,
  }) : assert(
         resolved != null ||
             (initialTarget != null &&
                 initialPath != null &&
                 initialDisplayPath != null &&
                 resolution != null),
       );

  final ResolvedTerminalFile? resolved;
  final TerminalFilePathTarget? initialTarget;
  final String? initialPath;
  final String? initialDisplayPath;
  final Future<_TerminalFileResolutionOutcome>? resolution;

  @override
  State<_TerminalFileSheet> createState() => _TerminalFileSheetState();
}

class _TerminalFileSheetState extends State<_TerminalFileSheet> {
  ResolvedTerminalFile? _resolved;
  bool _pending = false;
  String? _statusMessage;

  @override
  void initState() {
    super.initState();
    _resolved = widget.resolved;
    final resolution = widget.resolution;
    if (_resolved == null && resolution != null) {
      _pending = true;
      unawaited(
        resolution.then((outcome) {
          if (!mounted) {
            return;
          }
          setState(() {
            _pending = false;
            _resolved = outcome.resolved;
            if (outcome.error != null) {
              _statusMessage = 'Could not inspect file';
            } else if (outcome.resolved == null) {
              _statusMessage = 'File not found on node';
            }
          });
        }),
      );
    }
  }

  IconData _iconFor(String name, {required bool isDirectory}) {
    if (isDirectory) {
      return Icons.folder_rounded;
    }
    return switch (terminalFileKind(name)) {
      TerminalFileKind.image => Icons.image_outlined,
      TerminalFileKind.markdown => Icons.description_outlined,
      TerminalFileKind.text => Icons.insert_drive_file_outlined,
    };
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final resolved = _resolved;
    final currentPath = resolved?.entry.path ?? widget.initialPath!;
    final currentDisplayPath =
        resolved?.displayPath ?? widget.initialDisplayPath!;
    final currentLine = resolved?.line ?? widget.initialTarget?.line;
    final isDirectory = resolved?.entry.isDirectory ?? false;
    final name = baseName(currentPath);
    final pathLabel = currentLine != null
        ? '$currentDisplayPath:$currentLine'
        : currentDisplayPath;
    final compactStyle = OutlinedButton.styleFrom(
      padding: const EdgeInsets.symmetric(horizontal: 10),
      minimumSize: const Size(0, 40),
    );
    final compactPrimaryStyle = FilledButton.styleFrom(
      padding: const EdgeInsets.symmetric(horizontal: 12),
      minimumSize: const Size(0, 40),
    );
    return SafeArea(
      child: Padding(
        padding: const EdgeInsets.fromLTRB(20, 8, 20, 20),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Row(
              children: [
                Icon(_iconFor(name, isDirectory: isDirectory), size: 20),
                const SizedBox(width: 8),
                Expanded(
                  child: Text(
                    name,
                    style: theme.textTheme.titleMedium,
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                  ),
                ),
              ],
            ),
            const SizedBox(height: 8),
            Text(
              pathLabel,
              style: theme.textTheme.bodyMedium?.copyWith(
                fontFamily: 'monospace',
              ),
              maxLines: 3,
              overflow: TextOverflow.ellipsis,
            ),
            if (_statusMessage != null) ...[
              const SizedBox(height: 6),
              Text(
                _statusMessage!,
                style: theme.textTheme.bodySmall?.copyWith(
                  color: theme.hintColor,
                ),
              ),
            ],
            const SizedBox(height: 16),
            if (_pending)
              Row(
                children: [
                  OutlinedButton.icon(
                    onPressed: () => Navigator.of(context).pop(
                      _TerminalFileSheetResult(
                        kind: _TerminalFileActionKind.copy,
                        path: currentPath,
                      ),
                    ),
                    icon: const Icon(Icons.copy_outlined),
                    label: const Text('Copy'),
                  ),
                  const SizedBox(width: 12),
                  Expanded(
                    child: FilledButton.icon(
                      onPressed: null,
                      icon: const SizedBox(
                        width: 14,
                        height: 14,
                        child: CircularProgressIndicator(strokeWidth: 2),
                      ),
                      label: const Text(
                        'Checking…',
                        maxLines: 1,
                        softWrap: false,
                        overflow: TextOverflow.ellipsis,
                      ),
                    ),
                  ),
                ],
              )
            else if (resolved == null)
              Row(
                children: [
                  OutlinedButton.icon(
                    onPressed: () => Navigator.of(context).pop(
                      _TerminalFileSheetResult(
                        kind: _TerminalFileActionKind.copy,
                        path: currentPath,
                      ),
                    ),
                    icon: const Icon(Icons.copy_outlined),
                    label: const Text('Copy'),
                  ),
                  const SizedBox(width: 12),
                  const Expanded(
                    child: FilledButton(
                      onPressed: null,
                      child: Text(
                        'Unavailable',
                        maxLines: 1,
                        softWrap: false,
                        overflow: TextOverflow.ellipsis,
                      ),
                    ),
                  ),
                ],
              )
            else if (isDirectory)
              Row(
                children: [
                  OutlinedButton.icon(
                    onPressed: () => Navigator.of(context).pop(
                      _TerminalFileSheetResult(
                        kind: _TerminalFileActionKind.copy,
                        path: resolved.entry.path,
                        isDirectory: true,
                      ),
                    ),
                    icon: const Icon(Icons.copy_outlined),
                    label: const Text('Copy'),
                  ),
                  const SizedBox(width: 12),
                  Expanded(
                    child: FilledButton.icon(
                      onPressed: () => Navigator.of(context).pop(
                        _TerminalFileSheetResult(
                          kind: _TerminalFileActionKind.openFolder,
                          path: resolved.entry.path,
                          isDirectory: true,
                        ),
                      ),
                      icon: const Icon(Icons.folder_open_outlined),
                      label: const Text(
                        'Open folder',
                        maxLines: 1,
                        softWrap: false,
                        overflow: TextOverflow.ellipsis,
                      ),
                    ),
                  ),
                ],
              )
            else
              Row(
                children: [
                  OutlinedButton.icon(
                    style: compactStyle,
                    onPressed: () => Navigator.of(context).pop(
                      _TerminalFileSheetResult(
                        kind: _TerminalFileActionKind.copy,
                        path: resolved.entry.path,
                      ),
                    ),
                    icon: const Icon(Icons.copy_outlined, size: 18),
                    label: const Text('Copy'),
                  ),
                  const SizedBox(width: 8),
                  OutlinedButton.icon(
                    style: compactStyle,
                    onPressed: () => Navigator.of(context).pop(
                      _TerminalFileSheetResult(
                        kind: _TerminalFileActionKind.openFolder,
                        path: resolved.entry.path,
                      ),
                    ),
                    icon: const Icon(Icons.folder_open_outlined, size: 18),
                    label: const Text('Folder'),
                  ),
                  const SizedBox(width: 8),
                  Expanded(
                    child: FilledButton.icon(
                      style: compactPrimaryStyle,
                      onPressed: () => Navigator.of(context).pop(
                        _TerminalFileSheetResult(
                          kind: _TerminalFileActionKind.open,
                          path: resolved.entry.path,
                        ),
                      ),
                      icon: const Icon(Icons.open_in_new, size: 18),
                      label: const Text(
                        'Open',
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
    required this.controller,
    required this.onSend,
    required this.onInsert,
    required this.modifiersArmed,
    required this.onModifierChord,
  });

  final AppPalette palette;
  final Brightness brightness;

  /// Owned by [_TerminalPageState] so the unsent draft survives Input line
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

  @override
  State<_ComposeInputBar> createState() => _ComposeInputBarState();
}

class _ComposeInputBarState extends State<_ComposeInputBar> {
  final _focusNode = FocusNode();

  @override
  void dispose() {
    _focusNode.dispose();
    super.dispose();
  }

  void _send() {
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
                return Row(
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
                      onPressed: isEmpty ? null : _send,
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
