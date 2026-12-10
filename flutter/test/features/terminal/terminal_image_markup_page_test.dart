import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/image_markup_model.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_image_markup_page.dart';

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

  setUpAll(() async {
    testPng = await _createTestPngBytes();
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
  });
}
