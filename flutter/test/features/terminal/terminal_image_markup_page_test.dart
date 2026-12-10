import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/image_markup_model.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_image_markup_page.dart';

/// Generates an asymmetric 4-quadrant PNG (default 80x40) so every rotation
/// (90/180/270) and crop produces distinct dimensions and quadrant colors:
/// - top-left:     red    (#FF0000)
/// - top-right:    green  (#00FF00)
/// - bottom-left:  blue   (#0000FF)
/// - bottom-right: yellow (#FFFF00)
Future<Uint8List> _createQuadrantPngBytes({
  int width = 80,
  int height = 40,
}) async {
  final recorder = ui.PictureRecorder();
  final canvas = Canvas(recorder);
  final halfW = width / 2;
  final halfH = height / 2;
  canvas.drawRect(
    Rect.fromLTWH(0, 0, halfW, halfH),
    Paint()..color = const Color(0xFFFF0000),
  );
  canvas.drawRect(
    Rect.fromLTWH(halfW, 0, halfW, halfH),
    Paint()..color = const Color(0xFF00FF00),
  );
  canvas.drawRect(
    Rect.fromLTWH(0, halfH, halfW, halfH),
    Paint()..color = const Color(0xFF0000FF),
  );
  canvas.drawRect(
    Rect.fromLTWH(halfW, halfH, halfW, halfH),
    Paint()..color = const Color(0xFFFFFF00),
  );
  final picture = recorder.endRecording();
  final image = await picture.toImage(width, height);
  try {
    final byteData = await image.toByteData(format: ui.ImageByteFormat.png);
    return byteData!.buffer.asUint8List();
  } finally {
    image.dispose();
    picture.dispose();
  }
}

/// Generates a 64x64 test PNG: top half white, bottom half dark blue, with
/// alternating high-contrast stripes so mosaic pixelation is measurable.
Future<Uint8List> _createTestPngBytes({int width = 64, int height = 64}) async {
  final recorder = ui.PictureRecorder();
  final canvas = Canvas(recorder);
  canvas.drawRect(
    Rect.fromLTWH(0, 0, width.toDouble(), height.toDouble()),
    Paint()..color = const Color(0xFFFFFFFF),
  );
  for (var x = 0; x < width; x += 4) {
    canvas.drawRect(
      Rect.fromLTWH(x.toDouble(), height / 2, 2, height / 2),
      Paint()..color = const Color(0xFF000000),
    );
  }
  final picture = recorder.endRecording();
  final image = await picture.toImage(width, height);
  try {
    final byteData = await image.toByteData(format: ui.ImageByteFormat.png);
    return byteData!.buffer.asUint8List();
  } finally {
    image.dispose();
    picture.dispose();
  }
}

Future<ui.Image> _decodePng(Uint8List bytes) async {
  final codec = await ui.instantiateImageCodec(bytes);
  try {
    final frame = await codec.getNextFrame();
    return frame.image;
  } finally {
    codec.dispose();
  }
}

Future<Color> _pixelAt(ui.Image image, int x, int y) async {
  final data = await image.toByteData();
  final offset = (y * image.width + x) * 4;
  final r = data!.getUint8(offset);
  final g = data.getUint8(offset + 1);
  final b = data.getUint8(offset + 2);
  final a = data.getUint8(offset + 3);
  return Color.fromARGB(a, r, g, b);
}

/// Polls real-time engine async work (`instantiateImageCodec` / `toByteData`)
/// without relying on a fixed sleep duration that flakes on slower CI runners.
Future<void> _pumpUntilFound(
  WidgetTester tester,
  Finder finder, {
  Duration timeout = const Duration(seconds: 5),
}) async {
  final deadline = DateTime.now().add(timeout);
  while (DateTime.now().isBefore(deadline)) {
    await tester.pump();
    if (finder.evaluate().isNotEmpty) {
      await tester.pumpAndSettle();
      return;
    }
    await tester.runAsync(
      () => Future<void>.delayed(const Duration(milliseconds: 10)),
    );
  }
  await tester.pumpAndSettle();
  expect(finder, findsOneWidget);
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  late Uint8List testPng;
  late Uint8List quadrantPng;

  setUpAll(() async {
    testPng = await _createTestPngBytes();
    quadrantPng = await _createQuadrantPngBytes();
  });

  group('image markup geometry', () {
    test('mapViewportToImagePoint handles identity and zoomed/panned Matrix4', () {
      const viewport = Size(200, 200);
      const imageSize = Size(100, 100);

      // Identity transform: viewport center maps to image center.
      final center = mapViewportToImagePoint(
        viewportPoint: const Offset(100, 100),
        viewportSize: viewport,
        imageSize: imageSize,
      );
      expect(center, const ImageMarkupPoint(50, 50));

      // 2x zoom + (-40, -60) pan: image center (50, 50) sits at content point
      // (100, 100) in the 200x200 viewport, so it appears at viewport
      // (2*100 - 40, 2*100 - 60) = (160, 140).
      final zoomed = Matrix4.diagonal3Values(2, 2, 1)
        ..setTranslationRaw(-40, -60, 0);
      final mappedCenter = mapViewportToImagePoint(
        viewportPoint: const Offset(160, 140),
        viewportSize: viewport,
        imageSize: imageSize,
        canvasTransform: zoomed,
      );
      expect(mappedCenter, isNotNull);
      expect(mappedCenter!.x, closeTo(50, 0.001));
      expect(mappedCenter.y, closeTo(50, 0.001));

      // Content point (50, 50) = image (25, 25) appears at viewport (60, 40).
      final mappedQuarter = mapViewportToImagePoint(
        viewportPoint: const Offset(60, 40),
        viewportSize: viewport,
        imageSize: imageSize,
        canvasTransform: zoomed,
      );
      expect(mappedQuarter, isNotNull);
      expect(mappedQuarter!.x, closeTo(25, 0.001));
      expect(mappedQuarter.y, closeTo(25, 0.001));

      // Non-invertible (singular) matrix returns null cleanly.
      final singular = Matrix4.zero();
      expect(
        mapViewportToImagePoint(
          viewportPoint: const Offset(100, 100),
          viewportSize: viewport,
          imageSize: imageSize,
          canvasTransform: singular,
        ),
        isNull,
      );
    });

    test(
      'mapViewportToImagePoint handles crop, all 4 rotations, and zoom',
      () {
        // Asymmetric 80x40 image; crop to original top-left quadrant (40x20).
        const imageSize = Size(80, 40);
        const topLeftCrop = ImageMarkupCropRect(
          left: 0,
          top: 0,
          right: 0.5,
          bottom: 0.5,
        );

        // turns = 0: cropped view is 40x20 fitted in 200x100 viewport.
        // Viewport top-left (0, 0) -> original (0, 0); center (100, 50) -> (20, 10).
        final p0Center = mapViewportToImagePoint(
          viewportPoint: const Offset(100, 50),
          viewportSize: const Size(200, 100),
          imageSize: imageSize,
          cropRect: topLeftCrop,
        );
        expect(p0Center!.x, closeTo(20, 0.001));
        expect(p0Center.y, closeTo(10, 0.001));

        // turns = 1 (90° CW): original top-left (0, 0) is now at top-right of
        // the 20x40 cropped rotated view. In a 100x200 viewport, top-right
        // (100, 0) maps back to original (0, 0), and bottom-left (0, 200) maps
        // back to original (40, 20).
        final p1TopRight = mapViewportToImagePoint(
          viewportPoint: const Offset(100, 0),
          viewportSize: const Size(100, 200),
          imageSize: imageSize,
          cropRect: topLeftCrop,
          quarterTurns: 1,
        );
        expect(p1TopRight!.x, closeTo(0, 0.001));
        expect(p1TopRight.y, closeTo(0, 0.001));

        final p1BottomLeft = mapViewportToImagePoint(
          viewportPoint: const Offset(0, 200),
          viewportSize: const Size(100, 200),
          imageSize: imageSize,
          cropRect: topLeftCrop,
          quarterTurns: 1,
        );
        expect(p1BottomLeft!.x, closeTo(40, 0.001));
        expect(p1BottomLeft.y, closeTo(20, 0.001));

        // turns = 2 (180°): viewport top-left (0, 0) -> original (40, 20).
        final p2TopLeft = mapViewportToImagePoint(
          viewportPoint: Offset.zero,
          viewportSize: const Size(200, 100),
          imageSize: imageSize,
          cropRect: topLeftCrop,
          quarterTurns: 2,
        );
        expect(p2TopLeft!.x, closeTo(40, 0.001));
        expect(p2TopLeft.y, closeTo(20, 0.001));

        // turns = 3 (270° CW): viewport top-left (0, 0) -> original (40, 0).
        final p3TopLeft = mapViewportToImagePoint(
          viewportPoint: Offset.zero,
          viewportSize: const Size(100, 200),
          imageSize: imageSize,
          cropRect: topLeftCrop,
          quarterTurns: 3,
        );
        expect(p3TopLeft!.x, closeTo(40, 0.001));
        expect(p3TopLeft.y, closeTo(0, 0.001));

        // 2x zoom with turns = 1: content center (50, 100) appears at viewport
        // (2*50 - 20, 2*100 - 40) = (80, 160), mapping back to original (20, 10).
        final zoomed = Matrix4.diagonal3Values(2, 2, 1)
          ..setTranslationRaw(-20, -40, 0);
        final p1ZoomedCenter = mapViewportToImagePoint(
          viewportPoint: const Offset(80, 160),
          viewportSize: const Size(100, 200),
          imageSize: imageSize,
          canvasTransform: zoomed,
          cropRect: topLeftCrop,
          quarterTurns: 1,
        );
        expect(p1ZoomedCenter!.x, closeTo(20, 0.001));
        expect(p1ZoomedCenter.y, closeTo(10, 0.001));
      },
    );
  });

  group('renderMarkedUpImagePng', () {
    test('renders pen, arrow, rectangle, and mosaic strokes into PNG', () async {
      final base = await _decodePng(testPng);
      addTearDown(base.dispose);

      // Pen stroke in red across top-left white area.
      final penPng = await renderMarkedUpImagePng(
        image: base,
        strokes: [
          ImageMarkupStroke(
            tool: ImageMarkupTool.pen,
            colorValue: 0xFFFF0000,
            strokeWidthRatio: 0.08,
            points: const [
              ImageMarkupPoint(8, 12),
              ImageMarkupPoint(32, 12),
            ],
          ),
        ],
      );
      final penImg = await _decodePng(penPng);
      addTearDown(penImg.dispose);
      final penPixel = await _pixelAt(penImg, 20, 12);
      expect((penPixel.r * 255).round(), greaterThan(200));
      expect((penPixel.g * 255).round(), lessThan(50));

      // Arrow stroke in green.
      final arrowPng = await renderMarkedUpImagePng(
        image: base,
        strokes: [
          ImageMarkupStroke(
            tool: ImageMarkupTool.arrow,
            colorValue: 0xFF00FF00,
            strokeWidthRatio: 0.08,
            points: const [
              ImageMarkupPoint(10, 16),
              ImageMarkupPoint(50, 16),
            ],
          ),
        ],
      );
      final arrowImg = await _decodePng(arrowPng);
      addTearDown(arrowImg.dispose);
      final shaftPixel = await _pixelAt(arrowImg, 25, 16);
      expect((shaftPixel.g * 255).round(), greaterThan(200));
      expect((shaftPixel.r * 255).round(), lessThan(50));

      // Rectangle stroke in blue leaves interior untouched.
      final rectPng = await renderMarkedUpImagePng(
        image: base,
        strokes: [
          ImageMarkupStroke(
            tool: ImageMarkupTool.rectangle,
            colorValue: 0xFF0000FF,
            strokeWidthRatio: 0.08,
            points: const [
              ImageMarkupPoint(6, 6),
              ImageMarkupPoint(36, 26),
            ],
          ),
        ],
      );
      final rectImg = await _decodePng(rectPng);
      addTearDown(rectImg.dispose);
      final edgePixel = await _pixelAt(rectImg, 20, 6);
      final interiorPixel = await _pixelAt(rectImg, 20, 16);
      expect((edgePixel.b * 255).round(), greaterThan(200));
      expect((interiorPixel.r * 255).round(), greaterThan(240));
      expect((interiorPixel.g * 255).round(), greaterThan(240));
      expect((interiorPixel.b * 255).round(), greaterThan(240));

      // Mosaic stroke over striped lower half produces blended gray pixels
      // instead of pure black/white stripes.
      final mosaicPng = await renderMarkedUpImagePng(
        image: base,
        strokes: [
          ImageMarkupStroke(
            tool: ImageMarkupTool.mosaic,
            colorValue: defaultImageMarkupColor,
            strokeWidthRatio: 0.25,
            points: const [
              ImageMarkupPoint(10, 48),
              ImageMarkupPoint(54, 48),
            ],
          ),
        ],
      );
      final mosaicImg = await _decodePng(mosaicPng);
      addTearDown(mosaicImg.dispose);
      final mosaicPixel = await _pixelAt(mosaicImg, 32, 48);
      final luma = (mosaicPixel.r * 255).round();
      expect(luma, inInclusiveRange(30, 235));
    });

    test(
      'renders crop only, 90/180/270 rotations, and crop + rotate + stroke with exact dimensions and pixels',
      () async {
        // 80x40 image: TL=red, TR=green, BL=blue, BR=yellow.
        final base = await _decodePng(quadrantPng);
        addTearDown(base.dispose);

        // 1. Crop only: bottom-right quadrant (yellow), 40x20.
        const brCrop = ImageMarkupCropRect(
          left: 0.5,
          top: 0.5,
          right: 1.0,
          bottom: 1.0,
        );
        final croppedPng = await renderMarkedUpImagePng(
          image: base,
          strokes: const [],
          cropRect: brCrop,
        );
        final croppedImg = await _decodePng(croppedPng);
        addTearDown(croppedImg.dispose);
        expect(croppedImg.width, 40);
        expect(croppedImg.height, 20);
        final brPixel = await _pixelAt(croppedImg, 20, 10);
        expect((brPixel.r * 255).round(), greaterThan(230));
        expect((brPixel.g * 255).round(), greaterThan(230));
        expect((brPixel.b * 255).round(), lessThan(30));

        // 2. Rotate 90° CW: 40x80.
        // Original TL(red) -> TR, TR(green) -> BR, BR(yellow) -> BL, BL(blue) -> TL.
        final rot90Png = await renderMarkedUpImagePng(
          image: base,
          strokes: const [],
          quarterTurns: 1,
        );
        final rot90Img = await _decodePng(rot90Png);
        addTearDown(rot90Img.dispose);
        expect(rot90Img.width, 40);
        expect(rot90Img.height, 80);
        final r90TL = await _pixelAt(rot90Img, 10, 20); // blue
        final r90TR = await _pixelAt(rot90Img, 30, 20); // red
        final r90BL = await _pixelAt(rot90Img, 10, 60); // yellow
        final r90BR = await _pixelAt(rot90Img, 30, 60); // green
        expect((r90TL.b * 255).round(), greaterThan(230));
        expect((r90TR.r * 255).round(), greaterThan(230));
        expect((r90TR.g * 255).round(), lessThan(30));
        expect((r90BL.r * 255).round(), greaterThan(230));
        expect((r90BL.g * 255).round(), greaterThan(230));
        expect((r90BR.g * 255).round(), greaterThan(230));

        // 3. Rotate 180°: 80x40. Original BR(yellow) -> TL.
        final rot180Png = await renderMarkedUpImagePng(
          image: base,
          strokes: const [],
          quarterTurns: 2,
        );
        final rot180Img = await _decodePng(rot180Png);
        addTearDown(rot180Img.dispose);
        expect(rot180Img.width, 80);
        expect(rot180Img.height, 40);
        final r180TL = await _pixelAt(rot180Img, 20, 10);
        expect((r180TL.r * 255).round(), greaterThan(230));
        expect((r180TL.g * 255).round(), greaterThan(230));
        expect((r180TL.b * 255).round(), lessThan(30));

        // 4. Rotate 270° CW: 40x80. Original TR(green) -> TL.
        final rot270Png = await renderMarkedUpImagePng(
          image: base,
          strokes: const [],
          quarterTurns: 3,
        );
        final rot270Img = await _decodePng(rot270Png);
        addTearDown(rot270Img.dispose);
        expect(rot270Img.width, 40);
        expect(rot270Img.height, 80);
        final r270TL = await _pixelAt(rot270Img, 10, 20);
        expect((r270TL.g * 255).round(), greaterThan(230));
        expect((r270TL.r * 255).round(), lessThan(30));

        // 5. Crop (original top-left red quadrant: 40x20) + Rotate 90° CW ->
        // output 20x40, plus a white dot at original (20, 10) which maps to
        // center (10, 20) of the rotated crop.
        const tlCrop = ImageMarkupCropRect(
          left: 0.0,
          top: 0.0,
          right: 0.5,
          bottom: 0.5,
        );
        final comboPng = await renderMarkedUpImagePng(
          image: base,
          strokes: [
            ImageMarkupStroke(
              tool: ImageMarkupTool.pen,
              colorValue: 0xFFFFFFFF,
              strokeWidthRatio: 0.12,
              points: const [ImageMarkupPoint(20, 10)],
            ),
          ],
          cropRect: tlCrop,
          quarterTurns: 1,
        );
        final comboImg = await _decodePng(comboPng);
        addTearDown(comboImg.dispose);
        expect(comboImg.width, 20);
        expect(comboImg.height, 40);
        // Corner of cropped rotated image is still red.
        final cornerPx = await _pixelAt(comboImg, 2, 2);
        expect((cornerPx.r * 255).round(), greaterThan(230));
        expect((cornerPx.g * 255).round(), lessThan(30));
        // Center of cropped rotated image has the white stroke.
        final strokePx = await _pixelAt(comboImg, 10, 20);
        expect((strokePx.r * 255).round(), greaterThan(230));
        expect((strokePx.g * 255).round(), greaterThan(230));
        expect((strokePx.b * 255).round(), greaterThan(230));
      },
    );
  });

  group('TerminalImageMarkupPage', () {
    testWidgets('draws, undoes, resets, switches tools, and confirms PNG', (
      tester,
    ) async {
      TerminalImageMarkupResult? result;

      await tester.pumpWidget(
        MaterialApp(
          home: Builder(
            builder: (context) => Scaffold(
              body: Center(
                child: ElevatedButton(
                  key: const ValueKey('open-markup'),
                  onPressed: () async {
                    result = await showTerminalImageMarkupPage(
                      context: context,
                      imageBytes: testPng,
                      palette: AppPalette.tunn,
                      confirmLabel: 'Upload',
                    );
                  },
                  child: const Text('Open'),
                ),
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.byKey(const ValueKey('open-markup')));
      final canvasFinder = find.byKey(const ValueKey('markup-canvas'));
      await _pumpUntilFound(tester, canvasFinder);

      // Initially Undo, Redo, and Reset are disabled.
      expect(
        tester
            .widget<IconButton>(find.byKey(const ValueKey('markup-undo')))
            .onPressed,
        isNull,
      );
      expect(
        tester
            .widget<IconButton>(find.byKey(const ValueKey('markup-redo')))
            .onPressed,
        isNull,
      );
      expect(
        tester
            .widget<IconButton>(find.byKey(const ValueKey('markup-reset')))
            .onPressed,
        isNull,
      );

      // Draw a pen stroke.
      final center = tester.getCenter(canvasFinder);
      await tester.dragFrom(center - const Offset(30, 20), const Offset(60, 0));
      await tester.pump();

      expect(
        tester
            .widget<IconButton>(find.byKey(const ValueKey('markup-undo')))
            .onPressed,
        isNotNull,
      );

      // Switch to arrow tool and draw another stroke.
      await tester.tap(find.byKey(const ValueKey('markup-tool-arrow')));
      await tester.pump();
      await tester.dragFrom(center, const Offset(40, 30));
      await tester.pump();

      // Undo removes the second stroke and enables Redo; Redo restores it.
      await tester.tap(find.byKey(const ValueKey('markup-undo')));
      await tester.pump();
      expect(
        tester
            .widget<IconButton>(find.byKey(const ValueKey('markup-undo')))
            .onPressed,
        isNotNull,
      );
      expect(
        tester
            .widget<IconButton>(find.byKey(const ValueKey('markup-redo')))
            .onPressed,
        isNotNull,
      );

      await tester.tap(find.byKey(const ValueKey('markup-redo')));
      await tester.pump();
      expect(
        tester
            .widget<IconButton>(find.byKey(const ValueKey('markup-redo')))
            .onPressed,
        isNull,
      );

      // Undo again then Reset clears both strokes and redo stack.
      await tester.tap(find.byKey(const ValueKey('markup-undo')));
      await tester.pump();
      await tester.tap(find.byKey(const ValueKey('markup-reset')));
      await tester.pump();
      expect(
        tester
            .widget<IconButton>(find.byKey(const ValueKey('markup-undo')))
            .onPressed,
        isNull,
      );
      expect(
        tester
            .widget<IconButton>(find.byKey(const ValueKey('markup-redo')))
            .onPressed,
        isNull,
      );

      // Switch to mosaic, pick large brush size, draw a stroke, then confirm.
      await tester.tap(find.byKey(const ValueKey('markup-tool-mosaic')));
      await tester.pump();
      expect(find.byKey(const ValueKey('markup-mosaic-size-0')), findsOneWidget);
      expect(find.byKey(const ValueKey('markup-mosaic-size-1')), findsOneWidget);
      expect(find.byKey(const ValueKey('markup-mosaic-size-2')), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('markup-mosaic-size-2')));
      await tester.pump();
      await tester.dragFrom(center - const Offset(20, 0), const Offset(40, 0));
      await tester.pump();

      await tester.tap(find.byKey(const ValueKey('markup-confirm')));
      await _pumpUntilFound(tester, find.byKey(const ValueKey('open-markup')));

      expect(result, isNotNull);
      expect(result!.pickOtherRequested, isFalse);
      expect(result!.pngBytes, isNotNull);
      expect(result!.pngBytes!.length, greaterThan(8));
      // PNG magic header: 89 50 4E 47
      expect(result!.pngBytes!.sublist(0, 4), [0x89, 0x50, 0x4E, 0x47]);
    });

    testWidgets('cancel pops null and Pick photo pops pickOtherRequested', (
      tester,
    ) async {
      TerminalImageMarkupResult? result;
      var closed = false;

      await tester.pumpWidget(
        MaterialApp(
          home: Builder(
            builder: (context) => Scaffold(
              body: Center(
                child: ElevatedButton(
                  key: const ValueKey('open-markup'),
                  onPressed: () async {
                    closed = false;
                    result = await showTerminalImageMarkupPage(
                      context: context,
                      imageBytes: testPng,
                      palette: AppPalette.tunn,
                      showPickOther: true,
                    );
                    closed = true;
                  },
                  child: const Text('Open'),
                ),
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.byKey(const ValueKey('open-markup')));
      await _pumpUntilFound(tester, find.byKey(const ValueKey('markup-canvas')));

      await tester.tap(find.byKey(const ValueKey('markup-cancel')));
      await tester.pumpAndSettle();
      expect(closed, isTrue);
      expect(result, isNull);

      await tester.tap(find.byKey(const ValueKey('open-markup')));
      await _pumpUntilFound(tester, find.byKey(const ValueKey('markup-canvas')));

      await tester.tap(find.byKey(const ValueKey('markup-pick-other')));
      await tester.pumpAndSettle();
      expect(closed, isTrue);
      expect(result, isNotNull);
      expect(result!.pickOtherRequested, isTrue);
      expect(result!.pngBytes, isNull);
    });

    testWidgets(
      'corrupted image bytes show error state and keep confirm disabled',
      (tester) async {
        await tester.pumpWidget(
          MaterialApp(
            home: TerminalImageMarkupPage(
              imageBytes: Uint8List.fromList(<int>[0, 1, 2, 3]),
              palette: AppPalette.tunn,
            ),
          ),
        );
        await _pumpUntilFound(
          tester,
          find.text('Could not load image for markup.'),
        );

        expect(find.text('Could not load image for markup.'), findsOneWidget);
        expect(
          tester
              .widget<FilledButton>(
                find.byKey(const ValueKey('markup-confirm')),
              )
              .onPressed,
          isNull,
        );
      },
    );

    testWidgets(
      'staggered 1-to-2 and 2-to-1 pinch transitions do not commit stray strokes',
      (tester) async {
        await tester.pumpWidget(
          MaterialApp(
            home: TerminalImageMarkupPage(
              imageBytes: testPng,
              palette: AppPalette.tunn,
            ),
          ),
        );
        final canvasFinder = find.byKey(const ValueKey('markup-canvas'));
        await _pumpUntilFound(tester, canvasFinder);

        final center = tester.getCenter(canvasFinder);

        // 1 -> 2 staggered pinch start: finger 1 moves past touch slop before
        // finger 2 lands, then both fingers pinch apart.
        final f1 = await tester.startGesture(center - const Offset(30, 0));
        await f1.moveBy(const Offset(12, 0));
        await tester.pump();

        final f2 = await tester.startGesture(center + const Offset(30, 0));
        await f1.moveBy(const Offset(-20, 0));
        await f2.moveBy(const Offset(20, 0));
        await tester.pump();

        // 2 -> 1 staggered pinch release: finger 2 lifts while finger 1 moves
        // slightly before lifting.
        await f2.up();
        await tester.pump();
        await f1.moveBy(const Offset(15, 10));
        await tester.pump();
        await f1.up();
        await tester.pump();

        // Zero accidental strokes committed (Undo remains disabled).
        expect(
          tester
              .widget<IconButton>(find.byKey(const ValueKey('markup-undo')))
              .onPressed,
          isNull,
        );

        // Once all pointers have lifted, normal 1-finger drawing works again.
        await tester.dragFrom(center - const Offset(20, 0), const Offset(40, 0));
        await tester.pumpAndSettle();
        expect(
          tester
              .widget<IconButton>(find.byKey(const ValueKey('markup-undo')))
              .onPressed,
          isNotNull,
        );
      },
    );

    testWidgets(
      'crop & rotate mode supports drag, rotate, cancel, reset without losing strokes, done, separated undo, global reset, and exports cropped PNG',
      (tester) async {
        TerminalImageMarkupResult? result;

        await tester.pumpWidget(
          MaterialApp(
            home: Builder(
              builder: (context) => Scaffold(
                body: Center(
                  child: ElevatedButton(
                    key: const ValueKey('open-markup'),
                    onPressed: () async {
                      result = await showTerminalImageMarkupPage(
                        context: context,
                        imageBytes: quadrantPng, // 80x40
                        palette: AppPalette.tunn,
                        confirmLabel: 'Upload',
                      );
                    },
                    child: const Text('Open'),
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.byKey(const ValueKey('open-markup')));
        final canvasFinder = find.byKey(const ValueKey('markup-canvas'));
        await _pumpUntilFound(tester, canvasFinder);

        // Draw one stroke first so we can verify crop Reset & Undo separation.
        final center = tester.getCenter(canvasFinder);
        await tester.dragFrom(center - const Offset(20, 0), const Offset(40, 0));
        await tester.pump();
        expect(
          tester
              .widget<IconButton>(find.byKey(const ValueKey('markup-undo')))
              .onPressed,
          isNotNull,
        );

        // Enter crop mode.
        await tester.tap(find.byKey(const ValueKey('markup-tool-crop')));
        await tester.pumpAndSettle();
        expect(find.byKey(const ValueKey('markup-crop-overlay')), findsOneWidget);
        expect(
          tester
              .widget<Text>(find.byKey(const ValueKey('markup-crop-dimensions')))
              .data,
          '80 × 40',
        );
        // Crop Reset is initially disabled.
        expect(
          tester
              .widget<TextButton>(find.byKey(const ValueKey('markup-crop-reset')))
              .onPressed,
          isNull,
        );

        // Rotate 90° CW -> dimensions swap to 40 × 80 and Reset becomes enabled.
        await tester.tap(find.byKey(const ValueKey('markup-crop-rotate')));
        await tester.pump();
        expect(
          tester
              .widget<Text>(find.byKey(const ValueKey('markup-crop-dimensions')))
              .data,
          '40 × 80',
        );
        expect(
          tester
              .widget<TextButton>(find.byKey(const ValueKey('markup-crop-reset')))
              .onPressed,
          isNotNull,
        );

        // Cancel discards draft and returns to normal mode.
        await tester.tap(find.byKey(const ValueKey('markup-crop-cancel')));
        await tester.pumpAndSettle();
        expect(find.byKey(const ValueKey('markup-canvas')), findsOneWidget);

        // Re-enter crop mode: dimensions are still 80 × 40.
        await tester.tap(find.byKey(const ValueKey('markup-tool-crop')));
        await tester.pumpAndSettle();
        expect(
          tester
              .widget<Text>(find.byKey(const ValueKey('markup-crop-dimensions')))
              .data,
          '80 × 40',
        );

        // Drag top-left corner inward to shrink crop box.
        final overlayRect = tester.getRect(
          find.byKey(const ValueKey('markup-crop-overlay')),
        );
        const cropPadding = EdgeInsets.fromLTRB(24, 56, 24, 128);
        final paddedInOverlay = cropPadding.deflateRect(
          Offset.zero & overlayRect.size,
        );
        final imageRectInOverlay = fittedImageRect(
          paddedInOverlay.size,
          const Size(80, 40),
        ).shift(paddedInOverlay.topLeft);
        final topLeftHandle = overlayRect.topLeft + imageRectInOverlay.topLeft;
        await tester.dragFrom(
          topLeftHandle,
          Offset(imageRectInOverlay.width * 0.25, imageRectInOverlay.height * 0.25),
        );
        await tester.pump();
        final shrunkText = tester
            .widget<Text>(find.byKey(const ValueKey('markup-crop-dimensions')))
            .data!;
        expect(shrunkText, isNot('80 × 40'));

        // Crop Reset resets crop & rotation back to 80 × 40 without losing stroke.
        await tester.tap(find.byKey(const ValueKey('markup-crop-rotate')));
        await tester.pump();
        await tester.tap(find.byKey(const ValueKey('markup-crop-reset')));
        await tester.pump();
        expect(
          tester
              .widget<Text>(find.byKey(const ValueKey('markup-crop-dimensions')))
              .data,
          '80 × 40',
        );
        expect(
          tester
              .widget<TextButton>(find.byKey(const ValueKey('markup-crop-reset')))
              .onPressed,
          isNull,
        );

        // Drag right edge inward and rotate 90° CW, then commit with Done.
        final rightEdgeHandle =
            overlayRect.topLeft + imageRectInOverlay.centerRight;
        await tester.dragFrom(
          rightEdgeHandle,
          Offset(-imageRectInOverlay.width * 0.5, 0),
        );
        await tester.pump();
        await tester.tap(find.byKey(const ValueKey('markup-crop-rotate')));
        await tester.pump();
        final committedDims = tester
            .widget<Text>(find.byKey(const ValueKey('markup-crop-dimensions')))
            .data!;
        await tester.tap(find.byKey(const ValueKey('markup-crop-done')));
        await tester.pumpAndSettle();

        // Back in normal mode: stroke is still there; Undo removes only stroke,
        // NOT crop/rotation (global Reset stays enabled!).
        expect(
          tester
              .widget<IconButton>(find.byKey(const ValueKey('markup-undo')))
              .onPressed,
          isNotNull,
        );
        await tester.tap(find.byKey(const ValueKey('markup-undo')));
        await tester.pump();
        expect(
          tester
              .widget<IconButton>(find.byKey(const ValueKey('markup-undo')))
              .onPressed,
          isNull,
        );
        // Global Reset is still enabled because crop/rotation is still active!
        expect(
          tester
              .widget<IconButton>(find.byKey(const ValueKey('markup-reset')))
              .onPressed,
          isNotNull,
        );

        // Confirm and verify exported PNG matches the committed cropped+rotated dimensions.
        await tester.tap(find.byKey(const ValueKey('markup-confirm')));
        await _pumpUntilFound(tester, find.byKey(const ValueKey('open-markup')));
        expect(result, isNotNull);
        expect(result!.pngBytes, isNotNull);
        final exported = (await tester.runAsync(
          () => _decodePng(result!.pngBytes!),
        ))!;
        addTearDown(exported.dispose);
        expect('${exported.width} × ${exported.height}', committedDims);
        expect(exported.width, 40);
        expect(exported.height, lessThan(80));

        // Re-open, rotate + draw, then tap global Reset -> clears both stroke & rotation.
        await tester.tap(find.byKey(const ValueKey('open-markup')));
        await _pumpUntilFound(tester, canvasFinder);
        await tester.dragFrom(center - const Offset(10, 0), const Offset(20, 0));
        await tester.pump();
        await tester.tap(find.byKey(const ValueKey('markup-tool-crop')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('markup-crop-rotate')));
        await tester.pump();
        await tester.tap(find.byKey(const ValueKey('markup-crop-done')));
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(const ValueKey('markup-reset')));
        await tester.pump();
        expect(
          tester
              .widget<IconButton>(find.byKey(const ValueKey('markup-undo')))
              .onPressed,
          isNull,
        );
        expect(
          tester
              .widget<IconButton>(find.byKey(const ValueKey('markup-reset')))
              .onPressed,
          isNull,
        );
      },
    );

    testWidgets(
      'renders cleanly without overflow on narrow 360x800 mobile viewport in markup and crop modes',
      (tester) async {
        tester.view.physicalSize = const Size(360, 800);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalImageMarkupPage(
              imageBytes: quadrantPng,
              palette: AppPalette.tunn,
              confirmLabel: 'Upload',
            ),
          ),
        );
        await _pumpUntilFound(tester, find.byKey(const ValueKey('markup-canvas')));
        expect(tester.takeException(), isNull);
        expect(find.byKey(const ValueKey('markup-tool-crop')), findsOneWidget);
        expect(find.byKey(const ValueKey('markup-confirm')), findsOneWidget);

        // Enter crop mode and verify no overflow there either.
        await tester.tap(find.byKey(const ValueKey('markup-tool-crop')));
        await tester.pumpAndSettle();
        expect(tester.takeException(), isNull);
        expect(find.byKey(const ValueKey('markup-crop-rotate')), findsOneWidget);
        expect(find.byKey(const ValueKey('markup-crop-done')), findsOneWidget);
      },
    );

    testWidgets(
      'bottom dock aligns both borderless rows to 16px margins with even tool spacing',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalImageMarkupPage(
              imageBytes: quadrantPng,
              palette: AppPalette.tunn,
              confirmLabel: 'Upload',
            ),
          ),
        );
        await _pumpUntilFound(
          tester,
          find.byKey(const ValueKey('markup-canvas')),
        );
        expect(tester.takeException(), isNull);

        void assertDockAlignment() {
          final contextRect = tester.getRect(
            find.byKey(const ValueKey('markup-context-pill')),
          );
          final toolsRect = tester.getRect(
            find.byKey(const ValueKey('markup-tools-pill')),
          );
          final confirmRect = tester.getRect(
            find.byKey(const ValueKey('markup-confirm')),
          );

          // Shared 16px left & right margins and strict edge alignment.
          expect(contextRect.left, closeTo(16.0, 0.5));
          expect(toolsRect.left, closeTo(contextRect.left, 0.5));
          expect(contextRect.right, closeTo(390.0 - 16.0, 0.5));
          expect(confirmRect.right, closeTo(contextRect.right, 0.5));

          // Unified 44px row height and 38px compact Upload CTA centered in Row 2.
          expect(contextRect.height, closeTo(44.0, 0.5));
          expect(toolsRect.height, closeTo(44.0, 0.5));
          expect(confirmRect.height, closeTo(38.0, 0.5));
          expect(confirmRect.center.dy, closeTo(toolsRect.center.dy, 0.5));

          // 12px vertical row spacing and 14px horizontal gap before Upload.
          expect(toolsRect.top - contextRect.bottom, closeTo(12.0, 0.5));
          expect(confirmRect.left - toolsRect.right, closeTo(14.0, 0.5));

          // All 5 tool buttons are evenly distributed across the tool strip.
          const toolKeys = [
            ValueKey('markup-tool-pen'),
            ValueKey('markup-tool-arrow'),
            ValueKey('markup-tool-rectangle'),
            ValueKey('markup-tool-mosaic'),
            ValueKey('markup-tool-crop'),
          ];
          final centers = [
            for (final key in toolKeys)
              tester.getRect(find.byKey(key)).center.dx,
          ];
          final firstStep = centers[1] - centers[0];
          for (var i = 1; i < centers.length - 1; i++) {
            expect(centers[i + 1] - centers[i], closeTo(firstStep, 1.0));
          }
        }

        // Verify in default pen (color swatch) mode, plus leading-icon alignment.
        assertDockAlignment();
        final firstColorCenter = tester
            .getCenter(
              find.byKey(
                ValueKey(
                  'markup-color-${imageMarkupPaletteColors.first.toRadixString(16)}',
                ),
              ),
            )
            .dx;
        final penCenter = tester
            .getCenter(find.byKey(const ValueKey('markup-tool-pen')))
            .dx;
        expect(penCenter, closeTo(firstColorCenter, 0.5));

        // Verify alignment holds in mosaic (3 brush size dots) mode.
        await tester.tap(find.byKey(const ValueKey('markup-tool-mosaic')));
        await tester.pumpAndSettle();
        assertDockAlignment();
        final firstMosaicCenter = tester
            .getCenter(find.byKey(const ValueKey('markup-mosaic-size-0')))
            .dx;
        expect(penCenter, closeTo(firstMosaicCenter, 0.5));
      },
    );

    testWidgets(
      'renders bottom dock without overflow on 320px narrow viewport',
      (tester) async {
        tester.view.physicalSize = const Size(320, 640);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(() {
          tester.view.resetPhysicalSize();
          tester.view.resetDevicePixelRatio();
        });

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalImageMarkupPage(
              imageBytes: quadrantPng,
              palette: AppPalette.tunn,
              confirmLabel: 'Upload',
            ),
          ),
        );
        await _pumpUntilFound(
          tester,
          find.byKey(const ValueKey('markup-canvas')),
        );
        expect(tester.takeException(), isNull);
      },
    );
  });
}
