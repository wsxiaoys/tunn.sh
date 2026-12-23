import Foundation
import XCTest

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
    // At exactly +10s from last reload (t0 + 12s), still not > 10s.
    XCTAssertFalse(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(12)))
    // Past > 10s cooldown window (t0 + 12.1s), resets and allows reload.
    XCTAssertTrue(guardState.shouldReload(hasURL: true, now: t0.addingTimeInterval(12.1)))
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

  func testIsValidLoadUrlMatchesAndroidValidation() {
    XCTAssertTrue(BrowserNavigationPolicy.isValidLoadUrl("http://laptop.tunn:8080"))
    XCTAssertTrue(BrowserNavigationPolicy.isValidLoadUrl("https://example.com/path?a=1#frag"))
    XCTAssertTrue(BrowserNavigationPolicy.isValidLoadUrl("about:blank"))
    XCTAssertTrue(BrowserNavigationPolicy.isValidLoadUrl("http://[::1]:8080/"))

    XCTAssertFalse(BrowserNavigationPolicy.isValidLoadUrl(""))
    XCTAssertFalse(BrowserNavigationPolicy.isValidLoadUrl("   "))
    XCTAssertFalse(BrowserNavigationPolicy.isValidLoadUrl("http://"))
    XCTAssertFalse(BrowserNavigationPolicy.isValidLoadUrl("https://"))
    XCTAssertFalse(BrowserNavigationPolicy.isValidLoadUrl("https://example.com/a b"))
    XCTAssertFalse(BrowserNavigationPolicy.isValidLoadUrl("no-scheme"))
  }

  func testSchemeDecisionClassifiesWebExternalAndBlockedSchemes() {
    XCTAssertEqual(BrowserNavigationPolicy.schemeDecision(forScheme: "https"), .allowInWebView)
    XCTAssertEqual(BrowserNavigationPolicy.schemeDecision(forScheme: "HTTP"), .allowInWebView)
    XCTAssertEqual(BrowserNavigationPolicy.schemeDecision(forScheme: "about"), .allowInWebView)
    XCTAssertEqual(BrowserNavigationPolicy.schemeDecision(forScheme: nil), .allowInWebView)

    XCTAssertEqual(BrowserNavigationPolicy.schemeDecision(forScheme: "mailto"), .openExternally)
    XCTAssertEqual(BrowserNavigationPolicy.schemeDecision(forScheme: "tel"), .openExternally)
    XCTAssertEqual(BrowserNavigationPolicy.schemeDecision(forScheme: "sms"), .openExternally)

    XCTAssertEqual(BrowserNavigationPolicy.schemeDecision(forScheme: "file"), .block)
    XCTAssertEqual(BrowserNavigationPolicy.schemeDecision(forScheme: "custom-app"), .block)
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

  func testProxyConfigBuildsValidProxyWithAndWithoutCredentials() {
    XCTAssertNotNil(
      BrowserProxyConfig.socksProxy(
        host: "127.0.0.1",
        portNumber: 1080,
        user: nil,
        password: nil
      )
    )
    XCTAssertNotNil(
      BrowserProxyConfig.socksProxy(
        host: "127.0.0.1",
        portNumber: 65535,
        user: "u",
        password: "p"
      )
    )
    XCTAssertNotNil(
      BrowserProxyConfig.socksProxy(from: [
        "proxyHost": "127.0.0.1",
        "proxyPort": 1080,
        "proxyUser": "user",
        "proxyPass": "pass",
      ])
    )
  }

  func testProxyConfigRejectsInvalidInputs() {
    XCTAssertNil(BrowserProxyConfig.socksProxy(host: "", portNumber: 1080, user: nil, password: nil))
    XCTAssertNil(BrowserProxyConfig.socksProxy(host: "127.0.0.1", portNumber: 0, user: nil, password: nil))
    XCTAssertNil(BrowserProxyConfig.socksProxy(host: "127.0.0.1", portNumber: -1, user: nil, password: nil))
    XCTAssertNil(BrowserProxyConfig.socksProxy(host: "127.0.0.1", portNumber: 65536, user: nil, password: nil))
    XCTAssertNil(BrowserProxyConfig.socksProxy(from: [:]))
    XCTAssertNil(BrowserProxyConfig.socksProxy(from: ["proxyHost": "127.0.0.1"]))
    XCTAssertNil(BrowserProxyConfig.socksProxy(from: ["proxyPort": 1080]))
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
