import CryptoKit
import Darwin
import Foundation
import Testing
@testable import tunn_sh

struct HardwareKeyStoreTests {
  private struct P256Vectors: Decodable {
    let version: Int
    let dekInfo: String
    let identities: Identities
    let dekWrapP256: [DEKWrapVector]
    let agentsEnvelope: AgentsBlobSection
  }

  private struct Identities: Decodable {
    let host: HostIdentity
    let recipientP256: P256Identity
    let otherRecipientP256: P256Identity
  }

  private struct HostIdentity: Decodable {
    let seed: String
    let ed25519Pub: String
    let sshPub: String
  }

  private struct P256Identity: Decodable {
    let privScalar: String
    let pubUncompressed: String
    let sshPub: String
    let fingerprint: String
  }

  private struct DEKWrapVector: Decodable {
    let name: String
    let dek: String
    let ephPubUncompressed: String
    let recipPubUncompressed: String
    let sharedSecret: String
    let wrappedDekHex: String
    let wrappedDekB64: String
  }

  private struct AgentsBlobSection: Decodable {
    let valid: [ValidAgentsBlobVector]
  }

  private struct ValidAgentsBlobVector: Decodable {
    let name: String
    let roomId: String
    let plaintext: String
    let ct: String
    let sig: String
    let keys: [String: String]
  }

  private func repoRootURL() -> URL {
    URL(fileURLWithPath: #filePath)
      .deletingLastPathComponent() // RunnerTests
      .deletingLastPathComponent() // macos
      .deletingLastPathComponent() // flutter
      .deletingLastPathComponent() // repo root
  }

  private func loadP256Vectors() throws -> P256Vectors {
    let url = repoRootURL().appendingPathComponent("testdata/envelopes/p256_vectors.json")
    let data = try Data(contentsOf: url)
    let decoder = JSONDecoder()
    decoder.keyDecodingStrategy = .convertFromSnakeCase
    return try decoder.decode(P256Vectors.self, from: data)
  }

  private func hexDecode(_ hex: String) -> Data? {
    let utf8 = Array(hex.utf8)
    guard utf8.count % 2 == 0 else { return nil }
    var out = Data(capacity: utf8.count / 2)
    var i = 0
    while i < utf8.count {
      guard let hi = hexNibble(utf8[i]), let lo = hexNibble(utf8[i + 1]) else { return nil }
      out.append((hi << 4) | lo)
      i += 2
    }
    return out
  }

  private func hexNibble(_ byte: UInt8) -> UInt8? {
    switch byte {
    case 0x30...0x39: return byte - 0x30
    case 0x61...0x66: return byte - 0x61 + 10
    case 0x41...0x46: return byte - 0x41 + 10
    default: return nil
    }
  }

  @Test func openSSHP256PublicKeyEncodingMatchesGoldenVectors() throws {
    let vectors = try loadP256Vectors()
    for identity in [vectors.identities.recipientP256, vectors.identities.otherRecipientP256] {
      let pub65 = try #require(hexDecode(identity.pubUncompressed))
      let formatted = try HardwareKeyStore.formatOpenSSHP256PublicKey(uncompressedPub65: pub65)
      #expect(formatted.publicKeyOpenSSH == identity.sshPub)
      #expect(formatted.fingerprintSha256 == identity.fingerprint)
    }

    // Off-curve and malformed points fail closed.
    #expect(throws: HardwareKeyStoreError.self) {
      _ = try HardwareKeyStore.formatOpenSSHP256PublicKey(
        uncompressedPub65: Data([0x04] + [UInt8](repeating: 0, count: 64))
      )
    }
    #expect(throws: HardwareKeyStoreError.self) {
      _ = try HardwareKeyStore.formatOpenSSHP256PublicKey(
        uncompressedPub65: Data([0x02] + [UInt8](repeating: 1, count: 32))
      )
    }
  }

  @Test func derSignatureCanonicalizationAndRoundTrip() throws {
    let key = P256.Signing.PrivateKey()
    let message = Data("macos-hwkey-sign-test".utf8)
    for _ in 0..<8 {
      let sig = try key.signature(for: message)
      let canonical = try HardwareKeyStore.canonicalizeECDSAP256SignatureDER(sig.derRepresentation)
      #expect(canonical == sig.derRepresentation)

      let verified = try P256.Signing.ECDSASignature(derRepresentation: canonical)
      #expect(key.publicKey.isValidSignature(verified, for: message))
    }

    // High-bit r (needs 0x00 prefix in DER) + leading-zero s (strips leading zeros in DER).
    var highBitR = [UInt8](repeating: 0x11, count: 32)
    highBitR[0] = 0x8F
    var leadingZeroS = [UInt8](repeating: 0x22, count: 32)
    leadingZeroS[0] = 0x00
    leadingZeroS[1] = 0x00
    leadingZeroS[2] = 0x7A

    let der = try HardwareKeyStore.encodeECDSAP256SignatureDER(
      r: Data(highBitR),
      s: Data(leadingZeroS)
    )
    let (r, s) = try HardwareKeyStore.parseECDSAP256SignatureDER(der)
    #expect(r == Data(highBitR))
    #expect(s == Data(leadingZeroS))

    // Reject non-canonical / malformed / out-of-range DER.
    #expect(throws: HardwareKeyStoreError.self) {
      _ = try HardwareKeyStore.parseECDSAP256SignatureDER(Data([0x30, 0x07, 0x02, 0x02, 0x00, 0x7F, 0x02, 0x01, 0x01]))
    }
    #expect(throws: HardwareKeyStoreError.self) {
      _ = try HardwareKeyStore.parseECDSAP256SignatureDER(Data([0x30, 0x06, 0x02, 0x01, 0x80, 0x02, 0x01, 0x01]))
    }
    #expect(throws: HardwareKeyStoreError.self) {
      let order = Data(HardwareKeyStore.p256GroupOrderBytes)
      let one = Data([UInt8](repeating: 0, count: 31) + [1])
      _ = try HardwareKeyStore.encodeECDSAP256SignatureDER(r: order, s: one)
    }
  }

  @Test func keyIdValidationAndAvailabilityProbeDoNotCrash() throws {
    #expect(throws: HardwareKeyStoreError.self) {
      _ = try HardwareKeyStore.applicationTag(for: "")
    }
    #expect(throws: HardwareKeyStoreError.self) {
      _ = try HardwareKeyStore.applicationTag(for: "bad\0id")
    }

    // Availability probe must never crash on unsigned dev builds or Intel Macs.
    let supported = HardwareKeyStore.isHardwareKeySupported()
    if supported {
      // On an entitled Apple Silicon Mac, exercise full Secure Enclave lifecycle!
      let testKeyId = "t125-xctest-\(UUID().uuidString)"
      defer { try? HardwareKeyStore.deleteHardwareKey(keyId: testKeyId) }

      let created = try HardwareKeyStore.generateHardwareKey(keyId: testKeyId)
      #expect(created.keyId == testKeyId)
      #expect(created.backing == HardwareKeyStore.secureEnclaveBacking)
      #expect(created.publicKeyOpenSSH.hasPrefix("ecdsa-sha2-nistp256 "))
      #expect(created.fingerprintSha256.hasPrefix("SHA256:"))

      let fetched = try #require(try HardwareKeyStore.getHardwarePublicKey(keyId: testKeyId))
      #expect(fetched == created)

      let payload = Data("secure-enclave-roundtrip".utf8)
      let derSig = try HardwareKeyStore.signHardwareKey(keyId: testKeyId, payload: payload)
      let pubSignKey = try P256.Signing.PublicKey(x963Representation: created.publicKeyUncompressed)
      let parsedSig = try P256.Signing.ECDSASignature(derRepresentation: derSig)
      #expect(pubSignKey.isValidSignature(parsedSig, for: payload))

      let peerPriv = P256.KeyAgreement.PrivateKey()
      let seShared = try HardwareKeyStore.ecdhHardwareKey(
        keyId: testKeyId,
        peerUncompressedPub65: peerPriv.publicKey.x963Representation
      )
      let pubAgreeKey = try P256.KeyAgreement.PublicKey(x963Representation: created.publicKeyUncompressed)
      let expectedShared = try peerPriv.sharedSecretFromKeyAgreement(with: pubAgreeKey)
        .withUnsafeBytes { Data($0) }
      #expect(seShared == expectedShared)

      try HardwareKeyStore.deleteHardwareKey(keyId: testKeyId)
      #expect(try HardwareKeyStore.getHardwarePublicKey(keyId: testKeyId) == nil)
    }
  }

  @Test func libtunnDylibHardwareECDHCallbackOpensT123AgentsBlob() throws {
    defer { TunnHardwareLibtunnCallbacks.resetHandlersForTesting() }

    let vectors = try loadP256Vectors()
    let privBytes = try #require(hexDecode(vectors.identities.recipientP256.privScalar))
    let privKey = try P256.KeyAgreement.PrivateKey(rawRepresentation: privBytes)

    // Verify trampoline directly regardless of whether libtunn.dylib was built.
    var ecdhCalls = 0
    TunnHardwareLibtunnCallbacks.ecdhHandler = { keyId, peerPub in
      #expect(keyId == "macos-test-hw-key")
      ecdhCalls += 1
      let peer = try P256.KeyAgreement.PublicKey(x963Representation: peerPub)
      return try privKey.sharedSecretFromKeyAgreement(with: peer).withUnsafeBytes { Data($0) }
    }

    let wrapVec = vectors.dekWrapP256[0]
    let ephPub = try #require(hexDecode(wrapVec.ephPubUncompressed))
    let expectedSecret = try #require(hexDecode(wrapVec.sharedSecret))
    var outSecret = [UInt8](repeating: 0, count: 32)
    var outSecretLen: size_t = 0
    let rc: Int32 = "macos-test-hw-key".withCString { cKey in
      ephPub.withUnsafeBytes { pBuf in
        outSecret.withUnsafeMutableBufferPointer { oBuf in
          TunnHardwareLibtunnCallbacks.ecdhTrampoline(
            cKey,
            pBuf.bindMemory(to: UInt8.self).baseAddress,
            size_t(ephPub.count),
            oBuf.baseAddress,
            size_t(oBuf.count),
            &outSecretLen
          )
        }
      }
    }
    #expect(rc == 0)
    #expect(outSecretLen == 32)
    #expect(Data(outSecret) == expectedSecret)
    #expect(ecdhCalls == 1)

    // If flutter/macos/Frameworks/libtunn.dylib is built (as in CI and `make dial-lib`),
    // verify real Go libtunn invokes our Swift @convention(c) callback end-to-end!
    let dylibURL = repoRootURL().appendingPathComponent("flutter/macos/Frameworks/libtunn.dylib")
    guard FileManager.default.fileExists(atPath: dylibURL.path) else {
      return
    }
    #expect(TunnHardwareLibtunnCallbacks.register(dylibPath: dylibURL.path))
    defer { _ = TunnHardwareLibtunnCallbacks.unregister(dylibPath: dylibURL.path) }

    typealias OpenAgentsBlobFn = @convention(c) (
      UnsafePointer<CChar>?,
      UnsafePointer<CChar>?,
      UnsafePointer<CChar>?,
      UnsafePointer<CChar>?
    ) -> UnsafeMutablePointer<CChar>?
    typealias DialFreeFn = @convention(c) (UnsafeMutablePointer<CChar>?) -> Void

    // register() opens libtunn.dylib with RTLD_GLOBAL so RTLD_DEFAULT resolves
    // the exact same loaded image without loading a second copy.
    let rtldDefault = UnsafeMutableRawPointer(bitPattern: -2)
    let openSym = try #require(dlsym(rtldDefault, "tunn_open_room_agents_blob"))
    let freeSym = try #require(dlsym(rtldDefault, "tunn_dial_free"))
    let openFn = unsafeBitCast(openSym, to: OpenAgentsBlobFn.self)
    let freeFn = unsafeBitCast(freeSym, to: DialFreeFn.self)

    let blobVec = vectors.agentsEnvelope.valid[0]
    let blobJSONObj: [String: Any] = [
      "ct": blobVec.ct,
      "sig": blobVec.sig,
      "keys": blobVec.keys,
    ]
    let blobJSON = String(
      data: try JSONSerialization.data(withJSONObject: blobJSONObj),
      encoding: .utf8
    )!
    let hwSpecObj: [String: String] = [
      "hw_key_id": "macos-test-hw-key",
      "hw_public_key_openssh": vectors.identities.recipientP256.sshPub,
    ]
    let hwSpecJSON = String(
      data: try JSONSerialization.data(withJSONObject: hwSpecObj),
      encoding: .utf8
    )!

    ecdhCalls = 0
    let replyPtr = blobJSON.withCString { cBlob in
      blobVec.roomId.withCString { cRoom in
        vectors.identities.host.sshPub.withCString { cHost in
          hwSpecJSON.withCString { cSpec in
            openFn(cBlob, cRoom, cHost, cSpec)
          }
        }
      }
    }
    let unwrappedPtr = try #require(replyPtr)
    defer { freeFn(unwrappedPtr) }
    let reply = String(cString: unwrappedPtr)
    let replyDict = try #require(
      try JSONSerialization.jsonObject(with: Data(reply.utf8)) as? [String: Any]
    )
    #expect(replyDict["ok"] as? Bool == true)
    let agents = try #require(replyDict["agents"] as? [[String: Any]])
    #expect(!agents.isEmpty)
    #expect(ecdhCalls == 1)
  }

  @Test func macOSDylibCandidatesMatchDartDylibLoaderOrder() {
    let customPath = "/tmp/custom/libtunn.dylib"
    let execURL = URL(fileURLWithPath: "/Applications/tunn.sh.app/Contents/MacOS/tunn.sh")
    let frameworksURL = URL(fileURLWithPath: "/Applications/tunn.sh.app/Contents/Frameworks")
    let cwd = "/tmp/workspace/flutter"

    // Order must match flutter/lib/core/native/tunn_dylib_loader.dart:
    // TUNN_DIAL_LIB -> @rpath/libtunn.dylib -> ../Frameworks/libtunn.dylib -> cwd/macos/Frameworks/libtunn.dylib
    let withEnv = TunnHardwareLibtunnCallbacks.candidateMacOSDylibPaths(
      environment: ["TUNN_DIAL_LIB": customPath],
      executableURL: execURL,
      privateFrameworksURL: frameworksURL,
      currentDirectoryPath: cwd
    )
    #expect(withEnv == [
      customPath,
      "@rpath/libtunn.dylib",
      "/Applications/tunn.sh.app/Contents/Frameworks/libtunn.dylib",
      "/tmp/workspace/flutter/macos/Frameworks/libtunn.dylib",
    ])

    let withEmptyEnv = TunnHardwareLibtunnCallbacks.candidateMacOSDylibPaths(
      environment: ["TUNN_DIAL_LIB": ""],
      executableURL: execURL,
      privateFrameworksURL: frameworksURL,
      currentDirectoryPath: cwd
    )
    #expect(withEmptyEnv == [
      "@rpath/libtunn.dylib",
      "/Applications/tunn.sh.app/Contents/Frameworks/libtunn.dylib",
      "/tmp/workspace/flutter/macos/Frameworks/libtunn.dylib",
    ])

    let withDuplicateEnv = TunnHardwareLibtunnCallbacks.candidateMacOSDylibPaths(
      environment: ["TUNN_DIAL_LIB": "@rpath/libtunn.dylib"],
      executableURL: execURL,
      privateFrameworksURL: frameworksURL,
      currentDirectoryPath: cwd
    )
    #expect(withDuplicateEnv.first == "@rpath/libtunn.dylib")
    #expect(withDuplicateEnv.filter { $0 == "@rpath/libtunn.dylib" }.count == 1)
  }

  @Test func signTrampolineHandlesOutOfRangeSizeTWithoutTrapping() throws {
    defer { TunnHardwareLibtunnCallbacks.resetHandlersForTesting() }

    let key = P256.Signing.PrivateKey()
    let message = Data("size-t-bounds-test".utf8)
    let expectedDER = try key.signature(for: message).derRepresentation

    var signCalls = 0
    TunnHardwareLibtunnCallbacks.signHandler = { _, _ in
      signCalls += 1
      return expectedDER
    }

    var dummyPayload: UInt8 = 0x42
    var outSig = [UInt8](repeating: 0, count: 128)
    var outSigLen: size_t = 99

    // C unsigned size_t > Int.max arrives as negative Darwin.size_t (e.g. bitPattern: UInt.max);
    // must return -1 cleanly rather than trapping in Data(bytes:count:).
    let overflowSizeT = size_t(bitPattern: UInt.max)
    let overflowRC: Int32 = "bounds-key".withCString { cKey in
      withUnsafePointer(to: &dummyPayload) { pPtr in
        outSig.withUnsafeMutableBufferPointer { oBuf in
          TunnHardwareLibtunnCallbacks.signTrampoline(
            cKey,
            pPtr,
            overflowSizeT,
            oBuf.baseAddress,
            size_t(oBuf.count),
            &outSigLen
          )
        }
      }
    }
    #expect(overflowRC == -1)
    #expect(outSigLen == 0)
    #expect(signCalls == 0)

    // Negative/overflow outSigCap must also fail closed without invoking signHandler.
    outSigLen = 99
    let overflowCapRC: Int32 = "bounds-key".withCString { cKey in
      message.withUnsafeBytes { pBuf in
        outSig.withUnsafeMutableBufferPointer { oBuf in
          TunnHardwareLibtunnCallbacks.signTrampoline(
            cKey,
            pBuf.bindMemory(to: UInt8.self).baseAddress,
            size_t(message.count),
            oBuf.baseAddress,
            overflowSizeT,
            &outSigLen
          )
        }
      }
    }
    #expect(overflowCapRC == -1)
    #expect(outSigLen == 0)
    #expect(signCalls == 0)

    // outSigCap == size_t.max must not trap when comparing capacity against DER length.
    outSigLen = 0
    let largeCapRC: Int32 = "bounds-key".withCString { cKey in
      message.withUnsafeBytes { pBuf in
        outSig.withUnsafeMutableBufferPointer { oBuf in
          TunnHardwareLibtunnCallbacks.signTrampoline(
            cKey,
            pBuf.bindMemory(to: UInt8.self).baseAddress,
            size_t(message.count),
            oBuf.baseAddress,
            size_t.max,
            &outSigLen
          )
        }
      }
    }
    #expect(largeCapRC == 0)
    #expect(outSigLen == size_t(expectedDER.count))
    #expect(Data(outSig.prefix(Int(outSigLen))) == expectedDER)
    #expect(signCalls == 1)
  }
}
