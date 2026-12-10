import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/domain/image_markup_model.dart';

void main() {
  group('ImageMarkupPoint', () {
    test('supports value equality and hashCode', () {
      const a = ImageMarkupPoint(12.5, 40.0);
      const b = ImageMarkupPoint(12.5, 40.0);
      const c = ImageMarkupPoint(12.5, 41.0);

      expect(a, equals(b));
      expect(a.hashCode, equals(b.hashCode));
      expect(a, isNot(equals(c)));
      expect(a.toString(), 'ImageMarkupPoint(12.5, 40.0)');
    });
  });

  group('ImageMarkupStroke', () {
    test('copyWithPoint appends point without mutating original', () {
      final s1 = ImageMarkupStroke(
        tool: ImageMarkupTool.pen,
        colorValue: defaultImageMarkupColor,
        strokeWidthRatio: defaultImageMarkupStrokeWidthRatio,
        points: const [ImageMarkupPoint(1, 2)],
      );
      final s2 = s1.copyWithPoint(const ImageMarkupPoint(3, 4));

      expect(s1.points, const [ImageMarkupPoint(1, 2)]);
      expect(s2.points, const [
        ImageMarkupPoint(1, 2),
        ImageMarkupPoint(3, 4),
      ]);
    });

    test('withEndPoint keeps only start and latest end point', () {
      final s1 = ImageMarkupStroke(
        tool: ImageMarkupTool.arrow,
        colorValue: defaultImageMarkupColor,
        strokeWidthRatio: defaultImageMarkupStrokeWidthRatio,
        points: const [ImageMarkupPoint(10, 20)],
      );
      final s2 = s1.withEndPoint(const ImageMarkupPoint(30, 40));
      final s3 = s2.withEndPoint(const ImageMarkupPoint(50, 60));

      expect(s3.points, const [
        ImageMarkupPoint(10, 20),
        ImageMarkupPoint(50, 60),
      ]);
    });

    test('appendPoint decimates points closer than minDistance', () {
      final s1 = ImageMarkupStroke(
        tool: ImageMarkupTool.pen,
        colorValue: defaultImageMarkupColor,
        strokeWidthRatio: defaultImageMarkupStrokeWidthRatio,
        points: const [ImageMarkupPoint(10, 10)],
      );

      // Distance ~1.0 < 1.5: returns same instance without adding.
      final tooClose = s1.appendPoint(const ImageMarkupPoint(10.6, 10.8));
      expect(identical(tooClose, s1), isTrue);
      expect(tooClose.points, hasLength(1));

      // Distance = 2.0 >= 1.5: appends point.
      final farEnough = s1.appendPoint(const ImageMarkupPoint(12, 10));
      expect(farEnough.points, const [
        ImageMarkupPoint(10, 10),
        ImageMarkupPoint(12, 10),
      ]);

      // Empty stroke always accepts first point.
      final empty = ImageMarkupStroke(
        tool: ImageMarkupTool.pen,
        colorValue: defaultImageMarkupColor,
        strokeWidthRatio: defaultImageMarkupStrokeWidthRatio,
        points: const [],
      );
      final started = empty.appendPoint(const ImageMarkupPoint(5, 5));
      expect(started.points, const [ImageMarkupPoint(5, 5)]);
    });
  });

  group('ImageMarkupDocument', () {
    test('starts with pen tool, red color, and no strokes', () {
      final doc = ImageMarkupDocument();

      expect(doc.activeTool, ImageMarkupTool.pen);
      expect(doc.activeColorValue, 0xFFFF3B30);
      expect(doc.activeToolUsesColor, isTrue);
      expect(doc.strokes, isEmpty);
      expect(doc.canUndo, isFalse);
      expect(doc.canRedo, isFalse);
      expect(doc.canReset, isFalse);
      expect(doc.isModified, isFalse);
      expect(imageMarkupPaletteColors, hasLength(6));
    });

    test('tracks tool and color selection and mosaic width ratio', () {
      final doc = ImageMarkupDocument();

      doc.selectColor(0xFF0A84FF);
      expect(doc.activeColorValue, 0xFF0A84FF);

      doc.selectTool(ImageMarkupTool.mosaic);
      expect(doc.activeTool, ImageMarkupTool.mosaic);
      expect(doc.activeToolUsesColor, isFalse);
      expect(
        doc.strokeWidthRatioFor(ImageMarkupTool.mosaic),
        greaterThan(doc.strokeWidthRatioFor(ImageMarkupTool.pen)),
      );

      final mosaicStroke = doc.beginStroke(const ImageMarkupPoint(5, 5));
      expect(mosaicStroke.tool, ImageMarkupTool.mosaic);
      expect(mosaicStroke.strokeWidthRatio, defaultImageMarkupMosaicWidthRatio);

      doc.selectMosaicWidthRatio(imageMarkupMosaicWidthRatios.last);
      expect(doc.mosaicWidthRatio, imageMarkupMosaicWidthRatios.last);
      expect(
        doc.beginStroke(const ImageMarkupPoint(5, 5)).strokeWidthRatio,
        imageMarkupMosaicWidthRatios.last,
      );
    });

    test('supports addStroke, undo (LIFO), redo, and reset', () {
      final doc = ImageMarkupDocument();

      // Empty strokes are ignored.
      doc.addStroke(
        ImageMarkupStroke(
          tool: ImageMarkupTool.pen,
          colorValue: defaultImageMarkupColor,
          strokeWidthRatio: defaultImageMarkupStrokeWidthRatio,
          points: const [],
        ),
      );
      expect(doc.strokes, isEmpty);
      expect(doc.undo(), isNull);
      expect(doc.redo(), isNull);

      final first = doc.beginStroke(const ImageMarkupPoint(0, 0));
      doc.selectTool(ImageMarkupTool.rectangle);
      final second = doc
          .beginStroke(const ImageMarkupPoint(10, 10))
          .withEndPoint(const ImageMarkupPoint(40, 50));

      doc.addStroke(first);
      doc.addStroke(second);

      expect(doc.strokes, hasLength(2));
      expect(doc.canUndo, isTrue);
      expect(doc.canRedo, isFalse);
      expect(doc.canReset, isTrue);

      final popped = doc.undo();
      expect(popped?.tool, ImageMarkupTool.rectangle);
      expect(doc.strokes, hasLength(1));
      expect(doc.canRedo, isTrue);

      // Redo restores the undone stroke.
      final redone = doc.redo();
      expect(redone?.tool, ImageMarkupTool.rectangle);
      expect(doc.strokes, hasLength(2));
      expect(doc.canRedo, isFalse);

      // Adding a new stroke after undo clears the redo stack.
      doc.undo();
      expect(doc.canRedo, isTrue);
      final third = doc.beginStroke(const ImageMarkupPoint(20, 20));
      doc.addStroke(third);
      expect(doc.canRedo, isFalse);
      expect(doc.redo(), isNull);

      // Reset clears both strokes and redo stack.
      doc.undo();
      expect(doc.canRedo, isTrue);
      doc.reset();
      expect(doc.strokes, isEmpty);
      expect(doc.canUndo, isFalse);
      expect(doc.canRedo, isFalse);
      expect(doc.canReset, isFalse);
    });

    test(
      'keeps crop/rotation separate from stroke undo/redo and clears all on global reset',
      () {
        final doc = ImageMarkupDocument();
        expect(doc.cropRect, ImageMarkupCropRect.full);
        expect(doc.quarterTurns, 0);
        expect(doc.hasCrop, isFalse);
        expect(doc.hasCropOrRotation, isFalse);

        // Apply crop + rotation without strokes.
        const customCrop = ImageMarkupCropRect(
          left: 0.1,
          top: 0.2,
          right: 0.8,
          bottom: 0.9,
        );
        doc.setCropAndRotation(cropRect: customCrop, quarterTurns: 5);
        expect(doc.cropRect, customCrop);
        expect(doc.quarterTurns, 1);
        expect(doc.hasCrop, isTrue);
        expect(doc.hasCropOrRotation, isTrue);
        expect(doc.canReset, isTrue);
        expect(doc.isModified, isTrue);
        expect(doc.canUndo, isFalse);

        // Add a stroke, then undo/redo — crop & rotation stay untouched.
        final stroke = doc.beginStroke(const ImageMarkupPoint(10, 10));
        doc.addStroke(stroke);
        expect(doc.canUndo, isTrue);

        expect(doc.undo(), isNotNull);
        expect(doc.strokes, isEmpty);
        expect(doc.cropRect, customCrop);
        expect(doc.quarterTurns, 1);
        expect(doc.canReset, isTrue);

        expect(doc.redo(), isNotNull);
        expect(doc.strokes, hasLength(1));
        expect(doc.cropRect, customCrop);
        expect(doc.quarterTurns, 1);

        // resetCropAndRotation preserves strokes.
        doc.resetCropAndRotation();
        expect(doc.cropRect, ImageMarkupCropRect.full);
        expect(doc.quarterTurns, 0);
        expect(doc.hasCropOrRotation, isFalse);
        expect(doc.strokes, hasLength(1));
        expect(doc.canReset, isTrue);

        // Global reset clears strokes, redo stack, crop, and rotation.
        doc.setCropAndRotation(cropRect: customCrop, quarterTurns: 3);
        doc.undo();
        expect(doc.canRedo, isTrue);
        doc.reset();
        expect(doc.strokes, isEmpty);
        expect(doc.canUndo, isFalse);
        expect(doc.canRedo, isFalse);
        expect(doc.cropRect, ImageMarkupCropRect.full);
        expect(doc.quarterTurns, 0);
        expect(doc.hasCropOrRotation, isFalse);
        expect(doc.canReset, isFalse);
        expect(doc.isModified, isFalse);
      },
    );
  });

  group('ImageMarkupCropRect', () {
    test('supports full check, dimensions, value equality, and toString', () {
      expect(ImageMarkupCropRect.full.isFull, isTrue);
      expect(ImageMarkupCropRect.full.width, 1.0);
      expect(ImageMarkupCropRect.full.height, 1.0);

      const nearFull = ImageMarkupCropRect(
        left: 0.00005,
        top: 0.0,
        right: 0.99996,
        bottom: 1.0,
      );
      expect(nearFull.isFull, isTrue);

      const a = ImageMarkupCropRect(left: 0.1, top: 0.2, right: 0.7, bottom: 0.9);
      const b = ImageMarkupCropRect(left: 0.1, top: 0.2, right: 0.7, bottom: 0.9);
      const c = ImageMarkupCropRect(left: 0.2, top: 0.2, right: 0.7, bottom: 0.9);
      expect(a.isFull, isFalse);
      expect(a.width, closeTo(0.6, 1e-9));
      expect(a.height, closeTo(0.7, 1e-9));
      expect(a, equals(b));
      expect(a.hashCode, equals(b.hashCode));
      expect(a, isNot(equals(c)));
      expect(a.toString(), 'ImageMarkupCropRect(0.1, 0.2, 0.7, 0.9)');
    });

    test('rotates and unrotates cleanly across all 4 quarter turns', () {
      const rect = ImageMarkupCropRect(
        left: 0.1,
        top: 0.2,
        right: 0.6,
        bottom: 0.5,
      );

      final r0 = rect.rotatedClockwise(0);
      expect(r0, equals(rect));

      // 90° CW: (1 - B, L, 1 - T, R) = (0.5, 0.1, 0.8, 0.6)
      final r1 = rect.rotatedClockwise(1);
      expect(r1.left, closeTo(0.5, 1e-9));
      expect(r1.top, closeTo(0.1, 1e-9));
      expect(r1.right, closeTo(0.8, 1e-9));
      expect(r1.bottom, closeTo(0.6, 1e-9));

      // 180°: (1 - R, 1 - B, 1 - L, 1 - T) = (0.4, 0.5, 0.9, 0.8)
      final r2 = rect.rotatedClockwise(2);
      expect(r2.left, closeTo(0.4, 1e-9));
      expect(r2.top, closeTo(0.5, 1e-9));
      expect(r2.right, closeTo(0.9, 1e-9));
      expect(r2.bottom, closeTo(0.8, 1e-9));

      // 270° CW: (T, 1 - R, B, 1 - L) = (0.2, 0.4, 0.5, 0.9)
      final r3 = rect.rotatedClockwise(3);
      expect(r3.left, closeTo(0.2, 1e-9));
      expect(r3.top, closeTo(0.4, 1e-9));
      expect(r3.right, closeTo(0.5, 1e-9));
      expect(r3.bottom, closeTo(0.9, 1e-9));

      // Round-trip for all turns including negative and > 3.
      for (final turns in [-3, -1, 0, 1, 2, 3, 4, 7]) {
        final back = rect.rotatedClockwise(turns).unrotatedClockwise(turns);
        expect(back.left, closeTo(rect.left, 1e-9));
        expect(back.top, closeTo(rect.top, 1e-9));
        expect(back.right, closeTo(rect.right, 1e-9));
        expect(back.bottom, closeTo(rect.bottom, 1e-9));
      }
    });

    test('translated and resized clamp within [0, 1] and enforce min size', () {
      const rect = ImageMarkupCropRect(
        left: 0.2,
        top: 0.2,
        right: 0.6,
        bottom: 0.7,
      );

      final movedRight = rect.translated(0.8, -0.5);
      expect(movedRight.left, closeTo(0.6, 1e-9));
      expect(movedRight.right, closeTo(1.0, 1e-9));
      expect(movedRight.top, closeTo(0.0, 1e-9));
      expect(movedRight.bottom, closeTo(0.5, 1e-9));

      // Dragging left edge past right edge clamps at right - minWidth.
      final clampedLeft = rect.resized(
        left: 0.9,
        minWidth: 0.15,
        minHeight: 0.15,
      );
      expect(clampedLeft.left, closeTo(0.45, 1e-9));
      expect(clampedLeft.right, closeTo(0.6, 1e-9));

      // Dragging bottom edge above top edge clamps at top + minHeight.
      final clampedBottom = rect.resized(
        bottom: 0.05,
        minWidth: 0.15,
        minHeight: 0.2,
      );
      expect(clampedBottom.top, closeTo(0.2, 1e-9));
      expect(clampedBottom.bottom, closeTo(0.4, 1e-9));
    });
  });
}
