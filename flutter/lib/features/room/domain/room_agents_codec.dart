import 'dart:convert';

import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:pinenacl/ed25519.dart' as ed;
import 'package:pinenacl/x25519.dart';

const int _maxAgents = 32;
const int _maxFieldBytes = 120;
const String _ed25519KeyType = 'ssh-ed25519';
const String _payloadAgentsKey = 'agents';

final RegExp _rfc3339Pattern = RegExp(
  r'^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[Zz]|[+-]\d{2}:\d{2})$',
);

/// Extracts the 32-byte Ed25519 seed from [identity]'s unencrypted OpenSSH
/// private key PEM, or null if the PEM cannot be parsed as an Ed25519 key.
Uint8List? identitySeed32(RoomIdentity identity) {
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

/// Parses an OpenSSH `authorized_keys` line (`ssh-ed25519 <base64> [comment]`)
/// into its raw 32-byte Ed25519 public key, or null on any format error.
Uint8List? parseEd25519HostKey(String hostKey) {
  final parts = hostKey.trim().split(RegExp(r'\s+'));
  if (parts.length < 2 || parts[0] != _ed25519KeyType) {
    return null;
  }
  final Uint8List wire;
  try {
    wire = base64Decode(parts[1]);
  } catch (_) {
    return null;
  }
  // OpenSSH wire blob: uint32(11) || "ssh-ed25519" || uint32(32) || pub(32).
  if (wire.length != 4 + 11 + 4 + 32) {
    return null;
  }
  final view = ByteData.sublistView(wire);
  if (view.getUint32(0) != 11) {
    return null;
  }
  final keyTypeBytes = ascii.encode(_ed25519KeyType);
  for (var i = 0; i < 11; i++) {
    if (wire[4 + i] != keyTypeBytes[i]) {
      return null;
    }
  }
  if (view.getUint32(15) != 32) {
    return null;
  }
  return Uint8List.fromList(wire.sublist(19, 51));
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
}) {
  if (roomId.isEmpty ||
      recipientSeed.length != 32 ||
      blob.ct.isEmpty ||
      blob.sig.isEmpty ||
      blob.keys.length != 1) {
    return const <RoomAgent>[];
  }

  final hostPub = parseEd25519HostKey(hostKey);
  if (hostPub == null) {
    return const <RoomAgent>[];
  }

  // 1. Verify the node's Ed25519 signature over "$roomId:${blob.ct}" FIRST.
  try {
    final sigBytes = base64Decode(blob.sig);
    if (sigBytes.length != 64) {
      return const <RoomAgent>[];
    }
    final signedMessage = Uint8List.fromList(utf8.encode('$roomId:${blob.ct}'));
    final ok = ed.VerifyKey(
      hostPub,
    ).verify(signature: ed.Signature(sigBytes), message: signedMessage);
    if (!ok) {
      return const <RoomAgent>[];
    }
  } catch (_) {
    return const <RoomAgent>[];
  }

  // 2. Unseal the 32-byte DEK with our X25519 key derived from the Ed25519 seed.
  final Uint8List dek;
  try {
    final sealedDek = base64Decode(blob.keys.values.single);
    final recipientKey = PrivateKey.fromSeed(recipientSeed);
    dek = SealedBox(recipientKey).decrypt(sealedDek);
    if (dek.length != 32) {
      return const <RoomAgent>[];
    }
  } catch (_) {
    return const <RoomAgent>[];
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
    return const <RoomAgent>[];
  }

  // 4. Parse and validate payload entries.
  return _parseAndValidatePayload(plaintext);
}

List<RoomAgent> _parseAndValidatePayload(String plaintext) {
  final Object? decoded;
  try {
    decoded = jsonDecode(plaintext);
  } catch (_) {
    return const <RoomAgent>[];
  }
  if (decoded is! Map) {
    return const <RoomAgent>[];
  }
  final rawList = decoded[_payloadAgentsKey];
  if (rawList is! List) {
    return const <RoomAgent>[];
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

  final kind = state == AgentState.blocked
      ? AgentBlockedKind.fromWire(raw['kind'])
      : null;

  final rawSince = raw['since'];
  final String since;
  if (rawSince == null || rawSince == '') {
    since = '';
  } else if (rawSince is String && _isValidRfc3339(rawSince)) {
    since = rawSince;
  } else {
    return null;
  }

  final rawTitle = raw['title'];
  final rawWorkspace = raw['workspace'];
  final rawWorkspaceLabel = raw['workspace_label'];

  return RoomAgent(
    tab: tab,
    status: AgentStatus(state: state, kind: kind),
    title: rawTitle is String ? _sanitizeField(rawTitle) : '',
    workspace: rawWorkspace is String ? _sanitizeField(rawWorkspace) : '',
    workspaceLabel: rawWorkspaceLabel is String
        ? _sanitizeField(rawWorkspaceLabel)
        : '',
    since: since,
  );
}

bool _isValidRfc3339(String value) {
  if (!_rfc3339Pattern.hasMatch(value)) {
    return false;
  }
  return DateTime.tryParse(value) != null;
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
