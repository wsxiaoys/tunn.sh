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
/// carrying the loopback SOCKS5 endpoint and its per-run credentials, and a
/// per-view method channel (`sh.tunn/browser_webview_<id>`) for navigation
/// commands and events.
enum TunnBrowserWebView {
  /// The factory id the Dart side asks for.
  static let viewType = "sh.tunn/browser_webview"

  /// Registers the factory on the engine behind [registry].
  static func register(with registry: FlutterPluginRegistry) {
    guard let registrar = registry.registrar(forPlugin: "TunnBrowserWebView") else {
      return
    }
    registrar.register(
      TunnBrowserViewFactory(messenger: registrar.messenger()),
      withId: viewType
    )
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

/// Owns one `WKWebView` and the method channel that drives it.
final class TunnBrowserPlatformView: NSObject, FlutterPlatformView {
  init(
    frame: CGRect,
    viewId: Int64,
    arguments: Any?,
    messenger: FlutterBinaryMessenger
  ) {
    let params = arguments as? [String: Any] ?? [:]

    let configuration = WKWebViewConfiguration()
    // The default data store keeps cookies and logins on internal dev apps
    // across visits; route its requests through the room's SOCKS5 proxy. The
    // proxy is only configurable from iOS 17 (the deployment target).
    let store = WKWebsiteDataStore.default()
    if let proxy = Self.socksProxy(from: params) {
      store.proxyConfigurations = [proxy]
    }
    configuration.websiteDataStore = store
    // Play embedded HTML5 media in place instead of jumping to the system
    // fullscreen player, the way iOS Safari does for a non-fullscreen video.
    configuration.allowsInlineMediaPlayback = true

    webView = WKWebView(frame: frame, configuration: configuration)
    dataStore = store
    channel = FlutterMethodChannel(
      name: "sh.tunn/browser_webview_\(viewId)",
      binaryMessenger: messenger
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

    channel.setMethodCallHandler { [weak self] call, result in
      self?.handle(call, result: result)
    }

    if let initialUrl = params["initialUrl"] as? String,
      let url = URL(string: initialUrl)
    {
      lastRequestedURL = initialUrl
      webView.load(URLRequest(url: url))
    }
  }

  private let webView: WKWebView
  private let channel: FlutterMethodChannel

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

  /// Bumped on every new navigation, so a Web App Manifest probe that resolves
  /// against a page the view has since navigated away from is dropped instead
  /// of reporting a stale manifest.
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
  /// without an intervening successful load (reset in `didFinish`), so a page
  /// that crash-loops is left for a manual reload instead of being retried
  /// forever.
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
      let portNumber = params["proxyPort"] as? Int,
      let port = NWEndpoint.Port(rawValue: UInt16(portNumber))
    else {
      return nil
    }
    let configuration = ProxyConfiguration(
      socksv5Proxy: NWEndpoint.hostPort(host: NWEndpoint.Host(host), port: port)
    )
    if let user = params["proxyUser"] as? String,
      let password = params["proxyPass"] as? String
    {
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
    channel.invokeMethod(
      "onNavigationState",
      arguments: [
        "url": webView.url?.absoluteString ?? "",
        "title": webView.title ?? "",
        "canGoBack": webView.canGoBack,
        "canGoForward": webView.canGoForward,
        "isLoading": webView.isLoading,
        "progress": webView.estimatedProgress,
      ]
    )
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
    channel.invokeMethod("onChromeCollapsed", arguments: ["collapsed": collapsed])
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
    channel.invokeMethod(
      "onLoadError",
      arguments: [
        "url": url,
        "code": nsError.code,
        "message": nsError.localizedDescription,
      ]
    )
  }

  /// Pushes the detected Web App Manifest up to Dart as `onWebAppManifest`, or
  /// null (`nil` arguments) when the page is not an installable web app.
  private func emitWebAppManifest(_ manifest: [String: Any]?) {
    channel.invokeMethod("onWebAppManifest", arguments: manifest)
  }

  /// Probes the freshly loaded page for a Web App Manifest and pushes the
  /// result up as `onWebAppManifest`. Best effort only: running the probe in the
  /// page means its `fetch` inherits the room's SOCKS5 proxy and cookies, and
  /// any failure (no manifest, a fetch error, an oversized icon) simply reports
  /// `null` — the page load and its navigation are never affected. A probe that
  /// resolves after the view has navigated again is dropped.
  private func probeWebAppManifest() {
    let generation = navigationGeneration
    webView.callAsyncJavaScript(
      Self.manifestProbeScript,
      arguments: [:],
      in: nil,
      in: .page
    ) { [weak self] result in
      guard let self = self, generation == self.navigationGeneration else {
        return
      }
      switch result {
      case .success(let value):
        self.emitWebAppManifest(Self.manifestPayload(value))
      case .failure:
        self.emitWebAppManifest(nil)
      }
    }
  }

  /// Sanitizes the probe's JavaScript result into the `onWebAppManifest`
  /// payload, dropping every field that is not a non-empty string (so an `NSNull`
  /// from a JS `null` never reaches the standard message codec). Returns nil —
  /// "not an app" — when the result carries no `startUrl`.
  private static func manifestPayload(_ value: Any) -> [String: Any]? {
    guard let dict = value as? [String: Any],
      let startUrl = nonEmptyString(dict["startUrl"])
    else {
      return nil
    }
    var payload: [String: Any] = ["startUrl": startUrl]
    if let name = nonEmptyString(dict["name"]) { payload["name"] = name }
    if let shortName = nonEmptyString(dict["shortName"]) {
      payload["shortName"] = shortName
    }
    if let display = nonEmptyString(dict["display"]) { payload["display"] = display }
    if let themeColor = nonEmptyString(dict["themeColor"]) {
      payload["themeColor"] = themeColor
    }
    if let iconDataUrl = nonEmptyString(dict["iconDataUrl"]) {
      payload["iconDataUrl"] = iconDataUrl
    }
    return payload
  }

  private static func nonEmptyString(_ value: Any?) -> String? {
    guard let value = value as? String, !value.isEmpty else {
      return nil
    }
    return value
  }

  /// Reloads the page when the pull-to-refresh control is dragged down. The
  /// stop happens in the navigation delegate once the load finishes or fails.
  @objc private func handleRefresh(_ sender: UIRefreshControl) {
    webView.reload()
  }

  private func handle(_ call: FlutterMethodCall, result: @escaping FlutterResult) {
    switch call.method {
    case "loadUrl":
      guard let args = call.arguments as? [String: Any],
        let urlString = args["url"] as? String,
        let url = URL(string: urlString)
      else {
        result(
          FlutterError(
            code: "bad-url",
            message: "loadUrl needs a {\"url\": String} argument.",
            details: nil
          )
        )
        return
      }
      lastRequestedURL = urlString
      webView.load(URLRequest(url: url))
      result(nil)
    case "goBack":
      webView.goBack()
      result(nil)
    case "goForward":
      webView.goForward()
      result(nil)
    case "reload":
      webView.reload()
      result(nil)
    case "stopLoading":
      webView.stopLoading()
      result(nil)
    case "findInPage":
      guard let args = call.arguments as? [String: Any],
        let query = args["query"] as? String
      else {
        result(
          FlutterError(
            code: "bad-query",
            message: "findInPage needs a {\"query\": String} argument.",
            details: nil
          )
        )
        return
      }
      findInPage(query: query, forward: args["forward"] as? Bool ?? true, result: result)
    case "clearFindInPage":
      webView.evaluateJavaScript(Self.findClearCall) { _, _ in result(nil) }
    case "setPageZoom":
      let zoom = (call.arguments as? [String: Any])?["zoom"] as? Double ?? 1.0
      webView.pageZoom = CGFloat(zoom)
      result(nil)
    case "clearSiteData":
      WKWebsiteDataStore.default().removeData(
        ofTypes: WKWebsiteDataStore.allWebsiteDataTypes(),
        modifiedSince: .distantPast
      ) {
        result(nil)
      }
    case "updateProxy":
      // The room's SOCKS5 engine re-bound its loopback listener on a foreground
      // resume and the port may have changed; re-point this view at the new
      // endpoint. WebKit reads the proxy when a load starts, so the new port
      // takes effect on the next navigation (or reload).
      guard let args = call.arguments as? [String: Any],
        let proxy = Self.socksProxy(from: args)
      else {
        result(
          FlutterError(
            code: "bad-proxy",
            message: "updateProxy needs {proxyHost: String, proxyPort: Int}.",
            details: nil
          )
        )
        return
      }
      dataStore.proxyConfigurations = [proxy]
      result(nil)
    default:
      result(FlutterMethodNotImplemented)
    }
  }

  /// Runs the find helper against [query], stepping [forward] or back, and
  /// resolves `result` with `{"activeMatch": Int, "totalMatches": Int}`.
  private func findInPage(
    query: String,
    forward: Bool,
    result: @escaping FlutterResult
  ) {
    guard
      let data = try? JSONSerialization.data(withJSONObject: [query, forward]),
      let arguments = String(data: data, encoding: .utf8)
    else {
      result(["activeMatch": 0, "totalMatches": 0])
      return
    }
    let script = "\(Self.findHelperScript)\nwindow.__tunnFind.search.apply(null, \(arguments));"
    webView.evaluateJavaScript(script) { value, error in
      if let error = error {
        result(
          FlutterError(
            code: "find-failed",
            message: error.localizedDescription,
            details: nil
          )
        )
        return
      }
      let reply = value as? [String: Any]
      result([
        "activeMatch": (reply?["activeMatch"] as? NSNumber)?.intValue ?? 0,
        "totalMatches": (reply?["totalMatches"] as? NSNumber)?.intValue ?? 0,
      ])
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

  /// The Web App Manifest probe, run as an async function body against the
  /// freshly loaded page. It reads `<link rel="manifest">`, fetches and parses
  /// the manifest (with `credentials: include`, so the room proxy and session
  /// cookies apply), resolves `start_url` (and icon URLs) against the manifest
  /// URL, and falls back to the Apple web-app meta/icon tags. The chosen icon is
  /// inlined as a `data:` URI when it is at most 128 KB. It resolves to `null`
  /// when the page is not an installable web app, and never rejects — every
  /// fetch/parse/icon failure degrades to a missing field.
  private static let manifestProbeScript = #"""
    return await (async function () {
      function resolve(url, base) {
        try { return new URL(url, base).href; } catch (e) { return null; }
      }
      function meta(name) {
        var el = document.querySelector('meta[name="' + name + '"]');
        return el && el.content ? el.content : null;
      }
      function pickIcon(icons, base) {
        if (!icons || !icons.length) { return null; }
        var best = null;
        var bestScore = -1;
        for (var i = 0; i < icons.length; i++) {
          var icon = icons[i];
          if (!icon || !icon.src) { continue; }
          var href = resolve(String(icon.src), base);
          if (!href) { continue; }
          var type = (icon.type || '').toLowerCase();
          var size = 0;
          var sizes = String(icon.sizes || '').split(/[\s,]+/);
          for (var s = 0; s < sizes.length; s++) {
            var m = /^(\d+)x(\d+)$/.exec(sizes[s]);
            if (m) {
              var v = Math.min(parseInt(m[1], 10), parseInt(m[2], 10));
              if (v > size) { size = v; }
            }
          }
          var score = 0;
          if (type.indexOf('png') !== -1 || type.indexOf('webp') !== -1) {
            score += 100;
          } else if (type.indexOf('svg') !== -1) {
            score += 40;
          }
          if (size >= 128 && size <= 192) { score += 80; }
          else if (size > 192) { score += 50; }
          else if (size > 0) { score += 20; }
          if (score > bestScore) { bestScore = score; best = href; }
        }
        return best;
      }
      function dataUrl(url) {
        return fetch(url, { credentials: 'include' }).then(function (response) {
          if (!response.ok) { throw new Error('status'); }
          return response.blob();
        }).then(function (blob) {
          // Do not inline a large asset: the manifest is persisted with the
          // saved app, so keep it small.
          if (blob.size > 131072) { return null; }
          return new Promise(function (done) {
            var reader = new FileReader();
            reader.onload = function () {
              done(typeof reader.result === 'string' ? reader.result : null);
            };
            reader.onerror = function () { done(null); };
            reader.readAsDataURL(blob);
          });
        }).catch(function () { return null; });
      }
      var link = document.querySelector('link[rel="manifest"]');
      var manifestUrl = link && link.href ? link.href : null;
      var manifest = null;
      if (manifestUrl) {
        try {
          var response = await fetch(manifestUrl, { credentials: 'include' });
          if (response.ok) {
            var body = await response.json();
            if (body && typeof body === 'object' && !Array.isArray(body)) {
              manifest = body;
            }
          }
        } catch (e) { manifest = null; }
      }
      var appleCapable =
        String(meta('apple-mobile-web-app-capable') || '').toLowerCase() === 'yes';
      if (!manifest && !appleCapable) { return null; }
      var base = manifestUrl || location.href;
      var rawName = manifest && (manifest.name || manifest.short_name);
      var shortName =
        manifest && manifest.short_name ? String(manifest.short_name) : null;
      var name = rawName
        ? String(rawName)
        : (meta('apple-mobile-web-app-title') || document.title || null);
      var startUrl =
        manifest && manifest.start_url
          ? resolve(String(manifest.start_url), base)
          : null;
      if (!startUrl) { startUrl = location.href; }
      var display = manifest && manifest.display
        ? String(manifest.display)
        : (appleCapable ? 'standalone' : null);
      var themeColor =
        manifest && manifest.theme_color ? String(manifest.theme_color) : null;
      var iconUrl = manifest ? pickIcon(manifest.icons, base) : null;
      if (!iconUrl) {
        var touch = document.querySelector('link[rel="apple-touch-icon"]');
        if (touch && touch.href) { iconUrl = touch.href; }
      }
      if (!iconUrl) {
        var favicon = document.querySelector('link[rel="icon"]');
        if (favicon && favicon.href) { iconUrl = favicon.href; }
      }
      var icon = iconUrl ? await dataUrl(iconUrl) : null;
      return {
        name: name || startUrl,
        shortName: shortName,
        startUrl: startUrl,
        display: display,
        themeColor: themeColor,
        iconDataUrl: icon
      };
    })();
    """#
}

extension TunnBrowserPlatformView: WKNavigationDelegate {
  /// Schemes this view renders itself; anything else is an external app or
  /// handler (`mailto:`, `tel:`, `sms:`, a custom scheme) that WebKit cannot
  /// load and that should be handed to the system instead.
  private static let webSchemes: Set<String> = [
    "http", "https", "about", "data", "blob", "javascript",
  ]

  /// Lets WebKit load web content, and hands off any other scheme to the
  /// system so `mailto:`/`tel:`/`sms:` links open Mail/Phone rather than
  /// failing the navigation with `NSURLErrorUnsupportedURL` (-1002) and
  /// flashing the red error banner.
  func webView(
    _ webView: WKWebView,
    decidePolicyFor navigationAction: WKNavigationAction,
    decisionHandler: @escaping (WKNavigationActionPolicy) -> Void
  ) {
    guard let url = navigationAction.request.url,
      let scheme = url.scheme?.lowercased()
    else {
      // No URL or no scheme: nothing to hand off, let WebKit decide.
      decisionHandler(.allow)
      return
    }
    guard !Self.webSchemes.contains(scheme) else {
      decisionHandler(.allow)
      return
    }
    // Cancel first, then open externally on the main thread. `open` needs no
    // `LSApplicationQueriesSchemes` entries (unlike `canOpenURL`), so this
    // works for `mailto:`/`tel:`/`sms:` without an Info.plist allowlist.
    decisionHandler(.cancel)
    DispatchQueue.main.async {
      UIApplication.shared.open(url, options: [:], completionHandler: nil)
    }
  }

  func webView(_ webView: WKWebView, didStartProvisionalNavigation navigation: WKNavigation!) {
    // A new navigation invalidates the previous page's manifest (and any probe
    // still in flight for it).
    navigationGeneration += 1
    emitWebAppManifest(nil)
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
    // The document is ready: probe it for a Web App Manifest.
    probeWebAppManifest()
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
    guard cooledDown || consecutiveTerminationReloads < Self.maxConsecutiveTerminationReloads else {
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
        channel.invokeMethod("onOpenNewTab", arguments: ["url": url.absoluteString])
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
        self?.channel.invokeMethod(
          "onOpenNewTab",
          arguments: ["url": url.absoluteString]
        )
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
    let completion = JavaScriptDialogCompletion<Void> { _ in completionHandler() }
    let alert = UIAlertController(
      title: Self.dialogTitle(for: frame),
      message: message,
      preferredStyle: .alert
    )
    alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in
      completion.resolve(())
    })
    present(alert, orResolve: { completion.resolve(()) })
  }

  /// Shows `window.confirm(message)` as a native alert with Cancel/OK, so a
  /// destructive button guarded by `confirm()` no longer gets a silent `false`.
  func webView(
    _ webView: WKWebView,
    runJavaScriptConfirmPanelWithMessage message: String,
    initiatedByFrame frame: WKFrameInfo,
    completionHandler: @escaping (Bool) -> Void
  ) {
    let completion = JavaScriptDialogCompletion(completionHandler)
    let alert = UIAlertController(
      title: Self.dialogTitle(for: frame),
      message: message,
      preferredStyle: .alert
    )
    alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in
      completion.resolve(false)
    })
    alert.addAction(UIAlertAction(title: "OK", style: .default) { _ in
      completion.resolve(true)
    })
    present(alert, orResolve: { completion.resolve(false) })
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
    let completion = JavaScriptDialogCompletion(completionHandler)
    let alert = UIAlertController(
      title: Self.dialogTitle(for: frame),
      message: prompt,
      preferredStyle: .alert
    )
    alert.addTextField { textField in
      textField.text = defaultText
    }
    alert.addAction(UIAlertAction(title: "Cancel", style: .cancel) { _ in
      completion.resolve(nil)
    })
    alert.addAction(UIAlertAction(title: "OK", style: .default) { [weak alert] _ in
      completion.resolve(alert?.textFields?.first?.text)
    })
    present(alert, orResolve: { completion.resolve(nil) })
  }

  /// The origin to show as the dialog title: the frame's host, or a generic
  /// label when the frame has no URL yet (e.g. `about:blank`).
  private static func dialogTitle(for frame: WKFrameInfo) -> String {
    frame.request.url?.host ?? "Page"
  }

  /// Presents `alert`, resolving the JS dialog completion with its safe default
  /// when no controller can present it.
  ///
  /// WebKit raises an uncatchable `NSInternalInconsistencyException` if a JS
  /// dialog's completion handler is never called, so every path — including
  /// "the web view is not in a window" — must resolve it exactly once.
  private func present(_ alert: UIAlertController, orResolve fallback: () -> Void) {
    guard let presenter = topmostViewController() else {
      fallback()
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

/// Wraps a WebKit JavaScript-dialog completion handler so it can be invoked at
/// most once: WebKit throws an uncatchable `NSInternalInconsistencyException`
/// when a handler is called twice, and equally when it is never called.
private final class JavaScriptDialogCompletion<Value> {
  private var handler: ((Value) -> Void)?

  init(_ handler: @escaping (Value) -> Void) {
    self.handler = handler
  }

  /// Runs the wrapped handler, ignoring any later call.
  func resolve(_ value: Value) {
    guard let handler = handler else { return }
    self.handler = nil
    handler(value)
  }
}
