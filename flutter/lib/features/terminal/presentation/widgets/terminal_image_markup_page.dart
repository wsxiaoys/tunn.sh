import 'dart:async';
import 'dart:ui' as ui;

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/image_markup_model.dart';
import 'package:tunn_app/features/terminal/presentation/image_markup_renderer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_image_markup_crop_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_image_markup_toolbar.dart';

export 'package:tunn_app/features/terminal/presentation/image_markup_renderer.dart';

/// Result returned by [TerminalImageMarkupPage].
///
/// A `null` result indicates the user cancelled without confirming.
class TerminalImageMarkupResult {
  const TerminalImageMarkupResult.confirmed(Uint8List bytes)
    : pngBytes = bytes,
      pickOtherRequested = false;

  const TerminalImageMarkupResult.pickOther()
    : pngBytes = null,
      pickOtherRequested = true;

  /// Flattened PNG bytes when the user confirmed markup.
  final Uint8List? pngBytes;

  /// True when the user tapped the secondary "Pick photo" action to fall back
  /// to the device photo/file picker.
  final bool pickOtherRequested;
}

/// Pushes [TerminalImageMarkupPage] as a fullscreen route.
Future<TerminalImageMarkupResult?> showTerminalImageMarkupPage({
  required BuildContext context,
  required Uint8List imageBytes,
  required AppPalette palette,
  String confirmLabel = 'Done',
  bool showPickOther = false,
  String title = 'Markup',
}) {
  return Navigator.of(context).push<TerminalImageMarkupResult>(
    MaterialPageRoute<TerminalImageMarkupResult>(
      fullscreenDialog: true,
      builder: (_) => TerminalImageMarkupPage(
        imageBytes: imageBytes,
        palette: palette,
        confirmLabel: confirmLabel,
        showPickOther: showPickOther,
        title: title,
      ),
    ),
  );
}

/// Pure-Flutter WeChat-style image markup editor supporting pen, arrow,
/// rectangle, pixelated mosaic brush annotations, undo/redo, and 2-finger
/// pinch-to-zoom with 1-finger drawing.
class TerminalImageMarkupPage extends StatefulWidget {
  const TerminalImageMarkupPage({
    required this.imageBytes,
    required this.palette,
    this.confirmLabel = 'Done',
    this.showPickOther = false,
    this.title = 'Markup',
    super.key,
  });

  final Uint8List imageBytes;
  final AppPalette palette;
  final String confirmLabel;
  final bool showPickOther;
  final String title;

  @override
  State<TerminalImageMarkupPage> createState() =>
      _TerminalImageMarkupPageState();
}

class _TerminalImageMarkupPageState extends State<TerminalImageMarkupPage> {
  static const double _minScale = 1.0;
  static const double _maxScale = 4.0;

  final ImageMarkupDocument _document = ImageMarkupDocument();
  ui.Image? _decodedImage;
  ui.Image? _mosaicImage;
  ImageMarkupStroke? _activeStroke;
  Matrix4 _canvasTransform = Matrix4.identity();
  bool _isPinching = false;
  int _activePointers = 0;
  bool _suppressDrawUntilAllPointersUp = false;
  Matrix4? _pinchStartTransform;
  Offset? _pinchStartFocalPoint;
  bool _loading = true;
  bool _decodeFailed = false;
  bool _saving = false;
  bool _isCropping = false;
  ImageMarkupCropRect _draftCropRect = ImageMarkupCropRect.full;
  int _draftQuarterTurns = 0;

  bool get _isZoomed => _canvasTransform.getMaxScaleOnAxis() > 1.001;

  @override
  void initState() {
    super.initState();
    unawaited(_decodeImage());
  }

  @override
  void dispose() {
    _mosaicImage?.dispose();
    _decodedImage?.dispose();
    super.dispose();
  }

  Future<void> _decodeImage() async {
    ui.Codec? codec;
    ui.Image? decoded;
    ui.Image? mosaic;
    var handedOff = false;
    try {
      codec = await ui.instantiateImageCodec(widget.imageBytes);
      final frame = await codec.getNextFrame();
      decoded = frame.image;
      mosaic = await buildMosaicImage(decoded);
      if (!mounted) {
        return;
      }
      handedOff = true;
      setState(() {
        _decodedImage = decoded;
        _mosaicImage = mosaic;
        _loading = false;
      });
    } catch (_) {
      if (!mounted) return;
      setState(() {
        _loading = false;
        _decodeFailed = true;
      });
    } finally {
      codec?.dispose();
      if (!handedOff) {
        mosaic?.dispose();
        decoded?.dispose();
      }
    }
  }

  void _resetZoom() {
    if (_saving || !_isZoomed) return;
    setState(() {
      _canvasTransform = Matrix4.identity();
    });
  }

  void _enterCropMode() {
    if (_saving || _decodedImage == null) return;
    setState(() {
      _isCropping = true;
      _draftCropRect = _document.cropRect;
      _draftQuarterTurns = _document.quarterTurns;
      _activeStroke = null;
      _isPinching = false;
      _pinchStartTransform = null;
      _pinchStartFocalPoint = null;
    });
  }

  void _rotateDraftClockwise() {
    if (_saving || !_isCropping) return;
    setState(() {
      _draftQuarterTurns = (_draftQuarterTurns + 1) % 4;
    });
  }

  void _resetDraftCrop() {
    if (_saving || !_isCropping) return;
    setState(() {
      _draftCropRect = ImageMarkupCropRect.full;
      _draftQuarterTurns = 0;
    });
  }

  void _cancelCropMode() {
    if (_saving || !_isCropping) return;
    setState(() {
      _isCropping = false;
    });
  }

  void _commitCropMode() {
    if (_saving || !_isCropping) return;
    setState(() {
      _document.setCropAndRotation(
        cropRect: _draftCropRect,
        quarterTurns: _draftQuarterTurns,
      );
      _canvasTransform = Matrix4.identity();
      _isCropping = false;
    });
  }

  void _handlePointerDown(PointerDownEvent event) {
    _activePointers += 1;
    if (_activePointers >= 2) {
      _suppressDrawUntilAllPointersUp = true;
      if (_activeStroke != null) {
        setState(() => _activeStroke = null);
      }
    }
  }

  void _handlePointerUpOrCancel(PointerEvent event) {
    if (_activePointers > 0) {
      _activePointers -= 1;
    }
    if (_activePointers == 0) {
      _suppressDrawUntilAllPointersUp = false;
    }
  }

  void _handleScaleStart(
    ScaleStartDetails details,
    Size viewportSize,
    ui.Image image,
  ) {
    if (_saving) return;
    if (details.pointerCount >= 2) {
      _suppressDrawUntilAllPointersUp = true;
      _beginPinch(details.localFocalPoint);
      return;
    }
    if (_suppressDrawUntilAllPointersUp) {
      return;
    }

    _isPinching = false;
    final imageSize = Size(image.width.toDouble(), image.height.toDouble());
    final point = mapViewportToImagePoint(
      viewportPoint: details.localFocalPoint,
      viewportSize: viewportSize,
      imageSize: imageSize,
      canvasTransform: _canvasTransform,
      cropRect: _document.cropRect,
      quarterTurns: _document.quarterTurns,
    );
    if (point == null) return;
    setState(() {
      _activeStroke = _document.beginStroke(point);
    });
  }

  void _handleScaleUpdate(
    ScaleUpdateDetails details,
    Size viewportSize,
    ui.Image image,
  ) {
    if (_saving) return;
    if (details.pointerCount >= 2) {
      _suppressDrawUntilAllPointersUp = true;
      if (!_isPinching) {
        _beginPinch(details.localFocalPoint);
      }
      _updatePinch(details, viewportSize);
      return;
    }

    if (_isPinching || _suppressDrawUntilAllPointersUp) {
      return;
    }

    final current = _activeStroke;
    if (current == null) return;
    final imageSize = Size(image.width.toDouble(), image.height.toDouble());
    final point = mapViewportToImagePoint(
      viewportPoint: details.localFocalPoint,
      viewportSize: viewportSize,
      imageSize: imageSize,
      canvasTransform: _canvasTransform,
      cropRect: _document.cropRect,
      quarterTurns: _document.quarterTurns,
    );
    if (point == null) return;

    final nextStroke = switch (current.tool) {
      ImageMarkupTool.pen ||
      ImageMarkupTool.mosaic => current.appendPoint(point),
      ImageMarkupTool.arrow ||
      ImageMarkupTool.rectangle => current.withEndPoint(point),
    };
    if (!identical(nextStroke, current)) {
      setState(() {
        _activeStroke = nextStroke;
      });
    }
  }

  void _handleScaleEnd(ScaleEndDetails details) {
    if (_isPinching ||
        _suppressDrawUntilAllPointersUp ||
        details.pointerCount >= 2) {
      _isPinching = false;
      _pinchStartTransform = null;
      _pinchStartFocalPoint = null;
      if (_activeStroke != null) {
        setState(() => _activeStroke = null);
      }
      return;
    }

    final current = _activeStroke;
    if (current == null) return;
    setState(() {
      _document.addStroke(current);
      _activeStroke = null;
    });
  }

  void _beginPinch(Offset focalPoint) {
    _isPinching = true;
    _pinchStartTransform = _canvasTransform.clone();
    _pinchStartFocalPoint = focalPoint;
    if (_activeStroke != null) {
      setState(() => _activeStroke = null);
    }
  }

  void _updatePinch(ScaleUpdateDetails details, Size viewportSize) {
    final startTransform = _pinchStartTransform;
    final startFocal = _pinchStartFocalPoint;
    if (startTransform == null || startFocal == null) return;

    final startScale = startTransform.getMaxScaleOnAxis();
    final startTranslation = startTransform.getTranslation();
    final nextScale = (startScale * details.scale).clamp(_minScale, _maxScale);
    final scaleRatio = nextScale / startScale;

    final rawTx =
        details.localFocalPoint.dx -
        scaleRatio * (startFocal.dx - startTranslation.x);
    final rawTy =
        details.localFocalPoint.dy -
        scaleRatio * (startFocal.dy - startTranslation.y);

    final minTx = viewportSize.width * (1.0 - nextScale);
    final minTy = viewportSize.height * (1.0 - nextScale);
    final clampedTx = rawTx.clamp(minTx, 0.0);
    final clampedTy = rawTy.clamp(minTy, 0.0);

    final nextTransform = Matrix4.diagonal3Values(nextScale, nextScale, 1.0)
      ..setTranslationRaw(clampedTx, clampedTy, 0.0);
    setState(() {
      _canvasTransform = nextTransform;
    });
  }

  Future<void> _handleConfirm() async {
    final image = _decodedImage;
    if (_saving || image == null) return;
    setState(() => _saving = true);
    try {
      final pngBytes = await renderMarkedUpImagePng(
        image: image,
        strokes: _document.strokes,
        mosaicImage: _mosaicImage,
        cropRect: _document.cropRect,
        quarterTurns: _document.quarterTurns,
      );
      if (!mounted) return;
      Navigator.of(context).pop(TerminalImageMarkupResult.confirmed(pngBytes));
    } catch (_) {
      if (!mounted) return;
      setState(() => _saving = false);
    }
  }

  @override
  Widget build(BuildContext context) {
    const editorBrightness = Brightness.dark;
    final palette = widget.palette;
    final bg = palette.canvasFor(editorBrightness);
    final fg = palette.foregroundFor(editorBrightness);
    final muted = palette.mutedForegroundFor(editorBrightness);
    final accent = palette.accentFor(editorBrightness);
    final onAccent = palette.onAccentFor(editorBrightness);
    final isDrawing = _activeStroke != null;
    final decoded = _decodedImage;

    Rect? draftPixelCrop;
    if (_isCropping && decoded != null) {
      draftPixelCrop = cropPixelRectInRotatedSpace(
        Size(decoded.width.toDouble(), decoded.height.toDouble()),
        _draftCropRect,
        _draftQuarterTurns,
      );
    }

    return PopScope(
      canPop: !_saving && !_isCropping,
      onPopInvokedWithResult: (didPop, _) {
        if (!didPop && _isCropping && !_saving) {
          _cancelCropMode();
        }
      },
      child: Theme(
        data: Theme.of(context).copyWith(brightness: editorBrightness),
        child: Scaffold(
          backgroundColor: bg,
          body: Stack(
            fit: StackFit.expand,
            children: [
              Positioned.fill(
                child: _buildCanvasArea(fg: fg, muted: muted),
              ),
              if (_isCropping && draftPixelCrop != null)
                Positioned(
                  top: 0,
                  left: 0,
                  right: 0,
                  child: IgnorePointer(
                    child: TerminalImageMarkupCropTopBar(
                      foregroundColor: fg,
                      outputWidth: draftPixelCrop.width.round(),
                      outputHeight: draftPixelCrop.height.round(),
                    ),
                  ),
                )
              else
                Positioned(
                  top: 0,
                  left: 0,
                  right: 0,
                  child: IgnorePointer(
                    ignoring: isDrawing,
                    child: AnimatedOpacity(
                      duration: const Duration(milliseconds: 140),
                      opacity: isDrawing ? 0.0 : 1.0,
                      child: TerminalImageMarkupTopBar(
                        foregroundColor: fg,
                        mutedColor: muted,
                        canReset: _document.canReset,
                        isZoomed: _isZoomed,
                        saving: _saving,
                        showPickOther: widget.showPickOther,
                        onCancel: () => Navigator.of(context).pop(),
                        onReset: () => setState(() {
                          _document.reset();
                          _canvasTransform = Matrix4.identity();
                        }),
                        onResetZoom: _resetZoom,
                        onPickOther: widget.showPickOther
                            ? () => Navigator.of(
                                context,
                              ).pop(const TerminalImageMarkupResult.pickOther())
                            : null,
                      ),
                    ),
                  ),
                ),
              Positioned(
                left: 0,
                right: 0,
                bottom: 0,
                child: _isCropping
                    ? TerminalImageMarkupCropDock(
                        foregroundColor: fg,
                        mutedColor: muted,
                        accentColor: accent,
                        onAccentColor: onAccent,
                        canReset:
                            !_draftCropRect.isFull || _draftQuarterTurns != 0,
                        onRotate: _rotateDraftClockwise,
                        onCancel: _cancelCropMode,
                        onReset: _resetDraftCrop,
                        onDone: _commitCropMode,
                      )
                    : IgnorePointer(
                        ignoring: isDrawing,
                        child: AnimatedOpacity(
                          duration: const Duration(milliseconds: 140),
                          opacity: isDrawing ? 0.0 : 1.0,
                          child: TerminalImageMarkupBottomDock(
                            foregroundColor: fg,
                            mutedColor: muted,
                            accentColor: accent,
                            onAccentColor: onAccent,
                            activeTool: _document.activeTool,
                            activeColorValue: _document.activeColorValue,
                            mosaicWidthRatio: _document.mosaicWidthRatio,
                            activeToolUsesColor: _document.activeToolUsesColor,
                            hasCropOrRotation: _document.hasCropOrRotation,
                            canUndo: _document.canUndo,
                            canRedo: _document.canRedo,
                            canConfirm: _decodedImage != null,
                            saving: _saving,
                            confirmLabel: widget.confirmLabel,
                            onSelectTool: (tool) =>
                                setState(() => _document.selectTool(tool)),
                            onEnterCrop: _enterCropMode,
                            onSelectColor: (color) =>
                                setState(() => _document.selectColor(color)),
                            onSelectMosaicWidthRatio: (ratio) => setState(
                              () => _document.selectMosaicWidthRatio(ratio),
                            ),
                            onUndo: () => setState(_document.undo),
                            onRedo: () => setState(_document.redo),
                            onConfirm: () => unawaited(_handleConfirm()),
                          ),
                        ),
                      ),
              ),
            ],
          ),
        ),
      ),
    );
  }

  Widget _buildCanvasArea({required Color fg, required Color muted}) {
    if (_loading) {
      return Center(child: CircularProgressIndicator(color: fg));
    }
    if (_decodeFailed || _decodedImage == null) {
      return Center(
        child: Padding(
          padding: const EdgeInsets.all(24),
          child: Text(
            'Could not load image for markup.',
            style: TextStyle(color: muted),
            textAlign: TextAlign.center,
          ),
        ),
      );
    }

    final image = _decodedImage!;
    if (_isCropping) {
      final imageSize = Size(image.width.toDouble(), image.height.toDouble());
      final rotSize = rotatedImageSize(imageSize, _draftQuarterTurns);
      return SafeArea(
        child: LayoutBuilder(
          builder: (context, constraints) {
            final fullSize = Size(constraints.maxWidth, constraints.maxHeight);
            const cropPadding = EdgeInsets.fromLTRB(24, 56, 24, 128);
            final paddedRect = cropPadding.deflateRect(Offset.zero & fullSize);
            final imageDisplayRect = fittedImageRect(
              paddedRect.size,
              rotSize,
            ).shift(paddedRect.topLeft);
            return Stack(
              fit: StackFit.expand,
              children: [
                Positioned.fromRect(
                  rect: paddedRect,
                  child: CustomPaint(
                    size: paddedRect.size,
                    painter: _ImageMarkupPainter(
                      image: image,
                      mosaicImage: _mosaicImage,
                      strokes: _document.strokes,
                      cropRect: ImageMarkupCropRect.full,
                      quarterTurns: _draftQuarterTurns,
                    ),
                  ),
                ),
                TerminalImageMarkupCropOverlay(
                  viewportSize: fullSize,
                  imageDisplayRect: imageDisplayRect,
                  rotatedImagePixelSize: rotSize,
                  rotatedCropRect: _draftCropRect.rotatedClockwise(
                    _draftQuarterTurns,
                  ),
                  onChanged: (rotatedCrop) {
                    setState(() {
                      _draftCropRect = rotatedCrop.unrotatedClockwise(
                        _draftQuarterTurns,
                      );
                    });
                  },
                ),
              ],
            );
          },
        ),
      );
    }

    final allStrokes = <ImageMarkupStroke>[
      ..._document.strokes,
      ?_activeStroke,
    ];

    return SafeArea(
      child: Padding(
        padding: const EdgeInsets.fromLTRB(8, 48, 8, 112),
        child: LayoutBuilder(
          builder: (context, constraints) {
            final viewportSize = Size(
              constraints.maxWidth,
              constraints.maxHeight,
            );
            return Listener(
              onPointerDown: _handlePointerDown,
              onPointerUp: _handlePointerUpOrCancel,
              onPointerCancel: _handlePointerUpOrCancel,
              child: GestureDetector(
                key: const ValueKey('markup-canvas'),
                behavior: HitTestBehavior.opaque,
                onDoubleTap: _resetZoom,
                onScaleStart: (details) =>
                    _handleScaleStart(details, viewportSize, image),
                onScaleUpdate: (details) =>
                    _handleScaleUpdate(details, viewportSize, image),
                onScaleEnd: _handleScaleEnd,
                child: ClipRect(
                  child: Transform(
                    transform: _canvasTransform,
                    child: CustomPaint(
                      size: viewportSize,
                      painter: _ImageMarkupPainter(
                        image: image,
                        mosaicImage: _mosaicImage,
                        strokes: allStrokes,
                        cropRect: _document.cropRect,
                        quarterTurns: _document.quarterTurns,
                      ),
                    ),
                  ),
                ),
              ),
            );
          },
        ),
      ),
    );
  }
}

class _ImageMarkupPainter extends CustomPainter {
  _ImageMarkupPainter({
    required this.image,
    required this.mosaicImage,
    required this.strokes,
    required this.cropRect,
    required this.quarterTurns,
  });

  final ui.Image image;
  final ui.Image? mosaicImage;
  final List<ImageMarkupStroke> strokes;
  final ImageMarkupCropRect cropRect;
  final int quarterTurns;

  @override
  void paint(Canvas canvas, Size size) {
    final imageSize = Size(image.width.toDouble(), image.height.toDouble());
    final pixelCrop = cropPixelRectInRotatedSpace(
      imageSize,
      cropRect,
      quarterTurns,
    );
    final dstRect = fittedImageRect(size, pixelCrop.size);
    if (dstRect.isEmpty || pixelCrop.isEmpty) {
      return;
    }

    canvas.save();
    canvas.clipRect(dstRect);
    canvas.translate(dstRect.left, dstRect.top);
    canvas.scale(
      dstRect.width / pixelCrop.width,
      dstRect.height / pixelCrop.height,
    );
    paintCroppedRotatedImageMarkup(
      canvas: canvas,
      image: image,
      strokes: strokes,
      mosaicImage: mosaicImage,
      cropRect: cropRect,
      quarterTurns: quarterTurns,
    );
    canvas.restore();
  }

  @override
  bool shouldRepaint(covariant _ImageMarkupPainter oldDelegate) {
    return oldDelegate.image != image ||
        oldDelegate.mosaicImage != mosaicImage ||
        oldDelegate.cropRect != cropRect ||
        oldDelegate.quarterTurns != quarterTurns ||
        !listEquals(oldDelegate.strokes, strokes);
  }
}
