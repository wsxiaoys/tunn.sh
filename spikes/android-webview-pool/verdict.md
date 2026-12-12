# Android WebView Keep-Alive Pool Spike — Verdict

## Summary Table

| Probe | Question | Verdict | Key Evidence |
|---|---|---|---|
| **A** | Re-parent without reload (immediate + ≥60s idle) under a NEW platform-view id | **VALIDATED** | Immediate (`viewId 0→1`): token `tok-probeA_immediate-2-f3ee270c` unchanged, server GETs=`1`. Idle 65s (`viewId 2→3`): token `tok-probeA_idle60s-3-f24a4930` unchanged, server GETs=`1`. |
| **B** | Sandboxed renderer killed (`SIGKILL`) while detached/pooled; detectable death + clean reload | **VALIDATED** | `adb root` + `kill -9` on `sandboxed_process0` fired `onRenderProcessGone(whileDetached=true, didCrash=false, priority=2)` immediately while pooled; host app survived; re-attach saw `renderProcessGone=true` and `evalValue=null`; on-demand recreate+reload produced fresh token `tok-probeB-5-62764221` (server GETs=`2`). |
| **C** | Native cap of 15 hidden views with 16 created/hidden; oldest evicted, RSS bounded | **VALIDATED** | With `-memory 4096` (`MemTotal: 4013928 kB`), `cap_0` was evicted & destroyed on hiding `cap_15`; `cap_1..cap_15` stayed alive (`dumpsys meminfo` `WebViews: 15`); server logged exactly 1 GET per path (`16` document GETs total); app `VmRSS` went `270,068 kB` → `347,556 kB` (1st WebView, `+77,488 kB` incl. `+61,384 kB` file-backed bootstrap) → `360,752 kB` at 15 views (`~943 kB/view` incremental) → `362,540 kB` post-eviction (`dumpsys` `TOTAL RSS: 359,904 kB`). |
| **D** | Actual Flutter platform-view composition mode for `AndroidView` | **VALIDATED** | **Texture-Layer Hybrid Composition (TLHC)**: `AndroidView` uses `TextureAndroidViewController`, attaches under `io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView`, and `PlatformViewFactory.create()` receives `android.content.MutableContextWrapper`. |

### Environment & Emulator Flags Used

- **Host**: `tinybox` (Flutter `3.50.2`, Dart `3.14.2`, JDK `17.0.21.1`, Android SDK `android-35`, AVD `tunn_api35` `google_apis` `x86_64`).
- **Build & static analysis**: `flutter analyze` on `probe_app/` reported `No issues found! (ran in 0.6s)`.
- **Emulator flags (Probes D, A, B)**:
  `/home/meng/opt/android-sdk/emulator/emulator -avd tunn_api35 -no-window -no-snapshot -no-audio -gpu swiftshader_indirect -no-boot-anim`
- **Emulator flags (Probe C)**:
  `/home/meng/opt/android-sdk/emulator/emulator -avd tunn_api35 -no-window -no-snapshot -no-audio -gpu swiftshader_indirect -no-boot-anim -memory 4096`
- **RAM method for Probe C**: Emulator CLI flag `-memory 4096` (left `~/.android/avd/tunn_api35.avd/config.ini` untouched; confirmed inside guest via `/proc/meminfo` `MemTotal: 4013928 kB`, `MemAvailable: 3003508 kB` vs `2531956 kB` default).

---

## Probe D — Composition Mode

Flutter 3.50.2 instantiates **Texture-Layer Hybrid Composition (TLHC)** for `AndroidView`:

1. **SDK source (`packages/flutter/lib/src/widgets/platform_view.dart:793`, `packages/flutter/lib/src/services/platform_views.dart:134-154`)**: `AndroidView` calls `PlatformViewsService.initAndroidView(...)`, which constructs `TextureAndroidViewController`.
2. **Runtime `ViewParent` hierarchy**: our `FrameLayout` container is attached directly under `io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> ...` (TLHC's texture-backed wrapper, not `FlutterMutatorView`).
3. **Runtime `Context` passed to `PlatformViewFactory.create()`**: `android.content.MutableContextWrapper` (`isMutableContextWrapper=true`, chain `android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl`).

### Raw Output (Probe D)

```text
EMULATOR_CMD: /home/meng/opt/android-sdk/emulator/emulator -avd tunn_api35 -no-window -no-snapshot -no-audio -gpu swiftshader_indirect -no-boot-anim
--- Waiting for emulator boot ---
--- Guest /proc/meminfo (MemTotal) ---
MemTotal:        2531956 kB
MemAvailable:    1693324 kB
--- Installing APK ---
Performing Streamed Install
Success

================ PROBE D ================
Starting: Intent { cmp=sh.tunn.probe.probe_app/.MainActivity (has extras) }
Status: ok
LaunchState: COLD
Activity: sh.tunn.probe.probe_app/.MainActivity
TotalTime: 5306
WaitTime: 5313
Complete
--- Probe D app result log ---
/sdcard/Android/data/sh.tunn.probe.probe_app/files/probe_results.log: 1 file pulled, 0 skipped. 1.3 MB/s (1291 bytes in 0.001s)
[2026-12-12T04:37:19.798Z] START probe=D server=http://10.0.2.2:8765 idleSec=65 cap=15
[2026-12-12T04:37:19.845Z] PROBE_D_START
[2026-12-12T04:37:20.494Z] create viewId=0 poolKey=probeD reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T04:37:21.092Z] attach viewId=0 poolKey=probeD containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T04:37:21.645Z] page_finished poolKey=probeD attachedViewId=0 count=1 url=http://10.0.2.2:8765/page/probeD
[2026-12-12T04:37:22.631Z] token poolKey=probeD status=ok raw="tok-probeD-1-06e87d1a" value=tok-probeD-1-06e87d1a
[2026-12-12T04:37:22.633Z] PROBE_D_RESULT viewId=0 loaded=true token=tok-probeD-1-06e87d1a
[2026-12-12T04:37:22.672Z] detach_window viewId=0 poolKey=probeD
[2026-12-12T04:37:22.674Z] dispose viewId=0 poolKey=probeD renderProcessGone=false
[2026-12-12T04:37:23.140Z] PROBE_D_END
[2026-12-12T04:37:23.141Z] DONE probe=D status=ok
```

## Verdict: VALIDATED

---

## Probe A — Re-Parent Without Reload (Discriminator)

Both pairs of signals (JS token equality AND HTTP server GET count = `1`) passed for both cycles:

- **Immediate re-attach** (`probeA_immediate`, `viewId 0 -> 1`, 1s detached):
  - Token before: `tok-probeA_immediate-2-f3ee270c`
  - Token after: `tok-probeA_immediate-2-f3ee270c` (`tokenEqual=true`)
  - HTTP server GET count for `/page/probeA_immediate`: **`1`**
- **Idle ≥60s re-attach** (`probeA_idle60s`, `viewId 2 -> 3`, 65s detached):
  - Token before: `tok-probeA_idle60s-3-f24a4930`
  - Token after: `tok-probeA_idle60s-3-f24a4930` (`tokenEqual=true`)
  - HTTP server GET count for `/page/probeA_idle60s`: **`1`**

### Raw Output (Probe A + HTTP Server Log)

```text
================ PROBE A ================
Starting: Intent { cmp=sh.tunn.probe.probe_app/.MainActivity (has extras) }
Status: ok
LaunchState: COLD
Activity: sh.tunn.probe.probe_app/.MainActivity
TotalTime: 2185
WaitTime: 2189
Complete
--- Probe A app result log ---
/sdcard/Android/data/sh.tunn.probe.probe_app/files/probe_results.log: 1 file pulled, 0 skipped. 3.7 MB/s (5178 bytes in 0.001s)
[2026-12-12T04:37:25.536Z] START probe=A server=http://10.0.2.2:8765 idleSec=65 cap=15
[2026-12-12T04:37:25.547Z] PROBE_A_START idleSec=65
[2026-12-12T04:37:25.999Z] create viewId=0 poolKey=probeA_immediate reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T04:37:26.577Z] attach viewId=0 poolKey=probeA_immediate containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T04:37:27.012Z] page_finished poolKey=probeA_immediate attachedViewId=0 count=1 url=http://10.0.2.2:8765/page/probeA_immediate
[2026-12-12T04:37:27.312Z] token poolKey=probeA_immediate status=ok raw="tok-probeA_immediate-2-f3ee270c" value=tok-probeA_immediate-2-f3ee270c
[2026-12-12T04:37:27.314Z] PROBE_A_BEFORE label=immediate poolKey=probeA_immediate viewId=0 loaded=true token=tok-probeA_immediate-2-f3ee270c
[2026-12-12T04:37:27.350Z] detach_window viewId=0 poolKey=probeA_immediate
[2026-12-12T04:37:27.352Z] dispose viewId=0 poolKey=probeA_immediate renderProcessGone=false
[2026-12-12T04:37:27.816Z] PROBE_A_DETACHED label=immediate poolKey=probeA_immediate sleepingSec=1
[2026-12-12T04:37:28.825Z] create viewId=1 poolKey=probeA_immediate reused=true contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T04:37:28.831Z] attach viewId=1 poolKey=probeA_immediate containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T04:37:30.836Z] token poolKey=probeA_immediate status=ok raw="tok-probeA_immediate-2-f3ee270c" value=tok-probeA_immediate-2-f3ee270c
[2026-12-12T04:37:30.838Z] PROBE_A_RESULT label=immediate poolKey=probeA_immediate viewIdBefore=0 viewIdAfter=1 newViewId=true tokenBefore=tok-probeA_immediate-2-f3ee270c tokenAfter=tok-probeA_immediate-2-f3ee270c tokenEqual=true pageFinishedCount=1
[2026-12-12T04:37:30.859Z] detach_window viewId=1 poolKey=probeA_immediate
[2026-12-12T04:37:30.860Z] dispose viewId=1 poolKey=probeA_immediate renderProcessGone=false
[2026-12-12T04:37:31.360Z] create viewId=2 poolKey=probeA_idle60s reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T04:37:31.384Z] attach viewId=2 poolKey=probeA_idle60s containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T04:37:31.594Z] page_finished poolKey=probeA_idle60s attachedViewId=2 count=1 url=http://10.0.2.2:8765/page/probeA_idle60s
[2026-12-12T04:37:31.711Z] token poolKey=probeA_idle60s status=ok raw="tok-probeA_idle60s-3-f24a4930" value=tok-probeA_idle60s-3-f24a4930
[2026-12-12T04:37:31.713Z] PROBE_A_BEFORE label=idle_65s poolKey=probeA_idle60s viewId=2 loaded=true token=tok-probeA_idle60s-3-f24a4930
[2026-12-12T04:37:31.727Z] detach_window viewId=2 poolKey=probeA_idle60s
[2026-12-12T04:37:31.729Z] dispose viewId=2 poolKey=probeA_idle60s renderProcessGone=false
[2026-12-12T04:37:32.217Z] PROBE_A_DETACHED label=idle_65s poolKey=probeA_idle60s sleepingSec=65
[2026-12-12T04:38:37.227Z] create viewId=3 poolKey=probeA_idle60s reused=true contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T04:38:37.233Z] attach viewId=3 poolKey=probeA_idle60s containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T04:38:39.239Z] token poolKey=probeA_idle60s status=ok raw="tok-probeA_idle60s-3-f24a4930" value=tok-probeA_idle60s-3-f24a4930
[2026-12-12T04:38:39.241Z] PROBE_A_RESULT label=idle_65s poolKey=probeA_idle60s viewIdBefore=2 viewIdAfter=3 newViewId=true tokenBefore=tok-probeA_idle60s-3-f24a4930 tokenAfter=tok-probeA_idle60s-3-f24a4930 tokenEqual=true pageFinishedCount=1
[2026-12-12T04:38:39.260Z] detach_window viewId=3 poolKey=probeA_idle60s
[2026-12-12T04:38:39.261Z] dispose viewId=3 poolKey=probeA_idle60s renderProcessGone=false
[2026-12-12T04:38:39.744Z] PROBE_A_END
[2026-12-12T04:38:39.745Z] DONE probe=A status=ok

================ HTTP SERVER REQUEST LOG (Probes D, A, B run) ================
[2026-12-12T04:37:21.838428Z] GET /page/probeD seq=1 path_gets=1 token=tok-probeD-1-06e87d1a
[2026-12-12T04:37:22.296502Z] GET /favicon.ico status=404
[2026-12-12T04:37:27.278692Z] GET /page/probeA_immediate seq=2 path_gets=1 token=tok-probeA_immediate-2-f3ee270c
[2026-12-12T04:37:27.659282Z] GET /favicon.ico status=404
[2026-12-12T04:37:32.026130Z] GET /page/probeA_idle60s seq=3 path_gets=1 token=tok-probeA_idle60s-3-f24a4930
[2026-12-12T04:37:32.228836Z] GET /favicon.ico status=404
[2026-12-12T04:38:42.584844Z] GET /page/probeB seq=4 path_gets=1 token=tok-probeB-4-1be42563
[2026-12-12T04:38:42.838387Z] GET /favicon.ico status=404
[2026-12-12T04:38:49.684553Z] GET /page/probeB seq=5 path_gets=2 token=tok-probeB-5-62764221
[2026-12-12T04:38:50.206773Z] GET /favicon.ico status=404
================ HTTP SERVER STATS ================
{
  "total_document_gets": 5,
  "path_counts": {
    "/page/probeD": 1,
    "/page/probeA_immediate": 1,
    "/page/probeA_idle60s": 1,
    "/page/probeB": 2
  }
}
```

## Verdict: VALIDATED

---

## Probe B — Renderer-Killed While Pooled

Observed behavior: **detectable death (not a silent blank view, not a host crash)**.

- `adb root` worked on `tunn_api35` (`restarting adbd as root`).
- While `probeB` was detached/pooled, `SIGKILL` (`kill -9`) terminated `com.google.android.webview:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:0` (PID `4394`, plus idle PID `2527`).
- The host app process (`sh.tunn.probe.probe_app`, PID `4341`) stayed alive because `WebViewClient.onRenderProcessGone` returned `true`.
- **`onRenderProcessGone` fired immediately while the `WebView` was detached**: `render_process_gone poolKey=probeB attachedViewId=null whileDetached=true didCrash=false priority=2`.
- On re-attach under a new platform-view id (`viewId 0 -> 1`), the death was immediately identifiable on the Dart side (`renderProcessGone=true`). Calling `evaluateJavascript("window.__PROBE_TOKEN__")` on the dead `WebView` before reload returned `status=ok raw=null value=null` (confirming the dead view would be blank if not recovered).
- Explicit on-demand reload (`recreate_after_death`: destroy dead `WebView`, create fresh `WebView` in the active container, `loadUrl`) succeeded cleanly: server logged a 2nd GET (`GET /page/probeB seq=5 path_gets=2`), `page_finished` fired (`count=2`), and `evaluateJavascript` returned fresh token `tok-probeB-5-62764221` (vs original `tok-probeB-4-1be42563`).

### Raw Output (Probe B)

```text
================ PROBE B ================
Starting: Intent { cmp=sh.tunn.probe.probe_app/.MainActivity (has extras) }
Status: ok
LaunchState: COLD
Activity: sh.tunn.probe.probe_app/.MainActivity
TotalTime: 1693
WaitTime: 1694
Complete
--- Waiting for Probe B READY_FOR_RENDERER_KILL ---
--- Running adb root to kill sandboxed WebView renderer ---
restarting adbd as root
--- Processes BEFORE renderer kill ---
webview_zygote 885   382   33323332  63924 do_sys_poll         0 S webview_zygote
u0_a151       2454   382   15901908  91088 do_epoll_wait       0 S com.google.android.webview:webview_service
u0_i9000      2527   885   32870020  98084 do_epoll_wait       0 S com.google.android.webview:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:0
u0_a151       2677   382   33079084 107064 do_freezer_trap     0 S com.google.android.webview:webview_apk
u0_a210       4341   382   41775020 327096 do_epoll_wait       0 S sh.tunn.probe.probe_app
u0_i9003      4394   885  245527340 134432 do_epoll_wait       0 S com.google.android.webview:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:0
RENDERER_PIDS_TO_KILL: 2527
4394
Killing renderer PID 2527 with SIGKILL
Killing renderer PID 4394 with SIGKILL
--- Processes AFTER renderer kill ---
webview_zygote 885   382   33323332  63924 do_sys_poll         0 S webview_zygote
u0_a151       2454   382   15901908  91088 do_epoll_wait       0 S com.google.android.webview:webview_service
u0_a151       2677   382   33079084 107064 do_freezer_trap     0 S com.google.android.webview:webview_apk
u0_a210       4341   382   41770492 327828 do_epoll_wait       0 S sh.tunn.probe.probe_app
--- Signaling Probe B to resume (touch resume_b) ---
--- Probe B app result log ---
/sdcard/Android/data/sh.tunn.probe.probe_app/files/probe_results.log: 1 file pulled, 0 skipped. 2.5 MB/s (3225 bytes in 0.001s)
[2026-12-12T04:38:41.651Z] START probe=B server=http://10.0.2.2:8765 idleSec=65 cap=15
[2026-12-12T04:38:41.657Z] PROBE_B_START
[2026-12-12T04:38:41.722Z] create viewId=0 poolKey=probeB reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T04:38:41.910Z] attach viewId=0 poolKey=probeB containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T04:38:42.194Z] page_finished poolKey=probeB attachedViewId=0 count=1 url=http://10.0.2.2:8765/page/probeB
[2026-12-12T04:38:42.567Z] token poolKey=probeB status=ok raw="tok-probeB-4-1be42563" value=tok-probeB-4-1be42563
[2026-12-12T04:38:42.569Z] PROBE_B_LOADED poolKey=probeB viewId=0 loaded=true token=tok-probeB-4-1be42563
[2026-12-12T04:38:42.583Z] detach_window viewId=0 poolKey=probeB
[2026-12-12T04:38:42.584Z] dispose viewId=0 poolKey=probeB renderProcessGone=false
[2026-12-12T04:38:43.071Z] READY_FOR_RENDERER_KILL poolKey=probeB
[2026-12-12T04:38:45.584Z] render_process_gone poolKey=probeB attachedViewId=null whileDetached=true didCrash=false priority=2
[2026-12-12T04:38:47.868Z] PROBE_B_RESUMED triggered=true
[2026-12-12T04:38:47.871Z] PROBE_B_STATE_BEFORE_REATTACH poolKey=probeB renderProcessGone=true whileDetached=true didCrash=false priority=2
[2026-12-12T04:38:47.877Z] create viewId=1 poolKey=probeB reused=true contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T04:38:47.883Z] attach viewId=1 poolKey=probeB containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T04:38:49.020Z] token poolKey=probeB status=ok raw=null value=null
[2026-12-12T04:38:49.022Z] PROBE_B_AFTER_REATTACH poolKey=probeB viewIdBefore=0 viewIdAfter=1 renderProcessGone=true didCrash=false evalStatus=ok evalValue=null
[2026-12-12T04:38:49.042Z] reload poolKey=probeB mode=recreate_after_death url=http://10.0.2.2:8765/page/probeB
[2026-12-12T04:38:49.573Z] page_finished poolKey=probeB attachedViewId=1 count=2 url=http://10.0.2.2:8765/page/probeB
[2026-12-12T04:38:49.692Z] token poolKey=probeB status=ok raw="tok-probeB-5-62764221" value=tok-probeB-5-62764221
[2026-12-12T04:38:49.693Z] PROBE_B_RELOAD_RESULT poolKey=probeB reloadOk=true reloaded=true evalStatus=ok tokenBefore=tok-probeB-4-1be42563 tokenAfterReload=tok-probeB-5-62764221 freshToken=true
[2026-12-12T04:38:49.712Z] detach_window viewId=1 poolKey=probeB
[2026-12-12T04:38:49.713Z] dispose viewId=1 poolKey=probeB renderProcessGone=false
[2026-12-12T04:38:50.196Z] PROBE_B_END
[2026-12-12T04:38:50.197Z] DONE probe=B status=ok
```

## Verdict: VALIDATED

---

## Probe C — Native Cap of 15 Hidden Views (16 Created & Hidden)

- **RAM method**: Emulator `-memory 4096` CLI flag (`MemTotal: 4013928 kB`, `MemAvailable: 3003508 kB`; `~/.android/avd/tunn_api35.avd/config.ini` untouched).
- **Eviction**: Creating and hiding `cap_0..cap_15` in order with `cap=15` evicted and destroyed `cap_0` (`evict poolKey=cap_0 reason=cap cap=15 remainingHidden=15 totalEntries=15`), leaving `cap_1..cap_15` alive (`cap0Exists=false cap0Destroyed=true`, `cap1TokenMatch=true`, `cap15TokenMatch=true`). Android's own `dumpsys meminfo` Objects section independently confirmed `WebViews: 15`.
- **Clean launch & HTTP server counts**: `am start -W` returned `Status: ok` (`LaunchState: COLD`, `TotalTime: 11058`), and the HTTP server recorded exactly 16 document GETs — one per path (`/page/cap_0` `seq=1` … `/page/cap_15` `seq=16`, `path_gets=1` each, `total_document_gets: 16`) with no document GET before `START probe=C`.
- **App process RSS progression** (`/proc/self/status` `VmRSS`):
  - Baseline (0 WebViews, `rssFileKb=127,164 kB`): `270,068 kB`
  - After hiding `cap_0` (1 WebView, `rssFileKb=188,548 kB`): `347,556 kB` (`+77,488 kB` total, including `+61,384 kB` file-backed one-time WebView/Chromium bootstrap)
  - After hiding `cap_14` (15 WebViews): `360,752 kB` (`+90,684 kB` vs baseline; `+13,196 kB` over 14 incremental views ≈ **`~943 kB/view`** average)
  - After hiding `cap_15` (evicting `cap_0`, 15 WebViews): `362,540 kB` (`final_after_verify`: `359,484 kB`)
  - End-of-run `dumpsys meminfo sh.tunn.probe.probe_app`: `TOTAL PSS: 214,319 kB`, `TOTAL RSS: 359,904 kB`, `WebViews: 15`.
  - End-of-run `/proc/2476/status`: `VmRSS: 359,884 kB`, `RssAnon: 153,288 kB`, `RssFile: 189,316 kB`, `RssShmem: 17,280 kB`.
  - Shared sandboxed Chromium renderer (`PID 2808`, `com.google.android.webview:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:0`): `171,032 kB` RSS.

### Raw Output (Probe C)

```text
--- server.py listening on 0.0.0.0:8765 (pid=3623653) ---
EMULATOR_CMD: /home/meng/opt/android-sdk/emulator/emulator -avd tunn_api35 -no-window -no-snapshot -no-audio -gpu swiftshader_indirect -no-boot-anim -memory 4096
--- Waiting for emulator boot ---
--- Guest /proc/meminfo (MemTotal) ---
MemTotal:        4013928 kB
MemAvailable:    3003508 kB
--- Installing APK ---
Performing Streamed Install
Success

================ PROBE C ================
Starting: Intent { cmp=sh.tunn.probe.probe_app/.MainActivity (has extras) }
Status: ok
LaunchState: COLD
Activity: sh.tunn.probe.probe_app/.MainActivity
TotalTime: 11058
WaitTime: 11060
Complete
--- Probe C: dumpsys meminfo sh.tunn.probe.probe_app ---
Applications Memory Usage (in Kilobytes):
Uptime: 94183 Realtime: 94183

** MEMINFO in pid 2476 [sh.tunn.probe.probe_app] **
                   Pss  Private  Private     Swap      Rss     Heap     Heap     Heap
                 Total    Dirty    Clean    Dirty    Total     Size    Alloc     Free
                ------   ------   ------   ------   ------   ------   ------   ------
  Native Heap    31202    31148        0        0    35188    52144    42917     4474
  Dalvik Heap     2205     2088        0        0     9780     6749     3375     3374
 Dalvik Other     7440     2312        0        0    13196                           
        Stack     1452     1452        0        0     1460                           
       Ashmem      339      224        0        0     1036                           
    Other dev       17        0       16        0      332                           
     .so mmap     2238      276       72        0    36864                           
    .jar mmap     2141        0       68        0    43264                           
    .apk mmap    49704     1044    32648        0    71328                           
    .ttf mmap     9956        0     9792        0    10380                           
    .dex mmap       62        4        0        0     1032                           
    .oat mmap       22        0        0        0     1468                           
    .art mmap     8314     7964        0        0    29532                           
   Other mmap    31975    23272     4932        0    36956                           
      Unknown    67252    67248        0        0    68088                           
        TOTAL   214319   137032    47528        0   359904    58893    46292     7848
 
 App Summary
                       Pss(KB)                        Rss(KB)
                        ------                         ------
           Java Heap:    10052                          39312
         Native Heap:    31148                          35188
                Code:    44056                         174736
               Stack:     1452                           1460
            Graphics:        0                              0
       Private Other:    97852
              System:    29759
             Unknown:                                  109208
 
           TOTAL PSS:   214319            TOTAL RSS:   359904      TOTAL SWAP (KB):        0
 
 Objects
               Views:       21         ViewRootImpl:        1
         AppContexts:        6           Activities:        1
              Assets:       25        AssetManagers:        0
       Local Binders:       40        Proxy Binders:       67
       Parcel memory:       12         Parcel count:       48
    Death Recipients:        2             WebViews:       15
 
 SQL
         MEMORY_USED:        0
  PAGECACHE_OVERFLOW:        0          MALLOC_SIZE:        0
 
--- Probe C: /proc/<pid>/status (VmRSS/VmSize/RssAnon/RssFile) ---
APP_PID=2476
Name:	probe.probe_app
Pid:	2476
VmSize:	41273636 kB
VmRSS:	  359884 kB
RssAnon:	  153288 kB
RssFile:	  189316 kB
RssShmem:	   17280 kB
--- Probe C: WebView/app processes ---
 2476 359884 41273636 sh.tunn.probe.probe_app
 2808 171032 245408736 com.google.android.webview:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:0
/sdcard/Android/data/sh.tunn.probe.probe_app/files/probe_results.log: 1 file pulled, 0 skipped. 15.1 MB/s (20935 bytes in 0.001s)
--- Probe C app result log ---
[2026-12-12T05:16:42.601Z] START probe=C server=http://10.0.2.2:8765 idleSec=65 cap=15
[2026-12-12T05:16:42.607Z] PROBE_C_START cap=15 totalViews=16
[2026-12-12T05:16:42.619Z] rss label=baseline_before_views vmRssKb=270068 rssAnonKb=132408 rssFileKb=127164 vmSizeKb=24835312 poolEntries=0 hiddenCount=0
[2026-12-12T05:16:44.660Z] create viewId=0 poolKey=cap_0 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:16:46.626Z] attach viewId=0 poolKey=cap_0 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:16:47.986Z] page_finished poolKey=cap_0 attachedViewId=0 count=1 url=http://10.0.2.2:8765/page/cap_0
[2026-12-12T05:16:49.587Z] token poolKey=cap_0 status=ok raw="tok-cap_0-1-c385b604" value=tok-cap_0-1-c385b604
[2026-12-12T05:16:49.588Z] PROBE_C_CREATED idx=0 poolKey=cap_0 loaded=true token=tok-cap_0-1-c385b604
[2026-12-12T05:16:49.613Z] detach_window viewId=0 poolKey=cap_0
[2026-12-12T05:16:49.614Z] dispose viewId=0 poolKey=cap_0 renderProcessGone=false
[2026-12-12T05:16:50.100Z] rss label=after_hide_0 vmRssKb=347556 rssAnonKb=143008 rssFileKb=188548 vmSizeKb=41275756 poolEntries=1 hiddenCount=1
[2026-12-12T05:16:50.117Z] create viewId=1 poolKey=cap_1 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:16:50.200Z] attach viewId=1 poolKey=cap_1 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:16:50.502Z] page_finished poolKey=cap_1 attachedViewId=1 count=1 url=http://10.0.2.2:8765/page/cap_1
[2026-12-12T05:16:50.666Z] token poolKey=cap_1 status=ok raw="tok-cap_1-2-f2601fa7" value=tok-cap_1-2-f2601fa7
[2026-12-12T05:16:50.667Z] PROBE_C_CREATED idx=1 poolKey=cap_1 loaded=true token=tok-cap_1-2-f2601fa7
[2026-12-12T05:16:50.708Z] detach_window viewId=1 poolKey=cap_1
[2026-12-12T05:16:50.708Z] dispose viewId=1 poolKey=cap_1 renderProcessGone=false
[2026-12-12T05:16:51.170Z] rss label=after_hide_1 vmRssKb=348816 rssAnonKb=144012 rssFileKb=188548 vmSizeKb=41275784 poolEntries=2 hiddenCount=2
[2026-12-12T05:16:51.185Z] create viewId=2 poolKey=cap_2 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:16:51.205Z] attach viewId=2 poolKey=cap_2 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:16:51.876Z] page_finished poolKey=cap_2 attachedViewId=2 count=1 url=http://10.0.2.2:8765/page/cap_2
[2026-12-12T05:16:52.030Z] token poolKey=cap_2 status=ok raw="tok-cap_2-3-7818c6c5" value=tok-cap_2-3-7818c6c5
[2026-12-12T05:16:52.030Z] PROBE_C_CREATED idx=2 poolKey=cap_2 loaded=true token=tok-cap_2-3-7818c6c5
[2026-12-12T05:16:52.041Z] detach_window viewId=2 poolKey=cap_2
[2026-12-12T05:16:52.041Z] dispose viewId=2 poolKey=cap_2 renderProcessGone=false
[2026-12-12T05:16:52.534Z] rss label=after_hide_2 vmRssKb=350056 rssAnonKb=145252 rssFileKb=188548 vmSizeKb=41273572 poolEntries=3 hiddenCount=3
[2026-12-12T05:16:52.550Z] create viewId=3 poolKey=cap_3 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:16:52.600Z] attach viewId=3 poolKey=cap_3 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:16:53.315Z] page_finished poolKey=cap_3 attachedViewId=3 count=1 url=http://10.0.2.2:8765/page/cap_3
[2026-12-12T05:16:53.322Z] token poolKey=cap_3 status=ok raw="tok-cap_3-4-8b546dd7" value=tok-cap_3-4-8b546dd7
[2026-12-12T05:16:53.323Z] PROBE_C_CREATED idx=3 poolKey=cap_3 loaded=true token=tok-cap_3-4-8b546dd7
[2026-12-12T05:16:53.334Z] detach_window viewId=3 poolKey=cap_3
[2026-12-12T05:16:53.338Z] dispose viewId=3 poolKey=cap_3 renderProcessGone=false
[2026-12-12T05:16:53.828Z] rss label=after_hide_3 vmRssKb=350848 rssAnonKb=145916 rssFileKb=188548 vmSizeKb=41273600 poolEntries=4 hiddenCount=4
[2026-12-12T05:16:54.819Z] create viewId=4 poolKey=cap_4 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:16:54.842Z] attach viewId=4 poolKey=cap_4 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:16:55.473Z] page_finished poolKey=cap_4 attachedViewId=4 count=1 url=http://10.0.2.2:8765/page/cap_4
[2026-12-12T05:16:55.477Z] token poolKey=cap_4 status=ok raw="tok-cap_4-5-4ecc19cd" value=tok-cap_4-5-4ecc19cd
[2026-12-12T05:16:55.479Z] PROBE_C_CREATED idx=4 poolKey=cap_4 loaded=true token=tok-cap_4-5-4ecc19cd
[2026-12-12T05:16:55.485Z] detach_window viewId=4 poolKey=cap_4
[2026-12-12T05:16:55.486Z] dispose viewId=4 poolKey=cap_4 renderProcessGone=false
[2026-12-12T05:16:55.983Z] rss label=after_hide_4 vmRssKb=352384 rssAnonKb=147068 rssFileKb=188676 vmSizeKb=41273628 poolEntries=5 hiddenCount=5
[2026-12-12T05:16:56.002Z] create viewId=5 poolKey=cap_5 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:16:56.022Z] attach viewId=5 poolKey=cap_5 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:16:56.279Z] page_finished poolKey=cap_5 attachedViewId=5 count=1 url=http://10.0.2.2:8765/page/cap_5
[2026-12-12T05:16:56.366Z] token poolKey=cap_5 status=ok raw="tok-cap_5-6-e911c026" value=tok-cap_5-6-e911c026
[2026-12-12T05:16:56.368Z] PROBE_C_CREATED idx=5 poolKey=cap_5 loaded=true token=tok-cap_5-6-e911c026
[2026-12-12T05:16:56.384Z] detach_window viewId=5 poolKey=cap_5
[2026-12-12T05:16:56.386Z] dispose viewId=5 poolKey=cap_5 renderProcessGone=false
[2026-12-12T05:16:56.872Z] rss label=after_hide_5 vmRssKb=353792 rssAnonKb=148476 rssFileKb=188676 vmSizeKb=41274776 poolEntries=6 hiddenCount=6
[2026-12-12T05:16:56.885Z] create viewId=6 poolKey=cap_6 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:16:56.905Z] attach viewId=6 poolKey=cap_6 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:16:57.002Z] page_finished poolKey=cap_6 attachedViewId=6 count=1 url=http://10.0.2.2:8765/page/cap_6
[2026-12-12T05:16:57.120Z] token poolKey=cap_6 status=ok raw="tok-cap_6-7-afcbef2f" value=tok-cap_6-7-afcbef2f
[2026-12-12T05:16:57.121Z] PROBE_C_CREATED idx=6 poolKey=cap_6 loaded=true token=tok-cap_6-7-afcbef2f
[2026-12-12T05:16:57.134Z] detach_window viewId=6 poolKey=cap_6
[2026-12-12T05:16:57.134Z] dispose viewId=6 poolKey=cap_6 renderProcessGone=false
[2026-12-12T05:16:57.624Z] rss label=after_hide_6 vmRssKb=352168 rssAnonKb=146724 rssFileKb=188676 vmSizeKb=41274644 poolEntries=7 hiddenCount=7
[2026-12-12T05:16:57.636Z] create viewId=7 poolKey=cap_7 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:16:57.653Z] attach viewId=7 poolKey=cap_7 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:16:57.758Z] page_finished poolKey=cap_7 attachedViewId=7 count=1 url=http://10.0.2.2:8765/page/cap_7
[2026-12-12T05:16:57.865Z] token poolKey=cap_7 status=ok raw="tok-cap_7-8-8328747b" value=tok-cap_7-8-8328747b
[2026-12-12T05:16:57.866Z] PROBE_C_CREATED idx=7 poolKey=cap_7 loaded=true token=tok-cap_7-8-8328747b
[2026-12-12T05:16:57.903Z] detach_window viewId=7 poolKey=cap_7
[2026-12-12T05:16:57.905Z] dispose viewId=7 poolKey=cap_7 renderProcessGone=false
[2026-12-12T05:16:58.369Z] rss label=after_hide_7 vmRssKb=353448 rssAnonKb=147876 rssFileKb=188676 vmSizeKb=41273536 poolEntries=8 hiddenCount=8
[2026-12-12T05:16:58.385Z] create viewId=8 poolKey=cap_8 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:16:58.404Z] attach viewId=8 poolKey=cap_8 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:16:58.474Z] page_finished poolKey=cap_8 attachedViewId=8 count=1 url=http://10.0.2.2:8765/page/cap_8
[2026-12-12T05:16:58.590Z] token poolKey=cap_8 status=ok raw="tok-cap_8-9-ab0fb2b8" value=tok-cap_8-9-ab0fb2b8
[2026-12-12T05:16:58.592Z] PROBE_C_CREATED idx=8 poolKey=cap_8 loaded=true token=tok-cap_8-9-ab0fb2b8
[2026-12-12T05:16:58.600Z] detach_window viewId=8 poolKey=cap_8
[2026-12-12T05:16:58.601Z] dispose viewId=8 poolKey=cap_8 renderProcessGone=false
[2026-12-12T05:16:59.096Z] rss label=after_hide_8 vmRssKb=354472 rssAnonKb=148644 rssFileKb=188676 vmSizeKb=41273564 poolEntries=9 hiddenCount=9
[2026-12-12T05:16:59.102Z] create viewId=9 poolKey=cap_9 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:16:59.122Z] attach viewId=9 poolKey=cap_9 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:16:59.222Z] page_finished poolKey=cap_9 attachedViewId=9 count=1 url=http://10.0.2.2:8765/page/cap_9
[2026-12-12T05:16:59.327Z] token poolKey=cap_9 status=ok raw="tok-cap_9-10-ae7c4dc3" value=tok-cap_9-10-ae7c4dc3
[2026-12-12T05:16:59.329Z] PROBE_C_CREATED idx=9 poolKey=cap_9 loaded=true token=tok-cap_9-10-ae7c4dc3
[2026-12-12T05:16:59.335Z] detach_window viewId=9 poolKey=cap_9
[2026-12-12T05:16:59.336Z] dispose viewId=9 poolKey=cap_9 renderProcessGone=false
[2026-12-12T05:16:59.832Z] rss label=after_hide_9 vmRssKb=355412 rssAnonKb=149584 rssFileKb=188676 vmSizeKb=41273656 poolEntries=10 hiddenCount=10
[2026-12-12T05:16:59.852Z] create viewId=10 poolKey=cap_10 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:16:59.869Z] attach viewId=10 poolKey=cap_10 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:17:00.392Z] page_finished poolKey=cap_10 attachedViewId=10 count=1 url=http://10.0.2.2:8765/page/cap_10
[2026-12-12T05:17:00.509Z] token poolKey=cap_10 status=ok raw="tok-cap_10-11-8a785c64" value=tok-cap_10-11-8a785c64
[2026-12-12T05:17:00.511Z] PROBE_C_CREATED idx=10 poolKey=cap_10 loaded=true token=tok-cap_10-11-8a785c64
[2026-12-12T05:17:00.518Z] detach_window viewId=10 poolKey=cap_10
[2026-12-12T05:17:00.520Z] dispose viewId=10 poolKey=cap_10 renderProcessGone=false
[2026-12-12T05:17:01.015Z] rss label=after_hide_10 vmRssKb=357076 rssAnonKb=151248 rssFileKb=188676 vmSizeKb=41273684 poolEntries=11 hiddenCount=11
[2026-12-12T05:17:01.035Z] create viewId=11 poolKey=cap_11 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:17:01.054Z] attach viewId=11 poolKey=cap_11 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:17:01.576Z] page_finished poolKey=cap_11 attachedViewId=11 count=1 url=http://10.0.2.2:8765/page/cap_11
[2026-12-12T05:17:01.668Z] token poolKey=cap_11 status=ok raw="tok-cap_11-12-c973d4b8" value=tok-cap_11-12-c973d4b8
[2026-12-12T05:17:01.671Z] PROBE_C_CREATED idx=11 poolKey=cap_11 loaded=true token=tok-cap_11-12-c973d4b8
[2026-12-12T05:17:01.685Z] detach_window viewId=11 poolKey=cap_11
[2026-12-12T05:17:01.686Z] dispose viewId=11 poolKey=cap_11 renderProcessGone=false
[2026-12-12T05:17:02.175Z] rss label=after_hide_11 vmRssKb=358092 rssAnonKb=152264 rssFileKb=188676 vmSizeKb=41273712 poolEntries=12 hiddenCount=12
[2026-12-12T05:17:02.185Z] create viewId=12 poolKey=cap_12 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:17:02.205Z] attach viewId=12 poolKey=cap_12 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:17:02.726Z] page_finished poolKey=cap_12 attachedViewId=12 count=1 url=http://10.0.2.2:8765/page/cap_12
[2026-12-12T05:17:02.845Z] token poolKey=cap_12 status=ok raw="tok-cap_12-13-500150cd" value=tok-cap_12-13-500150cd
[2026-12-12T05:17:02.847Z] PROBE_C_CREATED idx=12 poolKey=cap_12 loaded=true token=tok-cap_12-13-500150cd
[2026-12-12T05:17:02.852Z] detach_window viewId=12 poolKey=cap_12
[2026-12-12T05:17:02.853Z] dispose viewId=12 poolKey=cap_12 renderProcessGone=false
[2026-12-12T05:17:03.350Z] rss label=after_hide_12 vmRssKb=358720 rssAnonKb=152892 rssFileKb=188676 vmSizeKb=41273740 poolEntries=13 hiddenCount=13
[2026-12-12T05:17:03.369Z] create viewId=13 poolKey=cap_13 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:17:03.386Z] attach viewId=13 poolKey=cap_13 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:17:03.907Z] page_finished poolKey=cap_13 attachedViewId=13 count=1 url=http://10.0.2.2:8765/page/cap_13
[2026-12-12T05:17:04.026Z] token poolKey=cap_13 status=ok raw="tok-cap_13-14-e560c167" value=tok-cap_13-14-e560c167
[2026-12-12T05:17:04.028Z] PROBE_C_CREATED idx=13 poolKey=cap_13 loaded=true token=tok-cap_13-14-e560c167
[2026-12-12T05:17:04.036Z] detach_window viewId=13 poolKey=cap_13
[2026-12-12T05:17:04.037Z] dispose viewId=13 poolKey=cap_13 renderProcessGone=false
[2026-12-12T05:17:04.531Z] rss label=after_hide_13 vmRssKb=359856 rssAnonKb=153900 rssFileKb=188676 vmSizeKb=41273768 poolEntries=14 hiddenCount=14
[2026-12-12T05:17:04.552Z] create viewId=14 poolKey=cap_14 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:17:04.567Z] attach viewId=14 poolKey=cap_14 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:17:05.088Z] page_finished poolKey=cap_14 attachedViewId=14 count=1 url=http://10.0.2.2:8765/page/cap_14
[2026-12-12T05:17:05.204Z] token poolKey=cap_14 status=ok raw="tok-cap_14-15-975507c4" value=tok-cap_14-15-975507c4
[2026-12-12T05:17:05.205Z] PROBE_C_CREATED idx=14 poolKey=cap_14 loaded=true token=tok-cap_14-15-975507c4
[2026-12-12T05:17:05.218Z] detach_window viewId=14 poolKey=cap_14
[2026-12-12T05:17:05.220Z] dispose viewId=14 poolKey=cap_14 renderProcessGone=false
[2026-12-12T05:17:05.709Z] rss label=after_hide_14 vmRssKb=360752 rssAnonKb=154796 rssFileKb=188676 vmSizeKb=41273796 poolEntries=15 hiddenCount=15
[2026-12-12T05:17:05.719Z] create viewId=15 poolKey=cap_15 reused=false contextClass=android.content.MutableContextWrapper isMutableContextWrapper=true contextChain=android.content.MutableContextWrapper -> sh.tunn.probe.probe_app.MainActivity -> android.app.ContextImpl
[2026-12-12T05:17:05.737Z] attach viewId=15 poolKey=cap_15 containerClass=android.widget.FrameLayout parentChain=io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView -> android.widget.FrameLayout -> android.widget.LinearLayout -> com.android.internal.policy.DecorView -> android.view.ViewRootImpl
[2026-12-12T05:17:06.259Z] page_finished poolKey=cap_15 attachedViewId=15 count=1 url=http://10.0.2.2:8765/page/cap_15
[2026-12-12T05:17:06.375Z] token poolKey=cap_15 status=ok raw="tok-cap_15-16-c53c31bb" value=tok-cap_15-16-c53c31bb
[2026-12-12T05:17:06.377Z] PROBE_C_CREATED idx=15 poolKey=cap_15 loaded=true token=tok-cap_15-16-c53c31bb
[2026-12-12T05:17:06.383Z] detach_window viewId=15 poolKey=cap_15
[2026-12-12T05:17:06.384Z] dispose viewId=15 poolKey=cap_15 renderProcessGone=false
[2026-12-12T05:17:06.403Z] evict poolKey=cap_0 reason=cap cap=15 remainingHidden=15 totalEntries=15
[2026-12-12T05:17:06.880Z] rss label=after_hide_15 vmRssKb=362540 rssAnonKb=156200 rssFileKb=189060 vmSizeKb=41273816 poolEntries=15 hiddenCount=15
[2026-12-12T05:17:06.891Z] PROBE_C_POOL_SUMMARY cap=15 aliveCount=15 hiddenCount=15 destroyedKeys=[cap_0] aliveKeys=[cap_1, cap_2, cap_3, cap_4, cap_5, cap_6, cap_7, cap_8, cap_9, cap_10, cap_11, cap_12, cap_13, cap_14, cap_15]
[2026-12-12T05:17:06.898Z] token poolKey=cap_1 status=ok raw="tok-cap_1-2-f2601fa7" value=tok-cap_1-2-f2601fa7
[2026-12-12T05:17:06.900Z] token poolKey=cap_15 status=ok raw="tok-cap_15-16-c53c31bb" value=tok-cap_15-16-c53c31bb
[2026-12-12T05:17:06.902Z] PROBE_C_VERIFY cap0Exists=false cap0Destroyed=true cap1EvalStatus=ok cap1TokenMatch=true cap15EvalStatus=ok cap15TokenMatch=true
[2026-12-12T05:17:06.904Z] rss label=final_after_verify vmRssKb=359484 rssAnonKb=153144 rssFileKb=189060 vmSizeKb=41273636 poolEntries=15 hiddenCount=15
[2026-12-12T05:17:06.905Z] PROBE_C_END
[2026-12-12T05:17:06.906Z] DONE probe=C status=ok

================ HTTP SERVER REQUEST LOG ================
[2026-12-12T05:16:48.467701Z] GET /page/cap_0 seq=1 path_gets=1 token=tok-cap_0-1-c385b604
[2026-12-12T05:16:48.678340Z] GET /favicon.ico status=404
[2026-12-12T05:16:51.113604Z] GET /page/cap_1 seq=2 path_gets=1 token=tok-cap_1-2-f2601fa7
[2026-12-12T05:16:51.218265Z] GET /favicon.ico status=404
[2026-12-12T05:16:51.927691Z] GET /page/cap_2 seq=3 path_gets=1 token=tok-cap_2-3-7818c6c5
[2026-12-12T05:16:52.603795Z] GET /favicon.ico status=404
[2026-12-12T05:16:53.316702Z] GET /page/cap_3 seq=4 path_gets=1 token=tok-cap_3-4-8b546dd7
[2026-12-12T05:16:54.029755Z] GET /favicon.ico status=404
[2026-12-12T05:16:55.553738Z] GET /page/cap_4 seq=5 path_gets=1 token=tok-cap_4-5-4ecc19cd
[2026-12-12T05:16:56.182416Z] GET /favicon.ico status=404
[2026-12-12T05:16:56.734892Z] GET /page/cap_5 seq=6 path_gets=1 token=tok-cap_5-6-e911c026
[2026-12-12T05:16:56.988663Z] GET /favicon.ico status=404
[2026-12-12T05:16:57.617566Z] GET /page/cap_6 seq=7 path_gets=1 token=tok-cap_6-7-afcbef2f
[2026-12-12T05:16:57.711843Z] GET /favicon.ico status=404
[2026-12-12T05:16:58.367563Z] GET /page/cap_7 seq=8 path_gets=1 token=tok-cap_7-8-8328747b
[2026-12-12T05:16:58.468873Z] GET /favicon.ico status=404
[2026-12-12T05:16:59.117119Z] GET /page/cap_8 seq=9 path_gets=1 token=tok-cap_8-9-ab0fb2b8
[2026-12-12T05:16:59.184776Z] GET /favicon.ico status=404
[2026-12-12T05:16:59.850180Z] GET /page/cap_9 seq=10 path_gets=1 token=tok-cap_9-10-ae7c4dc3
[2026-12-12T05:16:59.931892Z] GET /favicon.ico status=404
[2026-12-12T05:17:00.582397Z] GET /page/cap_10 seq=11 path_gets=1 token=tok-cap_10-11-8a785c64
[2026-12-12T05:17:01.100671Z] GET /favicon.ico status=404
[2026-12-12T05:17:01.766010Z] GET /page/cap_11 seq=12 path_gets=1 token=tok-cap_11-12-c973d4b8
[2026-12-12T05:17:02.285008Z] GET /favicon.ico status=404
[2026-12-12T05:17:02.916772Z] GET /page/cap_12 seq=13 path_gets=1 token=tok-cap_12-13-500150cd
[2026-12-12T05:17:03.434532Z] GET /favicon.ico status=404
[2026-12-12T05:17:04.097391Z] GET /page/cap_13 seq=14 path_gets=1 token=tok-cap_13-14-e560c167
[2026-12-12T05:17:04.616052Z] GET /favicon.ico status=404
[2026-12-12T05:17:05.279656Z] GET /page/cap_14 seq=15 path_gets=1 token=tok-cap_14-15-975507c4
[2026-12-12T05:17:05.796575Z] GET /favicon.ico status=404
[2026-12-12T05:17:06.448933Z] GET /page/cap_15 seq=16 path_gets=1 token=tok-cap_15-16-c53c31bb
[2026-12-12T05:17:06.967960Z] GET /favicon.ico status=404
================ HTTP SERVER STATS ================
{
  "total_document_gets": 16,
  "path_counts": {
    "/page/cap_0": 1,
    "/page/cap_1": 1,
    "/page/cap_2": 1,
    "/page/cap_3": 1,
    "/page/cap_4": 1,
    "/page/cap_5": 1,
    "/page/cap_6": 1,
    "/page/cap_7": 1,
    "/page/cap_8": 1,
    "/page/cap_9": 1,
    "/page/cap_10": 1,
    "/page/cap_11": 1,
    "/page/cap_12": 1,
    "/page/cap_13": 1,
    "/page/cap_14": 1,
    "/page/cap_15": 1
  }
}
```

This clean re-run (`Status: ok`, `LaunchState: COLD`, `TotalTime: 11058`) recorded exactly one document GET per path (`/page/cap_0` `seq=1` … `/page/cap_15` `seq=16`, `path_gets=1` each, `total_document_gets: 16`) with no document GET before `START probe=C` (`05:16:42.601Z`), confirming the baseline was taken with zero WebViews ever created in that app process. Reconciling with the earlier round-1 run: in this clean run, baseline `rssFileKb` is `127,164 kB` (WebView APK/native libraries not yet mapped) and jumps to `188,548 kB` after the first WebView (`+61,384 kB` file-backed out of the `+77,488 kB` first-view total delta), directly demonstrating the one-time WebView/Chromium bootstrap; in round 1, the baseline already read `rssFileKb=187,328 kB` because its timed-out cold start had already loaded `/page/cap_0`, which is why round 1's first-view delta appeared to be only `+7,352 kB`.

## Verdict: VALIDATED

---

## Implications for the Android Keep-Alive Pool Implementation

### What the implementation MAY rely on

1. **Zero-reload re-parenting across `PlatformView` lifecycles**: Removing a `WebView` from its `PlatformView` container on `dispose()` and adding it to a new `PlatformView`'s container on a subsequent `create()` with a new `viewId` preserves the live DOM/JS instance with zero network reloads, both immediately and after ≥60s detached.
2. **TLHC + `MutableContextWrapper` re-pointing**: Flutter 3.50.2 `AndroidView` uses Texture-Layer Hybrid Composition (`PlatformViewWrapper`) and passes a `MutableContextWrapper` to `PlatformViewFactory.create()`. Wrapping the pooled `WebView` in a `MutableContextWrapper` and updating `baseContext` on re-attach works cleanly across `PlatformView` recreations.
3. **Detached `onRenderProcessGone` delivery**: Android delivers `WebViewClient.onRenderProcessGone` to a detached/pooled `WebView` immediately when the sandboxed renderer is killed (with `didCrash=false` for external/LMK SIGKILL). Keeping the `WebViewClient` bound to the pooled entry (not the ephemeral `PlatformView` wrapper) lets the pool mark the entry dead immediately and recreate+reload it cleanly on reopen without ever showing a silent blank view or crashing the host app.
4. **Native FIFO eviction of oldest hidden views**: Calling `stopLoading()` + `destroy()` on the evicted `WebView` genuinely releases the native `WebView` object (`dumpsys meminfo` confirms `WebViews: 15`) and keeps app-process RSS bounded (`~943 kB/view` incremental for minimal pages).

### What the implementation MUST STILL NOT assume

1. **Shared renderer memory is outside the app process**: All pooled `WebView`s share Android WebView's sandboxed Chromium renderer, which is a **separate process** (`com.google.android.webview:sandboxed_process0:...`, `~171 MB` / `171,032 kB` RSS even for 15 tiny HTML pages) whose RSS is **not** part of the app-process delta. Heavy real-world web apps will grow the sandboxed renderer RSS far more than the `~943 kB/view` app-process delta measured here; a renderer LMK kill will terminate **all** pooled views sharing that renderer at once.
2. **Do not rely on `evaluateJavascript` throwing on a dead renderer**: After renderer death, `evaluateJavascript` returned `raw=null` rather than throwing or timing out. Always gate liveness on `onRenderProcessGone` (stored on the pool entry) rather than treating a non-throwing `evaluateJavascript` as alive.
3. **Do not assume a single `Activity` lifetime**: While this spike tested re-parenting within a single `MainActivity` instance, an Android configuration change or Activity recreation requires updating the `MutableContextWrapper.baseContext` (and clearing/destroying the pool if the FlutterEngine is torn down).
4. **No assumption about OS background freezing**: Probe A tested 65s detached while the app remained in the foreground; long OS backgrounding or Doze may still trigger LMK kills of the sandboxed renderer, which is why the `onRenderProcessGone` → recreate-on-reopen path validated in Probe B is mandatory.
