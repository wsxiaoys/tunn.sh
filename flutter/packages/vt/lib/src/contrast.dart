import 'dart:math' as math;
import 'dart:ui';

// Minimum contrast for text on a colored background, ported from
// `conduit_vt/lib/src/ui/contrast.dart` (originally `web/app/src/term/contrast.ts`).
// A program that picks a fixed background but leaves the text in the terminal's
// default color can end up dark on dark once the page is light, or light on
// light once it is dark; the text color is moved just far enough to read again.
// Backgrounds are left alone, except a neutral one made for the other theme
// ([flipPanel]).

/// WCAG AA minimum contrast ratio for body text.
const double kDefaultMinimumContrastRatio = 4.5;

double _channel(double c) {
  final s = c / 255;
  return s <= 0.03928
      ? s / 12.92
      : math.pow((s + 0.055) / 1.055, 2.4).toDouble();
}

/// WCAG relative luminance.
double luminance(Color color) {
  return 0.2126 * _channel(color.r * 255) +
      0.7152 * _channel(color.g * 255) +
      0.0722 * _channel(color.b * 255);
}

/// WCAG contrast ratio, 1 to 21.
double contrastRatio(Color a, Color b) {
  final la = luminance(a);
  final lb = luminance(b);
  return (math.max(la, lb) + 0.05) / (math.min(la, lb) + 0.05);
}

Color _opaque(int r, int g, int b) => Color.fromARGB(255, r, g, b);

/// [foreground] moved toward black or white, in steps, until it reads on
/// [background].
Color _push(Color foreground, Color background, double ratio, bool lighter) {
  var r = (foreground.r * 255).round();
  var g = (foreground.g * 255).round();
  var b = (foreground.b * 255).round();
  for (
    var i = 0;
    i < 20 && contrastRatio(_opaque(r, g, b), background) < ratio;
    i++
  ) {
    if (lighter) {
      r = math.min(255, (r + (255 - r) * 0.15 + 1).round());
      g = math.min(255, (g + (255 - g) * 0.15 + 1).round());
      b = math.min(255, (b + (255 - b) * 0.15 + 1).round());
    } else {
      r = math.max(0, (r * 0.85 - 1).round());
      g = math.max(0, (g * 0.85 - 1).round());
      b = math.max(0, (b * 0.85 - 1).round());
    }
  }
  return _opaque(r, g, b);
}

/// The text color to paint [foreground] on [background] with: null when it
/// already reads (including when [ratio] <= 1). It moves away from the
/// background (lighter on a dark one); if that cannot reach [ratio], whichever
/// direction does better wins.
Color? readable(
  Color foreground,
  Color background, {
  double ratio = kDefaultMinimumContrastRatio,
}) {
  if (ratio <= 1.0 || contrastRatio(foreground, background) >= ratio) {
    return null;
  }
  // Below this luminance, white contrasts more than black does.
  final darkBackground = luminance(background) < 0.179;
  final first = _push(foreground, background, ratio, darkBackground);
  if (contrastRatio(first, background) >= ratio) return first;
  final other = _push(foreground, background, ratio, !darkBackground);
  return contrastRatio(other, background) > contrastRatio(first, background)
      ? other
      : first;
}

/// An OKLab color (Björn Ottosson): lightness on its own axis, so a color's
/// lightness can flip while its hue and chroma stay.
class Oklab {
  const Oklab(this.l, this.a, this.b);

  final double l;
  final double a;
  final double b;
}

double _cbrt(double x) =>
    x < 0 ? -math.pow(-x, 1 / 3).toDouble() : math.pow(x, 1 / 3).toDouble();

double _cube(double x) => x * x * x;

/// sRGB (0-255) to OKLab.
Oklab toLab(Color color) {
  final r = _channel(color.r * 255);
  final g = _channel(color.g * 255);
  final b = _channel(color.b * 255);
  final l = _cbrt(0.4122214708 * r + 0.5363015887 * g + 0.0514459929 * b);
  final m = _cbrt(0.2119034982 * r + 0.6806995451 * g + 0.1073969566 * b);
  final s = _cbrt(0.0883024619 * r + 0.2817188376 * g + 0.6299787005 * b);
  return Oklab(
    0.2104542553 * l + 0.793617785 * m - 0.0040720468 * s,
    1.9779984951 * l - 2.428592205 * m + 0.4505937099 * s,
    0.0259040371 * l + 0.7827717662 * m - 0.808675766 * s,
  );
}

int _unlin(double v) {
  final c = v <= 0.0031308 ? 12.92 * v : 1.055 * math.pow(v, 1 / 2.4) - 0.055;
  return math.min(255, math.max(0, (c * 255).round()));
}

/// OKLab to sRGB.
Color fromLab(Oklab lab) {
  final l = _cube(lab.l + 0.3963377774 * lab.a + 0.2158037573 * lab.b);
  final m = _cube(lab.l - 0.1055613458 * lab.a - 0.0638541728 * lab.b);
  final s = _cube(lab.l - 0.0894841775 * lab.a - 1.291485548 * lab.b);
  return _opaque(
    _unlin(4.0767416621 * l - 3.3077115913 * m + 0.2309699292 * s),
    _unlin(-1.2684380046 * l + 2.6097574011 * m - 0.3413193965 * s),
    _unlin(-0.0041960863 * l - 0.7034186147 * m + 1.707608649 * s),
  );
}

/// Where a dark terminal and a light one sit, in OKLab lightness.
const double _darkPanelLightness = 0.2;
const double _lightPanelLightness = 0.97;

/// Below this chroma a color reads as a gray (a panel), not as a color.
const double _neutralChroma = 0.06;

/// A program's own background, flipped to this theme when it was clearly made
/// for the other one: a near-gray (a panel, a message box, a bar) on the far
/// side of the page's lightness. Its lightness is mirrored, so a box slightly
/// lighter than a dark terminal becomes one slightly darker than a light
/// terminal; hue and chroma stay. Colored backgrounds (a selected tab, a diff
/// line) and ones already on this side are left as they are. Null: unchanged.
Color? flipPanel(Color background, Color pageBackground) {
  final lab = toLab(background);
  if (math.sqrt(lab.a * lab.a + lab.b * lab.b) > _neutralChroma) return null;
  final pageL = toLab(pageBackground).l;
  final light = pageL > 0.6;
  if (light ? lab.l >= 0.5 : lab.l <= 0.6) return null;
  final other = light ? _darkPanelLightness : _lightPanelLightness;
  final flipped = math.min(1.0, math.max(0.0, pageL + other - lab.l));
  return fromLab(Oklab(flipped, lab.a, lab.b));
}

/// Box-drawing characters: U+2500–U+257F (│ ─ ┌ ┐ ├ …).
bool isBoxDrawingLine(int charCode) => charCode >= 0x2500 && charCode <= 0x257F;
