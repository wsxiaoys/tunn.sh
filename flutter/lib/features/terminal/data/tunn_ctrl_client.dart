import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';
import 'dart:typed_data';

import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/native/tunn_ffi_isolate_ops.dart';
import 'package:tunn_app/core/native/tunn_ssh_backend.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/ssh/tunn_ssh_protocol.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

/// The byte channel a [TunnCtrlClient] speaks the JSON-lines protocol over: a
/// `direct-tcpip` forward to `tunn.ctrl:0`. Abstracted from FFI so the client
/// is unit-testable without a real SSH connection.
abstract interface class TunnCtrlTransport {
  /// Bytes received from the node.
  Stream<List<int>> get incoming;

  /// Writes one request to the node.
  void send(List<int> data);

  /// Closes the channel.
  Future<void> close();
}

/// Adapts `cmd/libtunn`'s `tunn_ssh_ctrl_open`/`write`/`close` `direct-tcpip`
/// stream to [TunnCtrlTransport].
class NativeCtrlTransport implements TunnCtrlTransport {
  NativeCtrlTransport._(this._backend, this._ctrlId, this._receivePort) {
    _portSub = _receivePort.listen(_handlePortMessage);
  }

  /// Opens a `direct-tcpip` channel to `tunn.ctrl:0` on live SSH session
  /// [sessionId] (offloaded via `TunnFfiWorkerPool` for real FFI backends).
  static Future<NativeCtrlTransport> open({
    required TunnSshBackend backend,
    required int sessionId,
    Pointer<Void>? dartApi,
    ReceivePort Function()? createReceivePort,
  }) async {
    final receivePort = (createReceivePort ?? ReceivePort.new)();
    final int ctrlId;
    try {
      final reply = await sshCtrlOpenOffUiThread(
        backend,
        sessionId: sessionId,
        dartPort: receivePort.sendPort.nativePort,
        dartApi: dartApi ?? NativeApi.initializeApiDLData,
      );
      ctrlId = parseTunnSshCtrlOpen(reply);
    } catch (_) {
      receivePort.close();
      rethrow;
    }
    return NativeCtrlTransport._(backend, ctrlId, receivePort);
  }

  final TunnSshBackend _backend;
  final int _ctrlId;
  final ReceivePort _receivePort;
  final StreamController<Uint8List> _incomingController =
      StreamController<Uint8List>();
  StreamSubscription<dynamic>? _portSub;
  bool _closed = false;

  void _handlePortMessage(dynamic message) {
    if (_closed) return;
    if (message is Uint8List) {
      if (message.isNotEmpty && !_incomingController.isClosed) {
        _incomingController.add(message);
      }
      return;
    }
    if (message is String) {
      final event = parseTunnSshEvent(message);
      if (event is TunnSshClosedEvent) {
        _closeLocal();
      }
    }
  }

  void _closeLocal() {
    if (_closed) return;
    _closed = true;
    final sub = _portSub;
    _portSub = null;
    if (sub != null) {
      unawaited(sub.cancel());
    }
    _receivePort.close();
    if (!_incomingController.isClosed) {
      unawaited(_incomingController.close());
    }
  }

  @override
  Stream<List<int>> get incoming => _incomingController.stream;

  @override
  void send(List<int> data) {
    if (_closed) {
      throw StateError('Control channel is closed.');
    }
    if (data.isEmpty) return;
    final bytes = data is Uint8List ? data : Uint8List.fromList(data);
    final rc = _backend.ctrlWrite(_ctrlId, bytes);
    if (rc < 0) {
      _closeLocal();
      throw StateError('Control channel write failed ($rc).');
    }
  }

  @override
  Future<void> close() async {
    if (_closed) return;
    _closeLocal();
    _backend.ctrlClose(_ctrlId);
  }
}

/// Speaks the node's JSON-lines control protocol: one request object per line
/// (`{"op":"state"}`, `{"op":"tab",...}`, `{"op":"focus"}`, `{"op":"blur"}`),
/// one response object per line. Requests are serialized one at a time so
/// concurrent callers can never interleave responses; a malformed line, an
/// `{"error":...}` reply, EOF, or a timeout resolves the pending request with
/// null and never throws.
class TunnCtrlClient {
  TunnCtrlClient(
    this._transport, {
    this.requestTimeout = const Duration(seconds: 5),
    this.maxConsecutiveTimeouts = 2,
    this.onClosed,
    this.eventSink,
  });

  final TunnCtrlTransport _transport;
  final Duration requestTimeout;

  /// Number of consecutive request timeouts (with no intervening response)
  /// before the client closes and recycles the underlying channel.
  final int maxConsecutiveTimeouts;

  /// Invoked once when the client transitions to closed (EOF, stream error,
  /// write error, or explicit [close]).
  final void Function()? onClosed;
  final TerminalEventSink? eventSink;

  final List<_PendingRequest> _queue = [];
  final List<int> _lineBuffer = [];
  StreamSubscription<List<int>>? _subscription;
  bool _busy = false;
  bool _closed = false;

  /// Whether this client has been closed and can no longer carry requests.
  bool get isClosed => _closed;

  /// The number of timed-out requests whose late replies are still expected on
  /// the ordered channel; each such reply is dropped so it cannot answer the
  /// next request.
  int _pendingDrops = 0;

  /// Consecutive request timeouts with no reply received from the node.
  int _consecutiveTimeouts = 0;

  /// The active terminal's state snapshot (`{"op":"state"}`): cwd, node stats,
  /// the attached muxer and its tabs. Null when unavailable.
  Future<TermState?> fetchState() async {
    return _stateOf(await _request(const {'op': 'state'}));
  }

  /// Runs one tab [action] on the attached muxer (`{"op":"tab",...}`) and
  /// returns the node's updated state, or null on an `{"error":...}` reply or
  /// any other failure. [id] addresses `select` / `close`; [cwd] sets the
  /// starting directory for `new`; [harness] starts a coding agent in it
  /// (`claude` / `codex` / `opencode` / `pi` / `antigravity`), empty for a
  /// plain shell; [prompt] sends an optional initial interactive prompt
  /// (trimmed, omitted when empty). Optional fields are omitted when empty.
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  }) async {
    final trimmedPrompt = prompt?.trim();
    final trimmedWorkspace = workspace?.trim();
    final wireCwd = (cwd != null && cwd.isNotEmpty)
        ? formatRemotePathForWireCwd(cwd, isWindows: false)
        : null;
    return _stateOf(
      await _request({
        'op': 'tab',
        'action': action.wireName,
        if (id != null && id.isNotEmpty) 'id': id,
        if (wireCwd != null && wireCwd.isNotEmpty) 'cwd': wireCwd,
        if (harness != null && harness.isNotEmpty) 'harness': harness,
        if (trimmedPrompt != null && trimmedPrompt.isNotEmpty)
          'prompt': trimmedPrompt,
        if (trimmedWorkspace != null && trimmedWorkspace.isNotEmpty)
          'workspace': trimmedWorkspace,
      }),
    );
  }

  /// Signals that the terminal gained focus (`{"op":"focus"}`). Best-effort:
  /// swallows errors and `"unknown op"` replies from older nodes without
  /// closing the control channel.
  Future<void> focus() async {
    await _request(const {'op': 'focus'});
  }

  /// Signals that the terminal lost focus (`{"op":"blur"}`). Best-effort:
  /// swallows errors and `"unknown op"` replies from older nodes without
  /// closing the control channel.
  Future<void> blur() async {
    await _request(const {'op': 'blur'});
  }

  /// Releases remote size control (`{"op":"release_size"}`). Best-effort:
  /// swallows errors and `"unknown op"` replies from older nodes without
  /// closing the control channel.
  Future<void> releaseSize() async {
    await _request(const {'op': 'release_size'});
  }

  TermState? _stateOf(Map<String, dynamic>? response) {
    if (response == null || response.containsKey('error')) {
      return null;
    }
    return TermState.fromJson(response);
  }

  void _emit(String kind, Map<String, Object?> fields) {
    final sink = eventSink;
    if (sink == null) return;
    try {
      sink(
        TerminalEvent(
          timestamp: DateTime.now(),
          kind: kind,
          fields: fields,
        ),
      );
    } catch (_) {}
  }

  Future<Map<String, dynamic>?> _request(Map<String, String> body) {
    final op = body['op'];
    if (_closed) {
      _emit('ctrl_error', {'op': op, 'error': 'client closed'});
      return Future<Map<String, dynamic>?>.value();
    }
    final stopwatch = eventSink == null ? null : (Stopwatch()..start());
    final request = _PendingRequest(body);
    _queue.add(request);
    _ensureListening();
    _pump();
    if (eventSink == null) {
      return request.completer.future;
    }
    return request.completer.future.then((response) {
      stopwatch!.stop();
      final hasError = response != null && response.containsKey('error');
      final ok = response != null && !hasError;
      final error = hasError
          ? response['error']?.toString()
          : (ok ? null : request.failureReason);
      _emit('ctrl_req', {
        'op': op ?? '',
        'ok': ok,
        'ms': stopwatch.elapsedMilliseconds,
        'error': error,
      });
      return response;
    });
  }

  void _ensureListening() {
    if (_subscription != null) {
      return;
    }
    _subscription = _transport.incoming.listen(
      _onData,
      onError: (Object error) => _close(reason: error.toString()),
      onDone: () => _close(reason: 'eof'),
      cancelOnError: true,
    );
  }

  void _pump() {
    if (_busy || _closed || _queue.isEmpty) {
      return;
    }
    _busy = true;
    final request = _queue.first;
    request.timer = Timer(requestTimeout, () => _onTimeout(request));
    try {
      _transport.send(utf8.encode('${jsonEncode(request.body)}\n'));
    } catch (error) {
      // A write error means the underlying channel is broken; close the client
      // so the session clears it and re-opens `tunn.ctrl:0` on the next call.
      final errorText = error.toString();
      request.failureReason = errorText;
      _emit('ctrl_error', {'op': request.body['op'], 'error': errorText});
      unawaited(close());
    }
  }

  void _onData(List<int> chunk) {
    for (final byte in chunk) {
      if (byte == 0x0a) {
        final line = utf8.decode(_lineBuffer, allowMalformed: true);
        _lineBuffer.clear();
        _handleLine(line);
      } else {
        _lineBuffer.add(byte);
      }
    }
  }

  void _handleLine(String line) {
    final trimmed = line.trim();
    if (trimmed.isEmpty) {
      return;
    }
    Map<String, dynamic>? decoded;
    try {
      final value = jsonDecode(trimmed);
      if (value is Map<String, dynamic>) {
        decoded = value;
      }
    } catch (_) {
      decoded = null;
    }
    if (decoded == null && _pendingDrops == 0 && _queue.isNotEmpty) {
      _queue.first.failureReason ??= 'malformed json';
    }
    _settle(decoded);
  }

  void _onTimeout(_PendingRequest request) {
    if (_closed ||
        _queue.isEmpty ||
        request != _queue.first ||
        request.completer.isCompleted) {
      return;
    }
    _consecutiveTimeouts += 1;
    request.failureReason = 'timeout';
    if (maxConsecutiveTimeouts > 0 &&
        _consecutiveTimeouts >= maxConsecutiveTimeouts) {
      // Repeated timeouts with no response indicate a wedged control stream;
      // close the client and transport so TunnCtrlChannel opens a fresh stream
      // instead of timing out indefinitely on the same dead channel.
      _emit('ctrl_error', {
        'op': request.body['op'],
        'error': 'consecutive timeouts ($_consecutiveTimeouts)',
      });
      _close(reason: 'timeout');
      unawaited(_transport.close().catchError((Object _) {}));
      return;
    }
    // Stop waiting; keep the channel paired by dropping the eventual (late)
    // reply instead of letting it answer the next request.
    _queue.removeAt(0);
    _busy = false;
    _pendingDrops += 1;
    request.completer.complete(null);
    _pump();
  }

  /// Completes the head request with [response] and starts the next one.
  void _settle(Map<String, dynamic>? response) {
    if (_closed) {
      return;
    }
    _consecutiveTimeouts = 0;
    if (_pendingDrops > 0) {
      _pendingDrops -= 1;
      _pump();
      return;
    }
    if (_queue.isEmpty) {
      return;
    }
    final request = _queue.removeAt(0);
    request.timer?.cancel();
    _busy = false;
    if (!request.completer.isCompleted) {
      request.completer.complete(response);
    }
    _pump();
  }

  /// Closes the client, resolving every pending request with null. Safe to
  /// call repeatedly.
  void _close({String? reason}) {
    if (_closed) {
      return;
    }
    _closed = true;
    _busy = false;
    unawaited(_subscription?.cancel());
    _subscription = null;
    final pending = List<_PendingRequest>.of(_queue);
    _queue.clear();
    for (final request in pending) {
      request.timer?.cancel();
      request.failureReason ??= reason ?? 'closed';
      if (!request.completer.isCompleted) {
        request.completer.complete(null);
      }
    }
    onClosed?.call();
  }

  /// Closes the channel and resolves any pending request with null.
  Future<void> close() async {
    _close();
    try {
      await _transport.close();
    } catch (_) {
      // The channel is being discarded; a close failure is not actionable.
    }
  }
}

class _PendingRequest {
  _PendingRequest(this.body);

  final Map<String, String> body;
  final Completer<Map<String, dynamic>?> completer =
      Completer<Map<String, dynamic>?>();
  Timer? timer;
  String? failureReason;
}

/// Manages a lazily-opened [TunnCtrlClient] over `tunn.ctrl:0` with bounded
/// exponential backoff on open failures (1s → 2s → 4s → 8s → 15s max) and
/// automatic re-open after EOF, stream errors, or write errors. A transient
/// `forwardLocal('tunn.ctrl', 0)` failure never permanently disables the
/// control channel.
class TunnCtrlChannel {
  TunnCtrlChannel({
    required this.openTransport,
    this.initialRetryDelay = const Duration(seconds: 1),
    this.maxRetryDelay = const Duration(seconds: 15),
    this.requestTimeout = const Duration(seconds: 5),
    this.openTimeout = const Duration(seconds: 5),
    this.maxConsecutiveTimeouts = 2,
    DateTime Function()? clock,
    this.eventSink,
  }) : _clock = clock ?? DateTime.now;

  final Future<TunnCtrlTransport> Function() openTransport;
  final Duration initialRetryDelay;
  final Duration maxRetryDelay;
  final Duration requestTimeout;
  final Duration openTimeout;
  final int maxConsecutiveTimeouts;
  final DateTime Function() _clock;
  final TerminalEventSink? eventSink;

  TunnCtrlClient? _client;
  Future<TunnCtrlClient?>? _opening;
  bool _closed = false;
  int _retryAttempt = 0;
  DateTime? _nextRetryAt;

  /// Whether a backoff window is currently suppressing open retries.
  bool get isBackedOff {
    final next = _nextRetryAt;
    return next != null && _clock().isBefore(next);
  }

  /// Clears retry backoff so the next control request attempts to open
  /// `tunn.ctrl:0` immediately (e.g. on foreground resume or a user-initiated
  /// tab action).
  void resetBackoff() {
    _retryAttempt = 0;
    _nextRetryAt = null;
  }

  void _emit(String kind, Map<String, Object?> fields) {
    final sink = eventSink;
    if (sink == null) return;
    try {
      sink(
        TerminalEvent(
          timestamp: DateTime.now(),
          kind: kind,
          fields: fields,
        ),
      );
    } catch (_) {}
  }

  Future<TermState?> fetchState() async {
    final client = await _acquireClient('state');
    if (client == null) {
      return null;
    }
    try {
      return await client.fetchState();
    } catch (error) {
      _emit('ctrl_error', {'op': 'state', 'error': error.toString()});
      rethrow;
    }
  }

  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  }) async {
    final client = await _acquireClient('tab');
    if (client == null) {
      return null;
    }
    try {
      return await client.tabAction(
        action,
        id: id,
        cwd: cwd,
        harness: harness,
        prompt: prompt,
        workspace: workspace,
      );
    } catch (error) {
      _emit('ctrl_error', {'op': 'tab', 'error': error.toString()});
      rethrow;
    }
  }

  Future<void> focus() async {
    final client = await _acquireClient('focus');
    if (client == null) {
      return;
    }
    try {
      await client.focus();
    } catch (error) {
      _emit('ctrl_error', {'op': 'focus', 'error': error.toString()});
      // Best-effort.
    }
  }

  Future<void> blur() async {
    final client = await _acquireClient('blur');
    if (client == null) {
      return;
    }
    try {
      await client.blur();
    } catch (error) {
      _emit('ctrl_error', {'op': 'blur', 'error': error.toString()});
      // Best-effort.
    }
  }

  Future<void> releaseSize() async {
    final client = await _acquireClient('release_size');
    if (client == null) {
      return;
    }
    try {
      await client.releaseSize();
    } catch (error) {
      _emit('ctrl_error', {'op': 'release_size', 'error': error.toString()});
      // Best-effort.
    }
  }

  Future<TunnCtrlClient?> _acquireClient(String op) async {
    if (_closed) {
      _emit('ctrl_error', {'op': op, 'error': 'channel closed'});
      return null;
    }
    final existing = _client;
    if (existing != null) {
      if (!existing.isClosed) {
        return existing;
      }
      _client = null;
    }
    if (isBackedOff) {
      _emit('ctrl_error', {'op': op, 'error': 'backed off'});
      return null;
    }
    final client = await (_opening ??= _open().whenComplete(() {
      _opening = null;
    }));
    if (client == null) {
      _emit('ctrl_error', {'op': op, 'error': 'channel unavailable'});
    }
    return client;
  }

  Future<TunnCtrlClient?> _open() async {
    Future<TunnCtrlTransport>? openFuture;
    var timedOut = false;
    try {
      openFuture = openTransport();
      final transport = await openFuture.timeout(
        openTimeout,
        onTimeout: () {
          timedOut = true;
          throw TimeoutException('tunn.ctrl open timed out', openTimeout);
        },
      );
      if (_closed) {
        unawaited(transport.close().catchError((Object _) {}));
        return null;
      }
      late final TunnCtrlClient created;
      created = TunnCtrlClient(
        transport,
        requestTimeout: requestTimeout,
        maxConsecutiveTimeouts: maxConsecutiveTimeouts,
        onClosed: () {
          if (identical(_client, created)) {
            _client = null;
          }
        },
        eventSink: eventSink,
      );
      _client = created;
      _emit('ctrl_open', const {'ok': true, 'error': null});
      if (_retryAttempt > 0) {
        _emit('ctrl_recovered', {'attempts': _retryAttempt});
      }
      _retryAttempt = 0;
      _nextRetryAt = null;
      return created;
    } catch (error) {
      if (timedOut && openFuture != null) {
        // Dispose any late-resolving transport so a hung forwardLocal does not
        // leak an orphaned SSH channel after openTimeout.
        unawaited(
          openFuture.then(
            (transport) => transport.close().catchError((Object _) {}),
            onError: (Object _) {},
          ),
        );
      }
      final errorText = error.toString();
      _emit('ctrl_open', {'ok': false, 'error': errorText});
      final shift = _retryAttempt.clamp(0, 10);
      final rawDelay = initialRetryDelay * (1 << shift);
      final delay = rawDelay > maxRetryDelay ? maxRetryDelay : rawDelay;
      _emit('ctrl_degraded', {
        'reason': errorText,
        'backoff_ms': delay.inMilliseconds,
      });
      _retryAttempt += 1;
      _nextRetryAt = _clock().add(delay);
      return null;
    }
  }

  Future<void> close() async {
    if (_closed) {
      return;
    }
    _closed = true;
    final client = _client;
    _client = null;
    if (client != null) {
      await client.close();
    }
  }
}
