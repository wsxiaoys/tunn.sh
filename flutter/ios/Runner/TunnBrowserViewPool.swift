import Flutter
import UIKit
import WebKit

/// Minimal interface `TunnBrowserViewPool` needs from an active platform view
/// owner so the pool can signal explicit release or request a live handoff
/// without coupling to `TunnBrowserPlatformView`'s Flutter/UIKit host setup.
protocol PooledBrowserViewOwner: AnyObject {
  func markReleased()
  func detachForHandoff() -> (
    webView: WKWebView,
    dataStore: WKWebsiteDataStore,
    lastURL: String
  )?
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
    weak var view: PooledBrowserViewOwner?
  }

  private var parked: [String: ParkedEntry] = [:]
  private var activeViews: [String: WeakPlatformView] = [:]
  private var flutterApi: TunnBrowserViewPoolFlutterApi?
  private let onViewDeadOverride: ((String) -> Void)?

  init(onViewDead: ((String) -> Void)? = nil) {
    onViewDeadOverride = onViewDead
  }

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
  func registerActive(_ view: PooledBrowserViewOwner, for tabId: String) {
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
    if let onViewDeadOverride = onViewDeadOverride {
      onViewDeadOverride(tabId)
      return
    }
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
