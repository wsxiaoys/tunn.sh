import Foundation
import UniformTypeIdentifiers
import XCTest

final class ShareStagingTests: XCTestCase {
  func testSanitizeFileNamePreventsPathTraversal() {
    let batchDir = URL(fileURLWithPath: "/tmp/tunn-share-test/shared_incoming/batch-1", isDirectory: true)
      .standardizedFileURL
    let craftedNames = [
      "../../../etc/passwd",
      "..\\..\\evil.txt",
      "foo/../../bar.txt",
      "../..//secret\0.key",
      "/etc/shadow",
      "C:\\Windows\\System32\\cmd.exe",
    ]

    for (index, raw) in craftedNames.enumerated() {
      let safe = ShareStaging.sanitizeFileName(raw, index: index, fallbackExt: "bin")
      XCTAssertFalse(safe.isEmpty, "sanitized name must not be empty for \(raw)")
      XCTAssertFalse(safe.contains("/"), "sanitized name must not contain '/': \(safe)")
      XCTAssertFalse(safe.contains("\\"), "sanitized name must not contain '\\': \(safe)")
      XCTAssertFalse(safe.contains("\0"), "sanitized name must not contain NUL: \(safe)")
      XCTAssertFalse(safe.hasPrefix("."), "sanitized name must not start with '.': \(safe)")

      let resolved = batchDir.appendingPathComponent(safe).standardizedFileURL
      XCTAssertTrue(
        resolved.path.hasPrefix(batchDir.path + "/"),
        "resolved path \(resolved.path) escaped batch dir \(batchDir.path) for \(raw)"
      )
      XCTAssertEqual(
        resolved.deletingLastPathComponent(),
        batchDir,
        "resolved file must remain a direct child of batch dir for \(raw)"
      )
    }
  }

  func testSanitizeFileNameFallbacksAndLeadingDots() {
    XCTAssertEqual(ShareStaging.sanitizeFileName("", index: 0, fallbackExt: nil), "shared_1")
    XCTAssertEqual(ShareStaging.sanitizeFileName("   \n\t ", index: 1, fallbackExt: nil), "shared_2")
    XCTAssertEqual(ShareStaging.sanitizeFileName(".", index: 2, fallbackExt: nil), "shared_3")
    XCTAssertEqual(ShareStaging.sanitizeFileName("..", index: 3, fallbackExt: nil), "shared_4")
    XCTAssertEqual(ShareStaging.sanitizeFileName("...", index: 4, fallbackExt: "png"), "shared_5.png")
    XCTAssertEqual(ShareStaging.sanitizeFileName("", index: 0, fallbackExt: "txt"), "shared_1.txt")
    XCTAssertEqual(ShareStaging.sanitizeFileName("..", index: 0, fallbackExt: ""), "shared_1")

    XCTAssertEqual(ShareStaging.sanitizeFileName(".env", index: 0, fallbackExt: nil), "env")
    XCTAssertEqual(ShareStaging.sanitizeFileName("..hidden.txt", index: 0, fallbackExt: nil), "hidden.txt")
    XCTAssertEqual(ShareStaging.sanitizeFileName("report\0.pdf", index: 0, fallbackExt: nil), "report.pdf")
    XCTAssertEqual(
      ShareStaging.sanitizeFileName("report\n\t2026\r\nfinal.pdf", index: 0, fallbackExt: nil),
      "report_2026_final.pdf"
    )
  }

  func testSanitizeFileNameCapsLengthPreservingShortExtension() {
    let longStem = String(repeating: "a", count: 200)
    let withShortExt = ShareStaging.sanitizeFileName("\(longStem).png", index: 0, fallbackExt: nil)
    XCTAssertEqual(withShortExt.count, ShareStaging.maxFileNameLength)
    XCTAssertTrue(withShortExt.hasSuffix(".png"))

    let noExt = ShareStaging.sanitizeFileName(longStem, index: 0, fallbackExt: nil)
    XCTAssertEqual(noExt.count, ShareStaging.maxFileNameLength)

    let maxPreservedExt = String(repeating: "x", count: 11)
    let withMaxPreservedExt = ShareStaging.sanitizeFileName(
      "\(longStem).\(maxPreservedExt)",
      index: 0,
      fallbackExt: nil
    )
    XCTAssertEqual(withMaxPreservedExt.count, ShareStaging.maxFileNameLength)
    XCTAssertTrue(withMaxPreservedExt.hasSuffix(".\(maxPreservedExt)"))

    let longExt = String(repeating: "x", count: 12)
    let withLongExt = ShareStaging.sanitizeFileName("\(longStem).\(longExt)", index: 0, fallbackExt: nil)
    XCTAssertEqual(withLongExt.count, ShareStaging.maxFileNameLength)
    XCTAssertFalse(withLongExt.hasSuffix(".\(longExt)"))
  }

  func testDeduplicateFileNameAppendsIncrementingSuffixCaseInsensitively() {
    var used: Set<String> = []
    XCTAssertEqual(ShareStaging.deduplicateFileName("photo.png", usedNames: &used), "photo.png")
    XCTAssertEqual(ShareStaging.deduplicateFileName("photo.png", usedNames: &used), "photo_2.png")
    XCTAssertEqual(ShareStaging.deduplicateFileName("PHOTO.PNG", usedNames: &used), "PHOTO_3.PNG")

    XCTAssertEqual(ShareStaging.deduplicateFileName("notes", usedNames: &used), "notes")
    XCTAssertEqual(ShareStaging.deduplicateFileName("notes", usedNames: &used), "notes_2")
    XCTAssertEqual(ShareStaging.deduplicateFileName("NOTES", usedNames: &used), "NOTES_3")
  }

  func testSizeCapDecisionAt100MiBBoundary() {
    let exactCap: Int64 = 100 * 1024 * 1024
    XCTAssertEqual(ShareStaging.maxFileBytes, exactCap)
    XCTAssertFalse(ShareStaging.exceedsSizeCap(0))
    XCTAssertFalse(ShareStaging.exceedsSizeCap(exactCap))
    XCTAssertTrue(ShareStaging.exceedsSizeCap(exactCap + 1))
  }

  func testAppGroupIDMatchesRunnerAndShareExtensionBundles() {
    XCTAssertEqual(
      ShareStaging.appGroupID(forBundleIdentifier: "sh.tunn.app"),
      "group.sh.tunn.app"
    )
    XCTAssertEqual(
      ShareStaging.appGroupID(forBundleIdentifier: "sh.tunn.app.ShareExtension"),
      "group.sh.tunn.app"
    )
    XCTAssertEqual(
      ShareStaging.appGroupID(forBundleIdentifier: "sh.tunn.ios-app.ShareExtension"),
      "group.sh.tunn.ios-app"
    )
    XCTAssertEqual(
      ShareStaging.appGroupID(forBundleIdentifier: nil),
      "group.sh.tunn.ios-app"
    )
  }

  func testShareManifestCodableRoundTripPreservesWireKeys() throws {
    let manifest = ShareManifest(
      batchId: "batch-42",
      sharedText: "hello world",
      sharedUrl: "https://example.com",
      attachments: [
        ShareManifestAttachment(
          id: "att-1",
          fileName: "photo.png",
          relativePath: "photo.png",
          sizeBytes: 1024,
          mimeType: "image/png",
          isImage: true
        ),
      ]
    )

    let data = try JSONEncoder().encode(manifest)
    let raw = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
    XCTAssertEqual(raw["batchId"] as? String, "batch-42")
    XCTAssertEqual(raw["sharedText"] as? String, "hello world")
    XCTAssertEqual(raw["sharedUrl"] as? String, "https://example.com")

    let decoded = try JSONDecoder().decode(ShareManifest.self, from: data)
    XCTAssertEqual(decoded, manifest)
  }

  func testExtractURLHandlesDirectURLStringAndUTF8Data() throws {
    let expected = try XCTUnwrap(URL(string: "file:///tmp/tunn-share-test/notes.md"))
    XCTAssertEqual(ShareStaging.extractURL(from: expected), expected)
    XCTAssertEqual(
      ShareStaging.extractURL(from: "  file:///tmp/tunn-share-test/notes.md\n "),
      expected
    )
    let utf8Data = Data(" \tfile:///tmp/tunn-share-test/notes.md\n".utf8)
    XCTAssertEqual(ShareStaging.extractURL(from: utf8Data), expected)

    // Regression: UTF-8 URLs containing `=` and `;` must not be misparsed as OpenStep ASCII plists.
    let semicolonURLString = "https://example.com/foo;bar=baz;"
    XCTAssertEqual(
      ShareStaging.extractURL(from: Data(semicolonURLString.utf8)),
      URL(string: semicolonURLString)
    )
  }

  func testExtractURLHandlesXMLPlistFileURLArray() throws {
    let fileURLString = "file:///tmp/tunn-share-test/xml-notes.md"
    let plistPayload: [Any] = [fileURLString, ""]
    let data = try PropertyListSerialization.data(
      fromPropertyList: plistPayload,
      format: .xml,
      options: 0
    )
    XCTAssertEqual(
      ShareStaging.extractURL(from: data),
      URL(string: fileURLString)
    )
  }

  func testExtractURLHandlesBinaryPlistFileURLArray() throws {
    let fileURLString = "file:///tmp/tunn-share-test/notes.md"
    let plistPayload: [Any] = [fileURLString, "", [String: Any]()]
    let data = try PropertyListSerialization.data(
      fromPropertyList: plistPayload,
      format: .binary,
      options: 0
    )
    XCTAssertEqual(
      ShareStaging.extractURL(from: data),
      URL(string: fileURLString)
    )
  }

  func testExtractURLHandlesBinaryPlistRelativeURLWithBase() throws {
    let plistPayload: [Any] = ["notes.md", "file:///tmp/tunn-share-test/"]
    let data = try PropertyListSerialization.data(
      fromPropertyList: plistPayload,
      format: .binary,
      options: 0
    )
    XCTAssertEqual(
      ShareStaging.extractURL(from: data),
      URL(string: "file:///tmp/tunn-share-test/notes.md")
    )
  }

  func testExtractURLHandlesBinaryPlistRootString() throws {
    let urlString = "https://example.com/docs/readme.md"
    let data = try PropertyListSerialization.data(
      fromPropertyList: urlString,
      format: .binary,
      options: 0
    )
    XCTAssertEqual(
      ShareStaging.extractURL(from: data),
      URL(string: urlString)
    )
  }

  func testExtractURLHandlesKeyedArchivedNSURL() throws {
    let original = try XCTUnwrap(NSURL(string: "file:///tmp/tunn-share-test/archive.md"))
    let archived = try NSKeyedArchiver.archivedData(
      withRootObject: original,
      requiringSecureCoding: true
    )
    XCTAssertEqual(
      ShareStaging.extractURL(from: archived),
      original as URL
    )
  }

  func testExtractURLReturnsNilForInvalidOrEmptyInputs() throws {
    XCTAssertNil(ShareStaging.extractURL(from: nil))
    XCTAssertNil(ShareStaging.extractURL(from: ""))
    XCTAssertNil(ShareStaging.extractURL(from: "   \n\t  "))
    XCTAssertNil(ShareStaging.extractURL(from: 42))
    XCTAssertNil(ShareStaging.extractURL(from: Data()))
    XCTAssertNil(ShareStaging.extractURL(from: Data([0xFF, 0xFE, 0xFD])))

    let nonURLPlist = try PropertyListSerialization.data(
      fromPropertyList: ["key": "value"],
      format: .binary,
      options: 0
    )
    XCTAssertNil(ShareStaging.extractURL(from: nonURLPlist))

    let emptyArrayPlist = try PropertyListSerialization.data(
      fromPropertyList: ["", ""],
      format: .binary,
      options: 0
    )
    XCTAssertNil(ShareStaging.extractURL(from: emptyArrayPlist))
  }

  func testPreferredContentTypeIdentifierExcludesURLReferences() {
    XCTAssertNil(
      ShareStaging.preferredContentTypeIdentifier(for: [UTType.fileURL.identifier])
    )
    XCTAssertNil(
      ShareStaging.preferredContentTypeIdentifier(for: [UTType.url.identifier])
    )
    XCTAssertEqual(
      ShareStaging.preferredContentTypeIdentifier(
        for: [UTType.fileURL.identifier, UTType.plainText.identifier]
      ),
      UTType.plainText.identifier
    )
    XCTAssertEqual(
      ShareStaging.preferredContentTypeIdentifier(
        for: [UTType.url.identifier, UTType.data.identifier]
      ),
      UTType.data.identifier
    )
    XCTAssertEqual(
      ShareStaging.preferredContentTypeIdentifier(
        for: [UTType.fileURL.identifier, UTType.pdf.identifier, UTType.data.identifier]
      ),
      UTType.pdf.identifier
    )
    XCTAssertEqual(
      ShareStaging.preferredContentTypeIdentifier(
        for: [UTType.fileURL.identifier, UTType.data.identifier, UTType.pdf.identifier]
      ),
      UTType.pdf.identifier
    )
    if let dynamicType = UTType(filenameExtension: "tunnunknown") {
      XCTAssertEqual(
        ShareStaging.preferredContentTypeIdentifier(
          for: [UTType.fileURL.identifier, dynamicType.identifier, UTType.pdf.identifier]
        ),
        UTType.pdf.identifier
      )
      XCTAssertEqual(
        ShareStaging.preferredContentTypeIdentifier(
          for: [UTType.fileURL.identifier, dynamicType.identifier]
        ),
        dynamicType.identifier
      )
    }
  }

  func testPreferredUTTypeExcludesURLReferencesAndFallbacks() {
    XCTAssertNil(
      ShareStaging.preferredUTType(for: [UTType.fileURL.identifier])
    )
    XCTAssertNil(
      ShareStaging.preferredUTType(
        for: [UTType.fileURL.identifier],
        fallbackTypeIdentifier: UTType.fileURL.identifier
      )
    )
    XCTAssertNil(
      ShareStaging.preferredUTType(
        for: [UTType.url.identifier],
        fallbackTypeIdentifier: UTType.url.identifier
      )
    )
    XCTAssertEqual(
      ShareStaging.preferredUTType(
        for: [UTType.fileURL.identifier, UTType.plainText.identifier]
      ),
      .plainText
    )
    XCTAssertEqual(
      ShareStaging.preferredUTType(
        for: [UTType.url.identifier, UTType.data.identifier],
        fallbackTypeIdentifier: UTType.data.identifier
      ),
      .data
    )
    XCTAssertEqual(
      ShareStaging.preferredUTType(
        for: [UTType.fileURL.identifier, UTType.pdf.identifier, UTType.data.identifier]
      ),
      .pdf
    )
    if let dynamicType = UTType(filenameExtension: "tunnunknown") {
      XCTAssertEqual(
        ShareStaging.preferredUTType(
          for: [UTType.fileURL.identifier, dynamicType.identifier, UTType.pdf.identifier]
        ),
        .pdf
      )
      XCTAssertNil(
        ShareStaging.preferredUTType(
          for: [UTType.fileURL.identifier, dynamicType.identifier]
        )
      )
    }
  }

  func testDeduplicateFileNameReservesManifestJSON() {
    var emptyUsed: Set<String> = []
    XCTAssertEqual(
      ShareStaging.deduplicateFileName("manifest.json", usedNames: &emptyUsed),
      "manifest_2.json"
    )
    XCTAssertEqual(
      ShareStaging.deduplicateFileName("manifest.json", usedNames: &emptyUsed),
      "manifest_3.json"
    )

    var upperUsed: Set<String> = []
    XCTAssertEqual(
      ShareStaging.deduplicateFileName("MANIFEST.JSON", usedNames: &upperUsed),
      "MANIFEST_2.JSON"
    )

    var preCollidingUsed: Set<String> = ["manifest_2.json"]
    XCTAssertEqual(
      ShareStaging.deduplicateFileName("manifest.json", usedNames: &preCollidingUsed),
      "manifest_3.json"
    )
  }

  private func makeTempDirectory() throws -> URL {
    let fm = FileManager.default
    let dir = fm.temporaryDirectory.appendingPathComponent(
      "tunn-share-staging-tests-\(UUID().uuidString)",
      isDirectory: true
    )
    try fm.createDirectory(at: dir, withIntermediateDirectories: true)
    addTeardownBlock {
      try? FileManager.default.removeItem(at: dir)
    }
    return dir
  }

  func testCopyRegularFileToTempCopiesRegularFileAndDereferencesSymlink() throws {
    let fm = FileManager.default
    let rootDir = try makeTempDirectory()
    let sourceDir = rootDir.appendingPathComponent("source", isDirectory: true)
    let batchDir = rootDir.appendingPathComponent("batch", isDirectory: true)
    try fm.createDirectory(at: sourceDir, withIntermediateDirectories: true)
    try fm.createDirectory(at: batchDir, withIntermediateDirectories: true)

    let payload = Data("hello share staging".utf8)
    let regularFile = sourceDir.appendingPathComponent("note.txt")
    try payload.write(to: regularFile)

    // Regular file at exact boundary succeeds.
    let regularResult = ShareStaging.copyRegularFileToTemp(
      from: regularFile,
      into: batchDir,
      maxBytes: Int64(payload.count)
    )
    guard case .copied(let regularTempURL, let regularSize) = regularResult else {
      return XCTFail("expected .copied for regular file, got \(regularResult)")
    }
    XCTAssertEqual(regularSize, Int64(payload.count))
    XCTAssertEqual(try Data(contentsOf: regularTempURL), payload)
    let regularAttrs = try fm.attributesOfItem(atPath: regularTempURL.path)
    XCTAssertEqual(regularAttrs[.type] as? FileAttributeType, .typeRegular)

    // Valid symlink to regular file dereferences and copies regular file bytes (not a symlink).
    let linkToRegular = sourceDir.appendingPathComponent("alias.txt")
    try fm.createSymbolicLink(at: linkToRegular, withDestinationURL: regularFile)
    let symlinkResult = ShareStaging.copyRegularFileToTemp(
      from: linkToRegular,
      into: batchDir,
      maxBytes: Int64(payload.count)
    )
    guard case .copied(let symlinkTempURL, let symlinkSize) = symlinkResult else {
      return XCTFail("expected .copied for valid symlink to regular file, got \(symlinkResult)")
    }
    XCTAssertEqual(symlinkSize, Int64(payload.count))
    XCTAssertEqual(try Data(contentsOf: symlinkTempURL), payload)
    let copiedLinkAttrs = try fm.attributesOfItem(atPath: symlinkTempURL.path)
    XCTAssertEqual(
      copiedLinkAttrs[.type] as? FileAttributeType,
      .typeRegular,
      "copied temp file must be a regular file, never a symlink"
    )
  }

  func testCopyRegularFileToTempRejectsUnsafeOrOversizedAndMarksMissingUnavailable() throws {
    let fm = FileManager.default
    let rootDir = try makeTempDirectory()
    let sourceDir = rootDir.appendingPathComponent("source", isDirectory: true)
    let batchDir = rootDir.appendingPathComponent("batch", isDirectory: true)
    try fm.createDirectory(at: sourceDir, withIntermediateDirectories: true)
    try fm.createDirectory(at: batchDir, withIntermediateDirectories: true)

    let maxCap: Int64 = 16
    let oversizedFile = sourceDir.appendingPathComponent("big.bin")
    try Data(repeating: 0xAB, count: 17).write(to: oversizedFile)
    XCTAssertEqual(
      ShareStaging.copyRegularFileToTemp(from: oversizedFile, into: batchDir, maxBytes: maxCap),
      .rejected
    )

    let linkToOversized = sourceDir.appendingPathComponent("big-link.bin")
    try fm.createSymbolicLink(at: linkToOversized, withDestinationURL: oversizedFile)
    XCTAssertEqual(
      ShareStaging.copyRegularFileToTemp(from: linkToOversized, into: batchDir, maxBytes: maxCap),
      .rejected
    )

    let subDir = sourceDir.appendingPathComponent("folder", isDirectory: true)
    try fm.createDirectory(at: subDir, withIntermediateDirectories: true)
    XCTAssertEqual(
      ShareStaging.copyRegularFileToTemp(from: subDir, into: batchDir, maxBytes: maxCap),
      .rejected
    )

    let linkToDir = sourceDir.appendingPathComponent("folder-link")
    try fm.createSymbolicLink(at: linkToDir, withDestinationURL: subDir)
    XCTAssertEqual(
      ShareStaging.copyRegularFileToTemp(from: linkToDir, into: batchDir, maxBytes: maxCap),
      .rejected
    )

    let brokenLink = sourceDir.appendingPathComponent("broken-link")
    try fm.createSymbolicLink(
      atPath: brokenLink.path,
      withDestinationPath: sourceDir.appendingPathComponent("nonexistent.txt").path
    )
    XCTAssertEqual(
      ShareStaging.copyRegularFileToTemp(from: brokenLink, into: batchDir, maxBytes: maxCap),
      .rejected
    )

    let loopA = sourceDir.appendingPathComponent("loop-a")
    let loopB = sourceDir.appendingPathComponent("loop-b")
    try fm.createSymbolicLink(atPath: loopA.path, withDestinationPath: loopB.path)
    try fm.createSymbolicLink(atPath: loopB.path, withDestinationPath: loopA.path)
    XCTAssertEqual(
      ShareStaging.copyRegularFileToTemp(from: loopA, into: batchDir, maxBytes: maxCap),
      .rejected
    )

    let missingFile = sourceDir.appendingPathComponent("missing.txt")
    XCTAssertEqual(
      ShareStaging.copyRegularFileToTemp(from: missingFile, into: batchDir, maxBytes: maxCap),
      .unavailable
    )

    let remaining = try fm.contentsOfDirectory(atPath: batchDir.path)
    XCTAssertTrue(remaining.isEmpty, "rejected/unavailable copies must not leave temp files: \(remaining)")
  }

  func testFinalizeStagedFileMovesComputesMetadataAndCleansUpOnMoveFailure() throws {
    let fm = FileManager.default
    let batchDir = try makeTempDirectory()
    var usedNames: Set<String> = []

    let tempImage = batchDir.appendingPathComponent(".tmp_image")
    let imageBytes = Data([0x89, 0x50, 0x4E, 0x47])
    try imageBytes.write(to: tempImage)

    let imageAttachment = try XCTUnwrap(
      ShareStaging.finalizeStagedFile(
        tempURL: tempImage,
        rawName: "photo.png",
        sizeBytes: Int64(imageBytes.count),
        batchDir: batchDir,
        index: 0,
        preferredType: nil,
        forceImage: false,
        usedNames: &usedNames
      )
    )
    XCTAssertEqual(imageAttachment.fileName, "photo.png")
    XCTAssertEqual(imageAttachment.relativePath, "photo.png")
    XCTAssertEqual(imageAttachment.sizeBytes, Int64(imageBytes.count))
    XCTAssertEqual(imageAttachment.mimeType, "image/png")
    XCTAssertTrue(imageAttachment.isImage)
    XCTAssertFalse(fm.fileExists(atPath: tempImage.path))
    XCTAssertTrue(fm.fileExists(atPath: batchDir.appendingPathComponent("photo.png").path))

    // Sharing manifest.json is deduplicated to manifest_2.json and never overwrites manifest.json.
    let tempManifest = batchDir.appendingPathComponent(".tmp_manifest")
    try Data("{}".utf8).write(to: tempManifest)
    let manifestAttachment = try XCTUnwrap(
      ShareStaging.finalizeStagedFile(
        tempURL: tempManifest,
        rawName: "manifest.json",
        sizeBytes: 2,
        batchDir: batchDir,
        index: 1,
        preferredType: .json,
        forceImage: false,
        usedNames: &usedNames
      )
    )
    XCTAssertEqual(manifestAttachment.fileName, "manifest_2.json")
    XCTAssertEqual(manifestAttachment.relativePath, "manifest_2.json")
    XCTAssertEqual(manifestAttachment.mimeType, "application/json")
    XCTAssertFalse(manifestAttachment.isImage)

    // forceImage marks non-image extension as image.
    let tempForced = batchDir.appendingPathComponent(".tmp_forced")
    try Data([0x01, 0x02]).write(to: tempForced)
    let forcedAttachment = try XCTUnwrap(
      ShareStaging.finalizeStagedFile(
        tempURL: tempForced,
        rawName: "raw.bin",
        sizeBytes: 2,
        batchDir: batchDir,
        index: 2,
        preferredType: nil,
        forceImage: true,
        usedNames: &usedNames
      )
    )
    XCTAssertTrue(forcedAttachment.isImage)

    // Move failure (destination already exists on disk without being in usedNames) must clean up tempURL.
    let existingDest = batchDir.appendingPathComponent("collision.txt")
    try Data("existing".utf8).write(to: existingDest)
    let tempCollision = batchDir.appendingPathComponent(".tmp_collision")
    try Data("incoming".utf8).write(to: tempCollision)
    var freshUsed: Set<String> = []
    XCTAssertNil(
      ShareStaging.finalizeStagedFile(
        tempURL: tempCollision,
        rawName: "collision.txt",
        sizeBytes: 8,
        batchDir: batchDir,
        index: 0,
        preferredType: .plainText,
        forceImage: false,
        usedNames: &freshUsed
      )
    )
    XCTAssertFalse(
      fm.fileExists(atPath: tempCollision.path),
      "finalizeStagedFile must remove tempURL on moveItem failure"
    )
  }

  func testResolveStagedAttachmentURLValidatesRegularFilesAndBlocksAttacks() throws {
    let fm = FileManager.default
    let rootDir = try makeTempDirectory()
    let realBatchDir = rootDir.appendingPathComponent("batch", isDirectory: true)
    let outsideDir = rootDir.appendingPathComponent("outside", isDirectory: true)
    try fm.createDirectory(at: realBatchDir, withIntermediateDirectories: true)
    try fm.createDirectory(at: outsideDir, withIntermediateDirectories: true)

    let regularBytes = Data("safe attachment".utf8)
    let regularFile = realBatchDir.appendingPathComponent("doc.txt")
    try regularBytes.write(to: regularFile)

    // Direct batchDir succeeds.
    let resolved = try XCTUnwrap(
      ShareStaging.resolveStagedAttachmentURL(
        relativePath: "doc.txt",
        in: realBatchDir,
        maxBytes: Int64(regularBytes.count)
      )
    )
    XCTAssertEqual(resolved.sizeBytes, Int64(regularBytes.count))
    XCTAssertEqual(
      resolved.url.resolvingSymlinksInPath().standardizedFileURL,
      regularFile.resolvingSymlinksInPath().standardizedFileURL
    )

    // Accessing through a symlinked parent directory (like /tmp -> /private/tmp) succeeds.
    let symlinkBatchDir = rootDir.appendingPathComponent("batch-link", isDirectory: true)
    try fm.createSymbolicLink(at: symlinkBatchDir, withDestinationURL: realBatchDir)
    let resolvedViaSymlinkParent = try XCTUnwrap(
      ShareStaging.resolveStagedAttachmentURL(
        relativePath: "doc.txt",
        in: symlinkBatchDir,
        maxBytes: Int64(regularBytes.count)
      )
    )
    XCTAssertEqual(resolvedViaSymlinkParent.sizeBytes, Int64(regularBytes.count))
    XCTAssertEqual(
      resolvedViaSymlinkParent.url.resolvingSymlinksInPath().standardizedFileURL,
      regularFile.resolvingSymlinksInPath().standardizedFileURL
    )

    // Rejects manifest.json (case-insensitively) even when it exists on disk.
    try Data("{}".utf8).write(to: realBatchDir.appendingPathComponent("manifest.json"))
    XCTAssertNil(ShareStaging.resolveStagedAttachmentURL(relativePath: "manifest.json", in: realBatchDir))
    XCTAssertNil(ShareStaging.resolveStagedAttachmentURL(relativePath: "MANIFEST.JSON", in: realBatchDir))

    // Rejects traversal, separators, dot segments, empty string, and NUL bytes.
    let outsideSecret = outsideDir.appendingPathComponent("secret.txt")
    try Data("secret".utf8).write(to: outsideSecret)
    for badPath in ["", ".", "..", "../outside/secret.txt", "a/b.txt", "a\\b.txt", "doc\0.txt"] {
      XCTAssertNil(
        ShareStaging.resolveStagedAttachmentURL(relativePath: badPath, in: realBatchDir),
        "must reject unsafe relativePath: \(badPath)"
      )
    }

    // Rejects leaf symlink inside batchDir pointing outside batchDir.
    let escapingLink = realBatchDir.appendingPathComponent("escape.txt")
    try fm.createSymbolicLink(at: escapingLink, withDestinationURL: outsideSecret)
    XCTAssertNil(ShareStaging.resolveStagedAttachmentURL(relativePath: "escape.txt", in: realBatchDir))

    // Rejects leaf symlink inside batchDir even when pointing to a regular file inside batchDir.
    let internalLink = realBatchDir.appendingPathComponent("internal-link.txt")
    try fm.createSymbolicLink(at: internalLink, withDestinationURL: regularFile)
    XCTAssertNil(ShareStaging.resolveStagedAttachmentURL(relativePath: "internal-link.txt", in: realBatchDir))

    // Rejects broken leaf symlink and missing files inside batchDir.
    let brokenLeafLink = realBatchDir.appendingPathComponent("broken-leaf.txt")
    try fm.createSymbolicLink(
      atPath: brokenLeafLink.path,
      withDestinationPath: realBatchDir.appendingPathComponent("missing-target.txt").path
    )
    XCTAssertNil(ShareStaging.resolveStagedAttachmentURL(relativePath: "broken-leaf.txt", in: realBatchDir))
    XCTAssertNil(ShareStaging.resolveStagedAttachmentURL(relativePath: "does-not-exist.txt", in: realBatchDir))

    // Rejects subdirectory inside batchDir.
    let nestedDir = realBatchDir.appendingPathComponent("subdir", isDirectory: true)
    try fm.createDirectory(at: nestedDir, withIntermediateDirectories: true)
    XCTAssertNil(ShareStaging.resolveStagedAttachmentURL(relativePath: "subdir", in: realBatchDir))

    // Rejects oversized file inside batchDir.
    let oversizedFile = realBatchDir.appendingPathComponent("huge.bin")
    try Data(repeating: 0x01, count: 32).write(to: oversizedFile)
    XCTAssertNil(
      ShareStaging.resolveStagedAttachmentURL(
        relativePath: "huge.bin",
        in: realBatchDir,
        maxBytes: 16
      )
    )
  }

  func testEnsureSharedIncomingDirectoryCreatesAndExcludesFromBackup() throws {
    let fm = FileManager.default
    let containerDir = try makeTempDirectory()
    let rootURL = containerDir.appendingPathComponent(
      ShareStaging.sharedIncomingDirName,
      isDirectory: true
    )

    XCTAssertFalse(fm.fileExists(atPath: rootURL.path))
    try ShareStaging.ensureSharedIncomingDirectory(at: rootURL, fileManager: fm)

    var isDir: ObjCBool = false
    XCTAssertTrue(fm.fileExists(atPath: rootURL.path, isDirectory: &isDir))
    XCTAssertTrue(isDir.boolValue)

    let freshRootURL = URL(fileURLWithPath: rootURL.path, isDirectory: true)
    let values = try freshRootURL.resourceValues(forKeys: [.isExcludedFromBackupKey])
    XCTAssertEqual(values.isExcludedFromBackup, true)

    // Pre-existing directory without backup exclusion also gets marked on exclude.
    var mutableExisting = containerDir.appendingPathComponent("preexisting_incoming", isDirectory: true)
    try fm.createDirectory(at: mutableExisting, withIntermediateDirectories: true)
    var reset = URLResourceValues()
    reset.isExcludedFromBackup = false
    try mutableExisting.setResourceValues(reset)
    XCTAssertEqual(
      try URL(fileURLWithPath: mutableExisting.path, isDirectory: true)
        .resourceValues(forKeys: [.isExcludedFromBackupKey]).isExcludedFromBackup,
      false
    )

    ShareStaging.excludeFromBackup(at: mutableExisting)
    XCTAssertEqual(
      try URL(fileURLWithPath: mutableExisting.path, isDirectory: true)
        .resourceValues(forKeys: [.isExcludedFromBackupKey]).isExcludedFromBackup,
      true
    )
  }

  func testPruneStaleBatchesRemovesStaleAndPreservesFreshBoundaryAndExcluded() throws {
    let fm = FileManager.default
    let containerDir = try makeTempDirectory()
    let rootURL = containerDir.appendingPathComponent(
      ShareStaging.sharedIncomingDirName,
      isDirectory: true
    )
    try fm.createDirectory(at: rootURL, withIntermediateDirectories: true)

    let now = Date(timeIntervalSince1970: 1_700_000_000)
    let maxAge: TimeInterval = 24 * 60 * 60

    func makeBatch(_ name: String, ageSeconds: TimeInterval) throws -> URL {
      let dir = rootURL.appendingPathComponent(name, isDirectory: true)
      try fm.createDirectory(at: dir, withIntermediateDirectories: true)
      try Data("{}".utf8).write(to: dir.appendingPathComponent(ShareStaging.manifestFileName))
      try Data("payload".utf8).write(to: dir.appendingPathComponent("photo.png"))
      let mtime = now.addingTimeInterval(-ageSeconds)
      try fm.setAttributes([.modificationDate: mtime], ofItemAtPath: dir.path)
      return dir
    }

    let staleDir = try makeBatch("stale-batch", ageSeconds: 25 * 60 * 60)
    let boundaryDir = try makeBatch("boundary-batch", ageSeconds: maxAge)
    let freshDir = try makeBatch("fresh-batch", ageSeconds: 2 * 60 * 60)
    let excludedStaleDir = try makeBatch("excluded-stale-batch", ageSeconds: 48 * 60 * 60)

    ShareStaging.pruneStaleBatches(
      in: rootURL,
      olderThan: maxAge,
      excludingBatchIds: ["excluded-stale-batch"],
      now: now,
      fileManager: fm
    )

    XCTAssertFalse(fm.fileExists(atPath: staleDir.path), "batch older than 24h must be removed")
    XCTAssertTrue(fm.fileExists(atPath: boundaryDir.path), "batch at exact 24h boundary must be preserved")
    XCTAssertTrue(fm.fileExists(atPath: freshDir.path), "fresh batch (<24h) must be preserved")
    XCTAssertTrue(
      fm.fileExists(atPath: excludedStaleDir.path),
      "excluded batch must be preserved even when older than 24h"
    )
  }

  func testPruneStaleBatchesIsSafeNoOpWhenRootDoesNotExist() throws {
    let fm = FileManager.default
    let containerDir = try makeTempDirectory()
    let missingRoot = containerDir.appendingPathComponent("does_not_exist", isDirectory: true)

    ShareStaging.pruneStaleBatches(in: missingRoot, fileManager: fm)
    XCTAssertFalse(fm.fileExists(atPath: missingRoot.path))
  }

  func testLoadManifestDecodesValidCleansCorruptAndIgnoresMissing() throws {
    let fm = FileManager.default
    let rootURL = try makeTempDirectory()

    // Valid manifest decodes and keeps batchDir intact.
    let validDir = rootURL.appendingPathComponent("valid-batch", isDirectory: true)
    try fm.createDirectory(at: validDir, withIntermediateDirectories: true)
    let expected = ShareManifest(
      batchId: "valid-batch",
      sharedText: "hello",
      sharedUrl: nil,
      attachments: []
    )
    try JSONEncoder().encode(expected).write(
      to: validDir.appendingPathComponent(ShareStaging.manifestFileName)
    )
    XCTAssertEqual(ShareStaging.loadManifest(in: validDir, fileManager: fm), expected)
    XCTAssertTrue(fm.fileExists(atPath: validDir.path))

    // Corrupt manifest.json removes the unreachable batchDir.
    let corruptDir = rootURL.appendingPathComponent("corrupt-batch", isDirectory: true)
    try fm.createDirectory(at: corruptDir, withIntermediateDirectories: true)
    try Data("{not valid json".utf8).write(
      to: corruptDir.appendingPathComponent(ShareStaging.manifestFileName)
    )
    try Data("orphan".utf8).write(to: corruptDir.appendingPathComponent("file.bin"))
    XCTAssertNil(ShareStaging.loadManifest(in: corruptDir, fileManager: fm))
    XCTAssertFalse(fm.fileExists(atPath: corruptDir.path))

    // Missing manifest.json is a no-op and does not remove batchDir.
    let missingManifestDir = rootURL.appendingPathComponent("missing-manifest", isDirectory: true)
    try fm.createDirectory(at: missingManifestDir, withIntermediateDirectories: true)
    XCTAssertNil(ShareStaging.loadManifest(in: missingManifestDir, fileManager: fm))
    XCTAssertTrue(fm.fileExists(atPath: missingManifestDir.path))
  }
}
