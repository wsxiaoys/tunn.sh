# 001 — graphics-surface (the discriminating question)

**Question:** Given `ghostty_dart` 0.1.1 on linux x64, when a Kitty graphics APC
(raw RGBA, `f=32,s=2,v=2,a=T`) is fed to a `VtTerminal`, then can the public API
give back the image (id/width/height/format), its pixels, the placement list,
and a drawable placement from `RenderState.imagePlacements()`?

This is the **discriminating** spike: Kitty graphics is the one capability that
narrows the candidate set to a single package (`ghostty_vte` has no graphics
types at all). If it fails, 002–004 do not matter.

## How

`bin/probe.dart` (`VtTerminal(cols: 80, rows: 24)`, cells sized 10×20 px so
placements resolve a geometry) feeds one APC:

```
ESC _ G a=T,f=32,s=2,v=2,i=1,q=2 ; <base64 of 16 bytes RGBA> ESC \
```

The filter `f=32` is raw RGBA, so no PNG decoder is needed
(`setVtPngDecoder` is deliberately left unset). Run:

```sh
export PATH=/opt/data/flutter-sdk/flutter/bin:$PATH PUB_CACHE=/opt/data/flutter-pub-cache
cd spikes/ghostty-vt && dart pub get && dart run 001-graphics-surface/bin/probe.dart
```

## Evidence — real stdout

```
== library ==
libghosttyVtVersion: 1.0.0
build info: VtBuildInfo(1.0.0, releaseFast, features: kittyGraphics, snapshot, formatter, selection, search, renderState, inputEncode, color, gridIntrospection, glyphProtocol)
supports(VtFeature.kittyGraphics): true

== before ==
kittyGraphicsGeneration: 0
kittyImage(1): null
kittyImagePixels(1): null
kittyPlacements(): []

== transmit ==
APC: ESC_Ga=T,f=32,s=2,v=2,i=1,q=2;/wAA/wD/AP8AAP////8A/w==ESC\

== after transmit ==
kittyGraphicsGeneration: 2
kittyImage(1): KittyImage(#1 2x2 rgba, generation 1)
  id: 1
  number: 0
  width: 2
  height: 2
  format: KittyImageFormat.rgba
  compression: KittyImageCompression.none
  pixelByteLength: 16
  generation: 1
  hasPixels: true
kittyImagePixels(1)?.length: 16
kittyImagePixels(1) == sent: true
kittyPlacements() count: 1
  placement: KittyPlacement(image #1, placement #0, z=0)
    geometry: pixelWidth=2 pixelHeight=2 gridCols=1 gridRows=1 viewportCol=0 viewportRow=0 source=0,0 2x2 inViewport=true

== render state ==
RenderState.imagePlacements() count: 1
  rendered: protocol=ImageProtocol.kitty imageId=1 layer=ImageLayer.aboveText z=0 viewportCol=0 viewportRow=0 gridCols=1 gridRows=1 pixelWidth=2 pixelHeight=2 source=0,0 2x2 kittyPlacementId=0 kittyKind=KittyPlacementKind.fixed imageGeneration=1

pty replies:  (0 bytes)

== assertions ==
001 graphics-surface PASS
```

Every value the acceptance asked for is present: `supports(kittyGraphics)` =
`true`, `kittyGraphicsGeneration` = `2`, the full `kittyImage(1)` description,
`kittyImagePixels(1)?.length` = **16** (and byte-equal to what was sent),
one `KittyPlacement` with a resolved `KittyPlacementGeometry`, and one
`RenderImagePlacement` (`protocol=kitty`, `layer=aboveText`,
`kittyKind=fixed`) that a renderer can draw directly.

## Notes / surprises

- The prebuilt native library downloaded by the build hook is **libghostty-vt
  1.0.0 `releaseFast`** (release `native-v1.0.0-r1`), not the 1.0.2 headers the
  Dart package was generated from. The version is observable at runtime via
  `libghosttyVtVersion`. The feature set includes `kittyGraphics`.
- A raw-RGBA APC needs no PNG decoder, so the one extra dependency
  (`setVtPngDecoder`) the card warned about is not on the path here. PNG images
  (`f=100`) are rejected without a decoder — a real program that sends PNG
  Kitty graphics would need one wired up.
- `a=T` (transmit-and-display) produced a placement automatically at (0,0);
  `images` and `placements` are two separate reads, exactly as the docs say.

## Verdict: VALIDATED

The public API returns the image, its pixels, its placements and a drawable
render-state placement for a raw-RGBA Kitty graphics APC on linux x64, with
real stdout as evidence. The core question is answered yes.

### What worked
- Feature probe, image description, byte-exact pixel copy, placement list with
  geometry, and the render-state placement list — all through public API.

### What didn't
- Nothing on this path. PNG-format graphics needs a decoder (not exercised).

### Surprises
- The downloaded engine is 1.0.0 while the Dart bindings target the 1.0.2
  headers; recorded for the pin discussion in the top-level README.

### Recommendation for the real build
- Wire `setVtPngDecoder` if PNG Kitty graphics must be supported, and cache
  textures by `(imageId, imageGeneration)` as the API docs prescribe.
- iOS is **unverified** here (spike is linux x64 only); treat "iOS unverified"
  as a known residual, not a blocker.
