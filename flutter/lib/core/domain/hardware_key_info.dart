import 'dart:convert';
import 'dart:math';
import 'dart:typed_data';

const String _ecdsaP256KeyType = 'ecdsa-sha2-nistp256';
const String _ecdsaP256CurveName = 'nistp256';
const int _p256UncompressedPubSize = 65;
const int _hwMaxSignatureDerBytes = 128;

final BigInt _p256FieldPrime = BigInt.parse(
  'ffffffff00000001000000000000000000000000ffffffffffffffffffffffff',
  radix: 16,
);
final BigInt _p256CurveB = BigInt.parse(
  '5ac635d8aa3a93e7b3ebbd55769886bc651d06b0cc53b0f63bce3c3e27d2604b',
  radix: 16,
);
final BigInt _p256Order = BigInt.parse(
  'ffffffff00000000ffffffffffffffffbce6faada7179e84f3b9cac2fc632551',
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

  /// Looks up an existing hardware key by [keyId], or null when absent.
  Future<HardwareKeyMetadata?> getHardwarePublicKey(String keyId);

  /// Hashes [payload] with SHA-256 and signs it with [keyId], returning a
  /// canonical ASN.1 DER X9.62 signature (`SEQUENCE { INTEGER r, INTEGER s }`).
  Future<Uint8List> signHardwareKey(String keyId, Uint8List payload);

  /// Performs NIST P-256 ECDH with [keyId] and [peerUncompressedPub65]
  /// (`0x04 || X(32) || Y(32)`), returning the raw 32-byte shared secret.
  Future<Uint8List> ecdhHardwareKey(
    String keyId,
    Uint8List peerUncompressedPub65,
  );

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

/// Strictly parses a canonical ASN.1 DER X9.62 ECDSA NIST P-256 signature
/// (`SEQUENCE { INTEGER r, INTEGER s }`), rejecting non-canonical lengths,
/// trailing bytes, negative/non-minimal integers, and out-of-range components
/// (`0 < r, s < N`).
({BigInt r, BigInt s}) parseEcdsaP256SignatureDer(Uint8List der) {
  if (der.isEmpty || der.length > _hwMaxSignatureDerBytes) {
    throw FormatException('Invalid DER signature length: ${der.length}');
  }
  if (der[0] != 0x30) {
    throw const FormatException('DER signature missing SEQUENCE tag.');
  }
  if (der.length < 2) {
    throw const FormatException('Truncated DER signature.');
  }
  final seqLen = der[1];
  if ((seqLen & 0x80) != 0) {
    throw const FormatException('Non-canonical DER SEQUENCE length.');
  }
  final seqEnd = 2 + seqLen;
  if (seqEnd != der.length) {
    throw const FormatException(
      'DER signature length does not match SEQUENCE body.',
    );
  }

  final first = _readDerPositiveInteger(der, 2, seqEnd);
  final second = _readDerPositiveInteger(der, first.nextOffset, seqEnd);
  if (second.nextOffset != seqEnd) {
    throw const FormatException('Trailing bytes inside DER signature.');
  }

  final r = first.value;
  final s = second.value;
  if (r <= BigInt.zero ||
      r >= _p256Order ||
      s <= BigInt.zero ||
      s >= _p256Order) {
    throw const FormatException(
      'ECDSA signature components out of NIST P-256 range.',
    );
  }
  return (r: r, s: s);
}

({BigInt value, int nextOffset}) _readDerPositiveInteger(
  Uint8List der,
  int offset,
  int limit,
) {
  if (offset + 2 > limit) {
    throw const FormatException('Truncated DER INTEGER.');
  }
  if (der[offset] != 0x02) {
    throw const FormatException('Expected DER INTEGER tag.');
  }
  final len = der[offset + 1];
  if (len == 0 || (len & 0x80) != 0) {
    throw const FormatException('Invalid DER INTEGER length.');
  }
  final start = offset + 2;
  final end = start + len;
  if (end > limit) {
    throw const FormatException('DER INTEGER extends past SEQUENCE end.');
  }
  if ((der[start] & 0x80) != 0) {
    throw const FormatException('DER INTEGER must be positive.');
  }
  if (len > 1 && der[start] == 0x00 && (der[start + 1] & 0x80) == 0) {
    throw const FormatException('Non-minimal DER INTEGER leading zero.');
  }
  return (
    value: _unsignedBytesToBigInt(der, start, len),
    nextOffset: end,
  );
}

BigInt _unsignedBytesToBigInt(Uint8List bytes, int offset, int length) {
  var value = BigInt.zero;
  for (var i = 0; i < length; i++) {
    value = (value << 8) | BigInt.from(bytes[offset + i]);
  }
  return value;
}

/// Encodes a 65-byte uncompressed NIST P-256 public key (`0x04 || X || Y`) as
/// an OpenSSH `ecdsa-sha2-nistp256` wire key blob (RFC 5656).
Uint8List encodeSshEcdsaP256PublicKeyBlob(Uint8List uncompressedPub65) {
  if (uncompressedPub65.length != _p256UncompressedPubSize ||
      uncompressedPub65[0] != 0x04) {
    throw ArgumentError.value(
      uncompressedPub65.length,
      'uncompressedPub65',
      'Expected 65-byte uncompressed SEC1 NIST P-256 public key.',
    );
  }
  final builder = BytesBuilder(copy: false);
  _writeSshString(builder, ascii.encode(_ecdsaP256KeyType));
  _writeSshString(builder, ascii.encode(_ecdsaP256CurveName));
  _writeSshString(builder, uncompressedPub65);
  return builder.takeBytes();
}

/// Encodes ECDSA NIST P-256 `(r, s)` components as an OpenSSH
/// `ecdsa-sha2-nistp256` signature packet (`string alg || string (mpint r || mpint s)`).
Uint8List encodeSshEcdsaP256SignatureBlob(BigInt r, BigInt s) {
  if (r <= BigInt.zero ||
      r >= _p256Order ||
      s <= BigInt.zero ||
      s >= _p256Order) {
    throw ArgumentError('ECDSA signature components out of NIST P-256 range.');
  }
  final inner = BytesBuilder(copy: false);
  _writeSshMpintPositive(inner, r);
  _writeSshMpintPositive(inner, s);

  final outer = BytesBuilder(copy: false);
  _writeSshString(outer, ascii.encode(_ecdsaP256KeyType));
  _writeSshString(outer, inner.takeBytes());
  return outer.takeBytes();
}

void _writeSshString(BytesBuilder out, List<int> data) {
  final header = ByteData(4)..setUint32(0, data.length);
  out
    ..add(header.buffer.asUint8List())
    ..add(data);
}

void _writeSshMpintPositive(BytesBuilder out, BigInt value) {
  final hex = value.toRadixString(16);
  final padded = hex.length.isOdd ? '0$hex' : hex;
  final byteLen = padded.length ~/ 2;
  final raw = Uint8List(byteLen);
  for (var i = 0; i < byteLen; i++) {
    raw[i] = int.parse(padded.substring(i * 2, i * 2 + 2), radix: 16);
  }
  if ((raw[0] & 0x80) != 0) {
    final prefixed = Uint8List(byteLen + 1);
    prefixed[0] = 0x00;
    prefixed.setRange(1, byteLen + 1, raw);
    _writeSshString(out, prefixed);
  } else {
    _writeSshString(out, raw);
  }
}
