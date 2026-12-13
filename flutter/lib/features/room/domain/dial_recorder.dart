import 'dart:async';
import 'dart:convert';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/feedback/domain/feedback_models.dart';
import 'package:tunn_app/features/feedback/domain/feedback_redactor.dart';
import 'package:tunn_app/features/feedback/domain/feedback_service.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:wakelock_plus/wakelock_plus.dart';

/// The relay's SSH username for ping and dial probes.
const String _relayUsername = 'tunn.sh';

/// Maximum number of timeline events retained in memory during long loop runs.
const int maxDialRecorderEvents = 1000;

/// Parsed launch options from a `tunn://network-diagnostic` deep link.
@immutable
class NetworkDiagnosticDeepLink {
  const NetworkDiagnosticDeepLink({
    this.autoStart = false,
    this.holdDuration,
    this.loop,
    this.autoShareFeedback,
  });

  final bool autoStart;
  final Duration? holdDuration;
  final bool? loop;
  final bool? autoShareFeedback;
}

/// Parses a `tunn://network-diagnostic` deep link (case-insensitive
/// scheme/host, optional trailing slash).
///
/// Supported query parameters:
/// - `start`: `1` or `true` to auto-start recording on open (default `false`)
/// - `hold`: integer seconds clamped to `5..300`
/// - `loop`: `1|true|0|false`
/// - `share`: `1|true|0|false`
NetworkDiagnosticDeepLink? parseNetworkDiagnosticDeepLink(String rawUrl) {
  final trimmed = rawUrl.trim();
  if (trimmed.isEmpty) return null;
  final uri = Uri.tryParse(trimmed);
  if (uri == null) return null;

  final scheme = uri.scheme.toLowerCase();
  final host = uri.host.toLowerCase();
  final path = uri.path.toLowerCase();
  if (scheme != 'tunn' ||
      host != 'network-diagnostic' ||
      (path.isNotEmpty && path != '/')) {
    return null;
  }

  final Map<String, String> params;
  try {
    params = uri.queryParameters;
  } on FormatException {
    return null;
  }
  final holdSeconds = int.tryParse(params['hold']?.trim() ?? '');
  final holdDuration = holdSeconds != null
      ? Duration(seconds: holdSeconds.clamp(5, 300))
      : null;

  return NetworkDiagnosticDeepLink(
    autoStart: _parseBoolQuery(params['start']) ?? false,
    holdDuration: holdDuration,
    loop: _parseBoolQuery(params['loop']),
    autoShareFeedback: _parseBoolQuery(params['share']),
  );
}

bool? _parseBoolQuery(String? raw) {
  if (raw == null) return null;
  return switch (raw.trim().toLowerCase()) {
    '1' || 'true' => true,
    '0' || 'false' => false,
    _ => null,
  };
}

/// Current execution phase of [DialRecorderController].
enum DialRecorderPhase {
  idle,
  netcheck,
  pinging,
  holding,
  submitting,
  done,
  failed,
}

/// One timestamped diagnostic entry in the dial recorder's live timeline.
@immutable
class DialRecorderEvent {
  const DialRecorderEvent({
    required this.timestamp,
    required this.message,
    this.node,
    this.routeKind,
    this.rttMs,
  });

  final DateTime timestamp;
  final String message;
  final String? node;
  final String? routeKind;
  final int? rttMs;

  /// Formats this event as a single monospace diagnostic line (`HH:MM:SS.mmm ...`).
  String formatLine() {
    final hh = timestamp.hour.toString().padLeft(2, '0');
    final mm = timestamp.minute.toString().padLeft(2, '0');
    final ss = timestamp.second.toString().padLeft(2, '0');
    final ms = timestamp.millisecond.toString().padLeft(3, '0');
    return '$hh:$mm:$ss.$ms $message';
  }
}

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
/// 3. For each online node, runs `tunn ping` and holds a lightweight [TunnDial]
///    session for [holdDuration] to exercise `relay-first`, `peer-relay`,
///    background path upgrades, degrade, and resume while recording live route
///    transitions.
/// 4. Refreshes [DebugLogStore] and optionally auto-submits the timeline and
///    rotated debug log via [FeedbackService].
class DialRecorderController extends ChangeNotifier {
  DialRecorderController({
    required this.roomController,
    required this.netcheckProbe,
    required this.pingProbe,
    required this.debugLogStore,
    this.tunnDial,
    this.feedbackService,
    this.screenshotSignal,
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
  final TunnDial? tunnDial;
  final DebugLogStore debugLogStore;
  final FeedbackService? feedbackService;
  final ScreenshotSignal? screenshotSignal;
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
  bool _feedbackSubmitted = false;
  bool _isSubmittingFeedback = false;

  int _onlineNodeCount = 0;
  bool _cancelled = false;
  bool _disposed = false;
  bool _wakelockHeld = false;
  Completer<void>? _holdWake;
  SSHSocket? _activeSocket;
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
    _feedbackSubmitted = false;
    _onlineNodeCount = 0;
    _notify();

    await _applyWakelock(true);

    try {
      if (_cancelled || _disposed) return;

      if (!debugLogStore.enabled) {
        debugLogStore.setEnabled(true);
        _recordEvent('Enabled debug log capture');
      }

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

      if (tunnDial == null) {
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

          if (tunnDial != null) {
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

    await debugLogStore.refresh();
    if (_disposed) return;

    if (_autoShareFeedback &&
        _round > 0 &&
        _statusError == null &&
        feedbackService != null) {
      await shareFeedback();
    }
  }

  /// Stops an active recording immediately, cancelling any in-flight hold and
  /// closing the active dial socket.
  void stop() {
    if (_cancelled ||
        (!_isRecording && _holdWake == null && _activeSocket == null)) {
      return;
    }
    _cancelled = true;
    _detachActiveRouteListener();
    final wake = _holdWake;
    _holdWake = null;
    if (wake != null && !wake.isCompleted) {
      wake.complete();
    }
    final socket = _activeSocket;
    _activeSocket = null;
    if (socket != null) {
      _closeSocketSafely(socket);
    }
    _notify();
  }

  /// Submits the recorded timeline and latest `debug.log` via [feedbackService].
  Future<void> shareFeedback() async {
    if (_isSubmittingFeedback || _disposed) return;
    final service = feedbackService;
    if (service == null) {
      _statusError = 'Feedback service is unavailable.';
      _notify();
      return;
    }

    _isSubmittingFeedback = true;
    _phase = DialRecorderPhase.submitting;
    _statusError = null;
    _notify();

    try {
      await debugLogStore.refresh();
      if (_disposed) return;

      DeviceFeedbackInfo? deviceInfo;
      final signal = screenshotSignal;
      if (signal != null) {
        try {
          deviceInfo = await signal.getDeviceInfo();
        } catch (_) {
          deviceInfo = null;
        }
      }
      if (_disposed) return;

      final redactor = FeedbackRedactor(
        knownNodes: (roomController.room?.nodes ?? const <RoomNode>[]).map(
          (node) => node.name,
        ),
      );
      final redactedDiagnostics = redactor.redact(
        _events.map((e) => e.formatLine()).join('\n'),
      );
      final submission = FeedbackSubmission(
        message: '[dial-probe] $_onlineNodeCount node(s), $_round round(s)',
        deviceInfo: deviceInfo,
        diagnostics: redactedDiagnostics,
        debugLog: _buildDebugLogAttachment(redactor),
      );

      await service.submit(submission);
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
    final dial = tunnDial;
    if (dial == null) return;

    _phase = DialRecorderPhase.holding;
    _activeNode = node.name;
    _activeRoute = null;
    _holdRemaining = _holdDuration;
    _notify();

    final target = TunnDialTarget(
      relay: relay.host,
      relayPort: relay.port,
      target: node.name.endsWith('.tunn') ? node.name : '${node.name}.tunn',
      relayHostKey: effectiveRelayHostKey,
    );

    SSHSocket? socket;
    try {
      socket = await dial.connect(
        target,
        keyPem: keyPem,
        timeout: const Duration(seconds: 15),
      );
    } catch (error) {
      if (_cancelled || _disposed) return;
      _recordEvent('dial ${node.name} failed: $error', node: node.name);
      return;
    }

    if (_cancelled || _disposed) {
      _closeSocketSafely(socket);
      return;
    }

    _activeSocket = socket;
    String? lastKind;
    TunnelLink? lastLink;

    if (socket is TunnDialSocket) {
      final dialSocket = socket;
      void onRouteChanged() {
        if (_cancelled || _disposed) return;
        final route = dialSocket.route.value;
        if (route == null) return;
        _activeRoute = route;
        final isTransition =
            lastKind == null ||
            route.kind != lastKind ||
            route.link != lastLink;
        if (isTransition) {
          lastKind = route.kind;
          lastLink = route.link;
          final rttMs = route.rtt > Duration.zero
              ? route.rtt.inMilliseconds
              : null;
          final msg = route.linkDown
              ? 'dial ${node.name}: link down (${route.kind}'
                    '${route.reconnect != null ? ' · ${route.reconnect!.summary}' : ''})'
              : 'dial ${node.name}: route=${route.kind}'
                    '${rttMs != null ? ' rtt=${rttMs}ms' : ''}';
          _recordEvent(msg, node: node.name, routeKind: route.kind, rttMs: rttMs);
        } else {
          _notify();
        }
      }

      dialSocket.route.addListener(onRouteChanged);
      _detachRouteListener = () {
        try {
          dialSocket.route.removeListener(onRouteChanged);
        } catch (_) {
          // Ignore if socket already disposed its route notifier.
        }
      };
      onRouteChanged();
    }

    final wake = Completer<void>();
    _holdWake = wake;
    var closedEarly = false;

    unawaited(
      socket.done.then(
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
        final closeError = socket is TunnDialSocket ? socket.closeError : null;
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
      if (identical(_activeSocket, socket)) {
        _activeSocket = null;
      }
      _closeSocketSafely(socket);
      _activeRoute = null;
      _holdRemaining = null;
      _notify();
    }
  }

  DebugLogAttachment? _buildDebugLogAttachment(FeedbackRedactor redactor) {
    final files = debugLogStore.files;
    if (files.isEmpty) return null;
    final file = files.firstWhere(
      (f) => f.name == 'debug.log',
      orElse: () => files.first,
    );
    final rawContent = file.content;
    if (rawContent.isEmpty) return null;
    final redactedContent = redactor.redact(rawContent);
    final rawBytes = utf8.encode(redactedContent);
    if (rawBytes.length <= maxFeedbackDebugLogBytes) {
      return DebugLogAttachment(
        fileName: file.name,
        sizeBytes: rawBytes.length,
        content: redactedContent,
      );
    }
    var start = rawBytes.length - maxFeedbackDebugLogBytes;
    while (start < rawBytes.length && (rawBytes[start] & 0xC0) == 0x80) {
      start++;
    }
    final tailBytes = rawBytes.sublist(start);
    final truncated = utf8.decode(tailBytes, allowMalformed: true);
    final finalBytes = utf8.encode(truncated);
    return DebugLogAttachment(
      fileName: file.name,
      sizeBytes: finalBytes.length,
      content: truncated,
    );
  }

  void _detachActiveRouteListener() {
    final detach = _detachRouteListener;
    _detachRouteListener = null;
    detach?.call();
  }

  void _closeSocketSafely(SSHSocket socket) {
    try {
      unawaited(
        socket.close().catchError((_) {
          try {
            socket.destroy();
          } catch (_) {}
        }),
      );
    } catch (_) {
      try {
        socket.destroy();
      } catch (_) {}
    }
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
      if (r.isOk) {
        final ms = r.avgMs >= 100
            ? '${r.avgMs.round()}ms'
            : '${r.avgMs.toStringAsFixed(1)}ms';
        parts.add('$routeName=$ms');
      } else {
        parts.add('$routeName=${r.status}');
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
