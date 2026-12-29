import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/alert_id.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/features/push/domain/push_keychain_material.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/domain/push_service.dart';
import 'package:tunn_app/features/room/domain/room_agents_decoder.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

/// Coordinates push permission timing, always-on device token registration
/// (APNs on iOS, FCM on Android), shared key material syncing for background
/// alert decryption, and notification tap dispatch.
///
/// Push registration is always on with no setting or user gate: the only
/// control surface is the passive, dismissible Inbox hint when notification
/// permission is denied ([showDeniedHint]). Foreground suppression is owned
/// entirely by native handlers; this controller never suppresses notifications
/// based on app lifecycle state.
class PushController extends ChangeNotifier {
  PushController({
    required this._pushService,
    required this._relayClient,
    required this._roomController,
    this._latencyTracker,
    this._agentsDecoder,
  }) {
    _tokenSub = _pushService.onToken.listen(_onToken);
    _tapSub = _pushService.onNotificationTap.listen(_onNotificationTap);
    _roomController.addListener(_onRoomChanged);
  }

  final PushService _pushService;
  final PushRelayClient _relayClient;
  final RoomController _roomController;
  final ResumeLatencyTracker? _latencyTracker;
  final RoomAgentsDecoder? _agentsDecoder;

  StreamSubscription<PushTokenEvent>? _tokenSub;
  StreamSubscription<PushTapPayload>? _tapSub;

  PushAuthorizationStatus _authorizationStatus =
      PushAuthorizationStatus.unknown;
  String? _token;
  String _platform = 'ios';
  String _env = 'prod';
  bool _permissionRequested = false;
  bool _permissionInFlight = false;
  bool _statusCheckedForPaired = false;
  bool _deniedHintDismissed = false;
  bool _initialNotificationChecked = false;
  bool _started = false;
  bool _disposed = false;
  int _identityEpoch = 0;

  Future<void> _keychainRpcTail = Future<void>.value();
  Future<void> _relayRpcTail = Future<void>.value();

  String? _lastRegisteredKey;
  String? _lastKeychainDigest;
  String? _lastReconciledNotificationsDigest;
  PushTapPayload? _pendingTap;
  void Function(PushTapPayload payload)? _onTapDispatch;

  /// Current iOS notification authorization status.
  PushAuthorizationStatus get authorizationStatus => _authorizationStatus;

  /// True when iOS permission was denied and the user has not dismissed the
  /// passive Inbox hint.
  bool get showDeniedHint =>
      _authorizationStatus == PushAuthorizationStatus.denied &&
      !_deniedHintDismissed;

  /// Pending cold-launch or queued notification tap awaiting a handler/room.
  PushTapPayload? get pendingTap => _pendingTap;

  /// Starts observing the room and checks for a cold-launch notification tap.
  ///
  /// Never prompts for notification permission before pairing completes.
  void start() {
    if (_disposed || _started) return;
    _started = true;
    unawaited(_checkInitialNotification());
    unawaited(_pushService.clearBadge());
    _onRoomChanged();
  }

  /// Registers the UI handler (in `RoomShell`) that routes notification taps.
  void attachTapHandler(void Function(PushTapPayload payload) handler) {
    _onTapDispatch = handler;
    _flushPendingTap();
  }

  void detachTapHandler(void Function(PushTapPayload payload) handler) {
    if (identical(_onTapDispatch, handler)) {
      _onTapDispatch = null;
    }
  }

  /// Dismisses the passive Inbox hint for the current session.
  void dismissDeniedHint() {
    if (_deniedHintDismissed) return;
    _deniedHintDismissed = true;
    _notify();
  }

  /// Opens this app's page in the iOS system Settings app.
  Future<bool> openSystemSettings() => _pushService.openSystemSettings();

  /// Clears delivered notifications for `(node, tab)`, or all when omitted.
  Future<void> clearDeliveredNotifications({String? node, String? tab}) =>
      _pushService.clearDeliveredNotifications(node: node, tab: tab);

  /// Fires when iOS receives a verified silent alert dismissal while the app
  /// is alive.
  Stream<PushAlertDismissEvent> get onAlertDismiss =>
      _pushService.onAlertDismiss;

  /// Fires when a foreground push arrives while the app is alive so listeners
  /// can immediately drain any delivered alerts queued by the iOS
  /// NotificationService extension.
  Stream<void> get onDeliveredAlert => _pushService.onDeliveredAlert;

  /// Drains decrypted push alerts queued by the iOS NotificationService
  /// extension in the shared Keychain.
  Future<List<DeliveredPushAlert>> drainDeliveredAlerts() async {
    if (_disposed) return const <DeliveredPushAlert>[];
    try {
      return await _pushService.drainDeliveredAlerts();
    } catch (error) {
      debugPrint('push: drainDeliveredAlerts failed: $error');
      return const <DeliveredPushAlert>[];
    }
  }

  /// Drains verified silent alert dismissals queued by iOS in the shared
  /// Keychain.
  Future<List<PushAlertDismissEvent>> drainDismissedAlerts() async {
    if (_disposed) return const <PushAlertDismissEvent>[];
    try {
      return await _pushService.drainDismissedAlerts();
    } catch (error) {
      debugPrint('push: drainDismissedAlerts failed: $error');
      return const <PushAlertDismissEvent>[];
    }
  }

  /// Called on foreground resume (via `AppResumeCoordinator`) to clear any
  /// stale badge, reset notification-reconciliation dedup so the next fresh
  /// room snapshot reconciles delivered system notifications, and refresh
  /// authorization status / token registration.
  Future<void> handleForegroundResume() async {
    if (_disposed) return;
    unawaited(_pushService.clearBadge());
    _lastReconciledNotificationsDigest = null;
    if (!_isPaired) return;
    await _refreshStatusAndRegister(forceRegister: true);
  }

  /// Runs `push unregister` and clears the shared push Keychain immediately.
  ///
  /// Called from `SecureRoomRepository.clearIdentity()` and unpair flows.
  Future<void> handleClearIdentity(
    RoomIdentity? identity,
    RelayConfig relay,
  ) async {
    _identityEpoch += 1;
    _lastRegisteredKey = null;
    _lastKeychainDigest = null;
    _lastReconciledNotificationsDigest = null;
    _statusCheckedForPaired = false;

    final clearKeychainFuture = _enqueueKeychainRpc(() async {
      try {
        await _pushService.clearSharedPushKeychain();
      } catch (error) {
        debugPrint('push: clearSharedPushKeychain failed: $error');
      }
    });

    Future<void>? unregisterFuture;
    if (identity != null && relay.isValid) {
      unregisterFuture = _enqueueRelayRpc(() async {
        try {
          await _relayClient.unregister(relay: relay, identity: identity);
        } catch (error) {
          debugPrint('push: unregister failed: $error');
        }
      });
    }

    await clearKeychainFuture;
    if (unregisterFuture != null) {
      await unregisterFuture;
    }
  }

  bool get _isPaired =>
      _roomController.status == RoomStatus.ready &&
      _roomController.room != null &&
      _roomController.room!.room.isNotEmpty &&
      _roomController.identity != null;

  Future<void> _checkInitialNotification() async {
    if (_initialNotificationChecked || _disposed) return;
    _initialNotificationChecked = true;
    try {
      final payload = await _pushService.getInitialNotification();
      if (_disposed || payload == null) return;
      _enqueueTap(payload, source: 'initial');
    } catch (error) {
      debugPrint('push: getInitialNotification failed: $error');
    }
  }

  void _onNotificationTap(PushTapPayload payload) {
    if (_disposed) return;
    _enqueueTap(payload, source: 'tap');
  }

  void _enqueueTap(PushTapPayload payload, {required String source}) {
    _latencyTracker?.startPushTap(
      node: payload.node,
      tab: payload.tab,
      state: payload.state,
      source: source,
    );
    _pendingTap = payload;
    _flushPendingTap();
  }

  void _flushPendingTap() {
    final payload = _pendingTap;
    final handler = _onTapDispatch;
    if (payload == null || handler == null || _disposed) return;
    _pendingTap = null;
    handler(payload);
  }

  void _onToken(PushTokenEvent event) {
    if (_disposed) return;
    _token = event.token;
    _platform = event.platform;
    _env = event.env;
    if (_authorizationStatus == PushAuthorizationStatus.denied) {
      return;
    }
    if (_isPaired) {
      unawaited(_registerCurrentToken());
    }
  }

  void _onRoomChanged() {
    if (_disposed) return;
    if (_roomController.status == RoomStatus.needsSetup) {
      _identityEpoch += 1;
      _lastRegisteredKey = null;
      _lastKeychainDigest = null;
      _lastReconciledNotificationsDigest = null;
      _statusCheckedForPaired = false;
      return;
    }

    final identity = _roomController.identity;
    final room = _roomController.room;
    if (identity != null && room != null && room.room.isNotEmpty) {
      unawaited(_syncSharedKeychain(identity: identity, room: room));
    }

    if (_isPaired) {
      if (room != null) {
        unawaited(_reconcileDeliveredNotifications(room));
      }
      if (!_statusCheckedForPaired) {
        _statusCheckedForPaired = true;
        unawaited(_ensurePermissionAndRegistration());
      } else if (_token != null &&
          _authorizationStatus != PushAuthorizationStatus.denied &&
          _authorizationStatus != PushAuthorizationStatus.unknown) {
        unawaited(_registerCurrentToken());
      }
    }
  }

  Future<void> _ensurePermissionAndRegistration() async {
    if (_disposed || !_isPaired) return;
    await _refreshStatusAndRegister(forceRegister: false);
  }

  Future<void> _refreshStatusAndRegister({required bool forceRegister}) async {
    final PushStatus status;
    try {
      status = await _pushService.getStatus();
    } catch (error) {
      debugPrint('push: getStatus failed: $error');
      return;
    }
    if (_disposed) return;

    final prevStatus = _authorizationStatus;
    _authorizationStatus = status.status;
    _platform = status.platform;
    _env = status.env;
    if (status.token != null && status.token!.isNotEmpty) {
      _token = status.token;
    }
    if (prevStatus != _authorizationStatus) {
      if (_authorizationStatus != PushAuthorizationStatus.denied) {
        _deniedHintDismissed = false;
      }
      _notify();
    }

    if (_authorizationStatus == PushAuthorizationStatus.denied) {
      return;
    }

    if (!_isPaired) return;

    if (_authorizationStatus == PushAuthorizationStatus.notDetermined &&
        !_permissionRequested &&
        !_permissionInFlight) {
      _permissionRequested = true;
      _permissionInFlight = true;
      try {
        final result = await _pushService.requestPermission();
        if (_disposed) return;
        final before = _authorizationStatus;
        _authorizationStatus = result.status;
        if (before != _authorizationStatus) {
          _notify();
        }
      } catch (error) {
        debugPrint('push: requestPermission failed: $error');
      } finally {
        _permissionInFlight = false;
      }
      return;
    }

    if (_authorizationStatus.isAuthorized) {
      if (_token != null) {
        await _registerCurrentToken(force: forceRegister);
      } else if (!_permissionInFlight) {
        // Already authorized on iOS: calling requestPermission() does not
        // prompt and asks UIApplication to deliver the current APNs token via
        // onToken.
        _permissionInFlight = true;
        try {
          await _pushService.requestPermission();
        } catch (error) {
          debugPrint('push: requestPermission token refresh failed: $error');
        } finally {
          _permissionInFlight = false;
        }
      }
    }
  }

  Future<void> _enqueueKeychainRpc(Future<void> Function() op) {
    final next = _keychainRpcTail.then((_) async {
      try {
        await op();
      } catch (error) {
        debugPrint('push: keychain RPC failed: $error');
      }
    });
    _keychainRpcTail = next;
    return next;
  }

  Future<void> _enqueueRelayRpc(Future<void> Function() op) {
    final next = _relayRpcTail.then((_) async {
      try {
        await op();
      } catch (error) {
        debugPrint('push: relay RPC failed: $error');
      }
    });
    _relayRpcTail = next;
    return next;
  }

  Future<void> _registerCurrentToken({bool force = false}) async {
    if (_disposed || !_isPaired) return;
    if (_authorizationStatus == PushAuthorizationStatus.denied) return;
    final token = _token;
    final identity = _roomController.identity;
    if (token == null || token.isEmpty || identity == null) return;
    final relay = _roomController.relay;
    if (!relay.isValid) return;

    final platform = _platform;
    final env = _env;
    final key =
        '${relay.endpoint}|${identity.fingerprintSha256}|$platform|$env|$token';
    if (!force && _lastRegisteredKey == key) return;

    final epoch = _identityEpoch;
    await _enqueueRelayRpc(() async {
      if (_disposed || epoch != _identityEpoch || !_isPaired) return;
      if (_authorizationStatus == PushAuthorizationStatus.denied) return;
      if (!force && _lastRegisteredKey == key) return;
      try {
        await _relayClient.registerToken(
          relay: relay,
          identity: identity,
          platform: platform,
          env: env,
          token: token,
        );
        if (!_disposed && epoch == _identityEpoch) {
          _lastRegisteredKey = key;
        }
      } catch (error) {
        // Non-fatal: log and retry on the next token/room/resume event.
        debugPrint('push: registerToken failed: $error');
      }
    });
  }

  Future<void> _syncSharedKeychain({
    required RoomIdentity identity,
    required RoomInfo room,
  }) async {
    if (_disposed) return;
    final material = buildSharedPushKeychainMaterial(
      identity,
      decoder: _agentsDecoder,
    );
    if (material == null) return;
    final nodes = extractNodeHostKeysHex(room);
    final digest = sharedPushKeychainDigest(
      x25519PrivHex: material.x25519PrivHex,
      hwKeyId: material.hwKeyId,
      roomId: room.room,
      nodes: nodes,
    );
    if (_lastKeychainDigest == digest) return;

    final epoch = _identityEpoch;
    await _enqueueKeychainRpc(() async {
      if (_disposed || epoch != _identityEpoch) return;
      if (_lastKeychainDigest == digest) return;
      try {
        final ok = await _pushService.syncSharedPushKeychain(
          x25519PrivHex: material.x25519PrivHex,
          hwKeyId: material.hwKeyId,
          roomId: room.room,
          nodes: nodes,
        );
        if (ok && !_disposed && epoch == _identityEpoch) {
          _lastKeychainDigest = digest;
        }
      } catch (error) {
        debugPrint('push: syncSharedPushKeychain failed: $error');
      }
    });
  }

  Future<void> _reconcileDeliveredNotifications(RoomInfo room) async {
    if (_disposed || room.room.isEmpty) return;
    final onlineNodes = <String>{
      for (final node in room.nodes)
        if (node.online &&
            node.name.isNotEmpty &&
            node.hasVerifiedAgentsSnapshot)
          node.name,
    };
    if (onlineNodes.isEmpty) return;
    final activeAlertIds = <String>{};
    for (final node in room.nodes) {
      if (!node.online ||
          node.name.isEmpty ||
          !node.hasVerifiedAgentsSnapshot) {
        continue;
      }
      for (final agent in node.agents) {
        if (agent.state != AgentState.blocked &&
            agent.state != AgentState.error) {
          continue;
        }
        final since = agent.effectiveSince.trim();
        if (since.isEmpty) continue;
        activeAlertIds.add(
          computeAlertEnvelopeId(
            roomId: room.room,
            nodeName: node.name,
            tab: agent.tab,
            state: agent.state.name,
            since: since,
          ),
        );
      }
    }
    final sortedNodes = onlineNodes.toList()..sort();
    final sortedAlerts = activeAlertIds.toList()..sort();
    final digest =
        '${room.room}|${sortedNodes.join(',')}|${sortedAlerts.join(',')}';
    if (_lastReconciledNotificationsDigest == digest) return;
    _lastReconciledNotificationsDigest = digest;
    try {
      await _pushService.reconcileDeliveredNotifications(
        roomId: room.room,
        onlineNodes: onlineNodes,
        activeAlertIds: activeAlertIds,
      );
    } catch (error) {
      debugPrint('push: reconcileDeliveredNotifications failed: $error');
    }
  }

  void _notify() {
    if (!_disposed) {
      notifyListeners();
    }
  }

  @override
  void dispose() {
    _disposed = true;
    _identityEpoch += 1;
    _roomController.removeListener(_onRoomChanged);
    unawaited(_tokenSub?.cancel());
    unawaited(_tapSub?.cancel());
    _tokenSub = null;
    _tapSub = null;
    _onTapDispatch = null;
    super.dispose();
  }
}
