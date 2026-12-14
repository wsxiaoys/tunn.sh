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
  static let sharedIncomingDirName = "shared_incoming"
  static let manifestFileName = "manifest.json"
  static let maxFileBytes: Int64 = 100 * 1024 * 1024 // 100 MiB
  static let maxFileNameLength = 120

  private static let shareExtensionSuffix = ".ShareExtension"
  private static let defaultBundleIdentifier = "sh.tunn.app"

  /// Resolves the shared App Group identifier for both the host app and
  /// `TunnShareExtension` (dropping a trailing `.ShareExtension` suffix when
  /// running inside the extension).
  static var appGroupID: String {
    appGroupID(forBundleIdentifier: Bundle.main.bundleIdentifier)
  }

  static func appGroupID(forBundleIdentifier bundleID: String?) -> String {
    let resolved = bundleID ?? defaultBundleIdentifier
    let hostBundleID = resolved.hasSuffix(shareExtensionSuffix)
      ? String(resolved.dropLast(shareExtensionSuffix.count))
      : resolved
    return "group.\(hostBundleID)"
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

  /// Deduplicates a sanitized filename case-insensitively within a batch,
  /// appending `_2`, `_3`, ... before any extension.
  static func deduplicateFileName(_ candidate: String, usedNames: inout Set<String>) -> String {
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
