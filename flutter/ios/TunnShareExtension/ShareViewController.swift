import UIKit
import UniformTypeIdentifiers

/// Lightweight Share Extension controller that stages incoming text, URLs,
/// images, and files into the shared App Group container and hands off to the
/// host app via `tunn://share?batch=<batchId>`.
final class ShareViewController: UIViewController {
  private static let sharedIncomingDirName = "shared_incoming"
  private static let manifestFileName = "manifest.json"
  private static let maxAttachments = 10
  private static let maxFileBytes: Int64 = 100 * 1024 * 1024 // 100 MiB
  private static let maxFileNameLength = 120

  private var didStartHandling = false

  override func viewDidLoad() {
    super.viewDidLoad()
    setupMinimalOverlay()
  }

  override func viewDidAppear(_ animated: Bool) {
    super.viewDidAppear(animated)
    guard !didStartHandling else { return }
    didStartHandling = true
    Task { [weak self] in
      await self?.processIncomingShare()
    }
  }

  // MARK: - Minimal UI

  private func setupMinimalOverlay() {
    view.backgroundColor = UIColor.black.withAlphaComponent(0.28)

    let card = UIView()
    card.translatesAutoresizingMaskIntoConstraints = false
    card.backgroundColor = UIColor(
      red: 22.0 / 255.0,
      green: 22.0 / 255.0,
      blue: 22.0 / 255.0,
      alpha: 0.92
    )
    card.layer.cornerRadius = 16
    card.layer.cornerCurve = .continuous

    let spinner = UIActivityIndicatorView(style: .medium)
    spinner.translatesAutoresizingMaskIntoConstraints = false
    spinner.color = UIColor(
      red: 228.0 / 255.0,
      green: 228.0 / 255.0,
      blue: 228.0 / 255.0,
      alpha: 1.0
    )
    spinner.startAnimating()

    card.addSubview(spinner)
    view.addSubview(card)

    NSLayoutConstraint.activate([
      card.centerXAnchor.constraint(equalTo: view.centerXAnchor),
      card.centerYAnchor.constraint(equalTo: view.centerYAnchor),
      card.widthAnchor.constraint(equalToConstant: 72),
      card.heightAnchor.constraint(equalToConstant: 72),
      spinner.centerXAnchor.constraint(equalTo: card.centerXAnchor),
      spinner.centerYAnchor.constraint(equalTo: card.centerYAnchor),
    ])
  }

  // MARK: - Share Staging

  private var appGroupID: String {
    let extBundleID = Bundle.main.bundleIdentifier ?? "sh.tunn.app.ShareExtension"
    let suffix = ".ShareExtension"
    let hostBundleID = extBundleID.hasSuffix(suffix)
      ? String(extBundleID.dropLast(suffix.count))
      : extBundleID
    return "group.\(hostBundleID)"
  }

  private func processIncomingShare() async {
    guard let containerURL = FileManager.default.containerURL(
      forSecurityApplicationGroupIdentifier: appGroupID
    ) else {
      finishWithCancel()
      return
    }

    let extensionItems = (extensionContext?.inputItems as? [NSExtensionItem]) ?? []
    let providers = extensionItems.flatMap { $0.attachments ?? [] }
    guard !providers.isEmpty else {
      finishWithCancel()
      return
    }

    let batchId = UUID().uuidString
    let batchDir = containerURL
      .appendingPathComponent(Self.sharedIncomingDirName, isDirectory: true)
      .appendingPathComponent(batchId, isDirectory: true)

    let fm = FileManager.default
    do {
      try fm.createDirectory(at: batchDir, withIntermediateDirectories: true)
    } catch {
      finishWithCancel()
      return
    }

    var textParts: [String] = []
    var sharedUrl: String?
    var attachments: [ShareManifestAttachment] = []
    var usedNames: Set<String> = []

    for (index, provider) in providers.prefix(Self.maxAttachments).enumerated() {
      if provider.hasItemConformingToTypeIdentifier(UTType.image.identifier) {
        if let staged = await stageFileItem(
          provider: provider,
          typeIdentifier: UTType.image.identifier,
          batchDir: batchDir,
          index: index,
          forceImage: true,
          usedNames: &usedNames
        ) {
          attachments.append(staged)
        }
      } else if provider.hasItemConformingToTypeIdentifier(UTType.fileURL.identifier) {
        if let staged = await stageFileItem(
          provider: provider,
          typeIdentifier: UTType.fileURL.identifier,
          batchDir: batchDir,
          index: index,
          forceImage: false,
          usedNames: &usedNames
        ) {
          attachments.append(staged)
        }
      } else if provider.hasItemConformingToTypeIdentifier(UTType.url.identifier) {
        if let url = await loadURL(from: provider) {
          if url.isFileURL {
            if let staged = stageLocalFileURL(
              url,
              batchDir: batchDir,
              index: index,
              preferredType: nil,
              forceImage: false,
              usedNames: &usedNames
            ) {
              attachments.append(staged)
            }
          } else if let scheme = url.scheme?.lowercased(),
            scheme == "http" || scheme == "https"
          {
            if sharedUrl == nil {
              sharedUrl = url.absoluteString
            } else {
              textParts.append(url.absoluteString)
            }
          }
        }
      } else if provider.hasItemConformingToTypeIdentifier(UTType.plainText.identifier) {
        if let text = await loadPlainText(from: provider) {
          let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
          if !trimmed.isEmpty {
            textParts.append(trimmed)
          }
        }
      } else if provider.hasItemConformingToTypeIdentifier(UTType.data.identifier) {
        if let staged = await stageFileItem(
          provider: provider,
          typeIdentifier: UTType.data.identifier,
          batchDir: batchDir,
          index: index,
          forceImage: false,
          usedNames: &usedNames
        ) {
          attachments.append(staged)
        }
      }
    }

    var sharedText: String? = textParts.isEmpty ? nil : textParts.joined(separator: "\n")
    if sharedUrl == nil, let candidate = sharedText, Self.isSingleHttpUrl(candidate) {
      sharedUrl = candidate
      sharedText = nil
    }

    guard sharedText != nil || sharedUrl != nil || !attachments.isEmpty else {
      try? fm.removeItem(at: batchDir)
      finishWithCancel()
      return
    }

    let manifest = ShareManifest(
      batchId: batchId,
      sharedText: sharedText,
      sharedUrl: sharedUrl,
      attachments: attachments
    )
    let manifestURL = batchDir.appendingPathComponent(Self.manifestFileName)
    do {
      let encoded = try JSONEncoder().encode(manifest)
      try encoded.write(to: manifestURL, options: .atomic)
    } catch {
      try? fm.removeItem(at: batchDir)
      finishWithCancel()
      return
    }

    await openHostApp(batchId: batchId)
    finishWithSuccess()
  }

  // MARK: - Item Loaders

  private func loadURL(from provider: NSItemProvider) async -> URL? {
    await withCheckedContinuation { continuation in
      provider.loadItem(forTypeIdentifier: UTType.url.identifier, options: nil) { item, _ in
        if let url = item as? URL {
          continuation.resume(returning: url)
        } else if let str = item as? String, let url = URL(string: str) {
          continuation.resume(returning: url)
        } else if let data = item as? Data,
          let str = String(data: data, encoding: .utf8),
          let url = URL(string: str.trimmingCharacters(in: .whitespacesAndNewlines))
        {
          continuation.resume(returning: url)
        } else {
          continuation.resume(returning: nil)
        }
      }
    }
  }

  private func loadPlainText(from provider: NSItemProvider) async -> String? {
    await withCheckedContinuation { continuation in
      provider.loadItem(forTypeIdentifier: UTType.plainText.identifier, options: nil) { item, _ in
        if let str = item as? String {
          continuation.resume(returning: str)
        } else if let data = item as? Data, let str = String(data: data, encoding: .utf8) {
          continuation.resume(returning: str)
        } else {
          continuation.resume(returning: nil)
        }
      }
    }
  }

  private func stageFileItem(
    provider: NSItemProvider,
    typeIdentifier: String,
    batchDir: URL,
    index: Int,
    forceImage: Bool,
    usedNames: inout Set<String>
  ) async -> ShareManifestAttachment? {
    let preferredUTType = provider.registeredTypeIdentifiers
      .compactMap { UTType($0) }
      .first { !$0.isDynamic && $0.preferredFilenameExtension != nil }
      ?? UTType(typeIdentifier)

    // First try file representation (zero-copy / streaming friendly for large files).
    if let tempFileCopy = await loadFileRepresentationCopy(
      provider: provider,
      typeIdentifier: typeIdentifier,
      batchDir: batchDir,
      index: index,
      preferredType: preferredUTType,
      forceImage: forceImage,
      usedNames: &usedNames
    ) {
      return tempFileCopy
    }

    // Fallback: loadItem for UIImage or Data or URL.
    let loaded: Any? = await withCheckedContinuation { continuation in
      provider.loadItem(forTypeIdentifier: typeIdentifier, options: nil) { item, _ in
        continuation.resume(returning: item)
      }
    }

    if let fileURL = loaded as? URL, fileURL.isFileURL {
      return stageLocalFileURL(
        fileURL,
        batchDir: batchDir,
        index: index,
        preferredType: preferredUTType,
        forceImage: forceImage,
        usedNames: &usedNames
      )
    }

    if let image = loaded as? UIImage {
      let data: Data
      let ext: String
      let mime: String
      if let png = image.pngData() {
        data = png
        ext = "png"
        mime = "image/png"
      } else if let jpg = image.jpegData(compressionQuality: 0.9) {
        data = jpg
        ext = "jpg"
        mime = "image/jpeg"
      } else {
        return nil
      }
      let baseName = provider.suggestedName.map { "\($0).\(ext)" } ?? "image_\(index + 1).\(ext)"
      return stageData(
        data,
        rawName: baseName,
        batchDir: batchDir,
        index: index,
        mimeType: mime,
        isImage: true,
        usedNames: &usedNames
      )
    }

    if let data = loaded as? Data {
      let ext = preferredUTType?.preferredFilenameExtension ?? (forceImage ? "png" : "bin")
      let baseName = provider.suggestedName.map { Self.ensureExtension($0, ext: ext) }
        ?? "shared_\(index + 1).\(ext)"
      let mime = preferredUTType?.preferredMIMEType
      let isImg = forceImage || (mime?.hasPrefix("image/") == true)
      return stageData(
        data,
        rawName: baseName,
        batchDir: batchDir,
        index: index,
        mimeType: mime,
        isImage: isImg,
        usedNames: &usedNames
      )
    }

    return nil
  }

  private func loadFileRepresentationCopy(
    provider: NSItemProvider,
    typeIdentifier: String,
    batchDir: URL,
    index: Int,
    preferredType: UTType?,
    forceImage: Bool,
    usedNames: inout Set<String>
  ) async -> ShareManifestAttachment? {
    // Capture a copy synchronously inside the completion handler because iOS
    // deletes the temporary file as soon as the closure returns.
    let suggestedName = provider.suggestedName
    let copiedInfo: (tempURL: URL, originalName: String, sizeBytes: Int64)? =
      await withCheckedContinuation { continuation in
        provider.loadFileRepresentation(forTypeIdentifier: typeIdentifier) { url, _ in
          guard let sourceURL = url else {
            continuation.resume(returning: nil)
            return
          }
          let fm = FileManager.default
          let size = (try? fm.attributesOfItem(atPath: sourceURL.path)[.size] as? NSNumber)?.int64Value ?? 0
          if size > Self.maxFileBytes {
            continuation.resume(returning: nil)
            return
          }
          let stagingURL = batchDir.appendingPathComponent(".tmp_\(UUID().uuidString)")
          do {
            try fm.copyItem(at: sourceURL, to: stagingURL)
            let originalName = sourceURL.lastPathComponent.isEmpty
              ? (suggestedName ?? "shared_\(index + 1)")
              : sourceURL.lastPathComponent
            let actualSize = (try? fm.attributesOfItem(atPath: stagingURL.path)[.size] as? NSNumber)?.int64Value ?? size
            continuation.resume(returning: (stagingURL, originalName, actualSize))
          } catch {
            try? fm.removeItem(at: stagingURL)
            continuation.resume(returning: nil)
          }
        }
      }

    guard let info = copiedInfo else { return nil }
    let safeName = Self.deduplicateFileName(
      Self.sanitizeFileName(info.originalName, index: index, fallbackExt: preferredType?.preferredFilenameExtension),
      usedNames: &usedNames
    )
    let destURL = batchDir.appendingPathComponent(safeName)
    do {
      try FileManager.default.moveItem(at: info.tempURL, to: destURL)
    } catch {
      try? FileManager.default.removeItem(at: info.tempURL)
      return nil
    }
    let resolvedType = UTType(filenameExtension: destURL.pathExtension) ?? preferredType
    let mime = resolvedType?.preferredMIMEType
    let isImage = forceImage
      || (resolvedType?.conforms(to: .image) == true)
      || (mime?.hasPrefix("image/") == true)

    return ShareManifestAttachment(
      id: UUID().uuidString,
      fileName: safeName,
      relativePath: safeName,
      sizeBytes: info.sizeBytes,
      mimeType: mime,
      isImage: isImage
    )
  }

  private func stageLocalFileURL(
    _ sourceURL: URL,
    batchDir: URL,
    index: Int,
    preferredType: UTType?,
    forceImage: Bool,
    usedNames: inout Set<String>
  ) -> ShareManifestAttachment? {
    let accessed = sourceURL.startAccessingSecurityScopedResource()
    defer {
      if accessed {
        sourceURL.stopAccessingSecurityScopedResource()
      }
    }
    let fm = FileManager.default
    let size = (try? fm.attributesOfItem(atPath: sourceURL.path)[.size] as? NSNumber)?.int64Value ?? 0
    guard size <= Self.maxFileBytes else { return nil }

    let rawName = sourceURL.lastPathComponent.isEmpty
      ? "shared_\(index + 1)"
      : sourceURL.lastPathComponent
    let safeName = Self.deduplicateFileName(
      Self.sanitizeFileName(rawName, index: index, fallbackExt: preferredType?.preferredFilenameExtension),
      usedNames: &usedNames
    )
    let destURL = batchDir.appendingPathComponent(safeName)
    do {
      try fm.copyItem(at: sourceURL, to: destURL)
    } catch {
      return nil
    }
    let actualSize = (try? fm.attributesOfItem(atPath: destURL.path)[.size] as? NSNumber)?.int64Value ?? size
    let resolvedType = UTType(filenameExtension: destURL.pathExtension) ?? preferredType
    let mime = resolvedType?.preferredMIMEType
    let isImage = forceImage
      || (resolvedType?.conforms(to: .image) == true)
      || (mime?.hasPrefix("image/") == true)

    return ShareManifestAttachment(
      id: UUID().uuidString,
      fileName: safeName,
      relativePath: safeName,
      sizeBytes: actualSize,
      mimeType: mime,
      isImage: isImage
    )
  }

  private func stageData(
    _ data: Data,
    rawName: String,
    batchDir: URL,
    index: Int,
    mimeType: String?,
    isImage: Bool,
    usedNames: inout Set<String>
  ) -> ShareManifestAttachment? {
    guard Int64(data.count) <= Self.maxFileBytes else { return nil }
    let safeName = Self.deduplicateFileName(
      Self.sanitizeFileName(rawName, index: index, fallbackExt: nil),
      usedNames: &usedNames
    )
    let destURL = batchDir.appendingPathComponent(safeName)
    do {
      try data.write(to: destURL, options: .atomic)
    } catch {
      return nil
    }
    return ShareManifestAttachment(
      id: UUID().uuidString,
      fileName: safeName,
      relativePath: safeName,
      sizeBytes: Int64(data.count),
      mimeType: mimeType,
      isImage: isImage
    )
  }

  // MARK: - Open Host App

  @MainActor
  private func openHostApp(batchId: String) async {
    var components = URLComponents()
    components.scheme = "tunn"
    components.host = "share"
    components.queryItems = [URLQueryItem(name: "batch", value: batchId)]
    guard let url = components.url else { return }

    // UIApplication.open(_:options:completionHandler:) is marked
    // NS_EXTENSION_UNAVAILABLE_IOS, so dispatch dynamically via IMP to stay
    // compatible with APPLICATION_EXTENSION_API_ONLY = YES and iOS 18+.
    let selector = NSSelectorFromString("openURL:options:completionHandler:")
    var responder: UIResponder? = self
    while let current = responder {
      if let application = current as? UIApplication,
        application.responds(to: selector),
        let imp = application.method(for: selector)
      {
        typealias OpenURLFunc = @convention(c) (
          AnyObject,
          Selector,
          NSURL,
          NSDictionary,
          (@convention(block) (Bool) -> Void)?
        ) -> Void
        let openFunc = unsafeBitCast(imp, to: OpenURLFunc.self)
        await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
          openFunc(application, selector, url as NSURL, NSDictionary()) { _ in
            continuation.resume()
          }
        }
        return
      }
      responder = current.next
    }
  }

  @MainActor
  private func finishWithSuccess() {
    extensionContext?.completeRequest(returningItems: nil)
  }

  @MainActor
  private func finishWithCancel() {
    let error = NSError(
      domain: "sh.tunn.share",
      code: 1,
      userInfo: [NSLocalizedDescriptionKey: "Nothing to share"]
    )
    extensionContext?.cancelRequest(withError: error)
  }

  // MARK: - Filename & URL Helpers

  private static func isSingleHttpUrl(_ value: String) -> Bool {
    guard !value.contains(where: { $0.isWhitespace }),
      let url = URL(string: value),
      let scheme = url.scheme?.lowercased(),
      scheme == "http" || scheme == "https",
      let host = url.host,
      !host.isEmpty
    else {
      return false
    }
    return true
  }

  private static func ensureExtension(_ name: String, ext: String) -> String {
    if name.contains(".") { return name }
    return "\(name).\(ext)"
  }

  private static func sanitizeFileName(_ raw: String, index: Int, fallbackExt: String?) -> String {
    var cleaned = raw
      .replacingOccurrences(of: "/", with: "_")
      .replacingOccurrences(of: "\\", with: "_")
      .replacingOccurrences(of: "\0", with: "")
      .trimmingCharacters(in: .whitespacesAndNewlines)
    while cleaned.hasPrefix(".") {
      cleaned.removeFirst()
    }
    if cleaned.isEmpty || cleaned == "." || cleaned == ".." {
      if let ext = fallbackExt, !ext.isEmpty {
        return "shared_\(index + 1).\(ext)"
      }
      return "shared_\(index + 1)"
    }
    if cleaned.count > maxFileNameLength {
      let ns = cleaned as NSString
      let ext = ns.pathExtension
      if !ext.isEmpty && ext.count <= 10 {
        let stemLen = maxFileNameLength - ext.count - 1
        let stem = String(ns.deletingPathExtension.prefix(max(1, stemLen)))
        return "\(stem).\(ext)"
      }
      return String(cleaned.prefix(maxFileNameLength))
    }
    return cleaned
  }

  private static func deduplicateFileName(_ candidate: String, usedNames: inout Set<String>) -> String {
    let lower = candidate.lowercased()
    if usedNames.insert(lower).inserted {
      return candidate
    }
    let ns = candidate as NSString
    let ext = ns.pathExtension
    let stem = ext.isEmpty ? candidate : ns.deletingPathExtension
    var counter = 2
    while true {
      let next = ext.isEmpty ? "\(stem)_\(counter)" : "\(stem)_\(counter).\(ext)"
      if usedNames.insert(next.lowercased()).inserted {
        return next
      }
      counter += 1
    }
  }
}

private struct ShareManifest: Encodable {
  let batchId: String
  let sharedText: String?
  let sharedUrl: String?
  let attachments: [ShareManifestAttachment]
}

private struct ShareManifestAttachment: Encodable {
  let id: String
  let fileName: String
  let relativePath: String
  let sizeBytes: Int64
  let mimeType: String?
  let isImage: Bool
}
