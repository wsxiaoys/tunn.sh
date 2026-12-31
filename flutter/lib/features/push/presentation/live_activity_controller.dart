import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/push/domain/live_activity_preferences.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/domain/push_service.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

/// Canonical deep link URI opened when tapping the iOS Live Activity or Android
/// Live Status notification.
const String tunnInboxDeepLink = 'tunn://inbox';

/// Returns true when [rawUrl] targets the app's Inbox tab (`tunn://inbox`).
bool isInboxDeepLink(String rawUrl) {
  final uri = Uri.tryParse(rawUrl.trim());
  if (uri == null) return false;
  return uri.scheme.toLowerCase() == 'tunn' &&
      uri.host.toLowerCase() == 'inbox';
}

/// Returns true when [rawUrl] is a tunn.sh pairing link
/// (`https://app.tunn.sh/#t=…`), the URL the room TUI's QR code encodes.
bool isPairingDeepLink(String rawUrl) => PairingLink.isPairingUrl(rawUrl);

/// Coordinates opt-in Live Activity (iOS ActivityKit) and Live Status
/// notification (Android FCM) state, token sync with the relay, foreground
/// count mirroring, unpair cleanup, and `tunn://inbox` deep-link dispatch.
///
/// Disabled by default (`false`): enabling requires an explicit opt-in toggle
/// because Apple's `liveactivity` pushes and Android's `live_summary` messages
/// carry room-level aggregate counts in plaintext (never node names, paths,
/// commands, or terminal text).
class LiveActivityController extends ChangeNotifier {
  LiveActivityController({
    required this._pushService,
    required this._relayClient,
    required this._roomController,
    required this._preferences,
  }) {
    _tokenSub = _pushService.onLiveActivityToken.listen(_onTokenEvent);
    _deepLinkSub = _pushService.onDeepLink.listen(_onDeepLink);
    _roomController.addListener(_onRoomChanged);
  }

  final PushService _pushService;
  final PushRelayClient _relayClient;
  final RoomController _roomController;
  final LiveActivityPreferences _preferences;

  StreamSubscription<LiveActivityTokenEvent>? _tokenSub;
  StreamSubscription<String>? _deepLinkSub;

  bool _loaded = false;
  Future<void>? _loadFuture;
  bool _isSupported = false;
  bool _enabled = false;
  bool _updating = false;
  int _mutationEpoch = 0;
  bool _disposed = false;
  bool _initialDeepLinkChecked = false;

  String _platform = 'ios';
  String _env = 'prod';
  PushAuthorizationStatus _authorizationStatus =
      PushAuthorizationStatus.unknown;

  String? _startToken;
  String? _updateToken;
  bool _pushToStartArmed = false;
  int _resumeDisarmInFlight = 0;
  bool _initialIosDisarmAttempted = false;
  bool _wasActive = false;
  int? _staleSnapshotVersion;
  bool _pendingIdleCleanup = false;
  bool _pendingClearUpdateTokenOnResume = false;
  LiveActivityCounts? _lastSyncedCounts;
  String? _lastRelaySyncKey;
  Future<void> _relayRpcTail = Future<void>.value();
  Future<void>? _syncRelayInFlight;
  bool _syncRelayPending = false;
  bool _syncRelayPendingForce = false;
  bool _syncRelayPendingClearUpdate = false;

  String? _pendingDeepLink;
  void Function(String url)? _onDeepLinkDispatch;

  /// Whether [load] has finished reading persisted state and platform support.
  bool get isLoaded => _loaded;

  /// True on iOS 16.2+ and Android; false on desktop or unsupported runtimes.
  bool get isSupported => _isSupported;

  /// Whether the user has opted in to Live Activity / Live Status.
  bool get isEnabled => _enabled;

  /// True while an opt-in/out toggle transition is in flight.
  bool get isUpdating => _updating;

  /// Active mobile push platform (`"ios"` or `"android"`).
  String get platform => _platform;

  /// Last observed system notification authorization status.
  PushAuthorizationStatus get authorizationStatus => _authorizationStatus;

  /// Pending cold-launch or queued deep link waiting for a UI handler.
  String? get pendingDeepLink => _pendingDeepLink;

  bool get _isPaired =>
      _roomController.status == RoomStatus.ready &&
      _roomController.room != null &&
      _roomController.room!.room.isNotEmpty &&
      _roomController.identity != null &&
      _roomController.relay.isValid;

  /// Loads persisted preference, checks platform support, syncs native state,
  /// and consumes any cold-launch deep link.
  ///
  /// Concurrent calls share a single in-flight future so startup callers (such
  /// as `main.dart` and `AppShell`) never duplicate native queries or clobber
  /// an intervening toggle/unpair mutation.
  Future<void> load() {
    if (_disposed || _loaded) return Future<void>.value();
    return _loadFuture ??= _performLoad();
  }

  Future<void> _performLoad() async {
    final loadEpoch = _mutationEpoch;
    try {
      final enabled = await _preferences.readEnabled();
      if (_disposed) return;
      if (loadEpoch == _mutationEpoch) {
        _enabled = enabled;
      }

      try {
        _isSupported = await _pushService.isLiveActivitySupported();
      } catch (error) {
        debugPrint('live_activity: isLiveActivitySupported failed: $error');
        _isSupported = false;
      }
      if (_disposed) return;

      await _refreshPlatformStatus();
      if (_disposed) return;

      _loaded = true;
      _notify();

      unawaited(_checkInitialDeepLink());

      if (_isSupported && loadEpoch == _mutationEpoch) {
        if (_enabled) {
          _pendingIdleCleanup = true;
        }
        try {
          await _pushService.setLiveActivityEnabled(_enabled);
        } catch (error) {
          debugPrint('live_activity: setLiveActivityEnabled failed: $error');
        }
        if (!_disposed &&
            loadEpoch == _mutationEpoch &&
            _enabled &&
            _isPaired) {
          await _syncRelay(force: false);
          if (!_disposed && loadEpoch == _mutationEpoch) {
            _syncRoomCounts(force: true);
          }
        }
      }
    } finally {
      _loadFuture = null;
    }
  }

  /// Registers the UI handler that routes deep links (e.g. `tunn://inbox`).
  void attachDeepLinkHandler(void Function(String url) handler) {
    _onDeepLinkDispatch = handler;
    _flushPendingDeepLink();
  }

  void detachDeepLinkHandler(void Function(String url) handler) {
    if (identical(_onDeepLinkDispatch, handler)) {
      _onDeepLinkDispatch = null;
    }
  }

  /// Opens the app's system Settings page (for re-enabling denied notifications).
  Future<bool> openSystemSettings() => _pushService.openSystemSettings();

  /// Refreshes system notification status from the native bridge.
  Future<void> refreshStatus() async {
    if (_disposed) return;
    final before = _authorizationStatus;
    await _refreshPlatformStatus();
    if (!_disposed && before != _authorizationStatus) {
      _notify();
    }
  }

  /// Enables or disables Live Activity / Live Status, persists the choice,
  /// updates native state, and notifies the relay.
  Future<void> setEnabled(bool enabled) async {
    if (_disposed) return;
    if (_enabled == enabled && !_updating) return;

    final epoch = ++_mutationEpoch;
    _enabled = enabled;
    _updating = true;
    _notify();

    try {
      await _preferences.writeEnabled(enabled);
    } catch (error) {
      debugPrint('live_activity: preferences write failed: $error');
    }
    if (_disposed || epoch != _mutationEpoch) return;

    if (!enabled) {
      _pushToStartArmed = false;
      _initialIosDisarmAttempted = false;
      _wasActive = false;
      _pendingIdleCleanup = false;
      _pendingClearUpdateTokenOnResume = false;
      _lastSyncedCounts = null;
      _lastRelaySyncKey = null;
      _updateToken = null;
      try {
        await _pushService.endLiveActivity(dismissImmediately: true);
      } catch (error) {
        debugPrint('live_activity: endLiveActivity failed: $error');
      }
      if (_disposed || epoch != _mutationEpoch) return;
      try {
        await _pushService.setLiveActivityEnabled(false);
      } catch (error) {
        debugPrint('live_activity: setLiveActivityEnabled(false) failed: $error');
      }
      if (_disposed || epoch != _mutationEpoch) return;
      final identity = _roomController.identity;
      final relay = _roomController.relay;
      if (identity != null && relay.isValid) {
        await _disableOnRelay(
          identity,
          relay,
          logContext: 'disable on relay',
          expectedEpoch: epoch,
        );
      }
    } else {
      await _refreshPlatformStatus();
      if (_disposed || epoch != _mutationEpoch) return;
      try {
        await _pushService.setLiveActivityEnabled(true);
      } catch (error) {
        debugPrint('live_activity: setLiveActivityEnabled(true) failed: $error');
      }
      if (_disposed || epoch != _mutationEpoch) return;
      if (_isPaired) {
        await _syncRelay(force: true);
        if (_disposed || epoch != _mutationEpoch) return;
        _syncRoomCounts(force: true);
      }
    }

    if (!_disposed && epoch == _mutationEpoch) {
      _updating = false;
      _notify();
    }
  }

  /// Marks the currently held [RoomController.room] snapshot as stale (e.g.
  /// when the app enters the background or locks) so foreground resume waits
  /// for a fresh live [RoomInfo] before deciding whether an iOS Live Activity
  /// or Android Live Status notification should be cleaned up as idle.
  void markRoomSnapshotStale() {
    if (_disposed) return;
    _staleSnapshotVersion = _roomController.liveSnapshotVersion;
  }

  bool get _isRoomSnapshotStale {
    final staleVersion = _staleSnapshotVersion;
    if (staleVersion == null) return false;
    if (_roomController.liveSnapshotVersion != staleVersion) {
      _staleSnapshotVersion = null;
      return false;
    }
    return true;
  }

  /// Arms iOS push-to-start on the relay when the app enters the background,
  /// riding the native background grace task. No-op on Android (data-only FCM)
  /// or when Live Activity is not enabled/paired/supported.
  Future<void> handleBackground() async {
    if (_disposed) return;
    _pushToStartArmed = true;
    if (!_loaded || !_isSupported || !_enabled || !_isPaired) return;
    if (_platform != 'ios') return;
    await _syncRelay(force: false);
  }

  /// Called on foreground resume to disarm push-to-start, refresh notification
  /// status, re-sync relay registration, and push the latest room counts to
  /// native.
  Future<void> handleForegroundResume() async {
    if (_disposed) return;
    final wasArmed = _pushToStartArmed;
    _pushToStartArmed = false;
    if (!_loaded) return;
    _resumeDisarmInFlight += 1;
    try {
      final before = _authorizationStatus;
      await _refreshPlatformStatus();
      if (_disposed) return;
      if (before != _authorizationStatus) {
        _notify();
      }
      if (_isSupported && _enabled && _isPaired) {
        _pendingIdleCleanup = true;
        if (_platform == 'ios' && _updateToken == null) {
          _pendingClearUpdateTokenOnResume = true;
          await _syncRelay(force: wasArmed);
        } else {
          _pendingClearUpdateTokenOnResume = false;
          await _syncRelay(force: true);
        }
      }
    } finally {
      _resumeDisarmInFlight -= 1;
    }
    if (!_disposed &&
        _resumeDisarmInFlight == 0 &&
        _isSupported &&
        _enabled &&
        _isPaired) {
      _syncRoomCounts(force: true);
    }
  }

  /// Disables Live Activity, clears local state, ends any active Live Activity,
  /// and unregisters on the relay when the user disconnects/unpairs.
  Future<void> handleClearIdentity(
    RoomIdentity? identity,
    RelayConfig relay,
  ) async {
    final wasEnabled = _enabled;
    final wasUpdating = _updating;
    final clearEpoch = ++_mutationEpoch;
    _enabled = false;
    _updating = false;
    _pushToStartArmed = false;
    _initialIosDisarmAttempted = false;
    _wasActive = false;
    _staleSnapshotVersion = null;
    _pendingIdleCleanup = false;
    _pendingClearUpdateTokenOnResume = false;
    _lastSyncedCounts = null;
    _lastRelaySyncKey = null;
    _startToken = null;
    _updateToken = null;

    // Enqueue the relay disable synchronously before any await (and before
    // notifying listeners) so it is strictly ordered ahead of any subsequent
    // room's enable RPC on `_relayRpcTail`.
    Future<void>? disableRelayFuture;
    if (identity != null && relay.isValid) {
      disableRelayFuture = _disableOnRelay(
        identity,
        relay,
        logContext: 'relay disable on unpair',
        expectedEpoch: null,
      );
    }

    if (wasEnabled || wasUpdating) {
      _notify();
    }
    try {
      await _preferences.clear();
    } catch (error) {
      debugPrint('live_activity: preferences clear failed: $error');
    }
    if (clearEpoch == _mutationEpoch) {
      try {
        await _pushService.endLiveActivity(dismissImmediately: true);
      } catch (error) {
        debugPrint('live_activity: endLiveActivity on unpair failed: $error');
      }
    }
    if (clearEpoch == _mutationEpoch) {
      try {
        await _pushService.setLiveActivityEnabled(false);
      } catch (error) {
        debugPrint(
          'live_activity: setLiveActivityEnabled(false) on unpair failed: $error',
        );
      }
    }
    if (disableRelayFuture != null) {
      await disableRelayFuture;
    }
  }

  Future<void> _refreshPlatformStatus() async {
    try {
      final status = await _pushService.getStatus();
      if (_disposed) return;
      _platform = status.platform;
      _env = status.env;
      _authorizationStatus = status.status;
    } catch (error) {
      debugPrint('live_activity: getStatus failed: $error');
    }
  }

  Future<void> _checkInitialDeepLink() async {
    if (_initialDeepLinkChecked || _disposed) return;
    _initialDeepLinkChecked = true;
    try {
      final url = await _pushService.getInitialDeepLink();
      if (_disposed || url == null || url.isEmpty) return;
      _enqueueDeepLink(url);
    } catch (error) {
      debugPrint('live_activity: getInitialDeepLink failed: $error');
    }
  }

  void _onDeepLink(String url) {
    if (_disposed || url.trim().isEmpty) return;
    _enqueueDeepLink(url.trim());
  }

  void _enqueueDeepLink(String url) {
    _pendingDeepLink = url;
    _flushPendingDeepLink();
  }

  void _flushPendingDeepLink() {
    final url = _pendingDeepLink;
    final handler = _onDeepLinkDispatch;
    if (url == null || handler == null || _disposed) return;
    _pendingDeepLink = null;
    handler(url);
  }

  void _onTokenEvent(LiveActivityTokenEvent event) {
    if (_disposed) return;
    _platform = 'ios';
    _env = event.env;
    var clearUpdateToken = false;
    switch (event.kind) {
      case LiveActivityTokenKind.start:
        _startToken = event.token;
      case LiveActivityTokenKind.update:
        _updateToken = event.token;
        _pendingClearUpdateTokenOnResume = false;
      case LiveActivityTokenKind.clearUpdate:
        _updateToken = null;
        clearUpdateToken = true;
    }
    if (_enabled && _isPaired) {
      unawaited(_syncRelay(force: true, clearUpdateToken: clearUpdateToken));
    }
  }

  void _onRoomChanged() {
    if (_disposed) return;
    if (_roomController.status == RoomStatus.needsSetup) {
      _lastRelaySyncKey = null;
      _lastSyncedCounts = null;
      _wasActive = false;
      _staleSnapshotVersion = null;
      _pendingIdleCleanup = false;
      _pendingClearUpdateTokenOnResume = false;
      _initialIosDisarmAttempted = false;
      return;
    }
    if (!_loaded || !_isSupported || !_enabled || !_isPaired) {
      return;
    }
    if (_resumeDisarmInFlight > 0) {
      return;
    }
    if (_platform == 'ios' &&
        !_pushToStartArmed &&
        _lastRelaySyncKey == null &&
        !_initialIosDisarmAttempted) {
      _initialIosDisarmAttempted = true;
      unawaited(_disarmInitialIosThenSyncCounts());
      return;
    }
    unawaited(_syncRelay(force: false));
    _syncRoomCounts();
  }

  Future<void> _disarmInitialIosThenSyncCounts() async {
    final epoch = _mutationEpoch;
    _resumeDisarmInFlight += 1;
    try {
      await _syncRelay(force: false);
    } finally {
      _resumeDisarmInFlight -= 1;
    }
    if (!_disposed &&
        epoch == _mutationEpoch &&
        _resumeDisarmInFlight == 0 &&
        _isSupported &&
        _enabled &&
        _isPaired) {
      _syncRoomCounts(force: true);
    }
  }

  void _syncRoomCounts({bool force = false}) {
    if (_disposed || !_isSupported || !_enabled || !_isPaired) return;
    if (_isRoomSnapshotStale) return;
    final room = _roomController.room;
    if (room == null) return;
    final counts = LiveActivityCounts.fromRoom(room);
    if (counts.isActive) {
      _pendingIdleCleanup = false;
      final hadPendingClear = _pendingClearUpdateTokenOnResume;
      _pendingClearUpdateTokenOnResume = false;
      if (!force && !hadPendingClear && _lastSyncedCounts == counts) return;
      _lastSyncedCounts = counts;
      _wasActive = true;
      unawaited(_safeSyncLiveActivity(counts));
    } else {
      if (_pendingClearUpdateTokenOnResume) {
        _pendingClearUpdateTokenOnResume = false;
        if (_platform == 'ios' && _updateToken == null) {
          unawaited(_syncRelay(force: true, clearUpdateToken: true));
        }
      }
      if (_wasActive) {
        _wasActive = false;
        _pendingIdleCleanup = false;
        _lastSyncedCounts = counts;
        unawaited(_safeEndLiveActivity(dismissImmediately: false));
      } else if (_pendingIdleCleanup && _roomController.liveSnapshotVersion > 0) {
        _pendingIdleCleanup = false;
        final shouldEnd =
            (_platform == 'ios' && _updateToken != null) ||
            _platform == 'android';
        if (shouldEnd) {
          _lastSyncedCounts = counts;
          unawaited(_safeEndLiveActivity(dismissImmediately: false));
        }
      }
    }
  }

  Future<void> _safeSyncLiveActivity(LiveActivityCounts counts) async {
    try {
      await _pushService.syncLiveActivity(counts);
    } catch (error) {
      debugPrint('live_activity: syncLiveActivity failed: $error');
    }
  }

  Future<void> _safeEndLiveActivity({required bool dismissImmediately}) async {
    try {
      await _pushService.endLiveActivity(
        dismissImmediately: dismissImmediately,
      );
    } catch (error) {
      debugPrint('live_activity: endLiveActivity failed: $error');
    }
  }

  Future<void> _syncRelay({
    required bool force,
    bool clearUpdateToken = false,
  }) async {
    if (_disposed || !_enabled || !_isPaired) return;
    if (_syncRelayInFlight != null) {
      _syncRelayPending = true;
      _syncRelayPendingForce = _syncRelayPendingForce || force;
      if (clearUpdateToken) {
        _syncRelayPendingClearUpdate = true;
      } else if (_platform == 'ios' && _updateToken != null) {
        _syncRelayPendingClearUpdate = false;
      }
      await _syncRelayInFlight;
      return;
    }

    final future = _runSyncRelayLoop(
      force: force,
      clearUpdateToken: clearUpdateToken,
    );
    _syncRelayInFlight = future;
    try {
      await future;
    } finally {
      if (identical(_syncRelayInFlight, future)) {
        _syncRelayInFlight = null;
      }
    }
  }

  Future<void> _runSyncRelayLoop({
    required bool force,
    required bool clearUpdateToken,
  }) async {
    var nextForce = force;
    var nextClear = clearUpdateToken;
    while (true) {
      await _performSyncRelay(
        force: nextForce,
        clearUpdateToken: nextClear,
      );
      if (!_syncRelayPending || _disposed || !_enabled || !_isPaired) {
        _syncRelayPending = false;
        _syncRelayPendingForce = false;
        _syncRelayPendingClearUpdate = false;
        return;
      }
      nextForce = _syncRelayPendingForce;
      nextClear =
          _syncRelayPendingClearUpdate &&
          _platform == 'ios' &&
          _updateToken == null;
      _syncRelayPending = false;
      _syncRelayPendingForce = false;
      _syncRelayPendingClearUpdate = false;
    }
  }

  Future<void> _enqueueRelayRpc(Future<void> Function() op) {
    final next = _relayRpcTail.then((_) async {
      try {
        await op();
      } catch (error) {
        debugPrint('live_activity: relay RPC failed: $error');
      }
    });
    _relayRpcTail = next;
    return next;
  }

  Future<void> _disableOnRelay(
    RoomIdentity identity,
    RelayConfig relay, {
    required String logContext,
    required int? expectedEpoch,
  }) {
    return _enqueueRelayRpc(() async {
      if (expectedEpoch != null &&
          (_disposed || expectedEpoch != _mutationEpoch)) {
        return;
      }
      try {
        await _relayClient.registerLiveActivity(
          identity: identity,
          relay: relay,
          enabled: false,
        );
      } catch (error) {
        debugPrint('live_activity: $logContext failed: $error');
      }
    });
  }

  Future<void> _performSyncRelay({
    required bool force,
    bool clearUpdateToken = false,
  }) async {
    if (_disposed || !_enabled || !_isPaired) return;
    final identity = _roomController.identity;
    final relay = _roomController.relay;
    if (identity == null || !relay.isValid) return;

    final platform = _platform;
    final env = _env;
    final startToken = platform == 'ios' ? _startToken : null;
    final updateToken = platform == 'ios' && !clearUpdateToken
        ? _updateToken
        : null;
    final armed = platform == 'ios' ? _pushToStartArmed : false;
    final key =
        '${relay.endpoint}|${identity.fingerprintSha256}|$platform|$env|'
        '${startToken ?? ''}|${updateToken ?? ''}|$clearUpdateToken|$armed';
    if (!force && _lastRelaySyncKey == key) return;

    final syncEpoch = _mutationEpoch;
    await _enqueueRelayRpc(() async {
      if (_disposed || !_enabled || !_isPaired || syncEpoch != _mutationEpoch) {
        return;
      }
      if (!force && _lastRelaySyncKey == key) return;
      try {
        await _relayClient.registerLiveActivity(
          identity: identity,
          relay: relay,
          enabled: true,
          platform: platform,
          env: env,
          startToken: startToken,
          updateToken: updateToken,
          clearUpdateToken: clearUpdateToken,
          armed: armed,
        );
        if (!_disposed &&
            _enabled &&
            _isPaired &&
            syncEpoch == _mutationEpoch) {
          _lastRelaySyncKey = key;
        }
      } catch (error) {
        debugPrint('live_activity: registerLiveActivity failed: $error');
      }
    });
  }

  void _notify() {
    if (!_disposed) {
      notifyListeners();
    }
  }

  @override
  void dispose() {
    _disposed = true;
    _roomController.removeListener(_onRoomChanged);
    unawaited(_tokenSub?.cancel());
    unawaited(_deepLinkSub?.cancel());
    _tokenSub = null;
    _deepLinkSub = null;
    _onDeepLinkDispatch = null;
    super.dispose();
  }
}
