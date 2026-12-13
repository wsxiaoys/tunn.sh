import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

void main() {
  group('OSC 10 / 11 color queries', () {
    test('answers a foreground query with the theme foreground', () {
      final terminal = VtTerminal(cols: 80, rows: 24)
        ..colorForegroundDefault = const RgbColor(0xF6, 0xF6, 0xF6)
        ..colorBackgroundDefault = const RgbColor(0x16, 0x16, 0x16);
      addTearDown(terminal.dispose);
      final output = <String>[];
      terminal.onWritePty = (bytes) => output.add(utf8.decode(bytes));

      terminal.write(Uint8List.fromList(utf8.encode('\x1b]10;?\x07')));

      expect(output, ['\x1b]10;rgb:f6f6/f6f6/f6f6\x07']);
    });

    test('answers a background query terminated with ST', () {
      final terminal = VtTerminal(cols: 80, rows: 24)
        ..colorForegroundDefault = const RgbColor(0xF6, 0xF6, 0xF6)
        ..colorBackgroundDefault = const RgbColor(0x16, 0x16, 0x16);
      addTearDown(terminal.dispose);
      final output = <String>[];
      terminal.onWritePty = (bytes) => output.add(utf8.decode(bytes));

      terminal.write(Uint8List.fromList(utf8.encode('\x1b]11;?\x1b\\')));

      expect(output, ['\x1b]11;rgb:1616/1616/1616\x1b\\']);
    });

    test('stays silent when no colors are set', () {
      final terminal = VtTerminal(cols: 80, rows: 24);
      addTearDown(terminal.dispose);
      final output = <String>[];
      terminal.onWritePty = (bytes) => output.add(utf8.decode(bytes));

      terminal.write(
        Uint8List.fromList(utf8.encode('\x1b]10;?\x07\x1b]11;?\x07')),
      );

      expect(output, isEmpty);
    });
  });

  group('mouse taps in Input line mode', () {
    testWidgets(
      'readOnly terminal reports taps and invokes onTapTerminal when mouse tracking is on',
      (tester) async {
        final wireSession = FakeTerminalSession();
        final controller = TerminalSessionController(
          host: buildHost('mouse-node'),
          repository: FakeTerminalRepository.immediate(wireSession),
        );
        addTearDown(controller.dispose);
        var taps = 0;

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalSurface(
                session: controller,
                palette: AppPalette.tunn,
                brightness: Brightness.dark,
                fontFamily: 'monospace',
                fontSize: 13,
                onFontSizeChanged: (_) {},
                terminalMouseInput: true,
                focusNode: null,
                readOnly: true,
                onTapTerminal: () => taps++,
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        // Enable click mouse tracking and SGR reporting.
        controller.writeTerminal('\x1b[?1000h\x1b[?1006h');
        await tester.pump();

        await tester.tap(find.byType(VtTerminalView));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 400));

        final sent = wireSession.sent.map(utf8.decode).toList();
        expect(sent.any((event) => event.startsWith('\x1b[<')), isTrue);
        expect(taps, 1);
      },
    );

    testWidgets(
      'readOnly terminal falls through to onTapTerminal when tracking is off',
      (tester) async {
        final wireSession = FakeTerminalSession();
        final controller = TerminalSessionController(
          host: buildHost('mouse-node-off'),
          repository: FakeTerminalRepository.immediate(wireSession),
        );
        addTearDown(controller.dispose);
        var taps = 0;

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalSurface(
                session: controller,
                palette: AppPalette.tunn,
                brightness: Brightness.dark,
                fontFamily: 'monospace',
                fontSize: 13,
                onFontSizeChanged: (_) {},
                terminalMouseInput: true,
                focusNode: null,
                readOnly: true,
                onTapTerminal: () => taps++,
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        await tester.tap(find.byType(VtTerminalView));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 400));

        expect(wireSession.sent, isEmpty);
        expect(taps, 1);
      },
    );
  });
}
