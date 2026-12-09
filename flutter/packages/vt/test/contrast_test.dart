import 'dart:ui';

import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

const _kLightPage = Color(0xFFF6F6F4);
const _kDarkPage = Color(0xFF161616);

void main() {
  group('readable', () {
    test('leaves colors that already read', () {
      expect(readable(const Color(0xFF1F1F1F), _kLightPage), isNull);
      expect(readable(const Color(0xFFE4E4E4), _kDarkPage), isNull);
    });

    test('ratio <= 1 leaves every color untouched', () {
      expect(
        readable(const Color(0xFF1F1F1F), const Color(0xFF282C34), ratio: 1.0),
        isNull,
      );
      expect(
        readable(const Color(0xFF808080), const Color(0xFF808080), ratio: 1.0),
        isNull,
      );
    });

    test('lightens dark text on a dark box (pi boxes on a light page)', () {
      const box = Color(0xFF282C34);
      const fg = Color(0xFF1F1F1F);
      final out = readable(fg, box);
      expect(out, isNotNull);
      expect(contrastRatio(out!, box), greaterThanOrEqualTo(4.5));
      expect((out.r * 255).round(), greaterThan(0x1F));
    });

    test('darkens light text on a light box', () {
      const box = Color(0xFFE3E6E9);
      const fg = Color(0xFFE4E4E4);
      final out = readable(fg, box);
      expect(out, isNotNull);
      expect(contrastRatio(out!, box), greaterThanOrEqualTo(4.5));
      expect((out.r * 255).round(), lessThan(0xE4));
    });

    test('does its best on a mid-gray box', () {
      const box = Color(0xFF808080);
      final out = readable(box, box);
      expect(out, isNotNull);
      expect(contrastRatio(out!, box), greaterThan(3.5));
    });
  });

  group('OKLab', () {
    test('round-trips within 1 per channel', () {
      const samples = [
        Color(0xFF000000),
        Color(0xFFFFFFFF),
        Color(0xFF282C34),
        Color(0xFF89B4FA),
      ];
      for (final c in samples) {
        final back = fromLab(toLab(c));
        expect(((back.r - c.r) * 255).abs(), lessThanOrEqualTo(1));
        expect(((back.g - c.g) * 255).abs(), lessThanOrEqualTo(1));
        expect(((back.b - c.b) * 255).abs(), lessThanOrEqualTo(1));
      }
    });
  });

  group('flipPanel', () {
    double lightness(Color c) => toLab(c).l;

    test('turns a dark gray box light on a light page, and back', () {
      const darkBox = Color(0xFF282C34);
      final light = flipPanel(darkBox, _kLightPage);
      expect(light, isNotNull);
      expect(lightness(light!), greaterThan(0.8));
      expect(lightness(light), lessThan(lightness(_kLightPage)));

      const lightBox = Color(0xFFE3E6E9);
      final dark = flipPanel(lightBox, _kDarkPage);
      expect(dark, isNotNull);
      expect(lightness(dark!), lessThan(0.45));
      expect(lightness(dark), greaterThan(lightness(_kDarkPage)));
    });

    test('keeps colored backgrounds and ones already on this side', () {
      // A blue tab.
      expect(flipPanel(const Color(0xFF89B4FA), _kLightPage), isNull);
      // A diff red.
      expect(flipPanel(const Color(0xFF5A1D1D), _kLightPage), isNull);
      // Already on this side.
      expect(flipPanel(const Color(0xFFE3E6E9), _kLightPage), isNull);
      expect(flipPanel(const Color(0xFF282C34), _kDarkPage), isNull);
    });
  });

  group('isBoxDrawingLine', () {
    test('matches U+2500..U+257F only', () {
      expect(isBoxDrawingLine(0x2500), isTrue);
      expect(isBoxDrawingLine(0x2502), isTrue);
      expect(isBoxDrawingLine(0x257F), isTrue);
      expect(isBoxDrawingLine(0x24FF), isFalse);
      expect(isBoxDrawingLine(0x2580), isFalse);
      expect(isBoxDrawingLine(0x0041), isFalse);
    });
  });
}
