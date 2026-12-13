import 'dart:convert';

import 'package:flutter/services.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/src/text_input.dart';
import 'package:vt/vt.dart';

Widget _wrap(Widget child) {
  return Directionality(
    textDirection: TextDirection.ltr,
    child: Center(
      child: SizedBox(width: 640, height: 320, child: child),
    ),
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
}
