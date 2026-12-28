import 'dart:convert';

import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/native/tunn_ffi_worker.dart';

/// Default SSH username expected by the tunn.sh relay.
///
/// The relay authenticates callers by public key and ignores the username, but
/// every relay client (`tunn_dial_start`, `tunn_room_info`, `tunn_room_watch`,
/// `tunn_ping`, `tunn_relay_exec`) must pass the same username so they share
/// the embedded engine's pooled relay connection key.
const String defaultRelayUsername = 'tunn.sh';

/// Runs `tunn_relay_exec` and returns its raw JSON envelope
/// (`{"ok":true,"stdout":"..."}` / `{"ok":false,"error":"..."}`), or null when
/// the embedded engine is unavailable.
typedef RelayExecInvoker =
    Future<String?> Function({
      required String relay,
      required String user,
      required String keyPem,
      required String relayHostKey,
      required String cmd,
    });

/// Runs `tunn_relay_exec` on the shared FFI worker isolate pool, so blocking
/// SSH I/O stays off the UI thread.
Future<String?> isolateRelayExec({
  required String relay,
  required String user,
  required String keyPem,
  required String relayHostKey,
  required String cmd,
}) {
  return TunnFfiWorkerPool.instance.run((native) {
    final dial = native?.dial;
    if (dial == null) {
      return null;
    }
    return dial.relayExec(
      relay: relay,
      user: user,
      keyPem: keyPem,
      relayHostKey: relayHostKey,
      cmd: cmd,
    );
  });
}

/// Parses the JSON envelope `tunn_relay_exec` returns:
///
///   `{"ok":true,"stdout":"..."}` on success
///   `{"ok":false,"error":"..."}` on failure
String parseTunnRelayExec(String json) {
  final Object? decoded;
  try {
    decoded = jsonDecode(json);
  } on FormatException {
    throw const AppFailure('The tunn dial bridge returned an invalid reply.');
  }
  if (decoded is! Map) {
    throw const AppFailure('The tunn dial bridge returned an invalid reply.');
  }
  if (decoded['ok'] == true) {
    final stdout = decoded['stdout'];
    return stdout is String ? stdout : '';
  }
  final error = decoded['error'];
  if (error is String && error.isNotEmpty) {
    throw AppFailure('The relay command failed.', error);
  }
  throw const AppFailure('The relay command failed.');
}
