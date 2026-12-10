import 'dart:math' as math;
import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/rendering.dart';
import 'package:tunn_app/features/terminal/domain/image_markup_model.dart';

/// Returns the pixel dimensions of an image of [imageSize] after rotating
/// clockwise by [quarterTurns] (modulo 4).
Size rotatedImageSize(Size imageSize, int quarterTurns) {
  return (quarterTurns % 4).isOdd
      ? Size(imageSize.height, imageSize.width)
      : imageSize;
}

/// Computes the integer-aligned pixel crop rectangle in clockwise-rotated image
/// space for [cropRect] (stored in original unrotated space) and [quarterTurns].
///
/// Guarantees a non-empty rectangle of at least 1×1 pixels when [imageSize] is
/// non-empty.
Rect cropPixelRectInRotatedSpace(
  Size imageSize,
  ImageMarkupCropRect cropRect,
  int quarterTurns,
) {
  final rotSize = rotatedImageSize(imageSize, quarterTurns);
  if (rotSize.isEmpty) {
    return Rect.zero;
  }
  final maxW = math.max(1, rotSize.width.round());
  final maxH = math.max(1, rotSize.height.round());
  final rotCrop = cropRect.rotatedClockwise(quarterTurns);

  final left = (rotCrop.left * maxW).round().clamp(0, maxW - 1);
  final top = (rotCrop.top * maxH).round().clamp(0, maxH - 1);
  final right = (rotCrop.right * maxW).round().clamp(left + 1, maxW);
  final bottom = (rotCrop.bottom * maxH).round().clamp(top + 1, maxH);
  return Rect.fromLTRB(
    left.toDouble(),
    top.toDouble(),
    right.toDouble(),
    bottom.toDouble(),
  );
}

/// Applies the clockwise rotation transform for [quarterTurns] (modulo 4) so
/// that drawing an image of [imageSize] at [Offset.zero] lands inside
/// `Rect.fromLTWH(0, 0, rotatedSize.width, rotatedSize.height)`.
void applyImageRotationTransform(
  Canvas canvas,
  Size imageSize,
  int quarterTurns,
) {
  switch (quarterTurns % 4) {
    case 0:
      return;
    case 1:
      canvas.translate(imageSize.height, 0);
      canvas.rotate(math.pi / 2);
    case 2:
      canvas.translate(imageSize.width, imageSize.height);
      canvas.rotate(math.pi);
    case 3:
      canvas.translate(0, imageSize.width);
      canvas.rotate(-math.pi / 2);
  }
}

/// Computes the [BoxFit.contain] destination rectangle of [imageSize] centered
/// within [viewportSize].
Rect fittedImageRect(Size viewportSize, Size imageSize) {
  if (viewportSize.isEmpty || imageSize.isEmpty) {
    return Rect.zero;
  }
  final fitted = applyBoxFit(BoxFit.contain, imageSize, viewportSize);
  final dstSize = fitted.destination;
  final left = (viewportSize.width - dstSize.width) / 2;
  final top = (viewportSize.height - dstSize.height) / 2;
  return Rect.fromLTWH(left, top, dstSize.width, dstSize.height);
}

/// Maps [viewportPoint] from the editor viewport coordinate space into original
/// (unrotated) image pixel coordinates, accounting for [cropRect],
/// [quarterTurns], and an optional zoom/pan [canvasTransform].
///
/// Returns `null` if [canvasTransform] is non-invertible or if the fitted image
/// rectangle is degenerate.
ImageMarkupPoint? mapViewportToImagePoint({
  required Offset viewportPoint,
  required Size viewportSize,
  required Size imageSize,
  Matrix4? canvasTransform,
  ImageMarkupCropRect cropRect = ImageMarkupCropRect.full,
  int quarterTurns = 0,
}) {
  final Offset contentPoint;
  if (canvasTransform != null) {
    final inverse = Matrix4.tryInvert(canvasTransform);
    if (inverse == null) {
      return null;
    }
    contentPoint = MatrixUtils.transformPoint(inverse, viewportPoint);
  } else {
    contentPoint = viewportPoint;
  }

  final pixelCrop = cropPixelRectInRotatedSpace(
    imageSize,
    cropRect,
    quarterTurns,
  );
  if (pixelCrop.isEmpty) {
    return null;
  }

  final fittedRect = fittedImageRect(viewportSize, pixelCrop.size);
  if (fittedRect.width <= 0 || fittedRect.height <= 0) {
    return null;
  }

  final normX = ((contentPoint.dx - fittedRect.left) / fittedRect.width).clamp(
    0.0,
    1.0,
  );
  final normY = ((contentPoint.dy - fittedRect.top) / fittedRect.height).clamp(
    0.0,
    1.0,
  );
  final rx = pixelCrop.left + normX * pixelCrop.width;
  final ry = pixelCrop.top + normY * pixelCrop.height;

  final (double ox, double oy) = switch (quarterTurns % 4) {
    0 => (rx, ry),
    1 => (ry, imageSize.height - rx),
    2 => (imageSize.width - rx, imageSize.height - ry),
    _ => (imageSize.width - ry, rx),
  };

  return ImageMarkupPoint(
    ox.clamp(0.0, imageSize.width),
    oy.clamp(0.0, imageSize.height),
  );
}

/// Creates a coarse downscaled copy of [source] used to paint authentic
/// pixelated mosaic tiles when scaled back up with [FilterQuality.none].
Future<ui.Image> buildMosaicImage(ui.Image source) async {
  final width = source.width;
  final height = source.height;
  final blockSize = math.max(12, (math.max(width, height) / 36).round());
  final smallW = math.max(1, (width / blockSize).round());
  final smallH = math.max(1, (height / blockSize).round());

  final recorder = ui.PictureRecorder();
  final canvas = Canvas(recorder);
  canvas.drawImageRect(
    source,
    Rect.fromLTWH(0, 0, width.toDouble(), height.toDouble()),
    Rect.fromLTWH(0, 0, smallW.toDouble(), smallH.toDouble()),
    Paint()..filterQuality = FilterQuality.low,
  );
  final picture = recorder.endRecording();
  try {
    return await picture.toImage(smallW, smallH);
  } finally {
    picture.dispose();
  }
}

/// Paints [strokes] onto [canvas] in the pixel coordinate space of [image].
///
/// Shared between the live preview painter and [renderMarkedUpImagePng] so
/// on-screen preview and exported PNG pixels match 1:1.
void paintImageMarkup({
  required Canvas canvas,
  required ui.Image image,
  required List<ImageMarkupStroke> strokes,
  ui.Image? mosaicImage,
}) {
  final imageWidth = image.width.toDouble();
  final imageHeight = image.height.toDouble();
  final imageRect = Rect.fromLTWH(0, 0, imageWidth, imageHeight);
  final longerEdge = math.max(imageWidth, imageHeight);

  for (final stroke in strokes) {
    if (stroke.isEmpty) {
      continue;
    }
    switch (stroke.tool) {
      case ImageMarkupTool.pen:
        _paintPenStroke(canvas, stroke, longerEdge);
      case ImageMarkupTool.arrow:
        _paintArrowStroke(canvas, stroke, longerEdge);
      case ImageMarkupTool.rectangle:
        _paintRectangleStroke(canvas, stroke, longerEdge);
      case ImageMarkupTool.mosaic:
        _paintMosaicStroke(canvas, stroke, longerEdge, imageRect, mosaicImage);
    }
  }
}

/// Paints [image] and [strokes] with [cropRect] and [quarterTurns] applied
/// into the pixel coordinate space `[0, pixelCrop.width] × [0, pixelCrop.height]`.
///
/// Shared between the live preview painter and [renderMarkedUpImagePng] so
/// on-screen preview and exported PNG pixels match 1:1.
void paintCroppedRotatedImageMarkup({
  required Canvas canvas,
  required ui.Image image,
  required List<ImageMarkupStroke> strokes,
  ui.Image? mosaicImage,
  ImageMarkupCropRect cropRect = ImageMarkupCropRect.full,
  int quarterTurns = 0,
}) {
  final imageSize = Size(image.width.toDouble(), image.height.toDouble());
  final pixelCrop = cropPixelRectInRotatedSpace(
    imageSize,
    cropRect,
    quarterTurns,
  );
  if (pixelCrop.isEmpty) {
    return;
  }

  canvas.save();
  canvas.translate(-pixelCrop.left, -pixelCrop.top);
  applyImageRotationTransform(canvas, imageSize, quarterTurns);
  canvas.drawImage(image, Offset.zero, Paint());
  paintImageMarkup(
    canvas: canvas,
    image: image,
    strokes: strokes,
    mosaicImage: mosaicImage,
  );
  canvas.restore();
}

/// Flattens [image], [strokes], [cropRect], and [quarterTurns] into PNG bytes
/// at the resulting cropped & rotated pixel dimensions.
Future<Uint8List> renderMarkedUpImagePng({
  required ui.Image image,
  required List<ImageMarkupStroke> strokes,
  ui.Image? mosaicImage,
  ImageMarkupCropRect cropRect = ImageMarkupCropRect.full,
  int quarterTurns = 0,
}) async {
  ui.Image? ownedMosaic;
  ui.Picture? picture;
  ui.Image? flattened;
  try {
    final needsMosaic =
        mosaicImage == null &&
        strokes.any((stroke) => stroke.tool == ImageMarkupTool.mosaic);
    if (needsMosaic) {
      ownedMosaic = await buildMosaicImage(image);
    }

    final imageSize = Size(image.width.toDouble(), image.height.toDouble());
    final pixelCrop = cropPixelRectInRotatedSpace(
      imageSize,
      cropRect,
      quarterTurns,
    );
    final outW = math.max(1, pixelCrop.width.round());
    final outH = math.max(1, pixelCrop.height.round());

    final recorder = ui.PictureRecorder();
    final canvas = Canvas(recorder);
    paintCroppedRotatedImageMarkup(
      canvas: canvas,
      image: image,
      strokes: strokes,
      mosaicImage: mosaicImage ?? ownedMosaic,
      cropRect: cropRect,
      quarterTurns: quarterTurns,
    );

    picture = recorder.endRecording();
    flattened = await picture.toImage(outW, outH);
    final byteData = await flattened.toByteData(format: ui.ImageByteFormat.png);
    if (byteData == null) {
      throw StateError('Failed to encode marked-up image as PNG.');
    }
    return byteData.buffer.asUint8List();
  } finally {
    flattened?.dispose();
    picture?.dispose();
    ownedMosaic?.dispose();
  }
}

void _paintPenStroke(
  Canvas canvas,
  ImageMarkupStroke stroke,
  double longerEdge,
) {
  final width = math.max(2.0, stroke.strokeWidthRatio * longerEdge);
  final color = Color(stroke.colorValue);
  final points = stroke.points;
  if (points.length == 1) {
    canvas.drawCircle(
      Offset(points.first.x, points.first.y),
      width / 2,
      Paint()
        ..color = color
        ..style = PaintingStyle.fill
        ..isAntiAlias = true,
    );
    return;
  }

  final path = _buildSmoothPath(points);
  canvas.drawPath(
    path,
    Paint()
      ..color = color
      ..style = PaintingStyle.stroke
      ..strokeWidth = width
      ..strokeCap = StrokeCap.round
      ..strokeJoin = StrokeJoin.round
      ..isAntiAlias = true,
  );
}

void _paintArrowStroke(
  Canvas canvas,
  ImageMarkupStroke stroke,
  double longerEdge,
) {
  final width = math.max(2.0, stroke.strokeWidthRatio * longerEdge);
  final color = Color(stroke.colorValue);
  final start = Offset(stroke.points.first.x, stroke.points.first.y);
  final end = Offset(stroke.points.last.x, stroke.points.last.y);
  final delta = end - start;
  final length = delta.distance;

  if (length < 1.0) {
    canvas.drawCircle(
      start,
      width / 2,
      Paint()
        ..color = color
        ..style = PaintingStyle.fill
        ..isAntiAlias = true,
    );
    return;
  }

  final angle = math.atan2(delta.dy, delta.dx);
  final headLength = math.min(length * 0.45, math.max(width * 3.6, 14.0));
  const headHalfAngle = math.pi / 6;

  final shaftEnd = Offset(
    end.dx - math.cos(angle) * headLength * 0.65,
    end.dy - math.sin(angle) * headLength * 0.65,
  );
  canvas.drawLine(
    start,
    shaftEnd,
    Paint()
      ..color = color
      ..style = PaintingStyle.stroke
      ..strokeWidth = width
      ..strokeCap = StrokeCap.round
      ..isAntiAlias = true,
  );

  final leftWing = Offset(
    end.dx - headLength * math.cos(angle - headHalfAngle),
    end.dy - headLength * math.sin(angle - headHalfAngle),
  );
  final rightWing = Offset(
    end.dx - headLength * math.cos(angle + headHalfAngle),
    end.dy - headLength * math.sin(angle + headHalfAngle),
  );

  final headPath = Path()
    ..moveTo(end.dx, end.dy)
    ..lineTo(leftWing.dx, leftWing.dy)
    ..lineTo(rightWing.dx, rightWing.dy)
    ..close();

  canvas.drawPath(
    headPath,
    Paint()
      ..color = color
      ..style = PaintingStyle.fill
      ..isAntiAlias = true,
  );
}

void _paintRectangleStroke(
  Canvas canvas,
  ImageMarkupStroke stroke,
  double longerEdge,
) {
  final width = math.max(2.0, stroke.strokeWidthRatio * longerEdge);
  final color = Color(stroke.colorValue);
  final start = Offset(stroke.points.first.x, stroke.points.first.y);
  final end = Offset(stroke.points.last.x, stroke.points.last.y);
  final rect = Rect.fromPoints(start, end);

  if (rect.width < 1.0 && rect.height < 1.0) {
    canvas.drawCircle(
      start,
      width / 2,
      Paint()
        ..color = color
        ..style = PaintingStyle.fill
        ..isAntiAlias = true,
    );
    return;
  }

  final radius = Radius.circular(math.min(width * 0.4, 6.0));
  canvas.drawRRect(
    RRect.fromRectAndRadius(rect, radius),
    Paint()
      ..color = color
      ..style = PaintingStyle.stroke
      ..strokeWidth = width
      ..strokeJoin = StrokeJoin.round
      ..isAntiAlias = true,
  );
}

void _paintMosaicStroke(
  Canvas canvas,
  ImageMarkupStroke stroke,
  double longerEdge,
  Rect imageRect,
  ui.Image? mosaicImage,
) {
  final width = math.max(10.0, stroke.strokeWidthRatio * longerEdge);
  final points = stroke.points;

  if (mosaicImage == null) {
    final fallbackPaint = Paint()
      ..color = const Color(0xFF444444)
      ..style = PaintingStyle.stroke
      ..strokeWidth = width
      ..strokeCap = StrokeCap.round
      ..strokeJoin = StrokeJoin.round;
    if (points.length == 1) {
      canvas.drawCircle(
        Offset(points.first.x, points.first.y),
        width / 2,
        fallbackPaint..style = PaintingStyle.fill,
      );
    } else {
      canvas.drawPath(_buildSmoothPath(points), fallbackPaint);
    }
    return;
  }

  canvas.saveLayer(imageRect, Paint());
  final maskPaint = Paint()
    ..color = const Color(0xFFFFFFFF)
    ..strokeCap = StrokeCap.round
    ..strokeJoin = StrokeJoin.round
    ..isAntiAlias = true;
  if (points.length == 1) {
    canvas.drawCircle(
      Offset(points.first.x, points.first.y),
      width / 2,
      maskPaint..style = PaintingStyle.fill,
    );
  } else {
    canvas.drawPath(
      _buildSmoothPath(points),
      maskPaint
        ..style = PaintingStyle.stroke
        ..strokeWidth = width,
    );
  }
  canvas.drawImageRect(
    mosaicImage,
    Rect.fromLTWH(
      0,
      0,
      mosaicImage.width.toDouble(),
      mosaicImage.height.toDouble(),
    ),
    imageRect,
    Paint()
      ..blendMode = BlendMode.srcIn
      ..filterQuality = FilterQuality.none,
  );
  canvas.restore();
}

/// Builds a smooth freehand path using quadratic Bézier curves through the
/// midpoints of consecutive sampled points.
Path _buildSmoothPath(List<ImageMarkupPoint> points) {
  final path = Path()..moveTo(points.first.x, points.first.y);
  if (points.length == 2) {
    path.lineTo(points[1].x, points[1].y);
    return path;
  }
  for (var i = 1; i < points.length - 1; i++) {
    final current = points[i];
    final next = points[i + 1];
    final midX = (current.x + next.x) / 2;
    final midY = (current.y + next.y) / 2;
    path.quadraticBezierTo(current.x, current.y, midX, midY);
  }
  path.lineTo(points.last.x, points.last.y);
  return path;
}
