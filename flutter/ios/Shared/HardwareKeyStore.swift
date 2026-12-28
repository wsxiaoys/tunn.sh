import CryptoKit
import Foundation
import Security

/// Typed errors surfaced by `HardwareKeyStore` across iOS (`Runner`,
/// `PacketTunnel`, `NotificationService`) and macOS (`Runner`).
enum HardwareKeyStoreError: Error, Equatable {
  case unsupported(String)
  case missingEntitlement
  case invalidKeyId(String)
  case invalidPublicKey(String)
  case invalidSignature(String)
  case keyNotFound(String)
  case keychainError(OSStatus)
  case cryptoError(String)

  var code: String {
    switch self {
    case .unsupported:
      return "hardware_unsupported"
    case .missingEntitlement:
      return "missing_entitlement"
    case .invalidKeyId:
      return "invalid_key_id"
    case .invalidPublicKey:
      return "invalid_public_key"
    case .invalidSignature:
      return "invalid_signature"
    case .keyNotFound:
      return "key_not_found"
    case .keychainError:
      return "keychain_error"
    case .cryptoError:
      return "crypto_error"
    }
  }

  var errorMessage: String {
    switch self {
    case .unsupported(let detail):
      return detail
    case .missingEntitlement:
      return "Shared Keychain entitlement is unavailable."
    case .invalidKeyId(let detail):
      return detail
    case .invalidPublicKey(let detail):
      return detail
    case .invalidSignature(let detail):
      return detail
    case .keyNotFound(let keyId):
      return "Hardware key not found: \(keyId)"
    case .keychainError(let status):
      return "Keychain operation failed (OSStatus \(status))."
    case .cryptoError(let detail):
      return detail
    }
  }
}

/// Pure-Foundation hardware key metadata returned by `HardwareKeyStore`.
/// Mapped to Pigeon's `HardwareKeyInfo` in `TunnKeyBridge` so extensions
/// (`PacketTunnel`, `NotificationService`) do not depend on Flutter.
struct HardwareKeyRecord: Equatable {
  let keyId: String
  let publicKeyOpenSSH: String
  let fingerprintSha256: String
  let backing: String
  let publicKeyUncompressed: Data
}

/// Manages non-exportable NIST P-256 keys inside Apple Secure Enclave on both
/// iOS (shared across `Runner`, `PacketTunnel`, and `NotificationService` via
/// `TunnSharedKeychain.sharedAccessGroup()`, failing closed if unavailable) and
/// macOS (using `kSecUseDataProtectionKeychain: true`, returning `false` from
/// `isHardwareKeySupported()` on Intel Macs without T2 or unsigned local dev
/// builds).
///
/// Canonical ABI contract (matching `cmd/libtunn`'s `tunn_set_hardware_signer_callback`
/// and `tunn_set_hardware_ecdh_callback` from T-124):
/// - `signHardwareKey(keyId:payload:)` hashes `payload` with SHA-256 and signs
///   with NIST P-256 ECDSA, returning a canonical ASN.1 DER X9.62 signature
///   (`SEQUENCE { INTEGER r, INTEGER s }`).
/// - `ecdhHardwareKey(keyId:peerUncompressedPub65:)` validates the 65-byte
///   uncompressed SEC1 peer point (`0x04 || X(32) || Y(32)`) on NIST P-256 and
///   returns the 32-byte raw ECDH shared secret (X coordinate).
enum HardwareKeyStore {
  static let secureEnclaveBacking = "secure_enclave"
  static let tagPrefix = "sh.tunn.hwkey."
  static let maxKeyIdUTF8Bytes = 256

  static let p256CoordinateByteLength = 32
  static let p256UncompressedPublicKeyByteLength = 65
  static let p256SharedSecretByteLength = 32
  static let p256RawSignatureByteLength = 64
  static let p256MaxDERSignatureByteLength = 128

  private static let sshKeyTypeECDSAP256 = "ecdsa-sha2-nistp256"
  private static let sshCurveNameP256 = "nistp256"

  /// NIST P-256 curve group order N in big-endian bytes:
  /// `0xFFFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632551`.
  static let p256GroupOrderBytes: [UInt8] = [
    0xFF, 0xFF, 0xFF, 0xFF, 0x00, 0x00, 0x00, 0x00,
    0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
    0xBC, 0xE6, 0xFA, 0xAD, 0xA7, 0x17, 0x9E, 0x84,
    0xF3, 0xB9, 0xCA, 0xC2, 0xFC, 0x63, 0x25, 0x51,
  ]

  // MARK: - Availability

  /// Returns `true` only when Apple Secure Enclave hardware and the required
  /// Keychain entitlements are genuinely usable by this process.
  ///
  /// Never throws or crashes: returns `false` gracefully on iOS Simulator,
  /// Intel Macs without T2, or unsigned local dev builds lacking Data
  /// Protection Keychain / shared Keychain entitlements.
  static func isHardwareKeySupported() -> Bool {
    #if targetEnvironment(simulator)
      return false
    #else
      guard SecureEnclave.isAvailable else {
        return false
      }
      #if os(iOS)
        guard let accessGroup = TunnSharedKeychain.sharedAccessGroup() else {
          return false
        }
        return probeSecureEnclaveTransientKey(accessGroup: accessGroup)
      #elseif os(macOS)
        guard probeMacOSDataProtectionKeychain() else {
          return false
        }
        return probeSecureEnclaveTransientKey(accessGroup: nil)
      #else
        return false
      #endif
    #endif
  }

  #if !targetEnvironment(simulator)
    private static func probeSecureEnclaveTransientKey(accessGroup: String?) -> Bool {
      var accessControlError: Unmanaged<CFError>?
      guard let accessControl = SecAccessControlCreateWithFlags(
        kCFAllocatorDefault,
        kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
        [.privateKeyUsage],
        &accessControlError
      ) else {
        return false
      }

      var privateKeyAttrs: [String: Any] = [
        kSecAttrIsPermanent as String: false,
        kSecAttrAccessControl as String: accessControl,
      ]
      var attributes: [String: Any] = [
        kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
        kSecAttrKeySizeInBits as String: 256,
        kSecAttrTokenID as String: kSecAttrTokenIDSecureEnclave,
      ]
      #if os(iOS)
        if let group = accessGroup {
          privateKeyAttrs[kSecAttrAccessGroup as String] = group
          attributes[kSecAttrAccessGroup as String] = group
        }
      #elseif os(macOS)
        privateKeyAttrs[kSecUseDataProtectionKeychain as String] = true
        attributes[kSecUseDataProtectionKeychain as String] = true
      #endif
      attributes[kSecPrivateKeyAttrs as String] = privateKeyAttrs

      var cfError: Unmanaged<CFError>?
      let key = SecKeyCreateRandomKey(attributes as CFDictionary, &cfError)
      return key != nil
    }
  #endif

  #if os(macOS)
    /// Verifies that the process has the entitlements required to persist items
    /// in the macOS Data Protection Keychain (required by `kSecAttrTokenIDSecureEnclave`).
    /// Unsigned local builds fail with `errSecMissingEntitlement` (`-34018`).
    private static func probeMacOSDataProtectionKeychain() -> Bool {
      let probeAccount = "probe-\(UUID().uuidString)"
      let base: [String: Any] = [
        kSecClass as String: kSecClassGenericPassword,
        kSecAttrService as String: "sh.tunn.hwkey.dpk-probe",
        kSecAttrAccount as String: probeAccount,
        kSecUseDataProtectionKeychain as String: true,
      ]
      var addQuery = base
      addQuery[kSecValueData as String] = Data([0])
      addQuery[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
      let status = SecItemAdd(addQuery as CFDictionary, nil)
      if status == errSecSuccess {
        SecItemDelete(base as CFDictionary)
        return true
      }
      return false
    }
  #endif

  // MARK: - Key Lifecycle

  /// Generates a new non-exportable NIST P-256 key in Apple Secure Enclave
  /// tagged by `keyId`, replacing any pre-existing key with the same `keyId`.
  static func generateHardwareKey(keyId: String) throws -> HardwareKeyRecord {
    let tag = try applicationTag(for: keyId)
    #if targetEnvironment(simulator)
      throw HardwareKeyStoreError.unsupported(
        "Apple Secure Enclave is not available on Simulator."
      )
    #else
      guard SecureEnclave.isAvailable else {
        throw HardwareKeyStoreError.unsupported(
          "Apple Secure Enclave is not available on this device."
        )
      }
      let accessGroup = try requiredAccessGroup()

      // Clear any stale key with the same keyId before generating a fresh key.
      try deleteKeyWithTag(tag, accessGroup: accessGroup)

      var accessControlError: Unmanaged<CFError>?
      guard let accessControl = SecAccessControlCreateWithFlags(
        kCFAllocatorDefault,
        kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
        [.privateKeyUsage],
        &accessControlError
      ) else {
        throw mapCFError(accessControlError?.takeRetainedValue(), fallback: "Failed to create SecAccessControl.")
      }

      var privateKeyAttrs: [String: Any] = [
        kSecAttrIsPermanent as String: true,
        kSecAttrApplicationTag as String: tag,
        kSecAttrAccessControl as String: accessControl,
      ]
      var attributes: [String: Any] = [
        kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
        kSecAttrKeySizeInBits as String: 256,
        kSecAttrTokenID as String: kSecAttrTokenIDSecureEnclave,
      ]
      #if os(iOS)
        if let group = accessGroup {
          privateKeyAttrs[kSecAttrAccessGroup as String] = group
          attributes[kSecAttrAccessGroup as String] = group
        }
      #elseif os(macOS)
        privateKeyAttrs[kSecUseDataProtectionKeychain as String] = true
        attributes[kSecUseDataProtectionKeychain as String] = true
      #endif
      attributes[kSecPrivateKeyAttrs as String] = privateKeyAttrs

      var cfError: Unmanaged<CFError>?
      guard let privateKey = SecKeyCreateRandomKey(attributes as CFDictionary, &cfError) else {
        throw mapCFError(cfError?.takeRetainedValue(), fallback: "SecKeyCreateRandomKey failed.")
      }

      return try makeRecord(keyId: keyId, privateKey: privateKey)
    #endif
  }

  /// Looks up an existing Secure Enclave key by `keyId` and returns its public
  /// key metadata, or `nil` if no key exists for `keyId`.
  static func getHardwarePublicKey(keyId: String) throws -> HardwareKeyRecord? {
    let tag = try applicationTag(for: keyId)
    let accessGroup = try requiredAccessGroup()
    guard let privateKey = try lookupPrivateKey(tag: tag, accessGroup: accessGroup) else {
      return nil
    }
    return try makeRecord(keyId: keyId, privateKey: privateKey)
  }

  /// Deletes the Secure Enclave key tagged by `keyId`. Idempotent when absent.
  static func deleteHardwareKey(keyId: String) throws {
    let tag = try applicationTag(for: keyId)
    let accessGroup = try requiredAccessGroup()
    try deleteKeyWithTag(tag, accessGroup: accessGroup)
  }

  // MARK: - Signing & ECDH

  /// Hashes `payload` with SHA-256 and signs it in Secure Enclave with NIST
  /// P-256 ECDSA, returning a verified canonical ASN.1 DER X9.62 signature
  /// (`SEQUENCE { INTEGER r, INTEGER s }`) matching `T-124`'s C callback ABI.
  static func signHardwareKey(keyId: String, payload: Data) throws -> Data {
    let tag = try applicationTag(for: keyId)
    let accessGroup = try requiredAccessGroup()
    guard let privateKey = try lookupPrivateKey(tag: tag, accessGroup: accessGroup) else {
      throw HardwareKeyStoreError.keyNotFound(keyId)
    }

    let algorithm: SecKeyAlgorithm = .ecdsaSignatureMessageX962SHA256
    guard SecKeyIsAlgorithmSupported(privateKey, .sign, algorithm) else {
      throw HardwareKeyStoreError.unsupported("ECDSA-P256 SHA-256 signing is not supported by key.")
    }

    var cfError: Unmanaged<CFError>?
    guard let signature = SecKeyCreateSignature(
      privateKey,
      algorithm,
      payload as CFData,
      &cfError
    ) as Data? else {
      throw mapCFError(cfError?.takeRetainedValue(), fallback: "SecKeyCreateSignature failed.")
    }

    return try canonicalizeECDSAP256SignatureDER(signature)
  }

  /// Computes a 32-byte raw NIST P-256 ECDH shared secret in Secure Enclave
  /// against `peerUncompressedPub65` (`0x04 || X(32) || Y(32)`).
  ///
  /// Validates `peerUncompressedPub65` as an on-curve NIST P-256 point before
  /// invoking Secure Enclave.
  static func ecdhHardwareKey(keyId: String, peerUncompressedPub65: Data) throws -> Data {
    let tag = try applicationTag(for: keyId)
    _ = try validateUncompressedP256PublicKey(peerUncompressedPub65)
    let accessGroup = try requiredAccessGroup()
    guard let privateKey = try lookupPrivateKey(tag: tag, accessGroup: accessGroup) else {
      throw HardwareKeyStoreError.keyNotFound(keyId)
    }

    let peerAttrs: [String: Any] = [
      kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
      kSecAttrKeyClass as String: kSecAttrKeyClassPublic,
      kSecAttrKeySizeInBits as String: 256,
    ]
    var peerError: Unmanaged<CFError>?
    guard let peerSecKey = SecKeyCreateWithData(
      peerUncompressedPub65 as CFData,
      peerAttrs as CFDictionary,
      &peerError
    ) else {
      throw HardwareKeyStoreError.invalidPublicKey(
        "Failed to import peer NIST P-256 public key."
      )
    }

    let algorithm: SecKeyAlgorithm = .ecdhKeyExchangeStandard
    guard SecKeyIsAlgorithmSupported(privateKey, .keyExchange, algorithm) else {
      throw HardwareKeyStoreError.unsupported("P-256 ECDH key exchange is not supported by key.")
    }

    var cfError: Unmanaged<CFError>?
    guard let sharedSecret = SecKeyCopyKeyExchangeResult(
      privateKey,
      algorithm,
      peerSecKey,
      [:] as CFDictionary,
      &cfError
    ) as Data? else {
      throw mapCFError(cfError?.takeRetainedValue(), fallback: "SecKeyCopyKeyExchangeResult failed.")
    }

    guard sharedSecret.count == p256SharedSecretByteLength else {
      throw HardwareKeyStoreError.cryptoError(
        "Unexpected P-256 ECDH shared secret length: \(sharedSecret.count)"
      )
    }
    return sharedSecret
  }

  // MARK: - OpenSSH & Signature Encoding Helpers (Pure / Unit-Testable)

  /// Validates `keyId` and returns its unique Keychain `kSecAttrApplicationTag`.
  static func applicationTag(for keyId: String) throws -> Data {
    guard !keyId.isEmpty else {
      throw HardwareKeyStoreError.invalidKeyId("Hardware keyId must not be empty.")
    }
    let utf8 = Data(keyId.utf8)
    guard utf8.count <= maxKeyIdUTF8Bytes else {
      throw HardwareKeyStoreError.invalidKeyId("Hardware keyId exceeds \(maxKeyIdUTF8Bytes) bytes.")
    }
    guard !utf8.contains(0) else {
      throw HardwareKeyStoreError.invalidKeyId("Hardware keyId must not contain NUL bytes.")
    }
    var tag = Data(tagPrefix.utf8)
    tag.append(utf8)
    return tag
  }

  /// Validates a 65-byte uncompressed SEC1 NIST P-256 public key (`0x04 || X || Y`)
  /// using CryptoKit's on-curve check.
  @discardableResult
  static func validateUncompressedP256PublicKey(
    _ raw: Data
  ) throws -> P256.KeyAgreement.PublicKey {
    guard raw.count == p256UncompressedPublicKeyByteLength,
          raw.first == 0x04
    else {
      throw HardwareKeyStoreError.invalidPublicKey(
        "Expected 65-byte uncompressed SEC1 NIST P-256 public key (0x04 || X || Y)."
      )
    }
    do {
      return try P256.KeyAgreement.PublicKey(x963Representation: raw)
    } catch {
      throw HardwareKeyStoreError.invalidPublicKey(
        "Public key point is not on NIST P-256 curve."
      )
    }
  }

  /// Formats a 65-byte uncompressed SEC1 NIST P-256 public key into canonical
  /// OpenSSH `ecdsa-sha2-nistp256 <base64>` and `SHA256:<unpadded-base64>`
  /// fingerprint (matching `golang.org/x/crypto/ssh` and RFC 5656).
  static func formatOpenSSHP256PublicKey(
    uncompressedPub65: Data
  ) throws -> (publicKeyOpenSSH: String, fingerprintSha256: String) {
    _ = try validateUncompressedP256PublicKey(uncompressedPub65)

    var blob = Data()
    blob.reserveCapacity(
      4 + sshKeyTypeECDSAP256.utf8.count
        + 4 + sshCurveNameP256.utf8.count
        + 4 + p256UncompressedPublicKeyByteLength
    )
    appendSSHString(Data(sshKeyTypeECDSAP256.utf8), to: &blob)
    appendSSHString(Data(sshCurveNameP256.utf8), to: &blob)
    appendSSHString(uncompressedPub65, to: &blob)

    let publicKeyOpenSSH = "\(sshKeyTypeECDSAP256) \(blob.base64EncodedString())"
    let digest = Data(SHA256.hash(data: blob))
    let fpB64 = digest.base64EncodedString().replacingOccurrences(of: "=", with: "")
    return (publicKeyOpenSSH, "SHA256:\(fpB64)")
  }

  /// Strictly decodes an ASN.1 DER X9.62 ECDSA-P256 signature
  /// (`SEQUENCE { INTEGER r, INTEGER s }`), rejecting non-canonical DER,
  /// trailing bytes, negative integers, or components outside `0 < r, s < N`.
  /// Returns `(r, s)` as fixed 32-byte big-endian `Data` values.
  static func parseECDSAP256SignatureDER(_ der: Data) throws -> (r: Data, s: Data) {
    let bytes = Array(der)
    guard !bytes.isEmpty, bytes.count <= p256MaxDERSignatureByteLength else {
      throw HardwareKeyStoreError.invalidSignature("Invalid ASN.1 DER signature length: \(bytes.count)")
    }
    var idx = 0
    guard bytes[idx] == 0x30 else {
      throw HardwareKeyStoreError.invalidSignature("Expected ASN.1 SEQUENCE tag (0x30).")
    }
    idx += 1
    let seqLen = try readDERShortLength(bytes, index: &idx)
    guard idx + seqLen == bytes.count else {
      throw HardwareKeyStoreError.invalidSignature("ASN.1 SEQUENCE length does not match input length.")
    }

    let r = try readDERPositiveP256Integer(bytes, index: &idx, end: bytes.count)
    let s = try readDERPositiveP256Integer(bytes, index: &idx, end: bytes.count)
    guard idx == bytes.count else {
      throw HardwareKeyStoreError.invalidSignature("Unexpected trailing bytes in ASN.1 DER signature.")
    }
    return (r, s)
  }

  /// Encodes fixed 32-byte big-endian `(r, s)` into canonical ASN.1 DER X9.62
  /// (`SEQUENCE { INTEGER r, INTEGER s }`), enforcing `0 < r, s < N`.
  static func encodeECDSAP256SignatureDER(r: Data, s: Data) throws -> Data {
    guard r.count == p256CoordinateByteLength, s.count == p256CoordinateByteLength else {
      throw HardwareKeyStoreError.invalidSignature("ECDSA P-256 r and s must each be 32 bytes.")
    }
    guard isValidP256Scalar(Array(r)), isValidP256Scalar(Array(s)) else {
      throw HardwareKeyStoreError.invalidSignature("ECDSA P-256 signature component out of range (0, N).")
    }

    let rEncoded = encodeDERUnsignedInteger(Array(r))
    let sEncoded = encodeDERUnsignedInteger(Array(s))
    let bodyLen = rEncoded.count + sEncoded.count
    guard bodyLen < 0x80 else {
      throw HardwareKeyStoreError.invalidSignature("DER SEQUENCE body unexpectedly exceeded 127 bytes.")
    }

    var out = Data(capacity: 2 + bodyLen)
    out.append(0x30)
    out.append(UInt8(bodyLen))
    out.append(contentsOf: rEncoded)
    out.append(contentsOf: sEncoded)
    return out
  }

  /// Validates and canonicalizes an ASN.1 DER X9.62 ECDSA-P256 signature.
  static func canonicalizeECDSAP256SignatureDER(_ der: Data) throws -> Data {
    let (r, s) = try parseECDSAP256SignatureDER(der)
    return try encodeECDSAP256SignatureDER(r: r, s: s)
  }

  /// Converts an ASN.1 DER X9.62 ECDSA-P256 signature into raw 64-byte
  /// big-endian `r(32) || s(32)` format.
  static func derSignatureToRawRS(_ der: Data) throws -> Data {
    let (r, s) = try parseECDSAP256SignatureDER(der)
    var raw = Data(capacity: p256RawSignatureByteLength)
    raw.append(r)
    raw.append(s)
    return raw
  }

  /// Converts a raw 64-byte big-endian `r(32) || s(32)` ECDSA-P256 signature
  /// into canonical ASN.1 DER X9.62 (`SEQUENCE { INTEGER r, INTEGER s }`).
  static func rawRSToDERSignature(_ raw: Data) throws -> Data {
    guard raw.count == p256RawSignatureByteLength else {
      throw HardwareKeyStoreError.invalidSignature(
        "Expected 64-byte raw ECDSA-P256 signature (r || s), got \(raw.count) bytes."
      )
    }
    let r = Data(raw.prefix(p256CoordinateByteLength))
    let s = Data(raw.suffix(p256CoordinateByteLength))
    return try encodeECDSAP256SignatureDER(r: r, s: s)
  }

  // MARK: - Private Keychain Helpers

  private static func requiredAccessGroup() throws -> String? {
    #if os(iOS)
      guard let group = TunnSharedKeychain.sharedAccessGroup() else {
        throw HardwareKeyStoreError.missingEntitlement
      }
      return group
    #else
      return nil
    #endif
  }

  private static func lookupPrivateKey(tag: Data, accessGroup: String?) throws -> SecKey? {
    var query: [String: Any] = [
      kSecClass as String: kSecClassKey,
      kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
      kSecAttrKeyClass as String: kSecAttrKeyClassPrivate,
      kSecAttrApplicationTag as String: tag,
      kSecReturnRef as String: true,
    ]
    #if os(iOS)
      if let group = accessGroup {
        query[kSecAttrAccessGroup as String] = group
      }
    #elseif os(macOS)
      query[kSecUseDataProtectionKeychain as String] = true
    #endif

    var item: CFTypeRef?
    let status = SecItemCopyMatching(query as CFDictionary, &item)
    if status == errSecItemNotFound {
      return nil
    }
    guard status == errSecSuccess else {
      if status == errSecMissingEntitlement {
        throw HardwareKeyStoreError.missingEntitlement
      }
      throw HardwareKeyStoreError.keychainError(status)
    }
    guard let ref = item, CFGetTypeID(ref) == SecKeyGetTypeID() else {
      throw HardwareKeyStoreError.cryptoError("Keychain returned non-SecKey item for hardware key.")
    }
    return (ref as! SecKey)
  }

  private static func deleteKeyWithTag(_ tag: Data, accessGroup: String?) throws {
    var query: [String: Any] = [
      kSecClass as String: kSecClassKey,
      kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
      kSecAttrKeyClass as String: kSecAttrKeyClassPrivate,
      kSecAttrApplicationTag as String: tag,
    ]
    #if os(iOS)
      if let group = accessGroup {
        query[kSecAttrAccessGroup as String] = group
      }
    #elseif os(macOS)
      query[kSecUseDataProtectionKeychain as String] = true
    #endif

    let status = SecItemDelete(query as CFDictionary)
    if status == errSecSuccess || status == errSecItemNotFound {
      return
    }
    if status == errSecMissingEntitlement {
      throw HardwareKeyStoreError.missingEntitlement
    }
    throw HardwareKeyStoreError.keychainError(status)
  }

  private static func makeRecord(keyId: String, privateKey: SecKey) throws -> HardwareKeyRecord {
    guard let publicKey = SecKeyCopyPublicKey(privateKey) else {
      throw HardwareKeyStoreError.cryptoError("SecKeyCopyPublicKey returned nil.")
    }
    var cfError: Unmanaged<CFError>?
    guard let pubData = SecKeyCopyExternalRepresentation(publicKey, &cfError) as Data? else {
      throw mapCFError(
        cfError?.takeRetainedValue(),
        fallback: "SecKeyCopyExternalRepresentation failed."
      )
    }
    let formatted = try formatOpenSSHP256PublicKey(uncompressedPub65: pubData)
    return HardwareKeyRecord(
      keyId: keyId,
      publicKeyOpenSSH: formatted.publicKeyOpenSSH,
      fingerprintSha256: formatted.fingerprintSha256,
      backing: secureEnclaveBacking,
      publicKeyUncompressed: pubData
    )
  }

  private static func mapCFError(_ error: CFError?, fallback: String) -> HardwareKeyStoreError {
    guard let error = error else {
      return .cryptoError(fallback)
    }
    let nsError = error as Error as NSError
    if nsError.domain == NSOSStatusErrorDomain {
      let status = OSStatus(nsError.code)
      if status == errSecMissingEntitlement {
        return .missingEntitlement
      }
      return .keychainError(status)
    }
    return .cryptoError("\(fallback) (\(nsError.localizedDescription))")
  }

  // MARK: - Private Binary Helpers

  private static func appendSSHString(_ data: Data, to buffer: inout Data) {
    var length = UInt32(data.count).bigEndian
    withUnsafeBytes(of: &length) { buffer.append(contentsOf: $0) }
    buffer.append(data)
  }

  private static func readDERShortLength(_ bytes: [UInt8], index: inout Int) throws -> Int {
    guard index < bytes.count else {
      throw HardwareKeyStoreError.invalidSignature("Truncated ASN.1 DER length.")
    }
    let lenByte = bytes[index]
    index += 1
    // P-256 DER signatures are at most 72 bytes, so canonical DER always uses short-form length (< 0x80).
    guard (lenByte & 0x80) == 0 else {
      throw HardwareKeyStoreError.invalidSignature("Non-canonical long-form ASN.1 DER length.")
    }
    return Int(lenByte)
  }

  private static func readDERPositiveP256Integer(
    _ bytes: [UInt8],
    index: inout Int,
    end: Int
  ) throws -> Data {
    guard index < end, bytes[index] == 0x02 else {
      throw HardwareKeyStoreError.invalidSignature("Expected ASN.1 INTEGER tag (0x02).")
    }
    index += 1
    let len = try readDERShortLength(bytes, index: &index)
    guard len > 0, index + len <= end else {
      throw HardwareKeyStoreError.invalidSignature("Invalid ASN.1 INTEGER length.")
    }
    let slice = Array(bytes[index..<(index + len)])
    index += len

    // Reject negative integers.
    guard (slice[0] & 0x80) == 0 else {
      throw HardwareKeyStoreError.invalidSignature("Negative ASN.1 INTEGER in ECDSA signature.")
    }

    // Enforce minimal DER integer encoding: a leading 0x00 is only valid if
    // length > 1 and the following byte has its high bit (0x80) set.
    let magnitude: ArraySlice<UInt8>
    if slice[0] == 0x00 {
      guard slice.count > 1, (slice[1] & 0x80) != 0 else {
        throw HardwareKeyStoreError.invalidSignature("Non-canonical leading zero in ASN.1 INTEGER.")
      }
      magnitude = slice.dropFirst()
    } else {
      magnitude = slice[...]
    }

    guard magnitude.count <= p256CoordinateByteLength else {
      throw HardwareKeyStoreError.invalidSignature("ASN.1 INTEGER exceeds 32 bytes for NIST P-256.")
    }

    var fixed = [UInt8](repeating: 0, count: p256CoordinateByteLength)
    let offset = p256CoordinateByteLength - magnitude.count
    for (i, b) in magnitude.enumerated() {
      fixed[offset + i] = b
    }

    guard isValidP256Scalar(fixed) else {
      throw HardwareKeyStoreError.invalidSignature("ECDSA P-256 signature component out of range (0, N).")
    }
    return Data(fixed)
  }

  private static func encodeDERUnsignedInteger(_ fixed32: [UInt8]) -> [UInt8] {
    var start = 0
    while start < fixed32.count - 1 && fixed32[start] == 0 {
      start += 1
    }
    let trimmed = Array(fixed32[start...])
    let needsZeroPrefix = (trimmed[0] & 0x80) != 0
    var encoded: [UInt8] = [0x02, UInt8(trimmed.count + (needsZeroPrefix ? 1 : 0))]
    if needsZeroPrefix {
      encoded.append(0x00)
    }
    encoded.append(contentsOf: trimmed)
    return encoded
  }

  /// Checks `0 < x < N` for a 32-byte big-endian unsigned integer `x`.
  private static func isValidP256Scalar(_ bytes: [UInt8]) -> Bool {
    guard bytes.count == p256CoordinateByteLength else {
      return false
    }
    guard bytes.contains(where: { $0 != 0 }) else {
      return false
    }
    for i in 0..<p256CoordinateByteLength {
      if bytes[i] < p256GroupOrderBytes[i] {
        return true
      }
      if bytes[i] > p256GroupOrderBytes[i] {
        return false
      }
    }
    // Equal to N is invalid.
    return false
  }
}
