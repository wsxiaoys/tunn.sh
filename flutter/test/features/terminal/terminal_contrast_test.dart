import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  group('contrast', () {
    test('contrastRatio spans 1 to 21', () {
      expect(
        contrastRatio(const Color(0xFFFFFFFF), const Color(0xFF000000)),
        closeTo(21, 0.01),
      );
      expect(
        contrastRatio(const Color(0xFF000000), const Color(0xFFFFFFFF)),
        closeTo(21, 0.01),
      );
      expect(
        contrastRatio(const Color(0xFF336699), const Color(0xFF336699)),
        closeTo(1, 0.001),
      );
    });

    test('readable returns null when the text already reads', () {
      expect(
        readable(const Color(0xFFFFFFFF), const Color(0xFF000000)),
        isNull,
      );
    });

    test('readable pushes dark-on-dark text lighter to reach 4.5:1', () {
      const foreground = Color(0xFF202020);
      const background = Color(0xFF101010);
      final adjusted = readable(foreground, background);
      expect(adjusted, isNotNull);
      expect(
        contrastRatio(adjusted!, background),
        greaterThanOrEqualTo(minContrastRatio),
      );
      expect(luminance(adjusted), greaterThan(luminance(foreground)));
    });

    test('readable pushes light-on-light text darker to reach 4.5:1', () {
      const foreground = Color(0xFFE0E0E0);
      const background = Color(0xFFF0F0F0);
      final adjusted = readable(foreground, background);
      expect(adjusted, isNotNull);
      expect(
        contrastRatio(adjusted!, background),
        greaterThanOrEqualTo(minContrastRatio),
      );
      expect(luminance(adjusted), lessThan(luminance(foreground)));
    });

    test('toLab / fromLab round-trips through OKLab', () {
      for (final color in const [
        Color(0xFF7DD3A8),
        Color(0xFF82AAFF),
        Color(0xFF161616),
        Color(0xFFFFFFFF),
        Color(0xFFE8D48A),
      ]) {
        final lab = toLab(color);
        final back = fromLab(lab);
        expect((back.r * 255).round(), closeTo((color.r * 255).round(), 1));
        expect((back.g * 255).round(), closeTo((color.g * 255).round(), 1));
        expect((back.b * 255).round(), closeTo((color.b * 255).round(), 1));
      }
    });

    test('flipPanel flips a dark gray panel on a light page', () {
      const panel = Color(0xFF2A2A2A);
      const page = Color(0xFFFFFFFF);
      final flipped = flipPanel(panel, page);
      expect(flipped, isNotNull);
      expect(luminance(flipped!), greaterThan(luminance(panel)));
    });

    test('flipPanel flips a light gray panel on a dark page', () {
      const panel = Color(0xFFD0D0D0);
      const page = Color(0xFF161616);
      final flipped = flipPanel(panel, page);
      expect(flipped, isNotNull);
      expect(luminance(flipped!), lessThan(luminance(panel)));
    });

    test('flipPanel leaves colored backgrounds alone', () {
      const page = Color(0xFFFFFFFF);
      expect(flipPanel(const Color(0xFF0000FF), page), isNull);
      expect(flipPanel(const Color(0xFFFF0000), page), isNull);
      expect(flipPanel(const Color(0xFF00FF00), page), isNull);
    });

    test('flipPanel leaves a neutral already on this side alone', () {
      expect(
        flipPanel(const Color(0xFF2A2A2A), const Color(0xFF161616)),
        isNull,
      );
    });

    test('isBoxDrawingLine covers U+2500-U+257F', () {
      expect(isBoxDrawingLine(0x2500), isTrue);
      expect(isBoxDrawingLine(0x2502), isTrue);
      expect(isBoxDrawingLine(0x257F), isTrue);
      expect(isBoxDrawingLine(0x24FF), isFalse);
      expect(isBoxDrawingLine(0x2580), isFalse);
    });
  });

  group('OSC 10 / 11 color queries', () {
    test('answers a foreground query with the theme foreground', () {
      final terminal = Terminal()
        ..foregroundColor = const Color(0xFFF6F6F6)
        ..backgroundColor = const Color(0xFF161616);
      final output = <String>[];
      terminal.onOutput = output.add;

      terminal.write('\x1b]10;?\x07');

      expect(output, ['\x1b]10;rgb:f6f6/f6f6/f6f6\x1b\\']);
    });

    test('answers a background query terminated with ST', () {
      final terminal = Terminal()
        ..foregroundColor = const Color(0xFFF6F6F6)
        ..backgroundColor = const Color(0xFF161616);
      final output = <String>[];
      terminal.onOutput = output.add;

      terminal.write('\x1b]11;?\x1b\\');

      expect(output, ['\x1b]11;rgb:1616/1616/1616\x1b\\']);
    });

    test('stays silent when no colors are set', () {
      final terminal = Terminal();
      final output = <String>[];
      terminal.onOutput = output.add;

      terminal.write('\x1b]10;?\x07\x1b]11;?\x07');

      expect(output, isEmpty);
    });
  });

  group('mouse taps in Input line mode', () {
    testWidgets('readOnly terminal reports taps when mouse tracking is on', (
      tester,
    ) async {
      final terminal = Terminal();
      final output = <String>[];
      terminal.onOutput = output.add;
      final controller = TerminalController();
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalView(
              terminal,
              controller: controller,
              readOnly: true,
            ),
          ),
        ),
      );

      // Enable click mouse tracking and SGR reporting.
      terminal.write('\x1b[?1000h\x1b[?1006h');
      await tester.pump();

      await tester.tap(find.byType(TerminalView));
      await tester.pump();

      expect(output.any((event) => event.startsWith('\x1b[<')), isTrue);

      // Let the gesture detector's double-tap timer expire.
      await tester.pump(const Duration(milliseconds: 400));
    });

    testWidgets(
      'readOnly terminal falls through to onTapUp when tracking is off',
      (tester) async {
        final terminal = Terminal();
        final output = <String>[];
        terminal.onOutput = output.add;
        var tapUps = 0;
        final controller = TerminalController();
        addTearDown(controller.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalView(
                terminal,
                controller: controller,
                readOnly: true,
                onTapUp: (_, _) => tapUps++,
              ),
            ),
          ),
        );

        await tester.tap(find.byType(TerminalView));
        await tester.pump();

        expect(output, isEmpty);
        expect(tapUps, 1);

        // Let the gesture detector's double-tap timer expire.
        await tester.pump(const Duration(milliseconds: 400));
      },
    );
  });
}
