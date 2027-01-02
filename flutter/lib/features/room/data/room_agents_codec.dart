import 'dart:convert';
import 'dart:typed_data';

import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/features/room/domain/room_agents_decoder.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

export 'package:tunn_app/features/room/domain/room_agents_decoder.dart'
    show RoomAgentsDecoder, RoomInfoAgentsDecoding, parseEd25519HostKey;

/// Concrete [RoomAgentsDecoder] backed by pure-Dart OpenSSH Ed25519 seed
/// extraction and
/// `cmd/libtunn` (`tunn_open_room_agents_blob` -> `internal/proto.OpenPresenceBlob`).
class CryptoRoomAgentsDecoder implements RoomAgentsDecoder {
  const CryptoRoomAgentsDecoder({
    TunnDialBackend? backend,
    TunnDialBackend? Function()? backendProvider,
  }) : _backend = backend,
       _backendProvider = backendProvider;

  final TunnDialBackend? _backend;
  final TunnDialBackend? Function()? _backendProvider;

  TunnDialBackend? _resolveBackend() => _backend ?? _backendProvider?.call();

  @override
  Uint8List? identitySeed32(RoomIdentity identity) => _identitySeed32(identity);

  @override
  List<RoomAgent>? tryOpenPresenceBlob({
    required PresenceBlob blob,
    required String roomId,
    required String hostKey,
    required Uint8List recipientSeed,
  }) {
    if (recipientSeed.length != 32) {
      return null;
    }
    return _openBlob(
      blob: blob,
      roomId: roomId,
      hostKey: hostKey,
      recipientKeySpec: base64Encode(recipientSeed),
    );
  }

  @override
  List<RoomAgent>? tryOpenPresenceBlobWithHardwareKey({
    required PresenceBlob blob,
    required String roomId,
    required String hostKey,
    required String hardwareKeySpec,
  }) {
    if (hardwareKeySpec.trim().isEmpty) {
      return null;
    }
    return _openBlob(
      blob: blob,
      roomId: roomId,
      hostKey: hostKey,
      recipientKeySpec: hardwareKeySpec,
    );
  }

  List<RoomAgent>? _openBlob({
    required PresenceBlob blob,
    required String roomId,
    required String hostKey,
    required String recipientKeySpec,
  }) {
    if (roomId.isEmpty ||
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
        recipientSeedB64: recipientKeySpec,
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

const String _openSshBeginMarker = '-----BEGIN OPENSSH PRIVATE KEY-----';
const String _openSshEndMarker = '-----END OPENSSH PRIVATE KEY-----';
const List<int> _openSshAuthMagic = <int>[
  0x6f, 0x70, 0x65, 0x6e, 0x73, 0x73, 0x68, 0x2d,
  0x6b, 0x65, 0x79, 0x2d, 0x76, 0x31, 0x00, // "openssh-key-v1\0"
];

Uint8List? _identitySeed32(RoomIdentity identity) {
  if (identity.isHardwareBacked || identity.privateKeyPem.trim().isEmpty) {
    return null;
  }
  return parseOpenSshEd25519Seed32(identity.privateKeyPem);
}

/// Parses an unencrypted OpenSSH Ed25519 private key PEM
/// (`-----BEGIN OPENSSH PRIVATE KEY-----`, `openssh-key-v1\0`, cipher `none`,
/// kdf `none`) and returns its 32-byte Ed25519 seed, or null on any format,
/// encryption, padding, or key-type mismatch.
Uint8List? parseOpenSshEd25519Seed32(String pem) {
  final beginIdx = pem.indexOf(_openSshBeginMarker);
  if (beginIdx < 0) return null;
  final bodyStart = beginIdx + _openSshBeginMarker.length;
  final endIdx = pem.indexOf(_openSshEndMarker, bodyStart);
  if (endIdx < 0) return null;
  final b64 = pem.substring(bodyStart, endIdx).replaceAll(RegExp(r'\s+'), '');
  if (b64.isEmpty) return null;

  final Uint8List raw;
  try {
    raw = base64Decode(b64);
  } on FormatException {
    return null;
  }
  if (raw.length < _openSshAuthMagic.length) return null;
  for (var i = 0; i < _openSshAuthMagic.length; i++) {
    if (raw[i] != _openSshAuthMagic[i]) return null;
  }

  final r = _SshWireReader(raw, _openSshAuthMagic.length);
  final cipher = r.readAsciiString();
  final kdf = r.readAsciiString();
  final kdfOpts = r.readBytes();
  final numKeys = r.readUint32();
  if (cipher != 'none' ||
      kdf != 'none' ||
      kdfOpts == null ||
      kdfOpts.isNotEmpty) {
    return null;
  }
  if (numKeys != 1) return null;
  final pubBlob = r.readBytes();
  final privSection = r.readBytes();
  if (pubBlob == null || privSection == null) return null;

  final pr = _SshWireReader(privSection, 0);
  final check1 = pr.readUint32();
  final check2 = pr.readUint32();
  if (check1 == null || check2 == null || check1 != check2) return null;
  final keyType = pr.readAsciiString();
  final pubKey = pr.readBytes();
  final privKey = pr.readBytes();
  final comment = pr.readBytes();
  if (keyType != 'ssh-ed25519' ||
      pubKey == null ||
      pubKey.length != 32 ||
      privKey == null ||
      privKey.length != 64 ||
      comment == null) {
    return null;
  }
  for (var i = 0; i < 32; i++) {
    if (privKey[32 + i] != pubKey[i]) return null;
  }
  // Verify standard deterministic OpenSSH padding bytes (1, 2, 3, ...).
  var expectedPad = 1;
  while (pr.remaining > 0) {
    final b = pr.readByte();
    if (b != expectedPad) return null;
    expectedPad++;
  }
  return Uint8List.fromList(privKey.sublist(0, 32));
}

class _SshWireReader {
  _SshWireReader(this._data, this._offset)
    : _view = ByteData.sublistView(_data);

  final Uint8List _data;
  final ByteData _view;
  int _offset;

  int get remaining => _data.length - _offset;

  int? readByte() {
    if (_offset >= _data.length) return null;
    return _data[_offset++];
  }

  int? readUint32() {
    if (_offset + 4 > _data.length) return null;
    final v = _view.getUint32(_offset);
    _offset += 4;
    return v;
  }

  Uint8List? readBytes() {
    final len = readUint32();
    if (len == null || len > remaining) return null;
    final slice = Uint8List.sublistView(_data, _offset, _offset + len);
    _offset += len;
    return slice;
  }

  String? readAsciiString() {
    final bytes = readBytes();
    if (bytes == null) return null;
    try {
      return ascii.decode(bytes);
    } on FormatException {
      return null;
    }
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
  final cwdLabel = raw['cwd_label'] is String
      ? raw['cwd_label']! as String
      : '';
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
      } else if (rune < 0x20 ||
          rune == 0x7f ||
          (rune >= 0x80 && rune <= 0x9f)) {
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
  return utf8
      .decode(bytes.sublist(0, end))
      .replaceFirst(RegExp(r'[ \t\n]+$'), '');
}
