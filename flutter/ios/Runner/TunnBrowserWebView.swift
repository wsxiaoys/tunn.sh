import Flutter
import Network
import UIKit
import WebKit

/// A thin `WKWebView` exposed to Flutter as a platform view, configured to dial
/// through the room's in-process SOCKS5 proxy.
///
/// The stock `webview_flutter` plugin does not surface
/// `WKWebsiteDataStore.proxyConfigurations`, so the browser view is built here
/// directly: one `WKWebView` per Flutter view id, a `ProxyConfiguration`
/// carrying the loopback SOCKS5 endpoint and its per-run credentials, and
/// per-view Pigeon channels (`TunnBrowserHostApi` / `TunnBrowserFlutterApi`
/// suffixed by `viewId`) for navigation commands and events.
enum TunnBrowserWebView {
  /// The factory id the Dart side asks for.
  static let viewType = "sh.tunn/browser_webview"

  /// Registers the factory and the Dev Preview view-pool host channel on the
  /// engine behind [registry].
  static func register(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnBrowserWebView") else {
      return
    }
    let messenger = registrar.messenger()
    TunnBrowserViewPool.shared.attach(messenger: messenger)
    TunnBrowserViewPoolHostApiSetup.setUp(
      binaryMessenger: messenger,
      api: TunnBrowserViewPool.shared
    )
    registrar.register(
      TunnBrowserViewFactory(messenger: messenger),
      withId: viewType
    )
  }
}

/// Minimal `WKNavigationDelegate` installed on a parked `WKWebView` solely so
/// iOS WebContent process termination is still observed while no
/// `TunnBrowserPlatformView` is attached.
///
/// A parked view must NEVER auto-reload on termination (the
/// `maxConsecutiveTerminationReloads` recovery belongs to the visible path
/// only); instead it marks the pool entry dead and signals Dart via
/// `TunnBrowserViewPoolFlutterApi.onViewDead(tabId:)`.
private final class ParkedWebViewLivenessDelegate: NSObject, WKNavigationDelegate {
  let tabId: String
  weak var pool: TunnBrowserViewPool?

  init(tabId: String, pool: TunnBrowserViewPool) {
    self.tabId = tabId
    self.pool = pool
    super.init()
  }

  func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
    pool?.handleParkedWebViewTerminated(tabId: tabId, webView: webView)
  }
}

/// Process-wide keep-alive pool of parked `WKWebView` instances for Dev Preview
/// tabs, keyed by the stable `tabId` forwarded in `creationParams["tabId"]`.
///
/// The pool enforces no cap and keeps no LRU order of its own: Dart owns the
/// 15-view cap and eviction policy and calls `releaseView(tabId:)` /
/// `releaseAllViews()` over the default (unsuffixed)
/// `TunnBrowserViewPoolHostApi` channel to execute destroys.
final class TunnBrowserViewPool: TunnBrowserViewPoolHostApi {
  static let shared = TunnBrowserViewPool()

  enum AcquisitionResult {
    /// A live `WKWebView` was parked (or handed off) for this `tabId` and can
    /// be re-parented with zero reload.
    case reused(webView: WKWebView, dataStore: WKWebsiteDataStore, lastURL: String)
    /// The parked `WKWebView`'s WebContent process died while parked; the dead
    /// view has been torn down and the caller should create a fresh `WKWebView`
    /// and restore `interactionState` (or reload `lastURL`).
    case recreateFromDead(interactionState: Any?, lastURL: String)
    /// No entry exists for this `tabId`; create and load a fresh `WKWebView`.
    case miss
  }

  private final class ParkedEntry {
    let tabId: String
    let webView: WKWebView
    let dataStore: WKWebsiteDataStore
    let interactionState: Any?
    let lastURL: String
    let livenessDelegate: ParkedWebViewLivenessDelegate
    var isDead = false

    init(
      tabId: String,
      webView: WKWebView,
      dataStore: WKWebsiteDataStore,
      interactionState: Any?,
      lastURL: String,
      livenessDelegate: ParkedWebViewLivenessDelegate
    ) {
      self.tabId = tabId
      self.webView = webView
      self.dataStore = dataStore
      self.interactionState = interactionState
      self.lastURL = lastURL
      self.livenessDelegate = livenessDelegate
    }
  }

  private struct WeakPlatformView {
    weak var view: TunnBrowserPlatformView?
  }

  private var parked: [String: ParkedEntry] = [:]
  private var activeViews: [String: WeakPlatformView] = [:]
  private var flutterApi: TunnBrowserViewPoolFlutterApi?

  private init() {}

  /// Binds the default (unsuffixed) `TunnBrowserViewPoolFlutterApi` channel
  /// used to report parked WebContent process terminations to Dart.
  func attach(messenger: FlutterBinaryMessenger) {
    flutterApi = TunnBrowserViewPoolFlutterApi(binaryMessenger: messenger)
  }

  /// Takes a parked (or currently active) `WKWebView` for `tabId` so a newly
  /// created `TunnBrowserPlatformView` can re-attach it without reloading.
  func acquire(tabId: String) -> AcquisitionResult {
    if let entry = parked.removeValue(forKey: tabId) {
      if entry.isDead {
        let savedState = entry.interactionState
        let savedURL = entry.lastURL
        Self.teardown(webView: entry.webView)
        return .recreateFromDead(interactionState: savedState, lastURL: savedURL)
      }
      entry.webView.navigationDelegate = nil
      entry.webView.removeFromSuperview()
      return .reused(
        webView: entry.webView,
        dataStore: entry.dataStore,
        lastURL: entry.lastURL
      )
    }

    // Flutter can mount a replacement `UiKitView` for the same `tabId` before
    // the outgoing `TunnBrowserPlatformView` finishes `deinit`; hand off the
    // live `WKWebView` directly so neither view reloads or tears it down.
    if let existing = activeViews.removeValue(forKey: tabId)?.view,
      let handoff = existing.detachForHandoff()
    {
      return .reused(
        webView: handoff.webView,
        dataStore: handoff.dataStore,
        lastURL: handoff.lastURL
      )
    }

    return .miss
  }

  /// Tracks the currently visible `TunnBrowserPlatformView` for `tabId` so an
  /// explicit `releaseView` / `releaseAllViews` that arrives before `deinit`
  /// prevents the closing view from re-parking itself.
  func registerActive(_ view: TunnBrowserPlatformView, for tabId: String) {
    activeViews[tabId] = WeakPlatformView(view: view)
  }

  /// Detaches `webView` from its superview, saves its `interactionState`,
  /// installs the minimal parked liveness delegate, and keeps it alive in the
  /// pool under `tabId`.
  func park(
    tabId: String,
    webView: WKWebView,
    dataStore: WKWebsiteDataStore,
    lastURL: String
  ) {
    if activeViews[tabId]?.view != nil {
      Self.teardown(webView: webView)
      return
    }
    activeViews.removeValue(forKey: tabId)
    if let previous = parked.removeValue(forKey: tabId), previous.webView !== webView {
      Self.teardown(webView: previous.webView)
    }

    webView.removeFromSuperview()
    webView.scrollView.refreshControl = nil
    webView.uiDelegate = nil
    // Capture `interactionState` while the WebContent process is still alive:
    // if iOS later reclaims the parked process, the next open restores back/
    // forward history and scroll from this snapshot instead of starting blank.
    // Only capture when a navigation has actually committed (`webView.url != nil`):
    // WebKit otherwise returns a non-nil empty session blob that restores blank,
    // so an uncommitted entry must end up with no saved state rather than an
    // empty one.
    let savedInteractionState = webView.url != nil ? webView.interactionState : nil
    let livenessDelegate = ParkedWebViewLivenessDelegate(tabId: tabId, pool: self)
    webView.navigationDelegate = livenessDelegate

    parked[tabId] = ParkedEntry(
      tabId: tabId,
      webView: webView,
      dataStore: dataStore,
      interactionState: savedInteractionState,
      lastURL: lastURL,
      livenessDelegate: livenessDelegate
    )
  }

  fileprivate func handleParkedWebViewTerminated(tabId: String, webView: WKWebView) {
    guard let entry = parked[tabId], entry.webView === webView else {
      return
    }
    guard !entry.isDead else {
      return
    }
    entry.isDead = true
    guard let api = flutterApi else {
      return
    }
    Task { @MainActor in
      try? await api.onViewDead(tabId: tabId)
    }
  }

  /// Full teardown of a `WKWebView` on explicit release or non-pooled `deinit`.
  static func teardown(webView: WKWebView) {
    webView.navigationDelegate = nil
    webView.uiDelegate = nil
    webView.scrollView.refreshControl = nil
    webView.stopLoading()
    webView.removeFromSuperview()
  }

  // MARK: - TunnBrowserViewPoolHostApi

  @MainActor
  func releaseView(tabId: String) async throws {
    if let entry = parked.removeValue(forKey: tabId) {
      Self.teardown(webView: entry.webView)
    }
    if let active = activeViews.removeValue(forKey: tabId)?.view {
      active.markReleased()
    }
  }

  @MainActor
  func releaseAllViews() async throws {
    let entries = Array(parked.values)
    parked.removeAll()
    for entry in entries {
      Self.teardown(webView: entry.webView)
    }
    let actives = activeViews.values.compactMap { $0.view }
    activeViews.removeAll()
    for active in actives {
      active.markReleased()
    }
  }
}

/// Creates one `TunnBrowserPlatformView` per requested view id.
final class TunnBrowserViewFactory: NSObject, FlutterPlatformViewFactory {
  init(messenger: FlutterBinaryMessenger) {
    self.messenger = messenger
    super.init()
  }

  private let messenger: FlutterBinaryMessenger

  func create(
    withFrame frame: CGRect,
    viewIdentifier viewId: Int64,
    arguments args: Any?
  ) -> FlutterPlatformView {
    TunnBrowserPlatformView(
      frame: frame,
      viewId: viewId,
      arguments: args,
      messenger: messenger
    )
  }

  func createArgsCodec() -> FlutterMessageCodec & NSObjectProtocol {
    FlutterStandardMessageCodec.sharedInstance()
  }
}

/// Weak forwarding adapter so `TunnBrowserHostApiSetup.setUp`'s strong capture
/// of `api` does not retain `TunnBrowserPlatformView` and prevent `deinit`.
private final class WeakBrowserHostApiAdapter: TunnBrowserHostApi {
  weak var target: TunnBrowserPlatformView?

  init(target: TunnBrowserPlatformView) {
    self.target = target
  }

  func loadUrl(url: String) throws {
    try target?.loadUrl(url: url)
  }

  func goBack() throws {
    target?.goBack()
  }

  func goForward() throws {
    target?.goForward()
  }

  func reload() throws {
    target?.reload()
  }

  func stopLoading() throws {
    target?.stopLoading()
  }

  func findInPage(query: String, forward: Bool) async throws -> BridgeBrowserFindResult {
    guard let target = target else {
      return BridgeBrowserFindResult(activeMatch: 0, totalMatches: 0)
    }
    return try await target.findInPage(query: query, forward: forward)
  }

  func clearFindInPage() async throws {
    await target?.clearFindInPage()
  }

  func setPageZoom(zoom: Double) throws {
    target?.setPageZoom(zoom: zoom)
  }

  func clearSiteData() async throws {
    await target?.clearSiteData()
  }

  func updateProxy(proxy: BridgeBrowserProxyConfig) async throws {
    try await target?.updateProxy(proxy: proxy)
  }

  func evaluateJavaScript(script: String) async throws -> String? {
    await target?.evaluateJavaScript(script: script)
  }

  func takeSnapshot() async throws -> FlutterStandardTypedData? {
    await target?.takeSnapshot()
  }
}

/// Owns one `WKWebView` and the Pigeon channels that drive it.
final class TunnBrowserPlatformView: NSObject, FlutterPlatformView {
  init(
    frame: CGRect,
    viewId: Int64,
    arguments: Any?,
    messenger: FlutterBinaryMessenger
  ) {
    let params = arguments as? [String: Any] ?? [:]
    let rawTabId = params["tabId"] as? String
    let stableTabId = (rawTabId?.isEmpty == false) ? rawTabId : nil

    let acquisition: TunnBrowserViewPool.AcquisitionResult =
      stableTabId.map { TunnBrowserViewPool.shared.acquire(tabId: $0) } ?? .miss

    let resolvedWebView: WKWebView
    let resolvedStore: WKWebsiteDataStore
    switch acquisition {
    case .reused(let pooledWebView, let pooledStore, _):
      if let proxy = Self.socksProxy(from: params) {
        pooledStore.proxyConfigurations = [proxy]
      }
      pooledWebView.removeFromSuperview()
      pooledWebView.frame = frame
      resolvedWebView = pooledWebView
      resolvedStore = pooledStore
    case .recreateFromDead, .miss:
      let created = Self.makeWebView(frame: frame, params: params)
      resolvedWebView = created.webView
      resolvedStore = created.dataStore
    }

    webView = resolvedWebView
    dataStore = resolvedStore
    tabId = stableTabId
    self.messenger = messenger
    self.viewId = viewId
    flutterApi = TunnBrowserFlutterApi(
      binaryMessenger: messenger,
      messageChannelSuffix: "\(viewId)"
    )

    super.init()

    webView.autoresizingMask = [.flexibleWidth, .flexibleHeight]
    // Edge-swipe back/forward, as in every other iOS browser.
    webView.allowsBackForwardNavigationGestures = true
    // Pull-to-refresh: dragging the page down reloads it, the standard iOS
    // gesture for reloading a dev server.
    let refreshControl = UIRefreshControl()
    refreshControl.addTarget(
      self,
      action: #selector(handleRefresh(_:)),
      for: .valueChanged
    )
    webView.scrollView.refreshControl = refreshControl
    // A single-screen page (a login form on a `100vh` layout) has nothing to
    // scroll, so without an always-bounceable scroll view the pull-to-refresh
    // gesture never fires there.
    webView.scrollView.bounces = true
    webView.scrollView.alwaysBounceVertical = true
    // Let Flutter's dark canvas show through instead of the web view's opaque
    // white: before the first paint, and behind a page that has no background
    // of its own, the default `#FFFFFF` flashes against the dark theme.
    webView.isOpaque = false
    webView.backgroundColor = .clear
    webView.scrollView.backgroundColor = .clear
    webView.navigationDelegate = self
    webView.uiDelegate = self
    observeNavigation()
    observeScroll()

    TunnBrowserHostApiSetup.setUp(
      binaryMessenger: messenger,
      api: WeakBrowserHostApiAdapter(target: self),
      messageChannelSuffix: "\(viewId)"
    )

    if let stableTabId = stableTabId {
      TunnBrowserViewPool.shared.registerActive(self, for: stableTabId)
    }

    let initialUrl = params["initialUrl"] as? String
    switch acquisition {
    case .reused(_, _, let reusedLastURL):
      // Zero-reload re-attach: the live `WKWebView` already holds its DOM,
      // back/forward history, and scroll position in memory. Do NOT issue a
      // `load(URLRequest)` and do NOT assign `interactionState` here (WebKit's
      // `setInteractionState` invokes `restoreFromSessionState` with a
      // navigation/reload). Defer the initial navigation push to the next main-
      // runloop turn: Flutter posts the platform-view `create` reply to Dart
      // before this call stack unwinds, so `DispatchQueue.main.async` delivers
      // the event after `onPlatformViewCreated` binds the suffixed
      // `TunnBrowserFlutterApi` channel.
      lastRequestedURL = webView.url?.absoluteString ?? reusedLastURL
      DispatchQueue.main.async { [weak self] in
        self?.emitNavigationState()
      }
    case .recreateFromDead(let savedInteractionState, let savedLastURL):
      // The parked WebContent process died, so a reload is required. A snapshot
      // is only usable when the parked view had committed a URL, we know which
      // one, and it is the one being opened now; otherwise load.
      if let savedState = savedInteractionState,
        !savedLastURL.isEmpty,
        initialUrl == nil || initialUrl?.isEmpty == true || initialUrl == savedLastURL
      {
        lastRequestedURL = (initialUrl?.isEmpty == false ? initialUrl! : savedLastURL)
        webView.interactionState = savedState
      } else if let urlString = (initialUrl?.isEmpty == false ? initialUrl : nil)
        ?? (savedLastURL.isEmpty ? nil : savedLastURL),
        let url = URL(string: urlString)
      {
        lastRequestedURL = urlString
        webView.load(URLRequest(url: url))
      }
    case .miss:
      if let initialUrl = initialUrl,
        let url = URL(string: initialUrl)
      {
        lastRequestedURL = initialUrl
        webView.load(URLRequest(url: url))
      }
    }
  }

  deinit {
    TunnBrowserHostApiSetup.setUp(
      binaryMessenger: messenger,
      api: nil,
      messageChannelSuffix: "\(viewId)"
    )
    observations.forEach { $0.invalidate() }
    observations.removeAll()
    scrollObservation?.invalidate()
    scrollObservation = nil

    let lifetime = self.lifetime
    let pooledTabId = tabId
    let viewToRelease = webView
    let storeToPark = dataStore
    let fallbackURL = lastRequestedURL

    let finishCleanup = {
      // If a replacement platform view already took ownership of `webView` via
      // `detachForHandoff()`, leave it completely untouched.
      if lifetime.handedOff {
        return
      }
      if !lifetime.isReleased, let tabId = pooledTabId {
        let currentURL = viewToRelease.url?.absoluteString ?? fallbackURL
        TunnBrowserViewPool.shared.park(
          tabId: tabId,
          webView: viewToRelease,
          dataStore: storeToPark,
          lastURL: currentURL
        )
      } else {
        TunnBrowserViewPool.teardown(webView: viewToRelease)
      }
    }

    if Thread.isMainThread {
      finishCleanup()
    } else {
      DispatchQueue.main.async(execute: finishCleanup)
    }
  }

  private let webView: WKWebView
  private let messenger: FlutterBinaryMessenger
  private let viewId: Int64
  private let flutterApi: TunnBrowserFlutterApi

  /// Stable tab id for a pooled Dev Preview view (`creationParams["tabId"]`),
  /// or `nil` for plain browser tabs that are torn down on `deinit`.
  private let tabId: String?

  /// Main-thread-only lifecycle flags boxed into a reference type so `deinit`
  /// (which may run off the main thread) can hand the box to its main-queue
  /// cleanup block without racing `markReleased()` or `detachForHandoff()`.
  private final class ViewLifetime {
    /// Set by `TunnBrowserViewPool.releaseView` / `releaseAllViews` if an
    /// explicit destroy arrives before `deinit`, so `deinit` tears down instead
    /// of parking.
    var isReleased = false

    /// Set when a replacement `TunnBrowserPlatformView` for the same `tabId`
    /// adopts `webView` directly before this view's `deinit` runs.
    var handedOff = false
  }

  private let lifetime = ViewLifetime()

  /// Marks this platform view as explicitly released so `deinit` performs full
  /// teardown instead of re-parking `webView`.
  fileprivate func markReleased() {
    lifetime.isReleased = true
  }

  /// Detaches this platform view from its `WKWebView` so a replacement
  /// `TunnBrowserPlatformView` for the same `tabId` can adopt it without
  /// waiting for this view's `deinit`. Returns `nil` if already released or
  /// handed off.
  fileprivate func detachForHandoff() -> (
    webView: WKWebView,
    dataStore: WKWebsiteDataStore,
    lastURL: String
  )? {
    guard !lifetime.isReleased, !lifetime.handedOff else {
      return nil
    }
    lifetime.handedOff = true
    TunnBrowserHostApiSetup.setUp(
      binaryMessenger: messenger,
      api: nil,
      messageChannelSuffix: "\(viewId)"
    )
    observations.forEach { $0.invalidate() }
    observations.removeAll()
    scrollObservation?.invalidate()
    scrollObservation = nil
    webView.navigationDelegate = nil
    webView.uiDelegate = nil
    webView.scrollView.refreshControl = nil
    webView.removeFromSuperview()
    return (webView, dataStore, webView.url?.absoluteString ?? lastRequestedURL)
  }

  /// Creates a fresh `WKWebView` bound to the default `WKWebsiteDataStore` and
  /// configured with the SOCKS5 proxy from [params] when supplied.
  private static func makeWebView(
    frame: CGRect,
    params: [String: Any]
  ) -> (webView: WKWebView, dataStore: WKWebsiteDataStore) {
    let configuration = WKWebViewConfiguration()
    // The default data store keeps cookies and logins on internal dev apps
    // across visits; route its requests through the room's SOCKS5 proxy. The
    // proxy is only configurable from iOS 17 (the deployment target).
    let store = WKWebsiteDataStore.default()
    if let proxy = socksProxy(from: params) {
      store.proxyConfigurations = [proxy]
    }
    configuration.websiteDataStore = store
    // Play embedded HTML5 media in place instead of jumping to the system
    // fullscreen player, the way iOS Safari does for a non-fullscreen video.
    configuration.allowsInlineMediaPlayback = true
    return (WKWebView(frame: frame, configuration: configuration), store)
  }

  /// The data store the web view was built with. WebKit reads
  /// `proxyConfigurations` from it when a load starts, so re-pointing it here
  /// (rather than on `webView.configuration`, which is a copy) is what makes a
  /// changed loopback port take effect on the next navigation.
  private let dataStore: WKWebsiteDataStore
  private var observations: [NSKeyValueObservation] = []

  /// The last URL this view was asked to load. A provisional failure frequently
  /// arrives with `webView.url == nil`, and WebKit does not always populate
  /// `NSURLErrorFailingURLStringErrorKey`, so this is the last resort for naming
  /// the URL that failed.
  private var lastRequestedURL = ""

  /// Bumped on every new navigation, so a favicon probe that resolves against a
  /// page the view has since navigated away from is dropped instead of
  /// reporting a stale icon.
  private var navigationGeneration = 0

  /// Emits `onChromeCollapsed` when the page's scroll direction commits. Watches
  /// the web view's own scroll view by KVO — WebKit owns
  /// `webView.scrollView.delegate`, so taking it over would break scrolling.
  private var scrollObservation: NSKeyValueObservation?

  /// Whether the browser chrome is currently collapsed, so only state
  /// transitions are pushed to Dart.
  private var chromeCollapsed = false

  /// The content offset at the previous KVO callback, and the distance scrolled
  /// in the current direction since the last transition.
  private var lastScrollOffset: CGFloat = 0
  private var scrollAccumulator: CGFloat = 0

  /// Crash-loop guard for the WebContent process-termination recovery below. A
  /// backgrounded app gets its WebContent process reclaimed by iOS, and the
  /// view keeps the dead process's blank snapshot; reloading restores the page.
  /// [lastProcessTerminationReload] is the timestamp of the last automatic
  /// reload, and [consecutiveTerminationReloads] counts how many have fired
  /// without an intervening successful load (reset in `didFinish` or after
  /// `processTerminationReloadWindow`), so a page that crash-loops is left for
  /// a manual reload instead of being retried forever.
  private var lastProcessTerminationReload: Date?
  private var consecutiveTerminationReloads = 0

  /// Consecutive terminations closer together than this are treated as a
  /// crash-loop; keep at most this many automatic reloads in that window.
  private static let processTerminationReloadWindow: TimeInterval = 10
  private static let maxConsecutiveTerminationReloads = 2

  /// How far the page must scroll down before the chrome collapses, and up
  /// before it expands again. Asymmetric, so a small upward nudge restores the
  /// bars (as Safari does).
  private static let collapseThreshold: CGFloat = 28
  private static let expandThreshold: CGFloat = 16

  func view() -> UIView { webView }

  /// Builds the SOCKS5 `ProxyConfiguration` from the creation params, or nil
  /// when no proxy was supplied (the view then dials directly).
  private static func socksProxy(from params: [String: Any]) -> ProxyConfiguration? {
    guard let host = params["proxyHost"] as? String,
      let portNumber = params["proxyPort"] as? Int
    else {
      return nil
    }
    return socksProxy(
      host: host,
      portNumber: portNumber,
      user: params["proxyUser"] as? String,
      password: params["proxyPass"] as? String
    )
  }

  private static func socksProxy(
    host: String,
    portNumber: Int,
    user: String?,
    password: String?
  ) -> ProxyConfiguration? {
    guard !host.isEmpty,
      let rawPort = UInt16(exactly: portNumber),
      let port = NWEndpoint.Port(rawValue: rawPort)
    else {
      return nil
    }
    let configuration = ProxyConfiguration(
      socksv5Proxy: NWEndpoint.hostPort(host: NWEndpoint.Host(host), port: port)
    )
    if let user = user, let password = password {
      configuration.applyCredential(username: user, password: password)
    }
    return configuration
  }

  /// Coalesces every navigation-relevant `WKWebView` property into one
  /// `onNavigationState` event; the Dart controller keeps only the latest.
  private func observeNavigation() {
    observe(\.url)
    observe(\.title)
    observe(\.estimatedProgress)
    observe(\.canGoBack)
    observe(\.canGoForward)
    observe(\.isLoading)
  }

  private func observe<Value>(_ keyPath: KeyPath<WKWebView, Value>) {
    observations.append(
      webView.observe(keyPath, options: [.new]) { [weak self] _, _ in
        self?.emitNavigationState()
      }
    )
  }

  private func emitNavigationState() {
    let api = flutterApi
    let state = BridgeBrowserNavigationState(
      url: webView.url?.absoluteString ?? "",
      title: webView.title ?? "",
      canGoBack: webView.canGoBack,
      canGoForward: webView.canGoForward,
      isLoading: webView.isLoading,
      progress: webView.estimatedProgress
    )
    Task { @MainActor in
      try? await api.onNavigationState(state: state)
    }
  }

  /// Watches the web view's scroll offset so a downward scroll collapses the
  /// browser chrome and an upward scroll (or reaching the top) restores it.
  /// KVO is used because `webView.scrollView.delegate` belongs to WebKit.
  private func observeScroll() {
    lastScrollOffset = webView.scrollView.contentOffset.y
    scrollObservation = webView.scrollView.observe(
      \.contentOffset,
      options: [.new]
    ) { [weak self] scrollView, _ in
      self?.handleScroll(scrollView)
    }
  }

  /// Tracks the scroll direction and pushes `onChromeCollapsed` on transitions:
  /// collapsed once the page has scrolled down past [collapseThreshold],
  /// expanded once it has scrolled up past [expandThreshold] (or bounced at the
  /// top). Programmatic scrolls (a load, find-in-page) are ignored because no
  /// drag or deceleration is in flight.
  private func handleScroll(_ scrollView: UIScrollView) {
    guard scrollView.isDragging || scrollView.isDecelerating else {
      lastScrollOffset = scrollView.contentOffset.y
      return
    }
    let y = scrollView.contentOffset.y
    let delta = y - lastScrollOffset
    lastScrollOffset = y

    // At the top (including a pull-to-refresh rubber-band, where y < 0) the
    // chrome is always expanded.
    if y <= 0 {
      scrollAccumulator = 0
      setChromeCollapsed(false)
      return
    }

    // A change of direction restarts the distance tally.
    if (delta > 0 && scrollAccumulator < 0)
      || (delta < 0 && scrollAccumulator > 0)
    {
      scrollAccumulator = 0
    }
    scrollAccumulator += delta

    if scrollAccumulator > Self.collapseThreshold {
      scrollAccumulator = 0
      setChromeCollapsed(true)
    } else if scrollAccumulator < -Self.expandThreshold {
      scrollAccumulator = 0
      setChromeCollapsed(false)
    }
  }

  /// Pushes `onChromeCollapsed` to Dart, but only when the state actually
  /// changed.
  private func setChromeCollapsed(_ collapsed: Bool) {
    guard chromeCollapsed != collapsed else {
      return
    }
    chromeCollapsed = collapsed
    let api = flutterApi
    Task { @MainActor in
      try? await api.onChromeCollapsed(collapsed: collapsed)
    }
  }

  /// The URL a load failure is attributed to: the URL WebKit names in the
  /// error, then the URL this view was last asked to load, then whatever
  /// `webView.url` reports. Keeping a non-empty failing URL avoids a blank
  /// "Could not load " and keeps the offline-node / closed-port hints working.
  private func failingUrl(for error: Error) -> String {
    let nsError = error as NSError
    if let failing = nsError.userInfo[NSURLErrorFailingURLStringErrorKey] as? String,
      !failing.isEmpty
    {
      return failing
    }
    if !lastRequestedURL.isEmpty {
      return lastRequestedURL
    }
    return webView.url?.absoluteString ?? ""
  }

  private func emitLoadError(url: String, error: Error) {
    let nsError = error as NSError
    // A cancelled navigation (-999) is what a superseded load reports; it is not
    // a failure the user should see.
    if nsError.code == NSURLErrorCancelled {
      return
    }
    let api = flutterApi
    let payload = BridgeBrowserLoadError(
      url: url,
      code: Int64(nsError.code),
      message: nsError.localizedDescription
    )
    Task { @MainActor in
      try? await api.onLoadError(error: payload)
    }
  }

  /// Pushes the current page's favicon up to Dart as `onFavicon`, or `nil`
  /// when the page has no usable icon.
  private func emitFavicon(_ iconDataUrl: String?) {
    let api = flutterApi
    Task { @MainActor in
      try? await api.onFavicon(iconDataUrl: iconDataUrl)
    }
  }

  private func emitOpenNewTab(_ urlString: String) {
    let api = flutterApi
    Task { @MainActor in
      try? await api.onOpenNewTab(url: urlString)
    }
  }

  /// Probes the freshly loaded page for its favicon and pushes it up as
  /// `onFavicon`. Best effort only: running the probe in the page means its
  /// `fetch` inherits the room's SOCKS5 proxy and cookies, and any failure (no
  /// icon, a fetch error, an oversized icon) simply reports `null` — the page
  /// load and its navigation are never affected. A probe that resolves after the
  /// view has navigated again is dropped.
  private func probeFavicon() {
    let generation = navigationGeneration
    webView.callAsyncJavaScript(
      Self.faviconProbeScript,
      arguments: [:],
      in: nil,
      in: .page
    ) { [weak self] result in
      guard let self = self, generation == self.navigationGeneration else {
        return
      }
      switch result {
      case .success(let value):
        self.emitFavicon(Self.faviconDataUrl(value))
      case .failure:
        self.emitFavicon(nil)
      }
    }
  }

  /// The probe's result when it is an inlined `data:image/` URI, else nil (so an
  /// `NSNull` from a JS `null` never reaches the Pigeon codec).
  private static func faviconDataUrl(_ value: Any?) -> String? {
    guard let value = value as? String, value.hasPrefix("data:image/") else {
      return nil
    }
    return value
  }

  /// Reloads the page when the pull-to-refresh control is dragged down. End
  /// the native spinner immediately so Flutter's top chrome progress bar is
  /// the single loading indicator (no stacked UIRefreshControl + progress bar).
  @objc private func handleRefresh(_ sender: UIRefreshControl) {
    webView.reload()
    sender.endRefreshing()
  }

  // MARK: - Host API commands (invoked via WeakBrowserHostApiAdapter)

  fileprivate func loadUrl(url urlString: String) throws {
    guard let url = URL(string: urlString) else {
      throw BrowserBridgeError(
        code: "bad-url",
        message: "loadUrl needs a valid URL string.",
        details: nil
      )
    }
    lastRequestedURL = urlString
    webView.load(URLRequest(url: url))
  }

  fileprivate func goBack() {
    webView.goBack()
  }

  fileprivate func goForward() {
    webView.goForward()
  }

  fileprivate func reload() {
    webView.reload()
  }

  fileprivate func stopLoading() {
    webView.scrollView.refreshControl?.endRefreshing()
    webView.stopLoading()
  }

  /// Runs the find helper against [query], stepping [forward] or back, and
  /// returns `BridgeBrowserFindResult`.
  @MainActor
  fileprivate func findInPage(
    query: String,
    forward: Bool
  ) async throws -> BridgeBrowserFindResult {
    guard
      let data = try? JSONSerialization.data(withJSONObject: [query, forward]),
      let arguments = String(data: data, encoding: .utf8)
    else {
      return BridgeBrowserFindResult(activeMatch: 0, totalMatches: 0)
    }
    let script = "\(Self.findHelperScript)\nwindow.__tunnFind.search.apply(null, \(arguments));"
    return try await withCheckedThrowingContinuation { continuation in
      webView.evaluateJavaScript(script) { value, error in
        if let error = error {
          continuation.resume(
            throwing: BrowserBridgeError(
              code: "find-failed",
              message: error.localizedDescription,
              details: nil
            )
          )
          return
        }
        let reply = value as? [String: Any]
        continuation.resume(
          returning: BridgeBrowserFindResult(
            activeMatch: (reply?["activeMatch"] as? NSNumber)?.int64Value ?? 0,
            totalMatches: (reply?["totalMatches"] as? NSNumber)?.int64Value ?? 0
          )
        )
      }
    }
  }

  @MainActor
  fileprivate func clearFindInPage() async {
    await withCheckedContinuation { continuation in
      webView.evaluateJavaScript(Self.findClearCall) { _, _ in
        continuation.resume()
      }
    }
  }

  fileprivate func setPageZoom(zoom: Double) {
    let clamped = min(max(zoom, 0.5), 3.0)
    webView.pageZoom = CGFloat(clamped)
  }

  @MainActor
  fileprivate func clearSiteData() async {
    await withCheckedContinuation { continuation in
      WKWebsiteDataStore.default().removeData(
        ofTypes: WKWebsiteDataStore.allWebsiteDataTypes(),
        modifiedSince: .distantPast
      ) {
        continuation.resume()
      }
    }
  }

  @MainActor
  fileprivate func updateProxy(proxy: BridgeBrowserProxyConfig) throws {
    // The room's SOCKS5 engine re-bound its loopback listener on a foreground
    // resume and the port may have changed; re-point this view at the new
    // endpoint. WebKit reads the proxy when a load starts, so the new port
    // takes effect on the next navigation (or reload).
    guard let proxyConfig = Self.socksProxy(
      host: proxy.host,
      portNumber: Int(proxy.port),
      user: proxy.user,
      password: proxy.password
    ) else {
      throw BrowserBridgeError(
        code: "bad-proxy",
        message: "updateProxy needs a valid host and port.",
        details: nil
      )
    }
    dataStore.proxyConfigurations = [proxyConfig]
  }

  @MainActor
  fileprivate func evaluateJavaScript(script: String) async -> String? {
    await withCheckedContinuation { continuation in
      webView.evaluateJavaScript(script) { value, error in
        if error != nil {
          continuation.resume(returning: nil)
          return
        }
        guard let value = value, !(value is NSNull) else {
          continuation.resume(returning: nil)
          return
        }
        if let str = value as? String {
          continuation.resume(returning: str)
          return
        }
        if JSONSerialization.isValidJSONObject(value),
          let data = try? JSONSerialization.data(withJSONObject: value),
          let json = String(data: data, encoding: .utf8)
        {
          continuation.resume(returning: json)
          return
        }
        continuation.resume(returning: String(describing: value))
      }
    }
  }

  @MainActor
  fileprivate func takeSnapshot() async -> FlutterStandardTypedData? {
    guard !webView.bounds.isEmpty else {
      return nil
    }
    return await withCheckedContinuation { continuation in
      webView.takeSnapshot(with: nil) { image, error in
        guard error == nil, let data = image?.pngData() else {
          continuation.resume(returning: nil)
          return
        }
        continuation.resume(returning: FlutterStandardTypedData(bytes: data))
      }
    }
  }

  /// The self-contained find-in-page helper. It is idempotent: the first call
  /// installs `window.__tunnFind` and later calls reuse it, so the match set
  /// (and the active index) survives between the field's keystrokes. Matches are
  /// wrapped in a highlighted `<mark>`; the active one is a warmer colour and is
  /// scrolled into view.
  private static let findHelperScript = """
    (function () {
      if (window.__tunnFind) { return; }
      var state = { query: null, index: 0, marks: [] };
      function paint(mark, active) {
        mark.style.backgroundColor = active ? '#f28b44' : '#f2c744';
        mark.style.color = '#000000';
      }
      function clearMarks() {
        for (var i = 0; i < state.marks.length; i++) {
          var mark = state.marks[i];
          var parent = mark.parentNode;
          if (!parent) { continue; }
          parent.replaceChild(document.createTextNode(mark.textContent), mark);
          parent.normalize();
        }
        state.marks = [];
      }
      function collect(query) {
        clearMarks();
        if (!query || !document.body) { return; }
        var walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT, {
          acceptNode: function (node) {
            if (!node.nodeValue) { return NodeFilter.FILTER_REJECT; }
            var name = node.parentNode ? node.parentNode.nodeName : '';
            if (name === 'SCRIPT' || name === 'STYLE' || name === 'NOSCRIPT') {
              return NodeFilter.FILTER_REJECT;
            }
            return NodeFilter.FILTER_ACCEPT;
          }
        });
        var nodes = [];
        while (walker.nextNode()) { nodes.push(walker.currentNode); }
        var needle = query.toLowerCase();
        for (var n = 0; n < nodes.length; n++) {
          var node = nodes[n];
          var text = node.nodeValue;
          var lower = text.toLowerCase();
          if (lower.indexOf(needle) === -1) { continue; }
          var fragment = document.createDocumentFragment();
          var cursor = 0;
          while (cursor < text.length) {
            var at = lower.indexOf(needle, cursor);
            if (at === -1) { break; }
            if (at > cursor) {
              fragment.appendChild(document.createTextNode(text.slice(cursor, at)));
            }
            var mark = document.createElement('mark');
            mark.className = 'tunn-find';
            paint(mark, false);
            mark.textContent = text.slice(at, at + needle.length);
            fragment.appendChild(mark);
            state.marks.push(mark);
            cursor = at + needle.length;
          }
          if (cursor < text.length) {
            fragment.appendChild(document.createTextNode(text.slice(cursor)));
          }
          node.parentNode.replaceChild(fragment, node);
        }
      }
      function show(index) {
        for (var i = 0; i < state.marks.length; i++) {
          var active = i === index;
          paint(state.marks[i], active);
          if (active && state.marks[i].scrollIntoView) {
            state.marks[i].scrollIntoView({ block: 'center', inline: 'nearest' });
          }
        }
      }
      window.__tunnFind = {
        search: function (query, forward) {
          if (state.query !== query) {
            collect(query);
            state.query = query;
            state.index = 0;
          } else if (state.marks.length === 0) {
            collect(query);
            state.index = 0;
          } else {
            state.index += forward ? 1 : -1;
            if (state.index < 0) { state.index = state.marks.length - 1; }
            if (state.index >= state.marks.length) { state.index = 0; }
          }
          var total = state.marks.length;
          if (total === 0) {
            state.index = 0;
            return { activeMatch: 0, totalMatches: 0 };
          }
          show(state.index);
          return { activeMatch: state.index + 1, totalMatches: total };
        },
        clear: function () {
          clearMarks();
          state.query = null;
          state.index = 0;
        }
      };
    })();
    """

  /// The call that unwraps the highlights `findHelperScript` wrapped.
  private static let findClearCall = """
    (function () {
      if (window.__tunnFind) {
        window.__tunnFind.clear();
      }
    })();
    """

  /// The favicon probe, run as an async function body against the freshly
  /// loaded page. It picks the best of the page's `<link rel="icon">`,
  /// `shortcut icon` and `apple-touch-icon` tags (a PNG/WebP near 64–192 px
  /// first), falling back to `/favicon.ico`, and inlines it as a `data:` URI
  /// when it is at most 128 KB. It resolves to `null` when the page has no
  /// usable icon, and never rejects — every fetch/read failure degrades to
  /// `null`.
  private static let faviconProbeScript = #"""
    return await (async function () {
      function resolve(url, base) {
        try { return new URL(url, base).href; } catch (e) { return null; }
      }
      function score(link) {
        var rel = (link.rel || '').toLowerCase();
        var type = (link.type || '').toLowerCase();
        var href = (link.getAttribute('href') || '').toLowerCase();
        var size = 0;
        var sizes = String(link.getAttribute('sizes') || '').split(/[\s,]+/);
        for (var s = 0; s < sizes.length; s++) {
          var m = /^(\d+)x(\d+)$/.exec(sizes[s]);
          if (m) {
            var v = Math.min(parseInt(m[1], 10), parseInt(m[2], 10));
            if (v > size) { size = v; }
          }
        }
        var value = 0;
        if (type.indexOf('svg') !== -1 || /\.svg(\?|#|$)/.test(href)) {
          value -= 50;
        } else if (type.indexOf('png') !== -1 || type.indexOf('webp') !== -1 ||
                   /\.(png|webp)(\?|#|$)/.test(href)) {
          value += 40;
        }
        if (rel.indexOf('apple-touch-icon') !== -1) { value += 30; }
        if (size >= 64 && size <= 192) { value += 60; }
        else if (size > 192) { value += 40; }
        else if (size > 0) { value += 20; }
        return value;
      }
      function dataUrl(url) {
        return fetch(url, { credentials: 'include' }).then(function (response) {
          if (!response.ok) { throw new Error('status'); }
          return response.blob();
        }).then(function (blob) {
          // Do not inline a large asset: the icon is persisted with the
          // bookmark, so keep it small.
          if (blob.size === 0 || blob.size > 131072) { return null; }
          // Flutter cannot decode SVG, so a vector-only icon reads as none.
          if ((blob.type || '').indexOf('svg') !== -1) { return null; }
          return new Promise(function (done) {
            var reader = new FileReader();
            reader.onload = function () {
              var result = reader.result;
              done(typeof result === 'string' &&
                   result.indexOf('data:image/') === 0 ? result : null);
            };
            reader.onerror = function () { done(null); };
            reader.readAsDataURL(blob);
          });
        }).catch(function () { return null; });
      }
      var links = document.querySelectorAll(
        'link[rel~="icon"], link[rel="shortcut icon"], ' +
        'link[rel="apple-touch-icon"], link[rel="apple-touch-icon-precomposed"]'
      );
      var candidates = [];
      for (var i = 0; i < links.length; i++) {
        var href = links[i].href ? resolve(links[i].href, location.href) : null;
        if (href) { candidates.push({ href: href, score: score(links[i]) }); }
      }
      candidates.sort(function (a, b) { return b.score - a.score; });
      var fallback = resolve('/favicon.ico', location.href);
      if (fallback) { candidates.push({ href: fallback, score: -100 }); }
      for (var c = 0; c < candidates.length && c < 3; c++) {
        var icon = await dataUrl(candidates[c].href);
        if (icon) { return icon; }
      }
      return null;
    })();
    """#
}

extension TunnBrowserPlatformView: WKNavigationDelegate {
  /// Lets WebKit load web content, hands off allowlisted external schemes
  /// (`mailto:`, `tel:`, `sms:`) to the system so links open Mail/Phone rather
  /// than failing with `NSURLErrorUnsupportedURL` (-1002), and cancels every
  /// other non-web scheme without handing it off.
  func webView(
    _ webView: WKWebView,
    decidePolicyFor navigationAction: WKNavigationAction,
    decisionHandler: @escaping (WKNavigationActionPolicy) -> Void
  ) {
    guard let url = navigationAction.request.url else {
      // No URL: nothing to hand off, let WebKit decide.
      decisionHandler(.allow)
      return
    }
    switch BrowserNavigationPolicy.schemeDecision(forScheme: url.scheme) {
    case .allowInWebView:
      decisionHandler(.allow)
    case .openExternally:
      // Cancel first, then open externally on the main thread. `open` needs no
      // `LSApplicationQueriesSchemes` entries (unlike `canOpenURL`), so this
      // works for `mailto:`/`tel:`/`sms:` without an Info.plist allowlist.
      decisionHandler(.cancel)
      DispatchQueue.main.async {
        UIApplication.shared.open(url, options: [:], completionHandler: nil)
      }
    case .block:
      decisionHandler(.cancel)
    }
  }

  func webView(_ webView: WKWebView, didStartProvisionalNavigation navigation: WKNavigation!) {
    // A new navigation invalidates the previous page's favicon (and any probe
    // still in flight for it).
    navigationGeneration += 1
    emitFavicon(nil)
    emitNavigationState()
  }

  func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {
    emitNavigationState()
  }

  func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
    webView.scrollView.refreshControl?.endRefreshing()
    // A page that finished loading is no longer crash-looping, so the next
    // WebContent termination gets a fresh automatic reload.
    consecutiveTerminationReloads = 0
    emitNavigationState()
    // The document is ready: probe it for its favicon.
    probeFavicon()
  }

  func webView(
    _ webView: WKWebView,
    didFailProvisionalNavigation navigation: WKNavigation!,
    withError error: Error
  ) {
    webView.scrollView.refreshControl?.endRefreshing()
    emitLoadError(url: failingUrl(for: error), error: error)
  }

  func webView(
    _ webView: WKWebView,
    didFail navigation: WKNavigation!,
    withError error: Error
  ) {
    webView.scrollView.refreshControl?.endRefreshing()
    emitLoadError(url: failingUrl(for: error), error: error)
  }

  /// iOS reclaims the WebContent process under memory pressure, most often
  /// while the app is backgrounded, leaving the view with the dead process's
  /// (blank) snapshot. Reload the page the user was on so returning to the
  /// browser does not show a permanently blank screen — but not forever: once
  /// the same page has terminated [`maxConsecutiveTerminationReloads`] times
  /// inside [`processTerminationReloadWindow`], leave it to a manual reload.
  func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
    guard webView.url != nil else { return }

    let now = Date()
    let cooledDown =
      lastProcessTerminationReload == nil
      || now.timeIntervalSince(lastProcessTerminationReload!) > Self.processTerminationReloadWindow
    if cooledDown {
      consecutiveTerminationReloads = 0
    }
    guard consecutiveTerminationReloads < Self.maxConsecutiveTerminationReloads else {
      return
    }

    consecutiveTerminationReloads += 1
    lastProcessTerminationReload = now
    webView.reload()
  }
}

extension TunnBrowserPlatformView: WKUIDelegate {
  /// Routes a `target="_blank"` request to the Dart side as an `onOpenNewTab`
  /// event, so the workspace can open (and activate) a real new tab backed by
  /// its own `WKWebView`. A request carrying no URL falls back to loading in
  /// place, since there is nothing to open.
  func webView(
    _ webView: WKWebView,
    createWebViewWith configuration: WKWebViewConfiguration,
    for navigationAction: WKNavigationAction,
    windowFeatures: WKWindowFeatures
  ) -> WKWebView? {
    if navigationAction.targetFrame == nil {
      if let url = navigationAction.request.url {
        emitOpenNewTab(url.absoluteString)
      } else {
        webView.load(navigationAction.request)
      }
    }
    return nil
  }

  /// Shows the standard iOS link long-press menu for a link element: open it in
  /// a new tab through the Dart side, or copy its URL to the pasteboard. Any
  /// element that is not a link keeps WebKit's default menu (text selection,
  /// image actions) by returning `nil`.
  func webView(
    _ webView: WKWebView,
    contextMenuConfigurationForElement elementInfo: WKContextMenuElementInfo,
    completionHandler: @escaping (UIContextMenuConfiguration?) -> Void
  ) {
    guard let url = elementInfo.linkURL else {
      completionHandler(nil)
      return
    }
    let configuration = UIContextMenuConfiguration(
      identifier: nil,
      previewProvider: nil
    ) { [weak self] _ in
      let openInNewTab = UIAction(
        title: "Open in New Tab",
        image: UIImage(systemName: "plus.square.on.square")
      ) { _ in
        self?.emitOpenNewTab(url.absoluteString)
      }
      let copyLink = UIAction(
        title: "Copy Link",
        image: UIImage(systemName: "doc.on.doc")
      ) { _ in
        UIPasteboard.general.string = url.absoluteString
      }
      return UIMenu(children: [openInNewTab, copyLink])
    }
    completionHandler(configuration)
  }

  /// Shows `window.alert(message)` as a native alert. Without this WebKit
  /// silently dismisses the dialog and `alert()` returns immediately.
  func webView(
    _ webView: WKWebView,
    runJavaScriptAlertPanelWithMessage message: String,
    initiatedByFrame frame: WKFrameInfo,
    completionHandler: @escaping () -> Void
  ) {
    presentJavaScriptDialog(
      message: message,
      frame: frame,
      defaultValue: (),
      completionHandler: { _ in completionHandler() }
    ) { alert, completion in
      alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in
        completion.resolve(())
      })
    }
  }

  /// Shows `window.confirm(message)` as a native alert with Cancel/OK, so a
  /// destructive button guarded by `confirm()` no longer gets a silent `false`.
  func webView(
    _ webView: WKWebView,
    runJavaScriptConfirmPanelWithMessage message: String,
    initiatedByFrame frame: WKFrameInfo,
    completionHandler: @escaping (Bool) -> Void
  ) {
    presentJavaScriptDialog(
      message: message,
      frame: frame,
      defaultValue: false,
      completionHandler: completionHandler
    ) { alert, completion in
      alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in
        completion.resolve(false)
      })
      alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in
        completion.resolve(true)
      })
    }
  }

  /// Shows `window.prompt(prompt, defaultText)` as a native alert with a text
  /// field, so interactive admin panels that ask for a value keep working.
  func webView(
    _ webView: WKWebView,
    runJavaScriptTextInputPanelWithPrompt prompt: String,
    defaultText: String?,
    initiatedByFrame frame: WKFrameInfo,
    completionHandler: @escaping (String?) -> Void
  ) {
    presentJavaScriptDialog(
      message: prompt,
      frame: frame,
      defaultValue: nil as String?,
      completionHandler: completionHandler
    ) { alert, completion in
      alert.addTextField { textField in
        textField.text = defaultText
      }
      alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in
        completion.resolve(nil)
      })
      alert.addAction(UIAlertAction(title: "OK", style: .default) { [weak alert] _ in
        completion.resolve(alert?.textFields?.first?.text)
      })
    }
  }

  /// The origin to show as the dialog title: the frame's host, or a generic
  /// label when the frame has no URL yet (e.g. `about:blank`).
  private static func dialogTitle(for frame: WKFrameInfo) -> String {
    frame.request.url?.host ?? "Page"
  }

  /// Shared presentation flow for `alert`, `confirm`, and `prompt`: wraps the
  /// WebKit completion in a resolve-once guard with a safe `defaultValue`,
  /// builds the `UIAlertController` with the frame's host title, lets the
  /// caller attach actions/fields, and presents it — or resolves with
  /// `defaultValue` immediately if no controller can present.
  ///
  /// WebKit raises an uncatchable `NSInternalInconsistencyException` if a JS
  /// dialog's completion handler is never called, so every path — including
  /// "the web view is not in a window" or a silently dropped `present` — must
  /// resolve it exactly once.
  private func presentJavaScriptDialog<Value>(
    message: String,
    frame: WKFrameInfo,
    defaultValue: Value,
    completionHandler: @escaping (Value) -> Void,
    configure: (UIAlertController, JavaScriptDialogCompletion<Value>) -> Void
  ) {
    let completion = JavaScriptDialogCompletion(defaultValue: defaultValue, completionHandler)
    let alert = UIAlertController(
      title: Self.dialogTitle(for: frame),
      message: message,
      preferredStyle: .alert
    )
    configure(alert, completion)
    guard let presenter = topmostViewController() else {
      completion.resolve(defaultValue)
      return
    }
    presenter.present(alert, animated: true)
  }

  /// The topmost controller that can present an alert, walking any controllers
  /// already presented on the web view's window.
  private func topmostViewController() -> UIViewController? {
    var controller = webView.window?.rootViewController
    while let presented = controller?.presentedViewController {
      controller = presented
    }
    return controller
  }
}
