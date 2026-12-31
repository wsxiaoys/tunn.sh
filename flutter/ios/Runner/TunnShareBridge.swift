import Flutter
import Foundation

/// Bridges incoming iOS Share Extension handoffs (`tunn://share?batch=<id>`)
/// to Flutter over Pigeon's `TunnShareHostApi` and `TunnShareEventApi`.
final class TunnShareBridge: IncomingSharesStreamHandler, TunnShareHostApi {
  private static let batchIdRegex = try! NSRegularExpression(
    pattern: "^[a-zA-Z0-9_-]{1,64}$"
  )

  private var eventChannel: IncomingSharesEventChannel?
  private var eventSink: PigeonEventSink<BridgeSharePayload>?
  private var pendingPayload: BridgeSharePayload?

  private var sharedIncomingRootURL: URL? {
    FileManager.default
      .containerURL(forSecurityApplicationGroupIdentifier: ShareStaging.appGroupID)?
      .appendingPathComponent(ShareStaging.sharedIncomingDirName, isDirectory: true)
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
    scheduleStartupMaintenance()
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
    let fm = FileManager.default
    let batchDir = rootURL.appendingPathComponent(batchId, isDirectory: true)
    guard let manifest = ShareStaging.loadManifest(in: batchDir, fileManager: fm) else {
      return
    }
    var attachments: [BridgeSharedAttachment] = []
    for item in manifest.attachments {
      guard let resolved = ShareStaging.resolveStagedAttachmentURL(
        relativePath: item.relativePath,
        in: batchDir,
        fileManager: fm
      ) else {
        continue
      }
      attachments.append(
        BridgeSharedAttachment(
          id: item.id,
          fileName: item.fileName,
          localPath: resolved.url.path,
          sizeBytes: resolved.sizeBytes,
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

  private func scheduleStartupMaintenance() {
    let startSweep = { [weak self] in
      guard let self = self, let rootURL = self.sharedIncomingRootURL else {
        return
      }
      let excluded = Set([self.pendingPayload?.batchId].compactMap { $0 })
      DispatchQueue.global(qos: .utility).async {
        let fm = FileManager.default
        if fm.fileExists(atPath: rootURL.path) {
          ShareStaging.excludeFromBackup(at: rootURL)
        }
        ShareStaging.pruneStaleBatches(
          in: rootURL,
          olderThan: ShareStaging.orphanBatchMaxAge,
          excludingBatchIds: excluded,
          fileManager: fm
        )
      }
    }
    if Thread.isMainThread {
      startSweep()
    } else {
      DispatchQueue.main.async(execute: startSweep)
    }
  }

  private func deliverPayload(_ payload: BridgeSharePayload) {
    let dispatch = { [weak self] in
      guard let self = self else { return }
      if let sink = self.eventSink {
        sink.success(payload)
      } else {
        let oldPending = self.pendingPayload
        self.pendingPayload = payload
        if let oldBatchId = oldPending?.batchId, oldBatchId != payload.batchId {
          try? self.cleanupShareBatch(batchId: oldBatchId)
        }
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
