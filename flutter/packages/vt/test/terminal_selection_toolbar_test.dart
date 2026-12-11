import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

void main() {
  testWidgets(
    'selectionContextMenuItemsBuilder prepends custom action, formats selection without touching clipboard, and clears selection',
    (tester) async {
      final clipboardCalls = <MethodCall>[];
      tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
        SystemChannels.platform,
        (call) async {
          clipboardCalls.add(call);
          return null;
        },
      );
      addTearDown(() {
        tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
          SystemChannels.platform,
          null,
        );
      });

      final terminal = VtTerminal(cols: 40, rows: 10);
      terminal.write(Uint8List.fromList(utf8.encode('alpha bravo charlie\r\ndelta echo')));
      final viewKey = GlobalKey<VtTerminalViewState>();
      String? capturedText;
      List<ContextMenuButtonItem>? receivedDefaults;

      addTearDown(terminal.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: Center(
              child: SizedBox(
                width: 640,
                height: 320,
                child: VtTerminalView(
                  terminal,
                  key: viewKey,
                  autoResize: false,
                  selectionContextMenuItemsBuilder:
                      (defaultItems, selectedText, clearSelection) {
                        receivedDefaults = defaultItems;
                        return <ContextMenuButtonItem>[
                          ContextMenuButtonItem(
                            label: 'Comment',
                            onPressed: () {
                              capturedText = selectedText;
                              clearSelection();
                            },
                          ),
                          ...defaultItems,
                        ];
                      },
                ),
              ),
            ),
          ),
        ),
      );
      await tester.pump();

      final state = viewKey.currentState!;
      state.setSelection(
        const GridPoint.viewport(0, 0),
        const GridPoint.viewport(10, 0),
      );
      // Pump past the 150ms toolbar reveal delay.
      await tester.pump(const Duration(milliseconds: 200));

      expect(find.text('Comment'), findsOneWidget);
      expect(receivedDefaults, isNotNull);
      expect(
        receivedDefaults!.map((item) => item.type).toList(),
        [ContextMenuButtonType.copy, ContextMenuButtonType.selectAll],
      );

      final toolbar = tester.widget<AdaptiveTextSelectionToolbar>(
        find.byType(AdaptiveTextSelectionToolbar),
      );
      expect(toolbar.buttonItems, isNotNull);
      expect(toolbar.buttonItems!.first.label, 'Comment');
      expect(toolbar.buttonItems![1].type, ContextMenuButtonType.copy);

      await tester.tap(find.text('Comment'));
      await tester.pump();

      expect(capturedText, 'alpha bravo');
      expect(state.hasSelection, isFalse);
      expect(find.text('Comment'), findsNothing);
      expect(
        clipboardCalls.where((c) => c.method == 'Clipboard.setData'),
        isEmpty,
      );
    },
  );
}
