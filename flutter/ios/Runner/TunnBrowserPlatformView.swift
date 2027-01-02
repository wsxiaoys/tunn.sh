import Flutter
import UIKit
import WebKit

extension BrowserArgbColor {
  var uiColor: UIColor {
    UIColor(
      red: CGFloat(red) / 255.0,
      green: CGFloat(green) / 255.0,
      blue: CGFloat(blue) / 255.0,
      alpha: CGFloat(alpha) / 255.0
    )
  }
}

/// `WKWebView` subclass that suppresses WebKit's built-in HTML form accessory
/// bar (`WKFormAccessoryView` — `^ v ✓`) when `hidesInputAccessoryView` is
/// enabled.
///
/// WebKit's `-[WKContentView inputAccessoryView]` delegates directly to
/// `[_webView inputAccessoryView]`, so returning `nil` here hides the bar using
/// 100% public UIKit/WebKit API without touching private `WKContentView`
/// classes or Objective-C swizzling.
final class TunnManagedWKWebView: WKWebView {
  var hidesInputAccessoryView = false

  override var inputAccessoryView: UIView? {
    hidesInputAccessoryView ? nil : super.inputAccessoryView
  }
}

/// Owns one `WKWebView` and the Pigeon channels that drive it.
final class TunnBrowserPlatformView: NSObject, FlutterPlatformView, PooledBrowserViewOwner {
  typealias FragmentReplacer = (
    _ webView: WKWebView,
    _ targetURL: String,
    _ hash: String,
    _ completion: @escaping (Bool) -> Void
  ) -> Void

  static func defaultExternalUrlOpener(_ url: URL) {
    DispatchQueue.main.async {
      UIApplication.shared.open(url, options: [:], completionHandler: nil)
    }
  }

  static func parseJavaScriptBoolResult(_ value: Any?) -> Bool {
    guard let num = value as? NSNumber, CFGetTypeID(num) == CFBooleanGetTypeID() else {
      return false
    }
    return num.boolValue
  }

  /// Replaces the live document's `#` fragment via `window.history.replaceState`
  /// and dispatches a `hashchange` event (zero WebKit HTTP reload, no history
  /// entry) using `callAsyncJavaScript` argument passing (never string
  /// interpolation), verifying that the live document still matches
  /// `targetUrl`'s origin, pathname, and query before mutating its hash.
  static func defaultFragmentReplacer(
    webView: WKWebView,
    targetURL: String,
    hash: String,
    completion: @escaping (Bool) -> Void
  ) {
    webView.callAsyncJavaScript(
      replaceFragmentScript,
      arguments: [
        "targetUrl": targetURL,
        "hash": hash,
      ],
      in: nil,
      in: .page
    ) { result in
      let replaced: Bool
      switch result {
      case .success(let value):
        replaced = parseJavaScriptBoolResult(value)
      case .failure:
        replaced = false
      }
      DispatchQueue.main.async {
        completion(replaced)
      }
    }
  }

  init(
    frame: CGRect,
    viewId: Int64,
    arguments: Any?,
    messenger: FlutterBinaryMessenger,
    dataStore defaultDataStore: WKWebsiteDataStore = .default(),
    externalUrlOpener: @escaping (URL) -> Void = TunnBrowserPlatformView.defaultExternalUrlOpener,
    fragmentReplacer: @escaping FragmentReplacer = TunnBrowserPlatformView.defaultFragmentReplacer
  ) {
    let params = arguments as? [String: Any] ?? [:]
    let rawTabId = params["tabId"] as? String
    let stableTabId = (rawTabId?.isEmpty == false) ? rawTabId : nil
    let hideInputAccessoryView = (params["hideInputAccessoryView"] as? Bool) ?? false
    let allowsBackForwardNavigationGestures =
      BrowserNavigationPolicy.parseAllowsBackForwardNavigationGestures(
        params["allowsBackForwardNavigationGestures"]
      )
    let pullToRefreshEnabled = BrowserNavigationPolicy.parsePullToRefreshEnabled(
      params["pullToRefreshEnabled"]
    )
    let parsedBackgroundColor = BrowserNavigationPolicy.parseBackgroundColorArgb(
      params["backgroundColor"]
    )
    let proxyDecision = BrowserProxyConfig.initialProxyDecision(from: params)

    let acquisition: TunnBrowserViewPool.AcquisitionResult =
      stableTabId.map { TunnBrowserViewPool.shared.acquire(tabId: $0) } ?? .miss

    let resolvedWebView: WKWebView
    let resolvedStore: WKWebsiteDataStore
    let resolvedProxyReady: Bool
    switch acquisition {
    case .reused(let pooledWebView, let pooledStore, _):
      resolvedProxyReady = BrowserProxyConfig.applyInitialProxyDecision(
        proxyDecision,
        to: pooledStore
      )
      pooledWebView.removeFromSuperview()
      pooledWebView.frame = frame
      resolvedWebView = pooledWebView
      resolvedStore = pooledStore
    case .recreateFromDead, .miss:
      let created = Self.makeWebView(
        frame: frame,
        dataStore: defaultDataStore,
        proxyDecision: proxyDecision
      )
      resolvedWebView = created.webView
      resolvedStore = created.dataStore
      resolvedProxyReady = created.isProxyReady
    }

    let container = UIView(frame: frame)
    container.isOpaque = false
    container.backgroundColor = .clear
    container.autoresizingMask = [.flexibleWidth, .flexibleHeight]
    containerView = container

    webView = resolvedWebView
    dataStore = resolvedStore
    isProxyReady = resolvedProxyReady
    self.externalUrlOpener = externalUrlOpener
    self.fragmentReplacer = fragmentReplacer
    tabId = stableTabId
    self.messenger = messenger
    self.viewId = viewId
    flutterApi = TunnBrowserFlutterApi(
      binaryMessenger: messenger,
      messageChannelSuffix: "\(viewId)"
    )

    super.init()

    if let managedWebView = webView as? TunnManagedWKWebView,
      managedWebView.hidesInputAccessoryView != hideInputAccessoryView
    {
      managedWebView.hidesInputAccessoryView = hideInputAccessoryView
      managedWebView.reloadInputViews()
    }

    webView.frame = containerView.bounds
    webView.autoresizingMask = [.flexibleWidth, .flexibleHeight]
    containerView.addSubview(webView)
    // Edge-swipe back/forward, enabled by default for ordinary browser tabs
    // and disabled for embedded views (such as Chat) via `creationParams`.
    webView.allowsBackForwardNavigationGestures = allowsBackForwardNavigationGestures
    if pullToRefreshEnabled {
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
    } else {
      webView.scrollView.refreshControl = nil
      webView.scrollView.alwaysBounceVertical = false
    }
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
      // back/forward history, and scroll position in memory. Do NOT reload
      // ordinary tabs when origin/path/query differ, and do NOT assign
      // `interactionState` here (WebKit's `setInteractionState` invokes
      // `restoreFromSessionState` with a navigation/reload).
      //
      // When `initialUrl` is a same-document `#` fragment change (e.g. Chat
      // switching panes on a warm node-scoped WebView), route it synchronously
      // before the first frame paints (in-document hash navigation, zero full
      // page reload, fail-closed via `routeLoadURL` when `!isProxyReady`).
      let liveURL = webView.url?.absoluteString
      let currentURL = (liveURL?.isEmpty == false ? liveURL : nil) ?? reusedLastURL
      lastRequestedURL = currentURL
      var startedReusedFragmentSwitch = false
      if let initialUrl = initialUrl,
        let url = BrowserNavigationPolicy.validLoadUrl(initialUrl),
        BrowserNavigationPolicy.isSameDocumentFragmentChange(from: currentURL, to: initialUrl)
      {
        startedReusedFragmentSwitch = true
        reusedFragmentSwitch.beginSwitch(from: currentURL, to: initialUrl)
        let shouldCover = BrowserNavigationPolicy.shouldShowFragmentTransitionCover(
          isReused: true,
          isProxyReady: isProxyReady,
          currentURL: currentURL,
          targetURL: initialUrl,
          backgroundColor: parsedBackgroundColor
        )
        if shouldCover, let coverColor = parsedBackgroundColor {
          installFragmentTransitionCover(color: coverColor)
        }
        routeLoadURL(url, urlString: initialUrl, resetReloadGuard: false)
        if shouldCover {
          scheduleFragmentTransitionReveal(
            previousHash: BrowserNavigationPolicy.hashFragment(of: currentURL),
            expectedHash: BrowserNavigationPolicy.hashFragment(of: initialUrl)
          )
        } else if reusedFragmentSwitch.isPending && !hasPendingReusedFragmentSwitchFallback {
          scheduleReusedFragmentSwitchFallback()
        }
      }
      // Defer the initial navigation push to the next main-runloop turn:
      // Flutter posts the platform-view `create` reply to Dart before this call
      // stack unwinds, so `DispatchQueue.main.async` delivers the event after
      // `onPlatformViewCreated` binds the suffixed `TunnBrowserFlutterApi`
      // channel. Skip this push when a reused same-document `#` fragment switch
      // was started so Dart never receives the stale pre-switch URL and fires a
      // duplicate `loadUrl` reload; `emitNavigationState()` will deliver the
      // target URL once it settles.
      if !startedReusedFragmentSwitch {
        DispatchQueue.main.async { [weak self] in
          self?.emitNavigationState()
        }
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
        if isProxyReady {
          webView.interactionState = savedState
        } else {
          pendingInteractionState = savedState
        }
      case .loadURL(let url, let urlString):
        routeLoadURL(url, urlString: urlString, resetReloadGuard: false)
      case .none:
        break
      }
    case .miss:
      if let initialUrl = initialUrl,
        let url = BrowserNavigationPolicy.validLoadUrl(initialUrl)
      {
        routeLoadURL(url, urlString: initialUrl, resetReloadGuard: false)
      }
    }
  }

  deinit {
    let lifetime = self.lifetime
    let messenger = self.messenger
    let viewId = self.viewId
    let observationsToInvalidate = self.observations
    let scrollObservationToInvalidate = self.scrollObservation
    let coverFallbackToCancel = self.fragmentTransitionFallbackWorkItem
    let switchFallbackToCancel = self.reusedFragmentSwitchFallbackWorkItem
    let coverViewToRemove = self.fragmentTransitionCoverView
    let pooledTabId = tabId
    let viewToRelease = webView
    let storeToPark = dataStore
    let fallbackURL = lastRequestedURL

    coverFallbackToCancel?.cancel()
    switchFallbackToCancel?.cancel()

    let finishCleanup = {
      coverFallbackToCancel?.cancel()
      switchFallbackToCancel?.cancel()
      coverViewToRemove?.removeFromSuperview()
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

  /// Fallback reveal timeout (ms) guarding the reused same-document fragment
  /// transition cover so it can never get stuck if JS is busy or occluded.
  static let fragmentTransitionFallbackTimeoutMs = 220

  static let replaceFragmentScript = """
    const target = new URL(targetUrl);
    if (
      window.location.origin !== target.origin ||
      window.location.pathname !== target.pathname ||
      window.location.search !== target.search
    ) {
      return false;
    }
    if (typeof hash !== "string" || hash.length === 0) {
      return false;
    }
    const normalizedHash = hash.startsWith("#") ? hash : "#" + hash;
    if (normalizedHash.length < 2) {
      return false;
    }
    const oldURL = window.location.href;
    const nextUrl =
      window.location.origin +
      window.location.pathname +
      window.location.search +
      normalizedHash;
    window.history.replaceState(window.history.state, "", nextUrl);
    const newURL = window.location.href;
    if (oldURL !== newURL) {
      const event =
        typeof HashChangeEvent === "function"
          ? new HashChangeEvent("hashchange", { oldURL, newURL })
          : new Event("hashchange");
      window.dispatchEvent(event);
    }
    return true;
    """

  private static let fragmentTransitionRevealScript = """
    return await new Promise((resolve) => {
      const waitForPaint = () => {
        requestAnimationFrame(() => {
          requestAnimationFrame(() => resolve(true));
        });
      };
      const deadline = performance.now() + 180;
      const check = () => {
        if (
          !expectedHash ||
          window.location.hash === expectedHash ||
          window.location.hash !== previousHash ||
          performance.now() >= deadline
        ) {
          waitForPaint();
        } else {
          requestAnimationFrame(check);
        }
      };
      requestAnimationFrame(check);
    });
    """

  /// Lightweight transparent container returned by `view()`, hosting `webView`
  /// and an optional sibling transition cover view without mutating `webView`
  /// itself or leaking subviews into `TunnBrowserViewPool`.
  let containerView: UIView
  let webView: WKWebView
  private(set) var fragmentTransitionCoverView: UIView?
  private var fragmentTransitionFallbackWorkItem: DispatchWorkItem?
  private var reusedFragmentSwitchFallbackWorkItem: DispatchWorkItem?
  private var fragmentTransitionGeneration = 0
  private let messenger: FlutterBinaryMessenger
  private let viewId: Int64
  private let flutterApi: TunnBrowserFlutterApi

  /// Stable tab id for a pooled browser view (`creationParams["tabId"]`),
  /// or `nil` for plain browser tabs that are torn down on `deinit`.
  private let tabId: String?

  /// Main-thread-only lifecycle flags shared with `TunnBrowserViewPool` and
  /// handed to `deinit`'s main-queue cleanup block without racing
  /// `markReleased()` or `detachForHandoff()`.
  let lifetime = PooledBrowserViewLifetime()

  /// The data store the web view was built with. WebKit reads
  /// `proxyConfigurations` from it when a load starts, so re-pointing it here
  /// (rather than on `webView.configuration`, which is a copy) is what makes a
  /// changed loopback port take effect on the next navigation.
  let dataStore: WKWebsiteDataStore

  /// Whether a valid proxy (or explicit direct mode) has been applied to
  /// `dataStore`. Starts `false` when `creationParams` supply malformed proxy
  /// parameters so the view stays fail-closed until a valid `updateProxy` call.
  var isProxyReady: Bool

  /// Queued in-WebView URL waiting for `updateProxy` to succeed after
  /// fail-closed initialization.
  var pendingLoadURL: URL?

  /// Queued session snapshot from a dead pooled view waiting for `updateProxy`
  /// to succeed after fail-closed initialization.
  var pendingInteractionState: Any?

  /// External-app handoff closure (`UIApplication.shared.open` in production,
  /// injectable in unit tests).
  let externalUrlOpener: (URL) -> Void

  /// In-document `#` fragment replacement executor (`callAsyncJavaScript` in
  /// production, injectable in unit tests).
  let fragmentReplacer: FragmentReplacer

  /// Target URL of an in-flight JS fragment replacement (`replaceState` +
  /// `hashchange`) call, used to deduplicate redundant `loadUrl` calls before
  /// `webView.url` catches up.
  var pendingFragmentTargetURL: String?

  /// Suppresses stale pre-switch `emitNavigationState()` calls during `.reused`
  /// same-document `#` fragment switches until the target URL settles.
  var reusedFragmentSwitch = BrowserReusedFragmentSwitchState()

  /// Bumped whenever a fragment replacement is started, superseded, or
  /// cancelled so stale JS completion callbacks never trigger fallback loads.
  var fragmentNavigationGeneration = 0

  /// True between `didStartProvisionalNavigation` and `didCommit`/`didFinish`/
  /// `didFail*` for a full document navigation.
  var hasProvisionalNavigation = false

  /// True when the most recent main-frame load failed (excluding cancelled
  /// loads), ensuring Retry `loadUrl` always issues a full `URLRequest`.
  var mainFrameLoadFailed = false

  private var observations: [NSKeyValueObservation] = []

  /// The last URL this view was asked to load. A provisional failure frequently
  /// arrives with `webView.url == nil`, and WebKit does not always populate
  /// `NSURLErrorFailingURLStringErrorKey`, so this is the last resort for naming
  /// the URL that failed.
  var lastRequestedURL = ""

  /// Bumped on every new navigation and on handoff, so a favicon probe that
  /// resolves against a page the view has since navigated away from or handed
  /// off is dropped instead of reporting a stale icon.
  var navigationGeneration = 0

  /// Emits `onChromeCollapsed` when the page's scroll direction commits. Watches
  /// the web view's own scroll view by KVO — WebKit owns
  /// `webView.scrollView.delegate`, so taking it over would break scrolling.
  private var scrollObservation: NSKeyValueObservation?
  private var scrollChromeTracker = BrowserScrollChromeTracker()

  /// Crash-loop guard for WebContent process-termination recovery.
  var terminationReloadGuard = BrowserTerminationReloadGuard()

  var hasPendingFragmentTransitionFallback: Bool {
    fragmentTransitionFallbackWorkItem != nil
  }

  var hasPendingReusedFragmentSwitchFallback: Bool {
    reusedFragmentSwitchFallbackWorkItem != nil
  }

  func view() -> UIView { containerView }

  /// Covers `webView` with an opaque sibling `UIView` inside `containerView`
  /// (leaving `webView.alpha = 1` and `webView.isHidden = false` so WebKit
  /// keeps `requestAnimationFrame` running at full speed) and arms a short
  /// fallback reveal timer.
  private func installFragmentTransitionCover(color: BrowserArgbColor) {
    dismissFragmentTransitionCover()
    fragmentTransitionGeneration += 1
    let generation = fragmentTransitionGeneration

    let cover = UIView(frame: containerView.bounds)
    cover.autoresizingMask = [.flexibleWidth, .flexibleHeight]
    cover.backgroundColor = color.uiColor
    cover.isOpaque = color.alpha == 0xFF
    cover.isUserInteractionEnabled = true
    containerView.addSubview(cover)
    fragmentTransitionCoverView = cover

    let fallback = DispatchWorkItem { [weak self] in
      self?.dismissFragmentTransitionCoverIfCurrent(generation: generation)
    }
    fragmentTransitionFallbackWorkItem = fallback
    DispatchQueue.main.asyncAfter(
      deadline: .now() + .milliseconds(Self.fragmentTransitionFallbackTimeoutMs),
      execute: fallback
    )
  }

  private func scheduleFragmentTransitionReveal(
    previousHash: String,
    expectedHash: String
  ) {
    let generation = fragmentTransitionGeneration
    webView.callAsyncJavaScript(
      Self.fragmentTransitionRevealScript,
      arguments: [
        "previousHash": previousHash,
        "expectedHash": expectedHash,
      ],
      in: nil,
      in: .page
    ) { [weak self] result in
      guard case .success = result else { return }
      DispatchQueue.main.async {
        self?.dismissFragmentTransitionCoverIfCurrent(generation: generation)
      }
    }
  }

  private func dismissFragmentTransitionCoverIfCurrent(generation: Int) {
    guard fragmentTransitionGeneration == generation else {
      return
    }
    dismissFragmentTransitionCover()
    if !lifetime.handedOff && !lifetime.isReleased {
      settleReusedFragmentSwitchIfPending()
    }
  }

  func dismissFragmentTransitionCover() {
    fragmentTransitionGeneration += 1
    fragmentTransitionFallbackWorkItem?.cancel()
    fragmentTransitionFallbackWorkItem = nil
    fragmentTransitionCoverView?.removeFromSuperview()
    fragmentTransitionCoverView = nil
  }

  private func scheduleReusedFragmentSwitchFallback() {
    cancelReusedFragmentSwitchFallback()
    let generation = fragmentNavigationGeneration
    let fallback = DispatchWorkItem { [weak self] in
      guard let self = self,
        !self.lifetime.handedOff,
        !self.lifetime.isReleased,
        self.fragmentNavigationGeneration == generation
      else {
        return
      }
      self.settleReusedFragmentSwitchIfPending()
    }
    reusedFragmentSwitchFallbackWorkItem = fallback
    DispatchQueue.main.asyncAfter(
      deadline: .now() + .milliseconds(Self.fragmentTransitionFallbackTimeoutMs),
      execute: fallback
    )
  }

  private func cancelReusedFragmentSwitchFallback() {
    reusedFragmentSwitchFallbackWorkItem?.cancel()
    reusedFragmentSwitchFallbackWorkItem = nil
  }

  func resetReusedFragmentSwitch() {
    reusedFragmentSwitch.reset()
    cancelReusedFragmentSwitchFallback()
  }

  private func settleReusedFragmentSwitchIfPending() {
    cancelReusedFragmentSwitchFallback()
    guard reusedFragmentSwitch.isPending else {
      return
    }
    reusedFragmentSwitch.reset()
    emitNavigationState()
  }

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
    dismissFragmentTransitionCover()
    hasProvisionalNavigation = false
    mainFrameLoadFailed = false
    pendingFragmentTargetURL = nil
    resetReusedFragmentSwitch()
    fragmentNavigationGeneration += 1
    pendingLoadURL = nil
    pendingInteractionState = nil
    navigationGeneration += 1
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

  /// Creates a fresh `WKWebView` bound to `dataStore` (defaulting to
  /// `WKWebsiteDataStore.default()`) and applies `proxyDecision` without
  /// touching `proxyConfigurations` on `.invalid`.
  private static func makeWebView(
    frame: CGRect,
    dataStore store: WKWebsiteDataStore,
    proxyDecision: BrowserInitialProxyDecision
  ) -> (webView: WKWebView, dataStore: WKWebsiteDataStore, isProxyReady: Bool) {
    let configuration = WKWebViewConfiguration()
    // The default data store keeps cookies and logins on internal dev apps
    // across visits; route its requests through the room's SOCKS5 proxy. The
    // proxy is only configurable from iOS 17 (the deployment target).
    let isProxyReady = BrowserProxyConfig.applyInitialProxyDecision(proxyDecision, to: store)
    configuration.websiteDataStore = store
    // Play embedded HTML5 media in place instead of jumping to the system
    // fullscreen player, the way iOS Safari does for a non-fullscreen video.
    configuration.allowsInlineMediaPlayback = true
    return (TunnManagedWKWebView(frame: frame, configuration: configuration), store, isProxyReady)
  }

  /// Routes a syntactically valid URL through `BrowserNavigationPolicy` before
  /// modifying `terminationReloadGuard`, `lastRequestedURL`, or `pendingLoadURL`.
  @discardableResult
  func routeLoadURL(
    _ url: URL,
    urlString: String,
    resetReloadGuard: Bool
  ) -> BrowserSchemeDecision {
    let decision = BrowserNavigationPolicy.schemeDecision(forScheme: url.scheme)
    switch decision {
    case .allowInWebView:
      if resetReloadGuard {
        // An explicit navigation to an allowed in-WebView URL starts with a
        // fresh WebContent termination reload budget so an earlier crash loop
        // on another page does not suppress automatic recovery here.
        terminationReloadGuard.reset()
      }
      lastRequestedURL = urlString
      pendingInteractionState = nil
      if isProxyReady {
        pendingLoadURL = nil
        executeAllowedInWebViewLoad(url, urlString: urlString)
      } else {
        pendingLoadURL = url
      }
    case .openExternally:
      externalUrlOpener(url)
    case .block:
      break
    }
    return decision
  }

  @discardableResult
  private func executeAllowedInWebViewLoad(
    _ url: URL,
    urlString: String
  ) -> BrowserLoadUrlAction {
    let action = BrowserNavigationPolicy.classifyLoadUrl(
      targetURL: urlString,
      committedURL: webView.url?.absoluteString,
      pendingFragmentTargetURL: pendingFragmentTargetURL,
      hasProvisionalNavigation: hasProvisionalNavigation,
      hasLoadError: mainFrameLoadFailed
    )
    switch action {
    case .noop:
      if pendingFragmentTargetURL == nil && !reusedFragmentSwitch.isPending {
        emitNavigationState()
      }
    case .replaceFragment(let hash):
      mainFrameLoadFailed = false
      pendingFragmentTargetURL = urlString
      let previousURL = webView.url?.absoluteString
      if reusedFragmentSwitch.isPending {
        reusedFragmentSwitch.updateTarget(urlString)
      }
      fragmentNavigationGeneration += 1
      let generation = fragmentNavigationGeneration
      if reusedFragmentSwitch.isPending && fragmentTransitionCoverView == nil {
        scheduleReusedFragmentSwitchFallback()
      }
      fragmentReplacer(webView, urlString, hash) { [weak self] replacedInDocument in
        self?.handleFragmentReplacementCompletion(
          replacedInDocument: replacedInDocument,
          generation: generation,
          previousURL: previousURL,
          fallbackURL: url,
          urlString: urlString
        )
      }
    case .loadRequest:
      mainFrameLoadFailed = false
      pendingFragmentTargetURL = nil
      fragmentNavigationGeneration += 1
      if let awaiting = reusedFragmentSwitch.targetURL,
        !BrowserNavigationPolicy.isSameNormalizedURL(awaiting, urlString)
      {
        resetReusedFragmentSwitch()
      } else if reusedFragmentSwitch.isPending && fragmentTransitionCoverView == nil {
        scheduleReusedFragmentSwitchFallback()
      }
      webView.load(URLRequest(url: url))
    }
    return action
  }

  private func handleFragmentReplacementCompletion(
    replacedInDocument: Bool,
    generation: Int,
    previousURL: String?,
    fallbackURL: URL,
    urlString: String
  ) {
    guard !lifetime.handedOff,
      !lifetime.isReleased,
      fragmentNavigationGeneration == generation
    else {
      return
    }
    if pendingFragmentTargetURL == urlString {
      pendingFragmentTargetURL = nil
    }
    if replacedInDocument {
      let liveURL = webView.url?.absoluteString
      let staleURL = reusedFragmentSwitch.staleURL ?? previousURL
      let hasSettled: Bool
      if let live = liveURL, !live.isEmpty {
        let matchesTarget = BrowserNavigationPolicy.isSameNormalizedURL(live, urlString)
        let movedPastStale =
          staleURL.map { !BrowserNavigationPolicy.isSameNormalizedURL(live, $0) }
          ?? reusedFragmentSwitch.isPending
        hasSettled = matchesTarget || movedPastStale
      } else {
        hasSettled = false
      }
      if hasSettled {
        resetReusedFragmentSwitch()
        emitNavigationState()
      }
    } else if isProxyReady {
      webView.load(URLRequest(url: fallbackURL))
    } else {
      pendingLoadURL = fallbackURL
    }
  }

  /// Flushes any URL or restored session state queued while `!isProxyReady`.
  func flushPendingLoadIfReady() {
    guard isProxyReady else { return }
    if let queuedURL = pendingLoadURL {
      pendingLoadURL = nil
      pendingInteractionState = nil
      executeAllowedInWebViewLoad(queuedURL, urlString: queuedURL.absoluteString)
    } else if let queuedState = pendingInteractionState {
      pendingInteractionState = nil
      webView.interactionState = queuedState
    }
  }

  /// Coalesces every navigation-relevant `WKWebView` property into one
  /// `onNavigationState` event; the Dart controller keeps only the latest.
  private func observeNavigation() {
    observations.append(
      webView.observe(\.url, options: [.new]) { [weak self] _, _ in
        guard let self = self else { return }
        if let pending = self.pendingFragmentTargetURL,
          BrowserNavigationPolicy.isSameNormalizedURL(
            self.webView.url?.absoluteString,
            pending
          )
        {
          self.pendingFragmentTargetURL = nil
        }
        self.emitNavigationState()
      }
    )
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
    hasProvisionalNavigation = false
    pendingFragmentTargetURL = nil
    resetReusedFragmentSwitch()
    fragmentNavigationGeneration += 1
    terminationReloadGuard.reset()
    guard isProxyReady else {
      if let url = webView.url ?? BrowserNavigationPolicy.validLoadUrl(lastRequestedURL),
        BrowserNavigationPolicy.schemeDecision(forScheme: url.scheme) == .allowInWebView
      {
        pendingLoadURL = url
      }
      return
    }
    if webView.url != nil {
      webView.reload()
    } else if let url = BrowserNavigationPolicy.validLoadUrl(lastRequestedURL),
      BrowserNavigationPolicy.schemeDecision(forScheme: url.scheme) == .allowInWebView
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
    let liveURL = webView.url?.absoluteString
    if reusedFragmentSwitch.shouldSuppressNavigationEmit(liveURL: liveURL) {
      return
    }
    cancelReusedFragmentSwitchFallback()
    let api = flutterApi
    let state = BridgeBrowserNavigationState(
      url: liveURL ?? "",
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
