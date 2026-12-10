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

/// Pure-Dart state container for an image markup editing session.
class ImageMarkupDocument {
  ImageMarkupDocument({
    ImageMarkupTool initialTool = ImageMarkupTool.pen,
    int initialColorValue = defaultImageMarkupColor,
    List<ImageMarkupStroke>? initialStrokes,
  }) : _activeTool = initialTool,
       _activeColorValue = initialColorValue,
       _strokes = initialStrokes == null
           ? <ImageMarkupStroke>[]
           : List<ImageMarkupStroke>.from(initialStrokes);

  ImageMarkupTool _activeTool;
  int _activeColorValue;
  double _mosaicWidthRatio = defaultImageMarkupMosaicWidthRatio;
  final List<ImageMarkupStroke> _strokes;
  final List<ImageMarkupStroke> _redoStack = <ImageMarkupStroke>[];

  ImageMarkupTool get activeTool => _activeTool;
  int get activeColorValue => _activeColorValue;
  double get mosaicWidthRatio => _mosaicWidthRatio;
  List<ImageMarkupStroke> get strokes =>
      List<ImageMarkupStroke>.unmodifiable(_strokes);

  bool get canUndo => _strokes.isNotEmpty;
  bool get canRedo => _redoStack.isNotEmpty;
  bool get canReset => _strokes.isNotEmpty;
  bool get isModified => _strokes.isNotEmpty;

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
  }
}
