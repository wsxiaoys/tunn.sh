import CryptoKit
import Foundation

/// Shared keychain JSON payload written by the main Runner app and read by the
/// NotificationService extension.
///
/// Byte fields (`x25519_priv` and every value in `nodes`) are encoded as
/// 64-character lowercase hex strings (32 raw bytes), matching the golden
/// vectors in `testdata/envelopes/vectors.json`.
///
/// - `x25519_priv`: unclamped 32-byte X25519 private scalar derived as
///   `SHA512(ed25519_seed)[0..<32]`. CryptoKit clamps internally, matching Go's
///   `curve25519.X25519`.
/// - `room_id`: the paired room identifier; alerts for any other room are
///   rejected.
/// - `nodes`: map of `nodeName -> 32-byte Ed25519 host public key (lowercase hex)`.
struct SharedPushKeychain: Codable, Equatable {
  let x25519Priv: String
  let roomID: String
  let nodes: [String: String]

  enum CodingKeys: String, CodingKey {
    case x25519Priv = "x25519_priv"
    case roomID = "room_id"
    case nodes
  }

  init(x25519Priv: String, roomID: String, nodes: [String: String]) {
    self.x25519Priv = x25519Priv
    self.roomID = roomID
    self.nodes = nodes
  }

  static func decode(from data: Data) -> SharedPushKeychain? {
    try? JSONDecoder().decode(SharedPushKeychain.self, from: data)
  }

  func encode() -> Data? {
    try? JSONEncoder().encode(self)
  }
}

/// Sealed alert envelope carried inside APNs `userInfo["tunn"]`.
///
/// Production APNs pushes (`internal/push/apns.go`) trim the envelope to a
/// single recipient and carry `"key": "<base64>"` alongside `"v": 1`.
/// Multi-recipient envelopes (e.g. `testdata/envelopes/vectors.json`) carry
/// `"keys": {<fp>: "<base64>"}`. Both forms decode into `keys`.
struct PushAlertEnvelope: Codable, Equatable {
  let v: Int?
  let room: String
  let node: String
  let id: String
  let ct: String
  let sig: String
  let keys: [String: String]

  enum CodingKeys: String, CodingKey {
    case v
    case room
    case node
    case id
    case ct
    case sig
    case keys
    case key
  }

  init(
    v: Int? = nil,
    room: String,
    node: String,
    id: String,
    ct: String,
    sig: String,
    keys: [String: String]
  ) {
    self.v = v
    self.room = room
    self.node = node
    self.id = id
    self.ct = ct
    self.sig = sig
    self.keys = keys
  }

  init(
    v: Int? = 1,
    room: String,
    node: String,
    id: String,
    ct: String,
    sig: String,
    key: String
  ) {
    self.v = v
    self.room = room
    self.node = node
    self.id = id
    self.ct = ct
    self.sig = sig
    self.keys = key.isEmpty ? [:] : ["": key]
  }

  init(from decoder: Decoder) throws {
    let container = try decoder.container(keyedBy: CodingKeys.self)
    v = try container.decodeIfPresent(Int.self, forKey: .v)
    room = try container.decode(String.self, forKey: .room)
    node = try container.decode(String.self, forKey: .node)
    id = try container.decode(String.self, forKey: .id)
    ct = try container.decode(String.self, forKey: .ct)
    sig = try container.decode(String.self, forKey: .sig)
    if container.contains(.keys), try !container.decodeNil(forKey: .keys) {
      keys = try container.decode([String: String].self, forKey: .keys)
    } else if container.contains(.key), try !container.decodeNil(forKey: .key) {
      let single = try container.decode(String.self, forKey: .key)
      keys = single.isEmpty ? [:] : ["": single]
    } else {
      throw DecodingError.keyNotFound(
        CodingKeys.key,
        DecodingError.Context(
          codingPath: container.codingPath,
          debugDescription: "Missing wrapped DEK (`key` or `keys`)"
        )
      )
    }
  }

  func encode(to encoder: Encoder) throws {
    var container = encoder.container(keyedBy: CodingKeys.self)
    try container.encodeIfPresent(v, forKey: .v)
    try container.encode(room, forKey: .room)
    try container.encode(node, forKey: .node)
    try container.encode(id, forKey: .id)
    try container.encode(ct, forKey: .ct)
    try container.encode(sig, forKey: .sig)
    try container.encode(keys, forKey: .keys)
  }

  static func from(userInfo: [AnyHashable: Any]) -> PushAlertEnvelope? {
    guard let raw = userInfo["tunn"] else { return nil }
    if let data = raw as? Data {
      return try? JSONDecoder().decode(PushAlertEnvelope.self, from: data)
    }
    if let str = raw as? String, let data = str.data(using: .utf8) {
      return try? JSONDecoder().decode(PushAlertEnvelope.self, from: data)
    }
    if JSONSerialization.isValidJSONObject(raw),
       let data = try? JSONSerialization.data(withJSONObject: raw) {
      return try? JSONDecoder().decode(PushAlertEnvelope.self, from: data)
    }
    return nil
  }
}

/// Host-signed silent dismissal carried inside APNs background `userInfo["tunn"]`.
struct PushAlertDismiss: Codable, Equatable {
  let v: Int?
  let action: String
  let room: String
  let node: String
  let id: String
  let sig: String

  init(
    v: Int? = 1,
    action: String,
    room: String,
    node: String,
    id: String,
    sig: String
  ) {
    self.v = v
    self.action = action
    self.room = room
    self.node = node
    self.id = id
    self.sig = sig
  }

  static func from(userInfo: [AnyHashable: Any]) -> PushAlertDismiss? {
    guard let raw = userInfo["tunn"] else { return nil }
    let decoded: PushAlertDismiss?
    if let data = raw as? Data {
      decoded = try? JSONDecoder().decode(PushAlertDismiss.self, from: data)
    } else if let str = raw as? String, let data = str.data(using: .utf8) {
      decoded = try? JSONDecoder().decode(PushAlertDismiss.self, from: data)
    } else if JSONSerialization.isValidJSONObject(raw),
              let data = try? JSONSerialization.data(withJSONObject: raw) {
      decoded = try? JSONDecoder().decode(PushAlertDismiss.self, from: data)
    } else {
      decoded = nil
    }
    guard let dismiss = decoded, dismiss.action == "dismiss" else {
      return nil
    }
    return dismiss
  }
}

/// Verified alert dismissal persisted in the shared Keychain dismissed queue
/// (`sh.tunn.push.dismissed`) so the main app can sync its Inbox and the
/// NotificationService extension can suppress out-of-order alerts.
struct DismissedPushAlert: Codable, Equatable {
  let id: String
  let room: String
  let node: String
  let dismissedAt: String

  enum CodingKeys: String, CodingKey {
    case id
    case room
    case node
    case dismissedAt = "dismissed_at"
  }

  func toWireDictionary() -> [String: Any] {
    [
      "id": id,
      "room": room,
      "node": node,
      "dismissed_at": dismissedAt,
    ]
  }
}

/// Decrypted v1 alert payload (`{"v":1,"agent":{...},"snippet":"..."}`).
struct PushAlertPayload: Codable, Equatable {
  let v: Int
  let agent: PushAlertAgent
  let snippet: String?
}

/// Agent metadata inside a decrypted v1 alert payload.
struct PushAlertAgent: Codable, Equatable {
  let tab: String
  let title: String?
  let app: String?
  let workspace: String?
  let workspaceLabel: String?
  let cwd: String?
  let cwdLabel: String?
  let state: String
  let kind: String?
  let msg: String?
  let since: String?

  enum CodingKeys: String, CodingKey {
    case tab
    case title
    case app
    case workspace
    case workspaceLabel = "workspace_label"
    case cwd
    case cwdLabel = "cwd_label"
    case state
    case kind
    case msg
    case since
  }
}

/// Rendered notification presentation and deep-link target derived from a
/// verified, decrypted alert envelope.
struct PushAlertPresentation: Equatable {
  let title: String
  let subtitle: String
  let body: String
  let threadIdentifier: String
  let target: [String: String]
  let agent: PushAlertAgent
  let snippet: String?
}

/// Decrypted push alert persisted by the NotificationService extension into
/// the shared Keychain inbox queue (`sh.tunn.push.inbox`) for the main app to
/// drain into its persistent Inbox on launch or foreground resume.
struct DeliveredPushAlert: Codable, Equatable {
  let id: String
  let room: String
  let node: String
  let tab: String
  let state: String
  let kind: String?
  let title: String
  let app: String
  let workspace: String
  let workspaceLabel: String
  let cwd: String
  let cwdLabel: String
  let msg: String
  let snippet: String
  let since: String
  let receivedAt: String

  enum CodingKeys: String, CodingKey {
    case id
    case room
    case node
    case tab
    case state
    case kind
    case title
    case app
    case workspace
    case workspaceLabel = "workspace_label"
    case cwd
    case cwdLabel = "cwd_label"
    case msg
    case snippet
    case since
    case receivedAt = "received_at"
  }

  init(
    id: String,
    room: String,
    node: String,
    tab: String,
    state: String,
    kind: String?,
    title: String,
    app: String,
    workspace: String,
    workspaceLabel: String,
    cwd: String = "",
    cwdLabel: String,
    msg: String,
    snippet: String = "",
    since: String,
    receivedAt: String
  ) {
    self.id = id
    self.room = room
    self.node = node
    self.tab = tab
    self.state = state
    self.kind = kind
    self.title = title
    self.app = app
    self.workspace = workspace
    self.workspaceLabel = workspaceLabel
    self.cwd = cwd
    self.cwdLabel = cwdLabel
    self.msg = msg
    self.snippet = snippet
    self.since = since
    self.receivedAt = receivedAt
  }

  init(from decoder: Decoder) throws {
    let container = try decoder.container(keyedBy: CodingKeys.self)
    id = try container.decode(String.self, forKey: .id)
    room = try container.decode(String.self, forKey: .room)
    node = try container.decode(String.self, forKey: .node)
    tab = try container.decode(String.self, forKey: .tab)
    state = try container.decode(String.self, forKey: .state)
    kind = try container.decodeIfPresent(String.self, forKey: .kind)
    title = try container.decode(String.self, forKey: .title)
    app = try container.decode(String.self, forKey: .app)
    workspace = try container.decode(String.self, forKey: .workspace)
    workspaceLabel = try container.decode(String.self, forKey: .workspaceLabel)
    cwd = try container.decodeIfPresent(String.self, forKey: .cwd) ?? ""
    cwdLabel = try container.decode(String.self, forKey: .cwdLabel)
    msg = try container.decode(String.self, forKey: .msg)
    snippet = try container.decodeIfPresent(String.self, forKey: .snippet) ?? ""
    since = try container.decode(String.self, forKey: .since)
    receivedAt = try container.decode(String.self, forKey: .receivedAt)
  }

  static func from(
    envelope: PushAlertEnvelope,
    agent: PushAlertAgent,
    snippet: String = "",
    receivedAt: Date = Date()
  ) -> DeliveredPushAlert {
    DeliveredPushAlert(
      id: envelope.id,
      room: envelope.room,
      node: envelope.node,
      tab: agent.tab,
      state: agent.state,
      kind: agent.kind,
      title: agent.title ?? "",
      app: agent.app ?? "",
      workspace: agent.workspace ?? "",
      workspaceLabel: agent.workspaceLabel ?? "",
      cwd: agent.cwd ?? "",
      cwdLabel: agent.cwdLabel ?? "",
      msg: agent.msg ?? "",
      snippet: snippet,
      since: agent.since ?? "",
      receivedAt: formatTimestamp(receivedAt)
    )
  }

  func toWireDictionary() -> [String: Any] {
    var dict: [String: Any] = [
      "id": id,
      "room": room,
      "node": node,
      "tab": tab,
      "state": state,
      "title": title,
      "app": app,
      "workspace": workspace,
      "workspace_label": workspaceLabel,
      "cwd": cwd,
      "cwd_label": cwdLabel,
      "msg": msg,
      "snippet": snippet,
      "since": since,
      "received_at": receivedAt,
    ]
    if let kind = kind, !kind.isEmpty {
      dict["kind"] = kind
    }
    return dict
  }

  static func formatTimestamp(_ date: Date) -> String {
    let formatter = ISO8601DateFormatter()
    formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    formatter.timeZone = TimeZone(secondsFromGMT: 0)
    return formatter.string(from: date)
  }

  static func parseTimestamp(_ value: String) -> Date? {
    let withFrac = ISO8601DateFormatter()
    withFrac.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    if let date = withFrac.date(from: value) {
      return date
    }
    let plain = ISO8601DateFormatter()
    plain.formatOptions = [.withInternetDateTime]
    return plain.date(from: value)
  }
}

private let alertDomainPrefix = "tunn-alert-v1:"
private let alertDismissDomainPrefix = "tunn-alert-dismiss-v1:"
private let maxAlertIDBytes = 64
private let alertDEKInfo = Data("tunn-alert-dek-v1".utf8)
private let wrappedDEKByteLength = 32 + 12 + 32 + 16 // ephPub(32) || nonce(12) || dek(32) || tag(16)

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
  keychain: SharedPushKeychain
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

  // 3. Load this device's unclamped X25519 private scalar and derive its public key.
  guard let scalarBytes = hexDecode(keychain.x25519Priv, expectedBytes: 32),
        let devicePriv = try? Curve25519.KeyAgreement.PrivateKey(rawRepresentation: scalarBytes)
  else {
    return nil
  }
  let recipXPub = devicePriv.publicKey.rawRepresentation

  // 4. Unwrap the 32-byte DEK from whichever recipient entry matches this device.
  var unwrappedDEK: SymmetricKey?
  for wrappedB64 in envelope.keys.values {
    guard let wrapped = Data(base64Encoded: wrappedB64),
          wrapped.count == wrappedDEKByteLength
    else {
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

  let agent = payload.agent
  let title: String
  if let app = nonEmpty(agent.app) {
    title = "\(envelope.node) · \(app)"
  } else {
    title = envelope.node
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
    payload.snippet?.trimmingCharacters(in: .whitespacesAndNewlines)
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

  let threadIdentifier = "\(envelope.node):\(agent.tab)"
  var target: [String: String] = [
    "id": envelope.id,
    "node": envelope.node,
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
