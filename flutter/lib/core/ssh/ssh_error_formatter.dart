import 'dart:async';

import 'package:tunn_app/core/app_failure.dart';

/// Structured error returned by `cmd/libtunn`'s `tunn_ssh_*` engine carrying a
/// machine-readable [code] (`host_key_mismatch`, `auth_failed`, `timeout`,
/// `cancelled`, `invalid_request`, `session_closed`, `transport_closed`,
/// `channel_rejected`, `no_such_file`, `permission_denied`, `sftp_failure`,
/// `too_large`, `io_error`, `internal_error`).
class TunnSshException implements Exception {
  const TunnSshException({
    required this.code,
    required this.message,
    this.bytesRead,
    this.maxBytes,
  });

  final String code;
  final String message;
  final int? bytesRead;
  final int? maxBytes;

  @override
  String toString() =>
      message.isNotEmpty ? message : 'TunnSshException($code)';
}

String describeSshConnectionError(Object error) {
  final unwrapped = _unwrapSshError(error);

  if (unwrapped is TunnSshException) {
    final detail = unwrapped.message.trim();
    switch (unwrapped.code) {
      case 'host_key_mismatch':
        return detail.isNotEmpty &&
                detail.toLowerCase().contains('host key mismatch')
            ? detail
            : detail.isNotEmpty
            ? 'SSH host key mismatch: $detail'
            : 'SSH host key mismatch.';
      case 'auth_failed':
        return 'SSH server rejected the configured credentials.';
      case 'timeout':
        return detail.isNotEmpty
            ? 'SSH connection timed out: $detail'
            : 'SSH connection timed out.';
      case 'cancelled':
        return 'SSH connection was cancelled.';
      case 'session_closed':
        return 'The SSH session is closed.';
      case 'channel_rejected':
        return detail.isNotEmpty
            ? 'SSH channel was rejected: $detail'
            : 'SSH channel was rejected.';
      case 'transport_closed':
        return detail.isNotEmpty
            ? detail
            : 'SSH transport closed unexpectedly.';
      case 'invalid_request':
        return detail.isNotEmpty ? detail : 'Invalid SSH connection request.';
      case 'no_such_file':
        return detail.isNotEmpty ? detail : 'Remote path does not exist.';
      case 'permission_denied':
        return detail.isNotEmpty ? detail : 'Permission denied on remote host.';
      case 'too_large':
        return detail.isNotEmpty ? detail : 'Remote file exceeds size limit.';
      default:
        return detail.isNotEmpty
            ? detail
            : 'SSH connection failed (${unwrapped.code}).';
    }
  }
  if (unwrapped is TimeoutException) {
    final detail = unwrapped.message?.trim() ?? '';
    return detail.isNotEmpty
        ? 'SSH connection timed out: $detail'
        : 'SSH connection timed out.';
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
    return current;
  }
}
