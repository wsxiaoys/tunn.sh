/// Drawing tools available in the terminal image markup editor.
enum ImageMarkupTool { pen, arrow, rectangle, mosaic }

/// Default 6-color palette for markup annotations (WeChat-style high contrast).
const List<int> imageMarkupPaletteColors = <int>[
  0xFFFF3B30, // Red
  0xFFFFCC00, // Yellow
  0xFF34C759, // Green
  0xFF0A84FF, // Blue
  0xFFFFFFFF, // White
  0xFF1C1C1E, // Black
];

/// Default stroke color (red).
const int defaultImageMarkupColor = 0xFFFF3B30;

/// Default stroke width ratio (relative to the image's longer edge) for
/// pen, arrow, and rectangle tools.
const double defaultImageMarkupStrokeWidthRatio = 0.0075;

/// Default brush width ratio (relative to the image's longer edge) for the
/// mosaic brush.
const double defaultImageMarkupMosaicWidthRatio = 0.04;

/// Preset mosaic brush width ratios (small, medium, large).
const List<double> imageMarkupMosaicWidthRatios = <double>[0.025, 0.04, 0.065];

/// A 2D point in image pixel coordinates.
class ImageMarkupPoint {
  const ImageMarkupPoint(this.x, this.y);

  final double x;
  final double y;

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is ImageMarkupPoint && x == other.x && y == other.y;

  @override
  int get hashCode => Object.hash(x, y);

  @override
  String toString() => 'ImageMarkupPoint($x, $y)';
}

/// A single completed or in-progress annotation stroke in image pixel space.
class ImageMarkupStroke {
  ImageMarkupStroke({
    required this.tool,
    required this.colorValue,
    required this.strokeWidthRatio,
    required List<ImageMarkupPoint> points,
  }) : points = List<ImageMarkupPoint>.unmodifiable(points);

  final ImageMarkupTool tool;
  final int colorValue;
  final double strokeWidthRatio;
  final List<ImageMarkupPoint> points;

  bool get isEmpty => points.isEmpty;

  ImageMarkupStroke copyWithPoint(ImageMarkupPoint point) => ImageMarkupStroke(
    tool: tool,
    colorValue: colorValue,
    strokeWidthRatio: strokeWidthRatio,
    points: <ImageMarkupPoint>[...points, point],
  );

  /// Appends [point] only when it is at least [minDistance] pixels away from
  /// the previous point, decimating redundant near-duplicate freehand samples.
  ImageMarkupStroke appendPoint(
    ImageMarkupPoint point, {
    double minDistance = 1.5,
  }) {
    if (points.isEmpty) {
      return copyWithPoint(point);
    }
    if (minDistance > 0) {
      final last = points.last;
      final dx = point.x - last.x;
      final dy = point.y - last.y;
      if (dx * dx + dy * dy < minDistance * minDistance) {
        return this;
      }
    }
    return copyWithPoint(point);
  }

  /// Replaces the terminal point (used for two-point shapes like arrow and
  /// rectangle while dragging so only start and end points are stored).
  ImageMarkupStroke withEndPoint(ImageMarkupPoint end) {
    if (points.isEmpty) {
      return copyWithPoint(end);
    }
    return ImageMarkupStroke(
      tool: tool,
      colorValue: colorValue,
      strokeWidthRatio: strokeWidthRatio,
      points: <ImageMarkupPoint>[points.first, end],
    );
  }
}

/// Normalized `[0.0, 1.0]` crop rectangle stored in the original (unrotated)
/// image coordinate space.
class ImageMarkupCropRect {
  const ImageMarkupCropRect({
    required this.left,
    required this.top,
    required this.right,
    required this.bottom,
  });

  static const ImageMarkupCropRect full = ImageMarkupCropRect(
    left: 0,
    top: 0,
    right: 1,
    bottom: 1,
  );

  static const double _fullEpsilon = 1e-4;

  final double left;
  final double top;
  final double right;
  final double bottom;

  double get width => right - left;
  double get height => bottom - top;

  bool get isFull =>
      left <= _fullEpsilon &&
      top <= _fullEpsilon &&
      (1.0 - right) <= _fullEpsilon &&
      (1.0 - bottom) <= _fullEpsilon;

  /// Converts this rectangle from original image space into clockwise-rotated
  /// image space for [quarterTurns] (normalized modulo 4).
  ImageMarkupCropRect rotatedClockwise(int quarterTurns) {
    return switch (quarterTurns % 4) {
      0 => this,
      1 => ImageMarkupCropRect(
        left: 1.0 - bottom,
        top: left,
        right: 1.0 - top,
        bottom: right,
      ),
      2 => ImageMarkupCropRect(
        left: 1.0 - right,
        top: 1.0 - bottom,
        right: 1.0 - left,
        bottom: 1.0 - top,
      ),
      _ => ImageMarkupCropRect(
        left: top,
        top: 1.0 - right,
        right: bottom,
        bottom: 1.0 - left,
      ),
    };
  }

  /// Inverse of [rotatedClockwise]: converts a rectangle in clockwise-rotated
  /// space back into original (unrotated) image space.
  ImageMarkupCropRect unrotatedClockwise(int quarterTurns) {
    return rotatedClockwise((4 - (quarterTurns % 4)) % 4);
  }

  /// Moves this rectangle by ([dx], [dy]) while preserving its dimensions and
  /// clamping within `[0.0, 1.0]`.
  ImageMarkupCropRect translated(double dx, double dy) {
    final w = width.clamp(0.0, 1.0);
    final h = height.clamp(0.0, 1.0);
    final nextLeft = (left + dx).clamp(0.0, 1.0 - w);
    final nextTop = (top + dy).clamp(0.0, 1.0 - h);
    return ImageMarkupCropRect(
      left: nextLeft,
      top: nextTop,
      right: nextLeft + w,
      bottom: nextTop + h,
    );
  }

  /// Returns a resized rectangle with any provided edge clamped within
  /// `[0.0, 1.0]` while enforcing at least [minWidth] and [minHeight].
  ImageMarkupCropRect resized({
    double? left,
    double? top,
    double? right,
    double? bottom,
    required double minWidth,
    required double minHeight,
  }) {
    final effectiveMinW = minWidth.clamp(0.0, 1.0);
    final effectiveMinH = minHeight.clamp(0.0, 1.0);
    final nextLeft = left != null
        ? left.clamp(0.0, (this.right - effectiveMinW).clamp(0.0, 1.0))
        : this.left;
    final nextRight = right != null
        ? right.clamp((nextLeft + effectiveMinW).clamp(0.0, 1.0), 1.0)
        : this.right;
    final nextTop = top != null
        ? top.clamp(0.0, (this.bottom - effectiveMinH).clamp(0.0, 1.0))
        : this.top;
    final nextBottom = bottom != null
        ? bottom.clamp((nextTop + effectiveMinH).clamp(0.0, 1.0), 1.0)
        : this.bottom;
    return ImageMarkupCropRect(
      left: nextLeft,
      top: nextTop,
      right: nextRight,
      bottom: nextBottom,
    );
  }

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is ImageMarkupCropRect &&
          left == other.left &&
          top == other.top &&
          right == other.right &&
          bottom == other.bottom;

  @override
  int get hashCode => Object.hash(left, top, right, bottom);

  @override
  String toString() => 'ImageMarkupCropRect($left, $top, $right, $bottom)';
}

/// Pure-Dart state container for an image markup editing session.
class ImageMarkupDocument {
  ImageMarkupDocument({
    ImageMarkupTool initialTool = ImageMarkupTool.pen,
    int initialColorValue = defaultImageMarkupColor,
    List<ImageMarkupStroke>? initialStrokes,
    ImageMarkupCropRect initialCropRect = ImageMarkupCropRect.full,
    int initialQuarterTurns = 0,
  }) : _activeTool = initialTool,
       _activeColorValue = initialColorValue,
       _strokes = initialStrokes == null
           ? <ImageMarkupStroke>[]
           : List<ImageMarkupStroke>.from(initialStrokes),
       _cropRect = initialCropRect.isFull
           ? ImageMarkupCropRect.full
           : initialCropRect,
       _quarterTurns = initialQuarterTurns % 4;

  ImageMarkupTool _activeTool;
  int _activeColorValue;
  double _mosaicWidthRatio = defaultImageMarkupMosaicWidthRatio;
  final List<ImageMarkupStroke> _strokes;
  final List<ImageMarkupStroke> _redoStack = <ImageMarkupStroke>[];
  ImageMarkupCropRect _cropRect;
  int _quarterTurns;

  ImageMarkupTool get activeTool => _activeTool;
  int get activeColorValue => _activeColorValue;
  double get mosaicWidthRatio => _mosaicWidthRatio;
  List<ImageMarkupStroke> get strokes =>
      List<ImageMarkupStroke>.unmodifiable(_strokes);
  ImageMarkupCropRect get cropRect => _cropRect;
  int get quarterTurns => _quarterTurns;
  bool get hasCrop => !_cropRect.isFull;
  bool get hasCropOrRotation => hasCrop || _quarterTurns != 0;

  bool get canUndo => _strokes.isNotEmpty;
  bool get canRedo => _redoStack.isNotEmpty;
  bool get canReset => _strokes.isNotEmpty || hasCropOrRotation;
  bool get isModified => _strokes.isNotEmpty || hasCropOrRotation;

  bool get activeToolUsesColor => _activeTool != ImageMarkupTool.mosaic;

  void selectTool(ImageMarkupTool tool) {
    _activeTool = tool;
  }

  void selectColor(int colorValue) {
    _activeColorValue = colorValue;
  }

  void selectMosaicWidthRatio(double ratio) {
    _mosaicWidthRatio = ratio;
  }

  void setCropAndRotation({
    required ImageMarkupCropRect cropRect,
    required int quarterTurns,
  }) {
    _cropRect = cropRect.isFull ? ImageMarkupCropRect.full : cropRect;
    _quarterTurns = quarterTurns % 4;
  }

  void resetCropAndRotation() {
    _cropRect = ImageMarkupCropRect.full;
    _quarterTurns = 0;
  }

  double strokeWidthRatioFor(ImageMarkupTool tool) {
    return tool == ImageMarkupTool.mosaic
        ? _mosaicWidthRatio
        : defaultImageMarkupStrokeWidthRatio;
  }

  /// Creates a new stroke starting at [start] using the active tool and color.
  ImageMarkupStroke beginStroke(ImageMarkupPoint start) {
    return ImageMarkupStroke(
      tool: _activeTool,
      colorValue: _activeColorValue,
      strokeWidthRatio: strokeWidthRatioFor(_activeTool),
      points: <ImageMarkupPoint>[start],
    );
  }

  void addStroke(ImageMarkupStroke stroke) {
    if (stroke.isEmpty) {
      return;
    }
    _strokes.add(stroke);
    _redoStack.clear();
  }

  ImageMarkupStroke? undo() {
    if (_strokes.isEmpty) {
      return null;
    }
    final stroke = _strokes.removeLast();
    _redoStack.add(stroke);
    return stroke;
  }

  ImageMarkupStroke? redo() {
    if (_redoStack.isEmpty) {
      return null;
    }
    final stroke = _redoStack.removeLast();
    _strokes.add(stroke);
    return stroke;
  }

  void reset() {
    _strokes.clear();
    _redoStack.clear();
    _cropRect = ImageMarkupCropRect.full;
    _quarterTurns = 0;
  }
}
