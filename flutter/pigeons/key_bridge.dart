import 'package:pigeon/pigeon.dart';

@ConfigurePigeon(
  PigeonOptions(
    dartOut: 'lib/core/platform/key_bridge.g.dart',
    swiftOut: 'shared/KeyBridge.g.swift',
    swiftOptions: SwiftOptions(errorClassName: 'KeyBridgeError'),
    kotlinOut: 'android/app/src/main/kotlin/sh/tunn/app/KeyBridge.g.kt',
    kotlinOptions: KotlinOptions(
      package: 'sh.tunn.app',
      errorClassName: 'KeyBridgeError',
    ),
    dartPackageName: 'tunn_app',
  ),
)

/// Metadata for a hardware-backed, non-exportable NIST P-256 device key.
class HardwareKeyInfo {
  const HardwareKeyInfo({
    required this.keyId,
    required this.publicKeyOpenSSH,
    required this.fingerprintSha256,
    required this.backing,
  });

  /// Native keystore key identifier / tag / alias.
  final String keyId;

  /// Canonical OpenSSH public key line (`ecdsa-sha2-nistp256 <base64>`).
  final String publicKeyOpenSSH;

  /// Canonical OpenSSH SHA-256 fingerprint (`SHA256:<unpadded-base64>`).
  final String fingerprintSha256;

  /// Hardware backing identifier (e.g. `"secure_enclave"`, `"strongbox"`, `"tee"`).
  final String backing;
}

/// Cross-platform bridge to native hardware-backed NIST P-256 keystores
/// (Apple Secure Enclave on iOS/macOS, Android StrongBox/TEE Keystore).
///
/// Canonical signature ABI contract (matching `cmd/libtunn`'s
/// `tunn_set_hardware_signer_callback` from T-124):
/// - [signHardwareKey] hashes `payload` with SHA-256 and signs with NIST P-256
///   ECDSA, returning a canonical ASN.1 DER X9.62 signature
///   (`SEQUENCE { INTEGER r, INTEGER s }`).
/// - [ecdhHardwareKey] accepts a 65-byte uncompressed SEC1 NIST P-256 peer
///   public key (`0x04 || X(32) || Y(32)`) and returns the 32-byte raw ECDH
///   shared secret (X coordinate).
@HostApi()
abstract class KeyBridge {
  @async
  bool isHardwareKeySupported();

  @async
  HardwareKeyInfo generateHardwareKey(String keyId);

  @async
  HardwareKeyInfo? getHardwarePublicKey(String keyId);

  @async
  Uint8List signHardwareKey(String keyId, Uint8List payload);

  @async
  Uint8List ecdhHardwareKey(String keyId, Uint8List peerUncompressedPub65);

  @async
  void deleteHardwareKey(String keyId);
}
