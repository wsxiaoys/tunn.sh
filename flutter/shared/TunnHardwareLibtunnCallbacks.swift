import Darwin
import Foundation

/// C callback function pointer matching `cmd/libtunn/export.go`
/// `tunn_hardware_sign_fn`.
typealias TunnHardwareSignCFunction = @convention(c) (
  UnsafePointer<CChar>?,
  UnsafePointer<UInt8>?,
  size_t,
  UnsafeMutablePointer<UInt8>?,
  size_t,
  UnsafeMutablePointer<size_t>?
) -> Int32

/// C callback function pointer matching `cmd/libtunn/export.go`
/// `tunn_hardware_ecdh_fn`.
typealias TunnHardwareECDHCFunction = @convention(c) (
  UnsafePointer<CChar>?,
  UnsafePointer<UInt8>?,
  size_t,
  UnsafeMutablePointer<UInt8>?,
  size_t,
  UnsafeMutablePointer<size_t>?
) -> Int32

#if os(iOS)
  @_silgen_name("tunn_set_hardware_signer_callback")
  private func _tunn_set_hardware_signer_callback(_ fn: TunnHardwareSignCFunction?)

  @_silgen_name("tunn_set_hardware_ecdh_callback")
  private func _tunn_set_hardware_ecdh_callback(_ fn: TunnHardwareECDHCFunction?)
#endif

/// Registers Swift `@convention(c)` hardware signing and P-256 ECDH callbacks
/// with `libtunn` (`tunn_set_hardware_signer_callback` /
/// `tunn_set_hardware_ecdh_callback` from T-124) across iOS (`Runner`,
/// `PacketTunnel`) and macOS (`Runner`).
///
/// - On iOS, `libtunn.a` (`TunnDial.xcframework`) is statically linked into
///   both `Runner` and `PacketTunnel`, so registration calls the C symbols
///   directly.
/// - On macOS, `libtunn.dylib` is side-loaded dynamically at runtime via
///   `dlopen` (matching `flutter/lib/core/native/tunn_dylib_loader.dart`), so
///   registration resolves the symbols via `dlsym` and degrades gracefully if
///   `libtunn.dylib` is not bundled in a local dev build.
enum TunnHardwareLibtunnCallbacks {
  typealias SignHandler = (String, Data) throws -> Data
  typealias ECDHHandler = (String, Data) throws -> Data

  private static let handlerLock = NSLock()
  private static var _signHandler: SignHandler = { keyId, payload in
    try HardwareKeyStore.signHardwareKey(keyId: keyId, payload: payload)
  }
  private static var _ecdhHandler: ECDHHandler = { keyId, peerPub in
    try HardwareKeyStore.ecdhHardwareKey(keyId: keyId, peerUncompressedPub65: peerPub)
  }

  /// Test seam: overrides the signing handler invoked by `signTrampoline`.
  static var signHandler: SignHandler {
    get {
      handlerLock.lock()
      defer { handlerLock.unlock() }
      return _signHandler
    }
    set {
      handlerLock.lock()
      _signHandler = newValue
      handlerLock.unlock()
    }
  }

  /// Test seam: overrides the ECDH handler invoked by `ecdhTrampoline`.
  static var ecdhHandler: ECDHHandler {
    get {
      handlerLock.lock()
      defer { handlerLock.unlock() }
      return _ecdhHandler
    }
    set {
      handlerLock.lock()
      _ecdhHandler = newValue
      handlerLock.unlock()
    }
  }

  /// Restores production `HardwareKeyStore` handlers.
  static func resetHandlersForTesting() {
    handlerLock.lock()
    _signHandler = { keyId, payload in
      try HardwareKeyStore.signHardwareKey(keyId: keyId, payload: payload)
    }
    _ecdhHandler = { keyId, peerPub in
      try HardwareKeyStore.ecdhHardwareKey(keyId: keyId, peerUncompressedPub65: peerPub)
    }
    handlerLock.unlock()
  }

  /// `@convention(c)` trampoline passed to `tunn_set_hardware_signer_callback`.
  /// Invoked synchronously from arbitrary Go OS threads.
  static let signTrampoline: TunnHardwareSignCFunction = {
    keyIDPtr, payloadPtr, payloadLen, outSigPtr, outSigCap, outSigLenPtr in
    outSigLenPtr?.pointee = 0
    guard let keyIDPtr = keyIDPtr,
          let outSigPtr = outSigPtr,
          let outSigLenPtr = outSigLenPtr,
          outSigCap > 0
    else {
      return -1
    }

    let keyId = String(cString: keyIDPtr)
    guard !keyId.isEmpty else {
      return -1
    }

    let payload: Data
    if payloadLen == 0 {
      payload = Data()
    } else if let payloadPtr = payloadPtr, let count = Int(exactly: payloadLen), count > 0 {
      payload = Data(bytes: payloadPtr, count: count)
    } else {
      return -1
    }

    do {
      let rawSig = try signHandler(keyId, payload)
      let canonicalDER = try HardwareKeyStore.canonicalizeECDSAP256SignatureDER(rawSig)
      guard !canonicalDER.isEmpty, size_t(canonicalDER.count) <= outSigCap else {
        return -1
      }
      canonicalDER.withUnsafeBytes { src in
        if let base = src.baseAddress {
          memcpy(outSigPtr, base, canonicalDER.count)
        }
      }
      outSigLenPtr.pointee = size_t(canonicalDER.count)
      return 0
    } catch {
      outSigLenPtr.pointee = 0
      return -1
    }
  }

  /// `@convention(c)` trampoline passed to `tunn_set_hardware_ecdh_callback`.
  /// Invoked synchronously from arbitrary Go OS threads.
  static let ecdhTrampoline: TunnHardwareECDHCFunction = {
    keyIDPtr, peerPubPtr, peerPubLen, outSecretPtr, outSecretCap, outSecretLenPtr in
    outSecretLenPtr?.pointee = 0
    guard let keyIDPtr = keyIDPtr,
          let peerPubPtr = peerPubPtr,
          peerPubLen == size_t(HardwareKeyStore.p256UncompressedPublicKeyByteLength),
          let outSecretPtr = outSecretPtr,
          outSecretCap >= size_t(HardwareKeyStore.p256SharedSecretByteLength),
          let outSecretLenPtr = outSecretLenPtr
    else {
      return -1
    }

    let keyId = String(cString: keyIDPtr)
    guard !keyId.isEmpty else {
      return -1
    }
    let peerPub = Data(bytes: peerPubPtr, count: Int(peerPubLen))

    do {
      var shared = try ecdhHandler(keyId, peerPub)
      defer {
        if !shared.isEmpty {
          shared.resetBytes(in: 0..<shared.count)
        }
      }
      guard shared.count == HardwareKeyStore.p256SharedSecretByteLength else {
        return -1
      }
      shared.withUnsafeBytes { src in
        if let base = src.baseAddress {
          memcpy(outSecretPtr, base, HardwareKeyStore.p256SharedSecretByteLength)
        }
      }
      outSecretLenPtr.pointee = size_t(HardwareKeyStore.p256SharedSecretByteLength)
      return 0
    } catch {
      outSecretLenPtr.pointee = 0
      return -1
    }
  }

  #if os(macOS)
    private typealias SetSignerCallbackFn = @convention(c) (TunnHardwareSignCFunction?) -> Void
    private typealias SetECDHCallbackFn = @convention(c) (TunnHardwareECDHCFunction?) -> Void

    private static let dylibLock = NSLock()
    /// Retained handle to `libtunn.dylib` (Go c-shared runtimes must never be `dlclose`d).
    private static var loadedDylibHandle: UnsafeMutableRawPointer?
  #endif

  /// Registers both `tunn_set_hardware_signer_callback` and
  /// `tunn_set_hardware_ecdh_callback` with `libtunn`.
  ///
  /// Safe to call multiple times (idempotent). Returns `true` if `libtunn`
  /// symbols were resolved and registered.
  @discardableResult
  static func register(dylibPath: String? = nil) -> Bool {
    #if os(iOS)
      _ = dylibPath
      _tunn_set_hardware_signer_callback(signTrampoline)
      _tunn_set_hardware_ecdh_callback(ecdhTrampoline)
      return true
    #elseif os(macOS)
      return applyMacOSCallbacks(
        signer: signTrampoline,
        ecdh: ecdhTrampoline,
        explicitPath: dylibPath
      )
    #else
      return false
    #endif
  }

  /// Clears both native callbacks from `libtunn` (primarily for tests).
  @discardableResult
  static func unregister(dylibPath: String? = nil) -> Bool {
    #if os(iOS)
      _ = dylibPath
      _tunn_set_hardware_signer_callback(nil)
      _tunn_set_hardware_ecdh_callback(nil)
      return true
    #elseif os(macOS)
      return applyMacOSCallbacks(
        signer: nil,
        ecdh: nil,
        explicitPath: dylibPath
      )
    #else
      return false
    #endif
  }

  #if os(macOS)
    private static func applyMacOSCallbacks(
      signer: TunnHardwareSignCFunction?,
      ecdh: TunnHardwareECDHCFunction?,
      explicitPath: String?
    ) -> Bool {
      guard let (setSigner, setECDH) = resolveMacOSCallbackSetters(explicitPath: explicitPath) else {
        return false
      }
      setSigner(signer)
      setECDH(ecdh)
      return true
    }

    private static func resolveMacOSCallbackSetters(
      explicitPath: String?
    ) -> (SetSignerCallbackFn, SetECDHCallbackFn)? {
      dylibLock.lock()
      defer { dylibLock.unlock() }

      if let explicit = explicitPath, !explicit.isEmpty {
        if let handle = dlopen(explicit, RTLD_NOW | RTLD_LOCAL),
           let pair = lookupSetters(in: handle)
        {
          if loadedDylibHandle == nil {
            loadedDylibHandle = handle
          }
          return pair
        }
        return nil
      }

      if let cached = loadedDylibHandle, let pair = lookupSetters(in: cached) {
        return pair
      }

      // Check already-loaded images first (e.g. if Dart already opened libtunn.dylib).
      if let pair = lookupSetters(in: UnsafeMutableRawPointer(bitPattern: -2)) { // RTLD_DEFAULT
        return pair
      }

      for path in candidateMacOSDylibPaths() {
        if let handle = dlopen(path, RTLD_NOW | RTLD_LOCAL) {
          if let pair = lookupSetters(in: handle) {
            loadedDylibHandle = handle
            return pair
          }
        }
      }
      return nil
    }

    private static func lookupSetters(
      in handle: UnsafeMutableRawPointer?
    ) -> (SetSignerCallbackFn, SetECDHCallbackFn)? {
      guard let signerSym = dlsym(handle, "tunn_set_hardware_signer_callback"),
            let ecdhSym = dlsym(handle, "tunn_set_hardware_ecdh_callback")
      else {
        return nil
      }
      let setSigner = unsafeBitCast(signerSym, to: SetSignerCallbackFn.self)
      let setECDH = unsafeBitCast(ecdhSym, to: SetECDHCallbackFn.self)
      return (setSigner, setECDH)
    }

    static func candidateMacOSDylibPaths(
      environment: [String: String] = ProcessInfo.processInfo.environment
    ) -> [String] {
      var paths: [String] = []
      if let envPath = environment["TUNN_DIAL_LIB"], !envPath.isEmpty {
        paths.append(envPath)
      }
      if let frameworksURL = Bundle.main.privateFrameworksURL {
        let frameworksPath = frameworksURL.appendingPathComponent("libtunn.dylib").path
        if !paths.contains(frameworksPath) {
          paths.append(frameworksPath)
        }
      }
      if let execURL = Bundle.main.executableURL {
        let rel = execURL
          .deletingLastPathComponent()
          .appendingPathComponent("../Frameworks/libtunn.dylib")
          .standardizedFileURL
          .path
        if !paths.contains(rel) {
          paths.append(rel)
        }
      }
      if !paths.contains("@rpath/libtunn.dylib") {
        paths.append("@rpath/libtunn.dylib")
      }
      let cwdPath = URL(fileURLWithPath: FileManager.default.currentDirectoryPath)
        .appendingPathComponent("macos/Frameworks/libtunn.dylib")
        .path
      if !paths.contains(cwdPath) {
        paths.append(cwdPath)
      }
      return paths
    }
  #endif
}
