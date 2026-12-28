import 'dart:math' as math;
import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/rendering.dart';
import 'package:flutter/widgets.dart';

/// Captures the [RenderRepaintBoundary] attached to [boundaryKey] as PNG bytes,
/// starting at up to `2.0` device pixel ratio and falling back to `1.0` when
/// the encoded image exceeds [maxBytes] (default 2 MiB).
Future<Uint8List?> captureRepaintBoundaryPng(
  GlobalKey boundaryKey, {
  required BuildContext context,
  int maxBytes = 2 * 1024 * 1024,
}) async {
  final boundaryContext = boundaryKey.currentContext;
  if (boundaryContext == null) {
    return null;
  }
  final renderObject = boundaryContext.findRenderObject();
  if (renderObject is! RenderRepaintBoundary) {
    return null;
  }
  if (!renderObject.hasSize || renderObject.size.isEmpty) {
    return null;
  }
  if (renderObject.debugNeedsPaint) {
    await WidgetsBinding.instance.endOfFrame;
    if (!context.mounted) {
      return null;
    }
  }
  final devicePixelRatio = MediaQuery.maybeDevicePixelRatioOf(context) ?? 1.0;
  final initialRatio = math.min(math.max(devicePixelRatio, 1.0), 2.0);
  try {
    Future<Uint8List?> renderAt(double ratio) async {
      final image = await renderObject.toImage(pixelRatio: ratio);
      try {
        final byteData = await image.toByteData(format: ui.ImageByteFormat.png);
        return byteData?.buffer.asUint8List();
      } finally {
        image.dispose();
      }
    }

    final bytes = await renderAt(initialRatio);
    if (bytes != null && bytes.length > maxBytes && initialRatio > 1.0) {
      return await renderAt(1.0);
    }
    return bytes;
  } catch (_) {
    return null;
  }
}
