import Foundation

#if os(iOS)
  import Flutter
#elseif os(macOS)
  import FlutterMacOS
#else
  #error("Unsupported platform.")
#endif

/// Pigeon `KeyBridge` host implementation delegating to Apple Secure Enclave
/// via `HardwareKeyStore` on a background queue so Keychain/SEP IPC never
/// stalls the Flutter UI thread.
final class TunnKeyBridge: KeyBridge {
  private let queue = DispatchQueue(
    label: "sh.tunn.keyBridge",
    qos: .userInitiated
  )

  #if os(macOS)
    func register(binaryMessenger: FlutterBinaryMessenger) {
      KeyBridgeSetup.setUp(binaryMessenger: binaryMessenger, api: self)
    }
  #else
    func register(with registry: FlutterPluginRegistry) {
      guard let registrar = registry.registrar(forPlugin: "TunnKeyBridge") else {
        return
      }
      KeyBridgeSetup.setUp(binaryMessenger: registrar.messenger(), api: self)
    }
  #endif

  func isHardwareKeySupported() async throws -> Bool {
    await withCheckedContinuation { continuation in
      queue.async {
        continuation.resume(returning: HardwareKeyStore.isHardwareKeySupported())
      }
    }
  }

  func generateHardwareKey(keyId: String) async throws -> HardwareKeyInfo {
    try await runThrowing {
      let record = try HardwareKeyStore.generateHardwareKey(keyId: keyId)
      return Self.toBridgeInfo(record)
    }
  }

  func getHardwarePublicKey(keyId: String) async throws -> HardwareKeyInfo? {
    try await runThrowing {
      guard let record = try HardwareKeyStore.getHardwarePublicKey(keyId: keyId) else {
        return nil
      }
      return Self.toBridgeInfo(record)
    }
  }

  func signHardwareKey(
    keyId: String,
    payload: FlutterStandardTypedData
  ) async throws -> FlutterStandardTypedData {
    let payloadData = payload.data
    let sig = try await runThrowing {
      try HardwareKeyStore.signHardwareKey(keyId: keyId, payload: payloadData)
    }
    return FlutterStandardTypedData(bytes: sig)
  }

  func ecdhHardwareKey(
    keyId: String,
    peerUncompressedPub65: FlutterStandardTypedData
  ) async throws -> FlutterStandardTypedData {
    let peerData = peerUncompressedPub65.data
    let secret = try await runThrowing {
      try HardwareKeyStore.ecdhHardwareKey(
        keyId: keyId,
        peerUncompressedPub65: peerData
      )
    }
    return FlutterStandardTypedData(bytes: secret)
  }

  func deleteHardwareKey(keyId: String) async throws {
    try await runThrowing {
      try HardwareKeyStore.deleteHardwareKey(keyId: keyId)
    }
  }

  private func runThrowing<T: Sendable>(
    _ work: @escaping @Sendable () throws -> T
  ) async throws -> T {
    try await withCheckedThrowingContinuation { continuation in
      queue.async {
        do {
          continuation.resume(returning: try work())
        } catch let error as HardwareKeyStoreError {
          continuation.resume(
            throwing: KeyBridgeError(
              code: error.code,
              message: error.errorMessage,
              details: nil
            )
          )
        } catch {
          continuation.resume(
            throwing: KeyBridgeError(
              code: "hardware_key_error",
              message: error.localizedDescription,
              details: nil
            )
          )
        }
      }
    }
  }

  private static func toBridgeInfo(_ record: HardwareKeyRecord) -> HardwareKeyInfo {
    HardwareKeyInfo(
      keyId: record.keyId,
      publicKeyOpenSSH: record.publicKeyOpenSSH,
      fingerprintSha256: record.fingerprintSha256,
      backing: record.backing
    )
  }
}
