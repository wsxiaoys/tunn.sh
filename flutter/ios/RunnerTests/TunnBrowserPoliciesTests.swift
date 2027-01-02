import Flutter
import Foundation
import Network
import WebKit
import XCTest

private final class FakeBrowserBinaryMessenger: NSObject, FlutterBinaryMessenger {
  func send(onChannel channel: String, message: Data?) {}

  func send(
    onChannel channel: String,
    message: Data?,
    binaryReply callback: FlutterBinaryReply?
  ) {
    callback?(nil)
  }

  func setMessageHandlerOnChannel(
    _ channel: String,
    binaryMessageHandler handler: FlutterBinaryMessageHandler?
  ) -> FlutterBinaryMessengerConnection {
    0
  }

  func cleanUpConnection(_ connection: FlutterBinaryMessengerConnection) {}
}

final class TunnBrowserPoliciesTests: XCTestCase {
  // MARK: - BrowserRecreateDecision

  func testRecreateDecisionRestoresStateWhenInitialUrlIsNilOrEmptyOrMatches() {
    let fakeState = Data([1, 2, 3])
    let savedURL = "https://dev.tunn.test/app"

    for initialUrl in [nil, "", savedURL] {
      let decision = BrowserRecreateDecision.decide(
        savedInteractionState: fakeState,
        savedLastURL: savedURL,
        initialUrl: initialUrl
      )
      switch decision {
      case .restoreInteractionState(let state, let lastRequestedURL):
        XCTAssertEqual(state as? Data, fakeState)
        XCTAssertEqual(lastRequestedURL, savedURL)
      default:
        XCTFail("Expected .restoreInteractionState for initialUrl=\(String(describing: initialUrl))")
      }
    }
  }

  func testRecreateDecisionLoadsInitialUrlWhenDifferentFromSavedLastURL() {
    let fakeState = Data([1, 2, 3])
    let decision = BrowserRecreateDecision.decide(
      savedInteractionState: fakeState,
      savedLastURL: "https://dev.tunn.test/old",
      initialUrl: "https://dev.tunn.test/new"
    )
    switch decision {
    case .loadURL(let url, let urlString):
      XCTAssertEqual(url.absoluteString, "https://dev.tunn.test/new")
      XCTAssertEqual(urlString, "https://dev.tunn.test/new")
    default:
      XCTFail("Expected .loadURL when initialUrl differs from savedLastURL")
    }
  }

  func testRecreateDecisionDoesNotRestoreWhenSavedLastURLIsEmpty() {
    let fakeState = Data([1, 2, 3])
    let withInitial = BrowserRecreateDecision.decide(
      savedInteractionState: fakeState,
      savedLastURL: "",
      initialUrl: "https://dev.tunn.test/start"
    )
    switch withInitial {
    case .loadURL(let url, let urlString):
      XCTAssertEqual(url.absoluteString, "https://dev.tunn.test/start")
      XCTAssertEqual(urlString, "https://dev.tunn.test/start")
    default:
      XCTFail("Expected .loadURL when savedLastURL is empty and initialUrl is set")
    }

    let withoutInitial = BrowserRecreateDecision.decide(
      savedInteractionState: fakeState,
      savedLastURL: "",
      initialUrl: nil
    )
    switch withoutInitial {
    case .none:
      break
    default:
      XCTFail("Expected .none when both savedLastURL and initialUrl are empty")
    }
  }

  func testRecreateDecisionFallsBackToSavedLastURLWhenNoSavedState() {
    let decision = BrowserRecreateDecision.decide(
      savedInteractionState: nil,
      savedLastURL: "https://dev.tunn.test/saved",
      initialUrl: ""
    )
    switch decision {
    case .loadURL(let url, let urlString):
      XCTAssertEqual(url.absoluteString, "https://dev.tunn.test/saved")
      XCTAssertEqual(urlString, "https://dev.tunn.test/saved")
    default:
      XCTFail("Expected .loadURL with savedLastURL when savedInteractionState is nil")
    }
  }

  func testRecreateDecisionReturnsNoneWhenNoUsableURL() {
    let decision = BrowserRecreateDecision.decide(
      savedInteractionState: nil,
      savedLastURL: "",
      initialUrl: nil
    )
    switch decision {
    case .none:
      break
    default:
      XCTFail("Expected .none when no state and no URLs exist")
    }
  }

  func testRecreateDecisionReturnsNoneForInvalidInitialUrlWithoutFallingBackToSavedLastURL() {
    let fakeState = Data([1, 2, 3])
    let invalidURLs = ["   ", "http://", "https://example.com/a b", "no-scheme"]

    for savedState in [nil as Any?, fakeState as Any?] {
      for invalid in invalidURLs {
        let decision = BrowserRecreateDecision.decide(
          savedInteractionState: savedState,
          savedLastURL: "https://dev.tunn.test/saved",
          initialUrl: invalid
        )
        switch decision {
        case .none:
          break
        default:
          XCTFail(
            "Expected .none for invalid initialUrl=\(invalid) without falling back to savedLastURL"
          )
        }
      }
    }
  }

  func testRecreateDecisionReturnsNoneWhenInitialUrlIsEmptyAndSavedLastUrlIsInvalid() {
    let invalidURLs = ["   ", "http://", "https://example.com/a b", "no-scheme"]

    for initialUrl in [nil, ""] {
      for invalid in invalidURLs {
        let decision = BrowserRecreateDecision.decide(
          savedInteractionState: nil,
          savedLastURL: invalid,
          initialUrl: initialUrl
        )
        switch decision {
        case .none:
          break
        default:
          XCTFail(
            "Expected .none when initialUrl=\(String(describing: initialUrl)) and savedLastURL=\(invalid)"
          )
        }
      }
    }
  }

  // MARK: - BrowserTerminationReloadGuard

  func testTerminationReloadGuardAllowsTwoReloadsThenBlocksThird() {
    var guardState = BrowserTerminationReloadGuard()
    let t0 = Date(timeIntervalSince1970: 1_000)

    XCTAssertFalse(guardState.shouldReload(hasURL: false, now: t0))
    XCTAssertEqual(guardState.consecutiveTerminationReloads, 0)

    XCTAssertTrue(guardState.shouldReload(hasURL: true, now: t0))
    XCTAssertTrue(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(2)))
    XCTAssertFalse(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(4)))
    XCTAssertEqual(guardState.consecutiveTerminationReloads, 2)
  }

  func testTerminationReloadGuardResetsOnDidFinish() {
    var guardState = BrowserTerminationReloadGuard()
    let t0 = Date(timeIntervalSince1970: 1_000)

    XCTAssertTrue(guardState.shouldReload(hasURL: true, now: t0))
    XCTAssertTrue(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(1)))
    XCTAssertFalse(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(2)))

    guardState.recordDidFinish()
    XCTAssertEqual(guardState.consecutiveTerminationReloads, 0)
    XCTAssertTrue(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(3)))
  }

  func testTerminationReloadGuardResetsAfterCooldownWindow() {
    var guardState = BrowserTerminationReloadGuard()
    let t0 = Date(timeIntervalSince1970: 1_000)

    XCTAssertTrue(guardState.shouldReload(hasURL: true, now: t0))
    XCTAssertTrue(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(2)))
    let window = BrowserTerminationReloadGuard.processTerminationReloadWindow
    XCTAssertEqual(window, 30)
    // At exactly +30s from last reload (t0 + 2 + window), still not > 30s.
    XCTAssertFalse(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(2 + window)))
    // Past > 30s cooldown window (t0 + 2 + window + 0.1s), resets and allows reload.
    XCTAssertTrue(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(2 + window + 0.1)))
    XCTAssertEqual(guardState.consecutiveTerminationReloads, 1)
  }

  func testTerminationReloadGuardResetClearsCountAndTimestamp() {
    var guardState = BrowserTerminationReloadGuard()
    let t0 = Date(timeIntervalSince1970: 1_000)

    XCTAssertTrue(guardState.shouldReload(hasURL: true, now: t0))
    XCTAssertTrue(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(1)))
    XCTAssertFalse(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(2)))

    guardState.reset()
    XCTAssertEqual(guardState.consecutiveTerminationReloads, 0)
    XCTAssertNil(guardState.lastProcessTerminationReload)
    XCTAssertTrue(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(2)))
  }

  // MARK: - BrowserNavigationPolicy

  func testValidLoadUrlReturnsParsedUrlOrNilForInvalidInputs() {
    let validURLs = [
      "http://dev.tunn.test:8080",
      "https://example.com/path?a=1#frag",
      "about:blank",
      "data:text/html,hello",
      "http://[::1]:8080/",
    ]
    for urlString in validURLs {
      let parsed = BrowserNavigationPolicy.validLoadUrl(urlString)
      XCTAssertNotNil(parsed, "Expected validLoadUrl to accept \(urlString)")
      XCTAssertEqual(parsed?.absoluteString, urlString)
    }

    let invalidURLs = [
      "",
      "   ",
      "http://",
      "https://",
      "https://example.com/a b",
      "no-scheme",
    ]
    for urlString in invalidURLs {
      XCTAssertNil(
        BrowserNavigationPolicy.validLoadUrl(urlString),
        "Expected validLoadUrl to reject \(urlString)"
      )
    }
  }

  func testIsValidLoadUrlMatchesAndroidValidation() {
    XCTAssertTrue(BrowserNavigationPolicy.validLoadUrl("http://laptop.tunn:8080") != nil)
    XCTAssertTrue(BrowserNavigationPolicy.validLoadUrl("https://example.com/path?a=1#frag") != nil)
    XCTAssertTrue(BrowserNavigationPolicy.validLoadUrl("about:blank") != nil)
    XCTAssertTrue(BrowserNavigationPolicy.validLoadUrl("http://[::1]:8080/") != nil)

    XCTAssertFalse(BrowserNavigationPolicy.validLoadUrl("") != nil)
    XCTAssertFalse(BrowserNavigationPolicy.validLoadUrl("   ") != nil)
    XCTAssertFalse(BrowserNavigationPolicy.validLoadUrl("http://") != nil)
    XCTAssertFalse(BrowserNavigationPolicy.validLoadUrl("https://") != nil)
    XCTAssertFalse(BrowserNavigationPolicy.validLoadUrl("https://example.com/a b") != nil)
    XCTAssertFalse(BrowserNavigationPolicy.validLoadUrl("no-scheme") != nil)
  }

  func testSchemeDecisionClassifiesWebExternalAndBlockedSchemes() {
    for scheme in ["http", "https", "HTTP", "HTTPS", "about", "data", "blob", "javascript"] {
      XCTAssertEqual(
        BrowserNavigationPolicy.schemeDecision(forScheme: scheme),
        .allowInWebView,
        "Expected \(scheme) to load in WebView"
      )
    }
    XCTAssertEqual(BrowserNavigationPolicy.schemeDecision(forScheme: nil), .allowInWebView)

    for scheme in ["mailto", "tel", "sms", "MAILTO", "Tel", "SMS"] {
      XCTAssertEqual(
        BrowserNavigationPolicy.schemeDecision(forScheme: scheme),
        .openExternally,
        "Expected \(scheme) to open externally"
      )
    }

    for scheme in ["file", "facetime", "itms-apps", "intent", "custom", "custom-app", ""] {
      XCTAssertEqual(
        BrowserNavigationPolicy.schemeDecision(forScheme: scheme),
        .block,
        "Expected \(scheme) to be blocked"
      )
    }
  }

  func testIsSameDocumentFragmentChangeDetectsOnlySameDocumentNonEmptyFragmentChanges() {
    // Same origin + path + query with different non-empty `#` fragment -> true.
    XCTAssertTrue(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn:7318/?embed=1#/pane/a?theme=dark",
        to: "http://workstation-a.tunn:7318/?embed=1#/pane/b?theme=dark"
      )
    )
    // Missing fragment on current -> non-empty fragment on target -> true.
    XCTAssertTrue(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn:7318/?embed=1",
        to: "http://workstation-a.tunn:7318/?embed=1#/pane/b?theme=dark"
      )
    )
    // Case-insensitive scheme/host and default port normalization -> true.
    XCTAssertTrue(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "HTTP://Workstation-A.tunn:80/?embed=1#pane-a",
        to: "http://workstation-a.tunn/?embed=1#pane-b"
      )
    )
    XCTAssertTrue(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "https://example.test:443/app?x=1#a",
        to: "https://example.test/app?x=1#b"
      )
    )
    // IPv6 literal host -> true.
    XCTAssertTrue(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://[::1]:7318/?embed=1#/pane/a",
        to: "http://[::1]:7318/?embed=1#/pane/b"
      )
    )

    // Identical URL (including identical `#` fragment) -> false.
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn:7318/?embed=1#/pane/a?theme=dark",
        to: "http://workstation-a.tunn:7318/?embed=1#/pane/a?theme=dark"
      )
    )

    // Empty or missing target fragment -> false.
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn:7318/?embed=1#/pane/a",
        to: "http://workstation-a.tunn:7318/?embed=1"
      )
    )
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn:7318/?embed=1#/pane/a",
        to: "http://workstation-a.tunn:7318/?embed=1#"
      )
    )

    // Differing path, query, host, port, scheme, or userinfo -> false.
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn:7318/a?embed=1#/pane/a",
        to: "http://workstation-a.tunn:7318/b?embed=1#/pane/b"
      )
    )
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn:7318/?embed=1#/pane/a",
        to: "http://workstation-a.tunn:7318/?embed=2#/pane/b"
      )
    )
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn:7318/?embed=1#/pane/a",
        to: "http://workstation-a.tunn:7318/#/pane/b"
      )
    )
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn:7318/?#/pane/a",
        to: "http://workstation-a.tunn:7318/#/pane/b"
      )
    )
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn:7318/?embed=1#/pane/a",
        to: "http://workstation-b.tunn:7318/?embed=1#/pane/b"
      )
    )
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn:7318/?embed=1#/pane/a",
        to: "http://workstation-a.tunn:7319/?embed=1#/pane/b"
      )
    )
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn:7318/?embed=1#/pane/a",
        to: "http://workstation-a.tunn/?embed=1#/pane/b"
      )
    )
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://workstation-a.tunn/?embed=1#/pane/a",
        to: "https://workstation-a.tunn/?embed=1#/pane/b"
      )
    )
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "http://user@workstation-a.tunn:7318/?embed=1#/pane/a",
        to: "http://workstation-a.tunn:7318/?embed=1#/pane/b"
      )
    )

    // Nil, empty, invalid, or non-http(s) URLs -> false.
    XCTAssertFalse(BrowserNavigationPolicy.isSameDocumentFragmentChange(from: nil, to: "http://a.test/#b"))
    XCTAssertFalse(BrowserNavigationPolicy.isSameDocumentFragmentChange(from: "http://a.test/#a", to: nil))
    XCTAssertFalse(BrowserNavigationPolicy.isSameDocumentFragmentChange(from: "", to: "http://a.test/#b"))
    XCTAssertFalse(BrowserNavigationPolicy.isSameDocumentFragmentChange(from: "http://", to: "http://a.test/#b"))
    XCTAssertFalse(BrowserNavigationPolicy.isSameDocumentFragmentChange(from: "about:blank#a", to: "about:blank#b"))
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameDocumentFragmentChange(
        from: "data:text/html,one#a",
        to: "data:text/html,two#b"
      )
    )
    XCTAssertFalse(BrowserNavigationPolicy.isSameDocumentFragmentChange(from: "file:///a#1", to: "file:///a#2"))
  }

  func testParseBackgroundColorArgbAcceptsValid32BitValuesAndRejectsMalformed() {
    let darkCanvas = BrowserNavigationPolicy.parseBackgroundColorArgb(
      NSNumber(value: Int64(0xFF11111B))
    )
    XCTAssertEqual(darkCanvas, BrowserArgbColor(argb32: 0xFF11111B))
    XCTAssertEqual(darkCanvas?.alpha, 0xFF)
    XCTAssertEqual(darkCanvas?.red, 0x11)
    XCTAssertEqual(darkCanvas?.green, 0x11)
    XCTAssertEqual(darkCanvas?.blue, 0x1B)
    XCTAssertEqual(darkCanvas?.isVisible, true)

    let semiTransparent = BrowserNavigationPolicy.parseBackgroundColorArgb(0x7F112233)
    XCTAssertEqual(semiTransparent, BrowserArgbColor(argb32: 0x7F112233))
    XCTAssertEqual(semiTransparent?.isVisible, true)

    let clear = BrowserNavigationPolicy.parseBackgroundColorArgb(0x00000000)
    XCTAssertEqual(clear, BrowserArgbColor(argb32: 0x00000000))
    XCTAssertEqual(clear?.isVisible, false)

    let white = BrowserNavigationPolicy.parseBackgroundColorArgb(Int64(0xFFFFFFFF))
    XCTAssertEqual(white, BrowserArgbColor(argb32: 0xFFFFFFFF))

    // Reject nil, NSNull, booleans (including bridged NSNumber), floats, strings, out-of-range.
    XCTAssertNil(BrowserNavigationPolicy.parseBackgroundColorArgb(nil))
    XCTAssertNil(BrowserNavigationPolicy.parseBackgroundColorArgb(NSNull()))
    XCTAssertNil(BrowserNavigationPolicy.parseBackgroundColorArgb(true))
    XCTAssertNil(BrowserNavigationPolicy.parseBackgroundColorArgb(false))
    XCTAssertNil(BrowserNavigationPolicy.parseBackgroundColorArgb(NSNumber(value: true)))
    XCTAssertNil(BrowserNavigationPolicy.parseBackgroundColorArgb(NSNumber(value: false)))
    XCTAssertNil(BrowserNavigationPolicy.parseBackgroundColorArgb(1.0))
    XCTAssertNil(BrowserNavigationPolicy.parseBackgroundColorArgb(12.5))
    XCTAssertNil(BrowserNavigationPolicy.parseBackgroundColorArgb("#11111b"))
    XCTAssertNil(BrowserNavigationPolicy.parseBackgroundColorArgb(-1))
    XCTAssertNil(BrowserNavigationPolicy.parseBackgroundColorArgb(Int64(0x1_0000_0000)))
  }

  func testParseAllowsBackForwardNavigationGesturesDefaultsTrueAndRejectsNonBooleans() {
    XCTAssertTrue(BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(nil))
    XCTAssertTrue(BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(NSNull()))
    XCTAssertTrue(BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(true))
    XCTAssertTrue(
      BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(NSNumber(value: true))
    )
    XCTAssertFalse(BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(false))
    XCTAssertFalse(
      BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(NSNumber(value: false))
    )

    // Non-boolean values (including numeric NSNumbers 0/1 and strings) safely default to true.
    XCTAssertTrue(BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(0))
    XCTAssertTrue(BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(1))
    XCTAssertTrue(
      BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(NSNumber(value: 0))
    )
    XCTAssertTrue(
      BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(NSNumber(value: 1))
    )
    XCTAssertTrue(BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(0.0))
    XCTAssertTrue(BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures("false"))
    XCTAssertTrue(BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures("0"))
    XCTAssertTrue(
      BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(["allows": false])
    )
    XCTAssertTrue(BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures([false]))
  }

  func testParsePullToRefreshEnabledDefaultsTrueAndRejectsNonBooleans() {
    XCTAssertTrue(BrowserNavigationPolicy.parsePullToRefreshEnabled(nil))
    XCTAssertTrue(BrowserNavigationPolicy.parsePullToRefreshEnabled(NSNull()))
    XCTAssertTrue(BrowserNavigationPolicy.parsePullToRefreshEnabled(true))
    XCTAssertTrue(
      BrowserNavigationPolicy.parsePullToRefreshEnabled(NSNumber(value: true))
    )
    XCTAssertFalse(BrowserNavigationPolicy.parsePullToRefreshEnabled(false))
    XCTAssertFalse(
      BrowserNavigationPolicy.parsePullToRefreshEnabled(NSNumber(value: false))
    )

    // Non-boolean values safely default to true.
    XCTAssertTrue(BrowserNavigationPolicy.parsePullToRefreshEnabled(0))
    XCTAssertTrue(BrowserNavigationPolicy.parsePullToRefreshEnabled(1))
    XCTAssertTrue(
      BrowserNavigationPolicy.parsePullToRefreshEnabled(NSNumber(value: 0))
    )
    XCTAssertTrue(
      BrowserNavigationPolicy.parsePullToRefreshEnabled(NSNumber(value: 1))
    )
    XCTAssertTrue(BrowserNavigationPolicy.parsePullToRefreshEnabled("false"))
  }

  func testHashFragmentExtractsPercentEncodedFragmentWithLeadingHash() {
    XCTAssertEqual(
      BrowserNavigationPolicy.hashFragment(
        of: "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark"
      ),
      "#/pane/pane-a?theme=dark"
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.hashFragment(of: "http://workstation-a.tunn:7318/?embed=1"),
      ""
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.hashFragment(of: "http://workstation-a.tunn:7318/?embed=1#"),
      ""
    )
    XCTAssertEqual(BrowserNavigationPolicy.hashFragment(of: nil), "")
    XCTAssertEqual(BrowserNavigationPolicy.hashFragment(of: "http://"), "")
  }

  func testIsSameNormalizedURLAndSameDocumentBaseNormalizeOriginPortAndEmptyPath() {
    let paneA = "http://workstation-a.tunn:7318/?embed=1#/pane/a?theme=dark"
    let paneB = "http://workstation-a.tunn:7318/?embed=1#/pane/b?theme=dark"

    XCTAssertTrue(BrowserNavigationPolicy.isSameDocumentBase(paneA, paneB))
    XCTAssertTrue(BrowserNavigationPolicy.isSameNormalizedURL(paneA, paneA))
    XCTAssertFalse(BrowserNavigationPolicy.isSameNormalizedURL(paneA, paneB))

    // Case-insensitive scheme/host, default ports, and empty root path normalization.
    XCTAssertTrue(
      BrowserNavigationPolicy.isSameNormalizedURL(
        "HTTP://Workstation-A.tunn:80#pane-a",
        "http://workstation-a.tunn/#pane-a"
      )
    )
    XCTAssertTrue(
      BrowserNavigationPolicy.isSameNormalizedURL(
        "https://example.test:443/app?x=1#top",
        "https://example.test/app?x=1#top"
      )
    )
    XCTAssertTrue(
      BrowserNavigationPolicy.isSameDocumentBase(
        "http://workstation-a.tunn:7318#a",
        "http://workstation-a.tunn:7318/#b"
      )
    )

    // Non-http(s), invalid, or differing path/query/origin return false.
    XCTAssertFalse(BrowserNavigationPolicy.isSameNormalizedURL("about:blank", "about:blank"))
    XCTAssertFalse(BrowserNavigationPolicy.isSameNormalizedURL("javascript:void(0)", "javascript:void(0)"))
    XCTAssertFalse(BrowserNavigationPolicy.isSameNormalizedURL(nil, paneA))
    XCTAssertFalse(BrowserNavigationPolicy.isSameNormalizedURL(paneA, nil))
    XCTAssertFalse(
      BrowserNavigationPolicy.isSameNormalizedURL(
        "http://workstation-a.tunn:7318/?embed=1#/pane/a",
        "http://workstation-a.tunn:7318/?embed=1"
      )
    )
  }

  func testClassifyLoadUrlHandlesNoopReplaceFragmentAndFullLoad() {
    let paneA = "http://workstation-a.tunn:7318/?embed=1#/pane/a?theme=dark&tabs=1"
    let paneB = "http://workstation-a.tunn:7318/?embed=1#/pane/b?theme=dark&tabs=1"
    let paneBTabs2 = "http://workstation-a.tunn:7318/?embed=1#/pane/b?theme=dark&tabs=2"
    let paneC = "http://workstation-a.tunn:7318/?embed=1#/pane/c?theme=dark&tabs=1"

    // 1. Already committed on the same URL -> .noop (never forces full reload).
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(targetURL: paneA, committedURL: paneA),
      .noop
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(
        targetURL: "HTTP://Workstation-A.tunn:80/?embed=1#/pane/a",
        committedURL: "http://workstation-a.tunn/?embed=1#/pane/a"
      ),
      .noop
    )

    // 2. Duplicate loadUrl matching an already-in-flight fragment target -> .noop.
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(
        targetURL: paneB,
        committedURL: paneA,
        pendingFragmentTargetURL: paneB
      ),
      .noop
    )

    // 3. Same-document `#` fragment change (pane switch and `&tabs=N` update) -> .replaceFragment.
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(targetURL: paneB, committedURL: paneA),
      .replaceFragment(hash: "#/pane/b?theme=dark&tabs=1")
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(targetURL: paneBTabs2, committedURL: paneB),
      .replaceFragment(hash: "#/pane/b?theme=dark&tabs=2")
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(
        targetURL: paneB,
        committedURL: "http://workstation-a.tunn:7318/?embed=1"
      ),
      .replaceFragment(hash: "#/pane/b?theme=dark&tabs=1")
    )

    // 4. Rapid switch A -> B -> C and A -> B -> A while B is still pending -> .replaceFragment.
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(
        targetURL: paneC,
        committedURL: paneA,
        pendingFragmentTargetURL: paneB
      ),
      .replaceFragment(hash: "#/pane/c?theme=dark&tabs=1")
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(
        targetURL: paneA,
        committedURL: paneA,
        pendingFragmentTargetURL: paneB
      ),
      .replaceFragment(hash: "#/pane/a?theme=dark&tabs=1")
    )

    // 5. Uncommitted view, load error (Retry), provisional nav, stripping fragment, or different path/query/origin -> .loadRequest.
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(targetURL: paneB, committedURL: nil),
      .loadRequest
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(targetURL: paneB, committedURL: ""),
      .loadRequest
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(
        targetURL: paneA,
        committedURL: paneA,
        hasLoadError: true
      ),
      .loadRequest
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(
        targetURL: paneB,
        committedURL: paneA,
        hasLoadError: true
      ),
      .loadRequest
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(
        targetURL: paneA,
        committedURL: paneA,
        hasProvisionalNavigation: true
      ),
      .loadRequest
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(
        targetURL: "http://workstation-a.tunn:7318/?embed=1",
        committedURL: paneA
      ),
      .loadRequest
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(
        targetURL: "http://workstation-a.tunn:7318/other?embed=1#/pane/b",
        committedURL: paneA
      ),
      .loadRequest
    )
    XCTAssertEqual(
      BrowserNavigationPolicy.classifyLoadUrl(
        targetURL: "http://workstation-b.tunn:7318/?embed=1#/pane/b",
        committedURL: paneA
      ),
      .loadRequest
    )
  }

  func testReusedFragmentSwitchStateSuppressesStaleUrlsUntilTargetSettles() {
    let paneA = "http://workstation-a.tunn:7318/?embed=1#/pane/a?theme=dark&tabs=1"
    let paneB = "http://workstation-a.tunn:7318/?embed=1#/pane/b?theme=dark&tabs=1"
    let paneNormalized = "http://workstation-a.tunn:7318/?embed=1#/pane/default?theme=dark"

    var state = BrowserReusedFragmentSwitchState()
    XCTAssertFalse(state.isPending)
    XCTAssertFalse(state.shouldSuppressNavigationEmit(liveURL: paneA))

    // Begin reused switch A -> B: suppress nil, empty, and stale pre-switch A.
    state.beginSwitch(from: paneA, to: paneB)
    XCTAssertTrue(state.isPending)
    XCTAssertEqual(state.staleURL, paneA)
    XCTAssertEqual(state.targetURL, paneB)
    XCTAssertTrue(state.shouldSuppressNavigationEmit(liveURL: nil))
    XCTAssertTrue(state.shouldSuppressNavigationEmit(liveURL: ""))
    XCTAssertTrue(state.shouldSuppressNavigationEmit(liveURL: paneA))
    XCTAssertTrue(state.isPending)

    // Once target B settles, clear pending state and allow emit through.
    XCTAssertFalse(state.shouldSuppressNavigationEmit(liveURL: paneB))
    XCTAssertFalse(state.isPending)
    XCTAssertNil(state.staleURL)
    XCTAssertFalse(state.shouldSuppressNavigationEmit(liveURL: paneA))

    // SPA hash normalization/redirect (different fragment from stale A and target B)
    // must NOT stay suppressed forever — clear pending state and emit immediately.
    state.beginSwitch(from: paneA, to: paneB)
    XCTAssertFalse(state.shouldSuppressNavigationEmit(liveURL: paneNormalized))
    XCTAssertFalse(state.isPending)

    // Rapid A -> B -> A switch: once target updates back to A, liveURL == A matches
    // targetURL and clears suppression immediately.
    state.beginSwitch(from: paneA, to: paneB)
    state.updateTarget(paneA)
    XCTAssertFalse(state.shouldSuppressNavigationEmit(liveURL: paneA))
    XCTAssertFalse(state.isPending)

    // Navigating away to a different document clears pending state and allows emit.
    state.beginSwitch(from: paneA, to: paneB)
    XCTAssertFalse(
      state.shouldSuppressNavigationEmit(liveURL: "http://workstation-a.tunn:7318/login")
    )
    XCTAssertFalse(state.isPending)

    // Explicit reset clears pending state immediately.
    state.beginSwitch(from: paneA, to: paneB)
    state.reset()
    XCTAssertFalse(state.isPending)
    XCTAssertNil(state.staleURL)
    XCTAssertFalse(state.shouldSuppressNavigationEmit(liveURL: paneA))
  }

  func testParseJavaScriptBoolResultAcceptsBooleansAndRejectsNumbersAndStrings() {
    XCTAssertTrue(TunnBrowserPlatformView.parseJavaScriptBoolResult(true))
    XCTAssertFalse(TunnBrowserPlatformView.parseJavaScriptBoolResult(false))
    XCTAssertTrue(TunnBrowserPlatformView.parseJavaScriptBoolResult(NSNumber(value: true)))
    XCTAssertFalse(TunnBrowserPlatformView.parseJavaScriptBoolResult(NSNumber(value: false)))
    XCTAssertFalse(TunnBrowserPlatformView.parseJavaScriptBoolResult(NSNumber(value: 1)))
    XCTAssertFalse(TunnBrowserPlatformView.parseJavaScriptBoolResult(1))
    XCTAssertFalse(TunnBrowserPlatformView.parseJavaScriptBoolResult("true"))
    XCTAssertFalse(TunnBrowserPlatformView.parseJavaScriptBoolResult(nil))
    XCTAssertFalse(TunnBrowserPlatformView.parseJavaScriptBoolResult(NSNull()))
  }

  func testReplaceFragmentScriptUsesHistoryReplaceStateAndDispatchesHashChangeEvent() {
    let script = TunnBrowserPlatformView.replaceFragmentScript
    XCTAssertTrue(script.contains("window.history.replaceState(window.history.state, \"\", nextUrl);"))
    XCTAssertTrue(script.contains("HashChangeEvent"))
    XCTAssertTrue(script.contains("new HashChangeEvent(\"hashchange\""))
    XCTAssertTrue(script.contains("window.dispatchEvent(event);"))
    XCTAssertFalse(
      script.contains("window.location.replace"),
      "replaceFragmentScript must not call window.location.replace (triggers full WebKit HTTP reload over SOCKS5 proxy)"
    )
    XCTAssertFalse(
      script.contains("window.location.hash ="),
      "replaceFragmentScript must not assign window.location.hash (triggers full WebKit HTTP reload over SOCKS5 proxy)"
    )
  }

  func testShouldShowFragmentTransitionCoverActivatesOnlyForReusedProxyReadyFragmentChangeWithVisibleColor() {
    let paneA = "http://workstation-a.tunn:7318/?embed=1#/pane/a?theme=dark"
    let paneB = "http://workstation-a.tunn:7318/?embed=1#/pane/b?theme=dark"
    let opaqueColor = BrowserArgbColor(argb32: 0xFF11111B)
    let clearColor = BrowserArgbColor(argb32: 0x0011111B)

    XCTAssertTrue(
      BrowserNavigationPolicy.shouldShowFragmentTransitionCover(
        isReused: true,
        isProxyReady: true,
        currentURL: paneA,
        targetURL: paneB,
        backgroundColor: opaqueColor
      )
    )
    // Not reused -> false.
    XCTAssertFalse(
      BrowserNavigationPolicy.shouldShowFragmentTransitionCover(
        isReused: false,
        isProxyReady: true,
        currentURL: paneA,
        targetURL: paneB,
        backgroundColor: opaqueColor
      )
    )
    // Proxy not ready -> false.
    XCTAssertFalse(
      BrowserNavigationPolicy.shouldShowFragmentTransitionCover(
        isReused: true,
        isProxyReady: false,
        currentURL: paneA,
        targetURL: paneB,
        backgroundColor: opaqueColor
      )
    )
    // Omitted or transparent backgroundColor -> false.
    XCTAssertFalse(
      BrowserNavigationPolicy.shouldShowFragmentTransitionCover(
        isReused: true,
        isProxyReady: true,
        currentURL: paneA,
        targetURL: paneB,
        backgroundColor: nil
      )
    )
    XCTAssertFalse(
      BrowserNavigationPolicy.shouldShowFragmentTransitionCover(
        isReused: true,
        isProxyReady: true,
        currentURL: paneA,
        targetURL: paneB,
        backgroundColor: clearColor
      )
    )
    // Identical URL or non-fragment Browser URL -> false.
    XCTAssertFalse(
      BrowserNavigationPolicy.shouldShowFragmentTransitionCover(
        isReused: true,
        isProxyReady: true,
        currentURL: paneA,
        targetURL: paneA,
        backgroundColor: opaqueColor
      )
    )
    XCTAssertFalse(
      BrowserNavigationPolicy.shouldShowFragmentTransitionCover(
        isReused: true,
        isProxyReady: true,
        currentURL: "http://workstation-a.tunn:3000/dashboard?tab=1",
        targetURL: "http://workstation-a.tunn:3000/settings?tab=2#top",
        backgroundColor: opaqueColor
      )
    )
  }

  // MARK: - BrowserScrollChromeTracker

  func testScrollChromeTrackerIgnoresProgrammaticScroll() {
    var tracker = BrowserScrollChromeTracker()
    XCTAssertNil(tracker.handleScroll(y: 200, isDraggingOrDecelerating: false))
    XCTAssertFalse(tracker.chromeCollapsed)
    XCTAssertEqual(tracker.lastScrollOffset, 200)
  }

  func testScrollChromeTrackerCollapsesAndExpandsWithThresholds() {
    var tracker = BrowserScrollChromeTracker()

    // Scroll down 28pt (not strictly > 28): should not collapse yet.
    XCTAssertNil(tracker.handleScroll(y: 28, isDraggingOrDecelerating: true))
    XCTAssertFalse(tracker.chromeCollapsed)

    // Scroll down 1 more pt (total 29 > 28): collapses.
    XCTAssertEqual(tracker.handleScroll(y: 29, isDraggingOrDecelerating: true), true)
    XCTAssertTrue(tracker.chromeCollapsed)

    // Further downward scroll does not re-emit true.
    XCTAssertNil(tracker.handleScroll(y: 100, isDraggingOrDecelerating: true))
    XCTAssertTrue(tracker.chromeCollapsed)

    // Scroll up 16pt (not strictly < -16): should not expand yet.
    XCTAssertNil(tracker.handleScroll(y: 84, isDraggingOrDecelerating: true))
    XCTAssertTrue(tracker.chromeCollapsed)

    // Scroll up 1 more pt (total -17 < -16): expands.
    XCTAssertEqual(tracker.handleScroll(y: 83, isDraggingOrDecelerating: true), false)
    XCTAssertFalse(tracker.chromeCollapsed)

    // Further upward scroll does not re-emit false.
    XCTAssertNil(tracker.handleScroll(y: 40, isDraggingOrDecelerating: true))
  }

  func testScrollChromeTrackerDirectionReversalResetsAccumulator() {
    var tracker = BrowserScrollChromeTracker()
    // Accumulate +20 down.
    XCTAssertNil(tracker.handleScroll(y: 20, isDraggingOrDecelerating: true))
    // Reverse up 5 -> resets accumulator to -5.
    XCTAssertNil(tracker.handleScroll(y: 15, isDraggingOrDecelerating: true))
    // Scroll down 20 -> resets accumulator to +20 (still <= 28, so no collapse).
    XCTAssertNil(tracker.handleScroll(y: 35, isDraggingOrDecelerating: true))
    XCTAssertFalse(tracker.chromeCollapsed)
    // Scroll down 10 more -> +30 > 28 -> collapses.
    XCTAssertEqual(tracker.handleScroll(y: 45, isDraggingOrDecelerating: true), true)
  }

  func testScrollChromeTrackerAtTopAlwaysExpands() {
    var tracker = BrowserScrollChromeTracker(chromeCollapsed: true, lastScrollOffset: 10)
    // Bounce to y <= 0 expands immediately even if delta is < expandThreshold.
    XCTAssertEqual(tracker.handleScroll(y: 0, isDraggingOrDecelerating: true), false)
    XCTAssertFalse(tracker.chromeCollapsed)
    // Negative rubber-band when already expanded emits nil.
    XCTAssertNil(tracker.handleScroll(y: -12, isDraggingOrDecelerating: true))
  }

  // MARK: - BrowserProxyConfig

  func testProxyConfigBuildsValidProxy() {
    XCTAssertNotNil(
      BrowserProxyConfig.socksProxy(
        host: "127.0.0.1",
        portNumber: 1080
      )
    )
    XCTAssertNotNil(
      BrowserProxyConfig.socksProxy(
        host: "127.0.0.1",
        portNumber: 65535
      )
    )
    XCTAssertNotNil(
      BrowserProxyConfig.socksProxy(from: [
        "proxyHost": "127.0.0.1",
        "proxyPort": 1080,
      ])
    )
  }

  func testProxyConfigRejectsInvalidInputs() {
    XCTAssertNil(BrowserProxyConfig.socksProxy(host: "", portNumber: 1080))
    XCTAssertNil(BrowserProxyConfig.socksProxy(host: "127.0.0.1", portNumber: 0))
    XCTAssertNil(BrowserProxyConfig.socksProxy(host: "127.0.0.1", portNumber: -1))
    XCTAssertNil(BrowserProxyConfig.socksProxy(host: "127.0.0.1", portNumber: 65536))
    XCTAssertNil(BrowserProxyConfig.socksProxy(from: [:]))
    XCTAssertNil(BrowserProxyConfig.socksProxy(from: ["proxyHost": "127.0.0.1"]))
    XCTAssertNil(BrowserProxyConfig.socksProxy(from: ["proxyPort": 1080]))
  }

  func testProxyConfigRejectsInteriorWhitespaceAndBoolPorts() {
    XCTAssertNotNil(BrowserProxyConfig.socksProxy(host: " 127.0.0.1 ", portNumber: 1080))
    XCTAssertNil(BrowserProxyConfig.socksProxy(host: "   ", portNumber: 1080))
    XCTAssertNil(BrowserProxyConfig.socksProxy(host: "bad host", portNumber: 1080))
    XCTAssertNil(BrowserProxyConfig.socksProxy(host: "127.0.0.1\t80", portNumber: 1080))
    XCTAssertNil(BrowserProxyConfig.socksProxy(host: "127.0.0.1\n80", portNumber: 1080))

    // NSNumber(value: true) / Swift Bool must never bridge as Int(1) or Int(0).
    XCTAssertNil(BrowserProxyConfig.socksProxy(from: [
      "proxyHost": "127.0.0.1",
      "proxyPort": NSNumber(value: true),
    ]))
    XCTAssertNil(BrowserProxyConfig.socksProxy(from: [
      "proxyHost": "127.0.0.1",
      "proxyPort": NSNumber(value: false),
    ]))
    XCTAssertNil(BrowserProxyConfig.socksProxy(from: [
      "proxyHost": "127.0.0.1",
      "proxyPort": true,
    ]))
    XCTAssertNil(BrowserProxyConfig.socksProxy(from: [
      "proxyHost": "127.0.0.1",
      "proxyPort": false,
    ]))
    XCTAssertNil(BrowserProxyConfig.socksProxy(from: [
      "proxyHost": "127.0.0.1",
      "proxyPort": 1080.0,
    ]))
    XCTAssertNil(BrowserProxyConfig.socksProxy(from: [
      "proxyHost": "bad host",
      "proxyPort": 1080,
    ]))
    // Real integer 1 (including bridged NSNumber) remains valid.
    XCTAssertNotNil(BrowserProxyConfig.socksProxy(from: [
      "proxyHost": "127.0.0.1",
      "proxyPort": NSNumber(value: 1),
    ]))
  }

  func testInitialProxyDecisionClassifiesDirectProxyAndInvalid() {
    let directCases: [[String: Any]] = [
      [:],
      ["proxyHost": "", "proxyPort": 0],
      ["proxyHost": "   ", "proxyPort": 0],
      ["proxyHost": NSNull(), "proxyPort": NSNull()],
      ["proxyHost": ""],
      ["proxyPort": 0],
      ["proxyPort": NSNumber(value: 0)],
    ]
    for params in directCases {
      switch BrowserProxyConfig.initialProxyDecision(from: params) {
      case .direct:
        break
      default:
        XCTFail("Expected .direct for \(params)")
      }
    }

    let proxyCases: [[String: Any]] = [
      ["proxyHost": "127.0.0.1", "proxyPort": 1080],
      ["proxyHost": " 127.0.0.1 ", "proxyPort": NSNumber(value: 1080)],
      ["proxyHost": "::1", "proxyPort": Int64(65535)],
      ["proxyHost": "127.0.0.1", "proxyPort": NSNumber(value: 1)],
    ]
    for params in proxyCases {
      switch BrowserProxyConfig.initialProxyDecision(from: params) {
      case .proxy:
        break
      default:
        XCTFail("Expected .proxy for \(params)")
      }
    }

    let invalidCases: [[String: Any]] = [
      ["proxyHost": "127.0.0.1", "proxyPort": 0],
      ["proxyHost": "127.0.0.1"],
      ["proxyHost": "", "proxyPort": 1080],
      ["proxyPort": 1080],
      ["proxyHost": "bad host", "proxyPort": 1080],
      ["proxyHost": "127.0.0.1\tfoo", "proxyPort": 1080],
      ["proxyHost": "127.0.0.1", "proxyPort": -1],
      ["proxyHost": "127.0.0.1", "proxyPort": 65536],
      ["proxyHost": "127.0.0.1", "proxyPort": Int64(4_294_967_296)],
      ["proxyHost": "127.0.0.1", "proxyPort": true],
      ["proxyHost": "127.0.0.1", "proxyPort": false],
      ["proxyHost": "127.0.0.1", "proxyPort": NSNumber(value: true)],
      ["proxyHost": "127.0.0.1", "proxyPort": NSNumber(value: false)],
      ["proxyHost": "127.0.0.1", "proxyPort": 1080.0],
      ["proxyHost": "127.0.0.1", "proxyPort": "1080"],
      ["proxyHost": 1234, "proxyPort": 1080],
    ]
    for params in invalidCases {
      switch BrowserProxyConfig.initialProxyDecision(from: params) {
      case .invalid:
        break
      default:
        XCTFail("Expected .invalid for \(params)")
      }
    }
  }

  @MainActor
  func testPlatformViewInvalidProxyFailsClosedWithoutClobberingDefaultStore() throws {
    let defaultStore = WKWebsiteDataStore.default()
    let originalProxies = defaultStore.proxyConfigurations
    defer {
      defaultStore.proxyConfigurations = originalProxies
    }

    let sentinelProxy = try XCTUnwrap(
      BrowserProxyConfig.socksProxy(host: "127.0.0.1", portNumber: 1080)
    )
    defaultStore.proxyConfigurations = [sentinelProxy]

    let messenger = FakeBrowserBinaryMessenger()
    let invalidParamSets: [[String: Any]] = [
      [
        "proxyHost": "127.0.0.1",
        "proxyPort": 0,
        "initialUrl": "https://internal.tunn/secret",
      ],
      [
        "proxyHost": "127.0.0.1",
        "proxyPort": NSNumber(value: true),
        "initialUrl": "https://internal.tunn/secret",
      ],
      [
        "proxyHost": "bad host",
        "proxyPort": 1080,
        "initialUrl": "https://internal.tunn/secret",
      ],
    ]

    for (idx, params) in invalidParamSets.enumerated() {
      let view = TunnBrowserPlatformView(
        frame: CGRect(x: 0, y: 0, width: 320, height: 480),
        viewId: Int64(9000 + idx),
        arguments: params,
        messenger: messenger,
        externalUrlOpener: { _ in }
      )
      XCTAssertFalse(view.isProxyReady, "Invalid proxy params must stay fail-closed")
      XCTAssertEqual(
        defaultStore.proxyConfigurations.count,
        1,
        "Invalid proxy params must NOT clobber shared WKWebsiteDataStore.default().proxyConfigurations"
      )
      XCTAssertEqual(view.pendingLoadURL?.absoluteString, "https://internal.tunn/secret")
      XCTAssertNil(view.webView.url, "Invalid proxy init must not load initialUrl unproxied")
    }

    // Verify invalid updateProxy throws bad-proxy without clearing defaultStore, and
    // a subsequent valid updateProxy recovers and flushes pendingLoadURL.
    let view = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9100,
      arguments: [
        "proxyHost": "127.0.0.1",
        "proxyPort": 0,
        "initialUrl": "https://internal.tunn/init",
      ],
      messenger: messenger,
      externalUrlOpener: { _ in }
    )
    XCTAssertFalse(view.isProxyReady)
    XCTAssertEqual(view.pendingLoadURL?.absoluteString, "https://internal.tunn/init")

    try view.loadUrl(url: "https://internal.tunn/next")
    XCTAssertEqual(view.pendingLoadURL?.absoluteString, "https://internal.tunn/next")
    XCTAssertNil(view.webView.url)

    XCTAssertThrowsError(
      try view.updateProxy(proxy: BridgeBrowserProxyConfig(host: "127.0.0.1", port: 0))
    ) { error in
      XCTAssertEqual((error as? BrowserBridgeError)?.code, "bad-proxy")
    }
    XCTAssertThrowsError(
      try view.updateProxy(proxy: BridgeBrowserProxyConfig(host: "bad host", port: 1080))
    ) { error in
      XCTAssertEqual((error as? BrowserBridgeError)?.code, "bad-proxy")
    }
    XCTAssertFalse(view.isProxyReady)
    XCTAssertEqual(defaultStore.proxyConfigurations.count, 1)
    XCTAssertEqual(view.pendingLoadURL?.absoluteString, "https://internal.tunn/next")

    // Valid proxy update applies proxy, flips isProxyReady, and flushes pendingLoadURL.
    try view.updateProxy(proxy: BridgeBrowserProxyConfig(host: "127.0.0.1", port: 1081))
    XCTAssertTrue(view.isProxyReady)
    XCTAssertEqual(defaultStore.proxyConfigurations.count, 1)
    XCTAssertNil(view.pendingLoadURL)

    // Explicit direct update clears proxyConfigurations and flushes queued load.
    let directView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9101,
      arguments: [
        "proxyHost": "127.0.0.1",
        "proxyPort": 0,
        "initialUrl": "https://internal.tunn/vpn",
      ],
      messenger: messenger,
      externalUrlOpener: { _ in }
    )
    XCTAssertFalse(directView.isProxyReady)
    XCTAssertEqual(defaultStore.proxyConfigurations.count, 1)
    try directView.updateProxy(proxy: BridgeBrowserProxyConfig(host: "", port: 0))
    XCTAssertTrue(directView.isProxyReady)
    XCTAssertTrue(defaultStore.proxyConfigurations.isEmpty)
    XCTAssertNil(directView.pendingLoadURL)
  }

  @MainActor
  func testPlatformViewLoadUrlAndInitialUrlEnforceSchemePolicy() throws {
    let messenger = FakeBrowserBinaryMessenger()
    var openedExternal: [String] = []
    let isolatedStore = WKWebsiteDataStore.nonPersistent()

    // Start fail-closed so queued https:// pendingLoadURL can be observed.
    let view = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9200,
      arguments: [
        "proxyHost": "127.0.0.1",
        "proxyPort": 0,
        "initialUrl": "https://workstation-a.tunn:8080/queued",
      ],
      messenger: messenger,
      dataStore: isolatedStore,
      externalUrlOpener: { url in
        openedExternal.append(url.absoluteString)
      }
    )

    // Exhaust WebContent termination reload budget (2 reloads within window).
    let t0 = Date(timeIntervalSince1970: 1_000)
    XCTAssertTrue(view.terminationReloadGuard.shouldReload(hasURL: true, now: t0))
    XCTAssertTrue(view.terminationReloadGuard.shouldReload(hasURL: true, now: t0.addingTimeInterval(1)))
    XCTAssertFalse(view.terminationReloadGuard.shouldReload(hasURL: true, now: t0.addingTimeInterval(2)))
    XCTAssertEqual(view.terminationReloadGuard.consecutiveTerminationReloads, 2)

    // External schemes open directly via externalUrlOpener without throwing bad-url or
    // mutating terminationReloadGuard, lastRequestedURL, or pendingLoadURL.
    for extUrl in ["mailto:dev@example.com", "tel:+15551234567", "sms:+15551234567"] {
      XCTAssertNoThrow(try view.loadUrl(url: extUrl))
      XCTAssertEqual(view.terminationReloadGuard.consecutiveTerminationReloads, 2)
      XCTAssertEqual(view.lastRequestedURL, "https://workstation-a.tunn:8080/queued")
      XCTAssertEqual(view.pendingLoadURL?.absoluteString, "https://workstation-a.tunn:8080/queued")
    }
    XCTAssertEqual(
      openedExternal,
      ["mailto:dev@example.com", "tel:+15551234567", "sms:+15551234567"]
    )

    // Blocked schemes are silent no-ops (no bad-url, no external handoff, no state mutation).
    for blockedUrl in ["file:///etc/hosts", "ftp://example.com/archive.tar", "custom://action"] {
      XCTAssertNoThrow(try view.loadUrl(url: blockedUrl))
      XCTAssertEqual(view.terminationReloadGuard.consecutiveTerminationReloads, 2)
      XCTAssertEqual(view.lastRequestedURL, "https://workstation-a.tunn:8080/queued")
      XCTAssertEqual(view.pendingLoadURL?.absoluteString, "https://workstation-a.tunn:8080/queued")
    }
    XCTAssertEqual(openedExternal.count, 3)

    // Syntactically invalid URLs still throw bad-url without mutating state.
    XCTAssertThrowsError(try view.loadUrl(url: "http://")) { error in
      XCTAssertEqual((error as? BrowserBridgeError)?.code, "bad-url")
    }
    XCTAssertEqual(view.terminationReloadGuard.consecutiveTerminationReloads, 2)
    XCTAssertEqual(view.lastRequestedURL, "https://workstation-a.tunn:8080/queued")
    XCTAssertEqual(view.pendingLoadURL?.absoluteString, "https://workstation-a.tunn:8080/queued")

    // Allowed in-WebView URL resets reload guard and updates lastRequestedURL + pendingLoadURL.
    try view.loadUrl(url: "https://workstation-a.tunn:8080/fresh")
    XCTAssertEqual(view.terminationReloadGuard.consecutiveTerminationReloads, 0)
    XCTAssertEqual(view.lastRequestedURL, "https://workstation-a.tunn:8080/fresh")
    XCTAssertEqual(view.pendingLoadURL?.absoluteString, "https://workstation-a.tunn:8080/fresh")

    // initialUrl also routes through schemeDecision before mutating lastRequestedURL/pendingLoadURL.
    var initExternal: [String] = []
    let mailtoView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9201,
      arguments: ["initialUrl": "mailto:init@example.com"],
      messenger: messenger,
      dataStore: WKWebsiteDataStore.nonPersistent(),
      externalUrlOpener: { url in initExternal.append(url.absoluteString) }
    )
    XCTAssertEqual(initExternal, ["mailto:init@example.com"])
    XCTAssertEqual(mailtoView.lastRequestedURL, "")
    XCTAssertNil(mailtoView.pendingLoadURL)

    var blockedExternal: [String] = []
    let fileView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9202,
      arguments: ["initialUrl": "file:///etc/hosts"],
      messenger: messenger,
      dataStore: WKWebsiteDataStore.nonPersistent(),
      externalUrlOpener: { url in blockedExternal.append(url.absoluteString) }
    )
    XCTAssertTrue(blockedExternal.isEmpty)
    XCTAssertEqual(fileView.lastRequestedURL, "")
    XCTAssertNil(fileView.pendingLoadURL)

    // requestReload() while fail-closed must NOT load unproxied.
    let reloadView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9203,
      arguments: [
        "proxyHost": "127.0.0.1",
        "proxyPort": 0,
        "initialUrl": "https://internal.tunn/reload-check",
      ],
      messenger: messenger,
      dataStore: WKWebsiteDataStore.nonPersistent(),
      externalUrlOpener: { _ in }
    )
    XCTAssertFalse(reloadView.isProxyReady)
    reloadView.requestReload()
    XCTAssertEqual(reloadView.pendingLoadURL?.absoluteString, "https://internal.tunn/reload-check")
    XCTAssertNil(reloadView.webView.url)
  }

  @MainActor
  func testPooledReusedViewWithInvalidProxyDoesNotClobberStoreAndFailsClosed() throws {
    let messenger = FakeBrowserBinaryMessenger()
    let tabId = "t465-reused-invalid-proxy-tab"
    let isolatedStore = WKWebsiteDataStore.nonPersistent()
    let sentinelProxy = try XCTUnwrap(
      BrowserProxyConfig.socksProxy(host: "127.0.0.1", portNumber: 1080)
    )
    isolatedStore.proxyConfigurations = [sentinelProxy]

    let config = WKWebViewConfiguration()
    config.websiteDataStore = isolatedStore
    let pooledWebView = WKWebView(frame: CGRect(x: 0, y: 0, width: 320, height: 480), configuration: config)
    TunnBrowserViewPool.shared.park(
      tabId: tabId,
      webView: pooledWebView,
      dataStore: isolatedStore,
      lastURL: "https://internal.tunn/existing"
    )

    let reusedView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9210,
      arguments: [
        "tabId": tabId,
        "proxyHost": "127.0.0.1",
        "proxyPort": NSNumber(value: true),
      ],
      messenger: messenger,
      externalUrlOpener: { _ in }
    )
    defer {
      reusedView.markReleased()
    }

    XCTAssertTrue(reusedView.webView === pooledWebView)
    XCTAssertFalse(reusedView.isProxyReady)
    XCTAssertEqual(
      isolatedStore.proxyConfigurations.count,
      1,
      "Reused pooled tab with invalid proxy must not strip existing proxyConfigurations"
    )
    try reusedView.loadUrl(url: "https://internal.tunn/queued-after-reuse")
    XCTAssertEqual(
      reusedView.pendingLoadURL?.absoluteString,
      "https://internal.tunn/queued-after-reuse"
    )
  }

  @MainActor
  func testPooledReusedViewRoutesSameDocumentFragmentAndPreservesOrdinaryTabs() throws {
    let messenger = FakeBrowserBinaryMessenger()

    // 1. Warm Chat switch with valid proxy: routes same-document `#` change synchronously.
    let chatTabId = "t583-reused-chat-valid-proxy"
    let chatStore = WKWebsiteDataStore.nonPersistent()
    let chatConfig = WKWebViewConfiguration()
    chatConfig.websiteDataStore = chatStore
    let chatWebView = WKWebView(frame: CGRect(x: 0, y: 0, width: 320, height: 480), configuration: chatConfig)
    let paneAUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark"
    let paneBUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark"
    TunnBrowserViewPool.shared.park(
      tabId: chatTabId,
      webView: chatWebView,
      dataStore: chatStore,
      lastURL: paneAUrl
    )

    let chatReused = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9220,
      arguments: [
        "tabId": chatTabId,
        "proxyHost": "127.0.0.1",
        "proxyPort": 1080,
        "initialUrl": paneBUrl,
      ],
      messenger: messenger,
      externalUrlOpener: { _ in }
    )
    defer { chatReused.markReleased() }

    XCTAssertTrue(chatReused.webView === chatWebView)
    XCTAssertTrue(chatReused.isProxyReady)
    XCTAssertEqual(chatReused.lastRequestedURL, paneBUrl)
    XCTAssertNil(chatReused.pendingLoadURL)

    // 2. Warm Chat switch with invalid proxy: stays fail-closed and queues pendingLoadURL.
    let failClosedTabId = "t583-reused-chat-fail-closed"
    let failClosedStore = WKWebsiteDataStore.nonPersistent()
    let failClosedConfig = WKWebViewConfiguration()
    failClosedConfig.websiteDataStore = failClosedStore
    let failClosedWebView = WKWebView(frame: CGRect(x: 0, y: 0, width: 320, height: 480), configuration: failClosedConfig)
    TunnBrowserViewPool.shared.park(
      tabId: failClosedTabId,
      webView: failClosedWebView,
      dataStore: failClosedStore,
      lastURL: paneAUrl
    )

    let failClosedReused = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9221,
      arguments: [
        "tabId": failClosedTabId,
        "proxyHost": "127.0.0.1",
        "proxyPort": 0,
        "initialUrl": paneBUrl,
      ],
      messenger: messenger,
      externalUrlOpener: { _ in }
    )
    defer { failClosedReused.markReleased() }

    XCTAssertTrue(failClosedReused.webView === failClosedWebView)
    XCTAssertFalse(failClosedReused.isProxyReady)
    XCTAssertEqual(failClosedReused.lastRequestedURL, paneBUrl)
    XCTAssertEqual(failClosedReused.pendingLoadURL?.absoluteString, paneBUrl)
    XCTAssertNil(failClosedReused.webView.url)

    // 3. Ordinary Browser tab `.reused` with differing path/query must NOT reload or overwrite lastRequestedURL.
    let browserTabId = "t583-reused-ordinary-browser-tab"
    let browserStore = WKWebsiteDataStore.nonPersistent()
    let browserConfig = WKWebViewConfiguration()
    browserConfig.websiteDataStore = browserStore
    let browserWebView = WKWebView(frame: CGRect(x: 0, y: 0, width: 320, height: 480), configuration: browserConfig)
    let liveBrowserUrl = "http://workstation-a.tunn:3000/dashboard?tab=1"
    TunnBrowserViewPool.shared.park(
      tabId: browserTabId,
      webView: browserWebView,
      dataStore: browserStore,
      lastURL: liveBrowserUrl
    )

    let browserReused = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9222,
      arguments: [
        "tabId": browserTabId,
        "proxyHost": "127.0.0.1",
        "proxyPort": 0,
        "initialUrl": "http://workstation-a.tunn:3000/settings?tab=2#section",
      ],
      messenger: messenger,
      externalUrlOpener: { _ in }
    )
    defer { browserReused.markReleased() }

    XCTAssertTrue(browserReused.webView === browserWebView)
    XCTAssertEqual(browserReused.lastRequestedURL, liveBrowserUrl)
    XCTAssertNil(browserReused.pendingLoadURL)
  }

  // MARK: - BrowserNavigationHelpers

  func testFailingUrlPriorityChain() {
    let withUserInfo = NSError(
      domain: NSURLErrorDomain,
      code: NSURLErrorCannotConnectToHost,
      userInfo: [NSURLErrorFailingURLStringErrorKey: "https://failing.test/a"]
    )
    XCTAssertEqual(
      BrowserNavigationHelpers.failingUrl(
        for: withUserInfo,
        lastRequestedURL: "https://requested.test/b",
        webViewURL: URL(string: "https://webview.test/c")
      ),
      "https://failing.test/a"
    )

    let withoutUserInfo = NSError(domain: NSURLErrorDomain, code: NSURLErrorTimedOut)
    XCTAssertEqual(
      BrowserNavigationHelpers.failingUrl(
        for: withoutUserInfo,
        lastRequestedURL: "https://requested.test/b",
        webViewURL: URL(string: "https://webview.test/c")
      ),
      "https://requested.test/b"
    )

    XCTAssertEqual(
      BrowserNavigationHelpers.failingUrl(
        for: withoutUserInfo,
        lastRequestedURL: "",
        webViewURL: URL(string: "https://webview.test/c")
      ),
      "https://webview.test/c"
    )

    XCTAssertEqual(
      BrowserNavigationHelpers.failingUrl(
        for: withoutUserInfo,
        lastRequestedURL: "",
        webViewURL: nil
      ),
      ""
    )
  }

  func testShouldIgnoreLoadError() {
    let cancelled = NSError(domain: NSURLErrorDomain, code: NSURLErrorCancelled)
    let timedOut = NSError(domain: NSURLErrorDomain, code: NSURLErrorTimedOut)
    XCTAssertTrue(BrowserNavigationHelpers.shouldIgnoreLoadError(cancelled))
    XCTAssertFalse(BrowserNavigationHelpers.shouldIgnoreLoadError(timedOut))
  }

  // MARK: - TunnBrowserScripts

  func testFaviconDataUrlValidation() {
    XCTAssertEqual(
      TunnBrowserScripts.faviconDataUrl("data:image/png;base64,iVBORw0KGgo="),
      "data:image/png;base64,iVBORw0KGgo="
    )
    XCTAssertNil(TunnBrowserScripts.faviconDataUrl("data:text/plain;base64,SGVsbG8="))
    XCTAssertNil(TunnBrowserScripts.faviconDataUrl("https://example.test/favicon.ico"))
    XCTAssertNil(TunnBrowserScripts.faviconDataUrl(NSNull()))
    XCTAssertNil(TunnBrowserScripts.faviconDataUrl(nil))
    XCTAssertNil(TunnBrowserScripts.faviconDataUrl(42))
  }

  // MARK: - Host bridge helpers

  func testClampedPageZoom() {
    XCTAssertEqual(TunnBrowserPlatformView.clampedPageZoom(0.1), 0.5)
    XCTAssertEqual(TunnBrowserPlatformView.clampedPageZoom(0.5), 0.5)
    XCTAssertEqual(TunnBrowserPlatformView.clampedPageZoom(1.25), 1.25)
    XCTAssertEqual(TunnBrowserPlatformView.clampedPageZoom(3.0), 3.0)
    XCTAssertEqual(TunnBrowserPlatformView.clampedPageZoom(9.0), 3.0)
  }

  func testFormatJavaScriptResult() {
    XCTAssertNil(TunnBrowserPlatformView.formatJavaScriptResult(nil))
    XCTAssertNil(TunnBrowserPlatformView.formatJavaScriptResult(NSNull()))
    XCTAssertEqual(TunnBrowserPlatformView.formatJavaScriptResult("hello"), "hello")
    XCTAssertEqual(TunnBrowserPlatformView.formatJavaScriptResult(NSNumber(value: true)), "true")
    XCTAssertEqual(TunnBrowserPlatformView.formatJavaScriptResult(NSNumber(value: false)), "false")
    XCTAssertEqual(TunnBrowserPlatformView.formatJavaScriptResult(true), "true")
    XCTAssertEqual(TunnBrowserPlatformView.formatJavaScriptResult(false), "false")
    XCTAssertEqual(TunnBrowserPlatformView.formatJavaScriptResult(NSNumber(value: 1)), "1")
    XCTAssertEqual(TunnBrowserPlatformView.formatJavaScriptResult(NSNumber(value: 0)), "0")
    XCTAssertEqual(TunnBrowserPlatformView.formatJavaScriptResult(["a": 1]), #"{"a":1}"#)
    XCTAssertEqual(TunnBrowserPlatformView.formatJavaScriptResult([1, 2, 3]), "[1,2,3]")
    XCTAssertEqual(TunnBrowserPlatformView.formatJavaScriptResult(42), "42")
  }

  func testParseFindResult() {
    let valid = TunnBrowserPlatformView.parseFindResult([
      "activeMatch": NSNumber(value: 2),
      "totalMatches": NSNumber(value: 7),
    ])
    XCTAssertEqual(valid.activeMatch, 2)
    XCTAssertEqual(valid.totalMatches, 7)

    let empty = TunnBrowserPlatformView.parseFindResult(nil)
    XCTAssertEqual(empty.activeMatch, 0)
    XCTAssertEqual(empty.totalMatches, 0)

    let malformed = TunnBrowserPlatformView.parseFindResult("not-a-dict")
    XCTAssertEqual(malformed.activeMatch, 0)
    XCTAssertEqual(malformed.totalMatches, 0)
  }

  // MARK: - UI delegate helper

  func testDialogTitleForHost() {
    XCTAssertEqual(TunnBrowserPlatformView.dialogTitle(forHost: "localhost"), "localhost")
    XCTAssertEqual(TunnBrowserPlatformView.dialogTitle(forHost: nil), "Page")
  }
}
