import 'dart:async';
import 'dart:convert';
import 'dart:math' as math;
import 'dart:typed_data';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/capture_repaint_boundary.dart';
import 'package:tunn_app/core/presentation/image_markup/image_markup_page.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_chat_link_router.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_compose_draft_binder.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_file_path_resolver.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/presentation/inline_comments/inline_comments_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page_deps.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_prompt_delivery.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tap_action_handler.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/empty_terminal_state.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_agent_web_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_float_route.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/core/presentation/inline_comments/inline_comments_widgets.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_pane.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_recovery_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_upload_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_viewer_page.dart';
import 'package:vt/vt.dart';
import 'package:wakelock_plus/wakelock_plus.dart';

export 'package:tunn_app/features/terminal/presentation/terminal_page_deps.dart';

part 'terminal_page_files_upload.dart';
part 'terminal_page_panel_routing.dart';

String _colorToHexRgb(Color color) =>
    (color.toARGB32() & 0xFFFFFF).toRadixString(16).padLeft(6, '0');

/// Converts the active [palette] and [brightness] into the 6 lowercase 6-hex
/// RGB surface/text tokens forwarded to embedded `tunn-sh-chat` via `#` hash
/// query parameters.
TerminalChatPalette terminalChatPaletteFor(
  AppPalette palette,
  Brightness brightness,
) => TerminalChatPalette(
  bg: _colorToHexRgb(palette.canvasFor(brightness)),
  panel: _colorToHexRgb(palette.panelFor(brightness)),
  raised: _colorToHexRgb(palette.panelElevatedFor(brightness)),
  line: _colorToHexRgb(palette.borderFor(brightness)),
  fg: _colorToHexRgb(palette.foregroundFor(brightness)),
  dim: _colorToHexRgb(palette.mutedForegroundFor(brightness)),
);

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
    super.key,
  });

  final TerminalWorkspaceController workspace;
  final ThemeController themeController;
  final SftpRepository sftpRepository;
  final TerminalPageDeps deps;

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
  static const Key agentWebSwitchCanvasKey = Key(
    'terminal_agent_web_switch_canvas',
  );
  static const Key agentWebColdConnectingKey = Key(
    'terminal_agent_web_cold_connecting',
  );

  static Key tuiCommentRemoveKeyFor(String id) =>
      Key('terminal_tui_comment_remove_$id');

  static Key tuiCommentEditKeyFor(String id) =>
      Key('terminal_tui_comment_edit_$id');

  @override
  State<TerminalPage> createState() => _TerminalPageState();
}

typedef _MountedAgentWebSlot = ({
  String nodeId,
  String nodeName,
  String tabId,
  String tabTitle,
  int chatPort,
});

class _TerminalPageState extends State<TerminalPage>
    with WidgetsBindingObserver {
  final _focusNode = FocusNode();
  final _composeFocusNode = FocusNode();
  final _composeController = TextEditingController();
  final ScrollController _terminalScrollController = ScrollController();
  final ValueNotifier<int> _scrollToBottomSignal = ValueNotifier<int>(0);
  final ValueNotifier<bool> _tuiScrollToBottomVisible = ValueNotifier<bool>(
    false,
  );
  final ValueNotifier<double?> _tuiBottomChromeHeight = ValueNotifier<double?>(
    null,
  );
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
  bool _exitingForLastTabClosed = false;
  bool _agentWebActive = false;
  bool _holdingChatSwitchCanvas = false;
  bool _lastTerminalChatMode = false;
  Timer? _coldChatStateTimer;
  TerminalSessionController? _coldChatStateTimerSession;
  TerminalSessionController? _coldChatStateTimedOutSession;
  Timer? _coldConnectingIndicatorTimer;
  TerminalSessionController? _coldConnectingIndicatorSession;
  bool _showColdConnectingIndicator = false;
  Timer? _harnessChatGraceTimer;
  TerminalSessionController? _harnessChatGraceTimerSession;
  String? _harnessChatGraceTimerTabId;
  TerminalSessionController? _harnessChatGraceTimedOutSession;
  String? _harnessChatGraceTimedOutTabId;
  _MountedAgentWebSlot? _mountedAgentWebSlot;
  int _agentWebReloadToken = 0;
  bool _agentWebPreloadScheduled = false;
  final TerminalAgentWebController _agentWebController =
      TerminalAgentWebController();
  bool _handlingAgentWebBack = false;
  late final TerminalInlineCommentsController _tuiCommentsController =
      TerminalInlineCommentsController(summaryController: _composeController);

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

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    _paneListenable = _buildPaneListenable();
    _draftBinder = TerminalComposeDraftBinder(
      composeController: _composeController,
      isMounted: () => mounted,
      initialStore: widget.deps.draftStore,
    );
    unawaited(WakelockPlus.enable());
    _lastTerminalChatMode = widget.themeController.terminalChatMode;
    _focusNode.addListener(_handleFocusNodeChanged);
    _composeController.addListener(_handleComposeControllerChanged);
    widget.themeController.addListener(_handleThemeControllerChanged);
    widget.workspace.addListener(_handleWorkspaceChanged);
    widget.deps.blockedTargets?.addListener(_handleBlockedTargetsChanged);
    widget.deps.onRegisterCommentSender?.call(_sendViewerCommentsPrompt);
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
    if (widget.themeController.terminalChatMode &&
        initialActive != null &&
        !initialActive.lastTabClosed) {
      final initialTarget = _resolveChatTarget(initialActive);
      if (initialTarget.tab != null) {
        _mountedAgentWebSlot = _slotFor(initialActive, initialTarget.tab!);
        _agentWebActive = true;
        _holdingChatSwitchCanvas = false;
      } else if (initialTarget.holdCanvasForUnpolledSwitch) {
        _holdingChatSwitchCanvas = true;
        _syncColdChatHoldTimers(
          initialActive,
          isColdHold: initialTarget.isColdInitialHold,
        );
        _syncHarnessChatGraceTimer(
          initialActive,
          tabId: initialTarget.harnessChatGraceTabId,
        );
      }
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
      } else if (!_agentWebActive && !_holdingChatSwitchCanvas) {
        _focusTerminalIfDirect();
      }
      _maybePreloadAgentWebForSession(active);
    });
  }

  @override
  void didUpdateWidget(covariant TerminalPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.themeController != widget.themeController) {
      oldWidget.themeController.removeListener(_handleThemeControllerChanged);
      widget.themeController.addListener(_handleThemeControllerChanged);
      _lastTerminalChatMode = widget.themeController.terminalChatMode;
      final active = widget.workspace.activeSession;
      if (active != null && !active.lastTabClosed) {
        _syncAgentWebForSession(active);
      } else {
        _cancelColdChatHoldTimers(resetTimeout: true);
        _cancelHarnessChatGraceTimer(resetTimeout: true);
      }
    }
    if (oldWidget.workspace != widget.workspace) {
      oldWidget.workspace.removeListener(_handleWorkspaceChanged);
      widget.workspace.addListener(_handleWorkspaceChanged);
      _paneListenable = _buildPaneListenable();
      _syncWorkspace(notifyComments: false);
    }
    if (oldWidget.deps.onRegisterCommentSender !=
        widget.deps.onRegisterCommentSender) {
      oldWidget.deps.onRegisterCommentSender?.call(null);
      widget.deps.onRegisterCommentSender?.call(_sendViewerCommentsPrompt);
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
    widget.deps.onRegisterCommentSender?.call(null);
    _recentScreenshotTimer?.cancel();
    unawaited(_screenshotSub?.cancel());
    WidgetsBinding.instance.removeObserver(this);
    unawaited(WakelockPlus.disable());
    _nextBlockedPillTimer?.cancel();
    _nextBlockedPillTimer = null;
    _cancelColdChatHoldTimers(resetTimeout: true);
    _cancelHarnessChatGraceTimer(resetTimeout: true);
    _cancelPendingComposeEnter();
    _focusNode.removeListener(_handleFocusNodeChanged);
    _composeController.removeListener(_handleComposeControllerChanged);
    widget.themeController.removeListener(_handleThemeControllerChanged);
    widget.workspace.removeListener(_handleWorkspaceChanged);
    widget.deps.blockedTargets?.removeListener(_handleBlockedTargetsChanged);
    _draftBinder.dispose();
    _focusedSession?.notifyBlur();
    _scrollToBottomSignal.dispose();
    _tuiScrollToBottomVisible.dispose();
    _tuiBottomChromeHeight.dispose();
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

  void _handleThemeControllerChanged() {
    final chatMode = widget.themeController.terminalChatMode;
    if (chatMode == _lastTerminalChatMode) {
      return;
    }
    _lastTerminalChatMode = chatMode;
    final active = widget.workspace.activeSession;
    if (active == null || active.lastTabClosed) {
      _cancelColdChatHoldTimers(resetTimeout: true);
      _cancelHarnessChatGraceTimer(resetTimeout: true);
      return;
    }
    _syncAgentWebForSession(active);
    if (mounted) {
      setState(() {});
    }
  }

  void _handleWorkspaceChanged() => _syncWorkspace();

  void _syncWorkspace({bool notifyComments = true}) {
    final active = widget.workspace.activeSession;
    if (active == null) {
      _cancelPendingComposeEnter();
      _exitingForLastTabClosed = false;
      _cancelColdChatHoldTimers(resetTimeout: true);
      _cancelHarnessChatGraceTimer(resetTimeout: true);
      _clearAgentWebSlot();
      _allowInputLineWhileBlocked = false;
      _blockedScopeKey = null;
      _dismissedWhileBlockedScopeKey = null;
      _dismissNextBlockedPill();
      _wasActiveTabBlocked = false;
      _tuiCommentsController.dismissTransientUi(notify: notifyComments);
      _draftBinder.clearActiveScope();
      return;
    }
    if (active.lastTabClosed) {
      _cancelColdChatHoldTimers(resetTimeout: true);
      _cancelHarnessChatGraceTimer(resetTimeout: true);
      _clearAgentWebSlot();
      if (!_exitingForLastTabClosed && mounted) {
        final route = ModalRoute.of(context);
        if (route == null || route.isActive) {
          _exitingForLastTabClosed = true;
          if (notifyComments) {
            _exitForLastTabClosed(active, route);
          } else {
            if (route != null) {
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
    _syncAgentWebForSession(active);
    final cwd = active.cwd;
    final normalizedCwd = cwd == null ? '' : normalizeFolderPath(cwd);
    if (normalizedCwd.isNotEmpty) {
      final folderKey = '${active.host.id}:$normalizedCwd';
      if (folderKey != _lastRecordedFolderKey) {
        _lastRecordedFolderKey = folderKey;
        unawaited(
          widget.themeController.recordTerminalRecentFolder(
            active.host.id,
            normalizedCwd,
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

  String? _resolveSlotChatUrl(
    _MountedAgentWebSlot slot, {
    required bool dark,
    bool embed = true,
    TerminalChatPalette? palette,
    int? tabCount,
  }) {
    return TermState(chatPort: slot.chatPort).resolveChatUrl(
      nodeName: slot.nodeName,
      tab: TerminalTab(id: slot.tabId, title: slot.tabTitle, chat: true),
      dark: dark,
      embed: embed,
      palette: palette,
      tabCount: tabCount,
    );
  }

  _MountedAgentWebSlot _slotFor(
    TerminalSessionController session,
    TerminalTab tab,
  ) => (
    nodeId: session.host.id,
    nodeName: session.host.name,
    tabId: tab.id,
    tabTitle: tab.title,
    chatPort: session.chatPort,
  );

  bool _shouldHoldForColdInitialState(TerminalSessionController session) {
    if (!widget.themeController.terminalChatMode ||
        session.lastTabClosed ||
        session.hasLiveState ||
        session.isCtrlDegraded) {
      return false;
    }
    final status = session.status;
    if (status == TerminalConnectionStatus.connected) {
      if (widget.deps.coldChatStateTimeout <= Duration.zero) {
        return false;
      }
      return !identical(_coldChatStateTimedOutSession, session);
    }
    return status == TerminalConnectionStatus.idle ||
        (status == TerminalConnectionStatus.connecting &&
            !session.isReconnecting);
  }

  void _cancelColdChatHoldTimers({bool resetTimeout = false}) {
    _coldChatStateTimer?.cancel();
    _coldChatStateTimer = null;
    _coldChatStateTimerSession = null;
    if (resetTimeout) {
      _coldChatStateTimedOutSession = null;
    }
    _coldConnectingIndicatorTimer?.cancel();
    _coldConnectingIndicatorTimer = null;
    _coldConnectingIndicatorSession = null;
    _showColdConnectingIndicator = false;
  }

  void _syncColdChatHoldTimers(
    TerminalSessionController? session, {
    required bool isColdHold,
  }) {
    if (_coldChatStateTimedOutSession != null &&
        (!identical(session, _coldChatStateTimedOutSession) ||
            session == null ||
            session.status != TerminalConnectionStatus.connected ||
            session.hasLiveState ||
            session.isCtrlDegraded ||
            session.lastTabClosed ||
            !widget.themeController.terminalChatMode)) {
      _coldChatStateTimedOutSession = null;
    }
    if (session == null || !isColdHold) {
      _cancelColdChatHoldTimers();
      return;
    }
    if (!identical(_coldConnectingIndicatorSession, session)) {
      _coldConnectingIndicatorTimer?.cancel();
      _coldConnectingIndicatorTimer = null;
      _coldConnectingIndicatorSession = session;
      _showColdConnectingIndicator = false;
    }
    if (!_showColdConnectingIndicator &&
        _coldConnectingIndicatorTimer == null) {
      final delay = widget.deps.coldChatConnectingDelay;
      if (delay <= Duration.zero) {
        _showColdConnectingIndicator = true;
      } else {
        _coldConnectingIndicatorTimer = Timer(delay, () {
          _coldConnectingIndicatorTimer = null;
          if (!mounted ||
              !identical(widget.workspace.activeSession, session) ||
              !_shouldHoldForColdInitialState(session)) {
            return;
          }
          setState(() {
            _showColdConnectingIndicator = true;
          });
        });
      }
    }
    if (session.status != TerminalConnectionStatus.connected) {
      _coldChatStateTimer?.cancel();
      _coldChatStateTimer = null;
      _coldChatStateTimerSession = null;
      return;
    }
    if (identical(_coldChatStateTimerSession, session) &&
        _coldChatStateTimer != null) {
      return;
    }
    _coldChatStateTimer?.cancel();
    _coldChatStateTimerSession = session;
    final timeout = widget.deps.coldChatStateTimeout;
    _coldChatStateTimer = Timer(timeout, () {
      _coldChatStateTimer = null;
      _coldChatStateTimerSession = null;
      if (!mounted || !identical(widget.workspace.activeSession, session)) {
        return;
      }
      _coldChatStateTimedOutSession = session;
      _coldConnectingIndicatorTimer?.cancel();
      _coldConnectingIndicatorTimer = null;
      _coldConnectingIndicatorSession = null;
      _showColdConnectingIndicator = false;
      _syncAgentWebForSession(session);
      setState(() {});
    });
  }

  void _cancelHarnessChatGraceTimer({bool resetTimeout = false}) {
    _harnessChatGraceTimer?.cancel();
    _harnessChatGraceTimer = null;
    _harnessChatGraceTimerSession = null;
    _harnessChatGraceTimerTabId = null;
    if (resetTimeout) {
      _harnessChatGraceTimedOutSession = null;
      _harnessChatGraceTimedOutTabId = null;
    }
  }

  bool _isSessionDisconnectedForChatHold(TerminalSessionController session) =>
      session.status == TerminalConnectionStatus.disconnected ||
      session.status == TerminalConnectionStatus.failed ||
      (session.status == TerminalConnectionStatus.connecting &&
          session.isReconnecting);

  bool _isHarnessChatGraceActive(
    TerminalSessionController session,
    String tabId,
  ) {
    if (!widget.themeController.terminalChatMode ||
        session.chatPort <= 0 ||
        widget.deps.harnessLaunchChatGraceTimeout <= Duration.zero ||
        _isSessionDisconnectedForChatHold(session)) {
      return false;
    }
    if (session.launchingHarnessTabId != tabId) {
      return false;
    }
    return !(identical(_harnessChatGraceTimedOutSession, session) &&
        _harnessChatGraceTimedOutTabId == tabId);
  }

  void _syncHarnessChatGraceTimer(
    TerminalSessionController? session, {
    required String? tabId,
  }) {
    if (_harnessChatGraceTimedOutSession != null &&
        (!identical(session, _harnessChatGraceTimedOutSession) ||
            session == null ||
            session.launchingHarnessTabId != _harnessChatGraceTimedOutTabId ||
            !widget.themeController.terminalChatMode)) {
      _harnessChatGraceTimedOutSession = null;
      _harnessChatGraceTimedOutTabId = null;
    }
    if (session == null || tabId == null) {
      _cancelHarnessChatGraceTimer();
      return;
    }
    if (identical(_harnessChatGraceTimerSession, session) &&
        _harnessChatGraceTimerTabId == tabId &&
        _harnessChatGraceTimer != null) {
      return;
    }
    _harnessChatGraceTimer?.cancel();
    _harnessChatGraceTimerSession = session;
    _harnessChatGraceTimerTabId = tabId;
    final timeout = widget.deps.harnessLaunchChatGraceTimeout;
    _harnessChatGraceTimer = Timer(timeout, () {
      _harnessChatGraceTimer = null;
      _harnessChatGraceTimerSession = null;
      _harnessChatGraceTimerTabId = null;
      if (!mounted || !identical(widget.workspace.activeSession, session)) {
        return;
      }
      _harnessChatGraceTimedOutSession = session;
      _harnessChatGraceTimedOutTabId = tabId;
      _syncAgentWebForSession(session);
      setState(() {});
    });
  }

  /// Resolves the effective target tab for Chat mode on [session].
  ///
  /// While [session] is still performing a cold initial connect (before the
  /// first live control `TermState` arrives) and `terminalChatMode`
  /// is enabled, holds the below-header cover (`isColdInitialHold: true`) so
  /// snapshot tabs (`chat: false`) and raw TUI frames never flash or pop the
  /// soft keyboard before Chat availability is known.
  ///
  /// When [session.isSwitchingTab] targets a pending harness tab placeholder
  /// (`tunn-pending-tab:N` with a non-shell harness app), holds the solid
  /// themed canvas while `POST /ext/app/v1/muxer/tabs` is in flight so plain TUI
  /// frames never flash before Chat attaches; plain shell launches release
  /// directly to Terminal TUI with zero delay.
  ///
  /// When [session.isSwitchingTab] targets a concrete (non-pending)
  /// `switchingTabId`, looks up that tab in `session.tabs` so frame 0 mounts
  /// the target tab directly instead of stale `activeTab`. If the target tab
  /// is not in `session.tabs` yet — or was just launched as a chat harness
  /// whose initial `TermState` still reports `chat: false` on an older node —
  /// holds cleanly on the solid themed canvas until `chat: true` arrives or
  /// the bounded grace timer expires.
  ({
    TerminalTab? tab,
    String? resolvedTabId,
    bool holdCanvasForUnpolledSwitch,
    bool isColdInitialHold,
    String? harnessChatGraceTabId,
  })
  _resolveChatTarget(TerminalSessionController session) {
    if (session.lastTabClosed) {
      return (
        tab: null,
        resolvedTabId: null,
        holdCanvasForUnpolledSwitch: false,
        isColdInitialHold: false,
        harnessChatGraceTabId: null,
      );
    }
    final switchingId = session.switchingTabId;
    final hasSwitchingId =
        session.isSwitchingTab && switchingId != null && switchingId.isNotEmpty;
    final hasPendingSwitchTarget =
        hasSwitchingId && TerminalSessionController.isPendingTabId(switchingId);
    final hasConcreteSwitchTarget =
        hasSwitchingId &&
        !TerminalSessionController.isPendingTabId(switchingId);
    if (_shouldHoldForColdInitialState(session)) {
      return (
        tab: null,
        resolvedTabId: hasConcreteSwitchTarget
            ? switchingId
            : session.activeTab?.id,
        holdCanvasForUnpolledSwitch: true,
        isColdInitialHold: true,
        harnessChatGraceTabId: null,
      );
    }
    final isDisconnected = _isSessionDisconnectedForChatHold(session);
    if (hasPendingSwitchTarget) {
      TerminalTab? pendingTab;
      for (final tab in session.tabs) {
        if (tab.id == switchingId) {
          pendingTab = tab;
          break;
        }
      }
      final isPendingHarness =
          (pendingTab != null && isChatHarnessLaunch(pendingTab.app)) ||
          session.launchingHarnessTabId == switchingId;
      if (isPendingHarness &&
          widget.themeController.terminalChatMode &&
          session.chatPort > 0 &&
          !isDisconnected) {
        return (
          tab: null,
          resolvedTabId: switchingId,
          holdCanvasForUnpolledSwitch: true,
          isColdInitialHold: false,
          harnessChatGraceTabId: null,
        );
      }
      return (
        tab: null,
        resolvedTabId: switchingId,
        holdCanvasForUnpolledSwitch: false,
        isColdInitialHold: false,
        harnessChatGraceTabId: null,
      );
    }
    if (hasConcreteSwitchTarget) {
      TerminalTab? found;
      if (!session.isUsingSnapshotTabs) {
        for (final tab in session.tabs) {
          if (tab.id == switchingId) {
            found = tab;
            break;
          }
        }
      }
      if (found != null) {
        if (session.resolveChatUrl(tab: found, dark: true) != null) {
          return (
            tab: found,
            resolvedTabId: found.id,
            holdCanvasForUnpolledSwitch: false,
            isColdInitialHold: false,
            harnessChatGraceTabId: null,
          );
        }
        if (_isHarnessChatGraceActive(session, found.id)) {
          return (
            tab: null,
            resolvedTabId: found.id,
            holdCanvasForUnpolledSwitch: true,
            isColdInitialHold: false,
            harnessChatGraceTabId: found.id,
          );
        }
        return (
          tab: null,
          resolvedTabId: found.id,
          holdCanvasForUnpolledSwitch: false,
          isColdInitialHold: false,
          harnessChatGraceTabId: null,
        );
      }
      if (widget.themeController.terminalChatMode &&
          session.chatPort > 0 &&
          !isDisconnected) {
        return (
          tab: null,
          resolvedTabId: switchingId,
          holdCanvasForUnpolledSwitch: true,
          isColdInitialHold: false,
          harnessChatGraceTabId: null,
        );
      }
      return (
        tab: null,
        resolvedTabId: switchingId,
        holdCanvasForUnpolledSwitch: false,
        isColdInitialHold: false,
        harnessChatGraceTabId: null,
      );
    }

    final activeTab = session.activeTab;
    if (activeTab != null &&
        session.resolveChatUrl(tab: activeTab, dark: true) != null) {
      return (
        tab: activeTab,
        resolvedTabId: activeTab.id,
        holdCanvasForUnpolledSwitch: false,
        isColdInitialHold: false,
        harnessChatGraceTabId: null,
      );
    }
    if (activeTab != null &&
        TerminalSessionController.isPendingTabId(activeTab.id) &&
        (isChatHarnessLaunch(activeTab.app) ||
            session.launchingHarnessTabId == activeTab.id) &&
        widget.themeController.terminalChatMode &&
        session.chatPort > 0 &&
        !isDisconnected) {
      return (
        tab: null,
        resolvedTabId: activeTab.id,
        holdCanvasForUnpolledSwitch: true,
        isColdInitialHold: false,
        harnessChatGraceTabId: null,
      );
    }
    if (activeTab != null && _isHarnessChatGraceActive(session, activeTab.id)) {
      return (
        tab: null,
        resolvedTabId: activeTab.id,
        holdCanvasForUnpolledSwitch: true,
        isColdInitialHold: false,
        harnessChatGraceTabId: activeTab.id,
      );
    }
    return (
      tab: null,
      resolvedTabId: activeTab?.id,
      holdCanvasForUnpolledSwitch: false,
      isColdInitialHold: false,
      harnessChatGraceTabId: null,
    );
  }

  void _clearAgentWebSlot({bool deactivate = true}) {
    if (deactivate) {
      _agentWebActive = false;
      _holdingChatSwitchCanvas = false;
      _cancelColdChatHoldTimers();
      _cancelHarnessChatGraceTimer();
    }
    _mountedAgentWebSlot = null;
  }

  void _maybePreloadAgentWebForSession(TerminalSessionController? active) {
    if (!mounted ||
        _mountedAgentWebSlot != null ||
        active == null ||
        active.lastTabClosed) {
      return;
    }
    final target = _resolveChatTarget(active);
    final targetTab = target.tab;
    if (targetTab == null) {
      return;
    }
    final activate = widget.themeController.terminalChatMode;
    setState(() {
      _mountedAgentWebSlot = _slotFor(active, targetTab);
      if (activate) {
        _agentWebActive = true;
        _holdingChatSwitchCanvas = false;
      }
    });
    if (activate) {
      _dismissKeyboard();
    }
  }

  void _scheduleAgentWebPreload() {
    if (_agentWebPreloadScheduled || !mounted) {
      return;
    }
    _agentWebPreloadScheduled = true;
    WidgetsBinding.instance.addPostFrameCallback((_) {
      _agentWebPreloadScheduled = false;
      if (!mounted) {
        return;
      }
      _maybePreloadAgentWebForSession(widget.workspace.activeSession);
    });
  }

  void _syncAgentWebForSession(TerminalSessionController active) {
    final target = _resolveChatTarget(active);
    final targetTab = target.tab;
    final liveAvailable = targetTab != null;
    final preferChat = widget.themeController.terminalChatMode;
    final slot = _mountedAgentWebSlot;

    _syncColdChatHoldTimers(active, isColdHold: target.isColdInitialHold);
    _syncHarnessChatGraceTimer(active, tabId: target.harnessChatGraceTabId);

    if (target.holdCanvasForUnpolledSwitch) {
      _holdingChatSwitchCanvas = true;
      _agentWebActive = false;
      if (slot != null && active.host.id != slot.nodeId) {
        _mountedAgentWebSlot = null;
      }
      _dismissKeyboard();
      return;
    }

    final wasHoldingCanvas = _holdingChatSwitchCanvas;
    _holdingChatSwitchCanvas = false;

    if (slot == null) {
      if (liveAvailable) {
        if (preferChat) {
          _mountedAgentWebSlot = _slotFor(active, targetTab);
          _agentWebActive = true;
          _dismissKeyboard();
          return;
        }
        _agentWebActive = false;
        // Defer cold Offstage pre-load by one frame so it never delays VT
        // terminal first paint.
        _scheduleAgentWebPreload();
        return;
      }
      _agentWebActive = false;
      if (wasHoldingCanvas && mounted && active.isConnected) {
        WidgetsBinding.instance.addPostFrameCallback((_) {
          if (mounted &&
              !_agentWebActive &&
              !_holdingChatSwitchCanvas &&
              identical(widget.workspace.activeSession, active) &&
              active.isConnected) {
            _focusTerminalIfDirect();
          }
        });
      }
      return;
    }

    final sameNode = active.host.id == slot.nodeId;
    final sameTab = sameNode && target.resolvedTabId == slot.tabId;

    if (sameTab) {
      if (liveAvailable) {
        _mountedAgentWebSlot = _slotFor(active, targetTab);
        if (preferChat && !_agentWebActive) {
          _agentWebActive = true;
          _dismissKeyboard();
        }
      } else if (!_agentWebActive) {
        // Same-tab chat ended while viewing Terminal: clear offstage slot
        // cleanly (native TunnBrowserViewPool parks the node WebView).
        _clearAgentWebSlot();
      }
      // Same-tab agent-exit grace: while actively viewing Standalone Chat, do
      // not abruptly kick the user out when `chat` flips `true -> false`; keep
      // the mounted slot on its last URL until they tap the header toggle or
      // switch tabs.
      return;
    }

    // Switched to a different tab or node.
    if (liveAvailable) {
      if (sameNode || _agentWebActive || preferChat) {
        // On the same node (in either Terminal or Chat mode), or whenever the
        // user prefers Chat, update the slot in-place so the single node-level
        // WebView updates its `#/pane/<id>` hash immediately (even Offstage).
        _mountedAgentWebSlot = _slotFor(active, targetTab);
        if (preferChat && !_agentWebActive) {
          _agentWebActive = true;
          _dismissKeyboard();
        }
        return;
      }
      // Cross-node switch while in Terminal mode: park old node's WebView and
      // defer cold pre-load for the new node until after first paint.
      _clearAgentWebSlot(deactivate: false);
      _scheduleAgentWebPreload();
      return;
    }

    // Plain shell tab or non-chat node: exit Chat if active and clear slot
    // without releasing the node's pooled native WebView or clearing the
    // user's persisted `terminalChatMode` preference.
    final wasActive = _agentWebActive || wasHoldingCanvas;
    _clearAgentWebSlot();
    if (wasActive && mounted && active.isConnected) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted &&
            !_agentWebActive &&
            !_holdingChatSwitchCanvas &&
            identical(widget.workspace.activeSession, active) &&
            active.isConnected) {
          _focusTerminalIfDirect();
        }
      });
    }
  }

  void _handleAgentWebToggle() {
    final active = widget.workspace.activeSession;
    final holdingCanvas =
        _holdingChatSwitchCanvas ||
        (active != null &&
            _resolveChatTarget(active).holdCanvasForUnpolledSwitch);
    if (_agentWebActive || holdingCanvas) {
      _exitAgentWeb();
      return;
    }
    final targetTab = active == null ? null : _resolveChatTarget(active).tab;
    if (active == null || targetTab == null) {
      return;
    }
    setState(() {
      _agentWebActive = true;
      _holdingChatSwitchCanvas = false;
      _mountedAgentWebSlot = _slotFor(active, targetTab);
    });
    unawaited(widget.themeController.setTerminalChatMode(true));
    _dismissKeyboard();
  }

  void _exitAgentWeb() {
    final active = widget.workspace.activeSession;
    final holdingCanvas =
        _holdingChatSwitchCanvas ||
        (active != null &&
            _resolveChatTarget(active).holdCanvasForUnpolledSwitch);
    if (!_agentWebActive && !holdingCanvas) {
      return;
    }
    final activeTab = active?.activeTab;
    final slot = _mountedAgentWebSlot;
    final keepOffstage =
        slot != null &&
        active != null &&
        activeTab != null &&
        active.host.id == slot.nodeId &&
        activeTab.id == slot.tabId &&
        active.resolveChatUrl(tab: activeTab, dark: true) != null;
    _cancelColdChatHoldTimers(resetTimeout: true);
    _cancelHarnessChatGraceTimer(resetTimeout: true);
    setState(() {
      _agentWebActive = false;
      _holdingChatSwitchCanvas = false;
      if (!keepOffstage) {
        _mountedAgentWebSlot = null;
      }
    });
    unawaited(widget.themeController.setTerminalChatMode(false));
    active?.clearLaunchingHarnessTab();
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (mounted) {
        _focusTerminalIfDirect();
      }
    });
  }

  void _reloadAgentWeb() {
    if (_mountedAgentWebSlot == null) {
      return;
    }
    unawaited(HapticFeedback.selectionClick());
    setState(() {
      _agentWebReloadToken += 1;
    });
    showTunnToast(context, 'Reloading chat…');
  }

  Future<void> _handleAgentWebBackPop(bool didPop, Object? _) async {
    if (didPop || _handlingAgentWebBack) {
      return;
    }
    _handlingAgentWebBack = true;
    try {
      final dismissed = await _agentWebController.dismissEmbeddedOverlay();
      if (dismissed || !mounted) {
        return;
      }
      final route = ModalRoute.of(context);
      if (route != null && !route.isCurrent) {
        return;
      }
      final navigator = Navigator.of(context);
      if (navigator.canPop()) {
        navigator.pop();
      }
    } finally {
      _handlingAgentWebBack = false;
    }
  }

  void _handleTuiScrollToBottomVisibilityChanged(bool visible) {
    if (!mounted || _tuiScrollToBottomVisible.value == visible) {
      return;
    }
    _tuiScrollToBottomVisible.value = visible;
  }

  void _handleTuiBottomChromeHeightChanged(double height) {
    if (!mounted) {
      return;
    }
    final current = _tuiBottomChromeHeight.value;
    if (current != null && (current - height).abs() <= 0.01) {
      return;
    }
    _tuiBottomChromeHeight.value = height;
  }

  void _handleAgentWebOpenLink(String rawUrl) {
    if (!mounted || !_agentWebActive || !_isTopRoute) {
      return;
    }
    final activeSession = widget.workspace.activeSession;
    final slot = _mountedAgentWebSlot;
    if (activeSession == null ||
        slot == null ||
        activeSession.host.id != slot.nodeId) {
      return;
    }
    final action = resolveTerminalChatLink(
      rawUrl,
      nodeName: slot.nodeName,
      chatPort: slot.chatPort,
    );
    switch (action) {
      case TerminalChatTabsAction():
        if (!activeSession.hasMuxer) {
          return;
        }
        _dismissKeyboard();
        unawaited(_openTabSelector(activeSession));
      case TerminalChatFileLinkAction(:final target):
        unawaited(_handleTerminalFilePathTap(activeSession, target));
      case TerminalChatUrlLinkAction(:final url):
        unawaited(_handleTerminalUrlTap(url));
      case null:
        return;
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
    final target = !_effectiveInputLineMode(active);
    if (target) {
      _allowInputLineWhileBlocked = blocked;
      _blockedScopeKey = blocked && active != null
          ? TerminalComposeDraftBinder.scopeKeyOf(active)
          : null;
      _temporaryInputLineMode = false;
    } else {
      _allowInputLineWhileBlocked = false;
      _blockedScopeKey = null;
      _temporaryInputLineMode = false;
    }
    if (widget.themeController.terminalInputLineMode != target) {
      unawaited(widget.themeController.setTerminalInputLineMode(target));
    } else {
      setState(() {});
    }
    if (target) {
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
                    widget.deps.onSelectBlockedTarget != null;
                final activeTuiComments = _tuiCommentsController
                    .commentsForScope(activeScopeKey);
                final activeTuiDraft = _tuiCommentsController.activeDraft;
                final showTuiCommentsTray = _tuiCommentsController
                    .showTrayForScope(activeScopeKey);
                final dark = brightness == Brightness.dark;
                final chatPalette = terminalChatPaletteFor(palette, brightness);
                final chatTarget = _resolveChatTarget(activeSession);
                final targetTab = chatTarget.tab;
                final liveChatUrl = targetTab == null
                    ? null
                    : activeSession.resolveChatUrl(
                        tab: targetTab,
                        dark: dark,
                        embed: true,
                        palette: chatPalette,
                      );
                final slot = _mountedAgentWebSlot;
                final slotTabCount =
                    slot != null &&
                        activeSession.host.id == slot.nodeId &&
                        activeSession.hasMuxer
                    ? activeSession.tabs.length
                    : null;
                final slotEmbedUrl = slot == null
                    ? null
                    : _resolveSlotChatUrl(
                        slot,
                        dark: dark,
                        embed: true,
                        palette: chatPalette,
                        tabCount: slotTabCount,
                      );
                final showAgentWeb = _agentWebActive && slotEmbedUrl != null;
                final showChatSwitchCanvas =
                    !showAgentWeb && chatTarget.holdCanvasForUnpolledSwitch;
                final showColdConnectingIndicator =
                    showChatSwitchCanvas &&
                    chatTarget.isColdInitialHold &&
                    _showColdConnectingIndicator;
                final coldConnectingTargetName =
                    (activeSession.switchingTabTitle?.trim().isNotEmpty ??
                        false)
                    ? activeSession.switchingTabTitle!.trim()
                    : activeSession.title.trim();
                final coldConnectingTitle = coldConnectingTargetName.isEmpty
                    ? 'Connecting…'
                    : 'Connecting to $coldConnectingTargetName…';
                final coverTerminalPane = showAgentWeb || showChatSwitchCanvas;
                final keepAgentWebMounted =
                    slot != null && slotEmbedUrl != null;
                final floatingWindows = widget.workspace.floatingWindows;
                final floatingItems = floatingWindows.itemsForNode(
                  activeSession.host.id,
                );
                final isTerminalLive =
                    resolveTerminalOverlayState(activeSession)
                        is TerminalOverlayLive;
                final showFloatingDock =
                    floatingItems.isNotEmpty &&
                    !showChatSwitchCanvas &&
                    (showAgentWeb || isTerminalLive);
                Widget buildHeader(String backTooltip) => TerminalHeader(
                  session: activeSession,
                  palette: palette,
                  brightness: brightness,
                  onBack: () => Navigator.of(context).pop(),
                  backTooltip: backTooltip,
                  onOpenFiles: () => unawaited(_openFilesPanel(activeSession)),
                  onOpenTabs: () => unawaited(_openTabSelector(activeSession)),
                  onTapResuming: () => unawaited(
                    _openRecoverySheet(
                      activeSession,
                      TerminalRecoveryMode.linkResuming,
                    ),
                  ),
                  autoResize: widget.themeController.terminalAutoResize,
                  onToggleAutoResize: _handleAutoResizeToggle,
                  inputLineActive: inputLineActive,
                  onToggleKeyboardCompose: _handleKeyboardComposeToggle,
                  agentWebActive: coverTerminalPane,
                  onToggleAgentWeb: (coverTerminalPane || liveChatUrl != null)
                      ? _handleAgentWebToggle
                      : null,
                  onLongPressAgentWeb: showAgentWeb ? _reloadAgentWeb : null,
                );
                final interceptAgentWebBack =
                    defaultTargetPlatform == TargetPlatform.android &&
                    showAgentWeb;
                return PopScope(
                  canPop: !interceptAgentWebBack,
                  onPopInvokedWithResult: _handleAgentWebBackPop,
                  child: SafeArea(
                    child: Stack(
                      fit: StackFit.expand,
                      children: [
                        Column(
                          children: [
                            if (widget.deps.backTooltipListenable
                                case final backTooltipListenable?)
                              ValueListenableBuilder<String>(
                                valueListenable: backTooltipListenable,
                                builder: (context, backTooltip, _) =>
                                    buildHeader(backTooltip),
                              )
                            else
                              buildHeader(widget.deps.backTooltip),
                            Expanded(
                              child: Stack(
                                fit: StackFit.expand,
                                children: [
                                  IgnorePointer(
                                    ignoring: coverTerminalPane,
                                    child: ExcludeSemantics(
                                      excluding: coverTerminalPane,
                                      child: ExcludeFocus(
                                        excluding: coverTerminalPane,
                                        child: TerminalPane(
                                          session: activeSession,
                                          suppressSwitchingOverlay:
                                              coverTerminalPane,
                                          style: TerminalPaneStyle(
                                            palette: palette,
                                            brightness: brightness,
                                            fontFamily: widget
                                                .themeController
                                                .terminalFont
                                                .fontFamily,
                                            fontSize: widget
                                                .themeController
                                                .terminalFontSize,
                                            onFontSizeChanged: (fontSize) {
                                              unawaited(
                                                widget.themeController
                                                    .setTerminalFontSize(
                                                      fontSize,
                                                    ),
                                              );
                                            },
                                            terminalMouseInput: widget
                                                .themeController
                                                .terminalMouseInput,
                                            autoResize: widget
                                                .themeController
                                                .terminalAutoResize,
                                          ),
                                          input: TerminalPaneInput(
                                            keyboardRows: widget
                                                .themeController
                                                .terminalKeyboardRows,
                                            focusNode: _focusNode,
                                            scrollController:
                                                _terminalScrollController,
                                            scrollToBottomSignal:
                                                _scrollToBottomSignal,
                                            onScrollToBottom:
                                                _snapTerminalToBottom,
                                            composeController:
                                                _composeController,
                                            composeFocusNode: _composeFocusNode,
                                            inputLineActive: inputLineActive,
                                            keyboardUp: keyboardUp,
                                            keyboardInset: keyboardInset,
                                            hasRecentScreenshot:
                                                _recentScreenshotBytes != null,
                                            queuedCommentCount:
                                                activeTuiComments.length,
                                          ),
                                          callbacks: TerminalPaneCallbacks(
                                            onTapTerminal: () {
                                              _tapResolutionGeneration += 1;
                                              activeSession.notifyFocus(
                                                force: true,
                                              );
                                              if (!widget
                                                      .workspace
                                                      .floatingWindows
                                                      .tucked &&
                                                  widget
                                                      .workspace
                                                      .floatingWindows
                                                      .hasItemsForNode(
                                                        activeSession.host.id,
                                                      )) {
                                                widget.workspace.floatingWindows
                                                    .setTucked(true);
                                              }
                                              if (inputLineActive) {
                                                _dismissKeyboard();
                                              }
                                            },
                                            onTapUrl:
                                                widget.deps.onOpenBrowserUrl ==
                                                    null
                                                ? null
                                                : (url) {
                                                    if (!mounted ||
                                                        !_isTopRoute) {
                                                      return;
                                                    }
                                                    unawaited(
                                                      _handleTerminalUrlTap(
                                                        url,
                                                      ),
                                                    );
                                                  },
                                            onTapFilePath: (target) =>
                                                unawaited(
                                                  _handleTerminalFilePathTap(
                                                    activeSession,
                                                    target,
                                                  ),
                                                ),
                                            onClaimPlainTextFilePath:
                                                (target) =>
                                                    _claimPlainTextFilePathTap(
                                                      activeSession,
                                                      target,
                                                    ),
                                            onInvalidateTapResolution:
                                                _invalidateTapResolution,
                                            onComposeSend: (line) =>
                                                _handleComposeSend(
                                                  activeSession,
                                                  line,
                                                ),
                                            onComposeInsert: (text) =>
                                                _handleComposeInsert(
                                                  activeSession,
                                                  text,
                                                ),
                                            onOpenTabs: () => unawaited(
                                              _openTabSelector(activeSession),
                                            ),
                                            onDismissKeyboard: _dismissKeyboard,
                                            onDismissBlockedKeypad:
                                                _handleDismissBlockedKeypad,
                                            onShowBlockedKeyboard:
                                                _handleShowBlockedKeyboard,
                                            onUpload: () => unawaited(
                                              _handleUploadTap(activeSession),
                                            ),
                                            onUploadLongPress: () => unawaited(
                                              _openUploadFlow(
                                                activeSession,
                                                source:
                                                    TerminalUploadSource.file,
                                              ),
                                            ),
                                            onComposeImageInserted:
                                                (
                                                  bytes,
                                                  mimeType,
                                                  uri,
                                                ) => unawaited(
                                                  _handleComposeImageInserted(
                                                    activeSession,
                                                    bytes,
                                                    mimeType,
                                                    uri,
                                                  ),
                                                ),
                                            onComposeLargeTextPasted: (text) =>
                                                unawaited(
                                                  _handleComposeLargeTextPasted(
                                                    activeSession,
                                                    text,
                                                  ),
                                                ),
                                            onCommentSelection:
                                                _openTuiCommentSelection,
                                            onOpenComments:
                                                _openTuiCommentsTray,
                                          ),
                                          nextBlocked: TerminalPaneNextBlocked(
                                            targets: blockedTargets,
                                            showPill: showNextBlockedPill,
                                            onSelectTarget:
                                                widget
                                                        .deps
                                                        .onSelectBlockedTarget ==
                                                    null
                                                ? null
                                                : _handleSelectBlockedTarget,
                                            onDismissPill:
                                                _handleDismissNextBlockedPill,
                                          ),
                                          onScrollToBottomVisibilityChanged:
                                              _handleTuiScrollToBottomVisibilityChanged,
                                          onBottomChromeHeightChanged:
                                              _handleTuiBottomChromeHeightChanged,
                                        ),
                                      ),
                                    ),
                                  ),
                                  if (showChatSwitchCanvas)
                                    Positioned.fill(
                                      child: ColoredBox(
                                        key: TerminalPage
                                            .agentWebSwitchCanvasKey,
                                        color: palette.canvasFor(brightness),
                                        child: showColdConnectingIndicator
                                            ? TunnSurfaceOverlay(
                                                key: TerminalPage
                                                    .agentWebColdConnectingKey,
                                                backgroundColor: palette
                                                    .canvasFor(brightness),
                                                loading: true,
                                                framedIndicator: true,
                                                title: coldConnectingTitle,
                                              )
                                            : const SizedBox.expand(),
                                      ),
                                    ),
                                  if (keepAgentWebMounted)
                                    Positioned.fill(
                                      child: Offstage(
                                        offstage: !showAgentWeb,
                                        child: TerminalAgentWebOverlay(
                                          key: ValueKey(
                                            'agent-web:${slot.nodeId}',
                                          ),
                                          request: TerminalAgentWebViewRequest(
                                            url: slotEmbedUrl,
                                            nodeId: slot.nodeId,
                                            nodeName: slot.nodeName,
                                            tabId: slot.tabId,
                                            tabTitle: slot.tabTitle,
                                            reloadToken: _agentWebReloadToken,
                                            onOpenLink: _handleAgentWebOpenLink,
                                            isVisible: showAgentWeb,
                                            controller: _agentWebController,
                                          ),
                                          palette: palette,
                                          brightness: brightness,
                                          onReturnToTerminal: _exitAgentWeb,
                                          webViewBuilder:
                                              widget.deps.agentWebViewBuilder,
                                        ),
                                      ),
                                    ),
                                  if (showFloatingDock)
                                    Positioned.fill(
                                      child: ValueListenableBuilder<double?>(
                                        valueListenable: _tuiBottomChromeHeight,
                                        builder:
                                            (
                                              context,
                                              measuredBottomHeight,
                                              child,
                                            ) {
                                              final fallbackBottomHeight =
                                                  TerminalKeyboardBar.collapsedHeight(
                                                    rows: widget
                                                        .themeController
                                                        .terminalKeyboardRows,
                                                    bottomSafePadding:
                                                        MediaQuery.paddingOf(
                                                          context,
                                                        ).bottom,
                                                  );
                                              final bottomInset = showAgentWeb
                                                  ? 0.0
                                                  : (measuredBottomHeight ??
                                                        fallbackBottomHeight);
                                              return Padding(
                                                padding: EdgeInsets.only(
                                                  bottom: bottomInset,
                                                ),
                                                child: child,
                                              );
                                            },
                                        child: ValueListenableBuilder<bool>(
                                          valueListenable:
                                              _tuiScrollToBottomVisible,
                                          builder:
                                              (
                                                context,
                                                scrollToBottomVisible,
                                                _,
                                              ) => TerminalFloatingDock(
                                                items: floatingItems,
                                                edge: floatingWindows.edge,
                                                verticalFraction:
                                                    floatingWindows
                                                        .verticalFraction,
                                                tucked: floatingWindows.tucked,
                                                avoidBottomRightButton:
                                                    showAgentWeb ||
                                                    scrollToBottomVisible,
                                                palette: palette,
                                                brightness: brightness,
                                                onDockPositionChanged:
                                                    (edge, fraction) =>
                                                        floatingWindows
                                                            .setDockPosition(
                                                              edge: edge,
                                                              verticalFraction:
                                                                  fraction,
                                                            ),
                                                onTuckedChanged:
                                                    floatingWindows.setTucked,
                                                onRestoreItem: (item) =>
                                                    unawaited(
                                                      _restoreFloatingItem(
                                                        activeSession,
                                                        item,
                                                      ),
                                                    ),
                                                onOpenSwitcher: () => unawaited(
                                                  _openFloatingSwitcher(
                                                    activeSession,
                                                  ),
                                                ),
                                                onDismissItem: (item) {
                                                  floatingWindows.removeItem(
                                                    activeSession.host.id,
                                                    item.id,
                                                  );
                                                },
                                                onDismissAll: () {
                                                  floatingWindows.clearNode(
                                                    activeSession.host.id,
                                                  );
                                                },
                                              ),
                                        ),
                                      ),
                                    ),
                                ],
                              ),
                            ),
                          ],
                        ),
                        if (!coverTerminalPane)
                          ...buildTerminalInlineCommentsOverlayLayers(
                            context: context,
                            comments: activeTuiComments,
                            activeDraft: activeTuiDraft,
                            showTray: showTuiCommentsTray,
                            sending: _tuiCommentsController.sending,
                            palette: palette,
                            brightness: brightness,
                            commentController:
                                _tuiCommentsController.commentController,
                            summaryController:
                                _tuiCommentsController.summaryController,
                            onCloseTray: _tuiCommentsController.closeTray,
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
                            onCancelDraft: _tuiCommentsController.cancelDraft,
                            onSaveComment: () =>
                                _commitTuiCommentDraft(activeSession),
                            onSendDraftToAgent: () => _commitTuiCommentDraft(
                              activeSession,
                              sendImmediately: true,
                            ),
                            keys: const TerminalInlineCommentsOverlayKeys(
                              trayKey: TerminalPage.tuiCommentsTrayKey,
                              summaryFieldKey:
                                  TerminalPage.tuiCommentsSummaryFieldKey,
                              traySendButtonKey:
                                  TerminalPage.tuiCommentsTraySendButtonKey,
                              clearAllKey:
                                  TerminalPage.tuiCommentsTrayClearButtonKey,
                              removeKeyFor: TerminalPage.tuiCommentRemoveKeyFor,
                              editKeyFor: TerminalPage.tuiCommentEditKeyFor,
                              popoverKey: TerminalPage.tuiCommentPopoverKey,
                              inputKey: TerminalPage.tuiCommentInputKey,
                              submitKey: TerminalPage.tuiCommentSubmitKey,
                              popoverSendButtonKey:
                                  TerminalPage.tuiCommentSendButtonKey,
                            ),
                          ),
                      ],
                    ),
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
