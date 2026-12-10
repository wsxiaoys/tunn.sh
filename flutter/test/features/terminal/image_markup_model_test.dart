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
  });
}
