import 'dart:ui';

/// Records draw calls while forwarding them to a real [PictureRecorder] canvas
/// so tests verify both real Skia recording (no exceptions) and exact draw
/// counts / geometry.
class RecordingCanvas implements Canvas {
  RecordingCanvas(this._inner);

  final Canvas _inner;

  final List<(Rect, Color)> drawnRects = [];
  final List<(Paragraph, Offset)> drawnParagraphs = [];
  final List<Offset> drawnParagraphOffsets = [];
  final List<(Offset, Offset, Color, double)> drawnLines = [];
  final List<(Image, Rect, Rect)> drawnImageRects = [];
  final List<String> drawOrder = [];

  @override
  void drawRect(Rect rect, Paint paint) {
    drawnRects.add((rect, paint.color));
    drawOrder.add('rect:${paint.color.toARGB32().toRadixString(16)}');
    _inner.drawRect(rect, paint);
  }

  @override
  void drawParagraph(Paragraph paragraph, Offset offset) {
    drawnParagraphs.add((paragraph, offset));
    drawnParagraphOffsets.add(offset);
    drawOrder.add('paragraph');
    _inner.drawParagraph(paragraph, offset);
  }

  @override
  void drawLine(Offset p1, Offset p2, Paint paint) {
    drawnLines.add((p1, p2, paint.color, paint.strokeWidth));
    drawOrder.add('line');
    _inner.drawLine(p1, p2, paint);
  }

  @override
  void drawImageRect(Image image, Rect src, Rect dst, Paint paint) {
    drawnImageRects.add((image, src, dst));
    drawOrder.add('image:${dst.left.round()},${dst.top.round()}');
    _inner.drawImageRect(image, src, dst, paint);
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}
