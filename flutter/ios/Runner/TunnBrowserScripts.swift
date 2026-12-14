import WebKit

/// Injected JavaScript snippets and result parsers used by
/// `TunnBrowserPlatformView` (find-in-page and favicon probing).
enum TunnBrowserScripts {
  /// The probe's result when it is an inlined `data:image/` URI, else nil (so an
  /// `NSNull` from a JS `null` never reaches the Pigeon codec).
  static func faviconDataUrl(_ value: Any?) -> String? {
    guard let value = value as? String, value.hasPrefix("data:image/") else {
      return nil
    }
    return value
  }

  /// The self-contained find-in-page helper. It is idempotent: the first call
  /// installs `window.__tunnFind` and later calls reuse it, so the match set
  /// (and the active index) survives between the field's keystrokes. Matches are
  /// wrapped in a highlighted `<mark>`; the active one is a warmer colour and is
  /// scrolled into view.
  static let findHelperScript = """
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
  static let findClearCall = """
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
  static let faviconProbeScript = #"""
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

extension TunnBrowserPlatformView {
  /// Probes the freshly loaded page for its favicon and pushes it up as
  /// `onFavicon`. Best effort only: running the probe in the page means its
  /// `fetch` inherits the room's SOCKS5 proxy and cookies, and any failure (no
  /// icon, a fetch error, an oversized icon) simply reports `null` — the page
  /// load and its navigation are never affected. A probe that resolves after the
  /// view has navigated again is dropped.
  func probeFavicon() {
    let generation = navigationGeneration
    webView.callAsyncJavaScript(
      TunnBrowserScripts.faviconProbeScript,
      arguments: [:],
      in: nil,
      in: .page
    ) { [weak self] result in
      guard let self = self, generation == self.navigationGeneration else {
        return
      }
      switch result {
      case .success(let value):
        self.emitFavicon(TunnBrowserScripts.faviconDataUrl(value))
      case .failure:
        self.emitFavicon(nil)
      }
    }
  }
}
