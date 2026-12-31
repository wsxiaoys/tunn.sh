import Foundation
import UniformTypeIdentifiers

/// Shared manifest and pure staging helpers compiled into both the host
/// `Runner` app and `TunnShareExtension` (plus `RunnerTests`).
struct ShareManifest: Codable, Equatable {
  let batchId: String
  let sharedText: String?
  let sharedUrl: String?
  let attachments: [ShareManifestAttachment]
}

struct ShareManifestAttachment: Codable, Equatable {
  let id: String
  let fileName: String
  let relativePath: String
  let sizeBytes: Int64
  let mimeType: String?
  let isImage: Bool
}

enum ShareStaging {
  enum RegularFileCopyResult: Equatable, Sendable {
    case copied(tempURL: URL, sizeBytes: Int64)
    case rejected
    case unavailable
  }

  static let sharedIncomingDirName = "shared_incoming"
  static let manifestFileName = "manifest.json"
  static let maxFileBytes: Int64 = 100 * 1024 * 1024 // 100 MiB
  static let maxFileNameLength = 120

  /// Resolves the shared App Group identifier for both the host app and
  /// `TunnShareExtension` via `TunnAppIdentity`.
  static var appGroupID: String {
    TunnAppIdentity.appGroupID
  }

  static func appGroupID(forBundleIdentifier bundleID: String?) -> String {
    TunnAppIdentity.appGroupID(forBundleIdentifier: bundleID)
  }

  /// Returns `true` when `bytes` exceeds the per-file staging cap (accepts `<= cap`, rejects `> cap`).
  static func exceedsSizeCap(_ bytes: Int64, maxBytes: Int64 = maxFileBytes) -> Bool {
    bytes > maxBytes
  }

  /// Sanitizes an untrusted attachment filename so it cannot escape the batch
  /// directory or produce hidden/empty/overlong filenames.
  static func sanitizeFileName(_ raw: String, index: Int, fallbackExt: String?) -> String {
    var cleaned = raw
      .replacingOccurrences(of: "/", with: "_")
      .replacingOccurrences(of: "\\", with: "_")
      .replacingOccurrences(of: "\0", with: "")
      .trimmingCharacters(in: .whitespacesAndNewlines)
    while cleaned.hasPrefix(".") {
      cleaned.removeFirst()
    }
    cleaned = cleaned.replacingOccurrences(
      of: "[\r\n\t]+",
      with: "_",
      options: .regularExpression
    )
    if cleaned.isEmpty || cleaned == "." || cleaned == ".." {
      if let ext = fallbackExt, !ext.isEmpty {
        return "shared_\(index + 1).\(ext)"
      }
      return "shared_\(index + 1)"
    }
    if cleaned.count > maxFileNameLength {
      let ns = cleaned as NSString
      let ext = ns.pathExtension
      if !ext.isEmpty && ext.count <= 11 {
        let stemLen = maxFileNameLength - ext.count - 1
        let stem = String(ns.deletingPathExtension.prefix(max(1, stemLen)))
        return "\(stem).\(ext)"
      }
      return String(cleaned.prefix(maxFileNameLength))
    }
    return cleaned
  }

  /// Deduplicates a sanitized filename case-insensitively within a batch,
  /// unconditionally reserving `manifest.json` and appending `_2`, `_3`, ...
  /// before any extension.
  static func deduplicateFileName(_ candidate: String, usedNames: inout Set<String>) -> String {
    usedNames.insert(manifestFileName.lowercased())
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

  /// Dereferences `sourceURL` (so legitimate file-provider symlinks to regular
  /// files succeed without copying a symlink into `batchDir`), verifies the
  /// resolved target is a regular file within `maxBytes`, copies the resolved
  /// target bytes into a `.tmp_*` file in `batchDir`, and re-verifies the copied
  /// file via `lstat` against TOCTOU swaps.
  static func copyRegularFileToTemp(
    from sourceURL: URL,
    into batchDir: URL,
    maxBytes: Int64 = maxFileBytes,
    fileManager: FileManager = .default
  ) -> RegularFileCopyResult {
    guard sourceURL.isFileURL else {
      return .unavailable
    }
    let resolvedURL = sourceURL.resolvingSymlinksInPath()
    let attrs: [FileAttributeKey: Any]
    do {
      attrs = try fileManager.attributesOfItem(atPath: resolvedURL.path)
    } catch {
      if let sourceAttrs = try? fileManager.attributesOfItem(atPath: sourceURL.path),
        (sourceAttrs[.type] as? FileAttributeType) == .typeSymbolicLink
      {
        return .rejected
      }
      return .unavailable
    }

    guard (attrs[.type] as? FileAttributeType) == .typeRegular,
      let sizeBytes = (attrs[.size] as? NSNumber)?.int64Value,
      sizeBytes >= 0,
      !exceedsSizeCap(sizeBytes, maxBytes: maxBytes)
    else {
      return .rejected
    }

    let tempURL = batchDir.appendingPathComponent(".tmp_\(UUID().uuidString)")
    do {
      try fileManager.copyItem(at: resolvedURL, to: tempURL)
    } catch {
      try? fileManager.removeItem(at: tempURL)
      return .unavailable
    }

    guard let copiedAttrs = try? fileManager.attributesOfItem(atPath: tempURL.path),
      (copiedAttrs[.type] as? FileAttributeType) == .typeRegular,
      let actualSize = (copiedAttrs[.size] as? NSNumber)?.int64Value,
      actualSize >= 0,
      !exceedsSizeCap(actualSize, maxBytes: maxBytes)
    else {
      try? fileManager.removeItem(at: tempURL)
      return .rejected
    }

    return .copied(tempURL: tempURL, sizeBytes: actualSize)
  }

  /// Sanitizes and deduplicates `rawName`, moves `tempURL` into `batchDir`, and
  /// constructs the resulting `ShareManifestAttachment`. Always removes `tempURL`
  /// if moving fails.
  static func finalizeStagedFile(
    tempURL: URL,
    rawName: String,
    sizeBytes: Int64,
    batchDir: URL,
    index: Int,
    preferredType: UTType?,
    forceImage: Bool,
    usedNames: inout Set<String>,
    fileManager: FileManager = .default
  ) -> ShareManifestAttachment? {
    let safeName = deduplicateFileName(
      sanitizeFileName(rawName, index: index, fallbackExt: preferredType?.preferredFilenameExtension),
      usedNames: &usedNames
    )
    let destURL = batchDir.appendingPathComponent(safeName)
    do {
      try fileManager.moveItem(at: tempURL, to: destURL)
    } catch {
      try? fileManager.removeItem(at: tempURL)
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
      sizeBytes: sizeBytes,
      mimeType: mime,
      isImage: isImage
    )
  }

  /// Strictly resolves a staged attachment inside `batchDir` for host-app handoff.
  /// Rejects traversal, NUL bytes, `manifest.json`, leaf symlinks, directories or
  /// other non-regular files, oversized files, and canonical escapes.
  static func resolveStagedAttachmentURL(
    relativePath: String,
    in batchDir: URL,
    maxBytes: Int64 = maxFileBytes,
    fileManager: FileManager = .default
  ) -> (url: URL, sizeBytes: Int64)? {
    guard batchDir.isFileURL,
      !relativePath.isEmpty,
      relativePath != ".",
      relativePath != "..",
      !relativePath.contains("/"),
      !relativePath.contains("\\"),
      !relativePath.contains("\0"),
      relativePath.lowercased() != manifestFileName.lowercased()
    else {
      return nil
    }

    let canonicalBatchDir = batchDir.resolvingSymlinksInPath().standardizedFileURL
    let candidateURL = canonicalBatchDir.appendingPathComponent(relativePath, isDirectory: false)
    guard candidateURL.standardizedFileURL.deletingLastPathComponent().path == canonicalBatchDir.path else {
      return nil
    }

    guard let attrs = try? fileManager.attributesOfItem(atPath: candidateURL.path),
      (attrs[.type] as? FileAttributeType) == .typeRegular,
      let sizeBytes = (attrs[.size] as? NSNumber)?.int64Value,
      sizeBytes >= 0,
      !exceedsSizeCap(sizeBytes, maxBytes: maxBytes)
    else {
      return nil
    }

    let canonicalCandidate = candidateURL.resolvingSymlinksInPath().standardizedFileURL
    guard canonicalCandidate.deletingLastPathComponent().path == canonicalBatchDir.path else {
      return nil
    }

    return (candidateURL, sizeBytes)
  }

  /// Extracts a `URL` from an `NSItemProvider.loadItem` payload, supporting
  /// `URL`, `String`, UTF-8 `Data`, Apple binary/XML property list `NSURL`
  /// representations (`[urlString, baseURLString, ...]`), and `NSKeyedArchiver`
  /// archived `NSURL` data.
  static func extractURL(from item: Any?) -> URL? {
    if let url = item as? URL {
      return url
    }
    if let str = item as? String {
      let trimmed = str.trimmingCharacters(in: .whitespacesAndNewlines)
      return trimmed.isEmpty ? nil : URL(string: trimmed)
    }
    guard let data = item as? Data, !data.isEmpty else {
      return nil
    }

    var format = PropertyListSerialization.PropertyListFormat.binary
    if let plist = try? PropertyListSerialization.propertyList(
      from: data,
      options: [],
      format: &format
    ),
      format == .binary || format == .xml
    {
      if let array = plist as? [Any],
        let firstRaw = array.first as? String
      {
        let first = firstRaw.trimmingCharacters(in: .whitespacesAndNewlines)
        if !first.isEmpty {
          if array.count > 1,
            let baseRaw = array[1] as? String
          {
            let baseStr = baseRaw.trimmingCharacters(in: .whitespacesAndNewlines)
            if !baseStr.isEmpty, let base = URL(string: baseStr) {
              return URL(string: first, relativeTo: base)?.absoluteURL ?? URL(string: first)
            }
          }
          return URL(string: first)
        }
        return nil
      }
      if let str = plist as? String {
        let trimmed = str.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? nil : URL(string: trimmed)
      }
      if let archived = try? NSKeyedUnarchiver.unarchivedObject(ofClass: NSURL.self, from: data) as URL? {
        return archived
      }
      return nil
    }

    if let str = String(data: data, encoding: .utf8) {
      let trimmed = str.trimmingCharacters(in: .whitespacesAndNewlines)
      return trimmed.isEmpty ? nil : URL(string: trimmed)
    }

    return nil
  }

  static func isURLReferenceType(_ type: UTType) -> Bool {
    type.conforms(to: .url)
  }

  static func isURLReferenceTypeIdentifier(_ typeIdentifier: String) -> Bool {
    UTType(typeIdentifier).map(isURLReferenceType) ?? false
  }

  /// Picks the best concrete content type identifier from an item provider's
  /// registered UTIs, excluding URL-reference types (`public.file-url`,
  /// `public.url`).
  static func preferredContentTypeIdentifier(for registeredTypeIdentifiers: [String]) -> String? {
    let candidates: [(id: String, type: UTType)] = registeredTypeIdentifiers.compactMap { id in
      guard let type = UTType(id),
        !isURLReferenceType(type),
        type.conforms(to: .data) || type.conforms(to: .content)
      else {
        return nil
      }
      return (id, type)
    }

    if let concrete = candidates.first(where: {
      !$0.type.isDynamic && $0.type.preferredFilenameExtension != nil
    }) {
      return concrete.id
    }
    return candidates.first?.id
  }

  /// Picks a non-dynamic `UTType` with a preferred filename extension while
  /// excluding URL-reference types (`public.file-url`, `public.url`), falling
  /// back to `fallbackTypeIdentifier` only if it is not a URL-reference type.
  static func preferredUTType(
    for registeredTypeIdentifiers: [String],
    fallbackTypeIdentifier: String? = nil
  ) -> UTType? {
    if let match = registeredTypeIdentifiers
      .compactMap(UTType.init)
      .first(where: {
        !isURLReferenceType($0) && !$0.isDynamic && $0.preferredFilenameExtension != nil
      })
    {
      return match
    }
    if let fallback = fallbackTypeIdentifier.flatMap(UTType.init),
      !isURLReferenceType(fallback)
    {
      return fallback
    }
    return nil
  }
}
