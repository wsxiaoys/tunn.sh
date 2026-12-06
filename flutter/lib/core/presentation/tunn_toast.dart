import 'package:flutter/material.dart';

/// Default display duration for transient toast notifications.
const Duration kTunnToastDuration = Duration(seconds: 2);

/// Shows a transient [SnackBar] toast using the nearest [ScaffoldMessenger],
/// replacing any currently visible toast so rapid notifications never queue.
///
/// Safely no-ops if no [ScaffoldMessenger] is present in [context].
void showTunnToast(
  BuildContext context,
  String message, {
  SnackBarAction? action,
  Duration duration = kTunnToastDuration,
}) {
  showTunnToastForMessenger(
    ScaffoldMessenger.maybeOf(context),
    message,
    action: action,
    duration: duration,
  );
}

/// Shows a transient [SnackBar] toast on a pre-captured [messenger] (for
/// example, when presenting feedback after popping a bottom sheet or dialog).
///
/// Safely no-ops if [messenger] is `null` or no longer mounted.
void showTunnToastForMessenger(
  ScaffoldMessengerState? messenger,
  String message, {
  SnackBarAction? action,
  Duration duration = kTunnToastDuration,
}) {
  if (messenger == null || !messenger.mounted) {
    return;
  }
  messenger
    ..hideCurrentSnackBar()
    ..showSnackBar(
      SnackBar(
        content: Text(message),
        action: action,
        duration: duration,
      ),
    );
}
