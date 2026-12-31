import UIKit
import UniformTypeIdentifiers

/// Lightweight Share Extension controller that stages incoming text, URLs,
/// images, and files into the shared App Group container and hands off to the
/// host app via `tunn://share?batch=<batchId>`.
final class ShareViewController: UIViewController {
  private enum FileStageOutcome {
    case staged(ShareManifestAttachment)
    case rejected
    case unavailable
  }

  private static let maxAttachments = 10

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

  private func processIncomingShare() async {
    guard let containerURL = FileManager.default.containerURL(
      forSecurityApplicationGroupIdentifier: ShareStaging.appGroupID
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
    let rootURL = containerURL
      .appendingPathComponent(ShareStaging.sharedIncomingDirName, isDirectory: true)
    let batchDir = rootURL.appendingPathComponent(batchId, isDirectory: true)

    let fm = FileManager.default
    do {
      try ShareStaging.ensureSharedIncomingDirectory(at: rootURL, fileManager: fm)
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
        if let staged = await stageFileURLItem(
          provider: provider,
          batchDir: batchDir,
          index: index,
          usedNames: &usedNames
        ) {
          attachments.append(staged)
        }
      } else if provider.hasItemConformingToTypeIdentifier(UTType.url.identifier) {
        if let url = await loadURL(from: provider) {
          if url.isFileURL {
            if case .staged(let staged) = stageLocalFileURL(
              url,
              batchDir: batchDir,
              index: index,
              preferredType: ShareStaging.preferredUTType(for: provider.registeredTypeIdentifiers),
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
    let manifestURL = batchDir.appendingPathComponent(ShareStaging.manifestFileName)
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

  private func loadURL(
    from provider: NSItemProvider,
    typeIdentifier: String = UTType.url.identifier
  ) async -> URL? {
    await withCheckedContinuation { continuation in
      provider.loadItem(forTypeIdentifier: typeIdentifier, options: nil) { item, _ in
        continuation.resume(returning: ShareStaging.extractURL(from: item))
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

  private func stageFileURLItem(
    provider: NSItemProvider,
    batchDir: URL,
    index: Int,
    usedNames: inout Set<String>
  ) async -> ShareManifestAttachment? {
    let preferredUTType = ShareStaging.preferredUTType(for: provider.registeredTypeIdentifiers)

    if let fileURL = await loadURL(from: provider, typeIdentifier: UTType.fileURL.identifier),
      fileURL.isFileURL
    {
      switch stageLocalFileURL(
        fileURL,
        batchDir: batchDir,
        index: index,
        preferredType: preferredUTType,
        forceImage: false,
        usedNames: &usedNames
      ) {
      case .staged(let staged):
        return staged
      case .rejected:
        return nil
      case .unavailable:
        break
      }
    }

    if let contentTypeID = ShareStaging.preferredContentTypeIdentifier(
      for: provider.registeredTypeIdentifiers
    ) {
      return await stageFileItem(
        provider: provider,
        typeIdentifier: contentTypeID,
        batchDir: batchDir,
        index: index,
        forceImage: false,
        usedNames: &usedNames
      )
    }

    return nil
  }

  private func stageFileItem(
    provider: NSItemProvider,
    typeIdentifier: String,
    batchDir: URL,
    index: Int,
    forceImage: Bool,
    usedNames: inout Set<String>
  ) async -> ShareManifestAttachment? {
    let preferredUTType = ShareStaging.preferredUTType(
      for: provider.registeredTypeIdentifiers,
      fallbackTypeIdentifier: typeIdentifier
    )

    let isURLReferenceType = ShareStaging.isURLReferenceTypeIdentifier(typeIdentifier)

    // First try file representation (zero-copy / streaming friendly for large files).
    // Never request file representation for URL-reference types (`public.file-url`, `public.url`):
    // iOS serializes the NSURL reference itself as a binary plist named "file URL".
    if !isURLReferenceType {
      switch await loadFileRepresentationCopy(
        provider: provider,
        typeIdentifier: typeIdentifier,
        batchDir: batchDir,
        index: index,
        preferredType: preferredUTType,
        forceImage: forceImage,
        usedNames: &usedNames
      ) {
      case .staged(let staged):
        return staged
      case .rejected:
        return nil
      case .unavailable:
        break
      }
    }

    // Fallback: loadItem for UIImage or Data or URL.
    let loaded: Any? = await withCheckedContinuation { continuation in
      provider.loadItem(forTypeIdentifier: typeIdentifier, options: nil) { item, _ in
        continuation.resume(returning: item)
      }
    }

    if let fileURL = (isURLReferenceType ? ShareStaging.extractURL(from: loaded) : loaded as? URL),
      fileURL.isFileURL
    {
      switch stageLocalFileURL(
        fileURL,
        batchDir: batchDir,
        index: index,
        preferredType: preferredUTType,
        forceImage: forceImage,
        usedNames: &usedNames
      ) {
      case .staged(let staged):
        return staged
      case .rejected, .unavailable:
        return nil
      }
    }

    if let image = loaded as? UIImage {
      return autoreleasepool {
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
    }

    if let data = loaded as? Data {
      return autoreleasepool {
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
  ) async -> FileStageOutcome {
    // Capture a copy synchronously inside the completion handler because iOS
    // deletes the temporary file as soon as the closure returns.
    let suggestedName = provider.suggestedName
    let copyOutcome: (result: ShareStaging.RegularFileCopyResult, originalName: String?) =
      await withCheckedContinuation { continuation in
        provider.loadFileRepresentation(forTypeIdentifier: typeIdentifier) { url, _ in
          guard let sourceURL = url else {
            continuation.resume(returning: (.unavailable, nil))
            return
          }
          let originalName = sourceURL.lastPathComponent.isEmpty
            ? (suggestedName ?? "shared_\(index + 1)")
            : sourceURL.lastPathComponent
          let result = ShareStaging.copyRegularFileToTemp(from: sourceURL, into: batchDir)
          continuation.resume(returning: (result, originalName))
        }
      }

    switch copyOutcome.result {
    case .unavailable:
      return .unavailable
    case .rejected:
      return .rejected
    case .copied(let tempURL, let sizeBytes):
      let rawName = copyOutcome.originalName ?? (suggestedName ?? "shared_\(index + 1)")
      guard let attachment = ShareStaging.finalizeStagedFile(
        tempURL: tempURL,
        rawName: rawName,
        sizeBytes: sizeBytes,
        batchDir: batchDir,
        index: index,
        preferredType: preferredType,
        forceImage: forceImage,
        usedNames: &usedNames
      ) else {
        return .rejected
      }
      return .staged(attachment)
    }
  }

  private func stageLocalFileURL(
    _ sourceURL: URL,
    batchDir: URL,
    index: Int,
    preferredType: UTType?,
    forceImage: Bool,
    usedNames: inout Set<String>
  ) -> FileStageOutcome {
    let accessed = sourceURL.startAccessingSecurityScopedResource()
    defer {
      if accessed {
        sourceURL.stopAccessingSecurityScopedResource()
      }
    }

    switch ShareStaging.copyRegularFileToTemp(from: sourceURL, into: batchDir) {
    case .unavailable:
      return .unavailable
    case .rejected:
      return .rejected
    case .copied(let tempURL, let sizeBytes):
      let rawName = sourceURL.lastPathComponent.isEmpty
        ? "shared_\(index + 1)"
        : sourceURL.lastPathComponent
      guard let attachment = ShareStaging.finalizeStagedFile(
        tempURL: tempURL,
        rawName: rawName,
        sizeBytes: sizeBytes,
        batchDir: batchDir,
        index: index,
        preferredType: preferredType,
        forceImage: forceImage,
        usedNames: &usedNames
      ) else {
        return .rejected
      }
      return .staged(attachment)
    }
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
    guard !ShareStaging.exceedsSizeCap(Int64(data.count)) else { return nil }
    let safeName = ShareStaging.deduplicateFileName(
      ShareStaging.sanitizeFileName(rawName, index: index, fallbackExt: nil),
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
}
