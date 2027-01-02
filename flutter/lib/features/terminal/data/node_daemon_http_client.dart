import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/domain/tunn_ssh_exception.dart';
import 'package:tunn_app/core/native/tunn_ssh_backend.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/ssh/tunn_ssh_protocol.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

/// Collapses an expanded absolute tab [rawCwd] against [home] using `~` for
/// Flutter UI display (`TerminalTab.cwd`, `fishShortenPath`, folder grouping,
/// and `RoomAgent.cwd` snapshot matching), handling both POSIX and Windows
/// drive paths.
String collapseTabCwd(String rawCwd, String home) {
  final trimmed = rawCwd.trim();
  final trimmedHome = home.trim();
  if (trimmed.isEmpty ||
      trimmedHome.isEmpty ||
      trimmed == '~' ||
      trimmed.startsWith('~/')) {
    return trimmed;
  }
  if (isWindowsDrivePath(trimmed) || isWindowsDrivePath(trimmedHome)) {
    final normPath = _trimTrailingSlashKeepWinRoot(toWindowsGitPath(trimmed));
    final normHome = _trimTrailingSlashKeepWinRoot(
      toWindowsGitPath(trimmedHome),
    );
    if (normHome.isEmpty || RegExp(r'^[A-Za-z]:/$').hasMatch(normHome)) {
      return normPath;
    }
    final lowerPath = normPath.toLowerCase();
    final lowerHome = normHome.toLowerCase();
    if (lowerPath == lowerHome) {
      return '~';
    }
    if (lowerPath.startsWith('$lowerHome/')) {
      return '~${normPath.substring(normHome.length)}';
    }
    return normPath;
  }
  var normHome = trimmedHome;
  while (normHome.length > 1 && normHome.endsWith('/')) {
    normHome = normHome.substring(0, normHome.length - 1);
  }
  return tildePath(trimmed, normHome);
}

String _trimTrailingSlashKeepWinRoot(String path) {
  var out = path;
  while (out.length > 3 && out.endsWith('/')) {
    out = out.substring(0, out.length - 1);
  }
  return out;
}

/// Thin node-level control client backed by `tunn_ssh_unix_http` (HTTP/1.1 over
/// `direct-streamlocal@openssh.com` to `daemon.sock`) and
/// `tunn_ssh_pty_request` (per-PTY RFC 4254 SSH channel requests).
///
/// Every native call is strictly non-blocking (`Dart_PostCObject`), requiring
/// zero `TunnFfiWorkerPool` isolates.
class NodeDaemonHttpClient {
  NodeDaemonHttpClient({
    required TunnSshBackend backend,
    required int sessionId,
    required Pointer<Void> dartApi,
    String? initialTabId,
    this.requestTimeout = const Duration(seconds: 8),
    this.maxTransient502 = 2,
    this.eventSink,
    ReceivePort Function()? createReceivePort,
  }) : _backend = backend,
       _sessionId = sessionId,
       _dartApi = dartApi,
       _activeTabId = (initialTabId != null && initialTabId.trim().isNotEmpty)
           ? initialTabId.trim()
           : null,
       _createReceivePort = createReceivePort ?? ReceivePort.new;

  final TunnSshBackend _backend;
  final int _sessionId;
  final Pointer<Void> _dartApi;
  final Duration requestTimeout;
  final int maxTransient502;
  final TerminalEventSink? eventSink;
  final ReceivePort Function() _createReceivePort;

  final Set<ReceivePort> _inFlightPorts = <ReceivePort>{};
  bool _closed = false;

  String? _activeTabId;
  bool _hasTabsSnapshot = false;
  String _lastMuxer = '';
  String _lastCwd = '';
  List<TerminalTab> _lastTabs = const [];
  Map<String, String> _lastTabAbsoluteCwds = const {};
  Map<String, ({int? cols, int? rows})> _lastTabDims = const {};
  List<TermHarness> _lastHarnesses = const [];
  int _lastChatPort = 0;
  int? _lastCols;
  int? _lastRows;
  NodeStats? _lastStats;
  bool? _appExtAvailable;

  int _consecutive502 = 0;
  bool _degraded = false;
  int _failureAttempts = 0;

  /// The client-local active tab ID tracked across `initialTab`,
  /// `select@tunn.sh`, `POST /ext/app/v1/muxer/tabs`,
  /// `DELETE /ext/app/v1/muxer/tabs/{id}`, and `GET /ext/app/v1/muxer/tabs`.
  String? get activeTabId => _activeTabId;

  /// Whether `GET /v1/status` last reported the `app` extension as available
  /// (`null` before the first status probe).
  bool? get isAppExtensionAvailable => _appExtAvailable;

  bool get isClosed => _closed;

  void _emit(String kind, Map<String, Object?> fields) {
    final sink = eventSink;
    if (sink == null) return;
    try {
      sink(
        TerminalEvent(timestamp: DateTime.now(), kind: kind, fields: fields),
      );
    } catch (_) {}
  }

  void _recordRecoveredIfNeeded() {
    if (!_degraded) return;
    final attempts = _failureAttempts;
    _degraded = false;
    _failureAttempts = 0;
    _emit('ctrl_recovered', {'attempts': attempts});
  }

  void _recordTransportFailure(String op, Object error) {
    _degraded = true;
    _failureAttempts += 1;
    final reason = error.toString();
    _emit('ctrl_error', {'op': op, 'error': reason});
    _emit('ctrl_degraded', {'reason': reason});
  }

  Future<TunnSshUnixHttpResponse> _unixHttp({
    required String method,
    required String path,
    String? body,
    String? contentType,
    Duration? timeout,
    int? maxResponseBytes,
  }) async {
    if (_closed) {
      throw const TunnSshException(
        code: 'session_closed',
        message: 'node daemon http client is closed',
      );
    }
    final effectiveTimeout = timeout ?? requestTimeout;
    final req = TunnSshUnixHttpRequest(
      method: method,
      path: path,
      bodyB64: (body != null && body.isNotEmpty)
          ? base64Encode(utf8.encode(body))
          : null,
      contentType: contentType,
      timeoutMs: effectiveTimeout.inMilliseconds,
      maxResponseBytes: maxResponseBytes,
    );
    final port = _createReceivePort();
    _inFlightPorts.add(port);
    try {
      final startReply = _backend.unixHttp(
        sessionId: _sessionId,
        requestJson: req.toJsonString(),
        dartPort: port.sendPort.nativePort,
        dartApi: _dartApi,
      );
      parseTunnSshUnixHttpStart(startReply);

      final dynamic message;
      try {
        message = await port.first.timeout(
          effectiveTimeout + const Duration(seconds: 2),
          onTimeout: () {
            throw TunnSshException(
              code: 'timeout',
              message: 'unix http $method $path timed out',
            );
          },
        );
      } on StateError {
        throw const TunnSshException(
          code: 'session_closed',
          message: 'unix http port closed',
        );
      }
      if (message is! String) {
        throw const TunnSshException(
          code: 'internal_error',
          message: 'unix http returned non-string completion envelope',
        );
      }
      return parseTunnSshUnixHttpReply(message);
    } finally {
      _inFlightPorts.remove(port);
      port.close();
    }
  }

  Future<({bool ok, bool? accepted})> _ptyRequest(
    TunnSshPtyRequest request, {
    Duration? timeout,
  }) async {
    if (_closed) {
      throw const TunnSshException(
        code: 'session_closed',
        message: 'node daemon http client is closed',
      );
    }
    final effectiveTimeout = timeout ?? requestTimeout;
    final port = _createReceivePort();
    _inFlightPorts.add(port);
    try {
      final startReply = _backend.ptyRequest(
        sessionId: _sessionId,
        requestJson: request.toJsonString(),
        dartPort: port.sendPort.nativePort,
        dartApi: _dartApi,
      );
      parseTunnSshPtyRequestStart(startReply);

      final dynamic message;
      try {
        message = await port.first.timeout(
          effectiveTimeout + const Duration(seconds: 2),
          onTimeout: () {
            throw TunnSshException(
              code: 'timeout',
              message: 'pty request ${request.name} timed out',
            );
          },
        );
      } on StateError {
        throw const TunnSshException(
          code: 'session_closed',
          message: 'pty request port closed',
        );
      }
      if (message is! String) {
        throw const TunnSshException(
          code: 'internal_error',
          message: 'pty request returned non-string completion envelope',
        );
      }
      return parseTunnSshPtyRequestReply(message);
    } finally {
      _inFlightPorts.remove(port);
      port.close();
    }
  }

  /// Fetches host stats and registered extensions from `GET /v1/status`, then
  /// queries `GET /ext/app/v1/muxer/tabs` when `extensions.app` is registered.
  ///
  /// When `extensions.app` is absent (or `/ext/app/v1/muxer/tabs` returns
  /// `503 ext_unavailable`), degrades cleanly to bare-shell mode (retaining
  /// host stats and `chatPort`) without emitting `ctrl_error` / `ctrl_degraded`.
  Future<TermState?> fetchState() async {
    if (_closed) {
      _emit('ctrl_error', {'op': 'state', 'error': 'client closed'});
      return null;
    }
    final sw = Stopwatch()..start();
    try {
      final statusResp = await _unixHttp(method: 'GET', path: '/v1/status');
      if (statusResp.status != 200) {
        sw.stop();
        final err =
            _extractHttpError(statusResp) ?? 'HTTP ${statusResp.status}';
        _emit('ctrl_req', {
          'op': 'state',
          'ok': false,
          'ms': sw.elapsedMilliseconds,
          'error': err,
        });
        _emit('ctrl_error', {'op': 'state', 'error': err});
        return null;
      }

      final parsedStatus = _parseStatusResponse(statusResp);
      if (parsedStatus == null) {
        sw.stop();
        _emit('ctrl_req', {
          'op': 'state',
          'ok': false,
          'ms': sw.elapsedMilliseconds,
          'error': 'invalid status payload',
        });
        _emit('ctrl_error', {'op': 'state', 'error': 'invalid status payload'});
        return null;
      }

      final stats = parsedStatus.stats ?? _lastStats;
      if (parsedStatus.stats != null) {
        _lastStats = parsedStatus.stats;
      }
      final chatPort = parsedStatus.chatPort;
      _lastChatPort = chatPort;

      if (!parsedStatus.hasAppExtension) {
        _appExtAvailable = false;
        sw.stop();
        return _applyBareShellState(
          stats: stats,
          chatPort: chatPort,
          elapsedMs: sw.elapsedMilliseconds,
          emitTelemetry: true,
        );
      }

      _appExtAvailable = true;
      final tabsResp = await _unixHttp(
        method: 'GET',
        path: '/ext/app/v1/muxer/tabs',
      );
      sw.stop();
      return _handleTabsResponse(
        tabsResp,
        stats: stats,
        chatPort: chatPort,
        elapsedMs: sw.elapsedMilliseconds,
        emitTelemetry: true,
      );
    } on Object catch (error) {
      sw.stop();
      _recordTransportFailure('state', error);
      return null;
    }
  }

  ({NodeStats? stats, bool hasAppExtension, int chatPort})?
  _parseStatusResponse(TunnSshUnixHttpResponse resp) {
    if (resp.body.isEmpty) {
      return (stats: null, hasAppExtension: false, chatPort: 0);
    }
    final Object? decoded;
    try {
      decoded = jsonDecode(resp.bodyText);
    } on FormatException {
      return null;
    }
    if (decoded is! Map) {
      return null;
    }

    NodeStats? stats;
    final rawStats = decoded['stats'];
    if (rawStats is Map) {
      stats = NodeStats.fromJson(rawStats.cast<String, Object?>());
    }

    var hasAppExtension = false;
    var chatPort = 0;
    final rawExtensions = decoded['extensions'];
    if (rawExtensions is Map) {
      final rawApp = rawExtensions['app'];
      if (rawApp is Map) {
        final transport = rawApp['transport'];
        if (transport == null || transport == 'yamux') {
          hasAppExtension = true;
        }
      }
      final rawChat = rawExtensions['chat'];
      if (rawChat is Map) {
        final rawMeta = rawChat['meta'];
        if (rawMeta is Map) {
          final rawPort = rawMeta['port'];
          if (rawPort is int && rawPort > 0 && rawPort <= 65535) {
            chatPort = rawPort;
          }
        }
      }
    }
    return (stats: stats, hasAppExtension: hasAppExtension, chatPort: chatPort);
  }

  TermState _applyBareShellState({
    required NodeStats? stats,
    required int chatPort,
    required int elapsedMs,
    required bool emitTelemetry,
  }) {
    _consecutive502 = 0;
    _hasTabsSnapshot = true;
    _activeTabId = null;
    _lastMuxer = '';
    _lastCwd = '';
    _lastTabs = const [];
    _lastTabAbsoluteCwds = const {};
    _lastTabDims = const {};
    _lastHarnesses = const [];
    _lastChatPort = chatPort;
    _lastCols = null;
    _lastRows = null;
    if (stats != null) {
      _lastStats = stats;
    }
    _recordRecoveredIfNeeded();
    if (emitTelemetry) {
      _emit('ctrl_req', {
        'op': 'state',
        'ok': true,
        'ms': elapsedMs,
        'error': null,
      });
    }
    return _buildCachedTermState(stats: stats ?? _lastStats);
  }

  TermState? _handleTabsResponse(
    TunnSshUnixHttpResponse resp, {
    required NodeStats? stats,
    required int chatPort,
    required int elapsedMs,
    required bool emitTelemetry,
  }) {
    if (_isExtUnavailable(resp)) {
      _appExtAvailable = false;
      return _applyBareShellState(
        stats: stats,
        chatPort: chatPort,
        elapsedMs: elapsedMs,
        emitTelemetry: emitTelemetry,
      );
    }

    if (resp.status == 502) {
      if (_hasTabsSnapshot && _consecutive502 < maxTransient502) {
        _consecutive502 += 1;
        _emit('ctrl_error', {
          'op': 'state',
          'error': 'HTTP 502 (transient $_consecutive502/$maxTransient502)',
        });
        return _buildCachedTermState(stats: stats ?? _lastStats);
      }
      _consecutive502 += 1;
      final err = _extractHttpError(resp) ?? 'HTTP 502';
      if (emitTelemetry) {
        _emit('ctrl_req', {
          'op': 'state',
          'ok': false,
          'ms': elapsedMs,
          'error': err,
        });
      }
      _emit('ctrl_error', {'op': 'state', 'error': err});
      return null;
    }

    if (resp.status != 200) {
      final err = _extractHttpError(resp) ?? 'HTTP ${resp.status}';
      if (emitTelemetry) {
        _emit('ctrl_req', {
          'op': 'state',
          'ok': false,
          'ms': elapsedMs,
          'error': err,
        });
      }
      _emit('ctrl_error', {'op': 'state', 'error': err});
      return null;
    }

    final Object? decoded;
    try {
      decoded = jsonDecode(resp.bodyText);
    } on FormatException catch (error) {
      _emit('ctrl_error', {'op': 'state', 'error': error.toString()});
      return null;
    }
    if (decoded is! Map) {
      _emit('ctrl_error', {'op': 'state', 'error': 'invalid tabs payload'});
      return null;
    }

    _consecutive502 = 0;
    _recordRecoveredIfNeeded();

    final state = _applyTabsPayload(
      decoded.cast<Object?, Object?>(),
      stats: stats ?? _lastStats,
      chatPort: chatPort,
    );
    if (emitTelemetry) {
      _emit('ctrl_req', {
        'op': 'state',
        'ok': true,
        'ms': elapsedMs,
        'error': null,
      });
    }
    return state;
  }

  TermState _applyTabsPayload(
    Map<Object?, Object?> json, {
    required NodeStats? stats,
    required int chatPort,
  }) {
    final rawMuxer = json['muxer'];
    final muxer = rawMuxer is String ? rawMuxer.trim() : '';
    final rawHome = json['home'];
    final home = rawHome is String ? rawHome.trim() : '';
    final rawHarnesses = json['harnesses'];
    final harnesses = rawHarnesses is List
        ? List<TermHarness>.unmodifiable(
            rawHarnesses.map(TermHarness.fromJson).nonNulls,
          )
        : const <TermHarness>[];

    final rawTabs = json['tabs'];
    final parsedEntries =
        <
          ({
            TerminalTab tab,
            String absoluteCwd,
            int? cols,
            int? rows,
            bool serverActive,
          })
        >[];

    if (rawTabs is List) {
      for (final item in rawTabs) {
        if (item is! Map) continue;
        final base = TerminalTab.fromJson(item);
        if (base == null) continue;
        final absoluteCwd = base.cwd;
        final collapsedCwd = collapseTabCwd(absoluteCwd, home);
        final rawCols = item['cols'];
        final rawRows = item['rows'];
        final cols = rawCols is int && rawCols > 0 ? rawCols : null;
        final rows = rawRows is int && rawRows > 0 ? rawRows : null;
        final collapsedTab = TerminalTab(
          id: base.id,
          title: base.title,
          app: base.app,
          workspace: base.workspace,
          workspaceLabel: base.workspaceLabel,
          cwd: collapsedCwd,
          cwdLabel: base.cwdLabel,
          active: base.active,
          status: base.status,
          chat: base.chat,
        );
        parsedEntries.add((
          tab: collapsedTab,
          absoluteCwd: absoluteCwd,
          cols: cols,
          rows: rows,
          serverActive: base.active,
        ));
      }
    }

    String? resolvedActiveId;
    if (parsedEntries.isNotEmpty) {
      if (_activeTabId != null &&
          parsedEntries.any((e) => e.tab.id == _activeTabId)) {
        resolvedActiveId = _activeTabId;
      } else {
        final serverActive = parsedEntries
            .where((e) => e.serverActive)
            .firstOrNull;
        resolvedActiveId = (serverActive ?? parsedEntries.first).tab.id;
      }
    }
    _activeTabId = resolvedActiveId;

    String activeCwd = '';
    int? activeCols;
    int? activeRows;
    final tabs = <TerminalTab>[];
    final absCwds = <String, String>{};
    final dims = <String, ({int? cols, int? rows})>{};

    for (final entry in parsedEntries) {
      final isActive = entry.tab.id == resolvedActiveId;
      tabs.add(entry.tab.copyWith(active: isActive));
      absCwds[entry.tab.id] = entry.absoluteCwd;
      dims[entry.tab.id] = (cols: entry.cols, rows: entry.rows);
      if (isActive) {
        activeCwd = entry.absoluteCwd;
        activeCols = entry.cols;
        activeRows = entry.rows;
      }
    }

    _hasTabsSnapshot = true;
    _lastMuxer = muxer;
    _lastCwd = activeCwd;
    _lastTabs = List<TerminalTab>.unmodifiable(tabs);
    _lastTabAbsoluteCwds = absCwds;
    _lastTabDims = dims;
    _lastHarnesses = harnesses;
    _lastChatPort = chatPort;
    _lastCols = activeCols;
    _lastRows = activeRows;
    if (stats != null) {
      _lastStats = stats;
    }

    return _buildCachedTermState(stats: stats ?? _lastStats);
  }

  TermState _buildCachedTermState({NodeStats? stats}) => TermState(
    cwd: _lastCwd,
    stats: stats,
    muxer: _lastMuxer,
    tabs: _lastTabs,
    harnesses: _lastHarnesses,
    cols: _lastCols,
    rows: _lastRows,
    chatPort: _lastChatPort,
  );

  Future<TermState?> _reconcileTabsAfterMutation() async {
    final resp = await _unixHttp(method: 'GET', path: '/ext/app/v1/muxer/tabs');
    return _handleTabsResponse(
      resp,
      stats: _lastStats,
      chatPort: _lastChatPort,
      elapsedMs: 0,
      emitTelemetry: false,
    );
  }

  /// Dispatches one tab action (`select`, `newTab`, `close`) over per-PTY SSH
  /// requests and `/ext/app/v1/muxer/tabs` HTTP endpoints, returning the
  /// reconciled [TermState] or null on refusal / failure.
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  }) async {
    if (_closed) {
      _emit('ctrl_error', {'op': 'tab', 'error': 'client closed'});
      return null;
    }
    return switch (action) {
      TerminalTabAction.select => _selectTab(id),
      TerminalTabAction.newTab => _createTab(
        cwd: cwd,
        harness: harness,
        prompt: prompt,
        workspace: workspace,
      ),
      TerminalTabAction.close => _closeTab(id),
    };
  }

  Future<TermState?> _selectTab(String? id) async {
    final targetId = id?.trim() ?? '';
    if (targetId.isEmpty) {
      _emit('ctrl_error', {'op': 'tab', 'error': 'tab id is required'});
      return null;
    }
    final sw = Stopwatch()..start();
    try {
      final reply = await _ptyRequest(
        TunnSshPtyRequest.select(
          targetId,
          timeoutMs: requestTimeout.inMilliseconds,
        ),
      );
      sw.stop();
      if (reply.accepted != true) {
        _emit('ctrl_req', {
          'op': 'tab',
          'ok': false,
          'ms': sw.elapsedMilliseconds,
          'error': 'select rejected',
        });
        return null;
      }
      _activeTabId = targetId;
      _recordRecoveredIfNeeded();
      _emit('ctrl_req', {
        'op': 'tab',
        'ok': true,
        'ms': sw.elapsedMilliseconds,
        'error': null,
      });
      try {
        final reconciled = await _reconcileTabsAfterMutation();
        if (reconciled != null) {
          return reconciled;
        }
      } on Object {
        // Fall through to locally updated snapshot so an accepted select is not
        // falsely rolled back on a transient follow-up poll error.
      }
      if (_hasTabsSnapshot) {
        _lastTabs = List<TerminalTab>.unmodifiable([
          for (final t in _lastTabs) t.copyWith(active: t.id == targetId),
        ]);
        _lastCwd = _lastTabAbsoluteCwds[targetId] ?? _lastCwd;
        final d = _lastTabDims[targetId];
        if (d != null) {
          _lastCols = d.cols;
          _lastRows = d.rows;
        }
        return _buildCachedTermState(stats: _lastStats);
      }
      return TermState(muxer: _lastMuxer, stats: _lastStats);
    } on Object catch (error) {
      sw.stop();
      _emit('ctrl_error', {'op': 'tab', 'error': error.toString()});
      return null;
    }
  }

  Future<TermState?> _createTab({
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  }) async {
    final sw = Stopwatch()..start();
    var effectiveWorkspace = workspace?.trim() ?? '';
    if (effectiveWorkspace.isEmpty) {
      final active = _lastTabs
          .where((t) => t.id == _activeTabId || t.active)
          .firstOrNull;
      if (active != null && active.workspace.isNotEmpty) {
        effectiveWorkspace = active.workspace;
      }
    }
    final payload = <String, Object?>{
      if (cwd != null && cwd.isNotEmpty) 'cwd': cwd,
      if (effectiveWorkspace.isNotEmpty) 'workspace': effectiveWorkspace,
      if (harness != null && harness.isNotEmpty) 'harness': harness,
      if (prompt != null && prompt.trim().isNotEmpty) 'prompt': prompt.trim(),
    };
    if (_appExtAvailable == false) {
      return null;
    }
    try {
      final resp = await _unixHttp(
        method: 'POST',
        path: '/ext/app/v1/muxer/tabs',
        body: jsonEncode(payload),
        contentType: 'application/json',
      );
      if (_isExtUnavailable(resp)) {
        _appExtAvailable = false;
        sw.stop();
        _applyBareShellState(
          stats: _lastStats,
          chatPort: _lastChatPort,
          elapsedMs: sw.elapsedMilliseconds,
          emitTelemetry: false,
        );
        return null;
      }
      if (resp.status != 200) {
        sw.stop();
        final err = _extractHttpError(resp) ?? 'HTTP ${resp.status}';
        _emit('ctrl_req', {
          'op': 'tab',
          'ok': false,
          'ms': sw.elapsedMilliseconds,
          'error': err,
        });
        return null;
      }
      var createdId = '';
      if (resp.body.isNotEmpty) {
        final decoded = jsonDecode(resp.bodyText);
        if (decoded is Map && decoded['id'] is String) {
          createdId = (decoded['id'] as String).trim();
        }
      }
      if (createdId.isNotEmpty) {
        final selectReply = await _ptyRequest(
          TunnSshPtyRequest.select(
            createdId,
            timeoutMs: requestTimeout.inMilliseconds,
          ),
        );
        if (selectReply.accepted == true) {
          _activeTabId = createdId;
        }
      }
      sw.stop();
      _recordRecoveredIfNeeded();
      _emit('ctrl_req', {
        'op': 'tab',
        'ok': true,
        'ms': sw.elapsedMilliseconds,
        'error': null,
      });
      return await _reconcileTabsAfterMutation();
    } on Object catch (error) {
      sw.stop();
      _emit('ctrl_error', {'op': 'tab', 'error': error.toString()});
      return null;
    }
  }

  Future<TermState?> _closeTab(String? id) async {
    final targetId = id?.trim() ?? '';
    if (targetId.isEmpty) {
      _emit('ctrl_error', {'op': 'tab', 'error': 'tab id is required'});
      return null;
    }
    final sw = Stopwatch()..start();
    final wasLastKnownTab =
        _lastTabs.length == 1 && _lastTabs.first.id == targetId;
    if (_appExtAvailable == false) {
      return null;
    }
    try {
      final resp = await _unixHttp(
        method: 'DELETE',
        path: '/ext/app/v1/muxer/tabs/${Uri.encodeComponent(targetId)}',
      );
      if (_isExtUnavailable(resp)) {
        _appExtAvailable = false;
        sw.stop();
        _applyBareShellState(
          stats: _lastStats,
          chatPort: _lastChatPort,
          elapsedMs: sw.elapsedMilliseconds,
          emitTelemetry: false,
        );
        return null;
      }
      if (resp.status != 200) {
        sw.stop();
        final err = _extractHttpError(resp) ?? 'HTTP ${resp.status}';
        _emit('ctrl_req', {
          'op': 'tab',
          'ok': false,
          'ms': sw.elapsedMilliseconds,
          'error': err,
        });
        return null;
      }
      var fallbackId = '';
      if (resp.body.isNotEmpty) {
        final decoded = jsonDecode(resp.bodyText);
        if (decoded is Map && decoded['fallback_id'] is String) {
          fallbackId = (decoded['fallback_id'] as String).trim();
        }
      }
      if (_activeTabId == targetId) {
        _activeTabId = fallbackId.isNotEmpty ? fallbackId : null;
      }
      sw.stop();
      _recordRecoveredIfNeeded();
      _emit('ctrl_req', {
        'op': 'tab',
        'ok': true,
        'ms': sw.elapsedMilliseconds,
        'error': null,
      });
      try {
        return await _reconcileTabsAfterMutation();
      } on TunnSshException catch (error) {
        if ((wasLastKnownTab || fallbackId.isEmpty) &&
            _isSessionClosedError(error)) {
          return _emptyLastTabClosedState();
        }
        rethrow;
      }
    } on TunnSshException catch (error) {
      sw.stop();
      if (wasLastKnownTab && _isSessionClosedError(error)) {
        _emit('ctrl_req', {
          'op': 'tab',
          'ok': true,
          'ms': sw.elapsedMilliseconds,
          'error': null,
        });
        return _emptyLastTabClosedState();
      }
      _emit('ctrl_error', {'op': 'tab', 'error': error.toString()});
      return null;
    } on Object catch (error) {
      sw.stop();
      _emit('ctrl_error', {'op': 'tab', 'error': error.toString()});
      return null;
    }
  }

  TermState _emptyLastTabClosedState() {
    _activeTabId = null;
    _lastTabs = const [];
    _lastCwd = '';
    _lastCols = null;
    _lastRows = null;
    return _buildCachedTermState(stats: _lastStats);
  }

  static bool _isSessionClosedError(TunnSshException error) =>
      error.code == 'session_closed' || error.code == 'transport_closed';

  Future<void> focus() =>
      _sendFireAndForgetPty('focus', const TunnSshPtyRequest.focus());

  Future<void> blur() =>
      _sendFireAndForgetPty('blur', const TunnSshPtyRequest.blur());

  Future<void> releaseSize() => _sendFireAndForgetPty(
    'release_size',
    const TunnSshPtyRequest.releaseSize(),
  );

  Future<void> _sendFireAndForgetPty(
    String op,
    TunnSshPtyRequest request,
  ) async {
    if (_closed) {
      _emit('ctrl_error', {'op': op, 'error': 'client closed'});
      return;
    }
    final sw = Stopwatch()..start();
    try {
      await _ptyRequest(request);
      sw.stop();
      _emit('ctrl_req', {
        'op': op,
        'ok': true,
        'ms': sw.elapsedMilliseconds,
        'error': null,
      });
    } on Object catch (error) {
      sw.stop();
      _emit('ctrl_error', {'op': op, 'error': error.toString()});
    }
  }

  /// Fetches `GET /ext/app/v1/git/status?cwd=...`. Returns null when `app` is
  /// unavailable or on transport/HTTP error.
  Future<NodeGitStatus?> fetchGitStatus(String cwd) async {
    if (_closed || _appExtAvailable == false || cwd.isEmpty) {
      return null;
    }
    try {
      final resp = await _unixHttp(
        method: 'GET',
        path: '/ext/app/v1/git/status?cwd=${Uri.encodeQueryComponent(cwd)}',
      );
      if (_isExtUnavailable(resp)) {
        _appExtAvailable = false;
        return null;
      }
      if (resp.status != 200 || resp.body.isEmpty) {
        return null;
      }
      return NodeGitStatus.fromJson(jsonDecode(resp.bodyText));
    } on Object {
      return null;
    }
  }

  /// Fetches `GET /ext/app/v1/git/diff?repo=...&path=...&staged=0|1`.
  Future<NodeGitDiff?> fetchGitDiff(
    String repo,
    String path, {
    bool staged = false,
  }) async {
    if (_closed || _appExtAvailable == false || repo.isEmpty || path.isEmpty) {
      return null;
    }
    try {
      final query =
          'repo=${Uri.encodeQueryComponent(repo)}'
          '&path=${Uri.encodeQueryComponent(path)}'
          '&staged=${staged ? '1' : '0'}';
      final resp = await _unixHttp(
        method: 'GET',
        path: '/ext/app/v1/git/diff?$query',
      );
      if (_isExtUnavailable(resp)) {
        _appExtAvailable = false;
        return null;
      }
      if (resp.status != 200 || resp.body.isEmpty) {
        return null;
      }
      return NodeGitDiff.fromJson(jsonDecode(resp.bodyText));
    } on Object {
      return null;
    }
  }

  /// Fetches `GET /ext/app/v1/git/docs?cwd=...`.
  Future<NodeGitDocs?> fetchGitDocs(String cwd) async {
    if (_closed || _appExtAvailable == false || cwd.isEmpty) {
      return null;
    }
    try {
      final resp = await _unixHttp(
        method: 'GET',
        path: '/ext/app/v1/git/docs?cwd=${Uri.encodeQueryComponent(cwd)}',
      );
      if (_isExtUnavailable(resp)) {
        _appExtAvailable = false;
        return null;
      }
      if (resp.status != 200 || resp.body.isEmpty) {
        return null;
      }
      return NodeGitDocs.fromJson(jsonDecode(resp.bodyText));
    } on Object {
      return null;
    }
  }

  static bool _isExtUnavailable(TunnSshUnixHttpResponse resp) {
    if (resp.status != 503 || resp.body.isEmpty) {
      return false;
    }
    try {
      final decoded = jsonDecode(resp.bodyText);
      return decoded is Map && decoded['code'] == 'ext_unavailable';
    } on FormatException {
      return false;
    }
  }

  static String? _extractHttpError(TunnSshUnixHttpResponse resp) {
    if (resp.body.isEmpty) return null;
    try {
      final decoded = jsonDecode(resp.bodyText);
      if (decoded is Map && decoded['error'] is String) {
        final msg = (decoded['error'] as String).trim();
        return msg.isEmpty ? null : msg;
      }
    } on FormatException {
      // Fall back to HTTP status.
    }
    return null;
  }

  Future<void> close() async {
    if (_closed) return;
    _closed = true;
    final ports = List<ReceivePort>.of(_inFlightPorts);
    _inFlightPorts.clear();
    for (final port in ports) {
      port.close();
    }
  }
}
