import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_dev_preview_bridge.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_float_route.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_inline_comments.dart';

const String _monoFontFamily = 'AtkynsonMonoNerdFontMono';

/// Draft state for an active inline comment anchored to a selected UI copy /
/// element inside [TerminalDevPreviewOverlay].
class TerminalDevPreviewInlineDraft {
  const TerminalDevPreviewInlineDraft({
    required this.selectedText,
    required this.selector,
    this.initialText = '',
    this.targetKind = TerminalDevPreviewCommentTargetKind.text,
    this.editingCommentId,
  });

  final String selectedText;
  final String selector;
  final String initialText;
  final TerminalDevPreviewCommentTargetKind targetKind;
  final String? editingCommentId;

  TerminalInlineCommentDraft toInlineDraft() {
    return TerminalInlineCommentDraft(
      kind: switch (targetKind) {
        TerminalDevPreviewCommentTargetKind.text =>
          TerminalInlineCommentKind.text,
        TerminalDevPreviewCommentTargetKind.element =>
          TerminalInlineCommentKind.element,
        TerminalDevPreviewCommentTargetKind.screenshot =>
          TerminalInlineCommentKind.screenshot,
      },
      targetLabel: selectedText,
      anchor: selector,
      initialText: initialText,
      editingCommentId: editingCommentId,
    );
  }
}

/// Pushes [TerminalDevPreviewPage] as a full-screen [MaterialPageRoute] with
/// native edge swipe-back and Android system back support.
///
/// Returns `true` when popped via **Float** (minimized to PiP dock), or
/// `false` when popped via the leading Back (`←`) button, iOS edge swipe-back,
/// or Android system back.
Future<bool> showTerminalDevPreview({
  required BuildContext context,
  required ValueListenable<TerminalDevPreviewSession> sessionListenable,
  required AppPalette palette,
  required Brightness brightness,
  TerminalDevPreviewWebViewBridge? bridge,
  Widget? previewBody,
  VoidCallback? onReload,
  VoidCallback? onBookmark,
  bool Function(String url)? isBookmarked,
  Listenable? bookmarkStateListenable,
  VoidCallback? onFloat,
  FutureOr<bool> Function(
    List<TerminalDevPreviewComment> comments, {
    String? summary,
  })?
  onSendComments,
  Future<TerminalDevPreviewComment?> Function()? onCaptureScreenshot,
  ValueChanged<List<TerminalDevPreviewComment>>? onCommentsChanged,
  ValueChanged<String>? onNavigateUrl,
  ValueChanged<MaterialPageRoute<bool>>? onRouteCreated,
  Alignment Function()? floatTargetAlignment,
}) async {
  final route = TerminalFloatablePageRoute<bool>(
    floatTargetAlignment: floatTargetAlignment,
    builder: (_) => TerminalDevPreviewPage(
      sessionListenable: sessionListenable,
      palette: palette,
      brightness: brightness,
      bridge: bridge,
      previewBody: previewBody,
      onReload: onReload,
      onBookmark: onBookmark,
      isBookmarked: isBookmarked,
      bookmarkStateListenable: bookmarkStateListenable,
      onFloat: onFloat,
      onSendComments: onSendComments,
      onCaptureScreenshot: onCaptureScreenshot,
      onCommentsChanged: onCommentsChanged,
      onNavigateUrl: onNavigateUrl,
    ),
  );
  onRouteCreated?.call(route);
  final minimized = await Navigator.of(context).push<bool>(route);
  return minimized ?? false;
}

/// Full-screen route hosting [TerminalDevPreviewOverlay] and reactively
/// rebuilding its top-bar session state from [sessionListenable] and optional
/// [bookmarkStateListenable].
class TerminalDevPreviewPage extends StatelessWidget {
  const TerminalDevPreviewPage({
    required this.sessionListenable,
    required this.palette,
    required this.brightness,
    this.bridge,
    this.previewBody,
    this.onReload,
    this.onBookmark,
    this.isBookmarked,
    this.bookmarkStateListenable,
    this.onFloat,
    this.onSendComments,
    this.onCaptureScreenshot,
    this.onCommentsChanged,
    this.onNavigateUrl,
    super.key,
  });

  final ValueListenable<TerminalDevPreviewSession> sessionListenable;
  final AppPalette palette;
  final Brightness brightness;
  final TerminalDevPreviewWebViewBridge? bridge;
  final Widget? previewBody;
  final VoidCallback? onReload;
  final VoidCallback? onBookmark;
  final bool Function(String url)? isBookmarked;
  final Listenable? bookmarkStateListenable;
  final VoidCallback? onFloat;
  final FutureOr<bool> Function(
    List<TerminalDevPreviewComment> comments, {
    String? summary,
  })?
  onSendComments;
  final Future<TerminalDevPreviewComment?> Function()? onCaptureScreenshot;
  final ValueChanged<List<TerminalDevPreviewComment>>? onCommentsChanged;
  final ValueChanged<String>? onNavigateUrl;

  @override
  Widget build(BuildContext context) {
    final listenable = bookmarkStateListenable == null
        ? sessionListenable
        : Listenable.merge([sessionListenable, bookmarkStateListenable!]);
    return Scaffold(
      backgroundColor: palette.canvasFor(brightness),
      body: ListenableBuilder(
        listenable: listenable,
        builder: (context, _) {
          final session = sessionListenable.value;
          return TerminalDevPreviewOverlay(
            session: session,
            palette: palette,
            brightness: brightness,
            bridge: bridge,
            previewBody: previewBody,
            onReload: onReload,
            onBookmark: onBookmark,
            isBookmarked: isBookmarked?.call(session.url) ?? false,
            onFloat: onFloat,
            onClose: () => unawaited(Navigator.of(context).maybePop(false)),
            onSendComments: onSendComments,
            onCaptureScreenshot: onCaptureScreenshot,
            onCommentsChanged: onCommentsChanged,
            onNavigateUrl: onNavigateUrl,
          );
        },
      ),
    );
  }
}

/// Full-screen, ultra-minimal in-terminal Dev Preview view.
///
/// Designed for mobile-first visual UI, layout, and copy inspection of dev
/// servers detected via #720:
/// - Minimal top bar with a leading Back (`←`) button, `<node>.tunn:<port>`
///   pill with live HMR indicator, reload, minimize-to-float (#756
///   `TerminalFloatingDock`), and open-in-browser actions.
/// - Full-bleed preview canvas accepting an optional live WebView [previewBody]
///   or falling back to a crisp local mock web app canvas with selectable copy,
///   explicit element inspection, and inline comment pin badges.
/// - Thumb-reachable floating action bar at the bottom-right with screenshot
///   markup (#759), explicit Element Picker mode, inline Comment, and a
///   multi-comment review tray for handing all queued items to the agent.
class TerminalDevPreviewOverlay extends StatefulWidget {
  const TerminalDevPreviewOverlay({
    required this.session,
    required this.palette,
    required this.brightness,
    this.bridge,
    this.previewBody,
    this.initialInlineDraft,
    this.initialComments,
    this.initialElementPickerActive = false,
    this.initialCommentsTrayOpen = false,
    this.initialHighlightedElementSelector,
    this.initialUrlEditing = false,
    this.onReload,
    this.onBookmark,
    this.isBookmarked = false,
    this.onFloat,
    this.onClose,
    this.onSendComments,
    this.onCaptureScreenshot,
    this.onCommentsChanged,
    this.onNavigateUrl,
    super.key,
  });

  static const Key backButtonKey = Key('terminal_dev_preview_back');
  static const Key pillKey = Key('terminal_dev_preview_pill');
  static const Key urlInputKey = Key('terminal_dev_preview_url_input');
  static const Key urlCancelKey = Key('terminal_dev_preview_url_cancel');
  static const Key reloadButtonKey = Key('terminal_dev_preview_reload');
  static const Key bookmarkButtonKey = Key('terminal_dev_preview_bookmark');
  static const Key floatButtonKey = Key('terminal_dev_preview_float');
  static const Key commentButtonKey = Key('terminal_dev_preview_comment');
  static const Key elementPickerButtonKey = Key(
    'terminal_dev_preview_element_picker',
  );
  static const Key screenshotButtonKey = Key('terminal_dev_preview_screenshot');
  static const Key commentsTrayKey = Key('terminal_dev_preview_comments_tray');
  static const Key commentsTrayTriggerKey = Key(
    'terminal_dev_preview_comments_tray_trigger',
  );
  static const Key elementTargetChartKey = Key(
    'terminal_dev_preview_element_chart',
  );
  static const Key inlineCommentPopoverKey = Key(
    'terminal_dev_preview_inline_comment_popover',
  );
  static const Key inlineCommentInputKey = Key(
    'terminal_dev_preview_inline_comment_input',
  );
  static const Key inlineCommentSubmitKey = Key(
    'terminal_dev_preview_inline_comment_submit',
  );
  static const Key sendCommentsPillKey = Key(
    'terminal_dev_preview_send_comments',
  );
  static const Key commentsSummaryFieldKey = Key(
    'terminal_dev_preview_comments_summary',
  );

  static Key commentRemoveKeyFor(String id) =>
      Key('terminal_dev_preview_comment_remove_$id');

  final TerminalDevPreviewSession session;
  final AppPalette palette;
  final Brightness brightness;

  /// Optional live WebView bridge used to render, reload, read text selection,
  /// and drive interactive DOM element picking.
  final TerminalDevPreviewWebViewBridge? bridge;

  /// Optional live preview widget (e.g. an embedded WebView). Defaults to a
  /// crisp mock Vite + React dev app when omitted.
  final Widget? previewBody;

  /// Optional initial inline comment draft to open immediately (useful for
  /// tests and visual previews).
  final TerminalDevPreviewInlineDraft? initialInlineDraft;

  /// Optional initial queued inline comments. Defaults to [session.comments].
  final List<TerminalDevPreviewComment>? initialComments;

  /// Optional initial state for explicit Element Picker mode (useful for
  /// tests and visual previews).
  final bool initialElementPickerActive;

  /// Optional initial state for the multi-comment review tray (useful for
  /// tests and visual previews).
  final bool initialCommentsTrayOpen;

  /// Optional initial highlighted element selector (e.g.
  /// `'section.latency-chart'`) to show an inspected element outline cleanly.
  final String? initialHighlightedElementSelector;

  /// Optional initial state for inline URL editing in the top bar (useful for
  /// tests and visual previews).
  final bool initialUrlEditing;

  final VoidCallback? onReload;

  /// Bookmarks (or unbookmarks) this dev preview URL in the unified Browser
  /// bookmarks list.
  final VoidCallback? onBookmark;

  /// Whether this dev preview URL is currently bookmarked.
  final bool isBookmarked;

  /// Minimizes the preview into the edge-docked floating window (#756
  /// `TerminalFloatingDock`) while keeping the live WebView bridge alive.
  final VoidCallback? onFloat;

  final VoidCallback? onClose;

  /// Invoked when the user sends queued inline comments to the terminal agent.
  /// Returns `true` when delivery succeeded so the overlay clears the queue, or
  /// `false` to preserve the queued comments on failure.
  final FutureOr<bool> Function(
    List<TerminalDevPreviewComment> comments, {
    String? summary,
  })?
  onSendComments;

  /// Optional callback invoked when the user taps the Screenshot markup button
  /// (#759). If omitted in mock mode, appends a realistic mock screenshot
  /// comment directly into the unified queue.
  final Future<TerminalDevPreviewComment?> Function()? onCaptureScreenshot;

  /// Optional callback invoked whenever the queued inline comments change so
  /// a hosting route can preserve comments across float/restore.
  final ValueChanged<List<TerminalDevPreviewComment>>? onCommentsChanged;

  /// Optional callback invoked after the user submits a normalized URL from
  /// the inline URL editor in the top bar.
  final ValueChanged<String>? onNavigateUrl;

  /// Normalizes user input from the inline Dev Preview URL editor into a full
  /// room URL (supporting `<node>.tunn:<port>`, `localhost:<port>`,
  /// `<node>:<port>`, `:<port>`, and relative `/path` entries).
  static String? normalizeUrlInput(
    String raw, {
    required TerminalDevPreviewSession currentSession,
  }) {
    final trimmed = raw.trim();
    if (trimmed.isEmpty) {
      return null;
    }
    if (trimmed.startsWith('/')) {
      final candidate =
          '${currentSession.scheme}://${currentSession.nodeName}.tunn:${currentSession.port}$trimmed';
      final uri = Uri.tryParse(candidate);
      if (uri == null || uri.host.isEmpty || uri.port <= 0 || uri.port > 65535) {
        return null;
      }
      return uri.toString();
    }
    if (trimmed.startsWith(':')) {
      final candidate =
          '${currentSession.scheme}://${currentSession.nodeName}.tunn$trimmed';
      final uri = Uri.tryParse(candidate);
      if (uri == null || !uri.hasPort || uri.port <= 0 || uri.port > 65535) {
        return null;
      }
      return uri.toString();
    }
    final hasScheme = RegExp(r'^[a-zA-Z][a-zA-Z0-9+.-]*://').hasMatch(trimmed);
    final candidate = hasScheme ? trimmed : '${currentSession.scheme}://$trimmed';
    final uri = Uri.tryParse(candidate);
    if (uri == null || uri.host.isEmpty) {
      return null;
    }
    final scheme = (uri.scheme == 'http' || uri.scheme == 'https')
        ? uri.scheme
        : currentSession.scheme;
    final lowerHost = uri.host.toLowerCase();
    final isLoopback =
        lowerHost == 'localhost' ||
        lowerHost == '127.0.0.1' ||
        lowerHost == '0.0.0.0' ||
        lowerHost == '::1';
    final normalizedHost = isLoopback
        ? '${currentSession.nodeName}.tunn'
        : (!lowerHost.contains('.') ? '$lowerHost.tunn' : uri.host);
    return uri.replace(scheme: scheme, host: normalizedHost).toString();
  }

  @override
  State<TerminalDevPreviewOverlay> createState() =>
      _TerminalDevPreviewOverlayState();
}

class _TerminalDevPreviewOverlayState extends State<TerminalDevPreviewOverlay> {
  static const TerminalDevPreviewInlineDraft _defaultDraft =
      TerminalDevPreviewInlineDraft(
        selectedText: 'P95 LATENCY',
        selector: '.kpi-card[data-metric="p95"] .label',
      );

  late List<TerminalDevPreviewComment> _comments;
  TerminalDevPreviewInlineDraft? _activeDraft;
  late bool _elementPickerActive;
  late bool _commentsTrayOpen;
  String? _highlightedElementSelector;
  late final TextEditingController _commentController;
  final TextEditingController _summaryController = TextEditingController();
  late final TextEditingController _urlController;
  final FocusNode _urlFocusNode = FocusNode();
  bool _editingUrl = false;
  int _nextCommentSeq = 1;
  Timer? _elementPickerTimer;
  bool _pollingPickedElement = false;
  bool _sendingComments = false;

  @override
  void initState() {
    super.initState();
    _comments = List<TerminalDevPreviewComment>.of(
      widget.initialComments ?? widget.session.comments,
    );
    _nextCommentSeq = nextTerminalInlineCommentSeq(_comments.map((c) => c.id));
    _activeDraft = widget.initialInlineDraft;
    _elementPickerActive = widget.initialElementPickerActive;
    _commentsTrayOpen = widget.initialCommentsTrayOpen && _comments.isNotEmpty;
    _highlightedElementSelector = widget.initialHighlightedElementSelector;
    _commentController = TextEditingController(
      text: widget.initialInlineDraft?.initialText ?? '',
    );
    _urlController = TextEditingController(text: widget.session.url);
    _editingUrl = widget.initialUrlEditing;
    _urlFocusNode.addListener(_handleUrlFocusChanged);
    if (_elementPickerActive && widget.bridge != null) {
      unawaited(widget.bridge!.setElementPickerEnabled(true));
      _startElementPickerPolling();
    }
  }

  @override
  void didUpdateWidget(covariant TerminalDevPreviewOverlay oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.bridge != widget.bridge) {
      _elementPickerTimer?.cancel();
      _elementPickerTimer = null;
      _pollingPickedElement = false;
      if (_elementPickerActive && oldWidget.bridge != null) {
        unawaited(oldWidget.bridge!.setElementPickerEnabled(false));
      }
      if (_elementPickerActive && widget.bridge != null) {
        unawaited(widget.bridge!.setElementPickerEnabled(true));
        _startElementPickerPolling();
      }
    }
  }

  @override
  void dispose() {
    _elementPickerTimer?.cancel();
    _elementPickerTimer = null;
    if (_elementPickerActive && widget.bridge != null) {
      unawaited(widget.bridge!.setElementPickerEnabled(false));
    }
    _urlFocusNode.removeListener(_handleUrlFocusChanged);
    _urlFocusNode.dispose();
    _urlController.dispose();
    _commentController.dispose();
    _summaryController.dispose();
    super.dispose();
  }

  void _handleUrlFocusChanged() {
    if (!_urlFocusNode.hasFocus && _editingUrl && mounted) {
      setState(() {
        _editingUrl = false;
      });
    }
  }

  void _beginUrlEditing() {
    if (_editingUrl) return;
    final currentUrl = widget.session.url;
    _urlController
      ..text = currentUrl
      ..selection = TextSelection(
        baseOffset: 0,
        extentOffset: currentUrl.length,
      );
    setState(() {
      _editingUrl = true;
    });
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (mounted && _editingUrl) {
        _urlFocusNode.requestFocus();
      }
    });
  }

  void _cancelUrlEditing() {
    if (!_editingUrl) return;
    setState(() {
      _editingUrl = false;
    });
    _urlFocusNode.unfocus();
  }

  void _submitUrlEdit(String value) {
    final normalized = TerminalDevPreviewOverlay.normalizeUrlInput(
      value,
      currentSession: widget.session,
    );
    if (_editingUrl) {
      setState(() {
        _editingUrl = false;
      });
    }
    _urlFocusNode.unfocus();
    if (normalized == null || normalized.isEmpty) {
      return;
    }
    final bridge = widget.bridge;
    if (bridge != null) {
      unawaited(bridge.loadUrl(normalized));
    }
    widget.onNavigateUrl?.call(normalized);
  }

  void _stopElementPickerPolling({bool disableInBridge = false}) {
    _elementPickerTimer?.cancel();
    _elementPickerTimer = null;
    _pollingPickedElement = false;
    if (disableInBridge && widget.bridge != null) {
      unawaited(widget.bridge!.setElementPickerEnabled(false));
    }
  }

  void _startElementPickerPolling() {
    if (widget.bridge == null) return;
    _elementPickerTimer?.cancel();
    _elementPickerTimer = Timer.periodic(
      const Duration(milliseconds: 180),
      (_) => unawaited(_pollPickedElement()),
    );
  }

  Future<void> _pollPickedElement() async {
    final bridge = widget.bridge;
    if (bridge == null ||
        !_elementPickerActive ||
        _pollingPickedElement ||
        !mounted) {
      return;
    }
    _pollingPickedElement = true;
    try {
      final picked = await bridge.consumePickedElement();
      if (!mounted || !_elementPickerActive || picked == null) {
        return;
      }
      _openDraft(
        TerminalDevPreviewInlineDraft(
          selectedText: picked.selectedText,
          selector: picked.selector,
          targetKind: TerminalDevPreviewCommentTargetKind.element,
        ),
      );
    } catch (_) {
      // Ignore transient JS evaluation errors while polling.
    } finally {
      _pollingPickedElement = false;
    }
  }

  void _handleReload() {
    final bridge = widget.bridge;
    if (bridge != null) {
      unawaited(bridge.reload());
    }
    widget.onReload?.call();
  }

  void _handleFloat() {
    if (_elementPickerActive) {
      _stopElementPickerPolling(disableInBridge: true);
      setState(() {
        _elementPickerActive = false;
        _highlightedElementSelector = null;
      });
    } else {
      _stopElementPickerPolling();
    }
    widget.onFloat?.call();
  }

  Future<void> _openDefaultTextComment() async {
    final bridge = widget.bridge;
    if (bridge == null) {
      _openDraft(_defaultDraft);
      return;
    }
    TerminalDevPreviewSelection? selection;
    try {
      selection = await bridge.readTextSelection();
    } catch (_) {
      selection = null;
    }
    if (!mounted) return;
    if (selection != null && selection.selectedText.isNotEmpty) {
      _openDraft(
        TerminalDevPreviewInlineDraft(
          selectedText: selection.selectedText,
          selector: selection.selector,
          targetKind: selection.targetKind,
        ),
      );
      return;
    }
    _openDraft(
      TerminalDevPreviewInlineDraft(
        selectedText: widget.session.path,
        selector: widget.session.url,
      ),
    );
  }

  void _openDraft(TerminalDevPreviewInlineDraft draft) {
    final wasPickerActive = _elementPickerActive;
    if (wasPickerActive) {
      _stopElementPickerPolling(disableInBridge: true);
    }
    setState(() {
      _activeDraft = draft;
      _elementPickerActive = false;
      _commentsTrayOpen = false;
      _highlightedElementSelector =
          draft.targetKind == TerminalDevPreviewCommentTargetKind.element
          ? draft.selector
          : null;
      _commentController
        ..text = draft.initialText
        ..selection = TextSelection.collapsed(offset: draft.initialText.length);
    });
  }

  void _cancelDraft() {
    setState(() {
      _activeDraft = null;
      _highlightedElementSelector = null;
      _commentController.clear();
    });
  }

  void _notifyCommentsChanged() {
    widget.onCommentsChanged?.call(
      List<TerminalDevPreviewComment>.unmodifiable(_comments),
    );
  }

  void _commitDraft({bool sendImmediately = false}) {
    if (sendImmediately && _sendingComments) return;
    final draft = _activeDraft;
    if (draft == null) return;
    final trimmed = _commentController.text.trim();
    List<TerminalDevPreviewComment>? toSend;
    final mutated = trimmed.isNotEmpty;
    setState(() {
      if (mutated) {
        final editingId = draft.editingCommentId;
        if (editingId != null) {
          _comments = <TerminalDevPreviewComment>[
            for (final item in _comments)
              if (item.id == editingId)
                TerminalDevPreviewComment(
                  id: item.id,
                  selectedText: item.selectedText,
                  selector: item.selector,
                  comment: trimmed,
                  targetKind: item.targetKind,
                  screenshotBytes: item.screenshotBytes,
                )
              else
                item,
          ];
        } else {
          _comments = <TerminalDevPreviewComment>[
            ..._comments,
            TerminalDevPreviewComment(
              id: 'comment-${_nextCommentSeq++}',
              selectedText: draft.selectedText,
              selector: draft.selector,
              comment: trimmed,
              targetKind: draft.targetKind,
            ),
          ];
        }
      }
      _activeDraft = null;
      _highlightedElementSelector = null;
      _commentController.clear();
      if (sendImmediately && _comments.isNotEmpty) {
        toSend = List<TerminalDevPreviewComment>.unmodifiable(_comments);
      }
    });
    if (mutated) {
      _notifyCommentsChanged();
    }
    if (toSend != null) {
      unawaited(_dispatchSendComments(toSend!));
    }
  }

  void _toggleElementPicker() {
    final next = !_elementPickerActive;
    setState(() {
      _elementPickerActive = next;
      if (_elementPickerActive) {
        _commentsTrayOpen = false;
        _activeDraft = null;
      } else {
        _highlightedElementSelector = null;
      }
    });
    final bridge = widget.bridge;
    if (bridge != null) {
      if (next) {
        unawaited(bridge.setElementPickerEnabled(true));
        _startElementPickerPolling();
      } else {
        _stopElementPickerPolling(disableInBridge: true);
      }
    }
  }

  void _openCommentsTray() {
    if (_comments.isEmpty) return;
    if (_elementPickerActive) {
      _stopElementPickerPolling(disableInBridge: true);
      setState(() {
        _elementPickerActive = false;
        _highlightedElementSelector = null;
      });
    }
    setState(() {
      _commentsTrayOpen = true;
      _elementPickerActive = false;
      _highlightedElementSelector = null;
      _activeDraft = null;
    });
  }

  void _closeCommentsTray() {
    setState(() {
      _commentsTrayOpen = false;
    });
  }

  void _removeComment(String id) {
    setState(() {
      _comments = _comments.where((item) => item.id != id).toList();
      if (_comments.isEmpty) {
        _commentsTrayOpen = false;
        _summaryController.clear();
      }
    });
    _notifyCommentsChanged();
  }

  void _editComment(TerminalInlineComment comment) {
    final existing = _comments.where((item) => item.id == comment.id);
    if (existing.isEmpty) {
      return;
    }
    final target = existing.first;
    _openDraft(
      TerminalDevPreviewInlineDraft(
        selectedText: target.selectedText,
        selector: target.selector,
        initialText: target.comment,
        targetKind: target.targetKind,
        editingCommentId: target.id,
      ),
    );
  }

  void _clearAllComments() {
    if (_comments.isEmpty || _sendingComments) return;
    setState(() {
      _comments = <TerminalDevPreviewComment>[];
      _commentsTrayOpen = false;
      _summaryController.clear();
    });
    _notifyCommentsChanged();
  }

  Future<void> _handleCaptureScreenshot() async {
    if (_elementPickerActive) {
      _stopElementPickerPolling(disableInBridge: true);
      setState(() {
        _elementPickerActive = false;
        _highlightedElementSelector = null;
      });
    }
    final callback = widget.onCaptureScreenshot;
    if (callback != null) {
      final captured = await callback();
      if (captured == null || !mounted) return;
      setState(() {
        _comments = <TerminalDevPreviewComment>[..._comments, captured];
        _nextCommentSeq++;
        _elementPickerActive = false;
        _highlightedElementSelector = null;
      });
      _notifyCommentsChanged();
      return;
    }

    setState(() {
      _comments = <TerminalDevPreviewComment>[
        ..._comments,
        TerminalDevPreviewComment(
          id: 'comment-${_nextCommentSeq++}',
          targetKind: TerminalDevPreviewCommentTargetKind.screenshot,
          selectedText: 'Annotated screenshot',
          selector: 'viewport · 390×844',
          comment:
              'Circled header spacing and arrowed the chart title (via #759 markup)',
        ),
      ];
      _elementPickerActive = false;
      _highlightedElementSelector = null;
    });
    _notifyCommentsChanged();
  }

  Future<void> _dispatchSendComments(
    List<TerminalDevPreviewComment> payload,
  ) async {
    if (_sendingComments || payload.isEmpty) return;
    final callback = widget.onSendComments;
    if (callback == null) return;
    setState(() {
      _sendingComments = true;
    });
    var sent = false;
    final summary = _summaryController.text;
    try {
      sent = await callback(payload, summary: summary);
    } catch (_) {
      sent = false;
    } finally {
      if (mounted) {
        setState(() {
          _sendingComments = false;
          if (sent) {
            _comments = <TerminalDevPreviewComment>[];
            _commentsTrayOpen = false;
            _activeDraft = null;
            _highlightedElementSelector = null;
            _commentController.clear();
            _summaryController.clear();
          }
        });
        if (sent) {
          _notifyCommentsChanged();
        }
      }
    }
  }

  void _sendQueuedComments() {
    if (_comments.isEmpty || _sendingComments) return;
    unawaited(
      _dispatchSendComments(
        List<TerminalDevPreviewComment>.unmodifiable(_comments),
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final canvas = widget.palette.canvasFor(widget.brightness);
    final dark = widget.brightness == Brightness.dark;
    final activeDraft = _activeDraft;
    final showTray =
        _commentsTrayOpen && _comments.isNotEmpty && activeDraft == null;

    return Material(
      color: canvas,
      child: Column(
        children: [
          _DevPreviewTopBar(
            session: widget.session,
            palette: widget.palette,
            brightness: widget.brightness,
            editingUrl: _editingUrl,
            urlController: _urlController,
            urlFocusNode: _urlFocusNode,
            onTapPill: _beginUrlEditing,
            onSubmitUrl: _submitUrlEdit,
            onCancelUrlEdit: _cancelUrlEditing,
            onBack: widget.onClose,
            onReload: widget.bridge != null || widget.onReload != null
                ? _handleReload
                : null,
            onBookmark: widget.onBookmark,
            isBookmarked: widget.isBookmarked,
            onFloat: widget.onFloat == null ? null : _handleFloat,
          ),
          Expanded(
            child: Stack(
              fit: StackFit.expand,
              children: [
                ClipRect(
                  child:
                      widget.previewBody ??
                      widget.bridge?.buildView(context) ??
                      _MockDevAppCanvas(
                        session: widget.session,
                        palette: widget.palette,
                        brightness: widget.brightness,
                        comments: _comments,
                        activeSelectedText:
                            activeDraft?.targetKind ==
                                TerminalDevPreviewCommentTargetKind.text
                            ? activeDraft?.selectedText
                            : null,
                        elementPickerActive: _elementPickerActive,
                        highlightedElementSelector: _highlightedElementSelector,
                        onSelectElement: (selectedText, selector) {
                          _openDraft(
                            TerminalDevPreviewInlineDraft(
                              selectedText: selectedText,
                              selector: selector,
                              targetKind:
                                  TerminalDevPreviewCommentTargetKind.element,
                            ),
                          );
                        },
                      ),
                ),
                if (_elementPickerActive && activeDraft == null && !showTray)
                  Positioned(
                    top: 12,
                    left: 16,
                    right: 16,
                    child: Center(
                      child: _ElementPickerHintPill(
                        palette: widget.palette,
                        brightness: widget.brightness,
                        onDone: _toggleElementPicker,
                      ),
                    ),
                  ),
                if (activeDraft == null && !showTray)
                  Positioned(
                    left: 14,
                    right: 14,
                    bottom: 16,
                    child: SafeArea(
                      top: false,
                      child: Align(
                        alignment: Alignment.bottomRight,
                        child: _FloatingActionBar(
                          commentCount: _comments.length,
                          elementPickerActive: _elementPickerActive,
                          palette: widget.palette,
                          brightness: widget.brightness,
                          onCaptureScreenshot: _handleCaptureScreenshot,
                          onToggleElementPicker: _toggleElementPicker,
                          onAddComment: () =>
                              unawaited(_openDefaultTextComment()),
                          onOpenCommentsTray: _openCommentsTray,
                        ),
                      ),
                    ),
                  ),
                if (showTray) ...[
                  Positioned.fill(
                    child: GestureDetector(
                      behavior: HitTestBehavior.opaque,
                      onTap: _closeCommentsTray,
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
                      comments: _comments
                          .map((item) => item.toInlineComment())
                          .toList(growable: false),
                      palette: widget.palette,
                      brightness: widget.brightness,
                      sending: _sendingComments,
                      onCollapse: _closeCommentsTray,
                      onRemoveComment: _removeComment,
                      onEditComment: _editComment,
                      onClearAll: _clearAllComments,
                      onSendComments: _sendQueuedComments,
                      summaryController: _summaryController,
                      summaryFieldKey:
                          TerminalDevPreviewOverlay.commentsSummaryFieldKey,
                      trayKey: TerminalDevPreviewOverlay.commentsTrayKey,
                      sendButtonKey:
                          TerminalDevPreviewOverlay.sendCommentsPillKey,
                      removeKeyFor:
                          TerminalDevPreviewOverlay.commentRemoveKeyFor,
                    ),
                  ),
                ],
                if (activeDraft != null) ...[
                  Positioned.fill(
                    child: GestureDetector(
                      behavior: HitTestBehavior.opaque,
                      onTap: _cancelDraft,
                      child: ColoredBox(
                        color: Colors.black.withValues(
                          alpha: dark ? 0.34 : 0.14,
                        ),
                      ),
                    ),
                  ),
                  Align(
                    alignment: Alignment.bottomCenter,
                    child: SafeArea(
                      top: false,
                      child: Padding(
                        padding: EdgeInsets.fromLTRB(
                          14,
                          12,
                          14,
                          16 + MediaQuery.viewInsetsOf(context).bottom,
                        ),
                        child: TerminalInlineCommentPopover(
                          draft: activeDraft.toInlineDraft(),
                          controller: _commentController,
                          palette: widget.palette,
                          brightness: widget.brightness,
                          sending: _sendingComments,
                          onCancel: _cancelDraft,
                          onSaveComment: _commitDraft,
                          onSendToAgent: () =>
                              _commitDraft(sendImmediately: true),
                          popoverKey:
                              TerminalDevPreviewOverlay.inlineCommentPopoverKey,
                          inputKey:
                              TerminalDevPreviewOverlay.inlineCommentInputKey,
                          submitKey:
                              TerminalDevPreviewOverlay.inlineCommentSubmitKey,
                        ),
                      ),
                    ),
                  ),
                ],
              ],
            ),
          ),
        ],
      ),
    );
  }
}

class _DevPreviewTopBar extends StatelessWidget {
  const _DevPreviewTopBar({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.editingUrl,
    required this.urlController,
    required this.urlFocusNode,
    required this.onTapPill,
    required this.onSubmitUrl,
    required this.onCancelUrlEdit,
    required this.onBack,
    required this.onReload,
    required this.onBookmark,
    required this.isBookmarked,
    required this.onFloat,
  });

  final TerminalDevPreviewSession session;
  final AppPalette palette;
  final Brightness brightness;
  final bool editingUrl;
  final TextEditingController urlController;
  final FocusNode urlFocusNode;
  final VoidCallback onTapPill;
  final ValueChanged<String> onSubmitUrl;
  final VoidCallback onCancelUrlEdit;
  final VoidCallback? onBack;
  final VoidCallback? onReload;
  final VoidCallback? onBookmark;
  final bool isBookmarked;
  final VoidCallback? onFloat;

  @override
  Widget build(BuildContext context) {
    final panel = palette.panelFor(brightness);
    final panelElevated = palette.panelElevatedFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final border = palette.borderFor(brightness);
    final accent = palette.accentFor(brightness);
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);

    return DecoratedBox(
      decoration: BoxDecoration(
        color: panel,
        border: Border(bottom: BorderSide(color: hairline)),
      ),
      child: SafeArea(
        bottom: false,
        child: SizedBox(
          height: 46,
          child: Padding(
            padding: const EdgeInsets.fromLTRB(6, 0, 10, 0),
            child: Row(
              children: [
                _TopBarIconButton(
                  buttonKey: TerminalDevPreviewOverlay.backButtonKey,
                  icon: Icons.arrow_back_rounded,
                  tooltip: 'Back',
                  color: foreground,
                  onPressed: onBack,
                ),
                const SizedBox(width: 4),
                Expanded(
                  child: editingUrl
                      ? Container(
                          height: 30,
                          padding: const EdgeInsets.only(left: 10, right: 4),
                          decoration: BoxDecoration(
                            color: panelElevated,
                            borderRadius: BorderRadius.circular(14),
                            border: Border.all(color: accent),
                          ),
                          child: Row(
                            children: [
                              Expanded(
                                child: TextField(
                                  key: TerminalDevPreviewOverlay.urlInputKey,
                                  controller: urlController,
                                  focusNode: urlFocusNode,
                                  keyboardType: TextInputType.url,
                                  textInputAction: TextInputAction.go,
                                  autocorrect: false,
                                  enableSuggestions: false,
                                  maxLines: 1,
                                  onSubmitted: onSubmitUrl,
                                  style: TextStyle(
                                    fontFamily: _monoFontFamily,
                                    fontSize: 12,
                                    color: foreground,
                                  ),
                                  decoration: InputDecoration(
                                    isDense: true,
                                    border: InputBorder.none,
                                    enabledBorder: InputBorder.none,
                                    focusedBorder: InputBorder.none,
                                    contentPadding: EdgeInsets.zero,
                                    hintText: '${session.nodeName}:<port>',
                                    hintStyle: TextStyle(
                                      fontFamily: _monoFontFamily,
                                      fontSize: 12,
                                      color: muted,
                                    ),
                                  ),
                                ),
                              ),
                              InkResponse(
                                key: TerminalDevPreviewOverlay.urlCancelKey,
                                onTap: onCancelUrlEdit,
                                radius: 14,
                                child: SizedBox(
                                  width: 24,
                                  height: 24,
                                  child: Icon(
                                    Icons.close_rounded,
                                    size: 15,
                                    color: muted,
                                  ),
                                ),
                              ),
                            ],
                          ),
                        )
                      : Align(
                          alignment: Alignment.centerLeft,
                          child: GestureDetector(
                            onTap: onTapPill,
                            child: Container(
                              key: TerminalDevPreviewOverlay.pillKey,
                              padding: const EdgeInsets.symmetric(
                                horizontal: 10,
                                vertical: 5,
                              ),
                              decoration: BoxDecoration(
                                color: panelElevated,
                                borderRadius: BorderRadius.circular(14),
                                border: Border.all(color: border),
                              ),
                              child: Row(
                                mainAxisSize: MainAxisSize.min,
                                children: [
                                  Container(
                                    width: 7,
                                    height: 7,
                                    decoration: BoxDecoration(
                                      color: session.hmrConnected
                                          ? palette.success
                                          : palette.warningFor(brightness),
                                      shape: BoxShape.circle,
                                    ),
                                  ),
                                  const SizedBox(width: 7),
                                  Flexible(
                                    child: Text(
                                      '${session.nodeName}:${session.port}',
                                      maxLines: 1,
                                      overflow: TextOverflow.ellipsis,
                                      style: TextStyle(
                                        fontFamily: _monoFontFamily,
                                        fontSize: 12,
                                        fontWeight: FontWeight.w600,
                                        color: foreground,
                                      ),
                                    ),
                                  ),
                                ],
                              ),
                            ),
                          ),
                        ),
                ),
                const SizedBox(width: 6),
                _TopBarIconButton(
                  buttonKey: TerminalDevPreviewOverlay.reloadButtonKey,
                  icon: Icons.refresh_rounded,
                  tooltip: 'Reload preview',
                  color: muted,
                  onPressed: onReload,
                ),
                _TopBarIconButton(
                  buttonKey: TerminalDevPreviewOverlay.bookmarkButtonKey,
                  icon: isBookmarked
                      ? Icons.star_rounded
                      : Icons.star_outline_rounded,
                  tooltip: isBookmarked ? 'Bookmarked' : 'Bookmark',
                  color: isBookmarked
                      ? palette.accentFor(brightness)
                      : muted,
                  onPressed: onBookmark,
                ),
                // Plugs into #756 `TerminalFloatingDock` and preserves the
                // WebView bridge and session state across float/restore.
                _TopBarIconButton(
                  buttonKey: TerminalDevPreviewOverlay.floatButtonKey,
                  icon: Icons.picture_in_picture_alt_rounded,
                  tooltip: 'Minimize to floating window',
                  color: muted,
                  onPressed: onFloat,
                ),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

class _TopBarIconButton extends StatelessWidget {
  const _TopBarIconButton({
    required this.buttonKey,
    required this.icon,
    required this.tooltip,
    required this.color,
    required this.onPressed,
  });

  final Key buttonKey;
  final IconData icon;
  final String tooltip;
  final Color color;
  final VoidCallback? onPressed;

  @override
  Widget build(BuildContext context) {
    return Tooltip(
      message: tooltip,
      child: InkResponse(
        key: buttonKey,
        onTap: onPressed,
        radius: 18,
        child: SizedBox(
          width: 34,
          height: 34,
          child: Icon(icon, size: 19, color: color),
        ),
      ),
    );
  }
}

/// Floating top-center hint pill shown while explicit Element Picker mode is
/// active.
class _ElementPickerHintPill extends StatelessWidget {
  const _ElementPickerHintPill({
    required this.palette,
    required this.brightness,
    required this.onDone,
  });

  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onDone;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final surface = palette.panelElevatedFor(brightness);
    final accent = palette.accentFor(brightness);
    final foreground = palette.foregroundFor(brightness);

    return DecoratedBox(
      decoration: BoxDecoration(
        borderRadius: BorderRadius.circular(20),
        boxShadow: [
          BoxShadow(
            color: Colors.black.withValues(alpha: dark ? 0.48 : 0.16),
            blurRadius: 16,
            offset: const Offset(0, 6),
          ),
        ],
      ),
      child: Material(
        color: surface,
        borderRadius: BorderRadius.circular(20),
        child: Container(
          padding: const EdgeInsets.fromLTRB(12, 7, 8, 7),
          decoration: BoxDecoration(
            borderRadius: BorderRadius.circular(20),
            border: Border.all(color: accent.withValues(alpha: 0.65)),
          ),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              Icon(Icons.ads_click_rounded, size: 15, color: accent),
              const SizedBox(width: 7),
              Flexible(
                child: Text(
                  'Select an element to comment',
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    fontSize: 12,
                    fontWeight: FontWeight.w700,
                    color: foreground,
                  ),
                ),
              ),
              const SizedBox(width: 8),
              InkWell(
                onTap: onDone,
                borderRadius: BorderRadius.circular(12),
                child: Container(
                  padding: const EdgeInsets.symmetric(
                    horizontal: 8,
                    vertical: 3,
                  ),
                  decoration: BoxDecoration(
                    color: accent.withValues(alpha: dark ? 0.2 : 0.12),
                    borderRadius: BorderRadius.circular(12),
                  ),
                  child: Row(
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      Text(
                        'Done',
                        style: TextStyle(
                          fontSize: 11,
                          fontWeight: FontWeight.w700,
                          color: accent,
                        ),
                      ),
                      const SizedBox(width: 3),
                      Icon(Icons.close_rounded, size: 13, color: accent),
                    ],
                  ),
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}

/// Thumb-reachable bottom-right floating action bar for screenshot markup,
/// explicit element picking, inline text commenting, and opening the queued
/// comments review tray.
class _FloatingActionBar extends StatelessWidget {
  const _FloatingActionBar({
    required this.commentCount,
    required this.elementPickerActive,
    required this.palette,
    required this.brightness,
    required this.onCaptureScreenshot,
    required this.onToggleElementPicker,
    required this.onAddComment,
    required this.onOpenCommentsTray,
  });

  final int commentCount;
  final bool elementPickerActive;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onCaptureScreenshot;
  final VoidCallback onToggleElementPicker;
  final VoidCallback onAddComment;
  final VoidCallback onOpenCommentsTray;

  @override
  Widget build(BuildContext context) {
    final hasComments = commentCount > 0;
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        _FloatingIconButton(
          buttonKey: TerminalDevPreviewOverlay.screenshotButtonKey,
          icon: Icons.crop_free_rounded,
          tooltip: 'Capture & markup screenshot (#759)',
          active: false,
          palette: palette,
          brightness: brightness,
          onPressed: onCaptureScreenshot,
        ),
        const SizedBox(width: 8),
        _FloatingIconButton(
          buttonKey: TerminalDevPreviewOverlay.elementPickerButtonKey,
          icon: Icons.ads_click_rounded,
          tooltip: 'Select element to comment',
          active: elementPickerActive,
          palette: palette,
          brightness: brightness,
          onPressed: onToggleElementPicker,
        ),
        const SizedBox(width: 8),
        if (hasComments) ...[
          _FloatingIconButton(
            buttonKey: TerminalDevPreviewOverlay.commentButtonKey,
            icon: Icons.add_comment_outlined,
            tooltip: 'Add inline comment for agent',
            active: false,
            palette: palette,
            brightness: brightness,
            onPressed: onAddComment,
          ),
          const SizedBox(width: 8),
          TerminalInlineCommentsTrayTrigger(
            count: commentCount,
            palette: palette,
            brightness: brightness,
            onPressed: onOpenCommentsTray,
            buttonKey: TerminalDevPreviewOverlay.commentsTrayTriggerKey,
          ),
        ] else
          TerminalInlineCommentPill(
            palette: palette,
            brightness: brightness,
            onPressed: onAddComment,
            buttonKey: TerminalDevPreviewOverlay.commentButtonKey,
          ),
      ],
    );
  }
}

class _FloatingIconButton extends StatelessWidget {
  const _FloatingIconButton({
    required this.buttonKey,
    required this.icon,
    required this.tooltip,
    required this.active,
    required this.palette,
    required this.brightness,
    required this.onPressed,
  });

  final Key buttonKey;
  final IconData icon;
  final String tooltip;
  final bool active;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onPressed;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final surface = palette.panelElevatedFor(brightness);
    final accent = palette.accentFor(brightness);
    final onAccent = palette.onAccentFor(brightness);
    final border = palette.borderFor(brightness);
    final foreground = palette.foregroundFor(brightness);

    return Tooltip(
      message: tooltip,
      child: DecoratedBox(
        decoration: BoxDecoration(
          shape: BoxShape.circle,
          boxShadow: [
            BoxShadow(
              color: (active ? accent : Colors.black).withValues(
                alpha: active ? (dark ? 0.42 : 0.28) : (dark ? 0.42 : 0.14),
              ),
              blurRadius: 14,
              offset: const Offset(0, 5),
            ),
          ],
        ),
        child: Material(
          color: active ? accent : surface,
          shape: const CircleBorder(),
          child: InkWell(
            key: buttonKey,
            onTap: onPressed,
            customBorder: const CircleBorder(),
            child: Container(
              width: 38,
              height: 38,
              decoration: BoxDecoration(
                shape: BoxShape.circle,
                border: Border.all(color: active ? accent : border),
              ),
              child: Icon(
                icon,
                size: 18,
                color: active ? onAccent : foreground,
              ),
            ),
          ),
        ),
      ),
    );
  }
}

/// Healthy, crisp dark/light mock Vite + React local web app displayed inside
/// the preview viewport when no live WebView [TerminalDevPreviewOverlay.previewBody]
/// is supplied.
class _MockDevAppCanvas extends StatelessWidget {
  const _MockDevAppCanvas({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.comments,
    required this.activeSelectedText,
    required this.elementPickerActive,
    required this.highlightedElementSelector,
    required this.onSelectElement,
  });

  final TerminalDevPreviewSession session;
  final AppPalette palette;
  final Brightness brightness;
  final List<TerminalDevPreviewComment> comments;
  final String? activeSelectedText;
  final bool elementPickerActive;
  final String? highlightedElementSelector;
  final void Function(String selectedText, String selector) onSelectElement;

  static const String _tunnelsCardSelector = '.kpi-card[data-metric="tunnels"]';
  static const String _p95CardSelector = '.kpi-card[data-metric="p95"]';
  static const String _chartSelector = 'section.latency-chart';

  static const List<double> _latencyBars = <double>[
    0.42,
    0.58,
    0.48,
    0.72,
    0.54,
    0.66,
    0.44,
    0.51,
  ];

  int? _pinNumberForLabel(String label) {
    final index = comments.indexWhere((c) => c.selectedText == label);
    return index >= 0 ? index + 1 : null;
  }

  int? _pinNumberForSelector(String selector) {
    final index = comments.indexWhere((c) => c.selector == selector);
    return index >= 0 ? index + 1 : null;
  }

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final bg = dark ? const Color(0xFF0B0F17) : const Color(0xFFF6F8FC);
    final card = dark ? const Color(0xFF131A26) : const Color(0xFFFFFFFF);
    final border = dark ? const Color(0xFF222D3F) : const Color(0xFFDCE3EF);
    final fg = dark ? const Color(0xFFE6EDF7) : const Color(0xFF0F172A);
    final muted = dark ? const Color(0xFF8B9AB3) : const Color(0xFF5B6B84);
    final green = palette.success;
    final accent = palette.accentFor(brightness);
    final onAccent = palette.onAccentFor(brightness);
    final chartHighlighted = highlightedElementSelector == _chartSelector;
    final chartPinNumber = _pinNumberForSelector(_chartSelector);

    return ColoredBox(
      color: bg,
      child: SingleChildScrollView(
        padding: const EdgeInsets.fromLTRB(14, 14, 14, 76),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Row(
              children: [
                Container(
                  width: 26,
                  height: 26,
                  decoration: BoxDecoration(
                    color: accent.withValues(alpha: 0.14),
                    borderRadius: BorderRadius.circular(7),
                    border: Border.all(color: accent.withValues(alpha: 0.38)),
                  ),
                  child: Icon(Icons.bolt_rounded, size: 16, color: accent),
                ),
                const SizedBox(width: 9),
                Expanded(
                  child: Text(
                    'tunn.sh · Node Telemetry',
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(
                      color: fg,
                      fontSize: 14,
                      fontWeight: FontWeight.w700,
                      letterSpacing: -0.2,
                    ),
                  ),
                ),
                Container(
                  padding: const EdgeInsets.symmetric(
                    horizontal: 8,
                    vertical: 3,
                  ),
                  decoration: BoxDecoration(
                    color: green.withValues(alpha: 0.12),
                    borderRadius: BorderRadius.circular(10),
                    border: Border.all(color: green.withValues(alpha: 0.35)),
                  ),
                  child: Row(
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      Container(
                        width: 6,
                        height: 6,
                        decoration: BoxDecoration(
                          color: green,
                          shape: BoxShape.circle,
                        ),
                      ),
                      const SizedBox(width: 5),
                      Text(
                        'Vite HMR',
                        style: TextStyle(
                          fontFamily: _monoFontFamily,
                          color: green,
                          fontSize: 10,
                          fontWeight: FontWeight.w700,
                        ),
                      ),
                    ],
                  ),
                ),
              ],
            ),
            const SizedBox(height: 14),
            Row(
              children: [
                Expanded(
                  child: _MockKpiCard(
                    label: 'ACTIVE TUNNELS',
                    value: '12',
                    delta: '+3 in 1h',
                    accent: green,
                    selectionAccent: accent,
                    onSelectionAccent: onAccent,
                    cardColor: card,
                    borderColor: border,
                    fgColor: fg,
                    mutedColor: muted,
                    pinNumber: _pinNumberForLabel('ACTIVE TUNNELS'),
                    isSelected: activeSelectedText == 'ACTIVE TUNNELS',
                    inspectable: elementPickerActive,
                    isHighlighted:
                        highlightedElementSelector == _tunnelsCardSelector,
                    onTap: elementPickerActive
                        ? () => onSelectElement(
                            '<KpiCard metric="tunnels" />',
                            _tunnelsCardSelector,
                          )
                        : null,
                  ),
                ),
                const SizedBox(width: 10),
                Expanded(
                  child: _MockKpiCard(
                    label: 'P95 LATENCY',
                    value: '14 ms',
                    delta: '-2 ms vs 1h',
                    accent: accent,
                    selectionAccent: accent,
                    onSelectionAccent: onAccent,
                    cardColor: card,
                    borderColor: border,
                    fgColor: fg,
                    mutedColor: muted,
                    pinNumber: _pinNumberForLabel('P95 LATENCY'),
                    isSelected: activeSelectedText == 'P95 LATENCY',
                    inspectable: elementPickerActive,
                    isHighlighted:
                        highlightedElementSelector == _p95CardSelector,
                    onTap: elementPickerActive
                        ? () => onSelectElement(
                            '<KpiCard metric="p95" />',
                            _p95CardSelector,
                          )
                        : null,
                  ),
                ),
              ],
            ),
            SizedBox(height: chartHighlighted ? 18 : 12),
            Stack(
              clipBehavior: Clip.none,
              children: [
                GestureDetector(
                  key: TerminalDevPreviewOverlay.elementTargetChartKey,
                  behavior: HitTestBehavior.opaque,
                  onTap: elementPickerActive
                      ? () =>
                            onSelectElement('<LatencyChart />', _chartSelector)
                      : null,
                  child: Container(
                    width: double.infinity,
                    padding: const EdgeInsets.all(12),
                    decoration: BoxDecoration(
                      color: chartHighlighted
                          ? Color.alphaBlend(
                              accent.withValues(alpha: dark ? 0.12 : 0.06),
                              card,
                            )
                          : card,
                      borderRadius: BorderRadius.circular(12),
                      border: Border.all(
                        color: chartHighlighted
                            ? accent
                            : elementPickerActive
                            ? accent.withValues(alpha: 0.45)
                            : border,
                        width: chartHighlighted ? 1.8 : 1,
                      ),
                    ),
                    child: Column(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        Row(
                          children: [
                            Expanded(
                              child: Text(
                                'LatencyChart',
                                style: TextStyle(
                                  color: fg,
                                  fontSize: 13,
                                  fontWeight: FontWeight.w700,
                                ),
                              ),
                            ),
                            if (chartPinNumber != null) ...[
                              Container(
                                padding: const EdgeInsets.symmetric(
                                  horizontal: 5,
                                  vertical: 1.5,
                                ),
                                decoration: BoxDecoration(
                                  color: accent,
                                  borderRadius: BorderRadius.circular(8),
                                ),
                                child: Text(
                                  '#$chartPinNumber',
                                  style: TextStyle(
                                    fontFamily: _monoFontFamily,
                                    color: onAccent,
                                    fontSize: 9,
                                    fontWeight: FontWeight.w800,
                                  ),
                                ),
                              ),
                              const SizedBox(width: 6),
                            ],
                            Container(
                              padding: const EdgeInsets.symmetric(
                                horizontal: 7,
                                vertical: 2,
                              ),
                              decoration: BoxDecoration(
                                color: accent.withValues(alpha: 0.14),
                                borderRadius: BorderRadius.circular(6),
                              ),
                              child: Text(
                                'LIVE · 60S',
                                style: TextStyle(
                                  fontFamily: _monoFontFamily,
                                  color: accent,
                                  fontSize: 9,
                                  fontWeight: FontWeight.w800,
                                ),
                              ),
                            ),
                          ],
                        ),
                        const SizedBox(height: 12),
                        Container(
                          height: 84,
                          padding: const EdgeInsets.fromLTRB(10, 12, 10, 8),
                          decoration: BoxDecoration(
                            color: accent.withValues(alpha: dark ? 0.10 : 0.06),
                            borderRadius: BorderRadius.circular(8),
                            border: Border.all(
                              color: accent.withValues(alpha: 0.22),
                            ),
                          ),
                          child: Row(
                            crossAxisAlignment: CrossAxisAlignment.end,
                            children: [
                              for (var i = 0; i < _latencyBars.length; i++) ...[
                                if (i > 0) const SizedBox(width: 6),
                                Expanded(
                                  child: FractionallySizedBox(
                                    heightFactor: _latencyBars[i],
                                    alignment: Alignment.bottomCenter,
                                    child: Container(
                                      decoration: BoxDecoration(
                                        color: accent.withValues(
                                          alpha: i == _latencyBars.length - 1
                                              ? 0.95
                                              : 0.55,
                                        ),
                                        borderRadius: BorderRadius.circular(4),
                                      ),
                                    ),
                                  ),
                                ),
                              ],
                            ],
                          ),
                        ),
                      ],
                    ),
                  ),
                ),
                if (chartHighlighted)
                  Positioned(
                    top: -11,
                    left: 10,
                    child: Container(
                      padding: const EdgeInsets.symmetric(
                        horizontal: 7,
                        vertical: 2,
                      ),
                      decoration: BoxDecoration(
                        color: accent,
                        borderRadius: BorderRadius.circular(6),
                      ),
                      child: Text(
                        '<LatencyChart /> · section.latency-chart',
                        style: TextStyle(
                          fontFamily: _monoFontFamily,
                          color: onAccent,
                          fontSize: 9,
                          fontWeight: FontWeight.w800,
                        ),
                      ),
                    ),
                  ),
              ],
            ),
            const SizedBox(height: 12),
            Container(
              width: double.infinity,
              padding: const EdgeInsets.all(12),
              decoration: BoxDecoration(
                color: card,
                borderRadius: BorderRadius.circular(12),
                border: Border.all(color: border),
              ),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Text(
                    'CONNECTED NODES',
                    style: TextStyle(
                      fontFamily: _monoFontFamily,
                      color: muted,
                      fontSize: 10,
                      fontWeight: FontWeight.w700,
                      letterSpacing: 0.6,
                    ),
                  ),
                  const SizedBox(height: 10),
                  _MockNodeRow(
                    name: session.nodeName,
                    endpoint: ':${session.port}',
                    status: 'online · 14ms',
                    statusColor: green,
                    fgColor: fg,
                    mutedColor: muted,
                  ),
                  const SizedBox(height: 8),
                  _MockNodeRow(
                    name: 'build-runner-2',
                    endpoint: ':8080',
                    status: 'online · 29ms',
                    statusColor: green,
                    fgColor: fg,
                    mutedColor: muted,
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

class _MockKpiCard extends StatelessWidget {
  const _MockKpiCard({
    required this.label,
    required this.value,
    required this.delta,
    required this.accent,
    required this.selectionAccent,
    required this.onSelectionAccent,
    required this.cardColor,
    required this.borderColor,
    required this.fgColor,
    required this.mutedColor,
    required this.pinNumber,
    required this.isSelected,
    required this.inspectable,
    required this.isHighlighted,
    required this.onTap,
  });

  final String label;
  final String value;
  final String delta;
  final Color accent;
  final Color selectionAccent;
  final Color onSelectionAccent;
  final Color cardColor;
  final Color borderColor;
  final Color fgColor;
  final Color mutedColor;
  final int? pinNumber;
  final bool isSelected;
  final bool inspectable;
  final bool isHighlighted;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final labelText = Text(
      label,
      maxLines: 1,
      overflow: TextOverflow.ellipsis,
      style: TextStyle(
        fontFamily: _monoFontFamily,
        color: isSelected ? fgColor : mutedColor,
        fontSize: 9,
        fontWeight: FontWeight.w700,
        letterSpacing: 0.6,
      ),
    );

    final effectiveBorderColor = isHighlighted
        ? selectionAccent
        : isSelected
        ? selectionAccent.withValues(alpha: 0.75)
        : inspectable
        ? selectionAccent.withValues(alpha: 0.45)
        : borderColor;

    return GestureDetector(
      behavior: HitTestBehavior.opaque,
      onTap: onTap,
      child: Container(
        padding: const EdgeInsets.all(12),
        decoration: BoxDecoration(
          color: cardColor,
          borderRadius: BorderRadius.circular(12),
          border: Border.all(
            color: effectiveBorderColor,
            width: isHighlighted
                ? 1.8
                : isSelected
                ? 1.4
                : 1,
          ),
        ),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Row(
              children: [
                Expanded(
                  child: isSelected
                      ? Align(
                          alignment: Alignment.centerLeft,
                          child: Container(
                            padding: const EdgeInsets.symmetric(
                              horizontal: 4,
                              vertical: 2,
                            ),
                            decoration: BoxDecoration(
                              color: selectionAccent.withValues(alpha: 0.26),
                              borderRadius: BorderRadius.circular(4),
                              border: Border.all(
                                color: selectionAccent.withValues(alpha: 0.9),
                              ),
                            ),
                            child: Row(
                              mainAxisSize: MainAxisSize.min,
                              children: [
                                Container(
                                  width: 4,
                                  height: 4,
                                  decoration: BoxDecoration(
                                    color: selectionAccent,
                                    shape: BoxShape.circle,
                                  ),
                                ),
                                const SizedBox(width: 3),
                                Flexible(child: labelText),
                                const SizedBox(width: 3),
                                Container(
                                  width: 4,
                                  height: 4,
                                  decoration: BoxDecoration(
                                    color: selectionAccent,
                                    shape: BoxShape.circle,
                                  ),
                                ),
                              ],
                            ),
                          ),
                        )
                      : labelText,
                ),
                if (pinNumber != null) ...[
                  const SizedBox(width: 4),
                  Container(
                    padding: const EdgeInsets.symmetric(
                      horizontal: 5,
                      vertical: 1.5,
                    ),
                    decoration: BoxDecoration(
                      color: selectionAccent,
                      borderRadius: BorderRadius.circular(8),
                    ),
                    child: Text(
                      '#$pinNumber',
                      style: TextStyle(
                        fontFamily: _monoFontFamily,
                        color: onSelectionAccent,
                        fontSize: 9,
                        fontWeight: FontWeight.w800,
                      ),
                    ),
                  ),
                ],
              ],
            ),
            const SizedBox(height: 6),
            Text(
              value,
              style: TextStyle(
                color: fgColor,
                fontSize: 20,
                fontWeight: FontWeight.w800,
              ),
            ),
            const SizedBox(height: 3),
            Text(
              delta,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                fontFamily: _monoFontFamily,
                color: accent,
                fontSize: 10,
                fontWeight: FontWeight.w600,
              ),
            ),
          ],
        ),
      ),
    );
  }
}

class _MockNodeRow extends StatelessWidget {
  const _MockNodeRow({
    required this.name,
    required this.endpoint,
    required this.status,
    required this.statusColor,
    required this.fgColor,
    required this.mutedColor,
  });

  final String name;
  final String endpoint;
  final String status;
  final Color statusColor;
  final Color fgColor;
  final Color mutedColor;

  @override
  Widget build(BuildContext context) {
    return Row(
      children: [
        Container(
          width: 7,
          height: 7,
          decoration: BoxDecoration(color: statusColor, shape: BoxShape.circle),
        ),
        const SizedBox(width: 8),
        Expanded(
          child: Text(
            '$name$endpoint',
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: TextStyle(
              fontFamily: _monoFontFamily,
              color: fgColor,
              fontSize: 11,
              fontWeight: FontWeight.w600,
            ),
          ),
        ),
        const SizedBox(width: 8),
        Text(
          status,
          style: TextStyle(
            fontFamily: _monoFontFamily,
            color: mutedColor,
            fontSize: 10,
          ),
        ),
      ],
    );
  }
}
