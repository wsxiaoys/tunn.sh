// SPDX-License-Identifier: MIT
//
// 001-graphics-surface probe.
//
// Feeds one Kitty graphics APC (a=T, raw RGBA f=32, 2x2) into a VtTerminal
// backed by the prebuilt libghostty-vt, then reads the public API surface:
// the feature flag, the storage (image description + pixels + placements)
// and the render state's drawable placement list. Prints every value as
// real stdout so the README can quote it verbatim.

import 'dart:convert';
import 'dart:typed_data';

import 'package:ghostty_dart/ghostty_dart.dart';

void main() {
  print('== library ==');
  print('libghosttyVtVersion: $libghosttyVtVersion');
  print('build info: $libghosttyVtBuildInfo');
  final supports = libghosttyVtBuildInfo.supports(VtFeature.kittyGraphics);
  print('supports(VtFeature.kittyGraphics): $supports');
  if (!supports) {
    print('ABORT: library built without Kitty graphics');
    return;
  }

  final replies = <int>[];
  final terminal = VtTerminal(cols: 80, rows: 24);
  terminal.onWritePty = (bytes) => replies.addAll(bytes);
  // Give the cells a pixel size so placements resolve a geometry.
  terminal.resize(80, 24, cellWidthPx: 10, cellHeightPx: 20);

  print('');
  print('== before ==');
  print('kittyGraphicsGeneration: ${terminal.kittyGraphicsGeneration}');
  print('kittyImage(1): ${terminal.kittyImage(1)}');
  print('kittyImagePixels(1): ${terminal.kittyImagePixels(1)}');
  print('kittyPlacements(): ${terminal.kittyPlacements()}');

  // 2x2 RGBA, 16 bytes: red, green, blue, yellow.
  final pixels = <int>[
    255, 0, 0, 255, //
    0, 255, 0, 255, //
    0, 0, 255, 255, //
    255, 255, 0, 255, //
  ];
  final sequence =
      '\x1b_Ga=T,f=32,s=2,v=2,i=1,q=2;${base64.encode(pixels)}\x1b\\';
  print('');
  print('== transmit ==');
  print('APC: ${_escape(sequence)}');
  terminal.write(utf8.encode(sequence));

  print('');
  print('== after transmit ==');
  final generation = terminal.kittyGraphicsGeneration;
  print('kittyGraphicsGeneration: $generation');
  final image = terminal.kittyImage(1);
  print('kittyImage(1): $image');
  if (image != null) {
    print('  id: ${image.id}');
    print('  number: ${image.number}');
    print('  width: ${image.width}');
    print('  height: ${image.height}');
    print('  format: ${image.format}');
    print('  compression: ${image.compression}');
    print('  pixelByteLength: ${image.pixelByteLength}');
    print('  generation: ${image.generation}');
    print('  hasPixels: ${image.hasPixels}');
  }
  final copied = terminal.kittyImagePixels(1);
  print('kittyImagePixels(1)?.length: ${copied?.length}');
  print('kittyImagePixels(1) == sent: '
      '${copied != null && _listEquals(copied, pixels)}');

  final placements = terminal.kittyPlacements();
  print('kittyPlacements() count: ${placements.length}');
  for (final p in placements) {
    print('  placement: $p');
    final g = p.geometry;
    if (g != null) {
      print('    geometry: pixelWidth=${g.pixelWidth} pixelHeight=${g.pixelHeight} '
          'gridCols=${g.gridCols} gridRows=${g.gridRows} '
          'viewportCol=${g.viewportCol} viewportRow=${g.viewportRow} '
          'source=${g.sourceX},${g.sourceY} ${g.sourceWidth}x${g.sourceHeight} '
          'inViewport=${g.isInViewport}');
    }
  }

  print('');
  print('== render state ==');
  final state = RenderState()..update(terminal);
  final rendered = state.imagePlacements();
  print('RenderState.imagePlacements() count: ${rendered.length}');
  for (final r in rendered) {
    print('  rendered: protocol=${r.protocol} imageId=${r.imageId} '
        'layer=${r.layer} z=${r.z} '
        'viewportCol=${r.viewportCol} viewportRow=${r.viewportRow} '
        'gridCols=${r.gridCols} gridRows=${r.gridRows} '
        'pixelWidth=${r.pixelWidth} pixelHeight=${r.pixelHeight} '
        'source=${r.sourceX},${r.sourceY} ${r.sourceWidth}x${r.sourceHeight} '
        'kittyPlacementId=${r.kittyPlacementId} kittyKind=${r.kittyKind} '
        'imageGeneration=${r.imageGeneration}');
  }
  state.dispose();

  print('');
  print('pty replies: ${_escape(String.fromCharCodes(replies))} '
      '(${replies.length} bytes)');

  terminal.dispose();

  print('');
  print('== assertions ==');
  final ok = image != null &&
      image.id == 1 &&
      image.width == 2 &&
      image.height == 2 &&
      copied != null &&
      copied.length == 16 &&
      placements.isNotEmpty &&
      rendered.isNotEmpty;
  print('001 graphics-surface ${{true: 'PASS', false: 'FAIL'}[ok]}');
}

String _escape(String text) => text
    .replaceAll('\x1b', r'ESC')
    .replaceAll('\x07', r'BEL')
    .replaceAll('\r', r'\r')
    .replaceAll('\n', r'\n');

bool _listEquals(Uint8List a, List<int> b) {
  if (a.length != b.length) return false;
  for (var i = 0; i < a.length; i++) {
    if (a[i] != b[i]) return false;
  }
  return true;
}
