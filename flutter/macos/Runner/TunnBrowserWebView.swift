import Cocoa
import FlutterMacOS
import Network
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
    let registrar = registry.registrar(forPlugin: "TunnBrowserWebView")
    registrar.register(
      TunnBrowserViewFactory(messenger: registrar.messenger),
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

  func create(withViewIdentifier viewId: Int64, arguments args: Any?) -> NSView {
    TunnBrowserPlatformView(
      frame: .zero,
      viewId: viewId,
      arguments: args,
      messenger: messenger
    )
  }

  func createArgsCodec() -> (FlutterMessageCodec & NSObjectProtocol)? {
    FlutterStandardMessageCodec.sharedInstance()
  }
}

/// Owns one `WKWebView` (hosted as a subview so this `NSView` stays the object
/// the engine retains) and the method channel that drives it.
final class TunnBrowserPlatformView: NSView {
  init(
    frame: NSRect,
    viewId: Int64,
    arguments: Any?,
    messenger: FlutterBinaryMessenger
  ) {
    let params = arguments as? [String: Any] ?? [:]

    let configuration = WKWebViewConfiguration()
    // The default data store keeps cookies and logins on internal dev apps
    // across visits; route its requests through the room's SOCKS5 proxy. The
    // proxy is only configurable from macOS 14 (the deployment target).
    let store = WKWebsiteDataStore.default()
    if let proxy = Self.socksProxy(from: params) {
      store.proxyConfigurations = [proxy]
    }
    configuration.websiteDataStore = store

    webView = WKWebView(frame: frame, configuration: configuration)
    dataStore = store
    channel = FlutterMethodChannel(
      name: "sh.tunn/browser_webview_\(viewId)",
      binaryMessenger: messenger
    )

    super.init(frame: frame)

    webView.autoresizingMask = [.width, .height]
    addSubview(webView)
    webView.navigationDelegate = self
    webView.uiDelegate = self
    observeNavigation()

    channel.setMethodCallHandler { [weak self] call, result in
      self?.handle(call, result: result)
    }

    if let initialUrl = params["initialUrl"] as? String,
      let url = URL(string: initialUrl)
    {
      webView.load(URLRequest(url: url))
    }
  }

  @available(*, unavailable)
  required init?(coder: NSCoder) {
    fatalError("TunnBrowserPlatformView is created programmatically")
  }

  private let webView: WKWebView
  private let channel: FlutterMethodChannel

  /// The data store the web view was built with. WebKit reads
  /// `proxyConfigurations` from it when a load starts, so re-pointing it here
  /// (rather than on `webView.configuration`, which is a copy) is what makes a
  /// changed loopback port take effect on the next navigation.
  private let dataStore: WKWebsiteDataStore
  private var observations: [NSKeyValueObservation] = []

  /// Bumped on every new navigation, so a favicon probe that resolves against a
  /// page the view has since navigated away from is dropped instead of
  /// reporting a stale icon.
  private var navigationGeneration = 0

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

  /// Pushes the current page's favicon up to Dart as `onFavicon`
  /// (`{"iconDataUrl": String}`), or null (`nil` arguments) when the page has
  /// no usable icon.
  private func emitFavicon(_ iconDataUrl: String?) {
    channel.invokeMethod(
      "onFavicon",
      arguments: iconDataUrl.map { ["iconDataUrl": $0] }
    )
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
  /// `NSNull` from a JS `null` never reaches the standard message codec).
  private static func faviconDataUrl(_ value: Any?) -> String? {
    guard let value = value as? String, value.hasPrefix("data:image/") else {
      return nil
    }
    return value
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
    emitNavigationState()
    // The document is ready: probe it for its favicon.
    probeFavicon()
  }

  func webView(
    _ webView: WKWebView,
    didFailProvisionalNavigation navigation: WKNavigation!,
    withError error: Error
  ) {
    emitLoadError(url: webView.url?.absoluteString ?? "", error: error)
  }

  func webView(
    _ webView: WKWebView,
    didFail navigation: WKNavigation!,
    withError error: Error
  ) {
    emitLoadError(url: webView.url?.absoluteString ?? "", error: error)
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
}
