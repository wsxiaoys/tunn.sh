import 'dart:convert';
import 'dart:typed_data';

import 'package:dartssh2/dartssh2.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/features/room/domain/room_agents_decoder.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

export 'package:tunn_app/features/room/domain/room_agents_decoder.dart'
    show RoomAgentsDecoder, RoomInfoAgentsDecoding, parseEd25519HostKey;

TunnDialBackend? _cachedDefaultBackend;
bool _defaultBackendLoaded = false;

TunnDialBackend? _defaultDialBackend() {
  if (!_defaultBackendLoaded) {
    _defaultBackendLoaded = true;
    _cachedDefaultBackend = TunnDialLibrary.tryLoad();
  }
  return _cachedDefaultBackend;
}

/// Concrete [RoomAgentsDecoder] backed by `dartssh2` (seed extraction) and
/// `cmd/libtunn` (`tunn_open_room_agents_blob` -> `internal/proto.OpenAgentsBlob`).
class CryptoRoomAgentsDecoder implements RoomAgentsDecoder {
  const CryptoRoomAgentsDecoder({
    TunnDialBackend? backend,
    TunnDialBackend? Function()? backendProvider,
  }) : _backend = backend,
       _backendProvider = backendProvider;

  final TunnDialBackend? _backend;
  final TunnDialBackend? Function()? _backendProvider;

  TunnDialBackend? _resolveBackend() {
    if (_backend != null) return _backend;
    final provider = _backendProvider;
    if (provider != null) return provider();
    return _defaultDialBackend();
  }

  @override
  Uint8List? identitySeed32(RoomIdentity identity) =>
      _identitySeed32(identity);

  @override
  List<RoomAgent>? tryOpenRoomAgentsBlob({
    required RoomAgentsBlob blob,
    required String roomId,
    required String hostKey,
    required Uint8List recipientSeed,
  }) {
    if (roomId.isEmpty ||
        recipientSeed.length != 32 ||
        blob.ct.isEmpty ||
        blob.sig.isEmpty ||
        blob.keys.length != 1) {
      return null;
    }

    final backend = _resolveBackend();
    if (backend == null) {
      return null;
    }

    final blobJson = jsonEncode({
      'ct': blob.ct,
      'sig': blob.sig,
      'keys': blob.keys,
    });
    final String reply;
    try {
      reply = backend.openRoomAgentsBlob(
        blobJson: blobJson,
        roomId: roomId,
        hostKey: hostKey,
        recipientSeedB64: base64Encode(recipientSeed),
      );
    } catch (_) {
      return null;
    }

    return _decodeNativeReply(reply);
  }

  @override
  List<RoomAgent>? tryOpenRoomAgentsBlobWithHardwareKey({
    required RoomAgentsBlob blob,
    required String roomId,
    required String hostKey,
    required String hardwareKeySpec,
  }) {
    if (roomId.isEmpty ||
        hardwareKeySpec.trim().isEmpty ||
        blob.ct.isEmpty ||
        blob.sig.isEmpty ||
        blob.keys.length != 1) {
      return null;
    }

    final backend = _resolveBackend();
    if (backend == null) {
      return null;
    }

    final blobJson = jsonEncode({
      'ct': blob.ct,
      'sig': blob.sig,
      'keys': blob.keys,
    });
    final String reply;
    try {
      reply = backend.openRoomAgentsBlob(
        blobJson: blobJson,
        roomId: roomId,
        hostKey: hostKey,
        recipientSeedB64: hardwareKeySpec,
      );
    } catch (_) {
      return null;
    }

    return _decodeNativeReply(reply);
  }
}

/// Extracts the 32-byte Ed25519 seed from [identity]'s unencrypted OpenSSH
/// private key PEM, or null if the identity is hardware-backed or the PEM
/// cannot be parsed as an Ed25519 key.
Uint8List? identitySeed32(RoomIdentity identity) => _identitySeed32(identity);

Uint8List? _identitySeed32(RoomIdentity identity) {
  if (identity.isHardwareBacked || identity.privateKeyPem.trim().isEmpty) {
    return null;
  }
  try {
    final pairs = SSHKeyPair.fromPem(identity.privateKeyPem);
    if (pairs.isEmpty) return null;
    final first = pairs.first;
    if (first is! OpenSSHEd25519KeyPair) return null;
    final priv = first.privateKey;
    if (priv.length < 32) return null;
    return Uint8List.fromList(priv.sublist(0, 32));
  } catch (_) {
    return null;
  }
}

List<RoomAgent>? _decodeNativeReply(String reply) {
  final Object? decoded;
  try {
    decoded = jsonDecode(reply);
  } catch (_) {
    return null;
  }
  if (decoded is! Map) {
    return null;
  }
  if (decoded['ok'] != true) {
    return null;
  }
  final rawList = decoded['agents'];
  if (rawList is! List) {
    return null;
  }

  final agents = <RoomAgent>[];
  for (final item in rawList) {
    final agent = _decodeAgentEntry(item);
    if (agent != null) {
      agents.add(agent);
    }
  }
  return List<RoomAgent>.unmodifiable(agents);
}

RoomAgent? _decodeAgentEntry(Object? raw) {
  if (raw is! Map) return null;

  final tab = raw['tab'];
  if (tab is! String || tab.isEmpty) return null;

  final state = AgentState.fromWire(raw['state']);
  if (state == null) return null;

  final rawKind = raw['kind'];
  final AgentBlockedKind? kind;
  if (rawKind == null || rawKind == '') {
    kind = null;
  } else if (rawKind is String) {
    kind = AgentBlockedKind.fromWire(rawKind);
    if (kind == null) return null;
  } else {
    return null;
  }

  final rawProgress = raw['progress'];
  final int? progress;
  if (rawProgress == null) {
    progress = null;
  } else if (rawProgress is int && rawProgress >= 0 && rawProgress <= 100) {
    progress = rawProgress;
  } else {
    return null;
  }

  final title = raw['title'] is String ? raw['title']! as String : '';
  final app = raw['app'] is String ? raw['app']! as String : '';
  final workspace = raw['workspace'] is String
      ? raw['workspace']! as String
      : '';
  final workspaceLabel = raw['workspace_label'] is String
      ? raw['workspace_label']! as String
      : '';
  final cwd = raw['cwd'] is String ? raw['cwd']! as String : '';
  final cwdLabel = raw['cwd_label'] is String ? raw['cwd_label']! as String : '';
  final msg = raw['msg'] is String ? raw['msg']! as String : '';
  final prevMsg = msg.isNotEmpty && raw['prev_msg'] == true;
  final since = raw['since'] is String ? raw['since']! as String : '';
  final snippet =
      (state == AgentState.blocked || state == AgentState.error) &&
          raw['snippet'] is String
      ? _cleanAgentSnippet(raw['snippet']! as String)
      : '';

  return RoomAgent(
    tab: tab,
    status: AgentStatus(
      state: state,
      kind: kind,
      msg: msg,
      prevMsg: prevMsg,
      progress: progress,
      since: since,
    ),
    title: title,
    app: app,
    workspace: workspace,
    workspaceLabel: workspaceLabel,
    cwd: cwd,
    cwdLabel: cwdLabel,
    since: since,
    snippet: snippet,
  );
}

const int _maxAgentSnippetLines = 5;
const int _maxAgentSnippetBytes = 300;

/// Sanitizes a multi-line terminal tail snippet matching Go's
/// `proto.CleanAlertSnippet`: normalizes line endings, converts tabs to
/// spaces, strips C0/DEL/C1 control characters while preserving `\n`, trims
/// each line and drops blank lines, keeps at most the last 5 lines, and caps
/// the result to 300 UTF-8 bytes without splitting multi-byte sequences.
String _cleanAgentSnippet(String raw) {
  if (raw.isEmpty) return '';
  final normalized = raw.replaceAll('\r\n', '\n').replaceAll('\r', '\n');
  final lines = <String>[];
  for (final line in normalized.split('\n')) {
    final buf = StringBuffer();
    for (final rune in line.runes) {
      if (rune == 0x09) {
        buf.writeCharCode(0x20);
      } else if (rune < 0x20 || rune == 0x7f || (rune >= 0x80 && rune <= 0x9f)) {
        continue;
      } else {
        buf.writeCharCode(rune);
      }
    }
    final cleaned = buf.toString().trim();
    if (cleaned.isNotEmpty) {
      lines.add(cleaned);
    }
  }
  if (lines.isEmpty) return '';
  final tail = lines.length > _maxAgentSnippetLines
      ? lines.sublist(lines.length - _maxAgentSnippetLines)
      : lines;
  final joined = tail.join('\n');
  final bytes = utf8.encode(joined);
  if (bytes.length <= _maxAgentSnippetBytes) {
    return joined;
  }
  var end = _maxAgentSnippetBytes;
  while (end > 0 && (bytes[end] & 0xc0) == 0x80) {
    end -= 1;
  }
  return utf8.decode(bytes.sublist(0, end)).replaceFirst(RegExp(r'[ \t\n]+$'), '');
}
