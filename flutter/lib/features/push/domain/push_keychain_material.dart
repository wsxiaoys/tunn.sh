import 'dart:typed_data';

import 'package:crypto/crypto.dart';
import 'package:tunn_app/core/domain/hardware_key_info.dart';
import 'package:tunn_app/features/room/domain/room_agents_decoder.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// Material synced to the native shared push keychain (iOS App Group Keychain
/// for `NotificationService`, Android encrypted store for
/// `TunnFirebaseMessagingService`).
///
/// For hardware-backed NIST P-256 identities, [x25519PrivHex] is always empty
/// (`''`) so zero private key bytes are ever written outside the hardware
/// keystore; native push decryption looks up [hwKeyId] directly in
/// `HardwareKeyStore`.
class SharedPushKeychainMaterial {
  const SharedPushKeychainMaterial({
    required this.x25519PrivHex,
    this.hwKeyId,
    this.p256PublicKeyUncompressedHex,
  });

  final String x25519PrivHex;
  final String? hwKeyId;

  /// 65-byte uncompressed SEC1 NIST P-256 public key (`04...`, 130 lowercase
  /// hex chars) validated from the hardware identity's OpenSSH public key, or
  /// null for software Ed25519 identities.
  final String? p256PublicKeyUncompressedHex;

  bool get isHardwareBacked => hwKeyId != null && hwKeyId!.isNotEmpty;
}

/// Builds the [SharedPushKeychainMaterial] for [identity], or returns `null`
/// if [identity] lacks valid decryption key material.
SharedPushKeychainMaterial? buildSharedPushKeychainMaterial(
  RoomIdentity identity, {
  RoomAgentsDecoder? decoder,
}) {
  if (identity.isHardwareBacked) {
    final hwKeyId = identity.hardwareKeyId!.trim();
    final uncompressedPub = parseP256OpenSshPublicKeyUncompressed(
      identity.publicKeyOpenSsh,
    );
    if (hwKeyId.isEmpty || uncompressedPub == null) {
      return null;
    }
    return SharedPushKeychainMaterial(
      x25519PrivHex: '',
      hwKeyId: hwKeyId,
      p256PublicKeyUncompressedHex: _bytesToLowerHex(uncompressedPub),
    );
  }
  if (decoder == null) {
    return null;
  }
  final x25519PrivHex = deriveX25519PrivHex(identity, decoder: decoder);
  if (x25519PrivHex == null) {
    return null;
  }
  return SharedPushKeychainMaterial(x25519PrivHex: x25519PrivHex);
}

/// Derives the lowercase hex of `SHA512(ed25519_seed)[0:32]`, unclamped, from
/// [identity]'s OpenSSH Ed25519 private key PEM.
///
/// Matches the shared Keychain contract read by the iOS NotificationService
/// extension (`PushKeychainStore`). Returns null if the identity is
/// hardware-backed or cannot be parsed as an Ed25519 key.
String? deriveX25519PrivHex(
  RoomIdentity identity, {
  required RoomAgentsDecoder decoder,
}) {
  if (identity.isHardwareBacked) {
    return null;
  }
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
  String? hwKeyId,
  required String roomId,
  required Map<String, String> nodes,
}) {
  final sortedNames = nodes.keys.toList()..sort();
  final buffer = StringBuffer()
    ..write(x25519PrivHex)
    ..write('|')
    ..write(hwKeyId ?? '')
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
