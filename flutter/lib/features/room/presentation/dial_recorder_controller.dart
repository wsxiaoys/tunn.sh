import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/dial_probe.dart';
import 'package:tunn_app/features/room/domain/dial_recorder.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:wakelock_plus/wakelock_plus.dart';

/// The relay's SSH username for ping and dial probes.
const String _relayUsername = 'tunn.sh';

Future<void> _defaultSetWakelock(bool enabled) async {
  try {
    if (enabled) {
      await WakelockPlus.enable();
    } else {
      await WakelockPlus.disable();
    }
  } catch (_) {
    // Ignore platform channel failures in tests or headless environments.
  }
}

/// Coordinates a no-terminal, hands-free diagnostic recording pass across all
/// online nodes in the current room:
///
/// 1. Enables screen wakelock and debug-log capture.
/// 2. Runs `netcheck` against the relay.
/// 3. For each online node, runs `tunn ping` and holds a lightweight [DialProbe]
///    session for [holdDuration] to exercise `relay-first`, `peer-relay`,
///    background path upgrades, degrade, and resume while recording live route
///    transitions.
/// 4. Refreshes [DebugLogStore], slices out only the debug log lines written
///    during the pass, and optionally auto-submits the timeline and log slice
///    via [onSubmitFeedback].
class DialRecorderController extends ChangeNotifier {
  DialRecorderController({
    required this.roomController,
    required this.netcheckProbe,
    required this.pingProbe,
    required this.debugLogStore,
    this.dialProbe,
    this.onSubmitFeedback,
    this.relayHostKey = '',
    Future<void> Function(bool enabled)? setWakelock,
    DateTime Function()? clock,
    this._holdDuration = const Duration(seconds: 45),
    this._loop = false,
    this._autoShareFeedback = true,
  }) : _setWakelock = setWakelock ?? _defaultSetWakelock,
       _clock = clock ?? DateTime.now;

  final RoomController roomController;
  final NetcheckProbe netcheckProbe;
  final PingProbe pingProbe;
  final DialProbe? dialProbe;
  final DebugLogStore debugLogStore;
  final DialRecorderFeedbackSubmitter? onSubmitFeedback;
  final String relayHostKey;
  final Future<void> Function(bool enabled) _setWakelock;
  final DateTime Function() _clock;

  Duration _holdDuration;
  bool _loop;
  bool _autoShareFeedback;

  bool _isRecording = false;
  DialRecorderPhase _phase = DialRecorderPhase.idle;
  int _round = 0;
  String? _activeNode;
  TunnelRoute? _activeRoute;
  Duration? _holdRemaining;
  final List<DialRecorderEvent> _events = <DialRecorderEvent>[];
  String? _statusError;
  String? _recordedLogContent;
  bool _feedbackSubmitted = false;
  bool _isSubmittingFeedback = false;

  int _onlineNodeCount = 0;
  bool _cancelled = false;
  bool _disposed = false;
  bool _wakelockHeld = false;
  Completer<void>? _holdWake;
  DialProbeSession? _activeSession;
  VoidCallback? _detachRouteListener;

  Duration get holdDuration => _holdDuration;
  set holdDuration(Duration value) {
    if (_isRecording || _holdDuration == value) return;
    _holdDuration = value;
    _notify();
  }

  bool get loop => _loop;
  set loop(bool value) {
    if (_loop == value) return;
    _loop = value;
    _notify();
  }

  bool get autoShareFeedback => _autoShareFeedback;
  set autoShareFeedback(bool value) {
    if (_autoShareFeedback == value) return;
    _autoShareFeedback = value;
    _notify();
  }

  bool get isRecording => _isRecording;
  DialRecorderPhase get phase => _phase;
  int get round => _round;
  String? get activeNode => _activeNode;
  TunnelRoute? get activeRoute => _activeRoute;
  Duration? get holdRemaining => _holdRemaining;
  List<DialRecorderEvent> get events =>
      List<DialRecorderEvent>.unmodifiable(_events);
  String? get statusError => _statusError;
  bool get feedbackSubmitted => _feedbackSubmitted;
  bool get isSubmittingFeedback => _isSubmittingFeedback;

  /// Starts a recording pass (or continuous loop when [loop] is true).
  /// No-op if a recording is already active.
  Future<void> start() async {
    if (_isRecording || _disposed) return;

    _isRecording = true;
    _cancelled = false;
    _phase = DialRecorderPhase.netcheck;
    _round = 0;
    _activeNode = null;
    _activeRoute = null;
    _holdRemaining = null;
    _events.clear();
    _statusError = null;
    _recordedLogContent = null;
    _feedbackSubmitted = false;
    _onlineNodeCount = 0;
    _notify();

    await _applyWakelock(true);

    var beforeLogFiles = List<DebugLogFile>.of(debugLogStore.files);

    try {
      if (_cancelled || _disposed) return;

      if (!debugLogStore.enabled) {
        debugLogStore.setEnabled(true);
        _recordEvent('Enabled debug log capture');
      }
      await debugLogStore.refresh();
      if (_cancelled || _disposed) return;
      beforeLogFiles = List<DebugLogFile>.of(debugLogStore.files);

      final identity = roomController.identity;
      final relay = roomController.relay;
      final keyPem = identity?.privateKeyPem ?? '';
      final effectiveRelayHostKey = relayHostKey.isNotEmpty
          ? relayHostKey
          : relay.hostKey;
      final onlineNodes = (roomController.room?.nodes ?? const <RoomNode>[])
          .where((node) => node.online)
          .toList(growable: false);
      _onlineNodeCount = onlineNodes.length;

      if (identity == null || keyPem.trim().isEmpty || !relay.isValid) {
        _statusError = 'No room identity available.';
        _recordEvent('Aborted: $_statusError');
        return;
      }

      if (onlineNodes.isEmpty) {
        _recordEvent('No online nodes in room to probe.');
        return;
      }

      if (dialProbe == null) {
        _recordEvent(
          'Dial engine unavailable; running netcheck and ping only.',
        );
      }

      while (!_cancelled && !_disposed) {
        _round += 1;
        _phase = DialRecorderPhase.netcheck;
        _activeNode = null;
        _activeRoute = null;
        _holdRemaining = null;
        _recordEvent(
          'Round $_round started (${onlineNodes.length} online node(s))',
        );

        await _runNetcheck(relay);
        if (_cancelled || _disposed) break;

        for (final node in onlineNodes) {
          if (_cancelled || _disposed) break;

          await _runPing(
            node: node,
            relay: relay,
            keyPem: keyPem,
            effectiveRelayHostKey: effectiveRelayHostKey,
          );
          if (_cancelled || _disposed) break;

          if (dialProbe != null) {
            await _holdNode(
              node: node,
              relay: relay,
              keyPem: keyPem,
              effectiveRelayHostKey: effectiveRelayHostKey,
            );
          }
        }

        if (!_loop || _cancelled || _disposed) {
          break;
        }
      }

      if (_cancelled && !_disposed) {
        _recordEvent('Recording stopped.');
      }
    } finally {
      await _applyWakelock(false);
      if (!_disposed && _round > 0) {
        await debugLogStore.refresh();
        if (!_disposed) {
          _recordedLogContent = sliceRecordedDebugLog(
            beforeLogFiles,
            debugLogStore.files,
          );
        }
      }
      _isRecording = false;
      _activeNode = null;
      _activeRoute = null;
      _holdRemaining = null;
      if (!_disposed) {
        _phase = _statusError != null
            ? DialRecorderPhase.failed
            : DialRecorderPhase.done;
        _notify();
      }
    }

    if (_disposed) return;

    if (_autoShareFeedback &&
        _round > 0 &&
        _statusError == null &&
        onSubmitFeedback != null) {
      await shareFeedback();
    }
  }

  /// Stops an active recording immediately, cancelling any in-flight hold and
  /// closing the active dial session.
  void stop() {
    if (_cancelled ||
        (!_isRecording && _holdWake == null && _activeSession == null)) {
      return;
    }
    _cancelled = true;
    _detachActiveRouteListener();
    final wake = _holdWake;
    _holdWake = null;
    if (wake != null && !wake.isCompleted) {
      wake.complete();
    }
    final session = _activeSession;
    _activeSession = null;
    if (session != null) {
      _closeSessionSafely(session);
    }
    _notify();
  }

  /// Submits the recorded timeline and the debug log slice captured during the
  /// pass via [onSubmitFeedback].
  Future<void> shareFeedback() async {
    if (_isSubmittingFeedback || _disposed) return;
    final submitter = onSubmitFeedback;
    if (submitter == null) {
      _statusError = 'Feedback service is unavailable.';
      _notify();
      return;
    }

    _isSubmittingFeedback = true;
    _phase = DialRecorderPhase.submitting;
    _statusError = null;
    _notify();

    try {
      final payload = DialRecorderFeedbackPayload(
        message: '[dial-probe] $_onlineNodeCount node(s), $_round round(s)',
        diagnostics: _events.map((e) => e.formatLine()).join('\n'),
        knownNodes: (roomController.room?.nodes ?? const <RoomNode>[])
            .map((node) => node.name)
            .toList(growable: false),
        debugLogFileName: _recordedLogContent != null ? 'debug.log' : null,
        debugLogContent: _recordedLogContent,
        dialProbeRounds: _round,
      );

      await submitter(payload);
      if (_disposed) return;

      _feedbackSubmitted = true;
      _recordEvent('Shared diagnostics via Feedback');
    } catch (error) {
      if (_disposed) return;
      _statusError = '$error';
      _recordEvent('Feedback upload failed: $error');
    } finally {
      _isSubmittingFeedback = false;
      if (!_disposed && !_isRecording) {
        _phase = _statusError != null
            ? DialRecorderPhase.failed
            : DialRecorderPhase.done;
      }
      _notify();
    }
  }

  Future<void> _runNetcheck(RelayConfig relay) async {
    _phase = DialRecorderPhase.netcheck;
    _activeNode = null;
    _activeRoute = null;
    _holdRemaining = null;
    _notify();

    try {
      final result = await netcheckProbe.run(relay.host);
      if (_cancelled || _disposed) return;
      final nat = result.nat.isEmpty ? 'unknown' : result.nat;
      final external = result.external.isEmpty ? 'unknown' : result.external;
      final rttMs = result.relayRtt?.inMilliseconds;
      final rttText = rttMs != null ? '${rttMs}ms' : 'n/a';
      final region = result.relayRegion.isNotEmpty
          ? ' (${result.relayRegion})'
          : '';
      _recordEvent(
        'netcheck: nat=$nat external=$external relay=$rttText$region',
        rttMs: rttMs,
      );
    } catch (error) {
      if (_cancelled || _disposed) return;
      _recordEvent('netcheck failed: $error');
    }
  }

  Future<void> _runPing({
    required RoomNode node,
    required RelayConfig relay,
    required String keyPem,
    required String effectiveRelayHostKey,
  }) async {
    _phase = DialRecorderPhase.pinging;
    _activeNode = node.name;
    _activeRoute = null;
    _holdRemaining = null;
    _notify();

    try {
      final result = await pingProbe.run(
        relay: relay.endpoint,
        target: node.name,
        user: _relayUsername,
        keyPem: keyPem,
        relayHostKey: effectiveRelayHostKey,
      );
      if (_cancelled || _disposed) return;
      final best = result.best;
      _recordEvent(
        'ping ${node.name}: ${_formatPingSummary(result)}',
        node: node.name,
        routeKind: best?.route,
        rttMs: best?.avgMs.round(),
      );
    } catch (error) {
      if (_cancelled || _disposed) return;
      _recordEvent('ping ${node.name} failed: $error', node: node.name);
    }
  }

  Future<void> _holdNode({
    required RoomNode node,
    required RelayConfig relay,
    required String keyPem,
    required String effectiveRelayHostKey,
  }) async {
    final probe = dialProbe;
    if (probe == null) return;

    _phase = DialRecorderPhase.holding;
    _activeNode = node.name;
    _activeRoute = null;
    _holdRemaining = _holdDuration;
    _notify();

    DialProbeSession? session;
    try {
      session = await probe.connect(
        relayHost: relay.host,
        relayPort: relay.port,
        targetNode: node.name,
        keyPem: keyPem,
        relayHostKey: effectiveRelayHostKey,
        timeout: const Duration(seconds: 15),
      );
    } catch (error) {
      if (_cancelled || _disposed) return;
      _recordEvent('dial ${node.name} failed: $error', node: node.name);
      return;
    }

    if (_cancelled || _disposed) {
      _closeSessionSafely(session);
      return;
    }

    _activeSession = session;
    String? lastKind;
    bool? lastAmp;
    bool? lastLinkDown;

    final routeListenable = session.route;
    if (routeListenable != null) {
      void onRouteChanged() {
        if (_cancelled || _disposed) return;
        final route = routeListenable.value;
        if (route == null) return;
        _activeRoute = route;
        final isTransition =
            lastLinkDown == null ||
            route.linkDown != lastLinkDown ||
            (!route.linkDown &&
                (route.kind != lastKind || route.amp != lastAmp));
        if (isTransition) {
          lastKind = route.kind;
          lastAmp = route.amp;
          lastLinkDown = route.linkDown;
          final rttMs = route.rtt > Duration.zero
              ? route.rtt.inMilliseconds
              : null;
          final routeLabel =
              route.kind == TunnelRouteKind.peerRelay && route.amp
                  ? 'amp'
                  : route.kind;
          final msg = route.linkDown
              ? 'dial ${node.name}: link down ($routeLabel'
                    '${route.reconnect != null ? ' · ${route.reconnect!.summary}' : ''})'
              : 'dial ${node.name}: route=$routeLabel'
                    '${rttMs != null ? ' rtt=${rttMs}ms' : ''}';
          _recordEvent(
            msg,
            node: node.name,
            routeKind: route.kind,
            rttMs: rttMs,
          );
        } else {
          _notify();
        }
      }

      routeListenable.addListener(onRouteChanged);
      _detachRouteListener = () {
        try {
          routeListenable.removeListener(onRouteChanged);
        } catch (_) {
          // Ignore if session already disposed its route notifier.
        }
      };
      onRouteChanged();
    }

    final wake = Completer<void>();
    _holdWake = wake;
    var closedEarly = false;

    unawaited(
      session.done.then(
        (_) {
          closedEarly = true;
          if (!wake.isCompleted) wake.complete();
        },
        onError: (_) {
          closedEarly = true;
          if (!wake.isCompleted) wake.complete();
        },
      ),
    );

    final endTimer = Timer(_holdDuration, () {
      if (!wake.isCompleted) wake.complete();
    });
    final startedAt = _clock();
    Timer? tickTimer;
    if (_holdDuration > Duration.zero) {
      tickTimer = Timer.periodic(const Duration(seconds: 1), (_) {
        if (_cancelled || _disposed || wake.isCompleted) return;
        final elapsed = _clock().difference(startedAt);
        final remaining = _holdDuration - elapsed;
        _holdRemaining = remaining.isNegative ? Duration.zero : remaining;
        _notify();
      });
    }

    try {
      if (!_cancelled && !_disposed) {
        await wake.future;
      }
      if (closedEarly && !_cancelled && !_disposed) {
        final closeError = session.closeError;
        _recordEvent(
          closeError != null && closeError.isNotEmpty
              ? 'dial ${node.name}: closed early ($closeError)'
              : 'dial ${node.name}: closed early',
          node: node.name,
        );
      } else if (!_cancelled && !_disposed) {
        final route = _activeRoute;
        final rttMs = route != null && route.rtt > Duration.zero
            ? route.rtt.inMilliseconds
            : null;
        _recordEvent(
          'dial ${node.name}: hold complete (${_holdDuration.inSeconds}s)',
          node: node.name,
          routeKind: route?.kind,
          rttMs: rttMs,
        );
      }
    } finally {
      endTimer.cancel();
      tickTimer?.cancel();
      if (identical(_holdWake, wake)) {
        _holdWake = null;
      }
      _detachActiveRouteListener();
      if (identical(_activeSession, session)) {
        _activeSession = null;
      }
      _closeSessionSafely(session);
      _activeRoute = null;
      _holdRemaining = null;
      _notify();
    }
  }

  void _detachActiveRouteListener() {
    final detach = _detachRouteListener;
    _detachRouteListener = null;
    detach?.call();
  }

  void _closeSessionSafely(DialProbeSession session) {
    try {
      unawaited(session.close().catchError((_) {}));
    } catch (_) {}
  }

  Future<void> _applyWakelock(bool enabled) async {
    if (_wakelockHeld == enabled) return;
    _wakelockHeld = enabled;
    try {
      await _setWakelock(enabled);
    } catch (_) {
      // Never fail a recording pass because wakelock threw.
    }
  }

  void _recordEvent(
    String message, {
    String? node,
    String? routeKind,
    int? rttMs,
  }) {
    if (_events.length >= maxDialRecorderEvents) {
      _events.removeRange(0, _events.length - maxDialRecorderEvents + 1);
    }
    _events.add(
      DialRecorderEvent(
        timestamp: _clock(),
        message: message,
        node: node,
        routeKind: routeKind,
        rttMs: rttMs,
      ),
    );
    _notify();
  }

  String _formatPingSummary(PingResult ping) {
    final parts = <String>[];
    for (final routeName in pingRoutes) {
      final r = ping.routeNamed(routeName);
      if (r == null) continue;
      final label = r.displayRoute;
      if (r.isOk) {
        final ms = r.avgMs >= 100
            ? '${r.avgMs.round()}ms'
            : '${r.avgMs.toStringAsFixed(1)}ms';
        parts.add('$label=$ms');
      } else {
        parts.add('$label=${r.status}');
      }
    }
    if (parts.isEmpty) {
      return ping.verdict.isNotEmpty ? ping.verdict : 'no routes';
    }
    return parts.join(', ');
  }

  void _notify() {
    if (!_disposed) {
      notifyListeners();
    }
  }

  @override
  void dispose() {
    _disposed = true;
    stop();
    unawaited(_applyWakelock(false));
    super.dispose();
  }
}
