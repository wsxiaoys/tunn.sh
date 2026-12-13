import Flutter
import Foundation

/// Bridges incoming iOS Share Extension handoffs (`tunn://share?batch=<id>`)
/// to Flutter over Pigeon's `TunnShareHostApi` and `TunnShareEventApi`.
final class TunnShareBridge: IncomingSharesStreamHandler, TunnShareHostApi {
  private static let sharedIncomingDirName = "shared_incoming"
  private static let manifestFileName = "manifest.json"
  private static let batchIdRegex = try! NSRegularExpression(
    pattern: "^[a-zA-Z0-9_-]{1,64}$"
  )

  private var eventChannel: IncomingSharesEventChannel?
  private var eventSink: PigeonEventSink<BridgeSharePayload>?
  private var pendingPayload: BridgeSharePayload?

  private var appGroupID: String {
    let bundleID = Bundle.main.bundleIdentifier ?? "sh.tunn.app"
    return "group.\(bundleID)"
  }

  private var sharedIncomingRootURL: URL? {
    FileManager.default
      .containerURL(forSecurityApplicationGroupIdentifier: appGroupID)?
      .appendingPathComponent(Self.sharedIncomingDirName, isDirectory: true)
  }

  func register(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnShareBridge") else {
      return
    }
    let messenger = registrar.messenger()
    eventChannel?.setStreamHandler(nil)
    eventChannel = IncomingSharesStreamHandler.register(
      with: messenger,
      streamHandler: self
    )
    TunnShareHostApiSetup.setUp(binaryMessenger: messenger, api: self)
  }

  override func onListen(
    withArguments arguments: Any?,
    sink: PigeonEventSink<BridgeSharePayload>
  ) {
    eventSink = sink
  }

  override func onCancel(withArguments arguments: Any?) {
    eventSink = nil
  }

  /// Handles `tunn://share?batch=<batchId>` deep links from `TunnShareExtension`.
  /// Returns `true` when the URL matched the share scheme/host.
  @discardableResult
  func handleDeepLink(_ url: URL) -> Bool {
    guard url.scheme?.lowercased() == "tunn",
      url.host?.lowercased() == "share"
    else {
      return false
    }
    if let components = URLComponents(url: url, resolvingAgainstBaseURL: false),
      let batchId = components.queryItems?.first(where: { $0.name == "batch" })?.value
    {
      handleIncomingBatch(batchId)
    }
    return true
  }

  func handleIncomingBatch(_ batchId: String) {
    guard Self.isValidBatchId(batchId),
      let rootURL = sharedIncomingRootURL
    else {
      return
    }
    let batchDir = rootURL.appendingPathComponent(batchId, isDirectory: true)
    let manifestURL = batchDir.appendingPathComponent(Self.manifestFileName)
    guard let data = try? Data(contentsOf: manifestURL),
      let manifest = try? JSONDecoder().decode(ShareManifest.self, from: data)
    else {
      return
    }

    let fm = FileManager.default
    var attachments: [BridgeSharedAttachment] = []
    for item in manifest.attachments {
      // Prevent path traversal from manifest relative paths.
      guard !item.relativePath.isEmpty,
        !item.relativePath.contains("/"),
        !item.relativePath.contains("\\"),
        item.relativePath != ".",
        item.relativePath != ".."
      else {
        continue
      }
      let fileURL = batchDir.appendingPathComponent(item.relativePath)
      guard fm.fileExists(atPath: fileURL.path) else {
        continue
      }
      let actualSize: Int64
      if let attrs = try? fm.attributesOfItem(atPath: fileURL.path),
        let fileSize = attrs[.size] as? NSNumber
      {
        actualSize = fileSize.int64Value
      } else {
        actualSize = item.sizeBytes
      }
      attachments.append(
        BridgeSharedAttachment(
          id: item.id,
          fileName: item.fileName,
          localPath: fileURL.path,
          sizeBytes: actualSize,
          mimeType: item.mimeType,
          isImage: item.isImage
        )
      )
    }

    let trimmedText = manifest.sharedText?.trimmingCharacters(in: .whitespacesAndNewlines)
    let trimmedUrl = manifest.sharedUrl?.trimmingCharacters(in: .whitespacesAndNewlines)
    let sharedText = (trimmedText?.isEmpty == false) ? trimmedText : nil
    let sharedUrl = (trimmedUrl?.isEmpty == false) ? trimmedUrl : nil

    guard sharedText != nil || sharedUrl != nil || !attachments.isEmpty else {
      try? fm.removeItem(at: batchDir)
      return
    }

    let payload = BridgeSharePayload(
      batchId: batchId,
      sharedText: sharedText,
      sharedUrl: sharedUrl,
      attachments: attachments
    )
    deliverPayload(payload)
  }

  // MARK: - TunnShareHostApi

  func takePendingShare() throws -> BridgeSharePayload? {
    let payload = pendingPayload
    pendingPayload = nil
    return payload
  }

  func cleanupShareBatch(batchId: String) throws {
    guard Self.isValidBatchId(batchId),
      let rootURL = sharedIncomingRootURL
    else {
      return
    }
    let batchDir = rootURL.appendingPathComponent(batchId, isDirectory: true)
    let fm = FileManager.default
    if fm.fileExists(atPath: batchDir.path) {
      try? fm.removeItem(at: batchDir)
    }
  }

  // MARK: - Helpers

  private func deliverPayload(_ payload: BridgeSharePayload) {
    let dispatch = { [weak self] in
      guard let self = self else { return }
      if let sink = self.eventSink {
        sink.success(payload)
      } else {
        self.pendingPayload = payload
      }
    }
    if Thread.isMainThread {
      dispatch()
    } else {
      DispatchQueue.main.async(execute: dispatch)
    }
  }

  private static func isValidBatchId(_ value: String) -> Bool {
    let range = NSRange(location: 0, length: value.utf16.count)
    return batchIdRegex.firstMatch(in: value, options: [], range: range) != nil
  }
}

private struct ShareManifest: Decodable {
  let batchId: String
  let sharedText: String?
  let sharedUrl: String?
  let attachments: [ShareManifestAttachment]
}

private struct ShareManifestAttachment: Decodable {
  let id: String
  let fileName: String
  let relativePath: String
  let sizeBytes: Int64
  let mimeType: String?
  let isImage: Bool
}
