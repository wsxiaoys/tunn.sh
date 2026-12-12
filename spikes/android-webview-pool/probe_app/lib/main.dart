import 'dart:async';

import 'package:flutter/services.dart';
import 'package:flutter/widgets.dart';

const String _viewType = 'sh.tunn.probe/browser_webview';
const MethodChannel _channel = MethodChannel('sh.tunn.probe/webview_pool');

void main() {
  WidgetsFlutterBinding.ensureInitialized();
  runApp(const ProbeApp());
}

class _MountedViewSpec {
  _MountedViewSpec({
    required this.widgetKey,
    required this.poolKey,
    required this.initialUrl,
    required this.createdCompleter,
  });

  final String widgetKey;
  final String poolKey;
  final String initialUrl;
  final Completer<int> createdCompleter;
}

class ProbeApp extends StatefulWidget {
  const ProbeApp({super.key});

  @override
  State<ProbeApp> createState() => _ProbeAppState();
}

class _ProbeAppState extends State<ProbeApp> {
  _MountedViewSpec? _currentView;
  String _statusText = 'Initializing probe...';

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addPostFrameCallback((_) {
      unawaited(_runConfiguredProbes());
    });
  }

  Future<void> _log(String line) async {
    await _channel.invokeMethod<bool>('logEvent', <String, Object?>{
      'line': line,
    });
  }

  Future<Map<Object?, Object?>> _getEntryState(String poolKey) async {
    final res = await _channel.invokeMethod<Map<Object?, Object?>>(
      'getEntryState',
      <String, Object?>{'poolKey': poolKey},
    );
    return res ?? <Object?, Object?>{};
  }

  Future<Map<Object?, Object?>> _evalToken(
    String poolKey, {
    int timeoutMs = 5000,
  }) async {
    final res = await _channel.invokeMethod<Map<Object?, Object?>>(
      'evalToken',
      <String, Object?>{
        'poolKey': poolKey,
        'timeoutMs': timeoutMs,
      },
    );
    return res ?? <Object?, Object?>{'status': 'null_response'};
  }

  Future<Map<Object?, Object?>> _readRss(String label) async {
    final res = await _channel.invokeMethod<Map<Object?, Object?>>(
      'readVmRssKb',
      <String, Object?>{'label': label},
    );
    return res ?? <Object?, Object?>{};
  }

  Future<int> _mountView({
    required String widgetKey,
    required String poolKey,
    required String url,
  }) async {
    final completer = Completer<int>();
    setState(() {
      _currentView = _MountedViewSpec(
        widgetKey: widgetKey,
        poolKey: poolKey,
        initialUrl: url,
        createdCompleter: completer,
      );
    });
    return completer.future.timeout(const Duration(seconds: 20));
  }

  Future<void> _unmountView() async {
    setState(() {
      _currentView = null;
    });
    // Allow Flutter to flush platform view disposal to Android.
    await Future<void>.delayed(const Duration(milliseconds: 500));
  }

  Future<bool> _waitForPageFinished(
    String poolKey, {
    int minCount = 1,
    Duration timeout = const Duration(seconds: 25),
  }) async {
    final deadline = DateTime.now().add(timeout);
    while (DateTime.now().isBefore(deadline)) {
      final state = await _getEntryState(poolKey);
      final count = (state['pageFinishedCount'] as int?) ?? 0;
      final signal = (state['pageFinishedSignal'] as bool?) ?? false;
      if (count >= minCount && signal) {
        return true;
      }
      await Future<void>.delayed(const Duration(milliseconds: 150));
    }
    return false;
  }

  Future<void> _runConfiguredProbes() async {
    String probeSpec = 'AD';
    try {
      final cfg = await _channel.invokeMethod<Map<Object?, Object?>>(
            'getLaunchConfig',
          ) ??
          <Object?, Object?>{};
      probeSpec = (cfg['probe'] as String?)?.toUpperCase() ?? 'AD';
      final server = (cfg['server'] as String?) ?? 'http://10.0.2.2:8765';
      final idleSec = (cfg['idleSec'] as int?) ?? 65;
      final cap = (cfg['cap'] as int?) ?? 15;

      await _channel.invokeMethod<bool>('resetPool', <String, Object?>{
        'cap': cap,
        'truncateLog': true,
      });

      await _log(
        'START probe=$probeSpec server=$server idleSec=$idleSec cap=$cap',
      );

      for (final ch in probeSpec.split('')) {
        switch (ch) {
          case 'D':
            await _runProbeD(server);
            break;
          case 'A':
            await _runProbeA(server, idleSec);
            break;
          case 'B':
            await _runProbeB(server);
            break;
          case 'C':
            await _runProbeC(server, cap);
            break;
          default:
            await _log('WARN unknown_probe_token=$ch');
        }
      }

      await _log('DONE probe=$probeSpec status=ok');
      setState(() => _statusText = 'DONE probe=$probeSpec');
    } catch (e, st) {
      await _log('ERROR probe=$probeSpec error=$e stack=${st.toString().replaceAll('\n', ' | ')}');
      await _log('DONE probe=$probeSpec status=error');
      setState(() => _statusText = 'ERROR: $e');
    }
  }

  Future<void> _runProbeD(String server) async {
    setState(() => _statusText = 'Running Probe D (composition mode)...');
    await _log('PROBE_D_START');
    const poolKey = 'probeD';
    final url = '$server/page/$poolKey';
    final viewId = await _mountView(
      widgetKey: 'probeD_mount_1',
      poolKey: poolKey,
      url: url,
    );
    final loaded = await _waitForPageFinished(poolKey, minCount: 1);
    await Future<void>.delayed(const Duration(milliseconds: 500));
    final tok = await _evalToken(poolKey);
    await _log(
      'PROBE_D_RESULT viewId=$viewId loaded=$loaded token=${tok['value']}',
    );
    await _unmountView();
    await _log('PROBE_D_END');
  }

  Future<void> _runProbeA(String server, int idleSec) async {
    setState(() => _statusText = 'Running Probe A (re-parent without reload)...');
    await _log('PROBE_A_START idleSec=$idleSec');

    // Cycle 1: immediate re-attach under a NEW platform-view id.
    await _runProbeACycle(
      server: server,
      poolKey: 'probeA_immediate',
      idleDuration: const Duration(seconds: 1),
      label: 'immediate',
    );

    // Cycle 2: detached idle >= 60s before re-attach under a NEW platform-view id.
    await _runProbeACycle(
      server: server,
      poolKey: 'probeA_idle60s',
      idleDuration: Duration(seconds: idleSec),
      label: 'idle_${idleSec}s',
    );

    await _log('PROBE_A_END');
  }

  Future<void> _runProbeACycle({
    required String server,
    required String poolKey,
    required Duration idleDuration,
    required String label,
  }) async {
    final url = '$server/page/$poolKey';
    final viewIdBefore = await _mountView(
      widgetKey: '${poolKey}_1',
      poolKey: poolKey,
      url: url,
    );
    final loaded = await _waitForPageFinished(poolKey, minCount: 1);
    final tokBeforeMap = await _evalToken(poolKey);
    final tokenBefore = tokBeforeMap['value'] as String?;

    await _log(
      'PROBE_A_BEFORE label=$label poolKey=$poolKey viewId=$viewIdBefore '
      'loaded=$loaded token=$tokenBefore',
    );

    // Detach from Flutter widget tree -> PlatformView.dispose() -> pooled.
    await _unmountView();

    await _log(
      'PROBE_A_DETACHED label=$label poolKey=$poolKey sleepingSec=${idleDuration.inSeconds}',
    );
    await Future<void>.delayed(idleDuration);

    // Re-attach under a brand-new widget key -> NEW platform-view id.
    final viewIdAfter = await _mountView(
      widgetKey: '${poolKey}_2',
      poolKey: poolKey,
      url: url,
    );
    // Give any unintended reload a window to fire if it were going to.
    await Future<void>.delayed(const Duration(seconds: 2));

    final tokAfterMap = await _evalToken(poolKey);
    final tokenAfter = tokAfterMap['value'] as String?;
    final state = await _getEntryState(poolKey);
    final tokenEqual =
        tokenBefore != null && tokenAfter != null && tokenBefore == tokenAfter;
    final newViewId = viewIdAfter != viewIdBefore;

    await _log(
      'PROBE_A_RESULT label=$label poolKey=$poolKey '
      'viewIdBefore=$viewIdBefore viewIdAfter=$viewIdAfter newViewId=$newViewId '
      'tokenBefore=$tokenBefore tokenAfter=$tokenAfter tokenEqual=$tokenEqual '
      'pageFinishedCount=${state['pageFinishedCount']}',
    );

    await _unmountView();
  }

  Future<void> _runProbeB(String server) async {
    setState(() => _statusText = 'Running Probe B (renderer-killed while pooled)...');
    await _log('PROBE_B_START');
    await _channel.invokeMethod<bool>('clearTriggerFile', <String, Object?>{
      'name': 'resume_b',
    });

    const poolKey = 'probeB';
    final url = '$server/page/$poolKey';
    final viewIdBefore = await _mountView(
      widgetKey: 'probeB_1',
      poolKey: poolKey,
      url: url,
    );
    final loaded = await _waitForPageFinished(poolKey, minCount: 1);
    final tokBefore = (await _evalToken(poolKey))['value'] as String?;
    await _log(
      'PROBE_B_LOADED poolKey=$poolKey viewId=$viewIdBefore loaded=$loaded token=$tokBefore',
    );

    // Detach so the WebView is pooled and currently detached.
    await _unmountView();

    // Signal driver.sh to kill the sandboxed renderer process now.
    await _log('READY_FOR_RENDERER_KILL poolKey=$poolKey');

    final deadline = DateTime.now().add(const Duration(seconds: 90));
    bool resumed = false;
    while (DateTime.now().isBefore(deadline)) {
      final exists = await _channel.invokeMethod<bool>(
            'checkTriggerFile',
            <String, Object?>{'name': 'resume_b'},
          ) ??
          false;
      if (exists) {
        resumed = true;
        break;
      }
      await Future<void>.delayed(const Duration(milliseconds: 250));
    }
    await _log('PROBE_B_RESUMED triggered=$resumed');

    // Check liveness state BEFORE re-attach (did onRenderProcessGone fire while detached?).
    final stateBeforeReattach = await _getEntryState(poolKey);
    await _log(
      'PROBE_B_STATE_BEFORE_REATTACH poolKey=$poolKey '
      'renderProcessGone=${stateBeforeReattach['renderProcessGone']} '
      'whileDetached=${stateBeforeReattach['renderProcessGoneWhileDetached']} '
      'didCrash=${stateBeforeReattach['renderProcessDidCrash']} '
      'priority=${stateBeforeReattach['renderProcessPriority']}',
    );

    // Re-attach under a new platform-view id.
    final viewIdAfter = await _mountView(
      widgetKey: 'probeB_2',
      poolKey: poolKey,
      url: url,
    );
    await Future<void>.delayed(const Duration(seconds: 1));

    final stateAfterReattach = await _getEntryState(poolKey);
    final evalAfterKill = await _evalToken(poolKey, timeoutMs: 4000);
    await _log(
      'PROBE_B_AFTER_REATTACH poolKey=$poolKey viewIdBefore=$viewIdBefore '
      'viewIdAfter=$viewIdAfter '
      'renderProcessGone=${stateAfterReattach['renderProcessGone']} '
      'didCrash=${stateAfterReattach['renderProcessDidCrash']} '
      'evalStatus=${evalAfterKill['status']} evalValue=${evalAfterKill['value']}',
    );

    // Now trigger on-demand reload and verify clean recovery with a fresh token.
    final prevFinished = (stateAfterReattach['pageFinishedCount'] as int?) ?? 0;
    final reloadOk = await _channel.invokeMethod<bool>(
          'reloadEntry',
          <String, Object?>{'poolKey': poolKey},
        ) ??
        false;
    final reloaded = await _waitForPageFinished(
      poolKey,
      minCount: prevFinished + 1,
      timeout: const Duration(seconds: 25),
    );
    final tokAfterReload = await _evalToken(poolKey, timeoutMs: 5000);
    final tokenReloaded = tokAfterReload['value'] as String?;

    await _log(
      'PROBE_B_RELOAD_RESULT poolKey=$poolKey reloadOk=$reloadOk '
      'reloaded=$reloaded evalStatus=${tokAfterReload['status']} '
      'tokenBefore=$tokBefore tokenAfterReload=$tokenReloaded '
      'freshToken=${tokenReloaded != null && tokenReloaded != tokBefore}',
    );

    await _unmountView();
    await _log('PROBE_B_END');
  }

  Future<void> _runProbeC(String server, int cap) async {
    setState(() => _statusText = 'Running Probe C (cap=$cap, 16 views)...');
    await _log('PROBE_C_START cap=$cap totalViews=16');
    await _channel.invokeMethod<bool>('resetPool', <String, Object?>{
      'cap': cap,
      'truncateLog': false,
    });

    await _readRss('baseline_before_views');

    final tokens = <String, String?>{};
    for (int i = 0; i < 16; i++) {
      final poolKey = 'cap_$i';
      final url = '$server/page/$poolKey';
      await _mountView(
        widgetKey: '${poolKey}_mount',
        poolKey: poolKey,
        url: url,
      );
      final loaded = await _waitForPageFinished(poolKey, minCount: 1);
      final tok = (await _evalToken(poolKey))['value'] as String?;
      tokens[poolKey] = tok;
      await _log('PROBE_C_CREATED idx=$i poolKey=$poolKey loaded=$loaded token=$tok');

      // Hide/pool the view.
      await _unmountView();
      await _readRss('after_hide_$i');
    }

    final summary = await _channel.invokeMethod<Map<Object?, Object?>>(
          'getPoolSummary',
        ) ??
        <Object?, Object?>{};
    final aliveKeys = (summary['aliveKeys'] as List<Object?>?) ?? const [];
    final hiddenKeys = (summary['hiddenKeys'] as List<Object?>?) ?? const [];
    final destroyedKeys =
        (summary['destroyedKeys'] as List<Object?>?) ?? const [];

    await _log(
      'PROBE_C_POOL_SUMMARY cap=${summary['maxHiddenCap']} '
      'aliveCount=${aliveKeys.length} hiddenCount=${hiddenKeys.length} '
      'destroyedKeys=$destroyedKeys aliveKeys=$aliveKeys',
    );

    // Verify cap_0 is gone and surviving views (oldest surviving cap_1 and newest cap_15) respond to JS.
    final cap0State = await _getEntryState('cap_0');
    final cap1Eval = await _evalToken('cap_1');
    final cap15Eval = await _evalToken('cap_15');
    await _log(
      'PROBE_C_VERIFY cap0Exists=${cap0State['exists']} cap0Destroyed=${cap0State['destroyed']} '
      'cap1EvalStatus=${cap1Eval['status']} cap1TokenMatch=${cap1Eval['value'] == tokens['cap_1']} '
      'cap15EvalStatus=${cap15Eval['status']} cap15TokenMatch=${cap15Eval['value'] == tokens['cap_15']}',
    );
    await _readRss('final_after_verify');
    await _log('PROBE_C_END');
  }

  @override
  Widget build(BuildContext context) {
    final view = _currentView;
    return Directionality(
      textDirection: TextDirection.ltr,
      child: ColoredBox(
        color: const Color(0xFF11111B),
        child: Stack(
          children: <Widget>[
            if (view != null)
              Positioned.fill(
                child: AndroidView(
                  key: ValueKey<String>(view.widgetKey),
                  viewType: _viewType,
                  onPlatformViewCreated: (int id) {
                    if (!view.createdCompleter.isCompleted) {
                      view.createdCompleter.complete(id);
                    }
                  },
                  creationParams: <String, Object?>{
                    'poolKey': view.poolKey,
                    'initialUrl': view.initialUrl,
                  },
                  creationParamsCodec: const StandardMessageCodec(),
                ),
              ),
            Positioned(
              left: 12,
              top: 36,
              right: 12,
              child: Text(
                _statusText,
                style: const TextStyle(
                  color: Color(0xFFFFFFFF),
                  fontSize: 14,
                ),
              ),
            ),
          ],
        ),
      ),
    );
  }
}
