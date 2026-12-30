import 'dart:convert';
import 'dart:typed_data';

import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/ssh/ssh_error_formatter.dart';

/// Resolves the relay [RoomTarget] for a node's `bastionHostId`.
typedef RelayHostResolver = RoomTarget? Function(String id);

/// Request payload serialized to JSON for `tunn_ssh_connect`.
class TunnSshConnectRequest {
  const TunnSshConnectRequest({
    required this.mode,
    required this.relay,
    required this.target,
    this.port = '22',
    required this.keySpec,
    this.relayHostKey = '',
    this.hostKeys = const <String>[],
    this.room = '',
    this.timeoutMs = 25000,
    this.cols = 80,
    this.rows = 24,
    this.initialTab = '',
    this.keepSize = false,
  });

  final String mode;
  final String relay;
  final String target;
  final String port;
  final String keySpec;
  final String relayHostKey;
  final List<String> hostKeys;
  final String room;
  final int timeoutMs;
  final int cols;
  final int rows;
  final String initialTab;
  final bool keepSize;

  Map<String, Object?> toJson() => <String, Object?>{
    'mode': mode,
    'relay': relay,
    'target': target,
    'port': port,
    'key_spec': keySpec,
    'relay_host_key': relayHostKey,
    'host_keys': hostKeys,
    'room': room,
    'timeout_ms': timeoutMs,
    'cols': cols,
    'rows': rows,
    'initial_tab': initialTab,
    'keep_size': keepSize,
  };

  String toJsonString() => jsonEncode(toJson());
}

/// Formats `host:port` for `cmd/libtunn`'s relay address field, omitting `:22`.
String formatRelayAddress(String host, int port) {
  final trimmed = host.trim();
  if (trimmed.isEmpty) return 'tunn.sh';
  return port == 22 || port <= 0 ? trimmed : '$trimmed:$port';
}

/// Builds a [TunnSshConnectRequest] for [host] in [mode] (`terminal` or
/// `sftp`), resolving relay endpoint and pinned relay host key via
/// [resolveRelayHost] when [host.hasBastion] is true.
TunnSshConnectRequest buildSshConnectRequest(
  RoomTarget host, {
  required String mode,
  RelayHostResolver? resolveRelayHost,
  int cols = 80,
  int rows = 24,
  String? initialTabId,
  bool keepSize = false,
}) {
  final relayTarget =
      host.hasBastion ? resolveRelayHost?.call(host.bastionHostId) : null;
  final relay = relayTarget != null
      ? formatRelayAddress(relayTarget.host, relayTarget.port)
      : 'tunn.sh';
  final relayHostKey = relayTarget?.hostKey.trim() ?? '';
  final hostKey = host.hostKey.trim();
  final hostRoom = host.roomId.trim();
  final room = hostRoom.isNotEmpty
      ? hostRoom
      : (relayTarget?.roomId.trim() ?? '');
  final trimmedTab = initialTabId?.trim() ?? '';
  return TunnSshConnectRequest(
    mode: mode,
    relay: relay,
    target: host.host.trim(),
    port: '${host.port}',
    keySpec: host.libtunnKeySpec,
    relayHostKey: relayHostKey,
    hostKeys: hostKey.isEmpty ? const <String>[] : <String>[hostKey],
    room: room,
    timeoutMs: host.connectionTimeoutSeconds * 1000,
    cols: cols,
    rows: rows,
    initialTab: trimmedTab,
    keepSize: keepSize,
  );
}

/// A JSON control event pushed by `cmd/libtunn`'s `tunn_ssh_connect` session
/// over its `Dart_Port` alongside raw `Uint8List` PTY stdout chunks.
sealed class TunnSshEvent {
  const TunnSshEvent();
}

/// Transport route / resume-link update (`{"event":"status",...}`).
final class TunnSshStatusEvent extends TunnSshEvent {
  const TunnSshStatusEvent(this.route);

  /// Non-null when `state == 'ready'` and `route` is non-empty; null while
  /// `state == 'pending'` (the caller keeps any last-published route).
  final TunnelRoute? route;
}

/// Session setup completed (`{"event":"ready",...}`).
final class TunnSshReadyEvent extends TunnSshEvent {
  const TunnSshReadyEvent({this.initialTabAccepted = false, this.sftpId});

  final bool initialTabAccepted;
  final int? sftpId;
}

/// Base64-encoded PTY stderr chunk (`{"event":"stderr","data_b64":"..."}`).
final class TunnSshStderrEvent extends TunnSshEvent {
  const TunnSshStderrEvent(this.bytes);

  final Uint8List bytes;
}

/// Terminal lifecycle event (`{"event":"closed",...}`).
final class TunnSshClosedEvent extends TunnSshEvent {
  const TunnSshClosedEvent({this.error, this.code});

  final String? error;
  final String? code;
}

TunnelRoute? _parseTunnelRouteMap(Map<Object?, Object?> decoded) {
  if (decoded['state'] != 'ready') {
    return null;
  }
  final kind = decoded['route'];
  if (kind is! String || kind.isEmpty) {
    return null;
  }
  final ms = decoded['rtt_ms'];
  final link = switch (decoded['link']) {
    'up' => TunnelLink.up,
    'down' => TunnelLink.down,
    _ => TunnelLink.unknown,
  };
  TunnelReconnectInfo? reconnect;
  if (link == TunnelLink.down) {
    final phase = decoded['reconnect_phase'];
    if (phase is String && phase.isNotEmpty) {
      final rawAttempt = decoded['reconnect_attempt'];
      final rawErr = decoded['reconnect_error'];
      reconnect = TunnelReconnectInfo(
        phase: phase,
        attempt: rawAttempt is num ? rawAttempt.round() : 0,
        lastError: rawErr is String && rawErr.isNotEmpty ? rawErr : null,
      );
    }
  }
  return TunnelRoute(
    kind: kind,
    rtt: Duration(milliseconds: ms is num ? ms.round() : 0),
    amp: decoded['amp'] == true,
    link: link,
    reconnect: reconnect,
  );
}

/// Parses one JSON control message pushed by `tunn_ssh_connect` over its
/// `Dart_Port`. Returns null on malformed or unrecognized payloads without
/// throwing.
TunnSshEvent? parseTunnSshEvent(String json) {
  final Object? decoded;
  try {
    decoded = jsonDecode(json);
  } on FormatException {
    return null;
  }
  if (decoded is! Map) {
    return null;
  }
  switch (decoded['event']) {
    case 'status':
      return TunnSshStatusEvent(_parseTunnelRouteMap(decoded));
    case 'ready':
      final rawSftpId = decoded['sftp_id'];
      return TunnSshReadyEvent(
        initialTabAccepted: decoded['initial_tab_accepted'] == true,
        sftpId: rawSftpId is int && rawSftpId > 0 ? rawSftpId : null,
      );
    case 'stderr':
      final b64 = decoded['data_b64'];
      if (b64 is! String || b64.isEmpty) {
        return TunnSshStderrEvent(Uint8List(0));
      }
      try {
        return TunnSshStderrEvent(base64Decode(b64));
      } on FormatException {
        return null;
      }
    case 'closed':
      return TunnSshClosedEvent(
        error: switch (decoded['error']) {
          final String msg when msg.isNotEmpty => msg,
          _ => null,
        },
        code: switch (decoded['code']) {
          final String c when c.isNotEmpty => c,
          _ => null,
        },
      );
    default:
      return null;
  }
}

Map<String, Object?> _decodeSshEnvelope(
  String rawJson, {
  required String invalidMessage,
}) {
  final Object? decoded;
  try {
    decoded = jsonDecode(rawJson);
  } on FormatException {
    throw AppFailure(invalidMessage);
  }
  if (decoded is! Map<String, Object?>) {
    throw AppFailure(invalidMessage);
  }
  final error = decoded['error'];
  if (error is String && error.isNotEmpty) {
    final rawCode = decoded['code'];
    final code = rawCode is String && rawCode.isNotEmpty
        ? rawCode
        : 'internal_error';
    final bytesRead = decoded['bytes_read'];
    final maxBytes = decoded['max_bytes'];
    throw TunnSshException(
      code: code,
      message: error,
      bytesRead: bytesRead is int ? bytesRead : null,
      maxBytes: maxBytes is int ? maxBytes : null,
    );
  }
  return decoded;
}

/// Parses `tunn_ssh_connect`'s JSON reply (`{"id":N}` or `{"error":...,"code":...}`).
int parseTunnSshConnect(String json) {
  final decoded = _decodeSshEnvelope(
    json,
    invalidMessage: 'The tunn ssh engine returned an invalid connect reply.',
  );
  final id = decoded['id'];
  if (id is! int || id <= 0) {
    throw const AppFailure('The tunn ssh engine returned no session id.');
  }
  return id;
}

/// Parses `tunn_ssh_exec`'s JSON reply (`{"stdout":...,"stderr":...,"exit_code":N}`).
({String stdout, String stderr, int exitCode}) parseTunnSshExec(String json) {
  final decoded = _decodeSshEnvelope(
    json,
    invalidMessage: 'The tunn ssh engine returned an invalid exec reply.',
  );
  final stdout = decoded['stdout'];
  final stderr = decoded['stderr'];
  final exitCode = decoded['exit_code'];
  if (stdout is! String || stderr is! String || exitCode is! int) {
    throw const AppFailure('The tunn ssh engine returned a malformed exec reply.');
  }
  return (stdout: stdout, stderr: stderr, exitCode: exitCode);
}

/// Parses `tunn_ssh_ctrl_open`'s JSON reply (`{"ctrl_id":C}`).
int parseTunnSshCtrlOpen(String json) {
  final decoded = _decodeSshEnvelope(
    json,
    invalidMessage: 'The tunn ssh engine returned an invalid ctrl open reply.',
  );
  final ctrlId = decoded['ctrl_id'];
  if (ctrlId is! int || ctrlId <= 0) {
    throw const AppFailure('The tunn ssh engine returned no ctrl id.');
  }
  return ctrlId;
}

/// Parses `tunn_ssh_sftp_open`'s JSON reply (`{"sftp_id":K}`).
int parseTunnSshSftpOpen(String json) {
  final decoded = _decodeSshEnvelope(
    json,
    invalidMessage: 'The tunn ssh engine returned an invalid SFTP open reply.',
  );
  final sftpId = decoded['sftp_id'];
  if (sftpId is! int || sftpId <= 0) {
    throw const AppFailure('The tunn ssh engine returned no SFTP handle id.');
  }
  return sftpId;
}

/// Parses `tunn_ssh_sftp_op`'s JSON reply, throwing [TunnSshException] on error
/// envelopes (preserving `code`, `bytes_read`, and `max_bytes`).
Map<String, Object?> parseTunnSshSftpOp(String json) {
  return _decodeSshEnvelope(
    json,
    invalidMessage: 'The tunn ssh engine returned an invalid SFTP op reply.',
  );
}

/// Parses `tunn_ssh_sftp_transfer`'s JSON start reply (`{"transfer_id":M}`).
int parseTunnSshSftpTransferStart(String json) {
  final decoded = _decodeSshEnvelope(
    json,
    invalidMessage:
        'The tunn ssh engine returned an invalid SFTP transfer reply.',
  );
  final transferId = decoded['transfer_id'];
  if (transferId is! int || transferId <= 0) {
    throw const AppFailure('The tunn ssh engine returned no transfer id.');
  }
  return transferId;
}

/// An event pushed by `tunn_ssh_sftp_transfer` on its progress `Dart_Port`.
sealed class TunnSshSftpTransferEvent {
  const TunnSshSftpTransferEvent();
}

final class TunnSshSftpTransferProgressEvent extends TunnSshSftpTransferEvent {
  const TunnSshSftpTransferProgressEvent({required this.bytes, this.total});

  final int bytes;
  final int? total;
}

final class TunnSshSftpTransferDoneEvent extends TunnSshSftpTransferEvent {
  const TunnSshSftpTransferDoneEvent({required this.bytes});

  final int bytes;
}

final class TunnSshSftpTransferErrorEvent extends TunnSshSftpTransferEvent {
  const TunnSshSftpTransferErrorEvent({
    required this.code,
    required this.error,
    this.bytesRead,
    this.maxBytes,
  });

  final String code;
  final String error;
  final int? bytesRead;
  final int? maxBytes;
}

/// Parses one JSON message pushed by `tunn_ssh_sftp_transfer` over its
/// progress `Dart_Port`. Returns null on malformed or unrecognized messages.
TunnSshSftpTransferEvent? parseTunnSshSftpTransferEvent(String json) {
  final Object? decoded;
  try {
    decoded = jsonDecode(json);
  } on FormatException {
    return null;
  }
  if (decoded is! Map) {
    return null;
  }
  switch (decoded['event']) {
    case 'progress':
      final bytes = decoded['bytes'];
      if (bytes is! int) return null;
      final total = decoded['total'];
      return TunnSshSftpTransferProgressEvent(
        bytes: bytes,
        total: total is int ? total : null,
      );
    case 'done':
      final bytes = decoded['bytes'];
      if (bytes is! int) return null;
      return TunnSshSftpTransferDoneEvent(bytes: bytes);
    case 'error':
      final rawCode = decoded['code'];
      final rawErr = decoded['error'];
      final bytesRead = decoded['bytes_read'];
      final maxBytes = decoded['max_bytes'];
      return TunnSshSftpTransferErrorEvent(
        code: rawCode is String && rawCode.isNotEmpty ? rawCode : 'io_error',
        error: rawErr is String ? rawErr : '',
        bytesRead: bytesRead is int ? bytesRead : null,
        maxBytes: maxBytes is int ? maxBytes : null,
      );
    default:
      return null;
  }
}
