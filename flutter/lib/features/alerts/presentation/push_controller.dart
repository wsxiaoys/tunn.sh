import 'dart:async';

import 'package:conduit/features/alerts/data/alert_prefs_repository.dart';
import 'package:conduit/features/alerts/domain/alert_prefs.dart';
import 'package:conduit/features/alerts/domain/push_box.dart';
import 'package:conduit/features/alerts/domain/push_token_source.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/terminal/domain/ssh_session_push.dart';
import 'package:flutter/foundation.dart';

/// Coordinates APNs device token registration, uploading `{token, prefs}` and
/// throttled `{watching, visible}` heartbeats over connected node sessions,
/// decrypting incoming sealed push payloads, suppressing foreground
/// double-alerts, and routing tapped notifications to the target node & tab.
class PushController extends ChangeNotifier {
  PushController({
    required this.tokenSource,
    this.repository,
    this.identityProvider,
    this.onDeepLink,
    this.onForegroundAlert,
    this.heartbeatMinInterval = const Duration(seconds: 30),
    DateTime Function()? now,
  }) : _now = now ?? DateTime.now;

  final PushTokenSource tokenSource;
  final AlertPrefsRepository? repository;

  /// Supplies the room's Ed25519 identity for opening sealed push boxes.
  RoomIdentity? Function()? identityProvider;

  /// Invoked when the user taps a push notification whose sealed box opened
  /// cleanly, naming the target `(node, tab)`.
  void Function(PushAlertPayload payload)? onDeepLink;

  /// Invoked when a non-tapped push passes [AlertPolicy.shouldAlert] (never
  /// called while foregrounded, preventing double-alerts).
  void Function(PushAlertPayload payload)? onForegroundAlert;

  /// Minimum interval between heartbeats sent to a node (contract: at most
  /// every 30 s).
  final Duration heartbeatMinInterval;
  final DateTime Function() _now;

  AlertSettings _settings = const AlertSettings();
  String? _token;
  bool _visible = true;
  String? _watchingNode;
  String? _watchingTab;
  bool _disposed = false;

  final Map<String, SshSessionPush> _sessions = {};
  final Map<String, _LastHeartbeat> _lastHeartbeats = {};
  Timer? _heartbeatTimer;
  StreamSubscription<String>? _tokenSub;
  StreamSubscription<PushNotificationEvent>? _notifSub;

  bool get enabled => _settings.enabled;
  AlertPrefs get prefs => _settings.prefs;
  String? get token => _token;
  bool get visible => _visible;
  String? get watchingNode => _watchingNode;
  String? get watchingTab => _watchingTab;

  /// Loads persisted settings, subscribes to token and notification streams,
  /// and processes any cold-launch notification.
  Future<void> init() async {
    final repo = repository;
    if (repo != null) {
      _settings = await repo.load();
    }
    _tokenSub ??= tokenSource.onTokenRefresh.listen(_handleToken);
    _notifSub ??= tokenSource.onNotification.listen(_handleNotification);

    final existingToken = await tokenSource.getToken();
    if (existingToken != null && existingToken.isNotEmpty) {
      _token = existingToken;
    }
    if (_settings.enabled) {
      await tokenSource.requestPermission();
    }
    final initial = await tokenSource.getInitialNotification();
    if (initial != null) {
      _handleNotification(initial);
    }
    _ensureHeartbeatTimer();
    _notify();
    if (_settings.enabled && _token != null) {
      unawaited(_uploadAll());
    }
  }

  /// Enables or disables offline push alerts. Enabling requests OS push
  /// permission (triggering APNs token registration) and uploads `{token, prefs}`
  /// to every connected node once a token is available.
  Future<bool> setEnabled(bool value) async {
    var granted = true;
    if (value) {
      granted = await tokenSource.requestPermission();
      final tok = await tokenSource.getToken();
      if (tok != null && tok.isNotEmpty) {
        _token = tok;
      }
    }
    _settings = _settings.copyWith(enabled: value && granted);
    await repository?.save(_settings);
    _notify();
    if (_settings.enabled && _token != null) {
      await _uploadAll();
    }
    return _settings.enabled;
  }

  /// Updates [AlertPrefs], persists them, and uploads them to every connected
  /// node when push is enabled and a token is registered.
  Future<void> updatePrefs(AlertPrefs prefs) async {
    if (_settings.prefs == prefs) {
      return;
    }
    _settings = _settings.copyWith(prefs: prefs);
    await repository?.save(_settings);
    _notify();
    if (_settings.enabled && _token != null) {
      await _uploadAll();
    }
  }

  /// Registers a connected node's [SshSessionPush] transport so token/prefs
  /// and liveness heartbeats are delivered over its existing connection.
  Future<void> attachSession(String nodeName, SshSessionPush session) async {
    _sessions[nodeName] = session;
    _lastHeartbeats.remove(nodeName);
    if (_settings.enabled && _token != null) {
      await session.registerPush(_token!, _settings.prefs);
    }
    await _sendHeartbeatForNode(nodeName, force: true);
  }

  /// Detaches a node's session when disconnected.
  void detachSession(String nodeName, [SshSessionPush? session]) {
    if (session != null && !identical(_sessions[nodeName], session)) {
      return;
    }
    _sessions.remove(nodeName);
    _lastHeartbeats.remove(nodeName);
  }

  /// Updates whether the app is currently foregrounded and visible.
  ///
  /// When transitioning to background (`visible == false`), sends a final
  /// `{"watching": null, "visible": false}` heartbeat immediately so the node
  /// stops suppressing offline pushes without waiting out the TTL.
  Future<void> setVisible(bool visible) async {
    if (_visible == visible) {
      return;
    }
    _visible = visible;
    for (final node in List<String>.of(_sessions.keys)) {
      await _sendHeartbeatForNode(node, force: !visible);
    }
  }

  /// Updates which node and tab the user is currently viewing (`null` when on
  /// the Room page or another screen).
  Future<void> setWatching(String? nodeName, String? tabId) async {
    if (_watchingNode == nodeName && _watchingTab == tabId) {
      return;
    }
    final previousNode = _watchingNode;
    _watchingNode = nodeName;
    _watchingTab = tabId;
    if (previousNode != null &&
        previousNode != nodeName &&
        _sessions.containsKey(previousNode)) {
      await _sendHeartbeatForNode(previousNode);
    }
    if (nodeName != null && _sessions.containsKey(nodeName)) {
      await _sendHeartbeatForNode(nodeName);
    }
  }

  /// Sends a periodic heartbeat tick for all attached sessions, respecting
  /// [heartbeatMinInterval] (at most every 30 s per node).
  Future<void> tickHeartbeats() async {
    for (final node in List<String>.of(_sessions.keys)) {
      await _sendHeartbeatForNode(node);
    }
  }

  /// Processes a received or tapped [PushNotificationEvent] (exposed for tests
  /// as well as the OS stream).
  PushAlertPayload? handleNotificationEvent(PushNotificationEvent event) {
    final identity = identityProvider?.call();
    if (identity == null) {
      return null;
    }
    final payload = openPushBox(identity, event.sealedBox);
    if (payload == null) {
      return null;
    }
    if (event.tapped) {
      onDeepLink?.call(payload);
      return payload;
    }
    final shouldShow = AlertPolicy.shouldAlert(
      prefs: _settings.prefs,
      payload: payload,
      isForeground: _visible,
      activeNode: _watchingNode,
      activeTab: _watchingTab,
    );
    if (shouldShow) {
      onForegroundAlert?.call(payload);
    }
    return payload;
  }

  void _handleToken(String newToken) {
    if (newToken.isEmpty || newToken == _token) {
      return;
    }
    _token = newToken;
    _notify();
    if (_settings.enabled) {
      unawaited(_uploadAll());
    }
  }

  void _handleNotification(PushNotificationEvent event) {
    handleNotificationEvent(event);
  }

  Future<void> _uploadAll() async {
    final token = _token;
    if (token == null || token.isEmpty || !_settings.enabled) {
      return;
    }
    final prefs = _settings.prefs;
    for (final session in List<SshSessionPush>.of(_sessions.values)) {
      try {
        await session.registerPush(token, prefs);
      } on Object {
        // Best-effort: next reconnect or prefs update retries.
      }
    }
  }

  Future<void> _sendHeartbeatForNode(
    String nodeName, {
    bool force = false,
  }) async {
    final session = _sessions[nodeName];
    if (session == null) {
      return;
    }
    final watching = _visible && _watchingNode == nodeName
        ? _watchingTab
        : null;
    final visible = _visible;
    final now = _now();
    final last = _lastHeartbeats[nodeName];
    if (!force && last != null) {
      final elapsed = now.difference(last.at);
      if (elapsed < heartbeatMinInterval) {
        return;
      }
    }
    _lastHeartbeats[nodeName] = _LastHeartbeat(
      at: now,
      watching: watching,
      visible: visible,
    );
    try {
      await session.sendHeartbeat(watching: watching, visible: visible);
    } on Object {
      // Best-effort; node expires stale heartbeats automatically.
    }
  }

  void _ensureHeartbeatTimer() {
    _heartbeatTimer?.cancel();
    _heartbeatTimer = Timer.periodic(
      heartbeatMinInterval,
      (_) => unawaited(tickHeartbeats()),
    );
  }

  void _notify() {
    if (!_disposed) {
      notifyListeners();
    }
  }

  @override
  void dispose() {
    _disposed = true;
    _heartbeatTimer?.cancel();
    unawaited(_tokenSub?.cancel());
    unawaited(_notifSub?.cancel());
    super.dispose();
  }
}

class _LastHeartbeat {
  const _LastHeartbeat({
    required this.at,
    required this.watching,
    required this.visible,
  });

  final DateTime at;
  final String? watching;
  final bool visible;
}
