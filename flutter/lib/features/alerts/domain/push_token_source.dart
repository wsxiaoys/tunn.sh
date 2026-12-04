/// One push notification delivered by the OS carrying the opaque base64
/// sealed box (`tunn_box`). [tapped] is true when the user tapped the
/// notification (and expects deep-linking to the node & tab), false when it
/// arrived while foregrounded.
class PushNotificationEvent {
  const PushNotificationEvent({required this.sealedBox, required this.tapped});

  final String sealedBox;
  final bool tapped;
}

/// Platform seam for APNs registration and incoming push notifications.
/// Abstracted behind this interface so token registration, prefs upload,
/// foreground suppression, and deep-linking are unit-testable without iOS.
abstract interface class PushTokenSource {
  /// Asks the OS for push permission and triggers remote notification
  /// registration. Returns true when permission was granted.
  Future<bool> requestPermission();

  /// Returns the most recently delivered APNs device token (hex), or null if
  /// not yet registered / unsupported on this platform.
  Future<String?> getToken();

  /// Emits each newly registered or refreshed APNs device token (hex).
  Stream<String> get onTokenRefresh;

  /// Emits notifications received while foregrounded (`tapped: false`) or
  /// tapped by the user (`tapped: true`).
  Stream<PushNotificationEvent> get onNotification;

  /// Returns the push event that cold-launched the app, if any (once).
  Future<PushNotificationEvent?> getInitialNotification();
}
