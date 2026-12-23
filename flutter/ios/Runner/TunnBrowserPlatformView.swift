import Flutter
import UIKit
import WebKit

/// Owns one `WKWebView` and the Pigeon channels that drive it.
final class TunnBrowserPlatformView: NSObject, FlutterPlatformView, PooledBrowserViewOwner {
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
      if let proxy = BrowserProxyConfig.socksProxy(from: params) {
        pooledStore.proxyConfigurations = [proxy]
      } else {
        pooledStore.proxyConfigurations = []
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
      switch BrowserRecreateDecision.decide(
        savedInteractionState: savedInteractionState,
        savedLastURL: savedLastURL,
        initialUrl: initialUrl
      ) {
      case .restoreInteractionState(let savedState, let requestedURL):
        lastRequestedURL = requestedURL
        webView.interactionState = savedState
      case .loadURL(let url, let urlString):
        lastRequestedURL = urlString
        webView.load(URLRequest(url: url))
      case .none:
        break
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
    let lifetime = self.lifetime
    let messenger = self.messenger
    let viewId = self.viewId
    let observationsToInvalidate = self.observations
    let scrollObservationToInvalidate = self.scrollObservation
    let pooledTabId = tabId
    let viewToRelease = webView
    let storeToPark = dataStore
    let fallbackURL = lastRequestedURL

    let finishCleanup = {
      // If a replacement platform view already took ownership of `webView` via
      // `detachForHandoff()`, channel teardown and KVO invalidation already ran
      // on the main thread; leave `webView` completely untouched.
      if lifetime.handedOff {
        return
      }
      TunnBrowserHostApiSetup.setUp(
        binaryMessenger: messenger,
        api: nil,
        messageChannelSuffix: "\(viewId)"
      )
      observationsToInvalidate.forEach { $0.invalidate() }
      scrollObservationToInvalidate?.invalidate()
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

  let webView: WKWebView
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

  /// The data store the web view was built with. WebKit reads
  /// `proxyConfigurations` from it when a load starts, so re-pointing it here
  /// (rather than on `webView.configuration`, which is a copy) is what makes a
  /// changed loopback port take effect on the next navigation.
  let dataStore: WKWebsiteDataStore
  private var observations: [NSKeyValueObservation] = []

  /// The last URL this view was asked to load. A provisional failure frequently
  /// arrives with `webView.url == nil`, and WebKit does not always populate
  /// `NSURLErrorFailingURLStringErrorKey`, so this is the last resort for naming
  /// the URL that failed.
  var lastRequestedURL = ""

  /// Bumped on every new navigation, so a favicon probe that resolves against a
  /// page the view has since navigated away from is dropped instead of
  /// reporting a stale icon.
  var navigationGeneration = 0

  /// Emits `onChromeCollapsed` when the page's scroll direction commits. Watches
  /// the web view's own scroll view by KVO — WebKit owns
  /// `webView.scrollView.delegate`, so taking it over would break scrolling.
  private var scrollObservation: NSKeyValueObservation?
  private var scrollChromeTracker = BrowserScrollChromeTracker()

  /// Crash-loop guard for WebContent process-termination recovery.
  var terminationReloadGuard = BrowserTerminationReloadGuard()

  func view() -> UIView { webView }

  /// Marks this platform view as explicitly released so `deinit` performs full
  /// teardown instead of re-parking `webView`.
  func markReleased() {
    lifetime.isReleased = true
  }

  /// Detaches this platform view from its `WKWebView` so a replacement
  /// `TunnBrowserPlatformView` for the same `tabId` can adopt it without
  /// waiting for this view's `deinit`. Returns `nil` if already released or
  /// handed off.
  func detachForHandoff() -> (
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
    if let proxy = BrowserProxyConfig.socksProxy(from: params) {
      store.proxyConfigurations = [proxy]
    } else {
      store.proxyConfigurations = []
    }
    configuration.websiteDataStore = store
    // Play embedded HTML5 media in place instead of jumping to the system
    // fullscreen player, the way iOS Safari does for a non-fullscreen video.
    configuration.allowsInlineMediaPlayback = true
    return (WKWebView(frame: frame, configuration: configuration), store)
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

  /// Watches the web view's scroll offset so a downward scroll collapses the
  /// browser chrome and an upward scroll (or reaching the top) restores it.
  /// KVO is used because `webView.scrollView.delegate` belongs to WebKit.
  private func observeScroll() {
    scrollChromeTracker.lastScrollOffset = webView.scrollView.contentOffset.y
    scrollObservation = webView.scrollView.observe(
      \.contentOffset,
      options: [.new]
    ) { [weak self] scrollView, _ in
      self?.handleScroll(scrollView)
    }
  }

  private func handleScroll(_ scrollView: UIScrollView) {
    if let collapsed = scrollChromeTracker.handleScroll(
      y: scrollView.contentOffset.y,
      isDraggingOrDecelerating: scrollView.isDragging || scrollView.isDecelerating
    ) {
      setChromeCollapsed(collapsed)
    }
  }

  /// Reloads the current page (shared by the host `reload` command and
  /// pull-to-refresh). Resets the WebContent termination crash-loop guard so a
  /// manual reload re-enables automatic recovery, and falls back to loading
  /// `lastRequestedURL` when `webView.url == nil` (e.g. after an initial
  /// provisional load failure).
  func requestReload() {
    terminationReloadGuard.reset()
    if webView.url != nil {
      webView.reload()
    } else if !lastRequestedURL.isEmpty,
      BrowserNavigationPolicy.isValidLoadUrl(lastRequestedURL),
      let url = URL(string: lastRequestedURL)
    {
      webView.load(URLRequest(url: url))
    }
  }

  /// Reloads the page when the pull-to-refresh control is dragged down. End
  /// the native spinner immediately so Flutter's top chrome progress bar is
  /// the single loading indicator (no stacked UIRefreshControl + progress bar).
  @objc private func handleRefresh(_ sender: UIRefreshControl) {
    requestReload()
    sender.endRefreshing()
  }

  func emitNavigationState() {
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

  /// Pushes `onChromeCollapsed` to Dart when the scroll tracker transitions.
  private func setChromeCollapsed(_ collapsed: Bool) {
    let api = flutterApi
    Task { @MainActor in
      try? await api.onChromeCollapsed(collapsed: collapsed)
    }
  }

  func emitLoadError(url: String, error: Error) {
    if BrowserNavigationHelpers.shouldIgnoreLoadError(error) {
      return
    }
    let nsError = error as NSError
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
  func emitFavicon(_ iconDataUrl: String?) {
    let api = flutterApi
    Task { @MainActor in
      try? await api.onFavicon(iconDataUrl: iconDataUrl)
    }
  }

  func emitOpenNewTab(_ urlString: String) {
    let api = flutterApi
    Task { @MainActor in
      try? await api.onOpenNewTab(url: urlString)
    }
  }
}
