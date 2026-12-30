import 'dart:convert';
import 'dart:math';
import 'dart:typed_data';

const String _ecdsaP256KeyType = 'ecdsa-sha2-nistp256';
const String _ecdsaP256CurveName = 'nistp256';
const int _p256UncompressedPubSize = 65;

final BigInt _p256FieldPrime = BigInt.parse(
  'ffffffff00000001000000000000000000000000ffffffffffffffffffffffff',
  radix: 16,
);
final BigInt _p256CurveB = BigInt.parse(
  '5ac635d8aa3a93e7b3ebbd55769886bc651d06b0cc53b0f63bce3c3e27d2604b',
  radix: 16,
);

/// Pure-domain metadata for a hardware-backed, non-exportable NIST P-256
/// device key (Apple Secure Enclave on iOS/macOS, Android StrongBox/TEE).
class HardwareKeyMetadata {
  const HardwareKeyMetadata({
    required this.keyId,
    required this.publicKeyOpenSsh,
    required this.fingerprintSha256,
    required this.backing,
  });

  /// Native keystore key identifier / tag / alias.
  final String keyId;

  /// Canonical OpenSSH public key line (`ecdsa-sha2-nistp256 <base64>`).
  final String publicKeyOpenSsh;

  /// Canonical OpenSSH SHA-256 fingerprint (`SHA256:<unpadded-base64>`).
  final String fingerprintSha256;

  /// Hardware backing identifier (`"secure_enclave"`, `"strongbox"`, `"tee"`).
  final String backing;

  @override
  bool operator ==(Object other) =>
      other is HardwareKeyMetadata &&
      other.keyId == keyId &&
      other.publicKeyOpenSsh == publicKeyOpenSsh &&
      other.fingerprintSha256 == fingerprintSha256 &&
      other.backing == backing;

  @override
  int get hashCode =>
      Object.hash(keyId, publicKeyOpenSsh, fingerprintSha256, backing);
}

/// Pure-domain interface for platform hardware-backed NIST P-256 keystores.
///
/// The production implementation wraps Pigeon's `KeyBridge` in
/// `core/platform/pigeon_hardware_key_service.dart`.
abstract interface class HardwareKeyService {
  /// Returns true when the current platform/build can create and use
  /// non-exportable hardware-backed NIST P-256 keys (Secure Enclave on
  /// iOS/macOS, StrongBox or TEE Keystore on Android API 31+).
  Future<bool> isHardwareKeySupported();

  /// Generates a fresh non-exportable NIST P-256 hardware key tagged by [keyId].
  Future<HardwareKeyMetadata> generateHardwareKey(String keyId);

  /// Deletes the hardware key tagged by [keyId] (idempotent when absent).
  Future<void> deleteHardwareKey(String keyId);
}

/// Encodes the canonical structured JSON hardware key specifier accepted by
/// `cmd/libtunn` in place of a software PEM private key or base64 Ed25519 seed.
String encodeHardwareKeySpec({
  required String keyId,
  required String publicKeyOpenSsh,
}) {
  return jsonEncode(<String, String>{
    'hw_key_id': keyId.trim(),
    'hw_public_key_openssh': publicKeyOpenSsh.trim(),
  });
}

/// Generates a unique, printable-ASCII native keystore identifier for a new
/// hardware-backed device key.
String generateHardwareKeyId([Random? random]) {
  final rng = random ?? Random.secure();
  final buf = StringBuffer('tunn-device-');
  for (var i = 0; i < 16; i++) {
    buf.write(rng.nextInt(256).toRadixString(16).padLeft(2, '0'));
  }
  return buf.toString();
}

/// Formats a human-readable backing badge label for UI surfaces.
String formatHardwareBackingLabel(String? backing) {
  return switch (backing?.trim().toLowerCase()) {
    'secure_enclave' => 'Secure Enclave (P-256)',
    'strongbox' => 'StrongBox (P-256)',
    'tee' => 'TEE Keystore (P-256)',
    _ => 'Hardware Key (P-256)',
  };
}

/// Parses an OpenSSH `ecdsa-sha2-nistp256 <base64> [comment]` public key line
/// into its 65-byte uncompressed SEC1 point (`0x04 || X(32) || Y(32)`),
/// verifying both wire framing and the NIST P-256 curve equation.
///
/// Returns `null` on any format, length, or off-curve error.
Uint8List? parseP256OpenSshPublicKeyUncompressed(String publicKeyOpenSsh) {
  final trimmed = publicKeyOpenSsh.trim();
  if (trimmed.isEmpty) return null;
  final parts = trimmed.split(RegExp(r'\s+'));
  if (parts.length < 2 || parts[0] != _ecdsaP256KeyType) {
    return null;
  }
  final Uint8List wire;
  try {
    wire = base64Decode(parts[1]);
  } catch (_) {
    return null;
  }
  // OpenSSH wire blob:
  //   uint32(19) || "ecdsa-sha2-nistp256" ||
  //   uint32(8)  || "nistp256" ||
  //   uint32(65) || 0x04 || X(32) || Y(32)
  const expectedLength = 4 + 19 + 4 + 8 + 4 + _p256UncompressedPubSize;
  if (wire.length != expectedLength) {
    return null;
  }
  final view = ByteData.sublistView(wire);
  if (view.getUint32(0) != 19) return null;
  final typeBytes = ascii.encode(_ecdsaP256KeyType);
  for (var i = 0; i < 19; i++) {
    if (wire[4 + i] != typeBytes[i]) return null;
  }
  if (view.getUint32(23) != 8) return null;
  final curveBytes = ascii.encode(_ecdsaP256CurveName);
  for (var i = 0; i < 8; i++) {
    if (wire[27 + i] != curveBytes[i]) return null;
  }
  if (view.getUint32(35) != _p256UncompressedPubSize) return null;
  final q = Uint8List.fromList(wire.sublist(39, 39 + _p256UncompressedPubSize));
  if (q[0] != 0x04) return null;

  final x = _unsignedBytesToBigInt(q, 1, 32);
  final y = _unsignedBytesToBigInt(q, 33, 32);
  if (x >= _p256FieldPrime || y >= _p256FieldPrime) {
    return null;
  }
  // Verify y^2 == x^3 - 3x + b (mod p).
  final lhs = (y * y) % _p256FieldPrime;
  final x3 = x.modPow(BigInt.from(3), _p256FieldPrime);
  final rhs = (x3 - (BigInt.from(3) * x) + _p256CurveB) % _p256FieldPrime;
  if (lhs != rhs) {
    return null;
  }
  return q;
}

BigInt _unsignedBytesToBigInt(Uint8List bytes, int offset, int length) {
  var value = BigInt.zero;
  for (var i = 0; i < length; i++) {
    value = (value << 8) | BigInt.from(bytes[offset + i]);
  }
  return value;
}
