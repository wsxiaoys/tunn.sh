import 'package:conduit/features/push/domain/push_models.dart';
import 'package:conduit/features/room/domain/room_identity.dart';

/// Platform bridge for APNs registration, shared-keychain sync, and
/// notification tap routing over the `sh.tunn/push` MethodChannel.
///
/// Abstracted behind an interface so unit and widget tests run without platform
/// channels.
abstract interface class PushService {
  /// Fires whenever iOS delivers or rotates the APNs device token.
  Stream<PushTokenEvent> get onToken;

  /// Fires when the user taps a delivered notification while the app is alive.
  Stream<PushTapPayload> get onNotificationTap;

  /// Fires when iOS receives a verified silent alert dismissal while the app
  /// is alive.
  Stream<PushAlertDismissEvent> get onAlertDismiss;

  /// Prompts the user for alert/sound/badge permission (or immediately calls
  /// `registerForRemoteNotifications()` when already authorized).
  Future<PushPermissionResult> requestPermission();

  /// Reads the current authorization status, APNs environment (`sandbox` or
  /// `prod`), and any cached device token without prompting.
  Future<PushStatus> getStatus();

  /// One-shot read of a cold-launch notification tap payload, or null.
  Future<PushTapPayload?> getInitialNotification();

  /// Writes the shared push decryption material to the iOS shared Keychain
  /// group for the NotificationService extension.
  Future<bool> syncSharedPushKeychain({
    required String x25519PrivHex,
    required String roomId,
    required Map<String, String> nodes,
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

  void dispose();
}

/// Relay transport for `push register` and `push unregister`, backed by the
/// embedded libtunn engine's `tunn_relay_exec` export.
abstract interface class PushRelayClient {
  Future<void> registerToken({
    required RelayConfig relay,
    required RoomIdentity identity,
    required String env,
    required String token,
  });

  Future<void> unregister({
    required RelayConfig relay,
    required RoomIdentity identity,
  });
}
