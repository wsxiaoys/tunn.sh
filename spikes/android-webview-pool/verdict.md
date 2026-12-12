# Android WebView Keep-Alive Pool Spike — Verdict

## Summary Table

| Probe | Question | Verdict | Key Evidence |
|---|---|---|---|
| **A** | Re-parent without reload (immediate + ≥60s idle) under a NEW platform-view id | **VALIDATED** | Immediate (`viewId 0→1`): token `tok-probeA_immediate-2-f3ee270c` unchanged, server GETs=`1`. Idle 65s (`viewId 2→3`): token `tok-probeA_idle60s-3-f24a4930` unchanged, server GETs=`1`. |
| **B** | Sandboxed renderer killed (`SIGKILL`) while detached/pooled; detectable death + clean reload | **VALIDATED** | `adb root` + `kill -9` on `sandboxed_process0` fired `onRenderProcessGone(whileDetached=true, didCrash=false, priority=2)` immediately while pooled; host app survived; re-attach saw `renderProcessGone=true` and `evalValue=null`; on-demand recreate+reload produced fresh token `tok-probeB-5-62764221` (server GETs=`2`). |
| **C** | Native cap of 15 hidden views with 16 created/hidden; oldest evicted, RSS bounded | **VALIDATED** | With `-memory 4096` (`MemTotal: 4013940 kB`), `cap_0` was evicted & destroyed on hiding `cap_15`; `cap_1..cap_15` stayed alive (`dumpsys meminfo` `WebViews: 15`); app `VmRSS` went `350,784 kB` → `367,448 kB` (`~612 kB/view` incremental after initial WebView load; `dumpsys` `TOTAL RSS: 368,040 kB`). |
| **D** | Actual Flutter platform-view composition mode for `AndroidView` | **VALIDATED** | **Texture-Layer Hybrid Composition (TLHC)**: `AndroidView` uses `TextureAndroidViewController`, attaches under `io.flutter.plugin.platform.PlatformViewWrapper -> io.flutter.embedding.android.FlutterView`, and `PlatformViewFactory.create()` receives `android.content.MutableContextWrapper`. |

### Environment & Emulator Flags Used

- **Host**: `tinybox` (Flutter `3.50.2`, Dart `3.14.2`, JDK `17.0.21.1`, Android SDK `android-35`, AVD `tunn_api35` `google_apis` `x86_64`).
- **Build & static analysis**: `flutter analyze` on `probe_app/` reported `No issues found! (ran in 0.6s)`.
- **Emulator flags (Probes D, A, B)**:
  `/home/meng/opt/android-sdk/emulator/emulator -avd tunn_api35 -no-window -no-snapshot -no-audio -gpu swiftshader_indirect -no-boot-anim`
- **Emulator flags (Probe C)**:
  `/home/meng/opt/android-sdk/emulator/emulator -avd tunn_api35 -no-window -no-snapshot -no-audio -gpu swiftshader_indirect -no-boot-anim -memory 4096`
- **RAM method for Probe C**: Emulator CLI flag `-memory 4096` (left `~/.android/avd/tunn_api35.avd/config.ini` untouched; confirmed inside guest via `/proc/meminfo` `MemTotal: 4013940 kB` vs `2531956 kB` default).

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

- **RAM method**: Emulator `-memory 4096` CLI flag (`MemTotal: 4013940 kB`, `MemAvailable: 2977928 kB`).
- **Eviction**: Creating and hiding `cap_0..cap_15` in order with `cap=15` evicted and destroyed `cap_0` (`evict poolKey=cap_0 reason=cap cap=15 remainingHidden=15 totalEntries=15`), leaving `cap_1..cap_15` alive (`cap0Exists=false cap0Destroyed=true`, `cap1TokenMatch=true`, `cap15TokenMatch=true`). Android's own `dumpsys meminfo` Objects section independently confirmed `WebViews: 15`.
- **App process RSS progression** (`/proc/self/status` `VmRSS`):
  - Baseline (0 WebViews): `350,784 kB`
  - After hiding `cap_0` (1 WebView, includes one-time WebView/Chromium init): `358,136 kB` (`+7,352 kB`)
  - After hiding `cap_14` (15 WebViews): `366,704 kB` (`+15,920 kB` vs baseline; `+8,568 kB` over 14 incremental views ≈ **`+612 kB/view`** average)
  - After hiding `cap_15` (evicting `cap_0`, 15 WebViews): `367,448 kB` (`final_after_verify`: `367,832 kB`)
  - End-of-run `dumpsys meminfo sh.tunn.probe.probe_app`: `TOTAL PSS: 221,803 kB`, `TOTAL RSS: 368,040 kB`, `WebViews: 15`.
  - End-of-run `/proc/2408/status`: `VmRSS: 367,544 kB`, `RssAnon: 160,120 kB`, `RssFile: 189,376 kB`, `RssShmem: 18,048 kB`.
  - Shared sandboxed Chromium renderer (`PID 3058`, `com.google.android.webview:sandboxed_process0:...`): `172,456 kB` RSS.

### Raw Output (Probe C)

```text
EMULATOR_CMD: /home/meng/opt/android-sdk/emulator/emulator -avd tunn_api35 -no-window -no-snapshot -no-audio -gpu swiftshader_indirect -no-boot-anim -memory 4096
--- Waiting for emulator boot ---
--- Guest /proc/meminfo (MemTotal) ---
MemTotal:        4013940 kB
MemAvailable:    2977928 kB
--- Installing APK ---
Performing Streamed Install
Success

================ PROBE C ================
Starting: Intent { cmp=sh.tunn.probe.probe_app/.MainActivity (has extras) }
Status: timeout
LaunchState: UNKNOWN (-1)
Activity: sh.tunn.probe.probe_app/.MainActivity
WaitTime: 11629
Complete
--- Probe C: dumpsys meminfo sh.tunn.probe.probe_app ---
Applications Memory Usage (in Kilobytes):
Uptime: 91990 Realtime: 91990

** MEMINFO in pid 2408 [sh.tunn.probe.probe_app] **
                   Pss  Private  Private     Swap      Rss     Heap     Heap     Heap
                 Total    Dirty    Clean    Dirty    Total     Size    Alloc     Free
                ------   ------   ------   ------   ------   ------   ------   ------
  Native Heap    38882    38828        0        0    42840    60568    51121     4815
  Dalvik Heap     2929     2808        0        0    10496     6804     3402     3402
 Dalvik Other     7615     2348        0        0    13512                           
        Stack     1400     1400        0        0     1408                           
       Ashmem      335      216        0        0     1036                           
    Other dev       17        0       16        0      332                           
     .so mmap     2081      196       72        0    36744                           
    .jar mmap     2164        0       68        0    43428                           
    .apk mmap    49012     1044    31784        0    70872                           
    .ttf mmap    10104        0     9940        0    10524                           
    .dex mmap       57        4        0        0     1032                           
    .oat mmap       22        0        0        0     1468                           
    .art mmap     8322     7972        0        0    29532                           
   Other mmap    32191      276    27940        0    37316                           
      Unknown    66672    66668        0        0    67500                           
        TOTAL   221803   121760    69820        0   368040    67372    54523     8217
 
 App Summary
                       Pss(KB)                        Rss(KB)
                        ------                         ------
           Java Heap:    10780                          40028
         Native Heap:    38828                          42840
                Code:    43340                         174828
               Stack:     1400                           1408
            Graphics:        0                              0
       Private Other:    97232
              System:    30223
             Unknown:                                  108936
 
           TOTAL PSS:   221803            TOTAL RSS:   368040      TOTAL SWAP (KB):        0
 
 Objects
               Views:       21         ViewRootImpl:        1
         AppContexts:        6           Activities:        1
              Assets:       25        AssetManagers:        0
       Local Binders:       53        Proxy Binders:       59
       Parcel memory:       49         Parcel count:       82
    Death Recipients:        2             WebViews:       15
 
 SQL
         MEMORY_USED:        0
  PAGECACHE_OVERFLOW:        0          MALLOC_SIZE:        0
 
--- Probe C: /proc/<pid>/status (VmRSS/VmSize/RssAnon/RssFile) ---
APP_PID=2408
Name:	probe.probe_app
Pid:	2408
VmSize:	41207300 kB
VmRSS:	  367544 kB
RssAnon:	  160120 kB
RssFile:	  189376 kB
RssShmem:	   18048 kB
--- Probe C: WebView/app processes ---
 2408 367544 41207300 sh.tunn.probe.probe_app
 3058 172456 245356444 com.google.android.webview:sandboxed_process0:org.chromium.content.app.SandboxedProcessService0:1
```

Selected per-view RSS and eviction lines from `probe_C_results.log`:

```text
[2026-12-12T04:43:02.872Z] START probe=C server=http://10.0.2.2:8765 idleSec=65 cap=15
[2026-12-12T04:43:02.897Z] PROBE_C_START cap=15 totalViews=16
[2026-12-12T04:43:02.922Z] rss label=baseline_before_views vmRssKb=350784 rssAnonKb=146944 rssFileKb=187328 vmSizeKb=41208176 poolEntries=0 hiddenCount=0
[2026-12-12T04:43:08.228Z] rss label=after_hide_0 vmRssKb=358136 rssAnonKb=152120 rssFileKb=189120 vmSizeKb=41214032 poolEntries=1 hiddenCount=1
[2026-12-12T04:43:09.537Z] rss label=after_hide_1 vmRssKb=359256 rssAnonKb=153112 rssFileKb=189120 vmSizeKb=41211820 poolEntries=2 hiddenCount=2
[2026-12-12T04:43:11.019Z] rss label=after_hide_2 vmRssKb=360752 rssAnonKb=154608 rssFileKb=189120 vmSizeKb=41211848 poolEntries=3 hiddenCount=3
[2026-12-12T04:43:12.168Z] rss label=after_hide_3 vmRssKb=361728 rssAnonKb=155456 rssFileKb=189120 vmSizeKb=41210740 poolEntries=4 hiddenCount=4
[2026-12-12T04:43:13.344Z] rss label=after_hide_4 vmRssKb=360340 rssAnonKb=153812 rssFileKb=189120 vmSizeKb=41210628 poolEntries=5 hiddenCount=5
[2026-12-12T04:43:14.520Z] rss label=after_hide_5 vmRssKb=361236 rssAnonKb=154580 rssFileKb=189120 vmSizeKb=41210656 poolEntries=6 hiddenCount=6
[2026-12-12T04:43:15.401Z] rss label=after_hide_6 vmRssKb=362172 rssAnonKb=155388 rssFileKb=189120 vmSizeKb=41210684 poolEntries=7 hiddenCount=7
[2026-12-12T04:43:16.173Z] rss label=after_hide_7 vmRssKb=362940 rssAnonKb=156156 rssFileKb=189120 vmSizeKb=41210712 poolEntries=8 hiddenCount=8
[2026-12-12T04:43:16.894Z] rss label=after_hide_8 vmRssKb=363812 rssAnonKb=157028 rssFileKb=189120 vmSizeKb=41210740 poolEntries=9 hiddenCount=9
[2026-12-12T04:43:17.668Z] rss label=after_hide_9 vmRssKb=364708 rssAnonKb=157924 rssFileKb=189120 vmSizeKb=41210768 poolEntries=10 hiddenCount=10
[2026-12-12T04:43:18.476Z] rss label=after_hide_10 vmRssKb=366628 rssAnonKb=159716 rssFileKb=189120 vmSizeKb=41210796 poolEntries=11 hiddenCount=11
[2026-12-12T04:43:19.659Z] rss label=after_hide_11 vmRssKb=367524 rssAnonKb=160612 rssFileKb=189120 vmSizeKb=41210824 poolEntries=12 hiddenCount=12
[2026-12-12T04:43:20.843Z] rss label=after_hide_12 vmRssKb=368304 rssAnonKb=161264 rssFileKb=189120 vmSizeKb=41210852 poolEntries=13 hiddenCount=13
[2026-12-12T04:43:22.023Z] rss label=after_hide_13 vmRssKb=365684 rssAnonKb=158644 rssFileKb=189120 vmSizeKb=41210700 poolEntries=14 hiddenCount=14
[2026-12-12T04:43:23.185Z] rss label=after_hide_14 vmRssKb=366704 rssAnonKb=159664 rssFileKb=189120 vmSizeKb=41210728 poolEntries=15 hiddenCount=15
[2026-12-12T04:43:23.864Z] detach_window viewId=15 poolKey=cap_15
[2026-12-12T04:43:23.865Z] dispose viewId=15 poolKey=cap_15 renderProcessGone=false
[2026-12-12T04:43:23.904Z] evict poolKey=cap_0 reason=cap cap=15 remainingHidden=15 totalEntries=15
[2026-12-12T04:43:24.359Z] rss label=after_hide_15 vmRssKb=367448 rssAnonKb=160280 rssFileKb=189120 vmSizeKb=41210748 poolEntries=15 hiddenCount=15
[2026-12-12T04:43:24.365Z] PROBE_C_POOL_SUMMARY cap=15 aliveCount=15 hiddenCount=15 destroyedKeys=[cap_0] aliveKeys=[cap_1, cap_2, cap_3, cap_4, cap_5, cap_6, cap_7, cap_8, cap_9, cap_10, cap_11, cap_12, cap_13, cap_14, cap_15]
[2026-12-12T04:43:24.368Z] token poolKey=cap_1 status=ok raw="tok-cap_1-3-08a421a7" value=tok-cap_1-3-08a421a7
[2026-12-12T04:43:24.370Z] token poolKey=cap_15 status=ok raw="tok-cap_15-17-2d2d2923" value=tok-cap_15-17-2d2d2923
[2026-12-12T04:43:24.371Z] PROBE_C_VERIFY cap0Exists=false cap0Destroyed=true cap1EvalStatus=ok cap1TokenMatch=true cap15EvalStatus=ok cap15TokenMatch=true
[2026-12-12T04:43:24.373Z] rss label=final_after_verify vmRssKb=367832 rssAnonKb=160664 rssFileKb=189120 vmSizeKb=41210768 poolEntries=15 hiddenCount=15
[2026-12-12T04:43:24.374Z] PROBE_C_END
[2026-12-12T04:43:24.375Z] DONE probe=C status=ok
```

*(Note: in the Probe C HTTP server log, `/page/cap_0` recorded 2 GETs because cold-start activity launch timed out once at `04:42:59` before `START probe=C` / `resetPool` ran at `04:43:02.872Z`; `cap_1..cap_15` each recorded exactly 1 GET.)*

## Verdict: VALIDATED

---

## Implications for the Android Keep-Alive Pool Implementation

### What the implementation MAY rely on

1. **Zero-reload re-parenting across `PlatformView` lifecycles**: Removing a `WebView` from its `PlatformView` container on `dispose()` and adding it to a new `PlatformView`'s container on a subsequent `create()` with a new `viewId` preserves the live DOM/JS instance with zero network reloads, both immediately and after ≥60s detached.
2. **TLHC + `MutableContextWrapper` re-pointing**: Flutter 3.50.2 `AndroidView` uses Texture-Layer Hybrid Composition (`PlatformViewWrapper`) and passes a `MutableContextWrapper` to `PlatformViewFactory.create()`. Wrapping the pooled `WebView` in a `MutableContextWrapper` and updating `baseContext` on re-attach works cleanly across `PlatformView` recreations.
3. **Detached `onRenderProcessGone` delivery**: Android delivers `WebViewClient.onRenderProcessGone` to a detached/pooled `WebView` immediately when the sandboxed renderer is killed (with `didCrash=false` for external/LMK SIGKILL). Keeping the `WebViewClient` bound to the pooled entry (not the ephemeral `PlatformView` wrapper) lets the pool mark the entry dead immediately and recreate+reload it cleanly on reopen without ever showing a silent blank view or crashing the host app.
4. **Native FIFO eviction of oldest hidden views**: Calling `stopLoading()` + `destroy()` on the evicted `WebView` genuinely releases the native `WebView` object (`dumpsys meminfo` confirms `WebViews: 15`) and keeps app-process RSS bounded (`~612 kB/view` incremental for minimal pages).

### What the implementation MUST STILL NOT assume

1. **Shared renderer memory is outside the app process**: All pooled `WebView`s share Android WebView's sandboxed renderer process (`com.google.android.webview:sandboxed_process0:...`, `172 MB` RSS even for 15 tiny HTML pages). Heavy real-world web apps will grow the sandboxed renderer RSS far more than the `~612 kB/view` app-process delta measured here; a renderer LMK kill will terminate **all** pooled views sharing that renderer at once.
2. **Do not rely on `evaluateJavascript` throwing on a dead renderer**: After renderer death, `evaluateJavascript` returned `raw=null` rather than throwing or timing out. Always gate liveness on `onRenderProcessGone` (stored on the pool entry) rather than treating a non-throwing `evaluateJavascript` as alive.
3. **Do not assume a single `Activity` lifetime**: While this spike tested re-parenting within a single `MainActivity` instance, an Android configuration change or Activity recreation requires updating the `MutableContextWrapper.baseContext` (and clearing/destroying the pool if the FlutterEngine is torn down).
4. **No assumption about OS background freezing**: Probe A tested 65s detached while the app remained in the foreground; long OS backgrounding or Doze may still trigger LMK kills of the sandboxed renderer, which is why the `onRenderProcessGone` → recreate-on-reopen path validated in Probe B is mandatory.
