import 'dart:convert';
import 'dart:typed_data';

import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/ssh/ssh_error_formatter.dart';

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
/// `sftp`) using the relay endpoint and pinned host key carried directly on
/// [host].
TunnSshConnectRequest buildSshConnectRequest(
  RoomTarget host, {
  required String mode,
  int cols = 80,
  int rows = 24,
  String? initialTabId,
  bool keepSize = false,
}) {
  final relay = formatRelayAddress(host.relayHost, host.relayPort);
  final relayHostKey = host.relayHostKey.trim();
  final hostKey = host.hostKey.trim();
  final room = host.roomId.trim();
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

/// Request payload serialized to JSON for `tunn_ssh_unix_http`.
class TunnSshUnixHttpRequest {
  const TunnSshUnixHttpRequest({
    this.socket = 'daemon.sock',
    required this.method,
    required this.path,
    this.bodyB64,
    this.contentType,
    this.timeoutMs,
    this.maxResponseBytes,
  });

  final String socket;
  final String method;
  final String path;
  final String? bodyB64;
  final String? contentType;
  final int? timeoutMs;
  final int? maxResponseBytes;

  Map<String, Object?> toJson() => <String, Object?>{
    if (socket.isNotEmpty) 'socket': socket,
    'method': method,
    'path': path,
    if (bodyB64 != null && bodyB64!.isNotEmpty) 'body_b64': bodyB64,
    if (contentType != null && contentType!.isNotEmpty)
      'content_type': contentType,
    if (timeoutMs != null && timeoutMs! > 0) 'timeout_ms': timeoutMs,
    if (maxResponseBytes != null && maxResponseBytes! > 0)
      'max_response_bytes': maxResponseBytes,
  };

  String toJsonString() => jsonEncode(toJson());
}

/// Decoded HTTP response posted by `tunn_ssh_unix_http`.
class TunnSshUnixHttpResponse {
  const TunnSshUnixHttpResponse({
    required this.status,
    required this.body,
    this.contentType = '',
  });

  final int status;
  final Uint8List body;
  final String contentType;

  String get bodyText => utf8.decode(body, allowMalformed: true);
}

/// Parses `tunn_ssh_unix_http`'s synchronous launch reply (`{"ok":true}` or
/// `{"error":...,"code":...}`).
void parseTunnSshUnixHttpStart(String json) {
  final decoded = _decodeSshEnvelope(
    json,
    invalidMessage:
        'The tunn ssh engine returned an invalid unix http launch reply.',
  );
  if (decoded['ok'] != true) {
    throw const AppFailure(
      'The tunn ssh engine returned a malformed unix http launch reply.',
    );
  }
}

/// Parses `tunn_ssh_unix_http`'s async completion envelope
/// (`{"status":200,"body_b64":"...","content_type":"..."}` or error envelope).
TunnSshUnixHttpResponse parseTunnSshUnixHttpReply(String json) {
  final decoded = _decodeSshEnvelope(
    json,
    invalidMessage: 'The tunn ssh engine returned an invalid unix http reply.',
  );
  final status = decoded['status'];
  final bodyB64 = decoded['body_b64'];
  final contentType = decoded['content_type'];
  if (status is! int || bodyB64 is! String) {
    throw const AppFailure(
      'The tunn ssh engine returned a malformed unix http reply.',
    );
  }
  final Uint8List bytes;
  try {
    bytes = bodyB64.isEmpty ? Uint8List(0) : base64Decode(bodyB64);
  } on FormatException {
    throw const AppFailure(
      'The tunn ssh engine returned malformed base64 in unix http reply.',
    );
  }
  return TunnSshUnixHttpResponse(
    status: status,
    body: bytes,
    contentType: contentType is String ? contentType : '',
  );
}

/// Encodes one RFC 4251 SSH wire string (`uint32be length || UTF-8 bytes`) as
/// base64 for `select@tunn.sh` payloads.
String encodeSshStringPayloadB64(String value) {
  final utf8Bytes = utf8.encode(value);
  final out = Uint8List(4 + utf8Bytes.length);
  final bd = ByteData.sublistView(out);
  bd.setUint32(0, utf8Bytes.length, Endian.big);
  out.setRange(4, out.length, utf8Bytes);
  return base64Encode(out);
}

/// Request payload serialized to JSON for `tunn_ssh_pty_request`.
class TunnSshPtyRequest {
  const TunnSshPtyRequest({
    required this.name,
    this.payloadB64,
    this.wantReply = false,
    this.timeoutMs,
  });

  factory TunnSshPtyRequest.select(String unit, {int? timeoutMs}) =>
      TunnSshPtyRequest(
        name: 'select@tunn.sh',
        payloadB64: encodeSshStringPayloadB64(unit),
        wantReply: true,
        timeoutMs: timeoutMs,
      );

  const factory TunnSshPtyRequest.focus() = _TunnSshFocusPtyRequest;
  const factory TunnSshPtyRequest.blur() = _TunnSshBlurPtyRequest;
  const factory TunnSshPtyRequest.releaseSize() = _TunnSshReleaseSizePtyRequest;

  final String name;
  final String? payloadB64;
  final bool wantReply;
  final int? timeoutMs;

  Map<String, Object?> toJson() => <String, Object?>{
    'name': name,
    if (payloadB64 != null && payloadB64!.isNotEmpty) 'payload_b64': payloadB64,
    'want_reply': wantReply,
    if (timeoutMs != null && timeoutMs! > 0) 'timeout_ms': timeoutMs,
  };

  String toJsonString() => jsonEncode(toJson());
}

final class _TunnSshFocusPtyRequest extends TunnSshPtyRequest {
  const _TunnSshFocusPtyRequest() : super(name: 'focus@tunn.sh');
}

final class _TunnSshBlurPtyRequest extends TunnSshPtyRequest {
  const _TunnSshBlurPtyRequest() : super(name: 'blur@tunn.sh');
}

final class _TunnSshReleaseSizePtyRequest extends TunnSshPtyRequest {
  const _TunnSshReleaseSizePtyRequest() : super(name: 'release-size@tunn.sh');
}

/// Parses `tunn_ssh_pty_request`'s synchronous launch reply (`{"ok":true}` or
/// `{"error":...,"code":...}`).
void parseTunnSshPtyRequestStart(String json) {
  final decoded = _decodeSshEnvelope(
    json,
    invalidMessage:
        'The tunn ssh engine returned an invalid pty request launch reply.',
  );
  if (decoded['ok'] != true) {
    throw const AppFailure(
      'The tunn ssh engine returned a malformed pty request launch reply.',
    );
  }
}

/// Parses `tunn_ssh_pty_request`'s async completion envelope
/// (`{"ok":true,"accepted":true|false}`, `{"ok":true}`, or error envelope).
({bool ok, bool? accepted}) parseTunnSshPtyRequestReply(String json) {
  final decoded = _decodeSshEnvelope(
    json,
    invalidMessage:
        'The tunn ssh engine returned an invalid pty request reply.',
  );
  final ok = decoded['ok'];
  if (ok != true) {
    throw const AppFailure(
      'The tunn ssh engine returned a malformed pty request reply.',
    );
  }
  final accepted = decoded['accepted'];
  if (accepted != null && accepted is! bool) {
    throw const AppFailure(
      'The tunn ssh engine returned a malformed pty request accepted flag.',
    );
  }
  return (ok: true, accepted: accepted as bool?);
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

/// Request payload serialized to JSON for `tunn_ssh_sftp_op`.
sealed class TunnSshSftpOpRequest {
  const TunnSshSftpOpRequest();

  const factory TunnSshSftpOpRequest.list(String path) = TunnSshSftpListRequest;

  const factory TunnSshSftpOpRequest.stat(String path) = TunnSshSftpStatRequest;

  const factory TunnSshSftpOpRequest.resolve(String path) =
      TunnSshSftpResolveRequest;

  const factory TunnSshSftpOpRequest.read(String path, {int? maxBytes}) =
      TunnSshSftpReadRequest;

  const factory TunnSshSftpOpRequest.mkdir(String path) =
      TunnSshSftpMkdirRequest;

  const factory TunnSshSftpOpRequest.rename({
    required String from,
    required String to,
  }) = TunnSshSftpRenameRequest;

  const factory TunnSshSftpOpRequest.delete(
    String path, {
    required bool isDir,
  }) = TunnSshSftpDeleteRequest;

  Map<String, Object?> toJson();

  String toJsonString() => jsonEncode(toJson());
}

final class TunnSshSftpListRequest extends TunnSshSftpOpRequest {
  const TunnSshSftpListRequest(this.path);

  final String path;

  @override
  Map<String, Object?> toJson() => <String, Object?>{
    'op': 'list',
    'path': path,
  };
}

final class TunnSshSftpStatRequest extends TunnSshSftpOpRequest {
  const TunnSshSftpStatRequest(this.path);

  final String path;

  @override
  Map<String, Object?> toJson() => <String, Object?>{
    'op': 'stat',
    'path': path,
  };
}

final class TunnSshSftpResolveRequest extends TunnSshSftpOpRequest {
  const TunnSshSftpResolveRequest(this.path);

  final String path;

  @override
  Map<String, Object?> toJson() => <String, Object?>{
    'op': 'resolve',
    'path': path,
  };
}

final class TunnSshSftpReadRequest extends TunnSshSftpOpRequest {
  const TunnSshSftpReadRequest(this.path, {this.maxBytes});

  final String path;
  final int? maxBytes;

  @override
  Map<String, Object?> toJson() => <String, Object?>{
    'op': 'read',
    'path': path,
    'max_bytes': ?maxBytes,
  };
}

final class TunnSshSftpMkdirRequest extends TunnSshSftpOpRequest {
  const TunnSshSftpMkdirRequest(this.path);

  final String path;

  @override
  Map<String, Object?> toJson() => <String, Object?>{
    'op': 'mkdir',
    'path': path,
  };
}

final class TunnSshSftpRenameRequest extends TunnSshSftpOpRequest {
  const TunnSshSftpRenameRequest({required this.from, required this.to});

  final String from;
  final String to;

  @override
  Map<String, Object?> toJson() => <String, Object?>{
    'op': 'rename',
    'from': from,
    'to': to,
  };
}

final class TunnSshSftpDeleteRequest extends TunnSshSftpOpRequest {
  const TunnSshSftpDeleteRequest(this.path, {required this.isDir});

  final String path;
  final bool isDir;

  @override
  Map<String, Object?> toJson() => <String, Object?>{
    'op': 'delete',
    'path': path,
    'is_dir': isDir,
  };
}

/// Request payload serialized to JSON for `tunn_ssh_sftp_transfer`.
sealed class TunnSshSftpTransferRequest {
  const TunnSshSftpTransferRequest({
    required this.remotePath,
    required this.localPath,
  });

  const factory TunnSshSftpTransferRequest.downloadToFile({
    required String remotePath,
    required String localPath,
    int? maxBytes,
  }) = TunnSshSftpDownloadRequest;

  const factory TunnSshSftpTransferRequest.uploadFromFile({
    required String remotePath,
    required String localPath,
  }) = TunnSshSftpUploadRequest;

  final String remotePath;
  final String localPath;

  Map<String, Object?> toJson();

  String toJsonString() => jsonEncode(toJson());
}

final class TunnSshSftpDownloadRequest extends TunnSshSftpTransferRequest {
  const TunnSshSftpDownloadRequest({
    required super.remotePath,
    required super.localPath,
    this.maxBytes,
  });

  final int? maxBytes;

  @override
  Map<String, Object?> toJson() => <String, Object?>{
    'op': 'download_to_file',
    'remote_path': remotePath,
    'local_path': localPath,
    'max_bytes': ?maxBytes,
  };
}

final class TunnSshSftpUploadRequest extends TunnSshSftpTransferRequest {
  const TunnSshSftpUploadRequest({
    required super.remotePath,
    required super.localPath,
  });

  @override
  Map<String, Object?> toJson() => <String, Object?>{
    'op': 'upload_from_file',
    'remote_path': remotePath,
    'local_path': localPath,
  };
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
