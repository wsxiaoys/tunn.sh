import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar_layout.dart';

void main() {
  group('partitionTerminalKeyboardItems', () {
    test('deduplicates built-ins, filters upload when omitted, and injects ~', () {
      const rows = [
        TerminalKeyboardRow(
          items: [
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.tab),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.control),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.upload),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.home),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowUp),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowLeft),
          ],
        ),
        TerminalKeyboardRow(
          items: [
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.slash),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.pipe),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowDown),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowRight),
          ],
        ),
      ];

      final layoutWithoutUpload = partitionTerminalKeyboardItems(
        rows,
        includeUpload: false,
      );
      expect(
        layoutWithoutUpload.primary.map((item) => item.action).toList(),
        [
          TerminalKeyboardAction.escape,
          TerminalKeyboardAction.tab,
          TerminalKeyboardAction.control,
        ],
      );
      expect(
        layoutWithoutUpload.upper.map((item) => item.action).toList(),
        [TerminalKeyboardAction.escape, TerminalKeyboardAction.tab],
      );
      expect(
        layoutWithoutUpload.lower.map((item) => item.action).toList(),
        [TerminalKeyboardAction.control, TerminalKeyboardAction.home],
      );
      expect(
        layoutWithoutUpload.symbols.map((item) => item.displayLabel).toList(),
        ['|', '~', '/'],
      );
      expect(
        layoutWithoutUpload.collapsedArrows.map((item) => item.action).toList(),
        [TerminalKeyboardAction.arrowUp, TerminalKeyboardAction.arrowDown],
      );
      expect(layoutWithoutUpload.arrows, hasLength(4));

      final layoutWithUpload = partitionTerminalKeyboardItems(
        rows,
        includeUpload: true,
      );
      expect(
        layoutWithUpload.primary.map((item) => item.action),
        contains(TerminalKeyboardAction.upload),
      );
    });
  });

  group('controlKeyFor and built-in action mappings', () {
    test('maps uppercase A-Z to TerminalKey and rejects invalid inputs', () {
      expect(controlKeyFor('A'), TerminalKey.keyA);
      expect(controlKeyFor('Z'), TerminalKey.keyZ);
      expect(controlKeyFor('a'), isNull);
      expect(controlKeyFor('1'), isNull);
      expect(controlKeyFor(null), isNull);
    });

    test('maps built-in key, control, and symbol actions cleanly', () {
      expect(
        terminalKeyForBuiltInAction(TerminalKeyboardAction.escape),
        TerminalKey.escape,
      );
      expect(
        controlKeyForBuiltInAction(TerminalKeyboardAction.controlC),
        TerminalKey.keyC,
      );
      expect(textForBuiltInAction(TerminalKeyboardAction.pipe), '|');
      expect(
        terminalKeyForBuiltInAction(TerminalKeyboardAction.pipe),
        isNull,
      );
    });
  });
}
