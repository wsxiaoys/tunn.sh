import 'dart:convert';

import 'package:dartssh2/dartssh2.dart';
import 'package:pinenacl/ed25519.dart' as ed;
import 'package:pinenacl/x25519.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/room/domain/room_agents_decoder.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

export 'package:tunn_app/features/room/domain/room_agents_decoder.dart'
    show RoomAgentsDecoder, parseEd25519HostKey;

const int _maxAgents = 32;
const int _maxFieldBytes = 120;
const int _maxSinceBytes = 64;
const String _payloadAgentsKey = 'agents';

/// RFC3339 shape matching Go's `time.RFC3339` layout: uppercase `T`, a
/// mandatory timezone (`Z` or `±hh:mm`), and an optional fractional second that
/// must carry at least one digit. Component ranges are checked separately by
/// [_isValidAgentSince].
final RegExp _rfc3339Pattern = RegExp(
  r'^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.\d+)?(Z|[+-]\d{2}:\d{2})$',
);

/// Concrete [RoomAgentsDecoder] backed by `dartssh2` and `pinenacl`.
class CryptoRoomAgentsDecoder implements RoomAgentsDecoder {
  const CryptoRoomAgentsDecoder();

  @override
  Uint8List? identitySeed32(RoomIdentity identity) =>
      _identitySeed32(identity);

  @override
  List<RoomAgent>? tryOpenRoomAgentsBlob({
    required RoomAgentsBlob blob,
    required String roomId,
    required String hostKey,
    required Uint8List recipientSeed,
  }) => _tryOpenRoomAgentsBlob(
    blob: blob,
    roomId: roomId,
    hostKey: hostKey,
    recipientSeed: recipientSeed,
  );
}

/// Extracts the 32-byte Ed25519 seed from [identity]'s unencrypted OpenSSH
/// private key PEM, or null if the PEM cannot be parsed as an Ed25519 key.
Uint8List? identitySeed32(RoomIdentity identity) => _identitySeed32(identity);

Uint8List? _identitySeed32(RoomIdentity identity) {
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

/// Verifies, unseals, decrypts, and validates a node's sealed [RoomAgentsBlob].
///
/// Returns `null` on any signature, key-unseal, decryption, or outer JSON
/// failure so callers can distinguish a verified empty agent list (`[]`) from
/// an unverified/failed blob (`null`). Once the frame is authenticated and
/// decrypted, entries are validated individually (at most 32 entries; invalid
/// entries are dropped while valid ones are kept).
List<RoomAgent>? tryOpenRoomAgentsBlob({
  required RoomAgentsBlob blob,
  required String roomId,
  required String hostKey,
  required Uint8List recipientSeed,
}) => _tryOpenRoomAgentsBlob(
  blob: blob,
  roomId: roomId,
  hostKey: hostKey,
  recipientSeed: recipientSeed,
);

List<RoomAgent>? _tryOpenRoomAgentsBlob({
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

  final hostPub = parseEd25519HostKey(hostKey);
  if (hostPub == null) {
    return null;
  }

  // 1. Verify the node's Ed25519 signature over "$roomId:${blob.ct}" FIRST.
  try {
    final sigBytes = base64Decode(blob.sig);
    if (sigBytes.length != 64) {
      return null;
    }
    final signedMessage = Uint8List.fromList(utf8.encode('$roomId:${blob.ct}'));
    final ok = ed.VerifyKey(
      hostPub,
    ).verify(signature: ed.Signature(sigBytes), message: signedMessage);
    if (!ok) {
      return null;
    }
  } catch (_) {
    return null;
  }

  // 2. Unseal the 32-byte DEK with our X25519 key derived from the Ed25519 seed.
  final Uint8List dek;
  try {
    final sealedDek = base64Decode(blob.keys.values.single);
    final recipientKey = PrivateKey.fromSeed(recipientSeed);
    dek = SealedBox(recipientKey).decrypt(sealedDek);
    if (dek.length != 32) {
      return null;
    }
  } catch (_) {
    return null;
  }

  // 3. Decrypt ct = nonce(24) || XSalsa20-Poly1305(payload, DEK).
  final String plaintext;
  try {
    final ctBytes = base64Decode(blob.ct);
    final plainBytes = SecretBox(
      dek,
    ).decrypt(EncryptedMessage.fromList(ctBytes));
    plaintext = utf8.decode(plainBytes);
  } catch (_) {
    return null;
  }

  // 4. Parse and validate payload entries.
  return _tryParseAndValidatePayload(plaintext);
}

/// Verifies, unseals, decrypts, and validates a node's sealed [RoomAgentsBlob].
///
/// Fails closed: any signature, key-unseal, decryption, or outer JSON failure
/// returns `const []`. Once the frame is authenticated and decrypted, entries
/// are validated individually (at most 32 entries; invalid entries are dropped
/// while valid ones are kept).
List<RoomAgent> openRoomAgentsBlob({
  required RoomAgentsBlob blob,
  required String roomId,
  required String hostKey,
  required Uint8List recipientSeed,
}) =>
    tryOpenRoomAgentsBlob(
      blob: blob,
      roomId: roomId,
      hostKey: hostKey,
      recipientSeed: recipientSeed,
    ) ??
    const <RoomAgent>[];

List<RoomAgent>? _tryParseAndValidatePayload(String plaintext) {
  final Object? decoded;
  try {
    decoded = jsonDecode(plaintext);
  } catch (_) {
    return null;
  }
  if (decoded is! Map) {
    return null;
  }
  final rawList = decoded[_payloadAgentsKey];
  if (rawList is! List) {
    return null;
  }

  final agents = <RoomAgent>[];
  for (final item in rawList) {
    if (agents.length >= _maxAgents) {
      break;
    }
    final agent = _validateAgentEntry(item);
    if (agent != null) {
      agents.add(agent);
    }
  }
  return List<RoomAgent>.unmodifiable(agents);
}

RoomAgent? _validateAgentEntry(Object? raw) {
  if (raw is! Map) return null;

  final rawTab = raw['tab'];
  if (rawTab is! String) return null;
  final tab = _sanitizeField(rawTab);
  if (tab.isEmpty) return null;

  final state = AgentState.fromWire(raw['state']);
  if (state == null) return null;

  final rawKind = raw['kind'];
  final String kindWire;
  if (rawKind == null) {
    kindWire = '';
  } else if (rawKind is String) {
    kindWire = rawKind;
  } else {
    return null;
  }
  if (!_validAgentKind(state, kindWire)) return null;
  final kind = kindWire.isEmpty ? null : AgentBlockedKind.fromWire(kindWire);

  final rawSince = raw['since'];
  final String since;
  if (rawSince == null) {
    since = '';
  } else if (rawSince is String && _isValidAgentSince(rawSince)) {
    since = rawSince;
  } else {
    return null;
  }

  final rawTitle = raw['title'];
  final rawApp = raw['app'];
  final rawMsg = raw['msg'];
  final rawPrevMsg = raw['prev_msg'];
  final rawProgress = raw['progress'];
  final rawWorkspace = raw['workspace'];
  final rawWorkspaceLabel = raw['workspace_label'];
  final rawCwd = raw['cwd'];
  final rawCwdLabel = raw['cwd_label'];

  if (rawPrevMsg != null && rawPrevMsg is! bool) {
    return null;
  }

  final int? progress;
  if (rawProgress == null) {
    progress = null;
  } else if (rawProgress is int && rawProgress >= 0 && rawProgress <= 100) {
    progress = rawProgress;
  } else {
    return null;
  }

  final app = rawApp is String ? _sanitizeField(rawApp).trim() : '';
  final msg = rawMsg is String ? _sanitizeField(rawMsg).trim() : '';
  final prevMsg = msg.isNotEmpty && rawPrevMsg == true;
  final cwd = rawCwd is String ? _sanitizeField(rawCwd).trim() : '';
  final cwdLabel = rawCwdLabel is String
      ? _sanitizeField(rawCwdLabel).trim()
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
    title: rawTitle is String ? _sanitizeField(rawTitle) : '',
    app: app,
    workspace: rawWorkspace is String ? _sanitizeField(rawWorkspace) : '',
    workspaceLabel: rawWorkspaceLabel is String
        ? _sanitizeField(rawWorkspaceLabel)
        : '',
    cwd: cwd,
    cwdLabel: cwdLabel,
    since: since,
  );
}

/// Mirrors Go's `ValidAgentSince`: empty, or at most [_maxSinceBytes] bytes and
/// a strictly calendar-valid RFC3339 timestamp.
///
/// Dart's `DateTime.tryParse` normalizes out-of-range components
/// (`2026-02-31T12:00:00Z` parses rather than failing), so the shape regex
/// alone is not enough: every numeric component is range-checked here, matching
/// Go's `time.Parse(time.RFC3339, s)`.
bool _isValidAgentSince(String value) {
  if (value.isEmpty) {
    return true;
  }
  if (utf8.encode(value).length > _maxSinceBytes) {
    return false;
  }
  final match = _rfc3339Pattern.firstMatch(value);
  if (match == null) {
    return false;
  }
  final year = int.parse(match.group(1)!);
  final month = int.parse(match.group(2)!);
  final day = int.parse(match.group(3)!);
  final hour = int.parse(match.group(4)!);
  final minute = int.parse(match.group(5)!);
  final second = int.parse(match.group(6)!);
  if (month < 1 || month > 12) return false;
  if (day < 1 || day > _daysInMonth(year, month)) return false;
  if (hour > 23 || minute > 59 || second > 59) return false;
  final zone = match.group(7)!;
  if (zone != 'Z') {
    final offsetHour = int.parse(zone.substring(1, 3));
    final offsetMinute = int.parse(zone.substring(4, 6));
    if (offsetHour > 23 || offsetMinute > 59) return false;
  }
  return true;
}

/// Mirrors Go's `ValidAgentKind`: empty is always valid; a non-empty kind must
/// be one of the three blocked kinds, and only while the state is `blocked`.
bool _validAgentKind(AgentState state, String kind) {
  if (kind.isEmpty) {
    return true;
  }
  if (state != AgentState.blocked) {
    return false;
  }
  return AgentBlockedKind.fromWire(kind) != null;
}

/// The number of days in [month] of [year], honoring leap years.
int _daysInMonth(int year, int month) {
  switch (month) {
    case 2:
      final leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0);
      return leap ? 29 : 28;
    case 4:
    case 6:
    case 9:
    case 11:
      return 30;
    default:
      return 31;
  }
}

/// Strips C0 (<0x20), DEL (0x7f), and C1 (0x80-0x9f) control characters and
/// truncates to at most [_maxFieldBytes] UTF-8 bytes without splitting a rune.
String _sanitizeField(String input) {
  final out = StringBuffer();
  var byteCount = 0;
  for (final rune in input.runes) {
    if (rune < 0x20 || rune == 0x7f || (rune >= 0x80 && rune <= 0x9f)) {
      continue;
    }
    final runeBytes = _utf8Length(rune);
    if (byteCount + runeBytes > _maxFieldBytes) {
      break;
    }
    out.writeCharCode(rune);
    byteCount += runeBytes;
  }
  return out.toString();
}

int _utf8Length(int rune) {
  if (rune <= 0x7f) return 1;
  if (rune <= 0x7ff) return 2;
  if (rune <= 0xffff) return 3;
  return 4;
}
