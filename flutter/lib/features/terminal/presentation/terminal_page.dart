import 'dart:async';
import 'dart:convert';
import 'dart:math' as math;
import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_compose_draft_binder.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_dev_preview_bridge.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_file_path_resolver.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tap_action_handler.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/empty_terminal_state.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_dev_preview_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_float_route.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_image_markup_page.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_inline_comments.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_pane.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_recovery_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_upload_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_viewer_page.dart';
import 'package:vt/vt.dart';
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
  final needsTrailingSpace = after.isEmpty || !RegExp(r'^\s').hasMatch(after);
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
    this.onBookmarkPreview,
    this.isPreviewBookmarked,
    this.previewBookmarkListenable,
    this.devPreviewBridgeFactory,
    this.blockedTargets,
    this.onSelectBlockedTarget,
    this.nextBlockedPillDuration = const Duration(seconds: 7),
    this.screenshotEvents,
    this.captureScreenshotOverride,
    this.recentScreenshotTtl = const Duration(seconds: 30),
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

  /// Bookmarks or unbookmarks a Dev Preview URL in the unified Browser list.
  final void Function(String url, {String? title})? onBookmarkPreview;

  /// Returns whether a Dev Preview URL is currently bookmarked.
  final bool Function(String url)? isPreviewBookmarked;

  /// Notifies when bookmark state changes so an open Dev Preview updates its
  /// star icon reactively.
  final Listenable? previewBookmarkListenable;

  /// Optional factory that creates a live WebView bridge for the in-terminal
  /// Dev Preview overlay. When null, loopback links open in [onOpenBrowserUrl].
  final TerminalDevPreviewBridgeFactory? devPreviewBridgeFactory;

  /// Ordered list of other `blocked` agents in the room (excluding the
  /// currently viewed `(node, tab)`), surfaced as a floating "Next blocked"
  /// pill above the keyboard/keypad while blocked and right after unblocking.
  final ValueListenable<List<BlockedAgentTarget>>? blockedTargets;

  /// Jumps directly to a blocked agent target (same-node tab or cross-node).
  final ValueChanged<BlockedAgentTarget>? onSelectBlockedTarget;

  /// Auto-dismiss timeout for the post-unblock "Next blocked" pill.
  final Duration nextBlockedPillDuration;

  /// Optional OS screenshot event stream; when an event arrives while this page
  /// is mounted, a PNG snapshot is cached for [recentScreenshotTtl] so the
  /// keyboard bar's upload keycap becomes screenshot-aware.
  final Stream<void>? screenshotEvents;

  /// Optional PNG capture override for deterministic widget tests.
  final Future<Uint8List?> Function()? captureScreenshotOverride;

  /// How long a captured screenshot remains armed on the upload keycap.
  final Duration recentScreenshotTtl;

  static const Key tuiCommentPopoverKey = Key(
    'terminal_tui_inline_comment_popover',
  );
  static const Key tuiCommentInputKey = Key(
    'terminal_tui_inline_comment_input',
  );
  static const Key tuiCommentSubmitKey = Key(
    'terminal_tui_inline_comment_submit',
  );
  static const Key tuiCommentSendButtonKey = Key(
    'terminal_tui_inline_comment_send',
  );
  static const Key tuiCommentsTrayKey = Key('terminal_tui_comments_tray');
  static const Key tuiCommentsTraySendButtonKey = Key(
    'terminal_tui_comments_tray_send',
  );
  static const Key tuiCommentsTrayClearButtonKey = Key(
    'terminal_tui_comments_tray_clear',
  );
  static const Key tuiCommentsSummaryFieldKey = Key(
    'terminal_tui_comments_summary',
  );

  static Key tuiCommentRemoveKeyFor(String id) =>
      Key('terminal_tui_comment_remove_$id');

  static Key tuiCommentEditKeyFor(String id) =>
      Key('terminal_tui_comment_edit_$id');

  @override
  State<TerminalPage> createState() => _TerminalPageState();
}

class _TerminalPageState extends State<TerminalPage>
    with WidgetsBindingObserver {
  final _focusNode = FocusNode();
  final _composeController = TextEditingController();
  final ScrollController _terminalScrollController = ScrollController();
  final ValueNotifier<int> _scrollToBottomSignal = ValueNotifier<int>(0);
  final GlobalKey _screenshotBoundaryKey = GlobalKey();
  late final TerminalComposeDraftBinder _draftBinder;
  StreamSubscription<void>? _screenshotSub;
  Timer? _recentScreenshotTimer;
  Uint8List? _recentScreenshotBytes;
  bool _capturingScreenshot = false;
  bool _uploadingPastedText = false;
  TerminalSessionController? _focusedSession;
  String? _lastScopeKey;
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
  bool _wasActiveTabBlocked = false;
  // Last (nodeId, cwd) recorded into recent folders, so 3s state polls don't
  // redundantly re-run persistence.
  String? _lastRecordedFolderKey;
  // Monotonic counter incremented on every terminal tap and session/tab switch
  // so stale in-flight SFTP stat lookups are discarded.
  int _tapResolutionGeneration = 0;
  bool _showNextBlockedPill = false;
  Timer? _nextBlockedPillTimer;
  String? _dismissedWhileBlockedScopeKey;
  bool _lastKeyboardUp = false;
  bool _isSyncingDraft = false;
  String _lastComposeText = '';
  late Listenable _paneListenable;
  String? _devPreviewNodeId;
  String? _devPreviewFloatingItemId;
  ValueNotifier<TerminalDevPreviewSession>? _devPreviewSessionNotifier;
  TerminalDevPreviewWebViewBridge? _devPreviewBridge;
  bool _devPreviewRouteOpen = false;
  MaterialPageRoute<bool>? _devPreviewRoute;
  bool _minimizingDevPreview = false;
  bool _sendingDevPreviewComments = false;
  final Map<String, List<TerminalInlineComment>> _tuiCommentsByScope =
      <String, List<TerminalInlineComment>>{};
  int _nextTuiCommentSeq = 1;
  TerminalInlineCommentDraft? _activeTuiCommentDraft;
  final TextEditingController _tuiCommentController = TextEditingController();
  bool _tuiCommentsTrayOpen = false;

  TerminalDevPreviewSession? get _devPreviewSession =>
      _devPreviewSessionNotifier?.value;

  List<BlockedAgentTarget> get _currentBlockedTargets =>
      widget.blockedTargets?.value ?? const <BlockedAgentTarget>[];

  Listenable _buildPaneListenable() {
    final targets = widget.blockedTargets;
    if (targets == null) {
      return widget.workspace;
    }
    return Listenable.merge([widget.workspace, targets]);
  }

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    _paneListenable = _buildPaneListenable();
    _draftBinder = TerminalComposeDraftBinder(
      composeController: _composeController,
      isMounted: () => mounted,
      initialStore: widget.draftStore,
    );
    unawaited(WakelockPlus.enable());
    _focusNode.addListener(_handleFocusNodeChanged);
    _composeController.addListener(_handleComposeControllerChanged);
    widget.workspace.addListener(_handleWorkspaceChanged);
    widget.blockedTargets?.addListener(_handleBlockedTargetsChanged);
    final initialActive = widget.workspace.activeSession;
    _wasActiveTabBlocked = initialActive?.isActiveTabBlocked ?? false;
    _lastScopeKey = initialActive == null
        ? null
        : TerminalComposeDraftBinder.scopeKeyOf(initialActive);
    _isSyncingDraft = true;
    try {
      _draftBinder.initialize(initialActive);
    } finally {
      _isSyncingDraft = false;
      _lastComposeText = _composeController.text;
    }
    _syncScreenshotSubscription();
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted) return;
      final active = widget.workspace.activeSession;
      _focusedSession = active;
      _focusedSession?.notifyFocus();
      _lastScopeKey = active == null
          ? null
          : TerminalComposeDraftBinder.scopeKeyOf(active);
      _isSyncingDraft = true;
      try {
        _draftBinder.ensureInitializedFor(active);
      } finally {
        _isSyncingDraft = false;
        _lastComposeText = _composeController.text;
      }
      if (active != null && _takePendingSnapToBottom(active)) {
        _snapTerminalToBottom();
      }
      final blocked = active?.isActiveTabBlocked ?? false;
      _wasActiveTabBlocked = blocked;
      if (blocked) {
        _dismissKeyboard();
      } else {
        _focusTerminalIfDirect();
      }
    });
  }

  @override
  void didUpdateWidget(covariant TerminalPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.workspace != widget.workspace) {
      oldWidget.workspace.removeListener(_handleWorkspaceChanged);
      widget.workspace.addListener(_handleWorkspaceChanged);
      _paneListenable = _buildPaneListenable();
      _handleWorkspaceChanged();
    }
    if (oldWidget.blockedTargets != widget.blockedTargets) {
      oldWidget.blockedTargets?.removeListener(_handleBlockedTargetsChanged);
      widget.blockedTargets?.addListener(_handleBlockedTargetsChanged);
      _paneListenable = _buildPaneListenable();
      if (_showNextBlockedPill && _currentBlockedTargets.isEmpty) {
        _dismissNextBlockedPill();
      }
    }
    if (oldWidget.draftStore != widget.draftStore) {
      _draftBinder.replaceStore(widget.draftStore);
    }
    if (oldWidget.screenshotEvents != widget.screenshotEvents) {
      _syncScreenshotSubscription();
    }
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    switch (state) {
      case AppLifecycleState.inactive:
      case AppLifecycleState.paused:
      case AppLifecycleState.hidden:
      case AppLifecycleState.detached:
        _draftBinder.flush();
      case AppLifecycleState.resumed:
        break;
    }
  }

  @override
  void dispose() {
    _releaseDevPreviewBridge();
    _devPreviewSessionNotifier?.dispose();
    _devPreviewSessionNotifier = null;
    _devPreviewNodeId = null;
    _devPreviewFloatingItemId = null;
    _recentScreenshotTimer?.cancel();
    unawaited(_screenshotSub?.cancel());
    WidgetsBinding.instance.removeObserver(this);
    unawaited(WakelockPlus.disable());
    _nextBlockedPillTimer?.cancel();
    _nextBlockedPillTimer = null;
    _focusNode.removeListener(_handleFocusNodeChanged);
    _composeController.removeListener(_handleComposeControllerChanged);
    widget.workspace.removeListener(_handleWorkspaceChanged);
    widget.blockedTargets?.removeListener(_handleBlockedTargetsChanged);
    _draftBinder.dispose();
    _focusedSession?.notifyBlur();
    _scrollToBottomSignal.dispose();
    _terminalScrollController.dispose();
    _composeController.dispose();
    _tuiCommentController.dispose();
    _focusNode.dispose();
    super.dispose();
  }

  void _handleFocusNodeChanged() {
    if (_focusNode.hasFocus) {
      widget.workspace.activeSession?.notifyFocus(force: true);
      if (_showNextBlockedPill) {
        _dismissNextBlockedPill();
      }
    }
  }

  void _handleComposeControllerChanged() {
    final text = _composeController.text;
    final changed = text != _lastComposeText;
    _lastComposeText = text;
    if (changed &&
        !_isSyncingDraft &&
        _showNextBlockedPill &&
        text.isNotEmpty) {
      _dismissNextBlockedPill();
    }
  }

  void _handleBlockedTargetsChanged() {
    if (_showNextBlockedPill && _currentBlockedTargets.isEmpty) {
      _dismissNextBlockedPill();
    }
  }

  void _showPostUnblockPill() {
    _nextBlockedPillTimer?.cancel();
    _nextBlockedPillTimer = Timer(
      widget.nextBlockedPillDuration,
      _dismissNextBlockedPill,
    );
    if (!_showNextBlockedPill && mounted) {
      setState(() => _showNextBlockedPill = true);
    }
  }

  void _dismissNextBlockedPill() {
    _nextBlockedPillTimer?.cancel();
    _nextBlockedPillTimer = null;
    if (_showNextBlockedPill && mounted) {
      setState(() => _showNextBlockedPill = false);
    } else {
      _showNextBlockedPill = false;
    }
  }

  void _handleDismissNextBlockedPill() {
    final active = widget.workspace.activeSession;
    final dismissForBlockedScope = active != null && active.isActiveTabBlocked
        ? TerminalComposeDraftBinder.scopeKeyOf(active)
        : null;
    _nextBlockedPillTimer?.cancel();
    _nextBlockedPillTimer = null;
    if (mounted) {
      setState(() {
        _showNextBlockedPill = false;
        if (dismissForBlockedScope != null) {
          _dismissedWhileBlockedScopeKey = dismissForBlockedScope;
        }
      });
    } else {
      _showNextBlockedPill = false;
      if (dismissForBlockedScope != null) {
        _dismissedWhileBlockedScopeKey = dismissForBlockedScope;
      }
    }
  }

  void _handleSelectBlockedTarget(BlockedAgentTarget target) {
    _dismissedWhileBlockedScopeKey = null;
    _dismissNextBlockedPill();
    widget.onSelectBlockedTarget?.call(target);
  }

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
      _dismissedWhileBlockedScopeKey = null;
      _dismissNextBlockedPill();
      _wasActiveTabBlocked = false;
      _tuiCommentsTrayOpen = false;
      _activeTuiCommentDraft = null;
      _draftBinder.clearActiveScope();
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
    final scopeKey = TerminalComposeDraftBinder.scopeKeyOf(active);
    if (_allowInputLineWhileBlocked &&
        (!blocked || scopeKey != _blockedScopeKey)) {
      setState(() {
        _allowInputLineWhileBlocked = false;
        _blockedScopeKey = null;
      });
    }
    _isSyncingDraft = true;
    try {
      _draftBinder.syncScope(active);
    } finally {
      _isSyncingDraft = false;
      _lastComposeText = _composeController.text;
    }
    final scopeChanged = _lastScopeKey != null && scopeKey != _lastScopeKey;
    final sessionChanged =
        _focusedSession != null && !identical(active, _focusedSession);
    final wasBlocked = _wasActiveTabBlocked;
    _lastScopeKey = scopeKey;
    if (scopeChanged || active != _focusedSession) {
      _tapResolutionGeneration += 1;
      if (_tuiCommentsTrayOpen || _activeTuiCommentDraft != null) {
        setState(() {
          _tuiCommentsTrayOpen = false;
          _activeTuiCommentDraft = null;
          _tuiCommentController.clear();
        });
      }
    }
    if (scopeChanged || sessionChanged || !blocked) {
      _dismissedWhileBlockedScopeKey = null;
    }
    if (scopeChanged ||
        sessionChanged ||
        blocked ||
        active.isSwitchingTab ||
        !active.isConnected) {
      _dismissNextBlockedPill();
    } else if (wasBlocked &&
        !blocked &&
        active.isConnected &&
        !_lastKeyboardUp &&
        _currentBlockedTargets.isNotEmpty &&
        widget.onSelectBlockedTarget != null) {
      _showPostUnblockPill();
    }
    final snapRequested = _takePendingSnapToBottom(active);
    final shouldDismissForBlocked =
        blocked &&
        (!wasBlocked ||
            scopeChanged ||
            active != _focusedSession ||
            snapRequested);
    _wasActiveTabBlocked = blocked;
    if (shouldDismissForBlocked) {
      _dismissKeyboard();
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted &&
            (widget.workspace.activeSession?.isActiveTabBlocked ?? false)) {
          _dismissKeyboard();
        }
      });
    }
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

  Future<void> _handleTerminalUrlTap(String rawUrl) {
    _tapResolutionGeneration += 1;
    return handleTerminalUrlTap(
      context: context,
      rawUrl: rawUrl,
      nodeName: widget.workspace.activeSession?.host.name ?? '',
      onOpenBrowserUrl: widget.onOpenBrowserUrl,
      onOpenDevPreview: widget.devPreviewBridgeFactory == null
          ? null
          : _openDevPreview,
    );
  }

  void _invalidateTapResolution() {
    _tapResolutionGeneration += 1;
  }

  bool _isBridgeFloated(
    TerminalDevPreviewWebViewBridge bridge,
    String? nodeId,
  ) {
    if (nodeId == null) {
      return false;
    }
    final items = widget.workspace.floatingWindows.itemsForNode(nodeId);
    final tabId = bridge.tabId;
    if (tabId != null) {
      return items.any(
        (item) => item.isDevPreview && item.browserTabId == tabId,
      );
    }
    final itemId = _devPreviewFloatingItemId;
    return itemId != null && items.any((item) => item.id == itemId);
  }

  TerminalFloatingItem? _activeFloatedPreview(String nodeId) {
    final items = widget.workspace.floatingWindows.itemsForNode(nodeId);
    final tabId = _devPreviewBridge?.tabId;
    if (tabId != null) {
      for (final item in items) {
        if (item.isDevPreview && item.browserTabId == tabId) {
          return item;
        }
      }
    }
    final itemId = _devPreviewFloatingItemId;
    if (itemId != null) {
      for (final item in items) {
        if (item.isDevPreview && item.id == itemId) {
          return item;
        }
      }
    }
    return null;
  }

  List<TerminalDevPreviewComment> _previewCommentsFromFloating(
    List<TerminalInlineComment> comments,
  ) {
    return comments
        .map(
          (comment) => TerminalDevPreviewComment(
            id: comment.id,
            selectedText: comment.targetLabel,
            selector: comment.anchor,
            comment: comment.comment,
            targetKind: switch (comment.kind) {
              TerminalInlineCommentKind.text =>
                TerminalDevPreviewCommentTargetKind.text,
              TerminalInlineCommentKind.element =>
                TerminalDevPreviewCommentTargetKind.element,
              TerminalInlineCommentKind.screenshot =>
                TerminalDevPreviewCommentTargetKind.screenshot,
              TerminalInlineCommentKind.line ||
              TerminalInlineCommentKind.hunk ||
              TerminalInlineCommentKind.quote =>
                TerminalDevPreviewCommentTargetKind.text,
            },
          ),
        )
        .toList(growable: false);
  }

  void _releaseDevPreviewBridge({bool forceClose = false}) {
    final bridge = _devPreviewBridge;
    _devPreviewBridge = null;
    if (bridge == null) {
      return;
    }
    if (!forceClose && _isBridgeFloated(bridge, _devPreviewNodeId)) {
      unawaited(bridge.dispose());
    } else {
      unawaited(bridge.close());
    }
  }

  void _openDevPreview(
    String resolvedUrl, {
    String? floatingItemId,
    String? browserTabId,
  }) {
    final activeSession = widget.workspace.activeSession;
    final factory = widget.devPreviewBridgeFactory;
    if (activeSession == null || factory == null || _devPreviewRouteOpen) {
      return;
    }
    final parsed = TerminalDevPreviewSession.fromUrl(
      resolvedUrl,
      fallbackNodeName: activeSession.host.name,
    );
    if (parsed == null) {
      widget.onOpenBrowserUrl?.call(resolvedUrl);
      return;
    }
    final nodeId = activeSession.host.id;
    final fallbackName = activeSession.host.name;
    final existingFloating = floatingItemId != null
        ? widget.workspace.floatingWindows.findItem(nodeId, floatingItemId)
        : widget.workspace.floatingWindows.findItem(
            nodeId,
            TerminalFloatingItem.idForDevPreview(parsed.hostLabel),
          );
    final targetTabId = browserTabId ?? existingFloating?.browserTabId;
    final matchesCurrent =
        _devPreviewNodeId == nodeId &&
        _devPreviewBridge != null &&
        _devPreviewSessionNotifier != null &&
        (targetTabId != null
            ? _devPreviewBridge!.tabId == targetTabId
            : (_devPreviewFloatingItemId == null &&
                  _devPreviewSession?.url == parsed.url));
    if (matchesCurrent) {
      _devPreviewSessionNotifier!.value = _devPreviewSession!.copyWith(
        nodeName: parsed.nodeName,
        port: parsed.port,
        path: parsed.path,
        scheme: parsed.scheme,
      );
      unawaited(_pushDevPreviewRoute());
      return;
    }
    _releaseDevPreviewBridge();
    _devPreviewSessionNotifier?.dispose();
    final bridge = factory(
      initialUrl: resolvedUrl,
      onUrlChanged: (nextUrl) =>
          _handleDevPreviewUrlChanged(nodeId, fallbackName, nextUrl),
      tabId: targetTabId,
    );
    final initialSession = existingFloating == null
        ? parsed
        : parsed.copyWith(
            hmrConnected: existingFloating.hmrConnected,
            comments: _previewCommentsFromFloating(existingFloating.comments),
          );
    _devPreviewNodeId = nodeId;
    _devPreviewFloatingItemId = existingFloating?.id;
    _devPreviewSessionNotifier = ValueNotifier<TerminalDevPreviewSession>(
      initialSession,
    );
    _devPreviewBridge = bridge;
    unawaited(_pushDevPreviewRoute());
  }

  Future<void> _pushDevPreviewRoute() async {
    final notifier = _devPreviewSessionNotifier;
    if (notifier == null || _devPreviewRouteOpen || !mounted) {
      return;
    }
    _devPreviewRouteOpen = true;
    final minimized = await showTerminalDevPreview(
      context: context,
      sessionListenable: notifier,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      bridge: _devPreviewBridge,
      onBookmark: widget.onBookmarkPreview == null
          ? null
          : () {
              final session = _devPreviewSession;
              if (session != null) {
                widget.onBookmarkPreview!(
                  session.url,
                  title: '${session.nodeName}:${session.port}',
                );
              }
            },
      isBookmarked: widget.isPreviewBookmarked,
      bookmarkStateListenable: widget.previewBookmarkListenable,
      onFloat: () => unawaited(_minimizeDevPreview()),
      onCaptureScreenshot: _captureDevPreviewScreenshot,
      onSendComments: _sendDevPreviewComments,
      onCommentsChanged: _handleDevPreviewCommentsChanged,
      onNavigateUrl: (nextUrl) {
        final nodeId = _devPreviewNodeId;
        final fallbackName =
            widget.workspace.activeSession?.host.name ??
            _devPreviewSession?.nodeName ??
            '';
        if (nodeId != null) {
          _handleDevPreviewUrlChanged(nodeId, fallbackName, nextUrl);
        }
      },
      onRouteCreated: (route) => _devPreviewRoute = route,
      floatTargetAlignment: _floatingTargetAlignment,
    );
    _devPreviewRoute = null;
    _devPreviewRouteOpen = false;
    if (!mounted) {
      return;
    }
    if (minimized) {
      _focusTerminalIfDirect();
    } else {
      final nodeId = _devPreviewNodeId;
      final floatedPreview = nodeId == null
          ? null
          : _activeFloatedPreview(nodeId);
      if (floatedPreview != null) {
        final latest = _devPreviewSession;
        if (latest != null) {
          final nextId = TerminalFloatingItem.idForDevPreview(latest.hostLabel);
          final nextTitle = ':${latest.port} · ${latest.nodeName}';
          final nextComments = latest.comments
              .map((c) => c.toInlineComment())
              .toList(growable: false);
          final nextTabId =
              _devPreviewBridge?.tabId ?? floatedPreview.browserTabId;
          final commentsChanged = !_inlineCommentsEqual(
            floatedPreview.comments,
            nextComments,
          );
          if (floatedPreview.id != nextId ||
              floatedPreview.previewUrl != latest.url ||
              floatedPreview.browserTabId != nextTabId ||
              floatedPreview.title != nextTitle ||
              floatedPreview.subtitle != latest.url ||
              floatedPreview.hmrConnected != latest.hmrConnected ||
              commentsChanged) {
            if (floatedPreview.id != nextId) {
              widget.workspace.floatingWindows.removeItem(
                nodeId!,
                floatedPreview.id,
                notifyEviction: false,
              );
            }
            widget.workspace.floatingWindows.floatItem(
              floatedPreview.copyWith(
                id: nextId,
                path: latest.url,
                title: nextTitle,
                subtitle: latest.url,
                previewUrl: latest.url,
                browserTabId: nextTabId,
                hmrConnected: latest.hmrConnected,
                comments: nextComments,
              ),
            );
            _devPreviewFloatingItemId = nextId;
          }
        }
        widget.workspace.floatingWindows.setTucked(true);
        _focusTerminalIfDirect();
      } else {
        _closeDevPreview(removeFloatingItem: false);
      }
    }
  }

  void _handleDevPreviewUrlChanged(
    String nodeId,
    String fallbackNodeName,
    String nextUrl,
  ) {
    final notifier = _devPreviewSessionNotifier;
    if (!mounted || _devPreviewNodeId != nodeId || notifier == null) {
      return;
    }
    final updated = TerminalDevPreviewSession.fromUrl(
      nextUrl,
      fallbackNodeName: fallbackNodeName,
    );
    if (updated == null) {
      return;
    }
    notifier.value = notifier.value.copyWith(
      nodeName: updated.nodeName,
      port: updated.port,
      path: updated.path,
      scheme: updated.scheme,
    );
  }

  bool _inlineCommentsEqual(
    List<TerminalInlineComment> a,
    List<TerminalInlineComment> b,
  ) {
    if (a.length != b.length) {
      return false;
    }
    for (var i = 0; i < a.length; i++) {
      if (a[i].id != b[i].id || a[i].comment != b[i].comment) {
        return false;
      }
    }
    return true;
  }

  void _syncFloatingItemComments(
    String nodeId,
    String itemId,
    List<TerminalInlineComment> comments,
  ) {
    final existing = widget.workspace.floatingWindows.findItem(nodeId, itemId);
    if (existing == null) {
      return;
    }
    widget.workspace.floatingWindows.floatItem(
      existing.copyWith(
        comments: List<TerminalInlineComment>.unmodifiable(comments),
      ),
    );
  }

  void _handleDevPreviewCommentsChanged(
    List<TerminalDevPreviewComment> comments,
  ) {
    final notifier = _devPreviewSessionNotifier;
    if (notifier == null) {
      return;
    }
    final nextComments = List<TerminalDevPreviewComment>.unmodifiable(comments);
    notifier.value = notifier.value.copyWith(comments: nextComments);
    final nodeId = _devPreviewNodeId;
    if (nodeId != null) {
      final floatedPreview = _activeFloatedPreview(nodeId);
      if (floatedPreview != null) {
        widget.workspace.floatingWindows.floatItem(
          floatedPreview.copyWith(
            comments: nextComments
                .map((c) => c.toInlineComment())
                .toList(growable: false),
          ),
        );
      }
    }
  }

  Future<void> _minimizeDevPreview() async {
    if (_minimizingDevPreview) {
      return;
    }
    final session = _devPreviewSession;
    final nodeId = _devPreviewNodeId;
    if (session == null || nodeId == null) {
      return;
    }
    _minimizingDevPreview = true;
    try {
      Uint8List? snapshot;
      try {
        snapshot = await _devPreviewBridge?.takeSnapshot();
      } catch (_) {
        snapshot = null;
      }
      if (!mounted ||
          _devPreviewSession == null ||
          _devPreviewNodeId != nodeId) {
        return;
      }
      final latest = _devPreviewSession!;
      final nextId = TerminalFloatingItem.idForDevPreview(latest.hostLabel);
      final previousFloatingId = _devPreviewFloatingItemId;
      if (previousFloatingId != null && previousFloatingId != nextId) {
        widget.workspace.floatingWindows.removeItem(
          nodeId,
          previousFloatingId,
          notifyEviction: false,
        );
      }
      widget.workspace.floatingWindows.floatItem(
        TerminalFloatingItem(
          id: nextId,
          nodeId: nodeId,
          path: latest.url,
          title: ':${latest.port} · ${latest.nodeName}',
          subtitle: latest.url,
          floatedAt: DateTime.now(),
          kind: TerminalFloatingItemKind.devPreview,
          previewUrl: latest.url,
          browserTabId: _devPreviewBridge?.tabId,
          hmrConnected: latest.hmrConnected,
          cachedImageBytes: snapshot,
          comments: latest.comments
              .map((comment) => comment.toInlineComment())
              .toList(growable: false),
        ),
      );
      _devPreviewFloatingItemId = nextId;
      final route = _devPreviewRoute;
      if (_devPreviewRouteOpen && route != null && route.isCurrent && mounted) {
        if (route is TerminalFloatablePageRoute<bool>) {
          route.markPopAsFloat();
        }
        Navigator.of(context).pop(true);
      } else {
        _focusTerminalIfDirect();
      }
    } finally {
      _minimizingDevPreview = false;
    }
  }

  void _closeDevPreview({bool removeFloatingItem = true}) {
    final nodeId = _devPreviewNodeId;
    if (removeFloatingItem && nodeId != null) {
      final floated = _activeFloatedPreview(nodeId);
      if (floated != null) {
        widget.workspace.floatingWindows.removeItem(nodeId, floated.id);
      }
    }
    _releaseDevPreviewBridge(forceClose: true);
    _devPreviewSessionNotifier?.dispose();
    _devPreviewNodeId = null;
    _devPreviewFloatingItemId = null;
    _devPreviewSessionNotifier = null;
    if (mounted) {
      _focusTerminalIfDirect();
    }
  }

  Future<TerminalDevPreviewComment?> _captureDevPreviewScreenshot() async {
    final session = _devPreviewSession;
    if (session == null || !mounted) {
      return null;
    }
    Uint8List? rawBytes;
    try {
      rawBytes = await _devPreviewBridge?.takeSnapshot();
    } catch (_) {
      rawBytes = null;
    }
    rawBytes ??= await (widget.captureScreenshotOverride != null
        ? widget.captureScreenshotOverride!()
        : _captureBoundaryPng());
    if (!mounted) {
      return null;
    }
    if (rawBytes == null || rawBytes.isEmpty) {
      showTunnToast(context, 'Could not capture preview screenshot');
      return null;
    }
    final result = await showTerminalImageMarkupPage(
      context: context,
      imageBytes: rawBytes,
      palette: widget.themeController.palette,
      confirmLabel: 'Add to comments',
    );
    final pngBytes = result?.pngBytes;
    if (!mounted || pngBytes == null || pngBytes.isEmpty) {
      return null;
    }
    return TerminalDevPreviewComment(
      id: 'shot-${DateTime.now().microsecondsSinceEpoch}',
      targetKind: TerminalDevPreviewCommentTargetKind.screenshot,
      selectedText: 'Annotated screenshot',
      selector: session.path,
      comment: 'Annotated viewport screenshot',
      screenshotBytes: pngBytes,
    );
  }

  Future<bool> _sendDevPreviewComments(
    List<TerminalDevPreviewComment> comments, {
    String? summary,
  }) async {
    if (_sendingDevPreviewComments) {
      return false;
    }
    final session = _devPreviewSession;
    final activeSession = widget.workspace.activeSession;
    if (session == null || activeSession == null || comments.isEmpty) {
      return false;
    }
    _sendingDevPreviewComments = true;
    try {
      final screenshotComments = comments
          .where(
            (item) =>
                item.screenshotBytes != null &&
                item.screenshotBytes!.isNotEmpty,
          )
          .toList();
      final uploadedPaths = <String, String>{};
      if (screenshotComments.isNotEmpty) {
        final uploadFiles = <SftpUploadFile>[
          for (final item in screenshotComments)
            SftpUploadFile(
              source: () => Stream<List<int>>.value(item.screenshotBytes!),
              name: _screenshotFileName(),
              size: item.screenshotBytes!.length,
            ),
        ];
        final uploader = TerminalUploadController(
          host: activeSession.host,
          repository: widget.sftpRepository,
        );
        try {
          uploader.prepare(uploadFiles);
          await uploader.uploadAll();
          for (var i = 0; i < screenshotComments.length; i++) {
            final uploaded = uploader.items[i];
            final remotePath = uploaded.remotePath;
            if (uploaded.done && remotePath != null && remotePath.isNotEmpty) {
              uploadedPaths[screenshotComments[i].id] = remotePath;
            }
          }
          if (uploader.phase == TerminalUploadPhase.failed ||
              uploadedPaths.length != screenshotComments.length) {
            if (mounted) {
              showTunnToast(
                context,
                uploader.error ?? 'Failed to upload annotated screenshot',
              );
            }
            return false;
          }
        } finally {
          uploader.dispose();
        }
      }
      if (!mounted) {
        return false;
      }
      final prompt = session
          .copyWith(comments: comments)
          .formatAgentCommentsPrompt(
            uploadedScreenshotPaths: uploadedPaths,
            summary: summary,
          );
      _handleDevPreviewCommentsChanged(const <TerminalDevPreviewComment>[]);
      await _minimizeDevPreview();
      if (!mounted) {
        return false;
      }
      _handleComposeSend(activeSession, prompt);
      showTunnToast(
        context,
        'Sent ${comments.length} comment${comments.length == 1 ? '' : 's'} to agent',
      );
      return true;
    } finally {
      _sendingDevPreviewComments = false;
    }
  }

  Future<PlainTextFilePathClaim> _claimPlainTextFilePathTap(
    TerminalSessionController session,
    TerminalFilePathTarget target,
  ) async {
    if (!session.isConnected) {
      return PlainTextFilePathClaim.superseded;
    }
    final generation = ++_tapResolutionGeneration;
    final ResolvedTerminalFile? resolved;
    try {
      resolved = await resolveTerminalFilePath(
        target: target,
        filesCache: session.filesCache,
        cwd: session.cwd,
      );
    } catch (_) {
      return PlainTextFilePathClaim.superseded;
    }
    if (!mounted ||
        generation != _tapResolutionGeneration ||
        widget.workspace.activeSession != session ||
        ModalRoute.of(context)?.isCurrent != true) {
      return PlainTextFilePathClaim.superseded;
    }
    if (resolved == null) {
      return PlainTextFilePathClaim.notAFile;
    }
    unawaited(_handleTerminalFilePathTap(session, target, resolved: resolved));
    return PlainTextFilePathClaim.claimed;
  }

  Future<void> _handleTerminalFilePathTap(
    TerminalSessionController session,
    TerminalFilePathTarget target, {
    ResolvedTerminalFile? resolved,
  }) {
    final generation = ++_tapResolutionGeneration;
    return handleTerminalFilePathTap(
      context: context,
      session: session,
      target: target,
      resolvedHint: resolved,
      isStillCurrent: () =>
          generation == _tapResolutionGeneration &&
          widget.workspace.activeSession == session,
      onOpenFilesPanel: _openFilesPanel,
      onOpenFileViewer: _openFileViewer,
    );
  }

  void _handleAutoResizeToggle() {
    final next = !widget.themeController.terminalAutoResize;
    widget.workspace.setAutoResize(next);
    unawaited(widget.themeController.setTerminalAutoResize(next));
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
        _blockedScopeKey = blocked && active != null
            ? TerminalComposeDraftBinder.scopeKeyOf(active)
            : null;
      });
      _dismissKeyboard();
    }
  }

  Future<List<SftpUploadFile>?> _pickUploadFiles() {
    final custom = widget.uploadFilePicker;
    if (custom != null) {
      return custom();
    }
    return pickDefaultTerminalUploadFiles();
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

  void _syncScreenshotSubscription() {
    unawaited(_screenshotSub?.cancel());
    _screenshotSub = null;
    final events = widget.screenshotEvents;
    if (events == null) {
      return;
    }
    _screenshotSub = events.listen(
      (_) => unawaited(_handleScreenshotEvent()),
      onError: (Object _) {},
    );
  }

  bool get _isTopRoute {
    final route = ModalRoute.of(context);
    return route == null || route.isCurrent;
  }

  Future<void> _handleScreenshotEvent() async {
    if (!mounted ||
        _capturingScreenshot ||
        !_isTopRoute ||
        widget.workspace.activeSession == null) {
      return;
    }
    _capturingScreenshot = true;
    try {
      final pngBytes = await _captureScreenPng();
      if (!mounted || !_isTopRoute || pngBytes == null || pngBytes.isEmpty) {
        return;
      }
      _recentScreenshotTimer?.cancel();
      setState(() {
        _recentScreenshotBytes = pngBytes;
      });
      _recentScreenshotTimer = Timer(
        widget.recentScreenshotTtl,
        _clearRecentScreenshot,
      );
    } finally {
      _capturingScreenshot = false;
    }
  }

  void _clearRecentScreenshot() {
    _recentScreenshotTimer?.cancel();
    _recentScreenshotTimer = null;
    if (_recentScreenshotBytes != null && mounted) {
      setState(() {
        _recentScreenshotBytes = null;
      });
    } else {
      _recentScreenshotBytes = null;
    }
  }

  Future<Uint8List?> _captureScreenPng() async {
    final override = widget.captureScreenshotOverride;
    if (override != null) {
      return override();
    }
    if (_devPreviewSession != null &&
        _devPreviewRouteOpen &&
        _devPreviewBridge != null &&
        _devPreviewNodeId == widget.workspace.activeSession?.host.id) {
      try {
        final snapshot = await _devPreviewBridge!.takeSnapshot();
        if (snapshot != null && snapshot.isNotEmpty) {
          return snapshot;
        }
      } catch (_) {
        // Fall through to RepaintBoundary capture.
      }
    }
    return _captureBoundaryPng();
  }

  Future<Uint8List?> _captureBoundaryPng() async {
    final boundaryContext = _screenshotBoundaryKey.currentContext;
    if (boundaryContext == null) {
      return null;
    }
    final renderObject = boundaryContext.findRenderObject();
    if (renderObject is! RenderRepaintBoundary) {
      return null;
    }
    if (!renderObject.hasSize || renderObject.size.isEmpty) {
      return null;
    }
    if (renderObject.debugNeedsPaint) {
      await WidgetsBinding.instance.endOfFrame;
      if (!mounted) {
        return null;
      }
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

  String _pasteTextFileName() {
    final now = DateTime.now();
    String two(int value) => value.toString().padLeft(2, '0');
    final stamp =
        '${now.year}${two(now.month)}${two(now.day)}-'
        '${two(now.hour)}${two(now.minute)}${two(now.second)}';
    return 'paste-$stamp.txt';
  }

  String _screenshotFileName({String? uri}) {
    if (uri != null && uri.isNotEmpty) {
      final parsed = Uri.tryParse(uri);
      final segment = (parsed != null && parsed.pathSegments.isNotEmpty)
          ? parsed.pathSegments.last
          : uri.split('/').last;
      if (segment.isNotEmpty && segment != '.' && segment != '..') {
        return _ensurePngExtension(segment);
      }
    }
    final now = DateTime.now();
    String two(int value) => value.toString().padLeft(2, '0');
    final stamp =
        '${now.year}${two(now.month)}${two(now.day)}-'
        '${two(now.hour)}${two(now.minute)}${two(now.second)}';
    return 'screenshot-$stamp.png';
  }

  String _ensurePngExtension(String name) {
    final lower = name.toLowerCase();
    if (lower.endsWith('.png')) {
      return name;
    }
    final dot = name.lastIndexOf('.');
    if (dot > 0) {
      return '${name.substring(0, dot)}.png';
    }
    return '$name.png';
  }

  Future<Uint8List> _readUploadFileBytes(SftpUploadFile file) async {
    final builder = BytesBuilder(copy: false);
    await for (final chunk in file.openRead()) {
      builder.add(chunk);
    }
    return builder.takeBytes();
  }

  Future<void> _uploadFiles(
    TerminalSessionController session,
    List<SftpUploadFile> files, {
    ValueChanged<String>? onInsert,
    bool focusTerminalAfter = true,
  }) async {
    if (!mounted || files.isEmpty) {
      return;
    }
    final controller = TerminalUploadController(
      host: session.host,
      repository: widget.sftpRepository,
    );
    controller.prepare(files);
    unawaited(controller.uploadAll());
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

  Future<void> _uploadMarkedUpBytes(
    TerminalSessionController session,
    Uint8List pngBytes, {
    required String fileName,
    ValueChanged<String>? onInsert,
    bool focusTerminalAfter = true,
  }) async {
    final uploadFile = SftpUploadFile(
      source: () => Stream<List<int>>.value(pngBytes),
      name: fileName,
      size: pngBytes.length,
    );
    await _uploadFiles(
      session,
      <SftpUploadFile>[uploadFile],
      onInsert: onInsert,
      focusTerminalAfter: focusTerminalAfter,
    );
  }

  Future<void> _handleUploadTap(TerminalSessionController session) async {
    final recent = _recentScreenshotBytes;
    if (recent == null) {
      await _openUploadFlow(session);
      return;
    }
    _clearRecentScreenshot();
    _tapResolutionGeneration += 1;
    final result = await showTerminalImageMarkupPage(
      context: context,
      imageBytes: recent,
      palette: widget.themeController.palette,
      confirmLabel: 'Upload',
      showPickOther: true,
    );
    if (!mounted || result == null) {
      return;
    }
    if (result.pickOtherRequested) {
      await _openUploadFlow(session);
      return;
    }
    final pngBytes = result.pngBytes;
    if (pngBytes != null) {
      await _uploadMarkedUpBytes(
        session,
        pngBytes,
        fileName: _screenshotFileName(),
      );
    }
  }

  Future<void> _handleComposeLargeTextPasted(
    TerminalSessionController session,
    String text,
  ) async {
    if (!mounted || text.isEmpty || _uploadingPastedText) {
      return;
    }
    _uploadingPastedText = true;
    try {
      _tapResolutionGeneration += 1;
      final bytes = Uint8List.fromList(utf8.encode(text));
      final uploadFile = SftpUploadFile(
        source: () => Stream<List<int>>.value(bytes),
        name: _pasteTextFileName(),
        size: bytes.length,
      );
      await _uploadFiles(
        session,
        <SftpUploadFile>[uploadFile],
        focusTerminalAfter: false,
      );
    } finally {
      _uploadingPastedText = false;
    }
  }

  Future<void> _handleComposeImageInserted(
    TerminalSessionController session,
    Uint8List bytes,
    String mimeType,
    String? uri,
  ) async {
    if (!mounted || bytes.isEmpty) {
      return;
    }
    _tapResolutionGeneration += 1;
    final result = await showTerminalImageMarkupPage(
      context: context,
      imageBytes: bytes,
      palette: widget.themeController.palette,
      confirmLabel: 'Upload',
    );
    final pngBytes = result?.pngBytes;
    if (!mounted || pngBytes == null) {
      return;
    }
    await _uploadMarkedUpBytes(
      session,
      pngBytes,
      fileName: _screenshotFileName(uri: uri),
    );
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
    // Single image: open markup directly so the user can annotate or tap
    // Upload in one step without an intermediate pending/confirming sheet.
    if (files.length == 1 && isUploadImageFileName(files.first.name)) {
      final picked = files.first;
      Uint8List? bytes;
      try {
        bytes = await _readUploadFileBytes(picked);
      } catch (_) {
        bytes = null;
      }
      if (!mounted) {
        return;
      }
      if (bytes != null && bytes.isNotEmpty) {
        final result = await showTerminalImageMarkupPage(
          context: context,
          imageBytes: bytes,
          palette: widget.themeController.palette,
          confirmLabel: 'Upload',
        );
        final pngBytes = result?.pngBytes;
        if (!mounted || pngBytes == null) {
          return;
        }
        await _uploadMarkedUpBytes(
          session,
          pngBytes,
          fileName: _ensurePngExtension(picked.name),
          onInsert: onInsert,
          focusTerminalAfter: focusTerminalAfter,
        );
        return;
      }
    }
    // Multiple files or non-image: upload immediately (no confirming step).
    await _uploadFiles(
      session,
      files,
      onInsert: onInsert,
      focusTerminalAfter: focusTerminalAfter,
    );
  }

  Future<void> _openRecoverySheet(
    TerminalSessionController session,
    TerminalRecoveryMode mode,
  ) async {
    _tapResolutionGeneration += 1;
    await showTerminalRecoverySheet(
      context: context,
      session: session,
      mode: mode,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
    );
    _focusTerminalIfDirect();
  }

  Future<void> _openTabSelector(TerminalSessionController session) async {
    _tapResolutionGeneration += 1;
    final linkDown = session.tunnelRoute?.linkDown ?? false;
    if (!linkDown && (session.isCtrlDegraded || session.isUsingSnapshotTabs)) {
      await _openRecoverySheet(session, TerminalRecoveryMode.ctrlDegraded);
      return;
    }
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

  bool _sendViewerCommentsPrompt(
    TerminalSessionController session,
    String prompt,
    int commentCount, {
    bool clearDraft = true,
  }) {
    if (!mounted || prompt.trim().isEmpty) {
      return false;
    }
    _handleComposeSend(session, prompt, clearDraft: clearDraft);
    showTunnToast(
      context,
      'Sent $commentCount comment${commentCount == 1 ? '' : 's'} to agent',
    );
    return true;
  }

  List<TerminalInlineComment> _tuiCommentsForScope(String scopeKey) =>
      _tuiCommentsByScope[scopeKey] ?? const <TerminalInlineComment>[];

  void _openTuiCommentSelection(String selectedText) {
    final quote = selectedText.trim();
    if (quote.isEmpty) {
      return;
    }
    setState(() {
      _activeTuiCommentDraft = TerminalInlineCommentDraft(
        kind: TerminalInlineCommentKind.quote,
        targetLabel: compactTerminalInlineDraftLabel(quote),
        anchor: 'Terminal output',
        snippet: quote,
      );
      _tuiCommentsTrayOpen = false;
      _tuiCommentController.clear();
    });
  }

  void _openTuiCommentsTray() {
    final active = widget.workspace.activeSession;
    if (active == null) {
      return;
    }
    final scopeKey = TerminalComposeDraftBinder.scopeKeyOf(active);
    if (_tuiCommentsForScope(scopeKey).isEmpty) {
      return;
    }
    _dismissKeyboard();
    setState(() {
      _tuiCommentsTrayOpen = true;
      _activeTuiCommentDraft = null;
    });
  }

  void _closeTuiCommentsTray() {
    if (!_tuiCommentsTrayOpen) {
      return;
    }
    setState(() {
      _tuiCommentsTrayOpen = false;
    });
  }

  void _cancelTuiCommentDraft() {
    setState(() {
      _activeTuiCommentDraft = null;
      _tuiCommentController.clear();
    });
  }

  void _editTuiComment(TerminalInlineComment item) {
    setState(() {
      _activeTuiCommentDraft = TerminalInlineCommentDraft(
        kind: item.kind,
        targetLabel: item.targetLabel,
        anchor: item.anchor,
        initialText: item.comment,
        editingCommentId: item.id,
        snippet: item.snippet,
      );
      _tuiCommentsTrayOpen = false;
      _tuiCommentController
        ..text = item.comment
        ..selection = TextSelection.collapsed(offset: item.comment.length);
    });
  }

  void _removeTuiComment(String scopeKey, String id) {
    final existing = _tuiCommentsByScope[scopeKey];
    if (existing == null || existing.isEmpty) {
      return;
    }
    final updated = existing.where((item) => item.id != id).toList();
    setState(() {
      if (updated.isEmpty) {
        _tuiCommentsByScope.remove(scopeKey);
        _tuiCommentsTrayOpen = false;
      } else {
        _tuiCommentsByScope[scopeKey] = updated;
      }
    });
  }

  void _clearAllTuiComments(String scopeKey) {
    if (_tuiCommentsForScope(scopeKey).isEmpty) {
      return;
    }
    setState(() {
      _tuiCommentsByScope.remove(scopeKey);
      _tuiCommentsTrayOpen = false;
    });
  }

  void _commitTuiCommentDraft(
    TerminalSessionController session, {
    bool sendImmediately = false,
  }) {
    final draft = _activeTuiCommentDraft;
    if (draft == null) {
      return;
    }
    final scopeKey = TerminalComposeDraftBinder.scopeKeyOf(session);
    final trimmed = _tuiCommentController.text.trim();
    final editingId = draft.editingCommentId;

    if (sendImmediately && editingId == null) {
      setState(() {
        _activeTuiCommentDraft = null;
        _tuiCommentController.clear();
      });
      if (trimmed.isEmpty) {
        return;
      }
      final single = TerminalInlineComment(
        id: 'comment-${_nextTuiCommentSeq++}',
        kind: draft.kind,
        targetLabel: draft.targetLabel,
        anchor: draft.anchor,
        comment: trimmed,
        snippet: draft.snippet,
      );
      final prompt = formatTerminalOutputCommentsPrompt(
        comments: <TerminalInlineComment>[single],
      );
      _sendViewerCommentsPrompt(session, prompt, 1, clearDraft: false);
      return;
    }

    var shouldAutoOpenCompose = false;
    List<TerminalInlineComment>? toSend;
    setState(() {
      final current = List<TerminalInlineComment>.of(
        _tuiCommentsForScope(scopeKey),
      );
      if (trimmed.isNotEmpty) {
        if (editingId != null) {
          for (var i = 0; i < current.length; i++) {
            if (current[i].id == editingId) {
              current[i] = current[i].copyWith(comment: trimmed);
              break;
            }
          }
          _tuiCommentsByScope[scopeKey] = current;
        } else {
          current.add(
            TerminalInlineComment(
              id: 'comment-${_nextTuiCommentSeq++}',
              kind: draft.kind,
              targetLabel: draft.targetLabel,
              anchor: draft.anchor,
              comment: trimmed,
              snippet: draft.snippet,
            ),
          );
          _tuiCommentsByScope[scopeKey] = current;
          if (!_effectiveInputLineMode(session)) {
            final blocked = session.isActiveTabBlocked;
            _inputLineMode = true;
            _allowInputLineWhileBlocked = blocked;
            _blockedScopeKey = blocked ? scopeKey : null;
            shouldAutoOpenCompose = true;
          }
        }
      }
      _activeTuiCommentDraft = null;
      _tuiCommentController.clear();
      if (sendImmediately && current.isNotEmpty) {
        toSend = List<TerminalInlineComment>.unmodifiable(current);
      }
    });

    if (shouldAutoOpenCompose) {
      _dismissKeyboard();
    }
    if (toSend != null) {
      _sendQueuedTuiComments(session, scopeKey, payload: toSend);
    }
  }

  void _sendQueuedTuiComments(
    TerminalSessionController session,
    String scopeKey, {
    List<TerminalInlineComment>? payload,
  }) {
    final comments = payload ?? _tuiCommentsForScope(scopeKey);
    if (comments.isEmpty) {
      return;
    }
    final prompt = formatTerminalOutputCommentsPrompt(
      comments: comments,
      summary: _composeController.text,
    );
    final sent = _sendViewerCommentsPrompt(session, prompt, comments.length);
    if (sent) {
      setState(() {
        _tuiCommentsByScope.remove(scopeKey);
        _tuiCommentsTrayOpen = false;
        _activeTuiCommentDraft = null;
        _tuiCommentController.clear();
        _composeController.clear();
      });
    }
  }

  Alignment _floatingTargetAlignment() {
    final floating = widget.workspace.floatingWindows;
    return terminalFloatingTargetAlignment(
      floating.edge,
      floating.verticalFraction,
    );
  }

  Future<void> _openFilesPanel(
    TerminalSessionController session, {
    String? initialDirectory,
  }) async {
    _tapResolutionGeneration += 1;
    String? openTabDir;
    await showTerminalFilesPanel(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      initialDirectory: initialDirectory,
      onOpenLink:
          widget.onOpenBrowserUrl == null &&
              widget.devPreviewBridgeFactory == null
          ? null
          : _handleTerminalUrlTap,
      onOpenNewTabInDirectory: (dir) => openTabDir = dir,
      onInsertPath: (quoted) => _insertQuotedPaths(session, quoted),
      onSendComments: (prompt, count) =>
          _sendViewerCommentsPrompt(session, prompt, count),
      onCommentsChanged: (itemId, comments) =>
          _syncFloatingItemComments(session.host.id, itemId, comments),
      onFloatItem: widget.workspace.floatingWindows.floatItem,
      floatTargetAlignment: _floatingTargetAlignment,
    );
    if (openTabDir != null && mounted) {
      await _openNewTabInDirectory(session, openTabDir!);
      return;
    }
    _focusTerminalIfDirect();
  }

  Future<void> _openFileViewer(
    TerminalSessionController session,
    String path, {
    TerminalFloatingItem? initialFloatingItem,
  }) async {
    _tapResolutionGeneration += 1;
    await showTerminalFileViewer(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      path: path,
      initialFloatingItem: initialFloatingItem,
      onOpenLink:
          widget.onOpenBrowserUrl == null &&
              widget.devPreviewBridgeFactory == null
          ? null
          : _handleTerminalUrlTap,
      onInsertPath: (quoted) => _insertQuotedPaths(session, quoted),
      onSendComments: (prompt, count) =>
          _sendViewerCommentsPrompt(session, prompt, count),
      onCommentsChanged: (comments) => _syncFloatingItemComments(
        session.host.id,
        TerminalFloatingItem.idFor(path),
        comments,
      ),
      onFloatItem: widget.workspace.floatingWindows.floatItem,
      floatTargetAlignment: _floatingTargetAlignment,
    );
    _focusTerminalIfDirect();
  }

  Future<void> _openDiffViewer(
    TerminalSessionController session,
    TerminalFloatingItem item,
  ) async {
    _tapResolutionGeneration += 1;
    final repo = item.diffRepo ?? dirName(item.path);
    await showTerminalDiffViewer(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      path: item.path,
      repo: repo.isEmpty ? '/' : repo,
      staged: item.diffStaged,
      initialFloatingItem: item,
      onInsertPath: (quoted) => _insertQuotedPaths(session, quoted),
      onSendComments: (prompt, count) =>
          _sendViewerCommentsPrompt(session, prompt, count),
      onCommentsChanged: (comments) => _syncFloatingItemComments(
        session.host.id,
        TerminalFloatingItem.idForDiff(item.path, staged: item.diffStaged),
        comments,
      ),
      onFloatItem: widget.workspace.floatingWindows.floatItem,
      floatTargetAlignment: _floatingTargetAlignment,
    );
    _focusTerminalIfDirect();
  }

  Future<void> _restoreFloatingItem(
    TerminalSessionController session,
    TerminalFloatingItem item,
  ) async {
    final found = widget.workspace.floatingWindows.findItem(
      session.host.id,
      item.id,
    );
    if (found == null || !mounted) {
      return;
    }
    widget.workspace.floatingWindows.setTucked(true);
    if (found.isDevPreview) {
      final matchesCurrent =
          _devPreviewSessionNotifier != null &&
          _devPreviewBridge != null &&
          _devPreviewNodeId == session.host.id &&
          (found.browserTabId != null
              ? _devPreviewBridge!.tabId == found.browserTabId
              : _devPreviewFloatingItemId == found.id);
      if (matchesCurrent) {
        unawaited(_pushDevPreviewRoute());
      } else if (found.previewUrl != null && found.previewUrl!.isNotEmpty) {
        _openDevPreview(
          found.previewUrl!,
          floatingItemId: found.id,
          browserTabId: found.browserTabId,
        );
      }
      return;
    }
    if (found.isDiff) {
      await _openDiffViewer(session, found);
      return;
    }
    await _openFileViewer(session, found.path, initialFloatingItem: found);
  }

  Future<void> _openFloatingSwitcher(TerminalSessionController session) async {
    _tapResolutionGeneration += 1;
    final selected = await showTerminalFloatingSwitcher(
      context: context,
      controller: widget.workspace.floatingWindows,
      nodeId: session.host.id,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
    );
    if (selected != null && mounted) {
      await _restoreFloatingItem(session, selected);
      return;
    }
    if (mounted &&
        _devPreviewSession != null &&
        !_devPreviewRouteOpen &&
        _devPreviewNodeId == session.host.id &&
        _activeFloatedPreview(session.host.id) == null) {
      _closeDevPreview(removeFloatingItem: false);
    }
    _focusTerminalIfDirect();
  }

  void _handleComposeSend(
    TerminalSessionController session,
    String line, {
    bool clearDraft = true,
    bool bracketedMultiline = false,
  }) {
    if (clearDraft) {
      _draftBinder.deleteCurrentImmediately(
        TerminalComposeDraftBinder.scopeKeyOf(session),
      );
    }
    _snapTerminalToBottom();
    // Send the line, then deliver Enter as a SEPARATE write a short moment
    // later. Some remote TUIs (e.g. Claude Code and other Ink/readline apps)
    // classify a single terminal read that contains a long line ending in CR
    // as a *paste* and insert the trailing CR as a literal newline instead of
    // submitting — so a wrapping compose line silently fails to send.
    // Delivering Enter in its own read makes it an isolated keypress that
    // submits regardless of line length.
    final wasBlocked = session.isActiveTabBlocked;
    if (bracketedMultiline && (line.contains('\n') || line.contains('\r'))) {
      session.paste(line);
    } else {
      session.sendText(line);
    }
    Future.delayed(const Duration(milliseconds: 120), () {
      session.sendKey(VtKey.enter);
    });
    if (wasBlocked) {
      session.markActiveTabOptimisticallyUnblocked();
    }
  }

  void _handleComposeInsert(TerminalSessionController session, String text) {
    _draftBinder.deleteCurrentImmediately(
      TerminalComposeDraftBinder.scopeKeyOf(session),
    );
    _snapTerminalToBottom();
    // Insert without Enter: raw text, no trailing CR, so it can be completed
    // before submitting (Web mobile's button). Use bracketed paste when the
    // draft contains internal newlines (e.g. a small multi-line paste).
    if (text.contains('\n') || text.contains('\r')) {
      session.paste(text);
    } else {
      session.sendText(text);
    }
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: widget.themeController,
      builder: (context, _) {
        final palette = widget.themeController.palette;
        // Read the raw view insets above the Scaffold: the Scaffold strips the
        // bottom inset from its body, so a descendant would always read 0.
        // Compensate for the bottom safe-area viewPadding because SafeArea
        // inside the Scaffold drops its bottom padding from viewPadding.bottom
        // to 0 as the keyboard rises, so the net pane shrink is
        // max(0, viewInsets.bottom - viewPadding.bottom).
        final rawKeyboardInset = MediaQuery.viewInsetsOf(context).bottom;
        final keyboardInset = math.max(
          0.0,
          rawKeyboardInset - MediaQuery.viewPaddingOf(context).bottom,
        );
        final keyboardUp = rawKeyboardInset > 0;
        _lastKeyboardUp = keyboardUp;
        if (keyboardUp && _showNextBlockedPill) {
          WidgetsBinding.instance.addPostFrameCallback((_) {
            if (mounted && _lastKeyboardUp) {
              _dismissNextBlockedPill();
            }
          });
        }
        return RepaintBoundary(
          key: _screenshotBoundaryKey,
          child: Scaffold(
            body: ListenableBuilder(
              listenable: Listenable.merge([
                _paneListenable,
                widget.workspace.floatingWindows,
              ]),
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
                final blockedTargets = _currentBlockedTargets;
                final activeScopeKey = TerminalComposeDraftBinder.scopeKeyOf(
                  activeSession,
                );
                final showWhileBlockedPill =
                    activeSession.isActiveTabBlocked &&
                    _dismissedWhileBlockedScopeKey != activeScopeKey;
                final showNextBlockedPill =
                    (showWhileBlockedPill || _showNextBlockedPill) &&
                    !keyboardUp &&
                    activeSession.isConnected &&
                    !activeSession.isSwitchingTab &&
                    blockedTargets.isNotEmpty &&
                    widget.onSelectBlockedTarget != null;
                final activeTuiComments = _tuiCommentsForScope(activeScopeKey);
                final activeTuiDraft = _activeTuiCommentDraft;
                final showTuiCommentsTray =
                    _tuiCommentsTrayOpen &&
                    activeTuiComments.isNotEmpty &&
                    activeTuiDraft == null;
                final dark = brightness == Brightness.dark;
                return SafeArea(
                  child: Stack(
                    fit: StackFit.expand,
                    children: [
                      Column(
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
                            onTapResuming: () => unawaited(
                              _openRecoverySheet(
                                activeSession,
                                TerminalRecoveryMode.linkResuming,
                              ),
                            ),
                            autoResize:
                                widget.themeController.terminalAutoResize,
                            onToggleAutoResize: _handleAutoResizeToggle,
                            inputLineActive: inputLineActive,
                            onToggleKeyboardCompose:
                                _handleKeyboardComposeToggle,
                          ),
                          Expanded(
                            child: TerminalPane(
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
                              autoResize:
                                  widget.themeController.terminalAutoResize,
                              keyboardRows:
                                  widget.themeController.terminalKeyboardRows,
                              focusNode: _focusNode,
                              scrollController: _terminalScrollController,
                              scrollToBottomSignal: _scrollToBottomSignal,
                              onScrollToBottom: _snapTerminalToBottom,
                              composeController: _composeController,
                              inputLineActive: inputLineActive,
                              keyboardUp: keyboardUp,
                              keyboardInset: keyboardInset,
                              onTapTerminal: () {
                                _tapResolutionGeneration += 1;
                                activeSession.notifyFocus(force: true);
                                if (!widget.workspace.floatingWindows.tucked &&
                                    widget.workspace.floatingWindows
                                        .hasItemsForNode(
                                          activeSession.host.id,
                                        )) {
                                  widget.workspace.floatingWindows.setTucked(
                                    true,
                                  );
                                }
                                if (inputLineActive) {
                                  _dismissKeyboard();
                                }
                              },
                              onTapUrl:
                                  widget.onOpenBrowserUrl == null &&
                                      widget.devPreviewBridgeFactory == null
                                  ? null
                                  : _handleTerminalUrlTap,
                              onTapFilePath: (target) => unawaited(
                                _handleTerminalFilePathTap(
                                  activeSession,
                                  target,
                                ),
                              ),
                              onClaimPlainTextFilePath: (target) =>
                                  _claimPlainTextFilePathTap(
                                    activeSession,
                                    target,
                                  ),
                              onInvalidateTapResolution:
                                  _invalidateTapResolution,
                              onComposeSend: (line) => _handleComposeSend(
                                activeSession,
                                line,
                                bracketedMultiline: true,
                              ),
                              onComposeInsert: (text) =>
                                  _handleComposeInsert(activeSession, text),
                              onOpenTabs: () =>
                                  unawaited(_openTabSelector(activeSession)),
                              onDismissKeyboard: _dismissKeyboard,
                              onUpload: () =>
                                  unawaited(_handleUploadTap(activeSession)),
                              hasRecentScreenshot:
                                  _recentScreenshotBytes != null,
                              onUploadLongPress: () =>
                                  unawaited(_openUploadFlow(activeSession)),
                              blockedTargets: blockedTargets,
                              showNextBlockedPill: showNextBlockedPill,
                              onSelectBlockedTarget:
                                  widget.onSelectBlockedTarget == null
                                  ? null
                                  : _handleSelectBlockedTarget,
                              onDismissNextBlockedPill:
                                  _handleDismissNextBlockedPill,
                              floatingItems: widget.workspace.floatingWindows
                                  .itemsForNode(activeSession.host.id),
                              floatingDockEdge:
                                  widget.workspace.floatingWindows.edge,
                              floatingVerticalFraction: widget
                                  .workspace
                                  .floatingWindows
                                  .verticalFraction,
                              floatingTucked:
                                  widget.workspace.floatingWindows.tucked,
                              onDockPositionChanged: (edge, fraction) => widget
                                  .workspace
                                  .floatingWindows
                                  .setDockPosition(
                                    edge: edge,
                                    verticalFraction: fraction,
                                  ),
                              onFloatingTuckedChanged:
                                  widget.workspace.floatingWindows.setTucked,
                              onRestoreFloatingItem: (item) => unawaited(
                                _restoreFloatingItem(activeSession, item),
                              ),
                              onOpenFloatingSwitcher: () => unawaited(
                                _openFloatingSwitcher(activeSession),
                              ),
                              onDismissFloatingItem: (item) {
                                final matchesActive =
                                    item.isDevPreview &&
                                    _devPreviewNodeId ==
                                        activeSession.host.id &&
                                    (item.browserTabId != null
                                        ? _devPreviewBridge?.tabId ==
                                              item.browserTabId
                                        : _devPreviewFloatingItemId == item.id);
                                widget.workspace.floatingWindows.removeItem(
                                  activeSession.host.id,
                                  item.id,
                                );
                                if (matchesActive) {
                                  _closeDevPreview(removeFloatingItem: false);
                                }
                              },
                              onDismissFloatingItems: () {
                                final nodeId = activeSession.host.id;
                                widget.workspace.floatingWindows.clearNode(
                                  nodeId,
                                );
                                if (_devPreviewNodeId == nodeId) {
                                  _closeDevPreview(removeFloatingItem: false);
                                }
                              },
                              onComposeImageInserted: (bytes, mimeType, uri) =>
                                  unawaited(
                                    _handleComposeImageInserted(
                                      activeSession,
                                      bytes,
                                      mimeType,
                                      uri,
                                    ),
                                  ),
                              onComposeLargeTextPasted: (text) => unawaited(
                                _handleComposeLargeTextPasted(
                                  activeSession,
                                  text,
                                ),
                              ),
                              onCommentSelection: _openTuiCommentSelection,
                              queuedCommentCount: activeTuiComments.length,
                              onOpenComments: _openTuiCommentsTray,
                            ),
                          ),
                        ],
                      ),
                      if (showTuiCommentsTray) ...[
                        Positioned.fill(
                          child: GestureDetector(
                            behavior: HitTestBehavior.opaque,
                            onTap: _closeTuiCommentsTray,
                            child: ColoredBox(
                              color: Colors.black.withValues(
                                alpha: dark ? 0.36 : 0.16,
                              ),
                            ),
                          ),
                        ),
                        Align(
                          alignment: Alignment.bottomCenter,
                          child: TerminalInlineCommentsReviewTray(
                            comments: activeTuiComments,
                            palette: palette,
                            brightness: brightness,
                            sending: false,
                            onCollapse: _closeTuiCommentsTray,
                            onRemoveComment: (id) =>
                                _removeTuiComment(activeScopeKey, id),
                            onEditComment: _editTuiComment,
                            onClearAll: () =>
                                _clearAllTuiComments(activeScopeKey),
                            onSendComments: () => _sendQueuedTuiComments(
                              activeSession,
                              activeScopeKey,
                            ),
                            summaryController: _composeController,
                            summaryFieldKey:
                                TerminalPage.tuiCommentsSummaryFieldKey,
                            trayKey: TerminalPage.tuiCommentsTrayKey,
                            sendButtonKey:
                                TerminalPage.tuiCommentsTraySendButtonKey,
                            clearAllKey:
                                TerminalPage.tuiCommentsTrayClearButtonKey,
                            removeKeyFor: TerminalPage.tuiCommentRemoveKeyFor,
                            editKeyFor: TerminalPage.tuiCommentEditKeyFor,
                          ),
                        ),
                      ],
                      if (activeTuiDraft != null) ...[
                        Positioned.fill(
                          child: GestureDetector(
                            behavior: HitTestBehavior.opaque,
                            onTap: _cancelTuiCommentDraft,
                            child: ColoredBox(
                              color: Colors.black.withValues(
                                alpha: dark ? 0.34 : 0.14,
                              ),
                            ),
                          ),
                        ),
                        Align(
                          alignment: Alignment.bottomCenter,
                          child: Padding(
                            padding: EdgeInsets.fromLTRB(
                              14,
                              12,
                              14,
                              16 + MediaQuery.viewInsetsOf(context).bottom,
                            ),
                            child: TerminalInlineCommentPopover(
                              draft: activeTuiDraft,
                              controller: _tuiCommentController,
                              palette: palette,
                              brightness: brightness,
                              sending: false,
                              onCancel: _cancelTuiCommentDraft,
                              onSaveComment: () =>
                                  _commitTuiCommentDraft(activeSession),
                              onSendToAgent: () => _commitTuiCommentDraft(
                                activeSession,
                                sendImmediately: true,
                              ),
                              popoverKey: TerminalPage.tuiCommentPopoverKey,
                              inputKey: TerminalPage.tuiCommentInputKey,
                              submitKey: TerminalPage.tuiCommentSubmitKey,
                              sendButtonKey:
                                  TerminalPage.tuiCommentSendButtonKey,
                            ),
                          ),
                        ),
                      ],
                    ],
                  ),
                );
              },
            ),
          ),
        );
      },
    );
  }
}
