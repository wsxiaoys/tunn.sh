import 'dart:async';
import 'dart:convert';
import 'dart:math' as math;
import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:tunn_app/core/domain/dev_preview_host.dart';
import 'package:tunn_app/core/presentation/shell_layout_class.dart';
import 'package:tunn_app/core/presentation/image_markup/image_markup_page.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_compose_draft_binder.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_dev_preview_bridge.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_file_path_resolver.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_inline_comments_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_new_tab_flow.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page_deps.dart';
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
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_inline_comments.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_pane.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_recovery_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_upload_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_viewer_page.dart';
import 'package:vt/vt.dart';
import 'package:wakelock_plus/wakelock_plus.dart';

export 'package:tunn_app/features/terminal/presentation/terminal_page_deps.dart';

part 'terminal_page_dev_preview.dart';
part 'terminal_page_files_upload.dart';
part 'terminal_page_panel_routing.dart';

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
    this.deps = const TerminalPageDeps(),
    this.embedded = false,
    this.onCloseEmbedded,
    this.embeddedWorkspaceNav,
    this.onRevealTabInSidebar,
    super.key,
  });

  final TerminalWorkspaceController workspace;
  final ThemeController themeController;
  final SftpRepository sftpRepository;
  final TerminalPageDeps deps;

  /// Whether this page is rendered inline inside the wide workspace layout
  /// rather than pushed as a standalone route.
  final bool embedded;

  /// Invoked when the user closes the embedded terminal pane (the header
  /// close-pane button). Closing the last tab is handled separately so the
  /// session is only disconnected once the close RPC confirms.
  final VoidCallback? onCloseEmbedded;

  /// Leading workspace nav cluster (sidebar toggle + Inbox button) rendered in
  /// the embedded terminal header when the sidebar is not inline.
  final Widget? embeddedWorkspaceNav;

  /// Opens (docked) or floats (overlay) the shell sidebar focused on the
  /// current tab. Drives the iPad header's current-tab chip, which is shown
  /// only while [embeddedWorkspaceNav] is (the sidebar is not inline).
  final VoidCallback? onRevealTabInSidebar;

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
  final _composeFocusNode = FocusNode();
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
  bool? _keyboardBarOverride;
  String? _blockedBarHiddenScopeKey;
  bool? _lastThemeKeyboardBar;
  TerminalSessionController? _focusedSession;
  String? _lastScopeKey;
  TerminalSessionController? _lastSnapSession;
  int _lastSnapToBottomRevision = 0;
  // Transiently opens the Compose Bar when queueing a TUI inline comment while
  // the user's persisted Input line preference is OFF, without mutating it.
  bool _temporaryInputLineMode = false;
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
  Timer? _composeEnterTimer;
  TerminalSessionController? _composeEnterSession;
  String? _composeEnterScopeKey;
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
  bool _exitingForLastTabClosed = false;
  late final TerminalInlineCommentsController _tuiCommentsController =
      TerminalInlineCommentsController(summaryController: _composeController);

  TerminalDevPreviewSession? get _devPreviewSession =>
      _devPreviewSessionNotifier?.value;

  List<BlockedAgentTarget> get _currentBlockedTargets =>
      widget.deps.blockedTargets?.value ?? const <BlockedAgentTarget>[];

  Listenable _buildPaneListenable() {
    final targets = widget.deps.blockedTargets;
    if (targets == null) {
      return Listenable.merge([widget.workspace, _tuiCommentsController]);
    }
    return Listenable.merge([
      widget.workspace,
      targets,
      _tuiCommentsController,
    ]);
  }

  /// Fit Width is always on in the wide embedded iPad workspace, where the
  /// terminal pane expands with the sidebar.
  bool get _forceFitWidth => widget.embedded;

  bool _autoResizeSyncScheduled = false;
  Orientation? _lastOrientation;

  void _syncAutoResize() {
    if (_autoResizeSyncScheduled) {
      return;
    }
    _autoResizeSyncScheduled = true;
    WidgetsBinding.instance.addPostFrameCallback((_) {
      _autoResizeSyncScheduled = false;
      if (!mounted) {
        return;
      }
      // Compact phones keep the master behavior: TunnApp writes the theme's
      // Fit Width value; only iPad tablet/embedded pages own it here.
      if (!widget.embedded && !_isIosTabletShell) {
        return;
      }
      widget.workspace.setAutoResize(
        _forceFitWidth ? true : widget.themeController.terminalAutoResize,
      );
    });
  }

  void _handleThemeControllerChanged() {
    _syncAutoResize();
    final current = widget.themeController.terminalShowKeyboardBar;
    if (_lastThemeKeyboardBar != null &&
        _lastThemeKeyboardBar != current &&
        (_keyboardBarOverride != null || _blockedBarHiddenScopeKey != null) &&
        mounted) {
      setState(() {
        _keyboardBarOverride = null;
        _blockedBarHiddenScopeKey = null;
      });
    }
    _lastThemeKeyboardBar = current;
  }

  bool get _isIosTabletShell => shellLayoutClassOf(context).isTablet;

  /// Only iPad tablet windows honor the keyboard-bar preference; compact
  /// phones and iPad Slide Over always keep the bar (master behavior).
  bool get _effectiveKeyboardBarVisible {
    if (!_isIosTabletShell) {
      return true;
    }
    return _keyboardBarOverride ??
        widget.themeController.terminalShowKeyboardBar;
  }

  void _handleToggleKeyboardBar() {
    final active = widget.workspace.activeSession;
    if (active != null && active.isActiveTabBlocked) {
      final scopeKey = TerminalComposeDraftBinder.scopeKeyOf(active);
      setState(() {
        _blockedBarHiddenScopeKey = _blockedBarHiddenScopeKey == scopeKey
            ? null
            : scopeKey;
      });
      return;
    }
    final pref = widget.themeController.terminalShowKeyboardBar;
    final next = !_effectiveKeyboardBarVisible;
    setState(() => _keyboardBarOverride = next == pref ? null : next);
  }

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    _syncAutoResize();
    _paneListenable = _buildPaneListenable();
    _draftBinder = TerminalComposeDraftBinder(
      composeController: _composeController,
      isMounted: () => mounted,
      initialStore: widget.deps.draftStore,
    );
    unawaited(WakelockPlus.enable());
    _focusNode.addListener(_handleFocusNodeChanged);
    _composeController.addListener(_handleComposeControllerChanged);
    widget.workspace.addListener(_handleWorkspaceChanged);
    widget.themeController.addListener(_handleThemeControllerChanged);
    _lastThemeKeyboardBar = widget.themeController.terminalShowKeyboardBar;
    widget.deps.blockedTargets?.addListener(_handleBlockedTargetsChanged);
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
  void didChangeDependencies() {
    super.didChangeDependencies();
    final orientation = MediaQuery.orientationOf(context);
    final previous = _lastOrientation;
    _lastOrientation = orientation;
    if (previous != null && previous != orientation && widget.embedded) {
      // A rotation can happen after another viewer took size ownership; claim
      // focus again so the node resizes the active pane to this fit-mode
      // viewport instead of keeping the old orientation's grid.
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted) {
          return;
        }
        widget.workspace.activeSession?.notifyFocus(force: true);
      });
    }
  }

  @override
  void didUpdateWidget(covariant TerminalPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.workspace != widget.workspace) {
      oldWidget.workspace.removeListener(_handleWorkspaceChanged);
      widget.workspace.addListener(_handleWorkspaceChanged);
      _paneListenable = _buildPaneListenable();
      _syncAutoResize();
      _syncWorkspace(notifyComments: false);
    }
    if (oldWidget.themeController != widget.themeController) {
      oldWidget.themeController.removeListener(_handleThemeControllerChanged);
      widget.themeController.addListener(_handleThemeControllerChanged);
      _lastThemeKeyboardBar = widget.themeController.terminalShowKeyboardBar;
      _keyboardBarOverride = null;
      _blockedBarHiddenScopeKey = null;
      _syncAutoResize();
    }
    if (oldWidget.deps.blockedTargets != widget.deps.blockedTargets) {
      oldWidget.deps.blockedTargets?.removeListener(
        _handleBlockedTargetsChanged,
      );
      widget.deps.blockedTargets?.addListener(_handleBlockedTargetsChanged);
      _paneListenable = _buildPaneListenable();
      if (_showNextBlockedPill && _currentBlockedTargets.isEmpty) {
        _dismissNextBlockedPill();
      }
    }
    if (oldWidget.deps.draftStore != widget.deps.draftStore) {
      _draftBinder.replaceStore(widget.deps.draftStore);
    }
    if (oldWidget.deps.screenshotEvents != widget.deps.screenshotEvents) {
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
    if (_devPreviewRouteOpen) {
      final tabId = _devPreviewBridge?.tabId;
      if (tabId != null && tabId.isNotEmpty) {
        unawaited(widget.deps.devPreviewViewPool?.markHidden(tabId));
      }
    }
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
    _cancelPendingComposeEnter();
    _focusNode.removeListener(_handleFocusNodeChanged);
    _composeController.removeListener(_handleComposeControllerChanged);
    widget.workspace.removeListener(_handleWorkspaceChanged);
    widget.themeController.removeListener(_handleThemeControllerChanged);
    widget.deps.blockedTargets?.removeListener(_handleBlockedTargetsChanged);
    _draftBinder.dispose();
    _focusedSession?.notifyBlur();
    _scrollToBottomSignal.dispose();
    _terminalScrollController.dispose();
    _tuiCommentsController.dispose();
    _composeController.dispose();
    _composeFocusNode.dispose();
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
      widget.deps.nextBlockedPillDuration,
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
    widget.deps.onSelectBlockedTarget?.call(target);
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
    final enabled =
        widget.themeController.terminalInputLineMode || _temporaryInputLineMode;
    if (!enabled) {
      return false;
    }
    final blocked = session?.isActiveTabBlocked ?? false;
    return !blocked || _allowInputLineWhileBlocked;
  }

  void _handleWorkspaceChanged() => _syncWorkspace();

  void _syncWorkspace({bool notifyComments = true}) {
    final active = widget.workspace.activeSession;
    if (active == null) {
      _cancelPendingComposeEnter();
      _exitingForLastTabClosed = false;
      _allowInputLineWhileBlocked = false;
      _blockedScopeKey = null;
      _dismissedWhileBlockedScopeKey = null;
      _blockedBarHiddenScopeKey = null;
      _dismissNextBlockedPill();
      _wasActiveTabBlocked = false;
      _tuiCommentsController.dismissTransientUi(notify: notifyComments);
      _draftBinder.clearActiveScope();
      return;
    }
    if (active.lastTabClosed) {
      if (!_exitingForLastTabClosed && mounted) {
        final route = ModalRoute.of(context);
        if (route == null || route.isActive) {
          _exitingForLastTabClosed = true;
          if (notifyComments) {
            _exitForLastTabClosed(active, route);
          } else {
            if (!widget.embedded && route != null) {
              widget.workspace.deferCloseUntil(active, route.completed);
            }
            WidgetsBinding.instance.addPostFrameCallback((_) {
              if (!mounted) {
                return;
              }
              _exitForLastTabClosed(active, route);
            });
          }
        }
      }
      return;
    }
    _exitingForLastTabClosed = false;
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
      _cancelPendingComposeEnter();
      _tapResolutionGeneration += 1;
      _tuiCommentsController.dismissTransientUi(
        clearCommentInput: true,
        notify: notifyComments,
      );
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
        widget.deps.onSelectBlockedTarget != null) {
      _showPostUnblockPill();
    }
    final snapRequested = _takePendingSnapToBottom(active);
    if (!blocked || scopeChanged || sessionChanged || snapRequested) {
      _blockedBarHiddenScopeKey = null;
    }
    if (blocked && snapRequested && _allowInputLineWhileBlocked) {
      _allowInputLineWhileBlocked = false;
      _blockedScopeKey = null;
    }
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
    if (sessionChanged &&
        _devPreviewRouteOpen &&
        _devPreviewRoute != null &&
        _devPreviewNodeId != active.host.id) {
      final routeToHide = _devPreviewRoute;
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted &&
            _devPreviewRouteOpen &&
            identical(_devPreviewRoute, routeToHide) &&
            routeToHide!.isCurrent) {
          Navigator.of(context).pop(true);
        }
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

  void _exitForLastTabClosed(
    TerminalSessionController session,
    ModalRoute<dynamic>? terminalRoute,
  ) {
    _dismissKeyboard();
    if (widget.embedded) {
      // The last tab closed while embedded in the widescreen shell: dismiss any
      // child modals/sheets back to the shell root and let the workspace close
      // the session once the close RPC confirms. Calling onCloseEmbedded here
      // would disconnect the session prematurely.
      Navigator.of(context).popUntil((candidate) => candidate.isFirst);
      return;
    }
    final navigator = Navigator.of(context);
    if (terminalRoute != null && !terminalRoute.isCurrent) {
      navigator.popUntil((candidate) => identical(candidate, terminalRoute));
    }
    if (navigator.canPop()) {
      if (terminalRoute != null) {
        widget.workspace.deferCloseUntil(session, terminalRoute.completed);
      }
      navigator.pop();
      if (terminalRoute == null && session.isLastTabCloseConfirmed) {
        unawaited(widget.workspace.close(session));
      }
    } else if (session.isLastTabCloseConfirmed) {
      unawaited(widget.workspace.close(session));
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
        _allowInputLineWhileBlocked = false;
        _blockedScopeKey = null;
        _temporaryInputLineMode = false;
      });
      unawaited(widget.themeController.setTerminalInputLineMode(false));
    } else {
      setState(() {
        _allowInputLineWhileBlocked = blocked;
        _blockedScopeKey = blocked && active != null
            ? TerminalComposeDraftBinder.scopeKeyOf(active)
            : null;
        _temporaryInputLineMode = false;
      });
      unawaited(widget.themeController.setTerminalInputLineMode(true));
      _dismissKeyboard();
    }
  }

  void _handleDismissBlockedKeypad() {
    final active = widget.workspace.activeSession;
    final blocked = active?.isActiveTabBlocked ?? false;
    if (!blocked || active == null) {
      return;
    }
    if (widget.themeController.terminalInputLineMode ||
        _temporaryInputLineMode) {
      setState(() {
        _allowInputLineWhileBlocked = true;
        _blockedScopeKey = TerminalComposeDraftBinder.scopeKeyOf(active);
      });
    }
  }

  void _handleShowBlockedKeyboard() {
    final active = widget.workspace.activeSession;
    if (widget.themeController.terminalInputLineMode ||
        _temporaryInputLineMode) {
      final blocked = active?.isActiveTabBlocked ?? false;
      final targetScopeKey = active != null
          ? TerminalComposeDraftBinder.scopeKeyOf(active)
          : null;
      if (blocked && active != null) {
        setState(() {
          _allowInputLineWhileBlocked = true;
          _blockedScopeKey = targetScopeKey;
        });
      }
      WidgetsBinding.instance.addPostFrameCallback((_) {
        final current = widget.workspace.activeSession;
        if (!mounted ||
            !_isTopRoute ||
            !_effectiveInputLineMode(current) ||
            (targetScopeKey != null &&
                (current == null ||
                    TerminalComposeDraftBinder.scopeKeyOf(current) !=
                        targetScopeKey))) {
          return;
        }
        if (_composeFocusNode.context != null &&
            _composeFocusNode.canRequestFocus) {
          _composeFocusNode.requestFocus();
        }
      });
      return;
    }
    if (_focusNode.canRequestFocus) {
      _focusNode.requestFocus();
    }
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
        widget.deps.recentScreenshotTtl,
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

  void _commitTuiCommentDraft(
    TerminalSessionController session, {
    bool sendImmediately = false,
  }) {
    final scopeKey = TerminalComposeDraftBinder.scopeKeyOf(session);
    final result = _tuiCommentsController.commitDraft(
      scopeKey: scopeKey,
      sendImmediately: sendImmediately,
      sendSingleOnImmediate: true,
    );
    if (!result.committed) {
      return;
    }
    final single = result.singleCommentToSend;
    if (single != null) {
      final prompt = formatTerminalOutputCommentsPrompt(
        comments: <TerminalInlineComment>[single],
      );
      _sendViewerCommentsPrompt(session, prompt, 1, clearDraft: false);
      return;
    }
    if (result.addedNew && !_effectiveInputLineMode(session)) {
      final blocked = session.isActiveTabBlocked;
      setState(() {
        _temporaryInputLineMode = true;
        _allowInputLineWhileBlocked = blocked;
        _blockedScopeKey = blocked ? scopeKey : null;
      });
      _dismissKeyboard();
    }
    final toSend = result.queuedPayloadToSend;
    if (toSend != null) {
      _sendQueuedTuiComments(session, scopeKey, payload: toSend);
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
                        onBack: widget.embedded
                            ? (widget.onCloseEmbedded ?? () {})
                            : () => Navigator.of(context).pop(),
                      ),
                    ),
                  );
                }

                final effectiveAutoResize = _forceFitWidth
                    ? true
                    : widget.themeController.terminalAutoResize;
                // Only iPad tablet windows honor the keyboard-bar preference
                // and expose a temporary header toggle; compact phones and iPad
                // Slide Over always keep the bar (master behavior).
                final iosTablet = _isIosTabletShell;
                final activeScopeKey = TerminalComposeDraftBinder.scopeKeyOf(
                  activeSession,
                );
                final effectiveKeyboardBarVisible =
                    _effectiveKeyboardBarVisible;
                // Blocked tabs keep the blocked keypad reachable even with the
                // bar OFF; on iPad the header toggle hides only that prompt.
                final blockedBarHidden =
                    iosTablet && _blockedBarHiddenScopeKey == activeScopeKey;
                final keyboardBarVisible = activeSession.isActiveTabBlocked
                    ? !blockedBarHidden
                    : effectiveKeyboardBarVisible;
                final hasTabs =
                    activeSession.hasMuxer || activeSession.tabs.isNotEmpty;
                // iPad manages tabs from the sidebar: no wide tab bar (nor
                // its All tabs chevron); the header carries `+` and, while the
                // sidebar is not inline, the current-tab chip.
                final embeddedWorkspaceNav = widget.embedded
                    ? widget.embeddedWorkspaceNav
                    : null;

                final inputLineActive = _effectiveInputLineMode(activeSession);
                final blockedTargets = _currentBlockedTargets;
                final showWhileBlockedPill =
                    activeSession.isActiveTabBlocked &&
                    _dismissedWhileBlockedScopeKey != activeScopeKey;
                final showNextBlockedPill =
                    (showWhileBlockedPill || _showNextBlockedPill) &&
                    !keyboardUp &&
                    activeSession.isConnected &&
                    !activeSession.isSwitchingTab &&
                    blockedTargets.isNotEmpty &&
                    widget.deps.onSelectBlockedTarget != null;
                final activeTuiComments = _tuiCommentsController
                    .commentsForScope(activeScopeKey);
                final activeTuiDraft = _tuiCommentsController.activeDraft;
                final showTuiCommentsTray = _tuiCommentsController
                    .showTrayForScope(activeScopeKey);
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
                            showBackButton: !widget.embedded,
                            leadingWorkspaceNav: embeddedWorkspaceNav,
                            onClosePane: widget.embedded
                                ? widget.onCloseEmbedded
                                : null,
                            onBack: () => Navigator.of(context).pop(),
                            onOpenFiles: () =>
                                unawaited(_openFilesPanel(activeSession)),
                            onOpenTabs: () =>
                                unawaited(_openTabSelector(activeSession)),
                            onRevealTabInSidebar:
                                iosTablet && embeddedWorkspaceNav != null
                                ? widget.onRevealTabInSidebar
                                : null,
                            onNewTab: iosTablet && hasTabs
                                ? () =>
                                      unawaited(_openNewTabSheet(activeSession))
                                : null,
                            onTapResuming: () => unawaited(
                              _openRecoverySheet(
                                activeSession,
                                TerminalRecoveryMode.linkResuming,
                              ),
                            ),
                            autoResize: effectiveAutoResize,
                            onToggleAutoResize: _forceFitWidth
                                ? null
                                : _handleAutoResizeToggle,
                            inputLineActive: inputLineActive,
                            onToggleKeyboardCompose:
                                _handleKeyboardComposeToggle,
                            keyboardBarVisible: keyboardBarVisible,
                            onToggleKeyboardBar: _isIosTabletShell
                                ? _handleToggleKeyboardBar
                                : null,
                          ),
                          Expanded(
                            child: TerminalPane(
                              session: activeSession,
                              style: TerminalPaneStyle(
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
                                autoResize: effectiveAutoResize,
                              ),
                              input: TerminalPaneInput(
                                keyboardRows:
                                    widget.themeController.terminalKeyboardRows,
                                focusNode: _focusNode,
                                scrollController: _terminalScrollController,
                                scrollToBottomSignal: _scrollToBottomSignal,
                                onScrollToBottom: _snapTerminalToBottom,
                                composeController: _composeController,
                                composeFocusNode: _composeFocusNode,
                                inputLineActive: inputLineActive,
                                keyboardUp: keyboardUp,
                                showKeyboardBar: keyboardBarVisible,
                                keyboardInset: keyboardInset,
                                hasRecentScreenshot:
                                    _recentScreenshotBytes != null,
                                queuedCommentCount: activeTuiComments.length,
                                showComposeUpload: widget.embedded,
                              ),
                              callbacks: TerminalPaneCallbacks(
                                onTapTerminal: () {
                                  _tapResolutionGeneration += 1;
                                  activeSession.notifyFocus(force: true);
                                  if (!widget
                                          .workspace
                                          .floatingWindows
                                          .tucked &&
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
                                    widget.deps.onOpenBrowserUrl == null &&
                                        widget.deps.devPreviewBridgeFactory ==
                                            null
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
                                onDismissBlockedKeypad:
                                    _handleDismissBlockedKeypad,
                                onShowBlockedKeyboard:
                                    _handleShowBlockedKeyboard,
                                onUpload: () =>
                                    unawaited(_handleUploadTap(activeSession)),
                                onUploadLongPress: () => unawaited(
                                  _openUploadFlow(
                                    activeSession,
                                    source: TerminalUploadSource.file,
                                  ),
                                ),
                                onComposeImageInserted:
                                    (bytes, mimeType, uri) => unawaited(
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
                                onOpenComments: _openTuiCommentsTray,
                              ),
                              nextBlocked: TerminalPaneNextBlocked(
                                targets: blockedTargets,
                                showPill: showNextBlockedPill,
                                onSelectTarget:
                                    widget.deps.onSelectBlockedTarget == null
                                    ? null
                                    : _handleSelectBlockedTarget,
                                onDismissPill: _handleDismissNextBlockedPill,
                              ),
                              floatingDock: TerminalPaneFloatingDock(
                                items: widget.workspace.floatingWindows
                                    .itemsForNode(activeSession.host.id),
                                edge: widget.workspace.floatingWindows.edge,
                                verticalFraction: widget
                                    .workspace
                                    .floatingWindows
                                    .verticalFraction,
                                tucked: widget.workspace.floatingWindows.tucked,
                                onPositionChanged: (edge, fraction) => widget
                                    .workspace
                                    .floatingWindows
                                    .setDockPosition(
                                      edge: edge,
                                      verticalFraction: fraction,
                                    ),
                                onTuckedChanged:
                                    widget.workspace.floatingWindows.setTucked,
                                onRestoreItem: (item) => unawaited(
                                  _restoreFloatingItem(activeSession, item),
                                ),
                                onOpenSwitcher: () => unawaited(
                                  _openFloatingSwitcher(activeSession),
                                ),
                                onDismissItem: (item) {
                                  final matchesActive =
                                      item.isDevPreview &&
                                      _devPreviewNodeId ==
                                          activeSession.host.id &&
                                      (item.browserTabId != null
                                          ? _devPreviewBridge?.tabId ==
                                                item.browserTabId
                                          : _devPreviewFloatingItemId ==
                                                item.id);
                                  widget.workspace.floatingWindows.removeItem(
                                    activeSession.host.id,
                                    item.id,
                                  );
                                  if (matchesActive) {
                                    _closeDevPreview(removeFloatingItem: false);
                                  }
                                },
                                onDismissItems: () {
                                  final nodeId = activeSession.host.id;
                                  widget.workspace.floatingWindows.clearNode(
                                    nodeId,
                                  );
                                  if (_devPreviewNodeId == nodeId) {
                                    _closeDevPreview(removeFloatingItem: false);
                                  }
                                },
                              ),
                            ),
                          ),
                        ],
                      ),
                      if (showTuiCommentsTray) ...[
                        Positioned.fill(
                          child: GestureDetector(
                            behavior: HitTestBehavior.opaque,
                            onTap: _tuiCommentsController.closeTray,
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
                            sending: _tuiCommentsController.sending,
                            onCollapse: _tuiCommentsController.closeTray,
                            onRemoveComment: (id) =>
                                _tuiCommentsController.removeComment(
                                  id,
                                  scopeKey: activeScopeKey,
                                  clearSummaryWhenEmpty: false,
                                ),
                            onEditComment: _tuiCommentsController.editComment,
                            onClearAll: () => _tuiCommentsController.clearAll(
                              scopeKey: activeScopeKey,
                              clearSummary: false,
                            ),
                            onSendComments: () => _sendQueuedTuiComments(
                              activeSession,
                              activeScopeKey,
                            ),
                            summaryController:
                                _tuiCommentsController.summaryController,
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
                            onTap: _tuiCommentsController.cancelDraft,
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
                              controller:
                                  _tuiCommentsController.commentController,
                              palette: palette,
                              brightness: brightness,
                              sending: _tuiCommentsController.sending,
                              onCancel: _tuiCommentsController.cancelDraft,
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
