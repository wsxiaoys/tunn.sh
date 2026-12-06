import 'dart:async';
import 'dart:convert';

import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:dartssh2/dartssh2.dart';

/// The byte channel a [TunnCtrlClient] speaks the JSON-lines protocol over: a
/// `direct-tcpip` forward to `tunn.ctrl:0`. Abstracted from [SSHForwardChannel]
/// so the client is unit-testable without a real SSH connection.
abstract interface class TunnCtrlTransport {
  /// Bytes received from the node.
  Stream<List<int>> get incoming;

  /// Writes one request to the node.
  void send(List<int> data);

  /// Closes the channel.
  Future<void> close();
}

/// Adapts an [SSHForwardChannel] (the `direct-tcpip` forward to `tunn.ctrl:0`)
/// to [TunnCtrlTransport].
class SshForwardChannelTransport implements TunnCtrlTransport {
  SshForwardChannelTransport(this._channel);

  final SSHForwardChannel _channel;

  @override
  Stream<List<int>> get incoming => _channel.stream;

  @override
  void send(List<int> data) => _channel.sink.add(data);

  @override
  Future<void> close() => _channel.close();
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
    this.onClosed,
  });

  final TunnCtrlTransport _transport;
  final Duration requestTimeout;

  /// Invoked once when the client transitions to closed (EOF, stream error,
  /// write error, or explicit [close]).
  final void Function()? onClosed;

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

  /// The active terminal's state snapshot (`{"op":"state"}`): cwd, node stats,
  /// the attached muxer and its tabs. Null when unavailable.
  Future<TermState?> fetchState() async {
    return _stateOf(await _request(const {'op': 'state'}));
  }

  /// Runs one tab [action] on the attached muxer (`{"op":"tab",...}`) and
  /// returns the node's updated state, or null on an `{"error":...}` reply or
  /// any other failure. [id] addresses `select` / `close`; [workspace] scopes
  /// a native workspace (`herdr` / `tuios`); [cwd] sets the starting directory
  /// for `new`; [harness] starts a coding agent in it (`claude` / `codex` /
  /// `opencode` / `pi` / `antigravity`), empty for a plain shell. Optional
  /// fields are omitted when empty.
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? cwd,
    String? harness,
  }) async {
    return _stateOf(
      await _request({
        'op': 'tab',
        'action': action.wireName,
        if (id != null && id.isNotEmpty) 'id': id,
        if (workspace != null && workspace.isNotEmpty) 'workspace': workspace,
        if (cwd != null && cwd.isNotEmpty) 'cwd': cwd,
        if (harness != null && harness.isNotEmpty) 'harness': harness,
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

  TermState? _stateOf(Map<String, dynamic>? response) {
    if (response == null || response.containsKey('error')) {
      return null;
    }
    return TermState.fromJson(response);
  }

  Future<Map<String, dynamic>?> _request(Map<String, String> body) {
    if (_closed) {
      return Future<Map<String, dynamic>?>.value();
    }
    final request = _PendingRequest(body);
    _queue.add(request);
    _ensureListening();
    _pump();
    return request.completer.future;
  }

  void _ensureListening() {
    if (_subscription != null) {
      return;
    }
    _subscription = _transport.incoming.listen(
      _onData,
      onError: (_) => _close(),
      onDone: _close,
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
    } catch (_) {
      // A write error means the underlying channel is broken; close the client
      // so the session clears it and re-opens `tunn.ctrl:0` on the next call.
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
    _settle(decoded);
  }

  void _onTimeout(_PendingRequest request) {
    if (_closed ||
        _queue.isEmpty ||
        request != _queue.first ||
        request.completer.isCompleted) {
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
  void _close() {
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
    DateTime Function()? clock,
  }) : _clock = clock ?? DateTime.now;

  final Future<TunnCtrlTransport> Function() openTransport;
  final Duration initialRetryDelay;
  final Duration maxRetryDelay;
  final Duration requestTimeout;
  final DateTime Function() _clock;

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

  Future<TermState?> fetchState() async => (await _ctrl())?.fetchState();

  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? cwd,
    String? harness,
  }) async => (await _ctrl())?.tabAction(
    action,
    id: id,
    workspace: workspace,
    cwd: cwd,
    harness: harness,
  );

  Future<void> focus() async {
    try {
      await (await _ctrl())?.focus();
    } catch (_) {
      // Best-effort.
    }
  }

  Future<void> blur() async {
    try {
      await (await _ctrl())?.blur();
    } catch (_) {
      // Best-effort.
    }
  }

  Future<TunnCtrlClient?> _ctrl() {
    if (_closed) {
      return Future<TunnCtrlClient?>.value();
    }
    final existing = _client;
    if (existing != null) {
      if (!existing.isClosed) {
        return Future<TunnCtrlClient?>.value(existing);
      }
      _client = null;
    }
    if (isBackedOff) {
      return Future<TunnCtrlClient?>.value();
    }
    return _opening ??= _open().whenComplete(() {
      _opening = null;
    });
  }

  Future<TunnCtrlClient?> _open() async {
    try {
      final transport = await openTransport();
      if (_closed) {
        unawaited(transport.close().catchError((Object _) {}));
        return null;
      }
      late final TunnCtrlClient created;
      created = TunnCtrlClient(
        transport,
        requestTimeout: requestTimeout,
        onClosed: () {
          if (identical(_client, created)) {
            _client = null;
          }
        },
      );
      _client = created;
      _retryAttempt = 0;
      _nextRetryAt = null;
      return created;
    } catch (_) {
      final shift = _retryAttempt.clamp(0, 10);
      final rawDelay = initialRetryDelay * (1 << shift);
      final delay = rawDelay > maxRetryDelay ? maxRetryDelay : rawDelay;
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
