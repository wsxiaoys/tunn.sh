import 'dart:typed_data';

import 'package:crypto/crypto.dart';
import 'package:tunn_app/features/room/domain/room_agents_decoder.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// Derives the lowercase hex of `SHA512(ed25519_seed)[0:32]`, unclamped, from
/// [identity]'s OpenSSH Ed25519 private key PEM.
///
/// Matches the shared Keychain contract read by the iOS NotificationService
/// extension (`PushKeychainStore`). Returns null if the identity cannot be
/// parsed as an Ed25519 key.
String? deriveX25519PrivHex(
  RoomIdentity identity, {
  required RoomAgentsDecoder decoder,
}) {
  final seed = decoder.identitySeed32(identity);
  if (seed == null || seed.length != 32) {
    return null;
  }
  final digest = sha512.convert(seed).bytes;
  return _bytesToLowerHex(digest.sublist(0, 32));
}

/// Extracts `{nodeName: lowercase-hex 32-byte Ed25519 host pubkey}` for every
/// node in [room] carrying a valid `ssh-ed25519` host key.
Map<String, String> extractNodeHostKeysHex(RoomInfo room) {
  final nodes = <String, String>{};
  for (final node in room.nodes) {
    if (node.name.isEmpty || node.hostKey.isEmpty) continue;
    final rawPub = parseEd25519HostKey(node.hostKey);
    if (rawPub == null || rawPub.length != 32) continue;
    nodes[node.name] = _bytesToLowerHex(rawPub);
  }
  return nodes;
}

String _bytesToLowerHex(List<int> bytes) {
  final buffer = StringBuffer();
  for (final byte in bytes) {
    buffer.write((byte & 0xff).toRadixString(16).padLeft(2, '0'));
  }
  return buffer.toString();
}

/// Computes a deterministic digest string for deduplicating identical shared
/// Keychain writes across `RoomInfo` ticks.
String sharedPushKeychainDigest({
  required String x25519PrivHex,
  required String roomId,
  required Map<String, String> nodes,
}) {
  final sortedNames = nodes.keys.toList()..sort();
  final buffer = StringBuffer()
    ..write(x25519PrivHex)
    ..write('|')
    ..write(roomId);
  for (final name in sortedNames) {
    buffer
      ..write('|')
      ..write(name)
      ..write('=')
      ..write(nodes[name]);
  }
  return buffer.toString();
}

/// Exposed for tests verifying raw 32-byte conversions.
String bytesToLowerHexForTest(Uint8List bytes) => _bytesToLowerHex(bytes);
