import 'dart:convert';
import 'dart:typed_data';

import 'package:conduit/features/alerts/domain/alert_prefs.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:crypto/crypto.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:pinenacl/x25519.dart' as x25519;

/// Derives the X25519 private key (RFC 8032 scalar: clamped first 32 bytes of
/// SHA-512 of the 32-byte Ed25519 seed) from the room's Ed25519 SSH identity.
/// Matches `internal/pushbox.X25519KeypairFromEd25519` and `internal/webnoise`.
x25519.PrivateKey? x25519PrivateKeyFromIdentity(RoomIdentity identity) {
  try {
    final pairs = SSHKeyPair.fromPem(identity.privateKeyPem);
    final pair = pairs.isEmpty ? null : pairs.first;
    if (pair is! OpenSSHEd25519KeyPair) {
      return null;
    }
    // dartssh2 stores the 64-byte Ed25519 secret (32-byte seed || 32-byte pub).
    if (pair.privateKey.length < 32) {
      return null;
    }
    final seed = pair.privateKey.sublist(0, 32);
    final digest = sha512.convert(seed).bytes;
    final scalar = Uint8List.fromList(digest.sublist(0, 32));
    scalar[0] &= 248;
    scalar[31] &= 127;
    scalar[31] |= 64;
    return x25519.PrivateKey(scalar);
  } on Object {
    return null;
  }
}

/// Opens a base64-encoded NaCl anonymous sealed box produced by the node
/// (`internal/pushbox.SealPayload`) using [identity]'s derived X25519 private
/// key. Returns null when decryption fails or the plaintext is malformed.
PushAlertPayload? openPushBox(RoomIdentity identity, String base64Box) {
  final privateKey = x25519PrivateKeyFromIdentity(identity);
  if (privateKey == null || base64Box.trim().isEmpty) {
    return null;
  }
  try {
    final cipher = base64.decode(base64Box.trim());
    final box = x25519.SealedBox(privateKey);
    final plaintext = box.decrypt(cipher);
    final decoded = jsonDecode(utf8.decode(plaintext));
    return PushAlertPayload.fromJson(decoded);
  } on Object {
    return null;
  }
}

/// Seals [payload] for [publicKey] as a base64 NaCl anonymous sealed box
/// (used by tests to simulate node-sealed pushes).
String sealPushBoxForPublicKey(
  x25519.PublicKey publicKey,
  PushAlertPayload payload,
) {
  final box = x25519.SealedBox(publicKey);
  final plaintext = Uint8List.fromList(utf8.encode(jsonEncode(payload.toJson())));
  return base64.encode(box.encrypt(plaintext));
}
