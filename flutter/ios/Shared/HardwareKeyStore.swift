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
///   with NIST P-256 ECDSA, returning the raw ASN.1 DER X9.62 signature
///   (`SEQUENCE { INTEGER r, INTEGER s }`) produced by Security.framework;
///   strict DER validation and OpenSSH encoding happen in Go (`cmd/libtunn/hwsigner.go`).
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
  static let p256MaxDERSignatureByteLength = 128

  private static let sshKeyTypeECDSAP256 = "ecdsa-sha2-nistp256"
  private static let sshCurveNameP256 = "nistp256"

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
      guard let accessControl = SecAccessControlCreateWithFlags(
        kCFAllocatorDefault,
        kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
        [.privateKeyUsage],
        nil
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

      let key = SecKeyCreateRandomKey(attributes as CFDictionary, nil)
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
  /// P-256 ECDSA, returning the raw ASN.1 DER X9.62 signature
  /// (`SEQUENCE { INTEGER r, INTEGER s }`) matching `T-124`'s C callback ABI.
  /// Strict canonical DER parsing and range validation happen in Go
  /// (`cmd/libtunn/hwsigner.go`).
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

    guard !signature.isEmpty, signature.count <= p256MaxDERSignatureByteLength else {
      throw HardwareKeyStoreError.invalidSignature(
        "Invalid ASN.1 DER signature length: \(signature.count)"
      )
    }
    return signature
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
    guard let peerSecKey = SecKeyCreateWithData(
      peerUncompressedPub65 as CFData,
      peerAttrs as CFDictionary,
      nil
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

  // MARK: - OpenSSH Encoding Helpers (Pure / Unit-Testable)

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
}
