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
  String toString() => message.isNotEmpty ? message : 'TunnSshException($code)';
}
