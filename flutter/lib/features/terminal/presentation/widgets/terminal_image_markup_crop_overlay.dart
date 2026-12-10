import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:tunn_app/features/terminal/domain/image_markup_model.dart';

enum _CropHandle {
  topLeft,
  topRight,
  bottomLeft,
  bottomRight,
  top,
  bottom,
  left,
  right,
  move,
}

/// Interactive 8-handle freeform crop overlay rendered over the full rotated
/// image while the markup editor is in crop mode.
class TerminalImageMarkupCropOverlay extends StatefulWidget {
  const TerminalImageMarkupCropOverlay({
    required this.viewportSize,
    required this.imageDisplayRect,
    required this.rotatedImagePixelSize,
    required this.rotatedCropRect,
    required this.onChanged,
    super.key,
  });

  final Size viewportSize;
  final Rect imageDisplayRect;
  final Size rotatedImagePixelSize;
  final ImageMarkupCropRect rotatedCropRect;
  final ValueChanged<ImageMarkupCropRect> onChanged;

  @override
  State<TerminalImageMarkupCropOverlay> createState() =>
      _TerminalImageMarkupCropOverlayState();
}

class _TerminalImageMarkupCropOverlayState
    extends State<TerminalImageMarkupCropOverlay> {
  static const double _handleHitRadius = 22.0; // 44×44 logical px hit targets
  static const double _minDisplayDimension = 48.0;
  static const double _minSourcePixels = 16.0;

  _CropHandle? _activeHandle;
  Offset? _dragStartPoint;
  ImageMarkupCropRect? _dragStartCropRect;

  Rect _cropDisplayRect() {
    final img = widget.imageDisplayRect;
    final crop = widget.rotatedCropRect;
    return Rect.fromLTRB(
      img.left + crop.left * img.width,
      img.top + crop.top * img.height,
      img.left + crop.right * img.width,
      img.top + crop.bottom * img.height,
    );
  }

  _CropHandle? _hitTestHandle(Offset point, Rect cropRect) {
    // 1. Corners have highest priority (44×44 logical px hit targets).
    final corners = <(_CropHandle, Offset)>[
      (_CropHandle.topLeft, cropRect.topLeft),
      (_CropHandle.topRight, cropRect.topRight),
      (_CropHandle.bottomLeft, cropRect.bottomLeft),
      (_CropHandle.bottomRight, cropRect.bottomRight),
    ];
    _CropHandle? bestCorner;
    var bestCornerDist = double.infinity;
    for (final (handle, corner) in corners) {
      final dx = (point.dx - corner.dx).abs();
      final dy = (point.dy - corner.dy).abs();
      if (dx <= _handleHitRadius && dy <= _handleHitRadius) {
        final dist = (point - corner).distance;
        if (dist < bestCornerDist) {
          bestCornerDist = dist;
          bestCorner = handle;
        }
      }
    }
    if (bestCorner != null) {
      return bestCorner;
    }

    // 2. Mid-edges have second priority.
    _CropHandle? bestEdge;
    var bestEdgeDist = double.infinity;

    if (point.dx >= cropRect.left - _handleHitRadius &&
        point.dx <= cropRect.right + _handleHitRadius) {
      final topDist = (point.dy - cropRect.top).abs();
      if (topDist <= _handleHitRadius && topDist < bestEdgeDist) {
        bestEdgeDist = topDist;
        bestEdge = _CropHandle.top;
      }
      final bottomDist = (point.dy - cropRect.bottom).abs();
      if (bottomDist <= _handleHitRadius && bottomDist < bestEdgeDist) {
        bestEdgeDist = bottomDist;
        bestEdge = _CropHandle.bottom;
      }
    }
    if (point.dy >= cropRect.top - _handleHitRadius &&
        point.dy <= cropRect.bottom + _handleHitRadius) {
      final leftDist = (point.dx - cropRect.left).abs();
      if (leftDist <= _handleHitRadius && leftDist < bestEdgeDist) {
        bestEdgeDist = leftDist;
        bestEdge = _CropHandle.left;
      }
      final rightDist = (point.dx - cropRect.right).abs();
      if (rightDist <= _handleHitRadius && rightDist < bestEdgeDist) {
        bestEdgeDist = rightDist;
        bestEdge = _CropHandle.right;
      }
    }
    if (bestEdge != null) {
      return bestEdge;
    }

    // 3. Inside crop rect moves the entire selection without resizing.
    if (cropRect.contains(point)) {
      return _CropHandle.move;
    }
    return null;
  }

  void _handlePanStart(DragStartDetails details) {
    if (widget.imageDisplayRect.isEmpty) {
      return;
    }
    final cropDisplay = _cropDisplayRect();
    final handle = _hitTestHandle(details.localPosition, cropDisplay);
    if (handle == null) {
      return;
    }
    setState(() {
      _activeHandle = handle;
      _dragStartPoint = details.localPosition;
      _dragStartCropRect = widget.rotatedCropRect;
    });
  }

  void _handlePanUpdate(DragUpdateDetails details) {
    final handle = _activeHandle;
    final startPoint = _dragStartPoint;
    final startCrop = _dragStartCropRect;
    final img = widget.imageDisplayRect;
    if (handle == null ||
        startPoint == null ||
        startCrop == null ||
        img.width <= 0 ||
        img.height <= 0) {
      return;
    }

    final dx = (details.localPosition.dx - startPoint.dx) / img.width;
    final dy = (details.localPosition.dy - startPoint.dy) / img.height;

    final minDisplayW = math.min(_minDisplayDimension, img.width);
    final minDisplayH = math.min(_minDisplayDimension, img.height);
    final minPixelW = math.min(
      _minSourcePixels,
      widget.rotatedImagePixelSize.width,
    );
    final minPixelH = math.min(
      _minSourcePixels,
      widget.rotatedImagePixelSize.height,
    );
    final minNormW = math
        .max(
          minDisplayW / img.width,
          widget.rotatedImagePixelSize.width > 0
              ? minPixelW / widget.rotatedImagePixelSize.width
              : 0.0,
        )
        .clamp(0.0, 1.0);
    final minNormH = math
        .max(
          minDisplayH / img.height,
          widget.rotatedImagePixelSize.height > 0
              ? minPixelH / widget.rotatedImagePixelSize.height
              : 0.0,
        )
        .clamp(0.0, 1.0);

    final next = switch (handle) {
      _CropHandle.move => startCrop.translated(dx, dy),
      _CropHandle.topLeft => startCrop.resized(
        left: startCrop.left + dx,
        top: startCrop.top + dy,
        minWidth: minNormW,
        minHeight: minNormH,
      ),
      _CropHandle.topRight => startCrop.resized(
        right: startCrop.right + dx,
        top: startCrop.top + dy,
        minWidth: minNormW,
        minHeight: minNormH,
      ),
      _CropHandle.bottomLeft => startCrop.resized(
        left: startCrop.left + dx,
        bottom: startCrop.bottom + dy,
        minWidth: minNormW,
        minHeight: minNormH,
      ),
      _CropHandle.bottomRight => startCrop.resized(
        right: startCrop.right + dx,
        bottom: startCrop.bottom + dy,
        minWidth: minNormW,
        minHeight: minNormH,
      ),
      _CropHandle.top => startCrop.resized(
        top: startCrop.top + dy,
        minWidth: minNormW,
        minHeight: minNormH,
      ),
      _CropHandle.bottom => startCrop.resized(
        bottom: startCrop.bottom + dy,
        minWidth: minNormW,
        minHeight: minNormH,
      ),
      _CropHandle.left => startCrop.resized(
        left: startCrop.left + dx,
        minWidth: minNormW,
        minHeight: minNormH,
      ),
      _CropHandle.right => startCrop.resized(
        right: startCrop.right + dx,
        minWidth: minNormW,
        minHeight: minNormH,
      ),
    };

    if (next != widget.rotatedCropRect) {
      widget.onChanged(next);
    }
  }

  void _handlePanEndOrCancel() {
    if (_activeHandle != null) {
      setState(() {
        _activeHandle = null;
        _dragStartPoint = null;
        _dragStartCropRect = null;
      });
    }
  }

  @override
  Widget build(BuildContext context) {
    return GestureDetector(
      key: const ValueKey('markup-crop-overlay'),
      behavior: HitTestBehavior.opaque,
      onPanStart: _handlePanStart,
      onPanUpdate: _handlePanUpdate,
      onPanEnd: (_) => _handlePanEndOrCancel(),
      onPanCancel: _handlePanEndOrCancel,
      child: CustomPaint(
        size: widget.viewportSize,
        painter: _CropOverlayPainter(
          cropDisplayRect: _cropDisplayRect(),
          isDragging: _activeHandle != null,
        ),
      ),
    );
  }
}

class _CropOverlayPainter extends CustomPainter {
  _CropOverlayPainter({
    required this.cropDisplayRect,
    required this.isDragging,
  });

  final Rect cropDisplayRect;
  final bool isDragging;

  @override
  void paint(Canvas canvas, Size size) {
    if (cropDisplayRect.isEmpty) {
      return;
    }

    // Dimmed scrim outside the crop box.
    final scrimPath = Path()
      ..fillType = PathFillType.evenOdd
      ..addRect(Offset.zero & size)
      ..addRect(cropDisplayRect);
    canvas.drawPath(
      scrimPath,
      Paint()..color = Colors.black.withValues(alpha: 0.62),
    );

    // Rule-of-thirds 3×3 grid lines (brighter while dragging, faint when idle).
    final gridPaint = Paint()
      ..color = Colors.white.withValues(alpha: isDragging ? 0.55 : 0.2)
      ..strokeWidth = 0.8
      ..style = PaintingStyle.stroke;
    for (var i = 1; i <= 2; i++) {
      final gx = cropDisplayRect.left + cropDisplayRect.width * i / 3;
      canvas.drawLine(
        Offset(gx, cropDisplayRect.top),
        Offset(gx, cropDisplayRect.bottom),
        gridPaint,
      );
      final gy = cropDisplayRect.top + cropDisplayRect.height * i / 3;
      canvas.drawLine(
        Offset(cropDisplayRect.left, gy),
        Offset(cropDisplayRect.right, gy),
        gridPaint,
      );
    }

    // Crisp white 1.5px crop border.
    canvas.drawRect(
      cropDisplayRect,
      Paint()
        ..color = Colors.white
        ..strokeWidth = 1.5
        ..style = PaintingStyle.stroke,
    );

    // 4 thick white L-shaped corner handles.
    final arm = math.min(
      20.0,
      math.min(cropDisplayRect.width, cropDisplayRect.height) * 0.35,
    );
    final cornerPaint = Paint()
      ..color = Colors.white
      ..strokeWidth = 3.5
      ..strokeCap = StrokeCap.square
      ..style = PaintingStyle.stroke;

    final l = cropDisplayRect.left;
    final t = cropDisplayRect.top;
    final r = cropDisplayRect.right;
    final b = cropDisplayRect.bottom;

    // Top-left
    canvas.drawLine(Offset(l, t), Offset(l + arm, t), cornerPaint);
    canvas.drawLine(Offset(l, t), Offset(l, t + arm), cornerPaint);
    // Top-right
    canvas.drawLine(Offset(r, t), Offset(r - arm, t), cornerPaint);
    canvas.drawLine(Offset(r, t), Offset(r, t + arm), cornerPaint);
    // Bottom-left
    canvas.drawLine(Offset(l, b), Offset(l + arm, b), cornerPaint);
    canvas.drawLine(Offset(l, b), Offset(l, b - arm), cornerPaint);
    // Bottom-right
    canvas.drawLine(Offset(r, b), Offset(r - arm, b), cornerPaint);
    canvas.drawLine(Offset(r, b), Offset(r, b - arm), cornerPaint);

    // 4 subtle mid-edge capsule bars.
    final edgePaint = Paint()
      ..color = Colors.white.withValues(alpha: 0.92)
      ..strokeWidth = 3.0
      ..strokeCap = StrokeCap.round
      ..style = PaintingStyle.stroke;
    final hBarHalf = math.min(11.0, cropDisplayRect.width * 0.15);
    final vBarHalf = math.min(11.0, cropDisplayRect.height * 0.15);
    final cx = cropDisplayRect.center.dx;
    final cy = cropDisplayRect.center.dy;

    canvas.drawLine(Offset(cx - hBarHalf, t), Offset(cx + hBarHalf, t), edgePaint);
    canvas.drawLine(Offset(cx - hBarHalf, b), Offset(cx + hBarHalf, b), edgePaint);
    canvas.drawLine(Offset(l, cy - vBarHalf), Offset(l, cy + vBarHalf), edgePaint);
    canvas.drawLine(Offset(r, cy - vBarHalf), Offset(r, cy + vBarHalf), edgePaint);
  }

  @override
  bool shouldRepaint(covariant _CropOverlayPainter oldDelegate) {
    return oldDelegate.cropDisplayRect != cropDisplayRect ||
        oldDelegate.isDragging != isDragging;
  }
}
