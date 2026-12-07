import 'package:conduit/features/terminal/domain/terminal_event.dart';

/// Correlates structured latency diagnostics (`t0`–`t4`) across push
/// notification taps, foreground resumes, SSH reconnects, first stdout / tab
/// switch readiness, and blocked quick-reply keypad readiness over
/// [TerminalEventSink].
class ResumeLatencyTracker {
  ResumeLatencyTracker({
    this.eventSink,
    this._clock = DateTime.now,
    this._pushResumeMergeWindow = const Duration(seconds: 5),
  });

  final TerminalEventSink? eventSink;
  final DateTime Function() _clock;
  final Duration _pushResumeMergeWindow;

  int _nextTraceId = 0;
  int? _traceId;
  String? _origin;
  DateTime? _t0;
  Stopwatch? _stopwatch;
  String? _targetNode;
  String? _targetTab;
  final Set<String> _firstStdoutRecorded = <String>{};
  final Set<String> _tabSwitchReadyRecorded = <String>{};
  final Set<String> _blockedKeypadReadyRecorded = <String>{};

  int? get activeTraceId => _traceId;
  String? get activeOrigin => _origin;
  String? get targetNode => _targetNode;
  String? get targetTab => _targetTab;

  /// Starts a new `push_tap` trace at `t0`.
  int startPushTap({
    String? node,
    String? tab,
    String? state,
    required String source,
  }) {
    final id = _beginTrace(
      origin: 'push_tap',
      targetNode: node,
      targetTab: tab,
    );
    _emit('push_tap', {
      'milestone': 't0',
      'trace_id': id,
      'origin': 'push_tap',
      'source': source,
      'node': node,
      'tab': tab,
      'state': state,
      'since_t0_ms': 0,
    });
    return id;
  }

  /// Ensures a matching recent `push_tap` trace exists; starts one only if
  /// `PushController` did not already start a trace for the same `(node, tab)`
  /// within the merge window.
  int ensurePushTap({
    String? node,
    String? tab,
    String? state,
    String source = 'shell',
  }) {
    if (_origin == 'push_tap' &&
        _traceId != null &&
        _isWithinMergeWindow() &&
        _targetNode == node &&
        _targetTab == tab) {
      return _traceId!;
    }
    return startPushTap(
      node: node,
      tab: tab,
      state: state,
      source: source,
    );
  }

  /// Starts or merges a `foreground_resume` trace at `t0`. If an active
  /// `push_tap` trace started within [_pushResumeMergeWindow], attaches
  /// `resume_start` to that trace so background push-tap -> foreground resume
  /// shares one unified `t0`.
  int startForegroundResume({required int generation}) {
    if (_origin == 'push_tap' &&
        _traceId != null &&
        _isWithinMergeWindow()) {
      final id = _traceId!;
      _emit('resume_start', {
        'milestone': 't0',
        'trace_id': id,
        'origin': _origin,
        'generation': generation,
        'since_t0_ms': _sinceT0Ms(),
      });
      return id;
    }

    final id = _beginTrace(origin: 'foreground_resume');
    _emit('resume_start', {
      'milestone': 't0',
      'trace_id': id,
      'origin': 'foreground_resume',
      'generation': generation,
      'since_t0_ms': 0,
    });
    return id;
  }

  /// Records completion of Phase 1 (relay reset) right before Phase 2 starts.
  void markPhase1Done({
    required int generation,
    required int relayResetMs,
    required bool socksBackground,
  }) {
    _emit('resume_phase1_done', {
      'milestone': 't1',
      'trace_id': _traceId,
      'generation': generation,
      'relay_reset_ms': relayResetMs,
      'socks_background': socksBackground,
      'since_t0_ms': _sinceT0Ms(),
    });
  }

  /// Records completion of an SSH session connect.
  void markSshConnectDone({
    required String host,
    required int connectMs,
    required bool silentReconnect,
    String? initialTabId,
    bool initialTabAccepted = false,
    String? route,
  }) {
    _emit('ssh_connect_done', {
      'milestone': 't2',
      'trace_id': _traceId,
      'host': host,
      'ms': connectMs,
      'silent_reconnect': silentReconnect,
      'initial_tab_id': initialTabId,
      'initial_tab_accepted': initialTabAccepted,
      'route': route,
      'since_t0_ms': _sinceT0Ms(),
    });
  }

  /// Records the first non-empty filtered stdout chunk after a connect.
  void markFirstStdout({
    required String host,
    String? tab,
    required int sinceConnectMs,
  }) {
    if (_traceId != null && !_firstStdoutRecorded.add(host)) {
      return;
    }
    _emit('first_stdout', {
      'milestone': 't3',
      'trace_id': _traceId,
      'host': host,
      'tab': tab,
      'since_connect_ms': sinceConnectMs,
      'since_t0_ms': _sinceT0Ms(),
    });
  }

  /// Records completion of a tab switch (when target tab is ready/visible).
  void markTabSwitchReady({
    required String host,
    required String tab,
    required String reason,
    required int switchMs,
  }) {
    final key = '$host:$tab';
    if (_traceId != null && !_tabSwitchReadyRecorded.add(key)) {
      return;
    }
    _emit('tab_switch_ready', {
      'milestone': 't3',
      'trace_id': _traceId,
      'host': host,
      'tab': tab,
      'reason': reason,
      'ms': switchMs,
      'since_t0_ms': _sinceT0Ms(),
    });
  }

  /// Records when the blocked quick-reply keypad is rendered and ready.
  void markBlockedKeypadReady({
    required String host,
    String? tab,
    required String source,
  }) {
    final key = '$host:${tab ?? ''}';
    if (_traceId != null && !_blockedKeypadReadyRecorded.add(key)) {
      return;
    }
    _emit('blocked_keypad_ready', {
      'milestone': 't4',
      'trace_id': _traceId,
      'host': host,
      'tab': tab,
      'source': source,
      'since_t0_ms': _sinceT0Ms(),
    });
  }

  /// Records a cold-start stale-while-revalidate speculative push dial.
  void markColdStartSpeculative({
    required String node,
    required String tab,
  }) {
    _emit('push_cold_start_speculative', {
      'trace_id': _traceId,
      'node': node,
      'tab': tab,
      'since_t0_ms': _sinceT0Ms(),
    });
  }

  int _beginTrace({
    required String origin,
    String? targetNode,
    String? targetTab,
  }) {
    final id = ++_nextTraceId;
    _traceId = id;
    _origin = origin;
    _t0 = _clock();
    _stopwatch = Stopwatch()..start();
    _targetNode = targetNode;
    _targetTab = targetTab;
    _firstStdoutRecorded.clear();
    _tabSwitchReadyRecorded.clear();
    _blockedKeypadReadyRecorded.clear();
    return id;
  }

  bool _isWithinMergeWindow() {
    final t0 = _t0;
    if (t0 == null) return false;
    final elapsed = _clock().difference(t0);
    if (elapsed.isNegative) {
      final sw = _stopwatch;
      return sw != null && sw.elapsed <= _pushResumeMergeWindow;
    }
    return elapsed <= _pushResumeMergeWindow;
  }

  int? _sinceT0Ms() {
    final t0 = _t0;
    if (t0 == null) return null;
    final clockElapsed = _clock().difference(t0).inMilliseconds;
    if (clockElapsed > 0) {
      return clockElapsed;
    }
    final sw = _stopwatch;
    if (sw != null) {
      return sw.elapsedMilliseconds;
    }
    return 0;
  }

  void _emit(String kind, Map<String, Object?> fields) {
    final sink = eventSink;
    if (sink == null) return;
    try {
      sink(
        TerminalEvent(
          timestamp: _clock(),
          kind: kind,
          fields: fields,
        ),
      );
    } catch (_) {}
  }
}
