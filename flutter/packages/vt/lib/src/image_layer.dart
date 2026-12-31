import 'dart:async';
import 'dart:typed_data';
import 'dart:ui';

import 'package:ghostty_dart/ghostty_dart.dart'
    show ImageLayer, ImageProtocol, KittyImageFormat;
import 'package:vt/src/viewport_model.dart';

/// Callback that resolves a Kitty image id to its copied pixel buffer.
///
/// Matches [VtViewport.imagePixels].
typedef VtImagePixelResolver = VtImagePixels? Function(int imageId);

typedef _ImageCacheKey = (int imageId, int imageGeneration);

/// Resolves, decodes, caches, and paints Kitty graphics image placements.
///
/// Decoding raw pixel buffers into Flutter [Image] handles is asynchronous.
/// Keep [TerminalPainter.paint] synchronous by calling [prime] ahead of paint
/// (or letting [sync] schedule decodes and trigger [onImageReady] for a
/// subsequent repaint).
///
/// Cached [Image] handles are keyed by `(imageId, imageGeneration)` and are
/// evicted and disposed whenever a placement disappears or its generation
/// changes, or when [clear] / [dispose] is called.
class TerminalImageLayer {
  TerminalImageLayer({required this.pixelResolver, this.onImageReady});

  /// Resolves a Kitty image id to raw pixels (e.g. `viewport.imagePixels`).
  final VtImagePixelResolver pixelResolver;

  /// Optional callback invoked when an asynchronous decode populates the cache.
  final VoidCallback? onImageReady;

  final Map<_ImageCacheKey, Image> _cache = {};
  final Map<_ImageCacheKey, Future<void>> _pending = {};
  Set<_ImageCacheKey> _activeKeys = const <_ImageCacheKey>{};
  int? _lastPlacementsGeneration;
  bool _disposed = false;

  final Paint _imagePaint = Paint()..filterQuality = FilterQuality.low;

  /// Number of decoded [Image] handles currently held in the cache.
  int get cachedImageCount => _cache.length;

  /// Whether `(imageId, imageGeneration)` is currently decoded and cached.
  bool containsImage(int imageId, int imageGeneration) =>
      _cache.containsKey((imageId, imageGeneration));

  /// Computes the destination rectangle for [placement] in logical pixels given
  /// [cellSize], [offset], and optional physical-to-logical scale factors
  /// [scaleX] and [scaleY].
  ///
  /// [VtImagePlacement.cellOffsetX], [VtImagePlacement.cellOffsetY],
  /// [VtImagePlacement.pixelWidth], and [VtImagePlacement.pixelHeight] are in
  /// the terminal engine's physical pixel grid; multiplying by [scaleX] /
  /// [scaleY] converts them to Flutter logical pixels.
  static Rect destinationRectFor(
    VtImagePlacement placement, {
    required Size cellSize,
    Offset offset = Offset.zero,
    double scaleX = 1.0,
    double scaleY = 1.0,
  }) {
    return Rect.fromLTWH(
      offset.dx +
          placement.viewportCol * cellSize.width +
          placement.cellOffsetX * scaleX,
      offset.dy +
          placement.viewportRow * cellSize.height +
          placement.cellOffsetY * scaleY,
      placement.pixelWidth * scaleX,
      placement.pixelHeight * scaleY,
    );
  }

  /// Computes the source rectangle for [placement] in image pixels.
  static Rect sourceRectFor(VtImagePlacement placement) {
    return Rect.fromLTWH(
      placement.sourceX.toDouble(),
      placement.sourceY.toDouble(),
      placement.sourceWidth.toDouble(),
      placement.sourceHeight.toDouble(),
    );
  }

  /// Evicts cached images that are no longer referenced by [frame].
  ///
  /// Disposes every evicted [Image] handle immediately.
  void evictStale(VtFrame frame) {
    if (_disposed) return;

    final nextActive = <_ImageCacheKey>{
      for (final p in frame.imagePlacements)
        if (p.protocol == ImageProtocol.kitty) (p.imageId, p.imageGeneration),
    };

    final generationChanged =
        _lastPlacementsGeneration != frame.imagePlacementsGeneration;
    _lastPlacementsGeneration = frame.imagePlacementsGeneration;
    _activeKeys = nextActive;

    if (_cache.isEmpty) return;

    final staleKeys = <_ImageCacheKey>[
      for (final key in _cache.keys)
        if (!nextActive.contains(key)) key,
    ];
    for (final key in staleKeys) {
      _cache.remove(key)?.dispose();
    }

    // If the placements generation changed and no placements remain, ensure
    // nothing lingers in the cache.
    if (generationChanged && nextActive.isEmpty) {
      for (final image in _cache.values) {
        image.dispose();
      }
      _cache.clear();
    }
  }

  /// Synchronously reconciles the cache with [frame] and kicks off background
  /// decodes for any uncached Kitty placements.
  void sync(VtFrame frame) {
    if (_disposed) return;
    evictStale(frame);
    for (final p in frame.imagePlacements) {
      if (p.protocol != ImageProtocol.kitty) continue;
      final key = (p.imageId, p.imageGeneration);
      if (_cache.containsKey(key) || _pending.containsKey(key)) continue;
      unawaited(_decodePlacement(p));
    }
  }

  /// Reconciles the cache with [frame] and awaits decoding of every Kitty
  /// placement currently in [frame].
  Future<void> prime(VtFrame frame) async {
    if (_disposed) return;
    evictStale(frame);
    final futures = <Future<void>>[];
    for (final p in frame.imagePlacements) {
      if (p.protocol != ImageProtocol.kitty) continue;
      final key = (p.imageId, p.imageGeneration);
      if (_cache.containsKey(key)) continue;
      final pending = _pending[key] ?? _decodePlacement(p);
      futures.add(pending);
    }
    if (futures.isNotEmpty) {
      await Future.wait(futures);
    }
  }

  /// Paints all cached Kitty placements in [frame] belonging to [targetLayer],
  /// sorted by [VtImagePlacement.z] ascending.
  ///
  /// Placements with [ImageProtocol.unknown] are skipped. Placements with
  /// [ImageLayer.unknown] are drawn in [ImageLayer.aboveText].
  void paintLayer(
    Canvas canvas,
    VtFrame frame,
    ImageLayer targetLayer, {
    required Size cellSize,
    Offset offset = Offset.zero,
  }) {
    if (_disposed || frame.imagePlacements.isEmpty) return;

    final matching = <VtImagePlacement>[];
    for (final p in frame.imagePlacements) {
      if (p.protocol != ImageProtocol.kitty) continue;
      final effectiveLayer = p.layer == ImageLayer.unknown
          ? ImageLayer.aboveText
          : p.layer;
      if (effectiveLayer != targetLayer) continue;
      matching.add(p);
    }
    if (matching.isEmpty) return;

    if (matching.length > 1) {
      matching.sort((a, b) => a.z.compareTo(b.z));
    }

    final scaleX =
        (frame.widthPx > 0 &&
            frame.widthPx.isFinite &&
            frame.cols > 0 &&
            cellSize.width > 0 &&
            cellSize.width.isFinite)
        ? (frame.cols * cellSize.width) / frame.widthPx
        : 1.0;
    final scaleY =
        (frame.heightPx > 0 &&
            frame.heightPx.isFinite &&
            frame.rows > 0 &&
            cellSize.height > 0 &&
            cellSize.height.isFinite)
        ? (frame.rows * cellSize.height) / frame.heightPx
        : 1.0;

    for (final p in matching) {
      if (p.pixelWidth <= 0 ||
          p.pixelHeight <= 0 ||
          p.sourceWidth <= 0 ||
          p.sourceHeight <= 0) {
        continue;
      }
      final image = _cache[(p.imageId, p.imageGeneration)];
      if (image == null) continue;

      final src = sourceRectFor(p);
      final dst = destinationRectFor(
        p,
        cellSize: cellSize,
        offset: offset,
        scaleX: scaleX,
        scaleY: scaleY,
      );
      canvas.drawImageRect(image, src, dst, _imagePaint);
    }
  }

  /// Disposes all cached [Image] handles and resets generation tracking.
  void clear() {
    for (final image in _cache.values) {
      image.dispose();
    }
    _cache.clear();
    _activeKeys = const <_ImageCacheKey>{};
    _lastPlacementsGeneration = null;
  }

  /// Permanently disposes this layer and all cached [Image] handles.
  ///
  /// Safe to call more than once. Any in-flight decode that completes after
  /// [dispose] will immediately dispose its decoded [Image].
  void dispose() {
    _disposed = true;
    clear();
  }

  Future<void> _decodePlacement(VtImagePlacement placement) {
    final key = (placement.imageId, placement.imageGeneration);
    final existing = _pending[key];
    if (existing != null) return existing;

    final future = _decodeKey(placement.imageId, key);
    _pending[key] = future;
    unawaited(
      future.whenComplete(() {
        if (identical(_pending[key], future)) {
          unawaited(_pending.remove(key));
        }
      }),
    );
    return future;
  }

  Future<void> _decodeKey(int imageId, _ImageCacheKey key) async {
    final pixels = pixelResolver(imageId);
    if (pixels == null || pixels.width <= 0 || pixels.height <= 0) return;

    final rgba = _toRgba8888(pixels);
    if (rgba == null) return;

    final image = await _decodeRgbaImage(rgba, pixels.width, pixels.height);
    if (_disposed || !_activeKeys.contains(key)) {
      image.dispose();
      return;
    }

    final previous = _cache[key];
    if (previous != null) {
      previous.dispose();
    }
    _cache[key] = image;
    onImageReady?.call();
  }

  static Future<Image> _decodeRgbaImage(Uint8List rgba, int width, int height) {
    final completer = Completer<Image>();
    decodeImageFromPixels(
      rgba,
      width,
      height,
      PixelFormat.rgba8888,
      completer.complete,
    );
    return completer.future;
  }

  static Uint8List? _toRgba8888(VtImagePixels pixels) {
    final pixelCount = pixels.width * pixels.height;
    final src = pixels.bytes;
    switch (pixels.format) {
      case KittyImageFormat.rgba:
        if (src.length < pixelCount * 4) return null;
        return src;
      case KittyImageFormat.rgb:
        if (src.length < pixelCount * 3) return null;
        final out = Uint8List(pixelCount * 4);
        for (var i = 0, s = 0, d = 0; i < pixelCount; i++, s += 3, d += 4) {
          out[d] = src[s];
          out[d + 1] = src[s + 1];
          out[d + 2] = src[s + 2];
          out[d + 3] = 0xFF;
        }
        return out;
      case KittyImageFormat.grayAlpha:
        if (src.length < pixelCount * 2) return null;
        final out = Uint8List(pixelCount * 4);
        for (var i = 0, s = 0, d = 0; i < pixelCount; i++, s += 2, d += 4) {
          final g = src[s];
          out[d] = g;
          out[d + 1] = g;
          out[d + 2] = g;
          out[d + 3] = src[s + 1];
        }
        return out;
      case KittyImageFormat.gray:
        if (src.length < pixelCount) return null;
        final out = Uint8List(pixelCount * 4);
        for (var i = 0, d = 0; i < pixelCount; i++, d += 4) {
          final g = src[i];
          out[d] = g;
          out[d + 1] = g;
          out[d + 2] = g;
          out[d + 3] = 0xFF;
        }
        return out;
      case KittyImageFormat.png:
      case KittyImageFormat.unknown:
        return null;
    }
  }
}
