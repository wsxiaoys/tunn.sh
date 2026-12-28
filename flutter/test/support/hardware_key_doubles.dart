import 'dart:typed_data';

import 'package:tunn_app/core/domain/hardware_key_info.dart';

/// Golden NIST P-256 test vectors matching `testdata/envelopes/p256_vectors.json`.
const String testP256PublicKeyOpenSsh =
    'ecdsa-sha2-nistp256 '
    'AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABB'
    'BAx/zDIcdxGSA9vnmGSQfk8KAZF3id6i1HMVMaUqIuK6wXZtIeRhfXL7vvh9bt8tj4C1JpVuPCwXAfFrfzEVAMY=';

const String testP256PublicKeyUncompressedHex =
    '040c7fcc321c77119203dbe79864907e4f0a01917789dea2d4731531a52a22e2'
    'bac1766d21e4617d72fbbef87d6edf2d8f80b526956e3c2c1701f16b7f311500c6';

const String testP256FingerprintSha256 =
    'SHA256:cu/nYeeXTacpwdWMjZQeswzfAQtE7Z5+nPtuCVCEH/o';

const String testP256OtherPublicKeyOpenSsh =
    'ecdsa-sha2-nistp256 '
    'AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABB'
    'BL5Xe1szuMPc+oGFhZPYSTggPni6EPh/t1N27qk31Vkq9SvcZBxDreqeNC/8b9v+XIY8n27TBHGZmh0B7PVAZb4=';

const String testP256OtherFingerprintSha256 =
    'SHA256:gNZqMDbheSamHGrvu4fDIffOQDXtowoUVjrJhSotB6A';

/// Encodes positive `(r, s)` into canonical ASN.1 DER `SEQUENCE { INTEGER r, INTEGER s }`.
Uint8List encodeEcdsaSignatureDer(BigInt r, BigInt s) {
  Uint8List encodeInt(BigInt value) {
    final hex = value.toRadixString(16);
    final padded = hex.length.isOdd ? '0$hex' : hex;
    final bytes = Uint8List(padded.length ~/ 2);
    for (var i = 0; i < bytes.length; i++) {
      bytes[i] = int.parse(padded.substring(i * 2, i * 2 + 2), radix: 16);
    }
    final needsZero = (bytes[0] & 0x80) != 0;
    final out = Uint8List(2 + bytes.length + (needsZero ? 1 : 0));
    out[0] = 0x02;
    out[1] = bytes.length + (needsZero ? 1 : 0);
    if (needsZero) {
      out[2] = 0x00;
      out.setRange(3, out.length, bytes);
    } else {
      out.setRange(2, out.length, bytes);
    }
    return out;
  }

  final rEnc = encodeInt(r);
  final sEnc = encodeInt(s);
  final seq = Uint8List(2 + rEnc.length + sEnc.length);
  seq[0] = 0x30;
  seq[1] = rEnc.length + sEnc.length;
  seq.setRange(2, 2 + rEnc.length, rEnc);
  seq.setRange(2 + rEnc.length, seq.length, sEnc);
  return seq;
}

/// Canonical fake [HardwareKeyService] recording key lifecycle and signing calls.
class FakeHardwareKeyService implements HardwareKeyService {
  FakeHardwareKeyService({
    this.supported = true,
    this.backing = 'secure_enclave',
    this.publicKeyOpenSsh = testP256PublicKeyOpenSsh,
    this.fingerprintSha256 = testP256FingerprintSha256,
    this.onSign,
    this.onGenerate,
    this.generateError,
    this.deleteError,
  });

  bool supported;
  String backing;
  String publicKeyOpenSsh;
  String fingerprintSha256;
  Future<Uint8List> Function(String keyId, Uint8List payload)? onSign;
  Future<HardwareKeyMetadata> Function(String keyId)? onGenerate;
  Object? generateError;
  Object? deleteError;

  final Map<String, HardwareKeyMetadata> keys = <String, HardwareKeyMetadata>{};
  final List<String> generatedKeyIds = <String>[];
  final List<String> deletedKeyIds = <String>[];
  final List<({String keyId, Uint8List payload})> signCalls =
      <({String keyId, Uint8List payload})>[];
  final List<({String keyId, Uint8List peerPub})> ecdhCalls =
      <({String keyId, Uint8List peerPub})>[];

  static final BigInt defaultR = BigInt.parse(
    '8b1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcd',
    radix: 16,
  );
  static final BigInt defaultS = BigInt.parse(
    '1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef',
    radix: 16,
  );

  @override
  Future<bool> isHardwareKeySupported() async => supported;

  @override
  Future<HardwareKeyMetadata> generateHardwareKey(String keyId) async {
    generatedKeyIds.add(keyId);
    if (generateError != null) {
      throw generateError!;
    }
    final custom = onGenerate;
    final meta = custom != null
        ? await custom(keyId)
        : HardwareKeyMetadata(
            keyId: keyId,
            publicKeyOpenSsh: publicKeyOpenSsh,
            fingerprintSha256: fingerprintSha256,
            backing: backing,
          );
    keys[meta.keyId] = meta;
    return meta;
  }

  @override
  Future<HardwareKeyMetadata?> getHardwarePublicKey(String keyId) async =>
      keys[keyId];

  @override
  Future<Uint8List> signHardwareKey(String keyId, Uint8List payload) async {
    signCalls.add((keyId: keyId, payload: Uint8List.fromList(payload)));
    final custom = onSign;
    if (custom != null) {
      return custom(keyId, payload);
    }
    return encodeEcdsaSignatureDer(defaultR, defaultS);
  }

  @override
  Future<Uint8List> ecdhHardwareKey(
    String keyId,
    Uint8List peerUncompressedPub65,
  ) async {
    ecdhCalls.add((
      keyId: keyId,
      peerPub: Uint8List.fromList(peerUncompressedPub65),
    ));
    return Uint8List(32);
  }

  @override
  Future<void> deleteHardwareKey(String keyId) async {
    deletedKeyIds.add(keyId);
    if (deleteError != null) {
      throw deleteError!;
    }
    keys.remove(keyId);
  }
}
