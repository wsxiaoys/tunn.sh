import 'dart:async';

import 'package:flutter/foundation.dart';

import 'package:flutter/widgets.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';

/// Result returned by [TerminalInlineCommentsController.commitDraft].
@immutable
class TerminalInlineCommentCommitResult {
  const TerminalInlineCommentCommitResult({
    this.committed = false,
    this.mutatedQueue = false,
    this.addedNew = false,
    this.singleCommentToSend,
    this.queuedPayloadToSend,
  });

  /// Whether an active draft was present and processed.
  final bool committed;

  /// Whether the scoped comment queue was mutated (added or edited).
  final bool mutatedQueue;

  /// Whether a brand-new comment was appended to the scoped queue.
  final bool addedNew;

  /// Non-null when `sendSingleOnImmediate` was `true`, `sendImmediately` was
  /// `true`, the draft was not editing an existing comment, and the trimmed
  /// text was non-empty.
  final TerminalInlineComment? singleCommentToSend;

  /// Non-null when `sendImmediately` was `true` (and not handled as a single
  /// comment send) and the scoped queue is non-empty.
  final List<TerminalInlineComment>? queuedPayloadToSend;
}

/// Shared inline-comment queue, draft, tray, and async-send state machine used
/// across File Viewer, Diff Viewer, Browser, and Terminal output comments.
class TerminalInlineCommentsController extends ChangeNotifier {
  TerminalInlineCommentsController({
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
    String initialScope = defaultScope,
    TerminalInlineCommentDraft? initialDraft,
    bool initialTrayOpen = false,
    TextEditingController? summaryController,
    this.onCommentsChanged,
  }) : _activeDraft = initialDraft,
       _trayOpen = initialTrayOpen && initialComments.isNotEmpty,
       _nextSeq = nextTerminalInlineCommentSeq(initialComments.map((c) => c.id)),
       commentController = TextEditingController(
         text: initialDraft?.initialText ?? '',
       ),
       _ownsSummaryController = summaryController == null,
       summaryController = summaryController ?? TextEditingController() {
    if (initialComments.isNotEmpty) {
      _commentsByScope[initialScope] = List<TerminalInlineComment>.of(
        initialComments,
      );
    }
  }

  /// Default scope key for single-scope callers (File Viewer, Diff Viewer,
  /// Browser).
  static const String defaultScope = '';

  final Map<String, List<TerminalInlineComment>> _commentsByScope =
      <String, List<TerminalInlineComment>>{};
  int _nextSeq;
  TerminalInlineCommentDraft? _activeDraft;
  bool _trayOpen;
  bool _sending = false;
  int _sendGeneration = 0;
  bool _disposed = false;

  /// Controller for the active inline comment composer input. Owned and
  /// disposed by this controller.
  final TextEditingController commentController;

  final bool _ownsSummaryController;

  /// Controller for the optional batch summary input. Only disposed by this
  /// controller when internally created (not supplied externally).
  final TextEditingController summaryController;

  /// Optional callback invoked whenever a scoped comment queue changes,
  /// receiving the mutated scope's unmodifiable comment list (intended for
  /// single-scope callers).
  final ValueChanged<List<TerminalInlineComment>>? onCommentsChanged;

  /// Unmodifiable view of comments in [defaultScope].
  List<TerminalInlineComment> get comments => commentsForScope(defaultScope);

  /// Unmodifiable view of comments in [scopeKey].
  List<TerminalInlineComment> commentsForScope(String scopeKey) {
    final list = _commentsByScope[scopeKey];
    if (list == null || list.isEmpty) {
      return const <TerminalInlineComment>[];
    }
    return List<TerminalInlineComment>.unmodifiable(list);
  }

  /// Currently open inline comment draft, or `null` when closed.
  TerminalInlineCommentDraft? get activeDraft => _activeDraft;

  /// Raw open flag for the review tray.
  bool get trayOpen => _trayOpen;

  /// Whether the review tray should be visible for [defaultScope].
  bool get showTray => showTrayForScope(defaultScope);

  /// Whether the review tray should be visible for [scopeKey].
  bool showTrayForScope(String scopeKey) =>
      _trayOpen &&
      (_commentsByScope[scopeKey]?.isNotEmpty ?? false) &&
      _activeDraft == null;

  /// Whether an async [sendQueued] call is currently in flight.
  bool get sending => _sending;

  /// Returns the next monotonic `comment-<n>` identifier.
  String nextCommentId() => 'comment-${_nextSeq++}';

  /// Opens [draft] in the inline comment composer, closing the review tray and
  /// seeding [commentController] with [TerminalInlineCommentDraft.initialText].
  void openDraft(TerminalInlineCommentDraft draft) {
    _activeDraft = draft;
    _trayOpen = false;
    commentController
      ..text = draft.initialText
      ..selection = TextSelection.collapsed(offset: draft.initialText.length);
    notifyListeners();
  }

  /// Closes the active draft and clears [commentController].
  void cancelDraft() {
    if (_activeDraft == null && commentController.text.isEmpty) {
      return;
    }
    _activeDraft = null;
    commentController.clear();
    notifyListeners();
  }

  /// Opens an edit draft for an existing comment [item].
  void editComment(TerminalInlineComment item) {
    openDraft(
      TerminalInlineCommentDraft(
        kind: item.kind,
        targetLabel: item.targetLabel,
        anchor: item.anchor,
        initialText: item.comment,
        editingCommentId: item.id,
        lineNumber: item.lineNumber,
        diffLineIndex: item.diffLineIndex,
        snippet: item.snippet,
      ),
    );
  }

  /// Opens the review tray for [scopeKey]. Returns `false` (and is a no-op) if
  /// [scopeKey] has no queued comments.
  bool openTray({String scopeKey = defaultScope}) {
    if (_commentsByScope[scopeKey]?.isEmpty ?? true) {
      return false;
    }
    _trayOpen = true;
    _activeDraft = null;
    notifyListeners();
    return true;
  }

  /// Closes the review tray if open.
  void closeTray() {
    if (!_trayOpen) {
      return;
    }
    _trayOpen = false;
    notifyListeners();
  }

  /// Dismisses transient overlay UI (review tray and active draft), optionally
  /// clearing [commentController].
  ///
  /// Pass [notify] as `false` when invoking during `didUpdateWidget` so
  /// listeners are not notified mid-build.
  void dismissTransientUi({bool clearCommentInput = false, bool notify = true}) {
    final hadTransient = _trayOpen || _activeDraft != null;
    if (!hadTransient &&
        !(clearCommentInput && commentController.text.isNotEmpty)) {
      return;
    }
    _trayOpen = false;
    _activeDraft = null;
    if (clearCommentInput) {
      commentController.clear();
    }
    if (notify) {
      notifyListeners();
    }
  }

  /// Appends [comment] to [scopeKey] and keeps the internal ID sequence
  /// strictly above all existing comment IDs.
  void addComment(
    TerminalInlineComment comment, {
    String scopeKey = defaultScope,
  }) {
    final updated = <TerminalInlineComment>[
      ...(_commentsByScope[scopeKey] ?? const <TerminalInlineComment>[]),
      comment,
    ];
    _commentsByScope[scopeKey] = updated;
    final minNext = nextTerminalInlineCommentSeq(_allCommentIds());
    if (minNext > _nextSeq) {
      _nextSeq = minNext;
    }
    notifyListeners();
    onCommentsChanged?.call(commentsForScope(scopeKey));
  }

  /// Removes the comment with [id] from [scopeKey]. Closes the tray and
  /// optionally clears [summaryController] when the scope becomes empty.
  void removeComment(
    String id, {
    String scopeKey = defaultScope,
    bool clearSummaryWhenEmpty = true,
  }) {
    final existing = _commentsByScope[scopeKey];
    if (existing == null || existing.isEmpty) {
      return;
    }
    final updated = existing.where((item) => item.id != id).toList();
    if (updated.length == existing.length) {
      return;
    }
    if (updated.isEmpty) {
      _commentsByScope.remove(scopeKey);
      _trayOpen = false;
      if (clearSummaryWhenEmpty) {
        summaryController.clear();
      }
    } else {
      _commentsByScope[scopeKey] = updated;
    }
    notifyListeners();
    onCommentsChanged?.call(commentsForScope(scopeKey));
  }

  /// Clears all queued comments in [scopeKey]. No-op while [sending] or empty.
  void clearAll({
    String scopeKey = defaultScope,
    bool clearSummary = true,
  }) {
    final existing = _commentsByScope[scopeKey];
    if (existing == null || existing.isEmpty || _sending) {
      return;
    }
    _commentsByScope.remove(scopeKey);
    _trayOpen = false;
    if (clearSummary) {
      summaryController.clear();
    }
    notifyListeners();
    onCommentsChanged?.call(const <TerminalInlineComment>[]);
  }

  /// Commits the active draft into [scopeKey] (updating an existing comment
  /// when editing, or appending a new comment when non-empty).
  ///
  /// When [sendImmediately] is `true` and [sendSingleOnImmediate] is `true`
  /// while not editing an existing comment, the new comment is returned in
  /// [TerminalInlineCommentCommitResult.singleCommentToSend] without modifying
  /// the queued comments or [summaryController].
  TerminalInlineCommentCommitResult commitDraft({
    String scopeKey = defaultScope,
    bool sendImmediately = false,
    bool sendSingleOnImmediate = false,
  }) {
    if (sendImmediately && _sending) {
      return const TerminalInlineCommentCommitResult();
    }
    final draft = _activeDraft;
    if (draft == null) {
      return const TerminalInlineCommentCommitResult();
    }
    final trimmed = commentController.text.trim();
    final editingId = draft.editingCommentId;

    if (sendImmediately && sendSingleOnImmediate && editingId == null) {
      _activeDraft = null;
      commentController.clear();
      notifyListeners();
      if (trimmed.isEmpty) {
        return const TerminalInlineCommentCommitResult(committed: true);
      }
      final single = TerminalInlineComment(
        id: nextCommentId(),
        kind: draft.kind,
        targetLabel: draft.targetLabel,
        anchor: draft.anchor,
        comment: trimmed,
        lineNumber: draft.lineNumber,
        diffLineIndex: draft.diffLineIndex,
        snippet: draft.snippet,
      );
      return TerminalInlineCommentCommitResult(
        committed: true,
        singleCommentToSend: single,
      );
    }

    var addedNew = false;
    var editedExisting = false;
    final current = List<TerminalInlineComment>.of(
      _commentsByScope[scopeKey] ?? const <TerminalInlineComment>[],
    );
    if (trimmed.isNotEmpty) {
      if (editingId != null) {
        for (var i = 0; i < current.length; i++) {
          if (current[i].id == editingId) {
            current[i] = current[i].copyWith(comment: trimmed);
            editedExisting = true;
            break;
          }
        }
      } else {
        current.add(
          TerminalInlineComment(
            id: nextCommentId(),
            kind: draft.kind,
            targetLabel: draft.targetLabel,
            anchor: draft.anchor,
            comment: trimmed,
            lineNumber: draft.lineNumber,
            diffLineIndex: draft.diffLineIndex,
            snippet: draft.snippet,
          ),
        );
        addedNew = true;
      }
    }
    final mutated = addedNew || editedExisting;
    if (mutated) {
      _commentsByScope[scopeKey] = current;
    }
    _activeDraft = null;
    commentController.clear();
    final List<TerminalInlineComment>? toSend =
        sendImmediately && current.isNotEmpty
        ? List<TerminalInlineComment>.unmodifiable(current)
        : null;
    notifyListeners();
    if (mutated) {
      onCommentsChanged?.call(commentsForScope(scopeKey));
    }
    return TerminalInlineCommentCommitResult(
      committed: true,
      mutatedQueue: mutated,
      addedNew: addedNew,
      queuedPayloadToSend: toSend,
    );
  }

  /// Dispatches queued comments (or [payload]) via [onSend], guarding against
  /// re-entrancy and disposal mid-flight.
  ///
  /// On success (`true`), clears [scopeKey]'s queue, closes the tray, clears
  /// any active draft, clears [commentController] and [summaryController], and
  /// notifies listeners & [onCommentsChanged].
  Future<bool> sendQueued({
    String scopeKey = defaultScope,
    required FutureOr<bool> Function(
      List<TerminalInlineComment> payload,
      String summary,
    )
    onSend,
    List<TerminalInlineComment>? payload,
  }) async {
    final effectivePayload = payload ?? commentsForScope(scopeKey);
    if (_sending || effectivePayload.isEmpty) {
      return false;
    }
    final generation = ++_sendGeneration;
    _sending = true;
    notifyListeners();
    var sent = false;
    final summary = summaryController.text;
    try {
      sent = await onSend(
        List<TerminalInlineComment>.unmodifiable(effectivePayload),
        summary,
      );
    } catch (_) {
      sent = false;
    } finally {
      if (!_disposed && generation == _sendGeneration) {
        _sending = false;
        if (sent) {
          _commentsByScope.remove(scopeKey);
          _trayOpen = false;
          _activeDraft = null;
          commentController.clear();
          summaryController.clear();
        }
        notifyListeners();
        if (sent) {
          onCommentsChanged?.call(const <TerminalInlineComment>[]);
        }
      }
    }
    return sent;
  }

  /// Non-destructively synchronizes [scopeKey]'s comment queue to [comments]
  /// without disturbing any open draft, tray state, in-flight send, other
  /// scopes, or text controllers.
  void hydrateScope(
    String scopeKey,
    List<TerminalInlineComment> comments, {
    bool notify = false,
  }) {
    final existing =
        _commentsByScope[scopeKey] ?? const <TerminalInlineComment>[];
    if (listEquals(existing, comments)) {
      return;
    }
    if (comments.isEmpty) {
      _commentsByScope.remove(scopeKey);
    } else {
      _commentsByScope[scopeKey] = List<TerminalInlineComment>.of(comments);
      final minNext = nextTerminalInlineCommentSeq(_allCommentIds());
      if (minNext > _nextSeq) {
        _nextSeq = minNext;
      }
    }
    if (notify) {
      notifyListeners();
    }
  }

  /// Drops cached per-scope queues (e.g. when switching workspace instances)
  /// without mutating text controllers.
  void clearScopes({bool notify = false}) {
    if (_commentsByScope.isEmpty) {
      return;
    }
    _commentsByScope.clear();
    if (notify) {
      notifyListeners();
    }
  }

  /// Resets the controller state for [scopeKey] (e.g. when a file viewer
  /// switches to a different path).
  void reset({
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
    TerminalInlineCommentDraft? initialDraft,
    bool initialTrayOpen = false,
    String scopeKey = defaultScope,
    bool notify = true,
  }) {
    if (initialComments.isEmpty) {
      _commentsByScope.remove(scopeKey);
    } else {
      _commentsByScope[scopeKey] = List<TerminalInlineComment>.of(
        initialComments,
      );
    }
    _nextSeq = nextTerminalInlineCommentSeq(_allCommentIds());
    _activeDraft = initialDraft;
    _trayOpen = initialTrayOpen && initialComments.isNotEmpty;
    _sendGeneration++;
    _sending = false;
    final text = initialDraft?.initialText ?? '';
    commentController
      ..text = text
      ..selection = TextSelection.collapsed(offset: text.length);
    summaryController.clear();
    if (notify) {
      notifyListeners();
    }
  }

  Iterable<String> _allCommentIds() =>
      _commentsByScope.values.expand((list) => list.map((c) => c.id));

  @override
  void dispose() {
    _disposed = true;
    commentController.dispose();
    if (_ownsSummaryController) {
      summaryController.dispose();
    }
    super.dispose();
  }
}
