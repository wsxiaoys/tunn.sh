import 'dart:async';
import 'dart:convert';

import 'package:conduit/features/alerts/domain/alert_prefs.dart';
import 'package:conduit/features/terminal/domain/conversation.dart';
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
/// (`{"op":"state"}`, `{"op":"tab",...}`), one response object per line.
/// Requests are serialized one at a time so concurrent callers can never
/// interleave responses; a malformed line, an `{"error":...}` reply, EOF, or a
/// timeout resolves the pending request with null and never throws.
class TunnCtrlClient {
  TunnCtrlClient(
    this._transport, {
    this.requestTimeout = const Duration(seconds: 5),
  });

  final TunnCtrlTransport _transport;
  final Duration requestTimeout;

  final List<_PendingRequest> _queue = [];
  final List<int> _lineBuffer = [];
  StreamSubscription<List<int>>? _subscription;
  bool _busy = false;
  bool _closed = false;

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
  /// a herdr `new`; [harness] starts a coding agent in it (`claude` / `codex`
  /// / `opencode` / `pi`), empty for a plain shell. Both optional fields are
  /// omitted when empty.
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? harness,
  }) async {
    return _stateOf(
      await _request({
        'op': 'tab',
        'action': action.wireName,
        if (id != null && id.isNotEmpty) 'id': id,
        if (workspace != null && workspace.isNotEmpty) 'workspace': workspace,
        if (harness != null && harness.isNotEmpty) 'harness': harness,
      }),
    );
  }

  /// Fetches the coding-agent conversation bound to tab [tabId] (empty: the
  /// active tab or the plain shell) since [cursor], echoing the previous
  /// reply's [sessionId] so the node can detect a session switch. Null on an
  /// `{"error":...}` reply or any other failure; an unbound tab is
  /// [ConversationSnapshot.unavailable].
  Future<ConversationSnapshot?> fetchConversation({
    String? tabId,
    String? cursor,
    String? sessionId,
  }) async {
    final response = await _request({
      'op': 'conversation',
      'action': 'fetch',
      'tab_id': tabId ?? '',
      'cursor': cursor ?? '',
      'session_id': sessionId ?? '',
    });
    if (response == null || response.containsKey('error')) {
      return null;
    }
    return ConversationSnapshot.fromJson(response);
  }

  /// Types [text] into the agent on tab [tabId] as one submitted prompt.
  Future<ConversationSendResult> sendConversationPrompt(
    String text, {
    String? tabId,
  }) async {
    return ConversationSendResult.fromJson(
      await _request({
        'op': 'conversation',
        'action': 'send',
        'tab_id': tabId ?? '',
        'text': text,
      }),
    );
  }

  /// Registers the device's APNs [token] and [prefs] for offline push alerts
  /// (`{"op":"push","token":…,"prefs":…}`).
  Future<bool> registerPush(String token, AlertPrefs prefs) async {
    final response = await _request({
      'op': 'push',
      'token': token,
      'prefs': prefs.toJson(),
    });
    return response != null && response['ok'] == true;
  }

  /// Sends the liveness/visibility heartbeat
  /// (`{"op":"heartbeat","watching":…,"visible":…}`).
  Future<bool> sendHeartbeat({
    required String? watching,
    required bool visible,
  }) async {
    final response = await _request({
      'op': 'heartbeat',
      'watching': watching,
      'visible': visible,
    });
    return response != null && response['ok'] == true;
  }

  TermState? _stateOf(Map<String, dynamic>? response) {
    if (response == null || response.containsKey('error')) {
      return null;
    }
    return TermState.fromJson(response);
  }

  Future<Map<String, dynamic>?> _request(Map<String, Object?> body) {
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
      _settle(null);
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

  final Map<String, Object?> body;
  final Completer<Map<String, dynamic>?> completer =
      Completer<Map<String, dynamic>?>();
  Timer? timer;
}
