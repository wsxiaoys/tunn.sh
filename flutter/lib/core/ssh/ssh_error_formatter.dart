import 'package:dartssh2/dartssh2.dart';
import 'package:tunn_app/core/app_failure.dart';

String describeSshConnectionError(Object error) {
  final unwrapped = _unwrapSshError(error);

  if (unwrapped is SSHAuthFailError) {
    return 'SSH server rejected the configured credentials.';
  }
  if (unwrapped is SSHAuthAbortError) {
    return 'SSH authentication stopped before it completed.';
  }
  if (unwrapped is SSHHandshakeError) {
    return 'SSH handshake failed: ${unwrapped.message}';
  }
  if (unwrapped is StateError) {
    return unwrapped.message;
  }
  if (unwrapped is Exception || unwrapped is Error) {
    return '$unwrapped';
  }

  return unwrapped.toString();
}

Object _unwrapSshError(Object error) {
  var current = error;
  while (true) {
    if (current is AppFailure && current.cause != null) {
      current = current.cause!;
      continue;
    }
    if (current is SSHAuthAbortError && current.reason != null) {
      current = current.reason!;
      continue;
    }
    if (current is SSHInternalError) {
      current = current.error;
      continue;
    }
    return current;
  }
}
