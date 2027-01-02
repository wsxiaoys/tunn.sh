import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';

/// Platform bridge for push registration (iOS APNs and Android FCM),
/// encrypted-alert key sync, and notification tap routing via Pigeon
/// (`TunnPushHostApi` / `TunnPushFlutterApi`).
///
/// Abstracted behind an interface so unit and widget tests run without platform
/// channels.
abstract interface class PushService {
  /// Fires whenever the platform delivers or rotates the push device token
  /// (APNs on iOS, FCM on Android).
  Stream<PushTokenEvent> get onToken;

  /// Fires when the user taps a delivered notification while the app is alive.
  Stream<PushTapPayload> get onNotificationTap;

  /// Fires when the platform receives a verified silent alert dismissal while
  /// the app is alive.
  Stream<PushAlertDismissEvent> get onAlertDismiss;

  /// Fires when a foreground push notification arrives while the app is alive
  /// so Dart can immediately drain any decrypted alerts queued by the iOS
  /// NotificationService extension.
  Stream<void> get onDeliveredAlert;

  /// Prompts the user for notification permission (or immediately triggers
  /// token delivery when already authorized).
  Future<PushPermissionResult> requestPermission();

  /// Reads the current authorization status, push platform (`ios` or
  /// `android`), environment (`sandbox` or `prod`), and any cached device token
  /// without prompting.
  Future<PushStatus> getStatus();

  /// One-shot read of a cold-launch notification tap payload, or null.
  Future<PushTapPayload?> getInitialNotification();

  /// Writes the shared push decryption material to the iOS shared Keychain
  /// group for the NotificationService extension.
  Future<bool> syncSharedPushKeychain({
    required String x25519PrivHex,
    required String roomId,
    required Map<String, String> nodes,
    String? hwKeyId,
  });

  /// Deletes the shared push decryption item from the iOS shared Keychain.
  Future<bool> clearSharedPushKeychain();

  /// Clears delivered notifications matching `(node, tab)`, or all delivered
  /// notifications when both are omitted.
  Future<void> clearDeliveredNotifications({String? node, String? tab});

  /// Clears the app icon badge count on foreground.
  Future<void> clearBadge();

  /// Opens the app's page in the iOS system Settings app.
  Future<bool> openSystemSettings();

  /// Drains decrypted push alerts queued by the iOS NotificationService
  /// extension in the shared Keychain.
  Future<List<DeliveredPushAlert>> drainDeliveredAlerts();

  /// Drains verified silent alert dismissals queued by iOS in the shared
  /// Keychain.
  Future<List<PushAlertDismissEvent>> drainDismissedAlerts();

  /// Reconciles delivered system notifications for [roomId], removing stale
  /// notifications belonging to [onlineNodes] whose alert IDs are no longer in
  /// [activeAlertIds].
  Future<void> reconcileDeliveredNotifications({
    required String roomId,
    required Set<String> onlineNodes,
    required Set<String> activeAlertIds,
  });

  /// Fires whenever iOS ActivityKit emits a push-to-start token, an active
  /// Live Activity push token, or signals that the active update token should
  /// be cleared.
  Stream<LiveActivityTokenEvent> get onLiveActivityToken;

  /// Fires when the app receives an in-app deep link (e.g. `tunn://inbox` from
  /// tapping the Live Activity or Android Live Status notification) while
  /// alive.
  Stream<String> get onDeepLink;

  /// Returns true when the current platform supports Live Activity / Live
  /// Status (iOS 16.2+ and Android); false on desktop/unsupported platforms.
  Future<bool> isLiveActivitySupported();

  /// Persists the active Live Activity / Live Status enabled state on the
  /// native layer (used by Android's
  /// background FCM receiver and iOS ActivityKit observers).
  Future<void> setLiveActivityEnabled(bool enabled);

  /// Syncs room-level aggregate agent counts to the active Live Activity (iOS)
  /// or ongoing Live Status notification (Android).
  Future<void> syncLiveActivity(LiveActivityCounts counts);

  /// Ends any active Live Activity or Live Status notification. When
  /// [dismissImmediately] is false, platforms may show a brief "All done"
  /// state before auto-dismissing.
  Future<void> endLiveActivity({bool dismissImmediately = false});

  /// One-shot consume of a cold-launch deep link URI (e.g. `tunn://inbox`),
  /// or null.
  Future<String?> getInitialDeepLink();

  void dispose();
}

/// Relay transport for `push register`, `push unregister`, and `push live`,
/// backed by the embedded libtunn engine's `tunn_relay_exec` export.
abstract interface class PushRelayClient {
  Future<void> registerToken({
    required RelayConfig relay,
    required RoomIdentity identity,
    String platform = 'ios',
    required String env,
    required String token,
  });

  Future<void> unregister({
    required RelayConfig relay,
    required RoomIdentity identity,
  });

  Future<void> registerLiveActivity({
    required RoomIdentity identity,
    required RelayConfig relay,
    required bool enabled,
    String? platform,
    String? env,
    String? startToken,
    String? updateToken,
    bool clearUpdateToken = false,
    bool armed = false,
  });
}
