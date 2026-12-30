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

/// Canonical fake [HardwareKeyService] recording key lifecycle calls.
class FakeHardwareKeyService implements HardwareKeyService {
  FakeHardwareKeyService({
    this.supported = true,
    this.backing = 'secure_enclave',
    this.publicKeyOpenSsh = testP256PublicKeyOpenSsh,
    this.fingerprintSha256 = testP256FingerprintSha256,
    this.onGenerate,
    this.generateError,
    this.deleteError,
  });

  bool supported;
  String backing;
  String publicKeyOpenSsh;
  String fingerprintSha256;
  Future<HardwareKeyMetadata> Function(String keyId)? onGenerate;
  Object? generateError;
  Object? deleteError;

  final Map<String, HardwareKeyMetadata> keys = <String, HardwareKeyMetadata>{};
  final List<String> generatedKeyIds = <String>[];
  final List<String> deletedKeyIds = <String>[];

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
  Future<void> deleteHardwareKey(String keyId) async {
    deletedKeyIds.add(keyId);
    if (deleteError != null) {
      throw deleteError!;
    }
    keys.remove(keyId);
  }
}
