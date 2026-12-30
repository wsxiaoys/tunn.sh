import Foundation

/// Shared keychain JSON payload written by the main Runner app and read by the
/// NotificationService extension.
///
/// Byte fields (`x25519_priv` and every value in `nodes`) are encoded as
/// 64-character lowercase hex strings (32 raw bytes), matching the golden
/// vectors in `testdata/envelopes/vectors.json`.
///
/// - `x25519_priv`: unclamped 32-byte X25519 private scalar derived as
///   `SHA512(ed25519_seed)[0..<32]` (for legacy software Ed25519 rooms; empty
///   for hardware-key-only rooms). CryptoKit clamps internally, matching Go's
///   `curve25519.X25519`.
/// - `hw_key_id`: optional Apple Secure Enclave P-256 key identifier stored in
///   `HardwareKeyStore` (for hardware-backed rooms decrypting 125-byte P-256
///   ECDH wrapped DEKs).
/// - `room_id`: the paired room identifier; alerts for any other room are
///   rejected.
/// - `nodes`: map of `nodeName -> 32-byte Ed25519 host public key (lowercase hex)`.
struct SharedPushKeychain: Codable, Equatable {
  let x25519Priv: String
  let roomID: String
  let nodes: [String: String]
  let hwKeyID: String?

  enum CodingKeys: String, CodingKey {
    case x25519Priv = "x25519_priv"
    case roomID = "room_id"
    case nodes
    case hwKeyID = "hw_key_id"
  }

  init(
    x25519Priv: String = "",
    roomID: String,
    nodes: [String: String],
    hwKeyID: String? = nil
  ) {
    self.x25519Priv = x25519Priv
    self.roomID = roomID
    self.nodes = nodes
    self.hwKeyID = (hwKeyID?.isEmpty == false) ? hwKeyID : nil
  }

  init(from decoder: Decoder) throws {
    let container = try decoder.container(keyedBy: CodingKeys.self)
    x25519Priv = try container.decodeIfPresent(String.self, forKey: .x25519Priv) ?? ""
    roomID = try container.decode(String.self, forKey: .roomID)
    nodes = try container.decode([String: String].self, forKey: .nodes)
    let rawHwKeyID = try container.decodeIfPresent(String.self, forKey: .hwKeyID)
    hwKeyID = (rawHwKeyID?.isEmpty == false) ? rawHwKeyID : nil
    guard !x25519Priv.isEmpty || hwKeyID != nil else {
      throw DecodingError.dataCorrupted(
        DecodingError.Context(
          codingPath: container.codingPath,
          debugDescription: "SharedPushKeychain requires either x25519_priv or hw_key_id"
        )
      )
    }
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

  private static let timestampLock = NSLock()
  private static let fractionalTimestampFormatter: ISO8601DateFormatter = {
    let formatter = ISO8601DateFormatter()
    formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    formatter.timeZone = TimeZone(secondsFromGMT: 0)
    return formatter
  }()
  private static let plainTimestampFormatter: ISO8601DateFormatter = {
    let formatter = ISO8601DateFormatter()
    formatter.formatOptions = [.withInternetDateTime]
    return formatter
  }()

  static func formatTimestamp(_ date: Date) -> String {
    timestampLock.lock()
    defer { timestampLock.unlock() }
    return fractionalTimestampFormatter.string(from: date)
  }

  static func parseTimestamp(_ value: String) -> Date? {
    timestampLock.lock()
    defer { timestampLock.unlock() }
    return fractionalTimestampFormatter.date(from: value)
      ?? plainTimestampFormatter.date(from: value)
  }
}
