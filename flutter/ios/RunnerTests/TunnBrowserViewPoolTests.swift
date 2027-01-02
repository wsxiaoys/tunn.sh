import Flutter
import UIKit
import WebKit
import XCTest

private final class FakePoolTestBinaryMessenger: NSObject, FlutterBinaryMessenger {
  var sentMessages: [(channel: String, message: Data?)] = []

  func send(onChannel channel: String, message: Data?) {
    sentMessages.append((channel: channel, message: message))
  }

  func send(
    onChannel channel: String,
    message: Data?,
    binaryReply callback: FlutterBinaryReply?
  ) {
    sentMessages.append((channel: channel, message: message))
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

private final class FakePooledBrowserViewOwner: PooledBrowserViewOwner {
  let lifetime = PooledBrowserViewLifetime()
  var markReleasedCallCount = 0
  var detachForHandoffCallCount = 0
  var handoffPayload: (webView: WKWebView, dataStore: WKWebsiteDataStore, lastURL: String)?

  init(
    handoffPayload: (webView: WKWebView, dataStore: WKWebsiteDataStore, lastURL: String)? = nil
  ) {
    self.handoffPayload = handoffPayload
  }

  func markReleased() {
    lifetime.isReleased = true
    markReleasedCallCount += 1
  }

  func detachForHandoff() -> (
    webView: WKWebView,
    dataStore: WKWebsiteDataStore,
    lastURL: String
  )? {
    detachForHandoffCallCount += 1
    return handoffPayload
  }
}

private final class RecordingWKWebView: WKWebView {
  var stubbedURL: URL?
  var stubbedIsLoading = false
  var loadedRequests: [URLRequest] = []
  var reloadCallCount = 0
  var goBackCallCount = 0
  var goForwardCallCount = 0

  override var url: URL? {
    stubbedURL ?? super.url
  }

  override var isLoading: Bool {
    stubbedIsLoading
  }

  @discardableResult
  override func load(_ request: URLRequest) -> WKNavigation? {
    loadedRequests.append(request)
    return nil
  }

  @discardableResult
  override func reload() -> WKNavigation? {
    reloadCallCount += 1
    return nil
  }

  @discardableResult
  override func goBack() -> WKNavigation? {
    goBackCallCount += 1
    return nil
  }

  @discardableResult
  override func goForward() -> WKNavigation? {
    goForwardCallCount += 1
    return nil
  }
}

private final class DummyNavigationDelegate: NSObject, WKNavigationDelegate {}
private final class DummyUIDelegate: NSObject, WKUIDelegate {}

private final class RecordingNavigationDelegate: NSObject, WKNavigationDelegate {
  var didStartProvisionalCount = 0
  var didCommitCount = 0
  var didFinishCount = 0
  var onDidFinish: (() -> Void)?

  func webView(_ webView: WKWebView, didStartProvisionalNavigation navigation: WKNavigation!) {
    didStartProvisionalCount += 1
  }

  func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {
    didCommitCount += 1
  }

  func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
    didFinishCount += 1
    onDidFinish?()
  }
}

private final class FakeNavigationAction: WKNavigationAction {
  private let _request: URLRequest

  init(url: URL?) {
    if let url = url {
      _request = URLRequest(url: url)
    } else {
      _request = NSURLRequest() as URLRequest
    }
    super.init()
  }

  override var request: URLRequest {
    _request
  }
}

@MainActor
final class TunnBrowserViewPoolTests: XCTestCase {
  private func makeWebView() -> (WKWebView, WKWebsiteDataStore) {
    let store = WKWebsiteDataStore.nonPersistent()
    let config = WKWebViewConfiguration()
    config.websiteDataStore = store
    let webView = WKWebView(frame: CGRect(x: 0, y: 0, width: 320, height: 480), configuration: config)
    return (webView, store)
  }

  func testAcquireMissWhenEmpty() {
    let pool = TunnBrowserViewPool()
    switch pool.acquire(tabId: "missing-tab") {
    case .miss:
      break
    default:
      XCTFail("Expected .miss when pool is empty")
    }
  }

  func testParkAndAcquireReusesSameWebViewWithoutReload() {
    let pool = TunnBrowserViewPool()
    let (webView, store) = makeWebView()
    let container = UIView(frame: CGRect(x: 0, y: 0, width: 320, height: 480))
    container.addSubview(webView)
    webView.scrollView.refreshControl = UIRefreshControl()

    pool.park(
      tabId: "tab-1",
      webView: webView,
      dataStore: store,
      lastURL: "https://example.test/dashboard"
    )

    XCTAssertNil(webView.superview, "Parking should detach WebView from superview")
    XCTAssertNil(webView.scrollView.refreshControl, "Parking should clear refreshControl")
    XCTAssertNil(webView.uiDelegate, "Parking should clear uiDelegate")
    XCTAssertNotNil(webView.navigationDelegate, "Parking should install liveness delegate")

    let result = pool.acquire(tabId: "tab-1")
    switch result {
    case .reused(let acquiredWebView, let acquiredStore, let lastURL):
      XCTAssertTrue(acquiredWebView === webView, "Should reuse identical WKWebView instance")
      XCTAssertTrue(acquiredStore === store, "Should preserve WKWebsiteDataStore instance")
      XCTAssertEqual(lastURL, "https://example.test/dashboard")
      XCTAssertNil(acquiredWebView.navigationDelegate, "Acquire should clear liveness delegate")
      XCTAssertNil(acquiredWebView.superview)
    default:
      XCTFail("Expected .reused after parking")
    }

    // Subsequent acquire should miss once taken from the pool.
    switch pool.acquire(tabId: "tab-1") {
    case .miss:
      break
    default:
      XCTFail("Expected .miss after parked entry was acquired")
    }
  }

  func testAcquireWithActiveOwnerHandsOffDirectly() {
    let pool = TunnBrowserViewPool()
    let (webView, store) = makeWebView()
    let owner = FakePooledBrowserViewOwner(
      handoffPayload: (webView, store, "https://example.test/live")
    )
    pool.registerActive(owner, for: "tab-live")

    let result = pool.acquire(tabId: "tab-live")
    XCTAssertEqual(owner.detachForHandoffCallCount, 1)

    switch result {
    case .reused(let acquiredWebView, let acquiredStore, let lastURL):
      XCTAssertTrue(acquiredWebView === webView)
      XCTAssertTrue(acquiredStore === store)
      XCTAssertEqual(lastURL, "https://example.test/live")
    default:
      XCTFail("Expected .reused from active owner handoff")
    }
  }

  func testParkedWebViewTerminationMarksDeadAndFiresOnViewDeadOnce() {
    var deadTabs: [String] = []
    let pool = TunnBrowserViewPool(onViewDead: { tabId in
      deadTabs.append(tabId)
    })
    let (webView, store) = makeWebView()
    pool.park(
      tabId: "tab-dead",
      webView: webView,
      dataStore: store,
      lastURL: "https://example.test/page"
    )

    // Simulate WebKit reporting WebContent process termination twice.
    webView.navigationDelegate?.webViewWebContentProcessDidTerminate?(webView)
    webView.navigationDelegate?.webViewWebContentProcessDidTerminate?(webView)

    XCTAssertEqual(deadTabs, ["tab-dead"], "onViewDead should fire exactly once")

    let result = pool.acquire(tabId: "tab-dead")
    switch result {
    case .recreateFromDead(_, let lastURL):
      XCTAssertEqual(lastURL, "https://example.test/page")
      XCTAssertNil(webView.navigationDelegate, "Dead view should be torn down on acquire")
      XCTAssertNil(webView.uiDelegate)
      XCTAssertNil(webView.superview)
    default:
      XCTFail("Expected .recreateFromDead after parked process termination")
    }

    switch pool.acquire(tabId: "tab-dead") {
    case .miss:
      break
    default:
      XCTFail("Expected .miss after dead entry was consumed")
    }
  }

  func testParkWhenAnotherActiveOwnerExistsTearsDownInsteadOfParking() {
    let pool = TunnBrowserViewPool()
    let (webView, store) = makeWebView()
    let container = UIView()
    container.addSubview(webView)
    let navDelegate = DummyNavigationDelegate()
    let uiDelegate = DummyUIDelegate()
    webView.navigationDelegate = navDelegate
    webView.uiDelegate = uiDelegate
    webView.scrollView.refreshControl = UIRefreshControl()

    let activeOwner = FakePooledBrowserViewOwner()
    pool.registerActive(activeOwner, for: "tab-conflict")

    pool.park(
      tabId: "tab-conflict",
      webView: webView,
      dataStore: store,
      lastURL: "https://example.test/old"
    )

    XCTAssertNil(webView.navigationDelegate, "Torn-down view should have nil navigationDelegate")
    XCTAssertNil(webView.uiDelegate, "Torn-down view should have nil uiDelegate")
    XCTAssertNil(webView.scrollView.refreshControl)
    XCTAssertNil(webView.superview)

    // Acquire should consult the active owner (which returns nil handoffPayload -> .miss),
    // confirming the old webView was NOT parked.
    switch pool.acquire(tabId: "tab-conflict") {
    case .miss:
      break
    default:
      XCTFail("Expected .miss because old webView should have been torn down instead of parked")
    }
    XCTAssertEqual(activeOwner.detachForHandoffCallCount, 1)
  }

  func testParkReplacingExistingParkedWebViewTearsDownOldOne() {
    let pool = TunnBrowserViewPool()
    let (oldWebView, oldStore) = makeWebView()
    let (newWebView, newStore) = makeWebView()

    pool.park(
      tabId: "tab-replace",
      webView: oldWebView,
      dataStore: oldStore,
      lastURL: "https://example.test/v1"
    )
    XCTAssertNotNil(oldWebView.navigationDelegate)

    pool.park(
      tabId: "tab-replace",
      webView: newWebView,
      dataStore: newStore,
      lastURL: "https://example.test/v2"
    )

    XCTAssertNil(oldWebView.navigationDelegate, "Replaced parked WebView must be torn down")

    switch pool.acquire(tabId: "tab-replace") {
    case .reused(let acquiredWebView, _, let lastURL):
      XCTAssertTrue(acquiredWebView === newWebView)
      XCTAssertEqual(lastURL, "https://example.test/v2")
    default:
      XCTFail("Expected .reused with the replacement WebView")
    }
  }

  func testReleaseViewTearsDownParkedAndMarksActiveReleased() async throws {
    let pool = TunnBrowserViewPool()
    let (parkedWebView, store) = makeWebView()
    pool.park(
      tabId: "tab-parked",
      webView: parkedWebView,
      dataStore: store,
      lastURL: "https://example.test/parked"
    )

    let activeOwner = FakePooledBrowserViewOwner()
    pool.registerActive(activeOwner, for: "tab-active")

    try await pool.releaseView(tabId: "tab-parked")
    XCTAssertNil(parkedWebView.navigationDelegate)
    switch pool.acquire(tabId: "tab-parked") {
    case .miss:
      break
    default:
      XCTFail("Expected .miss after releaseView on parked tab")
    }

    try await pool.releaseView(tabId: "tab-active")
    XCTAssertEqual(activeOwner.markReleasedCallCount, 1)
  }

  func testReleaseAllViewsTearsDownAllParkedAndMarksAllActiveReleased() async throws {
    let pool = TunnBrowserViewPool()
    let (webViewA, storeA) = makeWebView()
    let (webViewB, storeB) = makeWebView()
    pool.park(tabId: "p1", webView: webViewA, dataStore: storeA, lastURL: "https://a.test")
    pool.park(tabId: "p2", webView: webViewB, dataStore: storeB, lastURL: "https://b.test")

    let activeA = FakePooledBrowserViewOwner()
    let activeB = FakePooledBrowserViewOwner()
    pool.registerActive(activeA, for: "a1")
    pool.registerActive(activeB, for: "a2")

    try await pool.releaseAllViews()

    XCTAssertNil(webViewA.navigationDelegate)
    XCTAssertNil(webViewB.navigationDelegate)
    XCTAssertEqual(activeA.markReleasedCallCount, 1)
    XCTAssertEqual(activeB.markReleasedCallCount, 1)

    for tabId in ["p1", "p2", "a1", "a2"] {
      switch pool.acquire(tabId: tabId) {
      case .miss:
        break
      default:
        XCTFail("Expected .miss for \(tabId) after releaseAllViews")
      }
    }
  }

  func testTeardownClearsDelegatesRefreshControlAndSuperview() {
    let (webView, _) = makeWebView()
    let container = UIView()
    container.addSubview(webView)
    let navDelegate = DummyNavigationDelegate()
    let uiDelegate = DummyUIDelegate()
    webView.navigationDelegate = navDelegate
    webView.uiDelegate = uiDelegate
    webView.scrollView.refreshControl = UIRefreshControl()

    TunnBrowserViewPool.teardown(webView: webView)

    XCTAssertNil(webView.navigationDelegate)
    XCTAssertNil(webView.uiDelegate)
    XCTAssertNil(webView.scrollView.refreshControl)
    XCTAssertNil(webView.superview)
  }

  func testReleaseViewMarksLifetimeReleasedEvenAfterOwnerWeakRefZeroes() async throws {
    let pool = TunnBrowserViewPool()
    weak var weakOwner: FakePooledBrowserViewOwner?
    let capturedLifetime: PooledBrowserViewLifetime

    do {
      let owner = FakePooledBrowserViewOwner()
      weakOwner = owner
      capturedLifetime = owner.lifetime
      pool.registerActive(owner, for: "tab-deinit-race")
    }

    XCTAssertNil(weakOwner, "Pool must not strongly retain active owner")
    XCTAssertFalse(capturedLifetime.isReleased)

    try await pool.releaseView(tabId: "tab-deinit-race")

    XCTAssertTrue(
      capturedLifetime.isReleased,
      "releaseView must mark lifetime released even after owner weak ref zeroes"
    )
    switch pool.acquire(tabId: "tab-deinit-race") {
    case .miss:
      break
    default:
      XCTFail("Expected .miss after releaseView")
    }
  }

  func testReleaseAllViewsMarksLifetimeReleasedEvenAfterOwnerWeakRefZeroes() async throws {
    let pool = TunnBrowserViewPool()
    weak var weakOwnerA: FakePooledBrowserViewOwner?
    weak var weakOwnerB: FakePooledBrowserViewOwner?
    let lifetimeA: PooledBrowserViewLifetime
    let lifetimeB: PooledBrowserViewLifetime

    do {
      let ownerA = FakePooledBrowserViewOwner()
      let ownerB = FakePooledBrowserViewOwner()
      weakOwnerA = ownerA
      weakOwnerB = ownerB
      lifetimeA = ownerA.lifetime
      lifetimeB = ownerB.lifetime
      pool.registerActive(ownerA, for: "tab-race-a")
      pool.registerActive(ownerB, for: "tab-race-b")
    }

    let aliveOwner = FakePooledBrowserViewOwner()
    pool.registerActive(aliveOwner, for: "tab-alive")

    XCTAssertNil(weakOwnerA, "Pool must not strongly retain active owner A")
    XCTAssertNil(weakOwnerB, "Pool must not strongly retain active owner B")
    XCTAssertFalse(lifetimeA.isReleased)
    XCTAssertFalse(lifetimeB.isReleased)
    XCTAssertFalse(aliveOwner.lifetime.isReleased)

    try await pool.releaseAllViews()

    XCTAssertTrue(
      lifetimeA.isReleased,
      "releaseAllViews must mark lifetime A released even after owner weak ref zeroes"
    )
    XCTAssertTrue(
      lifetimeB.isReleased,
      "releaseAllViews must mark lifetime B released even after owner weak ref zeroes"
    )
    XCTAssertTrue(aliveOwner.lifetime.isReleased)
    XCTAssertEqual(aliveOwner.markReleasedCallCount, 1)
  }

  func testRegisterActiveOverwritingExistingOwnerMarksPreviousLifetimeReleased() {
    let pool = TunnBrowserViewPool()
    let firstOwner = FakePooledBrowserViewOwner()
    pool.registerActive(firstOwner, for: "tab-overwrite")

    // Re-registering the same owner must not mark it released.
    pool.registerActive(firstOwner, for: "tab-overwrite")
    XCTAssertFalse(firstOwner.lifetime.isReleased)
    XCTAssertEqual(firstOwner.markReleasedCallCount, 0)

    // Registering a different owner for the same tabId marks the previous owner released.
    let secondOwner = FakePooledBrowserViewOwner()
    pool.registerActive(secondOwner, for: "tab-overwrite")
    XCTAssertTrue(firstOwner.lifetime.isReleased)
    XCTAssertEqual(firstOwner.markReleasedCallCount, 1)
    XCTAssertFalse(secondOwner.lifetime.isReleased)
    XCTAssertEqual(secondOwner.markReleasedCallCount, 0)

    // Overwriting an already-deallocated owner still marks its lifetime released.
    weak var weakPrevious: FakePooledBrowserViewOwner?
    let previousLifetime: PooledBrowserViewLifetime
    do {
      let expiringOwner = FakePooledBrowserViewOwner()
      weakPrevious = expiringOwner
      previousLifetime = expiringOwner.lifetime
      pool.registerActive(expiringOwner, for: "tab-overwrite-weak")
    }
    XCTAssertNil(weakPrevious)
    XCTAssertFalse(previousLifetime.isReleased)

    let replacementOwner = FakePooledBrowserViewOwner()
    pool.registerActive(replacementOwner, for: "tab-overwrite-weak")
    XCTAssertTrue(previousLifetime.isReleased)
    XCTAssertFalse(replacementOwner.lifetime.isReleased)
  }

  func testParkedNavigationPolicyAllowsWebSchemesAndNilUrl() {
    XCTAssertEqual(TunnBrowserViewPool.parkedNavigationPolicy(for: nil), .allow)

    let allowedURLs = [
      "http://example.test/page",
      "https://example.test/dashboard",
      "HTTPS://EXAMPLE.TEST/UPPER",
      "about:blank",
      "data:text/html,<h1>hi</h1>",
      "blob:https://example.test/1234",
      "javascript:void(0)",
      "/relative/path",
    ]
    for raw in allowedURLs {
      let url = URL(string: raw)
      XCTAssertNotNil(url, "Expected valid URL for \(raw)")
      XCTAssertEqual(
        TunnBrowserViewPool.parkedNavigationPolicy(for: url),
        .allow,
        "Expected .allow for parked URL \(raw)"
      )
    }

    // Exercise the actual ParkedWebViewLivenessDelegate installed on a parked WKWebView.
    let pool = TunnBrowserViewPool()
    let (webView, store) = makeWebView()
    pool.park(
      tabId: "tab-parked-allow",
      webView: webView,
      dataStore: store,
      lastURL: "https://example.test/original"
    )
    guard let delegate = webView.navigationDelegate else {
      XCTFail("Expected parked liveness delegate")
      return
    }

    for candidate in [nil, URL(string: "https://example.test/next")] {
      var received: WKNavigationActionPolicy?
      delegate.webView?(
        webView,
        decidePolicyFor: FakeNavigationAction(url: candidate),
        decisionHandler: { policy in
          received = policy
        }
      )
      XCTAssertEqual(received, .allow, "Delegate should allow \(String(describing: candidate))")
    }
  }

  func testParkedNavigationPolicyCancelsExternalAndBlockedSchemes() {
    let cancelledURLs = [
      "mailto:user@example.test",
      "MAILTO:USER@EXAMPLE.TEST",
      "tel:+15551234567",
      "sms:+15551234567",
      "file:///etc/passwd",
      "itms-apps://itunes.apple.com/app/id123",
      "myapp://callback?token=abc",
      "facetime://user@example.test",
      "ftp://example.test/archive.tar",
    ]
    for raw in cancelledURLs {
      let url = URL(string: raw)
      XCTAssertNotNil(url, "Expected valid URL for \(raw)")
      XCTAssertEqual(
        TunnBrowserViewPool.parkedNavigationPolicy(for: url),
        .cancel,
        "Expected .cancel for parked URL \(raw)"
      )
    }

    // Verify ParkedWebViewLivenessDelegate cancels external and blocked schemes
    // without mutating ParkedEntry.lastURL.
    let pool = TunnBrowserViewPool()
    let (webView, store) = makeWebView()
    pool.park(
      tabId: "tab-parked-cancel",
      webView: webView,
      dataStore: store,
      lastURL: "https://example.test/original"
    )
    guard let delegate = webView.navigationDelegate else {
      XCTFail("Expected parked liveness delegate")
      return
    }

    for raw in cancelledURLs {
      var received: WKNavigationActionPolicy?
      delegate.webView?(
        webView,
        decidePolicyFor: FakeNavigationAction(url: URL(string: raw)),
        decisionHandler: { policy in
          received = policy
        }
      )
      XCTAssertEqual(received, .cancel, "Delegate should cancel \(raw)")
    }

    switch pool.acquire(tabId: "tab-parked-cancel") {
    case .reused(_, _, let lastURL):
      XCTAssertEqual(lastURL, "https://example.test/original")
    default:
      XCTFail("Expected .reused with unchanged lastURL")
    }
  }

  func testManagedWKWebViewHidesInputAccessoryViewWhenEnabled() {
    let config = WKWebViewConfiguration()
    config.websiteDataStore = .nonPersistent()
    let managed = TunnManagedWKWebView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      configuration: config
    )
    let baseline = WKWebView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      configuration: config
    )

    XCTAssertFalse(managed.hidesInputAccessoryView)
    XCTAssertTrue(managed.inputAccessoryView === baseline.inputAccessoryView)

    managed.hidesInputAccessoryView = true
    XCTAssertNil(managed.inputAccessoryView)

    managed.hidesInputAccessoryView = false
    XCTAssertTrue(managed.inputAccessoryView === baseline.inputAccessoryView)
  }

  func testPlatformViewAppliesHideInputAccessoryViewOnFreshCreation() {
    let messenger = FakePoolTestBinaryMessenger()

    let defaultView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9501,
      arguments: [
        "proxyHost": "",
        "proxyPort": 0,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { defaultView.markReleased() }

    guard let defaultWebView = defaultView.webView as? TunnManagedWKWebView else {
      XCTFail("Expected TunnManagedWKWebView for fresh default platform view")
      return
    }
    XCTAssertFalse(defaultWebView.hidesInputAccessoryView)

    // Pass NSNumber(value: true) to match FlutterStandardMessageCodec boolean bridging.
    let hiddenView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9502,
      arguments: [
        "proxyHost": "",
        "proxyPort": 0,
        "hideInputAccessoryView": NSNumber(value: true),
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { hiddenView.markReleased() }

    guard let hiddenWebView = hiddenView.webView as? TunnManagedWKWebView else {
      XCTFail("Expected TunnManagedWKWebView for fresh chat platform view")
      return
    }
    XCTAssertTrue(hiddenWebView.hidesInputAccessoryView)
    XCTAssertNil(hiddenWebView.inputAccessoryView)
  }

  func testPlatformViewAppliesHideInputAccessoryViewOnPooledReuseAndDeadRecreate() {
    let messenger = FakePoolTestBinaryMessenger()
    let tabId = "t591-pooled-input-accessory"
    let store = WKWebsiteDataStore.nonPersistent()
    let config = WKWebViewConfiguration()
    config.websiteDataStore = store
    let pooledWebView = TunnManagedWKWebView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      configuration: config
    )
    XCTAssertFalse(pooledWebView.hidesInputAccessoryView)

    // 1. Reusing a parked view with hideInputAccessoryView=true flips it to true.
    TunnBrowserViewPool.shared.park(
      tabId: tabId,
      webView: pooledWebView,
      dataStore: store,
      lastURL: "http://workstation-a.tunn:7318/?embed=1#/pane/pane-1"
    )

    let reusedHidden = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9511,
      arguments: [
        "tabId": tabId,
        "proxyHost": "",
        "proxyPort": 0,
        "hideInputAccessoryView": true,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    XCTAssertTrue(reusedHidden.webView === pooledWebView)
    XCTAssertTrue(pooledWebView.hidesInputAccessoryView)
    XCTAssertNil(pooledWebView.inputAccessoryView)

    // 2. Active handoff/reuse with hideInputAccessoryView omitted resets it back to false.
    let reusedDefault = withExtendedLifetime(reusedHidden) {
      TunnBrowserPlatformView(
        frame: CGRect(x: 0, y: 0, width: 320, height: 480),
        viewId: 9512,
        arguments: [
          "tabId": tabId,
          "proxyHost": "",
          "proxyPort": 0,
        ],
        messenger: messenger,
        dataStore: .nonPersistent(),
        externalUrlOpener: { _ in }
      )
    }
    XCTAssertTrue(reusedDefault.webView === pooledWebView)
    XCTAssertFalse(pooledWebView.hidesInputAccessoryView)
    reusedDefault.markReleased()

    // 3. Dead parked view (.recreateFromDead) applies hideInputAccessoryView=true to the new view.
    let deadTabId = "t591-dead-input-accessory"
    let deadStore = WKWebsiteDataStore.nonPersistent()
    let deadConfig = WKWebViewConfiguration()
    deadConfig.websiteDataStore = deadStore
    let deadWebView = TunnManagedWKWebView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      configuration: deadConfig
    )
    TunnBrowserViewPool.shared.park(
      tabId: deadTabId,
      webView: deadWebView,
      dataStore: deadStore,
      lastURL: "http://workstation-a.tunn:7318/?embed=1#/pane/pane-1"
    )
    deadWebView.navigationDelegate?.webViewWebContentProcessDidTerminate?(deadWebView)

    let recreated = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9513,
      arguments: [
        "tabId": deadTabId,
        "proxyHost": "",
        "proxyPort": 0,
        "hideInputAccessoryView": true,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { recreated.markReleased() }

    XCTAssertFalse(recreated.webView === deadWebView)
    guard let recreatedManaged = recreated.webView as? TunnManagedWKWebView else {
      XCTFail("Expected TunnManagedWKWebView on .recreateFromDead")
      return
    }
    XCTAssertTrue(recreatedManaged.hidesInputAccessoryView)
    XCTAssertNil(recreatedManaged.inputAccessoryView)
  }

  func testPlatformViewAppliesAllowsBackForwardNavigationGesturesOnFreshCreation() {
    let messenger = FakePoolTestBinaryMessenger()

    let defaultView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9601,
      arguments: [
        "proxyHost": "",
        "proxyPort": 0,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { defaultView.markReleased() }
    XCTAssertTrue(defaultView.webView.allowsBackForwardNavigationGestures)

    // Pass NSNumber(value: false) to match FlutterStandardMessageCodec boolean bridging.
    let disabledView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9602,
      arguments: [
        "proxyHost": "",
        "proxyPort": 0,
        "allowsBackForwardNavigationGestures": NSNumber(value: false),
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { disabledView.markReleased() }
    XCTAssertFalse(disabledView.webView.allowsBackForwardNavigationGestures)

    let explicitEnabledView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9603,
      arguments: [
        "proxyHost": "",
        "proxyPort": 0,
        "allowsBackForwardNavigationGestures": NSNumber(value: true),
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { explicitEnabledView.markReleased() }
    XCTAssertTrue(explicitEnabledView.webView.allowsBackForwardNavigationGestures)

    // Non-Bool values safely fall back to true (standard browser gestures enabled).
    for (offset, invalidValue) in ([NSNumber(value: 0), "false", NSNull()] as [Any]).enumerated() {
      let args: [String: Any] = [
        "proxyHost": "",
        "proxyPort": 0,
        "allowsBackForwardNavigationGestures": invalidValue,
      ]
      let view = TunnBrowserPlatformView(
        frame: CGRect(x: 0, y: 0, width: 320, height: 480),
        viewId: Int64(9604 + offset),
        arguments: args,
        messenger: messenger,
        dataStore: .nonPersistent(),
        externalUrlOpener: { _ in }
      )
      defer { view.markReleased() }
      XCTAssertTrue(view.webView.allowsBackForwardNavigationGestures)
    }
  }

  func testPlatformViewUpdatesAllowsBackForwardNavigationGesturesAcrossPoolReuseAndRecreation() {
    let messenger = FakePoolTestBinaryMessenger()
    let tabId = "t604-pooled-back-forward-gestures"
    let deadTabId = "t604-dead-back-forward-gestures"

    // 1. Reusing a parked default (true) view with allowsBackForwardNavigationGestures=false flips it to false.
    let store = WKWebsiteDataStore.nonPersistent()
    let config = WKWebViewConfiguration()
    config.websiteDataStore = store
    let pooledWebView = TunnManagedWKWebView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      configuration: config
    )
    pooledWebView.allowsBackForwardNavigationGestures = true
    TunnBrowserViewPool.shared.park(
      tabId: tabId,
      webView: pooledWebView,
      dataStore: store,
      lastURL: "http://workstation-a.tunn:7318/?embed=1#/pane/pane-1"
    )

    let reusedDisabled = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9611,
      arguments: [
        "tabId": tabId,
        "proxyHost": "",
        "proxyPort": 0,
        "allowsBackForwardNavigationGestures": false,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    XCTAssertTrue(reusedDisabled.webView === pooledWebView)
    XCTAssertFalse(pooledWebView.allowsBackForwardNavigationGestures)

    // 2. Active handoff/reuse with allowsBackForwardNavigationGestures omitted resets it back to true.
    let reusedDefault = withExtendedLifetime(reusedDisabled) {
      TunnBrowserPlatformView(
        frame: CGRect(x: 0, y: 0, width: 320, height: 480),
        viewId: 9612,
        arguments: [
          "tabId": tabId,
          "proxyHost": "",
          "proxyPort": 0,
        ],
        messenger: messenger,
        dataStore: .nonPersistent(),
        externalUrlOpener: { _ in }
      )
    }
    XCTAssertTrue(reusedDefault.webView === pooledWebView)
    XCTAssertTrue(pooledWebView.allowsBackForwardNavigationGestures)

    // 3. Active handoff/reuse toggles false -> explicit true via NSNumber(value:).
    let reusedDisabledAgain = withExtendedLifetime(reusedDefault) {
      TunnBrowserPlatformView(
        frame: CGRect(x: 0, y: 0, width: 320, height: 480),
        viewId: 9613,
        arguments: [
          "tabId": tabId,
          "proxyHost": "",
          "proxyPort": 0,
          "allowsBackForwardNavigationGestures": NSNumber(value: false),
        ],
        messenger: messenger,
        dataStore: .nonPersistent(),
        externalUrlOpener: { _ in }
      )
    }
    XCTAssertTrue(reusedDisabledAgain.webView === pooledWebView)
    XCTAssertFalse(pooledWebView.allowsBackForwardNavigationGestures)

    let reusedExplicitTrue = withExtendedLifetime(reusedDisabledAgain) {
      TunnBrowserPlatformView(
        frame: CGRect(x: 0, y: 0, width: 320, height: 480),
        viewId: 9614,
        arguments: [
          "tabId": tabId,
          "proxyHost": "",
          "proxyPort": 0,
          "allowsBackForwardNavigationGestures": NSNumber(value: true),
        ],
        messenger: messenger,
        dataStore: .nonPersistent(),
        externalUrlOpener: { _ in }
      )
    }
    XCTAssertTrue(reusedExplicitTrue.webView === pooledWebView)
    XCTAssertTrue(pooledWebView.allowsBackForwardNavigationGestures)
    reusedExplicitTrue.markReleased()

    // 4. Dead parked view (.recreateFromDead) applies allowsBackForwardNavigationGestures=false to the new view.
    let deadStore = WKWebsiteDataStore.nonPersistent()
    let deadConfig = WKWebViewConfiguration()
    deadConfig.websiteDataStore = deadStore
    let deadWebView = TunnManagedWKWebView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      configuration: deadConfig
    )
    TunnBrowserViewPool.shared.park(
      tabId: deadTabId,
      webView: deadWebView,
      dataStore: deadStore,
      lastURL: "http://workstation-a.tunn:7318/?embed=1#/pane/pane-1"
    )
    deadWebView.navigationDelegate?.webViewWebContentProcessDidTerminate?(deadWebView)

    let recreated = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9615,
      arguments: [
        "tabId": deadTabId,
        "proxyHost": "",
        "proxyPort": 0,
        "allowsBackForwardNavigationGestures": false,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { recreated.markReleased() }

    XCTAssertFalse(recreated.webView === deadWebView)
    XCTAssertFalse(recreated.webView.allowsBackForwardNavigationGestures)
  }

  func testPlatformViewConfiguresPullToRefreshFromCreationParamsAndAcrossPoolReuse() {
    let messenger = FakePoolTestBinaryMessenger()
    let tabId = "t634-pooled-pull-to-refresh"

    // Default (omitted): attaches UIRefreshControl and enables vertical bounce.
    let defaultView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9701,
      arguments: [
        "proxyHost": "",
        "proxyPort": 0,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { defaultView.markReleased() }
    XCTAssertNotNil(defaultView.webView.scrollView.refreshControl)
    XCTAssertTrue(defaultView.webView.scrollView.bounces)
    XCTAssertTrue(defaultView.webView.scrollView.alwaysBounceVertical)

    // Disabled (false): omits UIRefreshControl and disables alwaysBounceVertical.
    let disabledView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9702,
      arguments: [
        "proxyHost": "",
        "proxyPort": 0,
        "pullToRefreshEnabled": NSNumber(value: false),
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { disabledView.markReleased() }
    XCTAssertNil(disabledView.webView.scrollView.refreshControl)
    XCTAssertFalse(disabledView.webView.scrollView.alwaysBounceVertical)

    // Pooled reuse transitions cleanly between disabled and enabled.
    let store = WKWebsiteDataStore.nonPersistent()
    let config = WKWebViewConfiguration()
    config.websiteDataStore = store
    let pooledWebView = TunnManagedWKWebView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      configuration: config
    )
    pooledWebView.scrollView.refreshControl = UIRefreshControl()
    pooledWebView.scrollView.alwaysBounceVertical = true
    TunnBrowserViewPool.shared.park(
      tabId: tabId,
      webView: pooledWebView,
      dataStore: store,
      lastURL: "http://workstation-a.tunn:7318/?embed=1#/pane/pane-1"
    )

    let reusedDisabled = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9703,
      arguments: [
        "tabId": tabId,
        "proxyHost": "",
        "proxyPort": 0,
        "pullToRefreshEnabled": false,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    XCTAssertTrue(reusedDisabled.webView === pooledWebView)
    XCTAssertNil(pooledWebView.scrollView.refreshControl)
    XCTAssertFalse(pooledWebView.scrollView.alwaysBounceVertical)

    let reusedEnabled = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9704,
      arguments: [
        "tabId": tabId,
        "proxyHost": "",
        "proxyPort": 0,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { reusedEnabled.markReleased() }
    XCTAssertTrue(reusedEnabled.webView === pooledWebView)
    XCTAssertNotNil(pooledWebView.scrollView.refreshControl)
    XCTAssertTrue(pooledWebView.scrollView.bounces)
    XCTAssertTrue(pooledWebView.scrollView.alwaysBounceVertical)
  }

  func testPlatformViewFragmentTransitionCoverUsesSiblingInContainerAndCleansUpOnHandoff() {
    let messenger = FakePoolTestBinaryMessenger()
    let paneAUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark"
    let paneBUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark"
    let canvasArgb = NSNumber(value: Int64(0xFF1E1E2E))

    // 1. Fresh (.miss) mount never installs a transition cover even when backgroundColor is supplied.
    let freshView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9601,
      arguments: [
        "proxyHost": "",
        "proxyPort": 0,
        "initialUrl": paneAUrl,
        "backgroundColor": canvasArgb,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { freshView.markReleased() }
    XCTAssertTrue(freshView.view() === freshView.containerView)
    XCTAssertTrue(freshView.webView.superview === freshView.containerView)
    XCTAssertNil(freshView.fragmentTransitionCoverView)
    XCTAssertFalse(freshView.hasPendingFragmentTransitionFallback)

    // 2. Reused Chat WebView with same-document `#` fragment change + valid proxy + backgroundColor
    // installs an opaque sibling cover above webView without hiding or zeroing webView.alpha.
    let tabId = "t595-reused-fragment-cover"
    let (pooledWebView, store) = makeWebView()
    TunnBrowserViewPool.shared.park(
      tabId: tabId,
      webView: pooledWebView,
      dataStore: store,
      lastURL: paneAUrl
    )

    let coveredView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9602,
      arguments: [
        "tabId": tabId,
        "proxyHost": "",
        "proxyPort": 0,
        "initialUrl": paneBUrl,
        "backgroundColor": canvasArgb,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    XCTAssertTrue(coveredView.webView === pooledWebView)
    XCTAssertTrue(coveredView.view() === coveredView.containerView)
    XCTAssertTrue(pooledWebView.superview === coveredView.containerView)
    XCTAssertEqual(pooledWebView.alpha, 1.0)
    XCTAssertFalse(pooledWebView.isHidden)
    XCTAssertNotNil(coveredView.fragmentTransitionCoverView)
    XCTAssertTrue(coveredView.fragmentTransitionCoverView?.superview === coveredView.containerView)
    XCTAssertTrue(coveredView.fragmentTransitionCoverView?.isOpaque == true)
    XCTAssertEqual(coveredView.containerView.subviews.last, coveredView.fragmentTransitionCoverView)
    XCTAssertTrue(coveredView.hasPendingFragmentTransitionFallback)
    // Cover is a sibling in containerView, never a subview of webView.
    XCTAssertFalse(pooledWebView.subviews.contains { $0 === coveredView.fragmentTransitionCoverView })

    // 3. Handoff dismisses cover, cancels fallback timer, and leaves pooled webView untouched.
    let handedOff = coveredView.detachForHandoff()
    XCTAssertNotNil(handedOff)
    XCTAssertTrue(handedOff?.webView === pooledWebView)
    XCTAssertNil(coveredView.fragmentTransitionCoverView)
    XCTAssertFalse(coveredView.hasPendingFragmentTransitionFallback)
    XCTAssertNil(pooledWebView.superview)
    XCTAssertEqual(pooledWebView.alpha, 1.0)
    XCTAssertFalse(pooledWebView.isHidden)
    TunnBrowserViewPool.teardown(webView: pooledWebView)

    // 4. Ordinary Browser tab (omitted backgroundColor) on `.reused` installs zero cover.
    let browserTabId = "t595-reused-no-bg"
    let (browserWebView, browserStore) = makeWebView()
    TunnBrowserViewPool.shared.park(
      tabId: browserTabId,
      webView: browserWebView,
      dataStore: browserStore,
      lastURL: paneAUrl
    )
    let noBgView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9603,
      arguments: [
        "tabId": browserTabId,
        "proxyHost": "",
        "proxyPort": 0,
        "initialUrl": paneBUrl,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { noBgView.markReleased() }
    XCTAssertNil(noBgView.fragmentTransitionCoverView)
    XCTAssertFalse(noBgView.hasPendingFragmentTransitionFallback)

    // 5. Invalid proxy (`!isProxyReady`) on `.reused` installs zero cover.
    let invalidProxyTabId = "t595-reused-invalid-proxy"
    let (invalidWebView, invalidStore) = makeWebView()
    TunnBrowserViewPool.shared.park(
      tabId: invalidProxyTabId,
      webView: invalidWebView,
      dataStore: invalidStore,
      lastURL: paneAUrl
    )
    let invalidProxyView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9604,
      arguments: [
        "tabId": invalidProxyTabId,
        "proxyHost": "127.0.0.1",
        "proxyPort": 0,
        "initialUrl": paneBUrl,
        "backgroundColor": canvasArgb,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { invalidProxyView.markReleased() }
    XCTAssertFalse(invalidProxyView.isProxyReady)
    XCTAssertNil(invalidProxyView.fragmentTransitionCoverView)
    XCTAssertFalse(invalidProxyView.hasPendingFragmentTransitionFallback)
  }

  func testPlatformViewFragmentTransitionCoverDismissesOnFallbackTimer() async throws {
    let messenger = FakePoolTestBinaryMessenger()
    let tabId = "t595-reused-fallback-timer"
    let (pooledWebView, store) = makeWebView()
    TunnBrowserViewPool.shared.park(
      tabId: tabId,
      webView: pooledWebView,
      dataStore: store,
      lastURL: "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark"
    )

    let coveredView = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9605,
      arguments: [
        "tabId": tabId,
        "proxyHost": "",
        "proxyPort": 0,
        "initialUrl": "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark",
        "backgroundColor": NSNumber(value: Int64(0xFF11111B)),
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in }
    )
    defer { coveredView.markReleased() }

    XCTAssertNotNil(coveredView.fragmentTransitionCoverView)
    XCTAssertTrue(coveredView.hasPendingFragmentTransitionFallback)
    XCTAssertEqual(coveredView.containerView.subviews.last, coveredView.fragmentTransitionCoverView)

    // Poll until the fallback timer dismisses the cover instead of checking
    // once via a single asyncAfter callback (which races libdispatch timer
    // leeway/coalescing and cold WebKit XPC process launches on loaded CI
    // simulators).
    let clock = ContinuousClock()
    let deadline = clock.now.advanced(by: .seconds(10))
    while coveredView.fragmentTransitionCoverView != nil
      || coveredView.hasPendingFragmentTransitionFallback
    {
      if clock.now >= deadline {
        break
      }
      try await Task.sleep(for: .milliseconds(20))
    }

    XCTAssertNil(
      coveredView.fragmentTransitionCoverView,
      "Fallback timer should dismiss fragment transition cover"
    )
    XCTAssertFalse(
      coveredView.hasPendingFragmentTransitionFallback,
      "Fallback timer work item should be cleared after dismissal"
    )
    XCTAssertEqual(
      coveredView.containerView.subviews,
      [pooledWebView],
      "Cover view should be removed from containerView after dismissal"
    )
  }

  func testReusedFragmentSwitchSuppressesStaleNavUsesJsReplaceAndDeduplicatesSameUrlLoad() async throws {
    let messenger = FakePoolTestBinaryMessenger()
    let tabId = "t602-reused-js-fragment-switch"
    let paneAUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark&tabs=1"
    let paneBUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark&tabs=1"
    let paneBTabs2Url = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark&tabs=2"

    let store = WKWebsiteDataStore.nonPersistent()
    let config = WKWebViewConfiguration()
    config.websiteDataStore = store
    let recordingWebView = RecordingWKWebView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      configuration: config
    )
    recordingWebView.stubbedURL = URL(string: paneAUrl)

    TunnBrowserViewPool.shared.park(
      tabId: tabId,
      webView: recordingWebView,
      dataStore: store,
      lastURL: paneAUrl
    )

    var replacedCalls: [(targetURL: String, hash: String, completion: (Bool) -> Void)] = []
    let viewId: Int64 = 9620
    let view = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: viewId,
      arguments: [
        "tabId": tabId,
        "proxyHost": "",
        "proxyPort": 0,
        "initialUrl": paneBUrl,
        "backgroundColor": NSNumber(value: Int64(0xFF1E1E2E)),
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in },
      fragmentReplacer: { _, targetURL, hash, completion in
        replacedCalls.append((targetURL: targetURL, hash: hash, completion: completion))
      }
    )
    defer { view.markReleased() }

    let navChannel = "dev.flutter.pigeon.tunn_app.TunnBrowserFlutterApi.onNavigationState.\(viewId)"
    let navMessages = {
      messenger.sentMessages.filter { $0.channel == navChannel }
    }

    // 1. Reused same-document fragment switch uses JS hash replacement, zero full load(),
    // installs transition cover, and suppresses stale Pane A navigation emission.
    XCTAssertTrue(view.webView === recordingWebView)
    XCTAssertTrue(recordingWebView.loadedRequests.isEmpty)
    XCTAssertEqual(replacedCalls.count, 1)
    XCTAssertEqual(replacedCalls[0].targetURL, paneBUrl)
    XCTAssertEqual(replacedCalls[0].hash, "#/pane/pane-b?theme=dark&tabs=1")
    XCTAssertNotNil(view.fragmentTransitionCoverView)
    XCTAssertTrue(view.hasPendingFragmentTransitionFallback)
    XCTAssertTrue(view.reusedFragmentSwitch.isPending)

    // Drain main queue ticks and force emitNavigationState() while URL is still Pane A -> 0 emissions!
    view.emitNavigationState()
    await Task.yield()
    try await Task.sleep(for: .milliseconds(20))
    XCTAssertEqual(navMessages().count, 0, "Stale Pane A must not be emitted before Pane B settles")

    // 2. Duplicate loadUrl(paneB) while fragment replacement is in flight is a no-op.
    try view.loadUrl(url: paneBUrl)
    XCTAssertTrue(recordingWebView.loadedRequests.isEmpty)
    XCTAssertEqual(replacedCalls.count, 1)

    // 3. Simulate JS history.replaceState + hashchange settling webView.url to Pane B.
    recordingWebView.stubbedURL = URL(string: paneBUrl)
    replacedCalls[0].completion(true)
    let settleClock = ContinuousClock()
    let settleDeadline = settleClock.now.advanced(by: .seconds(5))
    while navMessages().count < 1 && settleClock.now < settleDeadline {
      try await Task.sleep(for: .milliseconds(10))
    }
    XCTAssertFalse(view.reusedFragmentSwitch.isPending)
    XCTAssertNil(view.pendingFragmentTargetURL)
    XCTAssertEqual(navMessages().count, 1, "Target Pane B should be emitted once settled")

    // 4. Duplicate loadUrl(paneB) AFTER commit is a no-op (zero webView.load).
    try view.loadUrl(url: paneBUrl)
    XCTAssertTrue(recordingWebView.loadedRequests.isEmpty)
    XCTAssertEqual(replacedCalls.count, 1)

    // 5. Same-document `&tabs=2` update uses JS hash replacement (zero webView.load).
    try view.loadUrl(url: paneBTabs2Url)
    XCTAssertTrue(recordingWebView.loadedRequests.isEmpty)
    XCTAssertEqual(replacedCalls.count, 2)
    XCTAssertEqual(replacedCalls[1].hash, "#/pane/pane-b?theme=dark&tabs=2")

    // 6. Explicit reload() still invokes webView.reload().
    view.reload()
    XCTAssertEqual(recordingWebView.reloadCallCount, 1)
    XCTAssertNil(view.pendingFragmentTargetURL)
  }

  func testJsFragmentReplacementFailureFallsBackToLoadRequestAndIgnoresStaleGenerations() throws {
    let messenger = FakePoolTestBinaryMessenger()
    let tabId = "t602-reused-js-fallback"
    let paneAUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark"
    let paneBUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark"
    let paneCUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-c?theme=dark"

    let store = WKWebsiteDataStore.nonPersistent()
    let config = WKWebViewConfiguration()
    config.websiteDataStore = store
    let recordingWebView = RecordingWKWebView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      configuration: config
    )
    recordingWebView.stubbedURL = URL(string: paneAUrl)

    TunnBrowserViewPool.shared.park(
      tabId: tabId,
      webView: recordingWebView,
      dataStore: store,
      lastURL: paneAUrl
    )

    var replacedCalls: [(targetURL: String, hash: String, completion: (Bool) -> Void)] = []
    let view = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9621,
      arguments: [
        "tabId": tabId,
        "proxyHost": "",
        "proxyPort": 0,
        "initialUrl": paneBUrl,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in },
      fragmentReplacer: { _, targetURL, hash, completion in
        replacedCalls.append((targetURL: targetURL, hash: hash, completion: completion))
      }
    )
    defer { view.markReleased() }

    XCTAssertEqual(replacedCalls.count, 1)
    XCTAssertTrue(recordingWebView.loadedRequests.isEmpty)

    // Supersede Pane B with Pane C before Pane B's JS completes.
    try view.loadUrl(url: paneCUrl)
    XCTAssertEqual(replacedCalls.count, 2)
    XCTAssertEqual(replacedCalls[1].targetURL, paneCUrl)

    // Stale failure from superseded Pane B must NOT trigger a fallback load.
    replacedCalls[0].completion(false)
    XCTAssertTrue(recordingWebView.loadedRequests.isEmpty)

    // Failure of the current Pane C JS replacement falls back cleanly to webView.load(URLRequest).
    replacedCalls[1].completion(false)
    XCTAssertEqual(recordingWebView.loadedRequests.map { $0.url?.absoluteString }, [paneCUrl])
  }

  func testReusedFragmentSwitchClearsOnSpaRedirectDidFinishGoBackGoForwardAndFallbackTimeout() async throws {
    let paneAUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark&tabs=1"
    let paneBUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark&tabs=1"
    let paneRedirectedUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/default?theme=dark"

    func pollUntil(_ condition: () -> Bool) async throws {
      let clock = ContinuousClock()
      let deadline = clock.now.advanced(by: .seconds(10))
      while !condition() && clock.now < deadline {
        try await Task.sleep(for: .milliseconds(15))
      }
    }

    func makeReusedView(
      tabId: String,
      viewId: Int64,
      backgroundColor: NSNumber? = nil
    ) -> (
      view: TunnBrowserPlatformView,
      webView: RecordingWKWebView,
      messenger: FakePoolTestBinaryMessenger,
      replacedCalls: () -> [(targetURL: String, hash: String, completion: (Bool) -> Void)]
    ) {
      let messenger = FakePoolTestBinaryMessenger()
      let store = WKWebsiteDataStore.nonPersistent()
      let config = WKWebViewConfiguration()
      config.websiteDataStore = store
      let recordingWebView = RecordingWKWebView(
        frame: CGRect(x: 0, y: 0, width: 320, height: 480),
        configuration: config
      )
      recordingWebView.stubbedURL = URL(string: paneAUrl)
      TunnBrowserViewPool.shared.park(
        tabId: tabId,
        webView: recordingWebView,
        dataStore: store,
        lastURL: paneAUrl
      )
      var calls: [(targetURL: String, hash: String, completion: (Bool) -> Void)] = []
      var args: [String: Any] = [
        "tabId": tabId,
        "proxyHost": "",
        "proxyPort": 0,
        "initialUrl": paneBUrl,
      ]
      if let backgroundColor = backgroundColor {
        args["backgroundColor"] = backgroundColor
      }
      let view = TunnBrowserPlatformView(
        frame: CGRect(x: 0, y: 0, width: 320, height: 480),
        viewId: viewId,
        arguments: args,
        messenger: messenger,
        dataStore: .nonPersistent(),
        externalUrlOpener: { _ in },
        fragmentReplacer: { _, targetURL, hash, completion in
          calls.append((targetURL: targetURL, hash: hash, completion: completion))
        }
      )
      return (view, recordingWebView, messenger, { calls })
    }

    // 1. SPA normalizes/redirects hash from Pane B to #/pane/default -> clears suppression and emits!
    do {
      let (view, wv, messenger, calls) = makeReusedView(tabId: "t602-spa-redirect", viewId: 9630)
      defer { view.markReleased() }
      let navChannel = "dev.flutter.pigeon.tunn_app.TunnBrowserFlutterApi.onNavigationState.9630"
      let navCount = { messenger.sentMessages.filter { $0.channel == navChannel }.count }

      XCTAssertTrue(view.reusedFragmentSwitch.isPending)
      XCTAssertTrue(view.hasPendingReusedFragmentSwitchFallback)
      wv.stubbedURL = URL(string: paneRedirectedUrl)
      calls()[0].completion(true)
      try await pollUntil { navCount() >= 1 }

      XCTAssertFalse(view.reusedFragmentSwitch.isPending)
      XCTAssertFalse(view.hasPendingReusedFragmentSwitchFallback)
      XCTAssertEqual(navCount(), 1)
    }

    // 2. didFinish clears reusedFragmentSwitch even if live URL is still Pane A.
    do {
      let (view, wv, messenger, _) = makeReusedView(tabId: "t602-did-finish", viewId: 9631)
      defer { view.markReleased() }
      let navChannel = "dev.flutter.pigeon.tunn_app.TunnBrowserFlutterApi.onNavigationState.9631"
      let navCount = { messenger.sentMessages.filter { $0.channel == navChannel }.count }

      XCTAssertTrue(view.reusedFragmentSwitch.isPending)
      view.webView(wv, didFinish: nil)
      try await pollUntil { navCount() >= 1 }

      XCTAssertFalse(view.reusedFragmentSwitch.isPending)
      XCTAssertFalse(view.hasPendingReusedFragmentSwitchFallback)
      XCTAssertEqual(navCount(), 1)
    }

    // 3. goBack() and goForward() clear reusedFragmentSwitch, pending target, and fallback timer.
    do {
      let (backView, backWv, _, _) = makeReusedView(tabId: "t602-go-back", viewId: 9632)
      defer { backView.markReleased() }
      XCTAssertTrue(backView.reusedFragmentSwitch.isPending)
      backView.goBack()
      XCTAssertFalse(backView.reusedFragmentSwitch.isPending)
      XCTAssertFalse(backView.hasPendingReusedFragmentSwitchFallback)
      XCTAssertNil(backView.pendingFragmentTargetURL)
      XCTAssertEqual(backWv.goBackCallCount, 1)

      let (fwdView, fwdWv, _, _) = makeReusedView(tabId: "t602-go-forward", viewId: 9633)
      defer { fwdView.markReleased() }
      XCTAssertTrue(fwdView.reusedFragmentSwitch.isPending)
      fwdView.goForward()
      XCTAssertFalse(fwdView.reusedFragmentSwitch.isPending)
      XCTAssertFalse(fwdView.hasPendingReusedFragmentSwitchFallback)
      XCTAssertNil(fwdView.pendingFragmentTargetURL)
      XCTAssertEqual(fwdWv.goForwardCallCount, 1)
    }

    // 4. Bounded fallback timeout (no cover): if SPA reverts hash back to Pane A,
    // suppression clears after the transition window and flushes navigation state.
    do {
      let (view, _, messenger, calls) = makeReusedView(tabId: "t602-no-cover-timeout", viewId: 9634)
      defer { view.markReleased() }
      let navChannel = "dev.flutter.pigeon.tunn_app.TunnBrowserFlutterApi.onNavigationState.9634"
      let navCount = { messenger.sentMessages.filter { $0.channel == navChannel }.count }

      XCTAssertNil(view.fragmentTransitionCoverView)
      XCTAssertTrue(view.reusedFragmentSwitch.isPending)
      XCTAssertTrue(view.hasPendingReusedFragmentSwitchFallback)

      // JS ran but URL remained stale Pane A (e.g. SPA reverted hash).
      calls()[0].completion(true)
      XCTAssertTrue(view.reusedFragmentSwitch.isPending)

      try await pollUntil {
        !view.reusedFragmentSwitch.isPending
          && !view.hasPendingReusedFragmentSwitchFallback
          && navCount() >= 1
      }
      XCTAssertFalse(view.reusedFragmentSwitch.isPending)
      XCTAssertFalse(view.hasPendingReusedFragmentSwitchFallback)
      XCTAssertGreaterThanOrEqual(navCount(), 1)
    }

    // 5. Visible cover settlement flushes pending reusedFragmentSwitch if URL never left Pane A.
    do {
      let (view, _, messenger, _) = makeReusedView(
        tabId: "t602-cover-settle",
        viewId: 9635,
        backgroundColor: NSNumber(value: Int64(0xFF1E1E2E))
      )
      defer { view.markReleased() }
      let navChannel = "dev.flutter.pigeon.tunn_app.TunnBrowserFlutterApi.onNavigationState.9635"
      let navCount = { messenger.sentMessages.filter { $0.channel == navChannel }.count }

      XCTAssertNotNil(view.fragmentTransitionCoverView)
      XCTAssertTrue(view.reusedFragmentSwitch.isPending)

      try await pollUntil {
        view.fragmentTransitionCoverView == nil
          && !view.reusedFragmentSwitch.isPending
          && navCount() >= 1
      }
      XCTAssertNil(view.fragmentTransitionCoverView)
      XCTAssertFalse(view.reusedFragmentSwitch.isPending)
      XCTAssertGreaterThanOrEqual(navCount(), 1)
    }
  }

  func testStaleJsFragmentFailureAfterProvisionalNavFailureOrHistoryNavDoesNotFallbackLoad() throws {
    let messenger = FakePoolTestBinaryMessenger()
    let tabId = "t602-stale-js-generation-guards"
    let paneAUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark"
    let paneBUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark"
    let paneCUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-c?theme=dark"
    let paneDUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-d?theme=dark"
    let paneEUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-e?theme=dark"

    let store = WKWebsiteDataStore.nonPersistent()
    let config = WKWebViewConfiguration()
    config.websiteDataStore = store
    let recordingWebView = RecordingWKWebView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      configuration: config
    )
    recordingWebView.stubbedURL = URL(string: paneAUrl)
    TunnBrowserViewPool.shared.park(
      tabId: tabId,
      webView: recordingWebView,
      dataStore: store,
      lastURL: paneAUrl
    )

    var replacedCalls: [(targetURL: String, hash: String, completion: (Bool) -> Void)] = []
    let view = TunnBrowserPlatformView(
      frame: CGRect(x: 0, y: 0, width: 320, height: 480),
      viewId: 9636,
      arguments: [
        "tabId": tabId,
        "proxyHost": "",
        "proxyPort": 0,
        "initialUrl": paneBUrl,
      ],
      messenger: messenger,
      dataStore: .nonPersistent(),
      externalUrlOpener: { _ in },
      fragmentReplacer: { _, targetURL, hash, completion in
        replacedCalls.append((targetURL: targetURL, hash: hash, completion: completion))
      }
    )
    defer { view.markReleased() }

    XCTAssertEqual(replacedCalls.count, 1)

    // 1. didStartProvisionalNavigation invalidates in-flight JS fragment replacement.
    view.webView(recordingWebView, didStartProvisionalNavigation: nil)
    replacedCalls[0].completion(false)
    XCTAssertTrue(
      recordingWebView.loadedRequests.isEmpty,
      "Stale JS failure after didStartProvisionalNavigation must not clobber active navigation"
    )

    // Finish provisional navigation so subsequent loadUrl classifies as .replaceFragment.
    view.webView(recordingWebView, didFinish: nil)

    // 2. Non-cancelled navigation failure invalidates in-flight JS fragment replacement.
    try view.loadUrl(url: paneCUrl)
    XCTAssertEqual(replacedCalls.count, 2)
    view.webView(
      recordingWebView,
      didFailProvisionalNavigation: nil,
      withError: NSError(domain: NSURLErrorDomain, code: NSURLErrorTimedOut)
    )
    replacedCalls[1].completion(false)
    XCTAssertTrue(
      recordingWebView.loadedRequests.isEmpty,
      "Stale JS failure after non-cancelled navigation failure must not fire fallback load"
    )

    // Recover error state via didFinish.
    view.webView(recordingWebView, didFinish: nil)

    // 3. goBack() invalidates in-flight JS fragment replacement.
    try view.loadUrl(url: paneDUrl)
    XCTAssertEqual(replacedCalls.count, 3)
    view.goBack()
    replacedCalls[2].completion(false)
    XCTAssertTrue(
      recordingWebView.loadedRequests.isEmpty,
      "Stale JS failure after goBack() must not fire fallback load"
    )

    // 4. goForward() invalidates in-flight JS fragment replacement.
    try view.loadUrl(url: paneEUrl)
    XCTAssertEqual(replacedCalls.count, 4)
    view.goForward()
    replacedCalls[3].completion(false)
    XCTAssertTrue(
      recordingWebView.loadedRequests.isEmpty,
      "Stale JS failure after goForward() must not fire fallback load"
    )
  }

  func testDefaultFragmentReplacerSwitchesFragmentInPlaceWithoutReload() async throws {
    let paneAUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark"
    let paneBUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark"
    let paneBHash = "#/pane/pane-b?theme=dark"
    let paneAHash = "#/pane/pane-a?theme=dark"

    let (webView, _) = makeWebView()
    let navDelegate = RecordingNavigationDelegate()
    webView.navigationDelegate = navDelegate
    defer { webView.navigationDelegate = nil }

    let initialLoadDone = expectation(description: "initial loadHTMLString didFinish")
    navDelegate.onDidFinish = {
      navDelegate.onDidFinish = nil
      initialLoadDone.fulfill()
    }

    let html = """
      <!doctype html>
      <html>
      <body>
      <script>
        window.__alive = "sentinel-chat-cache";
        window.__hashEvents = [];
        window.__initialHistoryLength = window.history.length;
        window.addEventListener("hashchange", (e) => {
          window.__hashEvents.push({
            oldURL: e.oldURL,
            newURL: e.newURL,
            isHashChangeEvent: e instanceof HashChangeEvent,
          });
        });
      </script>
      </body>
      </html>
      """
    webView.loadHTMLString(html, baseURL: try XCTUnwrap(URL(string: paneAUrl)))
    await fulfillment(of: [initialLoadDone], timeout: 10.0)

    XCTAssertEqual(webView.url?.absoluteString, paneAUrl)
    XCTAssertEqual(navDelegate.didStartProvisionalCount, 1)
    XCTAssertEqual(navDelegate.didCommitCount, 1)
    XCTAssertEqual(navDelegate.didFinishCount, 1)

    func invokeReplacer(targetURL: String, hash: String) async -> Bool {
      await withCheckedContinuation { continuation in
        TunnBrowserPlatformView.defaultFragmentReplacer(
          webView: webView,
          targetURL: targetURL,
          hash: hash
        ) { replaced in
          continuation.resume(returning: replaced)
        }
      }
    }

    // 1. Switch Pane A -> Pane B in place.
    let switchedToB = await invokeReplacer(targetURL: paneBUrl, hash: paneBHash)
    XCTAssertTrue(switchedToB)
    XCTAssertEqual(webView.url?.absoluteString, paneBUrl)

    let stateAfterB = try await webView.evaluateJavaScript(
      """
      JSON.stringify({
        href: window.location.href,
        alive: window.__alive,
        historyDelta: window.history.length - window.__initialHistoryLength,
        events: window.__hashEvents,
      })
      """
    ) as? String
    let parsedAfterB = try XCTUnwrap(
      JSONSerialization.jsonObject(with: Data(try XCTUnwrap(stateAfterB).utf8)) as? [String: Any]
    )
    XCTAssertEqual(parsedAfterB["href"] as? String, paneBUrl)
    XCTAssertEqual(parsedAfterB["alive"] as? String, "sentinel-chat-cache")
    XCTAssertEqual(parsedAfterB["historyDelta"] as? Int, 0)
    let eventsAfterB = try XCTUnwrap(parsedAfterB["events"] as? [[String: Any]])
    XCTAssertEqual(eventsAfterB.count, 1)
    XCTAssertEqual(eventsAfterB[0]["oldURL"] as? String, paneAUrl)
    XCTAssertEqual(eventsAfterB[0]["newURL"] as? String, paneBUrl)
    XCTAssertEqual(eventsAfterB[0]["isHashChangeEvent"] as? Bool, true)
    XCTAssertEqual(navDelegate.didStartProvisionalCount, 1)
    XCTAssertEqual(navDelegate.didCommitCount, 1)
    XCTAssertEqual(navDelegate.didFinishCount, 1)

    // 2. Round-trip Pane B -> Pane A in place without reload.
    let switchedBackToA = await invokeReplacer(targetURL: paneAUrl, hash: paneAHash)
    XCTAssertTrue(switchedBackToA)
    XCTAssertEqual(webView.url?.absoluteString, paneAUrl)

    // 3. Mismatched origin, pathname, or query (and empty/bare `#` hash) returns false
    // without mutating URL or dispatching hashchange.
    let mismatchedCases: [(targetURL: String, hash: String)] = [
      ("http://workstation-b.tunn:7318/?embed=1#/pane/pane-c", "#/pane/pane-c"),
      ("http://workstation-a.tunn:7318/other?embed=1#/pane/pane-c", "#/pane/pane-c"),
      ("http://workstation-a.tunn:7318/?embed=2#/pane/pane-c", "#/pane/pane-c"),
      (paneBUrl, ""),
      (paneBUrl, "#"),
    ]
    for candidate in mismatchedCases {
      let result = await invokeReplacer(targetURL: candidate.targetURL, hash: candidate.hash)
      XCTAssertFalse(
        result,
        "Expected false for target=\(candidate.targetURL) hash=\(candidate.hash)"
      )
      XCTAssertEqual(webView.url?.absoluteString, paneAUrl)
    }

    let finalStateRaw = try await webView.evaluateJavaScript(
      """
      JSON.stringify({
        href: window.location.href,
        alive: window.__alive,
        historyDelta: window.history.length - window.__initialHistoryLength,
        events: window.__hashEvents,
      })
      """
    ) as? String
    let finalState = try XCTUnwrap(
      JSONSerialization.jsonObject(with: Data(try XCTUnwrap(finalStateRaw).utf8)) as? [String: Any]
    )
    XCTAssertEqual(finalState["href"] as? String, paneAUrl)
    XCTAssertEqual(finalState["alive"] as? String, "sentinel-chat-cache")
    XCTAssertEqual(finalState["historyDelta"] as? Int, 0)
    let finalEvents = try XCTUnwrap(finalState["events"] as? [[String: Any]])
    XCTAssertEqual(finalEvents.count, 2)
    XCTAssertEqual(finalEvents[1]["oldURL"] as? String, paneBUrl)
    XCTAssertEqual(finalEvents[1]["newURL"] as? String, paneAUrl)
    XCTAssertEqual(navDelegate.didStartProvisionalCount, 1)
    XCTAssertEqual(navDelegate.didCommitCount, 1)
    XCTAssertEqual(navDelegate.didFinishCount, 1)
  }
}
