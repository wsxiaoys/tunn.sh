import CryptoKit
import Foundation

private let alertDomainPrefix = "tunn-alert-v1:"
private let alertDismissDomainPrefix = "tunn-alert-dismiss-v1:"
private let maxAlertIDBytes = 64
private let alertDEKInfo = Data("tunn-alert-dek-v1".utf8)
private let alertDEKP256Info = Data("tunn-alert-dek-p256-v1".utf8)
private let wrappedDEKByteLength = 32 + 12 + 32 + 16 // 92 bytes: ephPub(32) || nonce(12) || dek(32) || tag(16)
private let p256WrappedDEKByteLength = 65 + 12 + 32 + 16 // 125 bytes: ephPub(65) || nonce(12) || dek(32) || tag(16)

/// Abstraction over a recipient NIST P-256 ECDH decryptor (Secure Enclave in
/// production, or deterministic software P-256 key in golden-vector tests).
struct P256AlertDecryptor {
  /// Recipient's 65-byte uncompressed SEC1 P-256 public key (`0x04 || X || Y`).
  let recipientPublicKeyUncompressed: Data
  /// Computes the 32-byte raw P-256 ECDH shared secret (X coordinate) against a
  /// validated 65-byte uncompressed ephemeral public key.
  let ecdh: (Data) throws -> Data
}

/// Default production P-256 decryptor backed by Apple Secure Enclave via
/// `HardwareKeyStore`.
func hardwareP256AlertDecryptor(keyID: String) -> P256AlertDecryptor? {
  guard let record = try? HardwareKeyStore.getHardwarePublicKey(keyId: keyID) else {
    return nil
  }
  return P256AlertDecryptor(
    recipientPublicKeyUncompressed: record.publicKeyUncompressed,
    ecdh: { ephPub in
      try HardwareKeyStore.ecdhHardwareKey(
        keyId: keyID,
        peerUncompressedPub65: ephPub
      )
    }
  )
}

/// Unwraps a 125-byte P-256 ECDH wrapped DEK matching `T-123`'s wire format:
/// `ephPubUncompressed(65, 0x04||X||Y) || nonce(12) || ct(32) || tag(16)` with
/// `HKDF-SHA256(ikm: sharedSecret(32), salt: ephPub || recipPub, info: "tunn-alert-dek-p256-v1")`
/// and ChaCha20-Poly1305.
///
/// Validates both public keys on NIST P-256 before invoking `ecdh`, failing
/// closed on any invalid point, ECDH failure, or AEAD tag mismatch.
func unwrapDEKP256(
  wrapped: Data,
  recipientPublicKeyUncompressed: Data,
  ecdh: (Data) throws -> Data
) -> SymmetricKey? {
  guard wrapped.count == p256WrappedDEKByteLength,
        wrapped.first == 0x04,
        (try? HardwareKeyStore.validateUncompressedP256PublicKey(recipientPublicKeyUncompressed)) != nil
  else {
    return nil
  }

  let ephPubBytes = Data(wrapped.prefix(HardwareKeyStore.p256UncompressedPublicKeyByteLength))
  guard (try? HardwareKeyStore.validateUncompressedP256PublicKey(ephPubBytes)) != nil else {
    return nil
  }

  guard var sharedBytes = try? ecdh(ephPubBytes) else {
    return nil
  }
  defer {
    if !sharedBytes.isEmpty {
      sharedBytes.resetBytes(in: 0..<sharedBytes.count)
    }
  }
  guard sharedBytes.count == HardwareKeyStore.p256SharedSecretByteLength else {
    return nil
  }

  var salt = Data(capacity: 2 * HardwareKeyStore.p256UncompressedPublicKeyByteLength)
  salt.append(ephPubBytes)
  salt.append(recipientPublicKeyUncompressed)
  let wrapKey = HKDF<SHA256>.deriveKey(
    inputKeyMaterial: SymmetricKey(data: sharedBytes),
    salt: salt,
    info: alertDEKP256Info,
    outputByteCount: 32
  )

  let wrapCombined = Data(wrapped.dropFirst(HardwareKeyStore.p256UncompressedPublicKeyByteLength))
  guard let wrapBox = try? ChaChaPoly.SealedBox(combined: wrapCombined),
        let dekBytes = try? ChaChaPoly.open(wrapBox, using: wrapKey),
        dekBytes.count == 32
  else {
    return nil
  }
  return SymmetricKey(data: dekBytes)
}

/// Verifies a host-signed silent alert dismissal against the paired room and
/// pinned node Ed25519 public key stored in `keychain`.
func verifyAlertDismiss(
  dismiss: PushAlertDismiss,
  keychain: SharedPushKeychain
) -> Bool {
  guard (dismiss.v == nil || dismiss.v == 1),
        dismiss.action == "dismiss",
        !dismiss.room.isEmpty,
        !dismiss.node.isEmpty,
        !dismiss.id.isEmpty,
        dismiss.id.utf8.count <= maxAlertIDBytes,
        !dismiss.sig.isEmpty
  else {
    return false
  }
  guard dismiss.room == keychain.roomID,
        let hostPubHex = keychain.nodes[dismiss.node],
        let hostPubBytes = hexDecode(hostPubHex, expectedBytes: 32),
        let hostPubKey = try? Curve25519.Signing.PublicKey(rawRepresentation: hostPubBytes),
        let sigBytes = Data(base64Encoded: dismiss.sig)
  else {
    return false
  }
  let sigMsg = Data("\(alertDismissDomainPrefix)\(dismiss.room):\(dismiss.id)".utf8)
  return hostPubKey.isValidSignature(sigBytes, for: sigMsg)
}

private func tunnDictionary(from userInfo: [AnyHashable: Any]) -> [String: Any]? {
  guard let raw = userInfo["tunn"] else { return nil }
  if let dict = raw as? [String: Any] {
    return dict
  }
  if let data = raw as? Data,
     let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any] {
    return obj
  }
  if let str = raw as? String,
     let data = str.data(using: .utf8),
     let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any] {
    return obj
  }
  return nil
}

func extractAlertID(from userInfo: [AnyHashable: Any]) -> String? {
  if let tunn = tunnDictionary(from: userInfo),
     let id = nonEmpty(tunn["id"] as? String) {
    return id
  }
  if let target = userInfo["tunn_target"] as? [String: Any],
     let id = nonEmpty(target["id"] as? String) {
    return id
  }
  return nil
}

func extractAlertRoom(from userInfo: [AnyHashable: Any]) -> String? {
  if let tunn = tunnDictionary(from: userInfo),
     let room = nonEmpty(tunn["room"] as? String) {
    return room
  }
  if let target = userInfo["tunn_target"] as? [String: Any],
     let room = nonEmpty(target["room"] as? String) {
    return room
  }
  return nil
}

func extractAlertNode(from userInfo: [AnyHashable: Any]) -> String? {
  if let tunn = tunnDictionary(from: userInfo),
     let node = nonEmpty(tunn["node"] as? String) {
    return node
  }
  if let target = userInfo["tunn_target"] as? [String: Any],
     let node = nonEmpty(target["node"] as? String) {
    return node
  }
  return nil
}

func deliveredNotificationMatchesDismiss(
  userInfo: [AnyHashable: Any],
  requestIdentifier: String,
  dismiss: PushAlertDismiss
) -> Bool {
  let notifID = extractAlertID(from: userInfo) ?? requestIdentifier
  guard notifID == dismiss.id else {
    return false
  }
  if let notifRoom = extractAlertRoom(from: userInfo), notifRoom != dismiss.room {
    return false
  }
  if let notifNode = extractAlertNode(from: userInfo), notifNode != dismiss.node {
    return false
  }
  return true
}

func deliveredNotificationShouldRemoveForRoomReconcile(
  userInfo: [AnyHashable: Any],
  requestIdentifier: String,
  roomID: String,
  onlineNodes: Set<String>,
  activeAlertIDs: Set<String>
) -> Bool {
  guard !roomID.isEmpty,
        let notifRoom = extractAlertRoom(from: userInfo),
        notifRoom == roomID,
        let notifNode = extractAlertNode(from: userInfo),
        onlineNodes.contains(notifNode)
  else {
    return false
  }
  let alertID = extractAlertID(from: userInfo) ?? requestIdentifier
  guard !alertID.isEmpty else {
    return false
  }
  return !activeAlertIDs.contains(alertID)
}

func desiredBadgeCountAfterRemoval(
  currentBadge: Int,
  removedCount: Int,
  remainingCount: Int
) -> Int? {
  if remainingCount <= 0 {
    return (removedCount > 0 || currentBadge > 0) ? 0 : nil
  }
  if currentBadge > remainingCount {
    return remainingCount
  }
  return nil
}

/// Verifies and decrypts `envelope` using the keys in `keychain`.
///
/// Returns `nil` on any room mismatch, unknown node, signature failure,
/// decryption failure, or malformed plaintext. Callers must fall back to the
/// original generic notification content whenever this returns `nil`.
func openAlert(
  envelope: PushAlertEnvelope,
  keychain: SharedPushKeychain,
  p256DecryptorProvider: (String) -> P256AlertDecryptor? = hardwareP256AlertDecryptor
) -> PushAlertPresentation? {
  guard (envelope.v == nil || envelope.v == 1),
        !envelope.room.isEmpty,
        !envelope.node.isEmpty,
        !envelope.id.isEmpty,
        !envelope.ct.isEmpty,
        !envelope.sig.isEmpty,
        !envelope.keys.isEmpty
  else {
    return nil
  }

  // 1. Bind envelope to the paired room and a pinned host public key.
  guard envelope.room == keychain.roomID,
        let hostPubHex = keychain.nodes[envelope.node],
        let hostPubBytes = hexDecode(hostPubHex, expectedBytes: 32),
        let hostPubKey = try? Curve25519.Signing.PublicKey(rawRepresentation: hostPubBytes)
  else {
    return nil
  }

  // 2. Verify host Ed25519 signature over "tunn-alert-v1:<room>:<id>:<ct>"
  //    (note: `ct` is the base64 string, not raw bytes).
  guard let sigBytes = Data(base64Encoded: envelope.sig) else {
    return nil
  }
  let sigMsg = Data("\(alertDomainPrefix)\(envelope.room):\(envelope.id):\(envelope.ct)".utf8)
  guard hostPubKey.isValidSignature(sigBytes, for: sigMsg) else {
    return nil
  }

  // 3 & 4. Unwrap the 32-byte DEK from whichever recipient entry matches this device.
  // Supports both 125-byte P-256 ECDH hardware-key wraps (when `keychain.hwKeyID`
  // is present) and legacy 92-byte X25519 wraps (when `keychain.x25519Priv` is present).
  let decodedWrappedDEKs = envelope.keys.values.compactMap { Data(base64Encoded: $0) }
  var unwrappedDEK: SymmetricKey?

  if let hwKeyID = keychain.hwKeyID, !hwKeyID.isEmpty {
    let p256Candidates = decodedWrappedDEKs.filter { $0.count == p256WrappedDEKByteLength }
    if !p256Candidates.isEmpty, let decryptor = p256DecryptorProvider(hwKeyID) {
      for wrapped in p256Candidates {
        if let dek = unwrapDEKP256(
          wrapped: wrapped,
          recipientPublicKeyUncompressed: decryptor.recipientPublicKeyUncompressed,
          ecdh: decryptor.ecdh
        ) {
          unwrappedDEK = dek
          break
        }
      }
    }
  }

  if unwrappedDEK == nil,
     !keychain.x25519Priv.isEmpty,
     let scalarBytes = hexDecode(keychain.x25519Priv, expectedBytes: 32),
     let devicePriv = try? Curve25519.KeyAgreement.PrivateKey(rawRepresentation: scalarBytes)
  {
    let recipXPub = devicePriv.publicKey.rawRepresentation
    for wrapped in decodedWrappedDEKs {
      guard wrapped.count == wrappedDEKByteLength else {
        continue
      }
      let ephPubBytes = Data(wrapped.prefix(32))
      guard let ephPub = try? Curve25519.KeyAgreement.PublicKey(rawRepresentation: ephPubBytes),
            let shared = try? devicePriv.sharedSecretFromKeyAgreement(with: ephPub)
      else {
        continue
      }
      var salt = Data(capacity: 64)
      salt.append(ephPubBytes)
      salt.append(recipXPub)
      let wrapKey = shared.hkdfDerivedSymmetricKey(
        using: SHA256.self,
        salt: salt,
        sharedInfo: alertDEKInfo,
        outputByteCount: 32
      )
      let wrapCombined = Data(wrapped.dropFirst(32))
      guard let wrapBox = try? ChaChaPoly.SealedBox(combined: wrapCombined),
            let dekBytes = try? ChaChaPoly.open(wrapBox, using: wrapKey),
            dekBytes.count == 32
      else {
        continue
      }
      unwrappedDEK = SymmetricKey(data: dekBytes)
      break
    }
  }
  guard let dek = unwrappedDEK else {
    return nil
  }

  // 5. Open payload ciphertext with DEK and AAD "tunn-alert-v1:<room>:<id>".
  guard let ctBytes = Data(base64Encoded: envelope.ct),
        let ctBox = try? ChaChaPoly.SealedBox(combined: ctBytes)
  else {
    return nil
  }
  let aad = Data("\(alertDomainPrefix)\(envelope.room):\(envelope.id)".utf8)
  guard let plainBytes = try? ChaChaPoly.open(ctBox, using: dek, authenticating: aad) else {
    return nil
  }

  // 6. Decode and validate v1 payload.
  guard let payload = try? JSONDecoder().decode(PushAlertPayload.self, from: plainBytes),
        payload.v == 1,
        !payload.agent.tab.isEmpty,
        !payload.agent.state.isEmpty
  else {
    return nil
  }

  return buildPushAlertPresentation(
    node: envelope.node,
    id: envelope.id,
    agent: payload.agent,
    snippet: payload.snippet
  )
}

/// Pure presentation formatter shared across `openAlert` and cross-platform
/// behavioral vector tests.
func buildPushAlertPresentation(
  node: String,
  id: String,
  agent: PushAlertAgent,
  snippet rawSnippet: String?
) -> PushAlertPresentation {
  let title: String
  if let app = nonEmpty(agent.app) {
    title = "\(node) · \(app)"
  } else {
    title = node
  }

  let subtitle: String
  switch agent.kind {
  case "permission":
    subtitle = "Permission required"
  case "question":
    subtitle = "Question"
  case "auth":
    subtitle = "Auth required"
  default:
    subtitle = agent.state == "error" ? "Error" : "Needs attention"
  }

  let snippet = nonEmpty(
    rawSnippet?.trimmingCharacters(in: .whitespacesAndNewlines)
  )

  let body: String
  if let snippet = snippet {
    if let msg = nonEmpty(agent.msg) {
      if snippet.localizedCaseInsensitiveContains(msg) {
        body = snippet
      } else {
        body = "\(msg)\n\(snippet)"
      }
    } else {
      body = snippet
    }
  } else {
    body = nonEmpty(agent.msg)
      ?? nonEmpty(agent.title)
      ?? nonEmpty(agent.workspace)
      ?? ""
  }

  let threadIdentifier = "\(node):\(agent.tab)"
  var target: [String: String] = [
    "id": id,
    "node": node,
    "tab": agent.tab,
    "state": agent.state,
    "since": agent.since ?? "",
  ]
  if let snippet = snippet {
    target["snippet"] = snippet
  }

  return PushAlertPresentation(
    title: title,
    subtitle: subtitle,
    body: body,
    threadIdentifier: threadIdentifier,
    target: target,
    agent: agent,
    snippet: snippet
  )
}

private func nonEmpty(_ value: String?) -> String? {
  guard let value = value, !value.isEmpty else { return nil }
  return value
}

func hexDecode(_ hex: String, expectedBytes: Int) -> Data? {
  let utf8 = Array(hex.utf8)
  guard utf8.count == expectedBytes * 2 else { return nil }
  var out = Data(capacity: expectedBytes)
  var i = 0
  while i < utf8.count {
    guard let hi = hexNibble(utf8[i]), let lo = hexNibble(utf8[i + 1]) else {
      return nil
    }
    out.append((hi << 4) | lo)
    i += 2
  }
  return out
}

private func hexNibble(_ byte: UInt8) -> UInt8? {
  switch byte {
  case 0x30...0x39: return byte - 0x30       // '0'...'9'
  case 0x61...0x66: return byte - 0x61 + 10  // 'a'...'f'
  case 0x41...0x46: return byte - 0x41 + 10  // 'A'...'F'
  default: return nil
  }
}
