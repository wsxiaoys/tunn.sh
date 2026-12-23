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
}
