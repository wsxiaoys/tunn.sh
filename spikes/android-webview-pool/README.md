# Android WebView Keep-Alive Pool Spike

Throwaway spike probing whether Android `WebView` instances owned by Flutter `AndroidView` platform views can be detached into a native keep-alive pool and re-attached under a new platform-view id without reloading, how they behave when the sandboxed renderer is killed while pooled, how a native cap of 15 hidden views behaves under memory measurement, and which platform-view composition mode Flutter 3.50.2 actually instantiates.

## Layout

- `server.py` — stdlib `http.server` serving `/page/<slot>` with `Cache-Control: no-store` and a unique per-response JS token in `window.__PROBE_TOKEN__`; logs every request line and tracks per-path GET counts.
- `probe_app/` — standalone minimal Flutter app (stock `flutter` SDK only, zero third-party packages) mirroring `TunnBrowserWebView.kt` and `native_browser_view.dart` with a native `WebViewPool` and one `MethodChannel` (`sh.tunn.probe/webview_pool`).
- `driver.sh` — stages `server.py` and `probe_app/` onto `tinybox`, runs `flutter analyze` + `flutter build apk --debug`, boots AVD `tunn_api35` headless, installs and runs the selected probe(s), pulls the app result log + HTTP server log, and prints them.
- `verdict.md` — full raw evidence and per-probe verdicts (`VALIDATED | PARTIAL | INVALIDATED`).

## Running

```bash
# Default boot (AVD default RAM): runs Probes D, A (immediate + 65s idle), and B (adb root + SIGKILL renderer)
sh spikes/android-webview-pool/driver.sh --probe DAB --idle-sec 65

# Probe C (16 views, cap 15) with raised RAM via emulator -memory 4096
sh spikes/android-webview-pool/driver.sh --probe C --memory 4096
```

## Summary of Measurements

- **Host / SDK**: `tinybox`, Flutter `3.50.2` (Dart `3.14.2`, engine `243fd89367`), JDK `17.0.21.1`, AVD `tunn_api35` (`android-35`, `google_apis`, `x86_64`).
- **Emulator flags (Probes D, A, B)**:
  `-avd tunn_api35 -no-window -no-snapshot -no-audio -gpu swiftshader_indirect -no-boot-anim`
  (guest `MemTotal: 2531956 kB`)
- **Emulator flags (Probe C)**:
  `-avd tunn_api35 -no-window -no-snapshot -no-audio -gpu swiftshader_indirect -no-boot-anim -memory 4096`
  (raised RAM via `-memory 4096` CLI flag without modifying `~/.android/avd/tunn_api35.avd/config.ini`; guest `MemTotal: 4013928 kB`).
- **Probe D (Composition mode)**: **Texture-Layer Hybrid Composition (TLHC)**.
  - Flutter `AndroidView` calls `PlatformViewsService.initAndroidView(...)` → `TextureAndroidViewController`.
  - Runtime parent chain: `android.widget.FrameLayout` → `io.flutter.plugin.platform.PlatformViewWrapper` → `io.flutter.embedding.android.FlutterView` → `android.widget.FrameLayout` → `android.widget.LinearLayout` → `com.android.internal.policy.DecorView` → `android.view.ViewRootImpl`.
  - `PlatformViewFactory.create()` receives `android.content.MutableContextWrapper` (`MutableContextWrapper -> MainActivity -> ContextImpl`).
- **Probe A (Re-parent without reload)**:
  - Immediate re-attach (`viewId 0 -> 1`): `tokenBefore == tokenAfter == tok-probeA_immediate-2-f3ee270c`, server GET count = `1`.
  - 65s idle re-attach (`viewId 2 -> 3`): `tokenBefore == tokenAfter == tok-probeA_idle60s-3-f24a4930`, server GET count = `1`.
- **Probe B (Renderer-killed while pooled)**:
  - `adb root` succeeded (`restarting adbd as root`); `SIGKILL` of `com.google.android.webview:sandboxed_process0:...` (PID `4394`) left host app alive (PID `4341`).
  - `onRenderProcessGone` fired immediately while detached (`whileDetached=true didCrash=false priority=2`).
  - On re-attach (`viewId 0 -> 1`), `renderProcessGone=true` was readable on the Dart side and `evaluateJavascript("window.__PROBE_TOKEN__")` returned `raw=null` (no crash, no hang).
  - On-demand reload recreated the `WebView`, triggered a 2nd server GET, and returned fresh token `tok-probeB-5-62764221` (vs original `tok-probeB-4-1be42563`).
- **Probe C (Cap of 15 hidden views, 16 created & hidden)**:
  - `cap_0` was evicted and destroyed on hiding `cap_15`; `cap_1..cap_15` remained alive (`WebViews: 15` in `dumpsys meminfo`, `cap1TokenMatch=true`, `cap15TokenMatch=true`); HTTP server logged exactly 1 GET per path (`total_document_gets: 16`, `path_gets=1` for `/page/cap_0`..`/page/cap_15`, `am start -W` `Status: ok`).
  - App process `VmRSS`: `270,068 kB` baseline (`rssFileKb=127,164 kB`, zero WebViews created) → `347,556 kB` after 1st WebView (`+77,488 kB` total, including `+61,384 kB` file-backed one-time WebView/Chromium bootstrap to `rssFileKb=188,548 kB`) → `360,752 kB` at 15 views (`+13,196 kB` over 14 incremental views ≈ `~943 kB/view`) → `362,540 kB` after 16th view + eviction (`final_after_verify`: `359,484 kB`; `dumpsys meminfo`: `TOTAL PSS: 214,319 kB`, `TOTAL RSS: 359,904 kB`; separate sandboxed Chromium renderer RSS: `171,032 kB`).
