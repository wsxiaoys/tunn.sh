import 'dart:math' as math;

import 'package:flutter/material.dart';

/// Official monochrome brand mark for a coding-agent harness (`claude`,
/// `antigravity`, `codex`, `opencode`, `pi`) or plain shell (`''`).
///
/// Drawn directly as crisp vector paths with no extra runtime asset or package
/// dependencies, tinted with [color] so it stays monochrome in line with the
/// rest of the terminal chrome.
class AgentHarnessIcon extends StatelessWidget {
  const AgentHarnessIcon({
    required this.harness,
    required this.color,
    this.size = 16,
    super.key,
  });

  final String harness;
  final Color color;
  final double size;

  @override
  Widget build(BuildContext context) {
    final id = harness.trim().toLowerCase();
    if (id.isEmpty) {
      return Icon(Icons.terminal_rounded, size: size, color: color);
    }
    final spec = _agentIconSpecs[id];
    if (spec == null) {
      return Icon(Icons.smart_toy_outlined, size: size, color: color);
    }
    return SizedBox(
      width: size,
      height: size,
      child: CustomPaint(
        painter: _AgentMarkPainter(spec: spec, color: color),
      ),
    );
  }
}

class _PathLayer {
  const _PathLayer(
    this.data, {
    this.opacity = 1.0,
    this.fillType = PathFillType.nonZero,
  });

  final String data;
  final double opacity;
  final PathFillType fillType;
}

class _AgentIconSpec {
  const _AgentIconSpec({
    required this.viewBox,
    required this.layers,
  });

  final Rect viewBox;
  final List<_PathLayer> layers;
}

/// Official brand silhouettes for the supported node harnesses.
final Map<String, _AgentIconSpec> _agentIconSpecs = <String, _AgentIconSpec>{
  // Anthropic / Claude starburst mark.
  'claude': const _AgentIconSpec(
    viewBox: Rect.fromLTWH(0, 0, 256, 257),
    layers: [
      _PathLayer(
        'm50.228 170.321 50.357-28.257.843-2.463-.843-1.361h-2.462l-8.426-.518'
        '-28.775-.778-24.952-1.037-24.175-1.296-6.092-1.297L0 125.796l.583-3.759'
        ' 5.12-3.434 7.324.648 16.202 1.101 24.304 1.685 17.629 1.037 26.118'
        ' 2.722h4.148l.583-1.685-1.426-1.037-1.101-1.037-25.147-17.045-27.22'
        '-18.017-14.258-10.37-7.713-5.25-3.888-4.925-1.685-10.758 7-7.713'
        ' 9.397.649 2.398.648 9.527 7.323 20.35 15.75L94.817 91.9l3.889 3.24'
        ' 1.555-1.102.195-.777-1.75-2.917-14.453-26.118-15.425-26.572-6.87'
        '-11.018-1.814-6.61c-.648-2.723-1.102-4.991-1.102-7.778l7.972-10.823'
        'L71.42 0 82.05 1.426l4.472 3.888 6.61 15.101 10.694 23.786 16.591'
        ' 32.34 4.861 9.592 2.592 8.879.973 2.722h1.685v-1.556l1.36-18.211'
        ' 2.528-22.36 2.463-28.776.843-8.1 4.018-9.722 7.971-5.25 6.222 2.981'
        ' 5.12 7.324-.713 4.73-3.046 19.768-5.962 30.98-3.889 20.739h2.268'
        'l2.593-2.593 10.499-13.934 17.628-22.036 7.778-8.749 9.073-9.657'
        ' 5.833-4.601h11.018l8.1 12.055-3.628 12.443-11.342 14.388-9.398'
        ' 12.184-13.48 18.147-8.426 14.518.778 1.166 2.01-.194 30.46-6.481'
        ' 16.462-2.982 19.637-3.37 8.88 4.148.971 4.213-3.5 8.62-20.998 5.184'
        '-24.628 4.926-36.682 8.685-.454.324.519.648 16.526 1.555 7.065.389'
        'h17.304l32.21 2.398 8.426 5.574 5.055 6.805-.843 5.184-12.962 6.611'
        '-17.498-4.148-40.83-9.721-14-3.5h-1.944v1.167l11.666 11.406 21.387'
        ' 19.314 26.767 24.887 1.36 6.157-3.434 4.86-3.63-.518-23.526-17.693'
        '-9.073-7.972-20.545-17.304h-1.36v1.814l4.73 6.935 25.017 37.59'
        ' 1.296 11.536-1.814 3.76-6.481 2.268-7.13-1.297-14.647-20.544-15.1'
        '-23.138-12.185-20.739-1.49.843-7.194 77.448-3.37 3.953-7.778 2.981'
        '-6.48-4.925-3.436-7.972 3.435-15.749 4.148-20.544 3.37-16.333'
        ' 3.046-20.285 1.815-6.74-.13-.454-1.49.194-15.295 20.999-23.267'
        ' 31.433-18.406 19.702-4.407 1.75-7.648-3.954.713-7.064 4.277-6.286'
        ' 25.47-32.405 15.36-20.092 9.917-11.6-.065-1.686h-.583L44.07 198.125'
        'l-12.055 1.555-5.185-4.86.648-7.972 2.463-2.593 20.35-13.999-.064.065Z',
      ),
    ],
  ),
  // OpenAI / Codex knot mark.
  'codex': const _AgentIconSpec(
    viewBox: Rect.fromLTWH(100, 100, 411, 411),
    layers: [
      _PathLayer(
        'M252.794 108.802C289.191 99.0484 326.265 110.305 351.148 135.135'
        'C385.113 126.072 422.85 134.862 449.492 161.505C476.136 188.149'
        ' 484.925 225.888 475.862 259.85V259.854C500.696 284.735 511.95'
        ' 321.81 502.198 358.207C492.447 394.602 464.161 421.084 430.215'
        ' 430.217C421.083 464.162 394.603 492.448 358.206 502.199C321.812'
        ' 511.951 284.734 500.693 259.852 475.864C225.887 484.927 188.15'
        ' 476.137 161.507 449.495C134.864 422.851 126.073 385.111 135.136'
        ' 351.149C110.304 326.266 99.0496 289.192 108.801 252.795C118.552'
        ' 216.4 146.84 189.918 180.784 180.785C189.917 146.841 216.396'
        ' 118.553 252.794 108.802ZM374.292 407.145C374.292 411.271 372.092'
        ' 415.086 368.517 417.148L283.723 466.102C302.487 480.585 327.555'
        ' 486.459 352.217 479.852C386.997 470.532 410.068 439.312 410.555'
        ' 405.006V317.717C410.555 315.08 409.125 312.621 406.843 311.303'
        'L374.292 292.509V407.145ZM251.868 415.897C248.296 417.959 243.893'
        ' 417.959 240.317 415.897L155.526 366.942C152.366 390.436 159.811'
        ' 415.08 177.866 433.136H177.863C203.325 458.594 241.896 462.962'
        ' 271.85 446.232L347.449 402.586C349.735 401.268 351.148 398.8'
        ' 351.148 396.163V358.579L251.868 415.897ZM368.602 220.628C366.319'
        ' 219.309 363.474 219.318 361.191 220.637L328.641 239.431L427.921'
        ' 296.749C431.496 298.811 433.697 302.627 433.697 306.752V404.661'
        'C455.622 395.654 473.244 376.881 479.851 352.218C489.169 317.442'
        ' 473.668 281.85 444.201 264.274L368.602 220.628ZM177.303 206.34'
        'C155.377 215.348 137.756 234.122 131.148 258.783C121.832 293.561'
        ' 137.331 329.153 166.799 346.727L242.398 390.373C244.68 391.692'
        ' 247.525 391.684 249.807 390.366L282.357 371.572L183.078 314.253'
        'C179.504 312.189 177.303 308.375 177.303 304.251V206.34ZM259.849'
        ' 279.145V331.858L305.5 358.213L351.15 331.858V279.145L305.5'
        ' 252.789L259.849 279.145ZM327.276 144.9C308.512 130.418 283.445'
        ' 124.543 258.782 131.15C224.002 140.471 200.931 171.691 200.445'
        ' 205.995V293.286C200.445 295.923 201.875 298.381 204.158 299.7'
        'L236.707 318.493V203.856C236.707 199.731 238.909 195.916 242.483'
        ' 193.853L327.276 144.9ZM433.137 177.867C407.675 152.407 369.103'
        ' 148.038 339.149 164.769L263.55 208.415C261.265 209.734 259.852'
        ' 212.202 259.852 214.838V252.423L359.132 195.105C362.703 193.041'
        ' 367.108 193.041 370.682 195.105L455.473 244.06C458.635 220.567'
        ' 451.189 195.922 433.135 177.867H433.137Z',
        fillType: PathFillType.evenOdd,
      ),
    ],
  ),
  // Antigravity silhouette mark.
  'antigravity': const _AgentIconSpec(
    viewBox: Rect.fromLTWH(0, 0, 24, 24),
    layers: [
      _PathLayer(
        'M21.8 22.6c1.3 1 3.3.3 1.5-1.5C17.7 15.7 18.9 1 12 1 5.2 1 6.3 15.7'
        '.8 21.1c-2 2 .2 2.5 1.5 1.5C7.5 19.1 7.2 13 12 13c4.9 0 4.6 6.2'
        ' 9.8 9.7Z',
      ),
    ],
  ),
  // OpenCode geometric frame mark.
  'opencode': const _AgentIconSpec(
    viewBox: Rect.fromLTWH(0, 0, 300, 300),
    layers: [
      _PathLayer('M210 240H90V120H210V240Z', opacity: 0.35),
      _PathLayer(
        'M210 60H90V240H210V60ZM270 300H30V0H270V300Z',
        fillType: PathFillType.evenOdd,
      ),
    ],
  ),
  // Pi stepped block mark.
  'pi': const _AgentIconSpec(
    viewBox: Rect.fromLTWH(0, 0, 24, 24),
    layers: [
      _PathLayer(
        'M1 1h16.5v11H12v5.5H6.5V23H1zm5.5 5.5V12H12V6.5z',
        fillType: PathFillType.evenOdd,
      ),
      _PathLayer('M17.5 12H23v11h-5.5z'),
    ],
  ),
};

final Map<String, Path> _parsedPathCache = <String, Path>{};

Path _cachedPath(String data, PathFillType fillType) {
  final key = '${fillType.index}:$data';
  return _parsedPathCache.putIfAbsent(
    key,
    () => _parseSvgPath(data)..fillType = fillType,
  );
}

class _AgentMarkPainter extends CustomPainter {
  const _AgentMarkPainter({required this.spec, required this.color});

  final _AgentIconSpec spec;
  final Color color;

  @override
  void paint(Canvas canvas, Size size) {
    final vb = spec.viewBox;
    final scale = math.min(size.width / vb.width, size.height / vb.height);
    final dx = (size.width - vb.width * scale) / 2 - vb.left * scale;
    final dy = (size.height - vb.height * scale) / 2 - vb.top * scale;
    canvas.save();
    canvas.translate(dx, dy);
    canvas.scale(scale);
    for (final layer in spec.layers) {
      final paint = Paint()
        ..color = layer.opacity >= 1.0
            ? color
            : color.withValues(alpha: color.a * layer.opacity)
        ..style = PaintingStyle.fill
        ..isAntiAlias = true;
      canvas.drawPath(_cachedPath(layer.data, layer.fillType), paint);
    }
    canvas.restore();
  }

  @override
  bool shouldRepaint(_AgentMarkPainter oldDelegate) =>
      oldDelegate.spec != spec || oldDelegate.color != color;
}

/// Minimal SVG path parser covering the commands used by [_agentIconSpecs]:
/// `M/m`, `L/l`, `H/h`, `V/v`, `C/c`, and `Z/z`.
Path _parseSvgPath(String d) {
  final path = Path();
  final len = d.length;
  var i = 0;
  var cx = 0.0;
  var cy = 0.0;
  var sx = 0.0;
  var sy = 0.0;
  var cmd = '';

  bool isDigit(int c) => c >= 48 && c <= 57;

  void skipSeparators() {
    while (i < len) {
      final c = d.codeUnitAt(i);
      if (c == 32 || c == 9 || c == 10 || c == 13 || c == 44) {
        i += 1;
      } else {
        break;
      }
    }
  }

  bool hasNumber() {
    skipSeparators();
    if (i >= len) {
      return false;
    }
    final c = d.codeUnitAt(i);
    return isDigit(c) || c == 43 || c == 45 || c == 46;
  }

  double readNumber() {
    skipSeparators();
    final start = i;
    if (i < len && (d.codeUnitAt(i) == 43 || d.codeUnitAt(i) == 45)) {
      i += 1;
    }
    var seenDot = false;
    while (i < len) {
      final c = d.codeUnitAt(i);
      if (isDigit(c)) {
        i += 1;
      } else if (c == 46 && !seenDot) {
        seenDot = true;
        i += 1;
      } else {
        break;
      }
    }
    if (i < len && (d.codeUnitAt(i) == 101 || d.codeUnitAt(i) == 69)) {
      i += 1;
      if (i < len && (d.codeUnitAt(i) == 43 || d.codeUnitAt(i) == 45)) {
        i += 1;
      }
      while (i < len && isDigit(d.codeUnitAt(i))) {
        i += 1;
      }
    }
    return double.parse(d.substring(start, i));
  }

  while (true) {
    skipSeparators();
    if (i >= len) {
      break;
    }
    final code = d.codeUnitAt(i);
    final isLetter = (code >= 65 && code <= 90) || (code >= 97 && code <= 122);
    if (isLetter) {
      cmd = d[i];
      i += 1;
    }
    switch (cmd) {
      case 'M':
        cx = readNumber();
        cy = readNumber();
        sx = cx;
        sy = cy;
        path.moveTo(cx, cy);
        cmd = 'L';
      case 'm':
        cx += readNumber();
        cy += readNumber();
        sx = cx;
        sy = cy;
        path.moveTo(cx, cy);
        cmd = 'l';
      case 'L':
        cx = readNumber();
        cy = readNumber();
        path.lineTo(cx, cy);
      case 'l':
        cx += readNumber();
        cy += readNumber();
        path.lineTo(cx, cy);
      case 'H':
        cx = readNumber();
        path.lineTo(cx, cy);
      case 'h':
        cx += readNumber();
        path.lineTo(cx, cy);
      case 'V':
        cy = readNumber();
        path.lineTo(cx, cy);
      case 'v':
        cy += readNumber();
        path.lineTo(cx, cy);
      case 'C':
        final x1 = readNumber();
        final y1 = readNumber();
        final x2 = readNumber();
        final y2 = readNumber();
        cx = readNumber();
        cy = readNumber();
        path.cubicTo(x1, y1, x2, y2, cx, cy);
      case 'c':
        final x1 = cx + readNumber();
        final y1 = cy + readNumber();
        final x2 = cx + readNumber();
        final y2 = cy + readNumber();
        cx += readNumber();
        cy += readNumber();
        path.cubicTo(x1, y1, x2, y2, cx, cy);
      case 'Z':
      case 'z':
        path.close();
        cx = sx;
        cy = sy;
        if (!hasNumber()) {
          cmd = '';
        }
      default:
        // Ignore unexpected characters so malformed data never loops forever.
        if (!isLetter) {
          i += 1;
        }
    }
  }
  return path;
}
