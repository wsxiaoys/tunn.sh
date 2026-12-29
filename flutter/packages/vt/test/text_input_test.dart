import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/src/text_input.dart';
import 'package:vt/vt.dart';

Widget _wrap(Widget child) {
  return Directionality(
    textDirection: TextDirection.ltr,
    child: Center(child: SizedBox(width: 640, height: 320, child: child)),
  );
}

void main() {
  group('VtTextInput IME auto-pair handling', () {
    testWidgets(
      'single-callback auto-pair emits pair once + arrowLeft via VtTerminalView',
      (tester) async {
        final terminal = VtTerminal(cols: 40, rows: 10);
        final focusNode = FocusNode();
        final emitted = <Uint8List>[];

        addTearDown(() {
          focusNode.dispose();
          terminal.dispose();
        });

        await tester.pumpWidget(
          _wrap(
            VtTerminalView(
              terminal,
              focusNode: focusNode,
              autofocus: true,
              autoResize: false,
              deleteDetection: true,
              onInput: emitted.add,
            ),
          ),
        );
        await tester.pump();

        final inputState = tester.state<VtTextInputState>(
          find.byType(VtTextInput),
        );

        // Single-callback ASCII auto-pair: '  ()' with cursor between '(' and ')'.
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '  ()',
            selection: TextSelection.collapsed(offset: 3),
          ),
        );

        expect(emitted.map(utf8.decode).toList(), ['()', '\x1b[D']);
        emitted.clear();

        // Single-callback CJK auto-pair: '  （）' with cursor between '（' and '）'.
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '  （）',
            selection: TextSelection.collapsed(offset: 3),
          ),
        );

        expect(emitted.map(utf8.decode).toList(), ['（）', '\x1b[D']);
      },
    );

    testWidgets(
      'two-callback auto-pair race suppresses duplicate insert and emits arrowLeft once',
      (tester) async {
        final terminal = VtTerminal(cols: 40, rows: 10);
        final focusNode = FocusNode();
        final emitted = <Uint8List>[];

        addTearDown(() {
          focusNode.dispose();
          terminal.dispose();
        });

        await tester.pumpWidget(
          _wrap(
            VtTerminalView(
              terminal,
              focusNode: focusNode,
              autofocus: true,
              autoResize: false,
              deleteDetection: true,
              onInput: emitted.add,
            ),
          ),
        );
        await tester.pump();

        final inputState = tester.state<VtTextInputState>(
          find.byType(VtTextInput),
        );

        // ASCII two-callback race: CB1 inserts '()' with cursor at end (4),
        // CB2 arrives with stale text '  ()' and cursor moved to middle (3).
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '  ()',
            selection: TextSelection.collapsed(offset: 4),
          ),
        );
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '  ()',
            selection: TextSelection.collapsed(offset: 3),
          ),
        );

        expect(emitted.map(utf8.decode).toList(), ['()', '\x1b[D']);
        emitted.clear();

        // CJK two-callback race: CB1 inserts '（）' with cursor at end (4),
        // CB2 arrives with stale text '  （）' and cursor moved to middle (3).
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '  （）',
            selection: TextSelection.collapsed(offset: 4),
          ),
        );
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '  （）',
            selection: TextSelection.collapsed(offset: 3),
          ),
        );

        expect(emitted.map(utf8.decode).toList(), ['（）', '\x1b[D']);
      },
    );

    testWidgets(
      'repeated typing of same char or auto-pair still emits both occurrences',
      (tester) async {
        final focusNode = FocusNode();
        final inserts = <String>[];
        var leftMoves = 0;

        addTearDown(focusNode.dispose);

        await tester.pumpWidget(
          _wrap(
            VtTextInput(
              focusNode: focusNode,
              autofocus: true,
              deleteDetection: true,
              onInsert: inserts.add,
              onDelete: () {},
              onMoveCursorLeft: () => leftMoves++,
              onAction: (_) {},
              onKeyEvent: (_, _) => KeyEventResult.ignored,
              child: const SizedBox.expand(),
            ),
          ),
        );
        await tester.pump();

        final inputState = tester.state<VtTextInputState>(
          find.byType(VtTextInput),
        );

        // Typing 'a' twice in a row.
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '  a',
            selection: TextSelection.collapsed(offset: 3),
          ),
        );
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '  a',
            selection: TextSelection.collapsed(offset: 3),
          ),
        );

        expect(inserts, ['a', 'a']);
        expect(leftMoves, 0);
        inserts.clear();

        // Typing '()' twice in a row (two-callback IME).
        for (var i = 0; i < 2; i++) {
          inputState.updateEditingValue(
            const TextEditingValue(
              text: '  ()',
              selection: TextSelection.collapsed(offset: 4),
            ),
          );
          inputState.updateEditingValue(
            const TextEditingValue(
              text: '  ()',
              selection: TextSelection.collapsed(offset: 3),
            ),
          );
        }

        expect(inserts, ['()', '()']);
        expect(leftMoves, 2);
        inserts.clear();
        leftMoves = 0;

        // Typing '()' twice in a row (single-callback IME).
        for (var i = 0; i < 2; i++) {
          inputState.updateEditingValue(
            const TextEditingValue(
              text: '  ()',
              selection: TextSelection.collapsed(offset: 3),
            ),
          );
        }

        expect(inserts, ['()', '()']);
        expect(leftMoves, 2);
      },
    );

    testWidgets(
      'non-pair 2-char insert with stale selection-only CB2 suppresses duplicate without arrowLeft',
      (tester) async {
        final focusNode = FocusNode();
        final inserts = <String>[];
        var leftMoves = 0;

        addTearDown(focusNode.dispose);

        await tester.pumpWidget(
          _wrap(
            VtTextInput(
              focusNode: focusNode,
              autofocus: true,
              deleteDetection: true,
              onInsert: inserts.add,
              onDelete: () {},
              onMoveCursorLeft: () => leftMoves++,
              onAction: (_) {},
              onKeyEvent: (_, _) => KeyEventResult.ignored,
              child: const SizedBox.expand(),
            ),
          ),
        );
        await tester.pump();

        final inputState = tester.state<VtTextInputState>(
          find.byType(VtTextInput),
        );

        // Two-callback non-pair 'ab'.
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '  ab',
            selection: TextSelection.collapsed(offset: 4),
          ),
        );
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '  ab',
            selection: TextSelection.collapsed(offset: 3),
          ),
        );

        expect(inserts, ['ab']);
        expect(leftMoves, 0);
        inserts.clear();

        // Single-callback non-pair 'cd' with cursor in middle does NOT emit arrowLeft.
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '  cd',
            selection: TextSelection.collapsed(offset: 3),
          ),
        );

        expect(inserts, ['cd']);
        expect(leftMoves, 0);
      },
    );

    testWidgets(
      'single-callback and two-callback auto-pair work without deleteDetection sentinel',
      (tester) async {
        final focusNode = FocusNode();
        final inserts = <String>[];
        var leftMoves = 0;

        addTearDown(focusNode.dispose);

        await tester.pumpWidget(
          _wrap(
            VtTextInput(
              focusNode: focusNode,
              autofocus: true,
              onInsert: inserts.add,
              onDelete: () {},
              onMoveCursorLeft: () => leftMoves++,
              onAction: (_) {},
              onKeyEvent: (_, _) => KeyEventResult.ignored,
              child: const SizedBox.expand(),
            ),
          ),
        );
        await tester.pump();

        final inputState = tester.state<VtTextInputState>(
          find.byType(VtTextInput),
        );

        // Single-callback without sentinel.
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '()',
            selection: TextSelection.collapsed(offset: 1),
          ),
        );
        expect(inserts, ['()']);
        expect(leftMoves, 1);
        inserts.clear();
        leftMoves = 0;

        // Two-callback without sentinel.
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '【】',
            selection: TextSelection.collapsed(offset: 2),
          ),
        );
        inputState.updateEditingValue(
          const TextEditingValue(
            text: '【】',
            selection: TextSelection.collapsed(offset: 1),
          ),
        );
        expect(inserts, ['【】']);
        expect(leftMoves, 1);
      },
    );
  });

  group('VtTextInput deleteDetection sentinel and multi-delete', () {
    testWidgets(
      'uses 32-space sentinel on iOS and handles inserts, auto-pairs, and cursor drift',
      (tester) async {
        debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
        try {
          final focusNode = FocusNode();
          final inserts = <String>[];
          var deletes = 0;
          var leftMoves = 0;

          addTearDown(focusNode.dispose);

          await tester.pumpWidget(
            _wrap(
              VtTextInput(
                focusNode: focusNode,
                autofocus: true,
                deleteDetection: true,
                onInsert: inserts.add,
                onDelete: () => deletes++,
                onMoveCursorLeft: () => leftMoves++,
                onAction: (_) {},
                onKeyEvent: (_, _) => KeyEventResult.ignored,
                child: const SizedBox.expand(),
              ),
            ),
          );
          await tester.pump();

          final sentinel = ' ' * 32;
          final inputState = tester.state<VtTextInputState>(
            find.byType(VtTextInput),
          );

          expect(inputState.currentTextEditingValue?.text, sentinel);
          expect(
            inputState.currentTextEditingValue?.selection,
            const TextSelection.collapsed(offset: 32),
          );
          expect(tester.testTextInput.editingState?['text'], sentinel);
          expect(tester.testTextInput.editingState?['selectionBase'], 32);
          expect(tester.testTextInput.editingState?['selectionExtent'], 32);

          // Text insertion after 32-space sentinel.
          inputState.updateEditingValue(
            TextEditingValue(
              text: '${sentinel}hi',
              selection: const TextSelection.collapsed(offset: 34),
            ),
          );
          expect(inserts, ['hi']);
          expect(deletes, 0);
          expect(tester.testTextInput.editingState?['text'], sentinel);
          inserts.clear();

          // Auto-pair against 32-space sentinel moves cursor left once.
          inputState.updateEditingValue(
            TextEditingValue(
              text: '$sentinel()',
              selection: const TextSelection.collapsed(offset: 33),
            ),
          );
          expect(inserts, ['()']);
          expect(leftMoves, 1);
          inserts.clear();
          leftMoves = 0;

          // Cursor-only drift inside 32-space sentinel resets without emitting.
          inputState.updateEditingValue(
            TextEditingValue(
              text: sentinel,
              selection: const TextSelection.collapsed(offset: 5),
            ),
          );
          expect(inserts, isEmpty);
          expect(deletes, 0);
          expect(tester.testTextInput.editingState?['text'], sentinel);
          expect(tester.testTextInput.editingState?['selectionBase'], 32);
          expect(tester.testTextInput.editingState?['selectionExtent'], 32);
        } finally {
          debugDefaultTargetPlatformOverride = null;
        }
      },
    );

    testWidgets('keeps 2-space sentinel on non-iOS platforms', (tester) async {
      debugDefaultTargetPlatformOverride = TargetPlatform.android;
      try {
        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);

        await tester.pumpWidget(
          _wrap(
            VtTextInput(
              focusNode: focusNode,
              autofocus: true,
              deleteDetection: true,
              onInsert: (_) {},
              onDelete: () {},
              onAction: (_) {},
              onKeyEvent: (_, _) => KeyEventResult.ignored,
              child: const SizedBox.expand(),
            ),
          ),
        );
        await tester.pump();

        final inputState = tester.state<VtTextInputState>(
          find.byType(VtTextInput),
        );
        expect(inputState.currentTextEditingValue?.text, '  ');
        expect(
          inputState.currentTextEditingValue?.selection,
          const TextSelection.collapsed(offset: 2),
        );
        expect(tester.testTextInput.editingState?['text'], '  ');
        expect(tester.testTextInput.editingState?['selectionBase'], 2);
        expect(tester.testTextInput.editingState?['selectionExtent'], 2);
      } finally {
        debugDefaultTargetPlatformOverride = null;
      }
    });

    testWidgets(
      'emits exact delete count on non-iOS when a single update shortens sentinel by k > 1 chars',
      (tester) async {
        debugDefaultTargetPlatformOverride = TargetPlatform.android;
        try {
          final focusNode = FocusNode();
          var deletes = 0;
          addTearDown(focusNode.dispose);

          await tester.pumpWidget(
            _wrap(
              VtTextInput(
                focusNode: focusNode,
                autofocus: true,
                deleteDetection: true,
                onInsert: (_) {},
                onDelete: () => deletes++,
                onAction: (_) {},
                onKeyEvent: (_, _) => KeyEventResult.ignored,
                child: const SizedBox.expand(),
              ),
            ),
          );
          await tester.pump();

          final inputState = tester.state<VtTextInputState>(
            find.byType(VtTextInput),
          );

          inputState.updateEditingValue(
            const TextEditingValue(
              selection: TextSelection.collapsed(offset: 0),
            ),
          );
          expect(deletes, 2);
          expect(tester.testTextInput.editingState?['text'], '  ');

          // Second 2 -> 0 delete after reset emits 2 more deletes.
          inputState.updateEditingValue(
            const TextEditingValue(
              selection: TextSelection.collapsed(offset: 0),
            ),
          );
          expect(deletes, 4);
        } finally {
          debugDefaultTargetPlatformOverride = null;
        }
      },
    );

    testWidgets(
      'emits exact delete count on iOS when a single update shortens sentinel by k > 1 chars',
      (tester) async {
        debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
        try {
          final focusNode = FocusNode();
          var deletes = 0;
          addTearDown(focusNode.dispose);

          await tester.pumpWidget(
            _wrap(
              VtTextInput(
                focusNode: focusNode,
                autofocus: true,
                deleteDetection: true,
                onInsert: (_) {},
                onDelete: () => deletes++,
                onAction: (_) {},
                onKeyEvent: (_, _) => KeyEventResult.ignored,
                child: const SizedBox.expand(),
              ),
            ),
          );
          await tester.pump();

          final inputState = tester.state<VtTextInputState>(
            find.byType(VtTextInput),
          );

          inputState.updateEditingValue(
            TextEditingValue(
              text: ' ' * 29,
              selection: const TextSelection.collapsed(offset: 29),
            ),
          );
          expect(deletes, 3);
          expect(tester.testTextInput.editingState?['text'], ' ' * 32);
        } finally {
          debugDefaultTargetPlatformOverride = null;
        }
      },
    );

    testWidgets(
      'held-Backspace repeat before reset emits exact delete count without double-counting',
      (tester) async {
        debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
        try {
          final focusNode = FocusNode();
          final inserts = <String>[];
          var deletes = 0;
          addTearDown(focusNode.dispose);

          await tester.pumpWidget(
            _wrap(
              VtTextInput(
                focusNode: focusNode,
                autofocus: true,
                deleteDetection: true,
                onInsert: inserts.add,
                onDelete: () => deletes++,
                onAction: (_) {},
                onKeyEvent: (_, _) => KeyEventResult.ignored,
                child: const SizedBox.expand(),
              ),
            ),
          );
          await tester.pump();

          final inputState = tester.state<VtTextInputState>(
            find.byType(VtTextInput),
          );

          // Consecutive repeats before iOS processes setEditingState(32):
          // 32 -> 31 -> 30 -> 29 must emit 1 + 1 + 1 = 3 deletes total.
          for (final len in [31, 30, 29]) {
            inputState.updateEditingValue(
              TextEditingValue(
                text: ' ' * len,
                selection: TextSelection.collapsed(offset: len),
              ),
            );
          }
          expect(deletes, 3);

          // Once iOS processes the reset to 32 spaces, the next Backspace
          // sends 31 spaces (1 delete), then 30 spaces before reset (1 delete).
          for (final len in [31, 30]) {
            inputState.updateEditingValue(
              TextEditingValue(
                text: ' ' * len,
                selection: TextSelection.collapsed(offset: len),
              ),
            );
          }
          expect(deletes, 5);

          // Separate single taps with reset between each (32 -> 31, reset, 32 -> 31).
          inputState.updateEditingValue(
            TextEditingValue(
              text: ' ' * 31,
              selection: const TextSelection.collapsed(offset: 31),
            ),
          );
          inputState.updateEditingValue(
            TextEditingValue(
              text: ' ' * 31,
              selection: const TextSelection.collapsed(offset: 31),
            ),
          );
          expect(deletes, 7);

          // Typing right after held Backspace before reset applies
          // (buffer still at 30 spaces -> 30 spaces + 'a') strips stale spaces.
          inputState.updateEditingValue(
            TextEditingValue(
              text: ' ' * 30,
              selection: const TextSelection.collapsed(offset: 30),
            ),
          );
          expect(deletes, 8);
          inputState.updateEditingValue(
            TextEditingValue(
              text: '${' ' * 30}a',
              selection: const TextSelection.collapsed(offset: 31),
            ),
          );
          expect(inserts, ['a']);
          expect(deletes, 8);

          // After an insert, the delete baseline is cleared so a 32 -> 29 jump
          // emits 3 deletes.
          inputState.updateEditingValue(
            TextEditingValue(
              text: ' ' * 29,
              selection: const TextSelection.collapsed(offset: 29),
            ),
          );
          expect(deletes, 11);
        } finally {
          debugDefaultTargetPlatformOverride = null;
        }
      },
    );

    testWidgets(
      'CJK composing started on shortened iOS sentinel before reset strips spaces on commit and emits no deletes on cancel',
      (tester) async {
        debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
        try {
          final focusNode = FocusNode();
          final inserts = <String>[];
          final composing = <String?>[];
          var deletes = 0;
          addTearDown(focusNode.dispose);

          await tester.pumpWidget(
            _wrap(
              VtTextInput(
                focusNode: focusNode,
                autofocus: true,
                deleteDetection: true,
                onInsert: inserts.add,
                onDelete: () => deletes++,
                onComposing: composing.add,
                onAction: (_) {},
                onKeyEvent: (_, _) => KeyEventResult.ignored,
                child: const SizedBox.expand(),
              ),
            ),
          );
          await tester.pump();

          final sentinel = ' ' * 32;
          final inputState = tester.state<VtTextInputState>(
            find.byType(VtTextInput),
          );

          // Held Backspace shortens buffer to 30 spaces before reset applies.
          for (final len in [31, 30]) {
            inputState.updateEditingValue(
              TextEditingValue(
                text: ' ' * len,
                selection: TextSelection.collapsed(offset: len),
              ),
            );
          }
          expect(deletes, 2);
          composing.clear();

          // Start CJK composing on the shortened 30-space sentinel before reset,
          // then commit '你': must emit '你' with 0 leaked spaces and 0 extra deletes.
          inputState.updateEditingValue(
            TextEditingValue(
              text: '${' ' * 30}ni',
              selection: const TextSelection.collapsed(offset: 32),
              composing: const TextRange(start: 30, end: 32),
            ),
          );
          expect(composing, ['ni']);
          inputState.updateEditingValue(
            TextEditingValue(
              text: '${' ' * 30}你',
              selection: const TextSelection.collapsed(offset: 31),
            ),
          );
          expect(inserts, ['你']);
          expect(deletes, 2);
          expect(composing, ['ni', null]);
          expect(tester.testTextInput.editingState?['text'], sentinel);
          inserts.clear();
          composing.clear();

          // Held Backspace again to 30 spaces before reset applies.
          for (final len in [31, 30]) {
            inputState.updateEditingValue(
              TextEditingValue(
                text: ' ' * len,
                selection: TextSelection.collapsed(offset: len),
              ),
            );
          }
          expect(deletes, 4);
          composing.clear();

          // Start CJK composing on the shortened 30-space sentinel and cancel
          // back to 30 spaces: must emit 0 spurious deletes and reset to 32 spaces.
          inputState.updateEditingValue(
            TextEditingValue(
              text: '${' ' * 30}n',
              selection: const TextSelection.collapsed(offset: 31),
              composing: const TextRange(start: 30, end: 31),
            ),
          );
          expect(composing, ['n']);
          inputState.updateEditingValue(
            TextEditingValue(
              text: ' ' * 30,
              selection: const TextSelection.collapsed(offset: 30),
            ),
          );
          expect(inserts, isEmpty);
          expect(deletes, 4);
          expect(composing, ['n', null]);
          expect(tester.testTextInput.editingState?['text'], sentinel);
          expect(tester.testTextInput.editingState?['selectionBase'], 32);
          expect(tester.testTextInput.editingState?['selectionExtent'], 32);
          composing.clear();

          // After a delete followed by platform reset, CJK composing on the full
          // 32-space sentinel clears the stale delete baseline and commits '你'.
          inputState.updateEditingValue(
            TextEditingValue(
              text: ' ' * 31,
              selection: const TextSelection.collapsed(offset: 31),
            ),
          );
          expect(deletes, 5);
          composing.clear();
          inputState.updateEditingValue(
            TextEditingValue(
              text: '${sentinel}ni',
              selection: const TextSelection.collapsed(offset: 34),
              composing: const TextRange(start: 32, end: 34),
            ),
          );
          inputState.updateEditingValue(
            TextEditingValue(
              text: '$sentinel你',
              selection: const TextSelection.collapsed(offset: 33),
            ),
          );
          expect(inserts, ['你']);
          expect(deletes, 5);
          expect(composing, ['ni', null]);
          expect(tester.testTextInput.editingState?['text'], sentinel);
        } finally {
          debugDefaultTargetPlatformOverride = null;
        }
      },
    );

    testWidgets(
      'cursor-only drift on shortened iOS sentinel before reset emits no spurious deletes',
      (tester) async {
        debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
        try {
          final focusNode = FocusNode();
          final inserts = <String>[];
          var deletes = 0;
          addTearDown(focusNode.dispose);

          await tester.pumpWidget(
            _wrap(
              VtTextInput(
                focusNode: focusNode,
                autofocus: true,
                deleteDetection: true,
                onInsert: inserts.add,
                onDelete: () => deletes++,
                onAction: (_) {},
                onKeyEvent: (_, _) => KeyEventResult.ignored,
                child: const SizedBox.expand(),
              ),
            ),
          );
          await tester.pump();

          final sentinel = ' ' * 32;
          final inputState = tester.state<VtTextInputState>(
            find.byType(VtTextInput),
          );

          // Shorten sentinel to 30 spaces before reset applies.
          for (final len in [31, 30]) {
            inputState.updateEditingValue(
              TextEditingValue(
                text: ' ' * len,
                selection: TextSelection.collapsed(offset: len),
              ),
            );
          }
          expect(deletes, 2);

          // Selection-only cursor drift on the shortened 30-space sentinel must
          // emit 0 spurious deletes and reset back to the 32-space sentinel.
          inputState.updateEditingValue(
            TextEditingValue(
              text: ' ' * 30,
              selection: const TextSelection.collapsed(offset: 5),
            ),
          );
          expect(inserts, isEmpty);
          expect(deletes, 2);
          expect(tester.testTextInput.editingState?['text'], sentinel);
          expect(tester.testTextInput.editingState?['selectionBase'], 32);
          expect(tester.testTextInput.editingState?['selectionExtent'], 32);
        } finally {
          debugDefaultTargetPlatformOverride = null;
        }
      },
    );
  });
}
