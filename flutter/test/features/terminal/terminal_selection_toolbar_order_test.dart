import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

void main() {
  testWidgets(
    'TerminalSurface orders TUI selection toolbar buttons as Copy, Select All, Comment',
    (tester) async {
      final wireSession = FakeTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('toolbar-order-node'),
        repository: FakeTerminalRepository.immediate(wireSession),
      );
      addTearDown(controller.dispose);

      String? commentedQuote;

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: SizedBox(
              width: 640,
              height: 320,
              child: TerminalSurface(
                session: controller,
                palette: AppPalette.tunn,
                brightness: Brightness.dark,
                fontFamily: 'monospace',
                fontSize: 13,
                onFontSizeChanged: (_) {},
                terminalMouseInput: false,
                focusNode: null,
                onCommentSelection: (quote) => commentedQuote = quote,
              ),
            ),
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));

      controller.writeTerminal('alpha bravo charlie\r\ndelta echo\r\n');
      await tester.pump();

      final vtState = tester.state<VtTerminalViewState>(
        find.byType(VtTerminalView),
      );
      vtState.setSelection(
        const GridPoint.viewport(0, 0),
        const GridPoint.viewport(10, 0),
      );
      // Pump past the selection toolbar reveal delay.
      await tester.pump(const Duration(milliseconds: 250));

      final toolbar = tester.widget<AdaptiveTextSelectionToolbar>(
        find.byType(AdaptiveTextSelectionToolbar),
      );
      final items = toolbar.buttonItems;
      expect(items, isNotNull);
      expect(items!.length, 3);
      expect(items[0].type, ContextMenuButtonType.copy);
      expect(items[1].type, ContextMenuButtonType.selectAll);
      expect(items[2].type, ContextMenuButtonType.custom);
      expect(items[2].label, 'Comment');

      await tester.tap(find.text('Comment'));
      await tester.pump();

      expect(commentedQuote, 'alpha bravo');
      expect(vtState.hasSelection, isFalse);
    },
  );
}
