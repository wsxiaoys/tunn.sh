import Foundation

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
}
