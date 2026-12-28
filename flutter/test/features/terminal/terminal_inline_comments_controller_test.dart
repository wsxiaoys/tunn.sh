import 'dart:async';
import 'dart:typed_data';

import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/core/presentation/inline_comments/inline_comments_controller.dart';

TerminalInlineComment _comment(
  String id, {
  String text = 'Fix this',
  TerminalInlineCommentKind kind = TerminalInlineCommentKind.line,
  int? lineNumber,
  int? diffLineIndex,
  String? snippet,
}) {
  return TerminalInlineComment(
    id: id,
    kind: kind,
    targetLabel: 'lib/app.dart:L${lineNumber ?? 1}',
    anchor: 'lib/app.dart:L${lineNumber ?? 1}',
    comment: text,
    lineNumber: lineNumber,
    diffLineIndex: diffLineIndex,
    snippet: snippet,
  );
}

TerminalInlineCommentDraft _draft({
  String initialText = '',
  String? editingCommentId,
  TerminalInlineCommentKind kind = TerminalInlineCommentKind.line,
  int? lineNumber = 12,
  int? diffLineIndex,
  String? snippet = 'final x = 1;',
}) {
  return TerminalInlineCommentDraft(
    kind: kind,
    targetLabel: 'lib/app.dart:L12',
    anchor: 'lib/app.dart:L12',
    initialText: initialText,
    editingCommentId: editingCommentId,
    lineNumber: lineNumber,
    diffLineIndex: diffLineIndex,
    snippet: snippet,
  );
}

void main() {
  group('TerminalInlineCommentsController', () {
    test('initializes defaults and respects initialComments/Draft/Tray', () {
      final empty = TerminalInlineCommentsController(initialTrayOpen: true);
      expect(empty.comments, isEmpty);
      expect(empty.activeDraft, isNull);
      expect(empty.trayOpen, isFalse);
      expect(empty.showTray, isFalse);
      expect(empty.sending, isFalse);
      expect(empty.nextCommentId(), 'comment-1');
      empty.dispose();

      final seeded = TerminalInlineCommentsController(
        initialComments: [_comment('comment-4')],
        initialDraft: _draft(initialText: 'prefill'),
        initialTrayOpen: true,
      );
      expect(seeded.comments.map((c) => c.id), ['comment-4']);
      expect(seeded.activeDraft?.initialText, 'prefill');
      expect(seeded.commentController.text, 'prefill');
      expect(seeded.trayOpen, isTrue);
      // Tray is suppressed while a draft is active.
      expect(seeded.showTray, isFalse);
      expect(seeded.nextCommentId(), 'comment-5');
      seeded.dispose();
    });

    test('openDraft, cancelDraft, openTray, closeTray, dismissTransientUi', () {
      final controller = TerminalInlineCommentsController(
        initialComments: [_comment('comment-1')],
      );
      var notifications = 0;
      controller.addListener(() => notifications++);

      // Open tray works when non-empty.
      expect(controller.openTray(), isTrue);
      expect(controller.trayOpen, isTrue);
      expect(controller.showTray, isTrue);
      expect(notifications, 1);

      // Opening a draft closes the tray and seeds commentController.
      controller.openDraft(_draft(initialText: 'hello'));
      expect(controller.activeDraft, isNotNull);
      expect(controller.trayOpen, isFalse);
      expect(controller.showTray, isFalse);
      expect(controller.commentController.text, 'hello');
      expect(controller.commentController.selection.baseOffset, 5);

      // Cancel clears draft and input.
      controller.cancelDraft();
      expect(controller.activeDraft, isNull);
      expect(controller.commentController.text, isEmpty);

      // Dismiss transient UI clears both tray and draft.
      controller.openTray();
      controller.openDraft(_draft(initialText: 'keep-or-clear'));
      controller.dismissTransientUi();
      expect(controller.activeDraft, isNull);
      expect(controller.trayOpen, isFalse);
      expect(controller.commentController.text, 'keep-or-clear');

      controller.openDraft(_draft(initialText: 'to-clear'));
      controller.dismissTransientUi(clearCommentInput: true);
      expect(controller.activeDraft, isNull);
      expect(controller.commentController.text, isEmpty);

      // closeTray on closed tray is a no-op.
      final before = notifications;
      controller.closeTray();
      expect(notifications, before);

      // openTray on empty scope returns false.
      expect(controller.openTray(scopeKey: 'other'), isFalse);

      controller.dispose();
    });

    test('commitDraft appends new comment and edits existing comment', () {
      final observed = <List<TerminalInlineComment>>[];
      final controller = TerminalInlineCommentsController(
        onCommentsChanged: observed.add,
      );

      // No active draft -> no-op.
      final noop = controller.commitDraft();
      expect(noop.committed, isFalse);

      // Whitespace-only text closes draft without mutating queue.
      controller.openDraft(_draft());
      controller.commentController.text = '   \n\t  ';
      final blank = controller.commitDraft();
      expect(blank.committed, isTrue);
      expect(blank.mutatedQueue, isFalse);
      expect(blank.addedNew, isFalse);
      expect(controller.comments, isEmpty);
      expect(observed, isEmpty);

      // Non-empty text appends a new comment.
      controller.openDraft(_draft(lineNumber: 42, snippet: 'return 0;'));
      controller.commentController.text = '  Check edge case  ';
      final added = controller.commitDraft();
      expect(added.committed, isTrue);
      expect(added.mutatedQueue, isTrue);
      expect(added.addedNew, isTrue);
      expect(added.queuedPayloadToSend, isNull);
      expect(controller.comments, hasLength(1));
      expect(controller.comments.first.id, 'comment-1');
      expect(controller.comments.first.comment, 'Check edge case');
      expect(controller.comments.first.lineNumber, 42);
      expect(controller.comments.first.snippet, 'return 0;');
      expect(controller.activeDraft, isNull);
      expect(controller.commentController.text, isEmpty);
      expect(observed, hasLength(1));

      // Edit existing comment preserves id and metadata.
      controller.editComment(controller.comments.first);
      expect(controller.activeDraft?.isEditing, isTrue);
      expect(controller.activeDraft?.editingCommentId, 'comment-1');
      expect(controller.commentController.text, 'Check edge case');

      controller.commentController.text = 'Updated note';
      final edited = controller.commitDraft();
      expect(edited.committed, isTrue);
      expect(edited.mutatedQueue, isTrue);
      expect(edited.addedNew, isFalse);
      expect(controller.comments, hasLength(1));
      expect(controller.comments.first.id, 'comment-1');
      expect(controller.comments.first.comment, 'Updated note');
      expect(controller.comments.first.lineNumber, 42);
      expect(observed, hasLength(2));

      controller.dispose();
    });

    test('commitDraft supports queue-send vs single-send on immediate', () {
      final controller = TerminalInlineCommentsController(
        initialComments: [_comment('comment-1', text: 'Queued')],
      );
      controller.summaryController.text = 'Keep my compose draft';

      // Single-send mode for a brand-new draft does NOT mutate queue or summary.
      controller.openDraft(_draft(kind: TerminalInlineCommentKind.quote));
      controller.commentController.text = 'Immediate question';
      final singleResult = controller.commitDraft(
        sendImmediately: true,
        sendSingleOnImmediate: true,
      );
      expect(singleResult.committed, isTrue);
      expect(singleResult.mutatedQueue, isFalse);
      expect(singleResult.addedNew, isFalse);
      expect(singleResult.queuedPayloadToSend, isNull);
      expect(singleResult.singleCommentToSend?.id, 'comment-2');
      expect(singleResult.singleCommentToSend?.comment, 'Immediate question');
      expect(controller.comments.map((c) => c.id), ['comment-1']);
      expect(controller.summaryController.text, 'Keep my compose draft');

      // Single-send mode with blank text yields null singleCommentToSend.
      controller.openDraft(_draft(kind: TerminalInlineCommentKind.quote));
      controller.commentController.text = '   ';
      final blankSingle = controller.commitDraft(
        sendImmediately: true,
        sendSingleOnImmediate: true,
      );
      expect(blankSingle.committed, isTrue);
      expect(blankSingle.singleCommentToSend, isNull);

      // Editing an existing comment with sendImmediately + sendSingleOnImmediate
      // updates the queue and returns queuedPayloadToSend.
      controller.editComment(controller.comments.first);
      controller.commentController.text = 'Edited queued';
      final editSend = controller.commitDraft(
        sendImmediately: true,
        sendSingleOnImmediate: true,
      );
      expect(editSend.committed, isTrue);
      expect(editSend.mutatedQueue, isTrue);
      expect(editSend.singleCommentToSend, isNull);
      expect(editSend.queuedPayloadToSend?.single.comment, 'Edited queued');

      // Standard queue-send mode appends and returns full queue.
      controller.openDraft(_draft());
      controller.commentController.text = 'Second item';
      final queueSend = controller.commitDraft(sendImmediately: true);
      expect(queueSend.committed, isTrue);
      expect(queueSend.addedNew, isTrue);
      expect(queueSend.queuedPayloadToSend?.length, 2);

      controller.dispose();
    });

    test(
      'removeComment and clearAll respect clearSummary flags and sending guard',
      () async {
        final observed = <List<TerminalInlineComment>>[];
        final controller = TerminalInlineCommentsController(
          initialComments: [_comment('comment-1'), _comment('comment-2')],
          initialTrayOpen: true,
          onCommentsChanged: observed.add,
        );
        controller.summaryController.text = 'Overall summary';

        // Unknown id is a no-op.
        controller.removeComment('comment-999');
        expect(controller.comments, hasLength(2));
        expect(observed, isEmpty);

        // Removing one leaves tray open and summary intact.
        controller.removeComment('comment-1');
        expect(controller.comments.map((c) => c.id), ['comment-2']);
        expect(controller.trayOpen, isTrue);
        expect(controller.summaryController.text, 'Overall summary');

        // Removing last with clearSummaryWhenEmpty: false keeps summary.
        controller.removeComment('comment-2', clearSummaryWhenEmpty: false);
        expect(controller.comments, isEmpty);
        expect(controller.trayOpen, isFalse);
        expect(controller.summaryController.text, 'Overall summary');

        // Removing last with clearSummaryWhenEmpty: true clears summary.
        controller.addComment(_comment('comment-3'));
        controller.openTray();
        controller.removeComment('comment-3');
        expect(controller.comments, isEmpty);
        expect(controller.trayOpen, isFalse);
        expect(controller.summaryController.text, isEmpty);

        // clearAll with clearSummary: false keeps summary.
        controller.addComment(_comment('comment-4'));
        controller.openTray();
        controller.summaryController.text = 'Keep me';
        controller.clearAll(clearSummary: false);
        expect(controller.comments, isEmpty);
        expect(controller.trayOpen, isFalse);
        expect(controller.summaryController.text, 'Keep me');

        // clearAll with clearSummary: true clears summary.
        controller.addComment(_comment('comment-5'));
        controller.clearAll();
        expect(controller.summaryController.text, isEmpty);

        // clearAll is blocked while sending.
        controller.addComment(_comment('comment-6'));
        final completer = Completer<bool>();
        final sendFuture = controller.sendQueued(
          onSend: (_, _) => completer.future,
        );
        expect(controller.sending, isTrue);
        controller.clearAll();
        expect(controller.comments, hasLength(1));
        completer.complete(false);
        await sendFuture;

        controller.dispose();
      },
    );

    test(
      'sendQueued handles success, failure, exception, re-entrancy, and commitDraft guard',
      () async {
        final observed = <List<TerminalInlineComment>>[];
        final controller = TerminalInlineCommentsController(
          initialComments: [_comment('comment-1')],
          initialTrayOpen: true,
          onCommentsChanged: observed.add,
        );
        controller.summaryController.text = 'Batch summary';

        // Async failure preserves queue and summary.
        final failed = await controller.sendQueued(
          onSend: (payload, summary) async {
            expect(payload, hasLength(1));
            expect(summary, 'Batch summary');
            return false;
          },
        );
        expect(failed, isFalse);
        expect(controller.sending, isFalse);
        expect(controller.comments, hasLength(1));
        expect(controller.trayOpen, isTrue);
        expect(controller.summaryController.text, 'Batch summary');
        expect(observed, isEmpty);

        // Exception is caught as false and preserves state.
        final threw = await controller.sendQueued(
          onSend: (_, _) async => throw StateError('network down'),
        );
        expect(threw, isFalse);
        expect(controller.sending, isFalse);
        expect(controller.comments, hasLength(1));

        // Re-entrancy and commitDraft(sendImmediately: true) guard while sending.
        final completer = Completer<bool>();
        var sendCalls = 0;
        final inFlight = controller.sendQueued(
          onSend: (_, _) {
            sendCalls++;
            return completer.future;
          },
        );
        expect(controller.sending, isTrue);

        // Second sendQueued returns false immediately without invoking onSend.
        expect(
          await controller.sendQueued(
            onSend: (_, _) {
              sendCalls++;
              return true;
            },
          ),
          isFalse,
        );
        expect(sendCalls, 1);

        // commitDraft(sendImmediately: true) is ignored while sending.
        controller.openDraft(_draft(initialText: 'in-progress'));
        final blockedCommit = controller.commitDraft(sendImmediately: true);
        expect(blockedCommit.committed, isFalse);
        expect(controller.activeDraft, isNotNull);

        // Complete with true clears queue, tray, draft, and both text controllers.
        completer.complete(true);
        expect(await inFlight, isTrue);
        expect(controller.sending, isFalse);
        expect(controller.comments, isEmpty);
        expect(controller.trayOpen, isFalse);
        expect(controller.activeDraft, isNull);
        expect(controller.commentController.text, isEmpty);
        expect(controller.summaryController.text, isEmpty);
        expect(observed, hasLength(1));
        expect(observed.single, isEmpty);

        // Sending when empty returns false.
        expect(await controller.sendQueued(onSend: (_, _) => true), isFalse);

        controller.dispose();
      },
    );

    test('sendQueued safely ignores completion when disposed mid-flight', () async {
      final controller = TerminalInlineCommentsController(
        initialComments: [_comment('comment-1')],
      );
      var notifications = 0;
      controller.addListener(() => notifications++);

      final completer = Completer<bool>();
      final future = controller.sendQueued(onSend: (_, _) => completer.future);
      expect(notifications, 1);

      controller.dispose();
      completer.complete(true);
      expect(await future, isTrue);
      // No post-dispose notification or exception.
      expect(notifications, 1);
    });

    test('isolates queues across multiple scopes', () async {
      final controller = TerminalInlineCommentsController();
      controller.addComment(_comment('comment-1'), scopeKey: 'tab-a');
      controller.addComment(_comment('comment-2'), scopeKey: 'tab-b');

      expect(controller.commentsForScope('tab-a').map((c) => c.id), [
        'comment-1',
      ]);
      expect(controller.commentsForScope('tab-b').map((c) => c.id), [
        'comment-2',
      ]);
      expect(controller.comments, isEmpty);

      expect(controller.openTray(scopeKey: 'tab-a'), isTrue);
      expect(controller.showTrayForScope('tab-a'), isTrue);
      expect(controller.showTrayForScope('tab-b'), isTrue);
      expect(controller.showTrayForScope('tab-c'), isFalse);

      await controller.sendQueued(
        scopeKey: 'tab-a',
        onSend: (payload, _) {
          expect(payload.map((c) => c.id), ['comment-1']);
          return true;
        },
      );
      expect(controller.commentsForScope('tab-a'), isEmpty);
      expect(controller.commentsForScope('tab-b').map((c) => c.id), [
        'comment-2',
      ]);

      controller.dispose();
    });

    test(
      'hydrateScope updates queue non-destructively without mutating drafts, tray, other scopes, or text controllers',
      () {
        final controller = TerminalInlineCommentsController(
          initialComments: [_comment('comment-1')],
          initialScope: 'tab-a',
        );
        controller.addComment(_comment('comment-2'), scopeKey: 'tab-b');
        controller.summaryController.text = 'Batch summary';
        controller.openDraft(_draft(initialText: 'Draft in progress'));
        var notifications = 0;
        controller.addListener(() => notifications++);

        // Hydrating tab-b with a new external list preserves active draft,
        // text controllers, tab-a, and bumps _nextSeq above comment-7.
        controller.hydrateScope('tab-b', [_comment('comment-7')]);
        expect(notifications, 0);
        expect(controller.activeDraft, isNotNull);
        expect(controller.commentController.text, 'Draft in progress');
        expect(controller.summaryController.text, 'Batch summary');
        expect(controller.commentsForScope('tab-a').map((c) => c.id), [
          'comment-1',
        ]);
        expect(controller.commentsForScope('tab-b').map((c) => c.id), [
          'comment-7',
        ]);
        expect(controller.nextCommentId(), 'comment-8');

        // Re-hydrating with an equal list is a no-op even when notify: true.
        controller.hydrateScope(
          'tab-b',
          [_comment('comment-7')],
          notify: true,
        );
        expect(notifications, 0);

        // Hydrating an empty list clears the scope cleanly.
        controller.hydrateScope('tab-b', const [], notify: true);
        expect(notifications, 1);
        expect(controller.commentsForScope('tab-b'), isEmpty);
        expect(controller.commentController.text, 'Draft in progress');

        controller.dispose();
      },
    );

    test('does not dispose external summaryController, disposes owned one', () {
      final external = TextEditingController(text: 'keep alive');
      final withExternal = TerminalInlineCommentsController(
        summaryController: external,
      );
      withExternal.dispose();

      // External controller remains usable after controller.dispose().
      external.text = 'still works';
      expect(external.text, 'still works');
      external.dispose();

      final withOwned = TerminalInlineCommentsController();
      final ownedSummary = withOwned.summaryController;
      withOwned.dispose();
      expect(() => ownedSummary.addListener(() {}), throwsA(isA<Error>()));
    });

    test('addComment maintains strictly monotonic ID sequence', () {
      final controller = TerminalInlineCommentsController();
      controller.addComment(_comment('comment-10'));
      expect(controller.nextCommentId(), 'comment-11');

      // Removing comments never rewinds the sequence.
      controller.removeComment('comment-10');
      expect(controller.nextCommentId(), 'comment-12');

      // Non-numeric IDs still advance sequence above total count when needed.
      final fresh = TerminalInlineCommentsController();
      fresh.addComment(_comment('screenshot-abc'));
      expect(fresh.nextCommentId(), 'comment-2');

      controller.dispose();
      fresh.dispose();
    });

    test('reset replaces state and respects notify flag', () {
      final controller = TerminalInlineCommentsController(
        initialComments: [_comment('comment-1')],
        initialTrayOpen: true,
      );
      controller.summaryController.text = 'old summary';
      var notifications = 0;
      controller.addListener(() => notifications++);

      controller.reset(
        initialComments: [_comment('comment-7')],
        initialDraft: _draft(initialText: 'new draft'),
        initialTrayOpen: true,
      );
      expect(notifications, 1);
      expect(controller.comments.map((c) => c.id), ['comment-7']);
      expect(controller.activeDraft?.initialText, 'new draft');
      expect(controller.commentController.text, 'new draft');
      expect(controller.summaryController.text, isEmpty);
      expect(controller.trayOpen, isTrue);
      expect(controller.nextCommentId(), 'comment-8');

      // notify: false updates state without notifying listeners.
      controller.reset(notify: false);
      expect(notifications, 1);
      expect(controller.comments, isEmpty);
      expect(controller.activeDraft, isNull);
      expect(controller.trayOpen, isFalse);

      controller.dispose();
    });

    test(
      'reset mid-flight ignores stale sendQueued completion and preserves new state',
      () async {
        final onChangedEvents = <List<TerminalInlineComment>>[];
        final controller = TerminalInlineCommentsController(
          initialComments: [_comment('comment-1', text: 'Old file comment')],
          onCommentsChanged: onChangedEvents.add,
        );

        final firstCompleter = Completer<bool>();
        final firstSend = controller.sendQueued(
          onSend: (_, _) => firstCompleter.future,
        );
        expect(controller.sending, isTrue);

        // Switch file (reset) while first send is still awaiting.
        controller.reset(
          initialComments: [_comment('comment-2', text: 'New file comment')],
          initialDraft: _draft(initialText: 'Keep me'),
          initialTrayOpen: true,
        );
        controller.summaryController.text = 'New summary';
        expect(controller.sending, isFalse);

        // Start a second send on the new file so we verify the stale completion
        // also does not flip sending=false prematurely.
        final secondCompleter = Completer<bool>();
        final secondSend = controller.sendQueued(
          onSend: (_, _) => secondCompleter.future,
        );
        expect(controller.sending, isTrue);

        // Stale first send completes with true; must be completely ignored.
        firstCompleter.complete(true);
        expect(await firstSend, isTrue);
        expect(controller.sending, isTrue);
        expect(controller.comments.map((c) => c.id), ['comment-2']);
        expect(controller.activeDraft?.initialText, 'Keep me');
        expect(controller.summaryController.text, 'New summary');
        expect(onChangedEvents, isEmpty);

        // Second send completes cleanly and clears the new file's state.
        secondCompleter.complete(true);
        expect(await secondSend, isTrue);
        expect(controller.sending, isFalse);
        expect(controller.comments, isEmpty);
        expect(controller.summaryController.text, isEmpty);
        expect(onChangedEvents, hasLength(1));

        controller.dispose();
      },
    );

    test('dismissTransientUi respects notify: false', () {
      final controller = TerminalInlineCommentsController(
        initialComments: [_comment('comment-1')],
        initialDraft: _draft(initialText: 'In progress'),
      );
      var notifications = 0;
      controller.addListener(() => notifications++);

      controller.dismissTransientUi(clearCommentInput: true, notify: false);
      expect(notifications, 0);
      expect(controller.activeDraft, isNull);
      expect(controller.trayOpen, isFalse);
      expect(controller.commentController.text, isEmpty);

      controller.dispose();
    });

    test(
      'commitDraft with missing editingCommentId does not mutate or fire onCommentsChanged',
      () {
        final onChangedEvents = <List<TerminalInlineComment>>[];
        final controller = TerminalInlineCommentsController(
          onCommentsChanged: onChangedEvents.add,
        );

        controller.openDraft(
          _draft(initialText: 'Updated text', editingCommentId: 'comment-999'),
        );
        final result = controller.commitDraft();

        expect(result.committed, isTrue);
        expect(result.mutatedQueue, isFalse);
        expect(result.addedNew, isFalse);
        expect(controller.comments, isEmpty);
        expect(controller.activeDraft, isNull);
        expect(onChangedEvents, isEmpty);

        controller.dispose();
      },
    );

    test(
      'commitDraft(sendImmediately: true) with blank input still returns existing queue',
      () {
        final controller = TerminalInlineCommentsController(
          initialComments: [_comment('comment-1', text: 'Existing')],
        );
        controller.openDraft(_draft());
        controller.commentController.text = '   ';

        final result = controller.commitDraft(sendImmediately: true);
        expect(result.committed, isTrue);
        expect(result.mutatedQueue, isFalse);
        expect(result.queuedPayloadToSend?.map((c) => c.id), ['comment-1']);

        controller.dispose();
      },
    );

    test(
      'editing a screenshot comment preserves screenshotBytes',
      () {
        final bytes = Uint8List.fromList(<int>[137, 80, 78, 71]);
        final original = TerminalInlineComment(
          id: 'comment-1',
          kind: TerminalInlineCommentKind.screenshot,
          targetLabel: 'Annotated screenshot',
          anchor: 'viewport',
          comment: 'Initial note',
          screenshotBytes: bytes,
        );
        final controller = TerminalInlineCommentsController(
          initialComments: [original],
        );

        controller.editComment(controller.comments.single);
        controller.commentController.text = 'Updated note';
        final result = controller.commitDraft();

        expect(result.mutatedQueue, isTrue);
        final updated = controller.comments.single;
        expect(updated.id, 'comment-1');
        expect(updated.kind, TerminalInlineCommentKind.screenshot);
        expect(updated.comment, 'Updated note');
        expect(updated.screenshotBytes, bytes);

        controller.dispose();
      },
    );
  });
}
