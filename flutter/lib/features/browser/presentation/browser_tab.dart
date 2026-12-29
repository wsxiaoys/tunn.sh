import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';

/// One open tab in the room Browser: a web-view driver plus the address the
/// user last submitted, with a live view of the driver's navigation state.
///
/// A tab is a [ChangeNotifier] so the workspace (and the UI) can rebuild when a
/// background tab's navigation state changes; the driver stays the source of
/// truth for everything the platform reports.
class BrowserTab extends ChangeNotifier {
  BrowserTab({
    required this.id,
    required this.driver,
    String initialUrl = '',
    String? bookmarkUrl,
    this._commentModeEnabled = false,
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
  }) : _address = initialUrl,
       _bookmarkUrl = _normalizeSlot(bookmarkUrl),
       _comments = List<TerminalInlineComment>.unmodifiable(initialComments) {
    driver.navigation.addListener(_onDriverChanged);
    driver.error.addListener(_onDriverChanged);
    _newTabSubscription = driver.openNewTab.listen(_onOpenNewTab);
    _chromeSubscription = driver.chromeCollapsed.listen(_onChromeCollapsed);
  }

  /// The discrete page-zoom factors the `A-` / `A+` controls step through, from
  /// 50% to 300% (aligned with [NativeBrowserController] / iOS / Android).
  static const List<double> zoomSteps = <double>[
    0.5,
    0.75,
    0.9,
    1.0,
    1.15,
    1.25,
    1.5,
    1.75,
    2.0,
    2.5,
    3.0,
  ];

  /// The smallest page zoom the tab allows.
  static const double minPageZoom = NativeBrowserController.minPageZoom;

  /// The largest page zoom the tab allows.
  static const double maxPageZoom = NativeBrowserController.maxPageZoom;

  /// The zoom a reset returns to (the site's natural size).
  static const double defaultPageZoom = 1.0;

  /// A stable id, used as the tab's widget key (so its platform view survives
  /// switches) and by [BrowserWorkspaceController.switchTab] / [closeTab].
  final String id;

  /// The web view behind this tab.
  final BrowserWebViewDriver driver;

  StreamSubscription<String>? _newTabSubscription;
  StreamSubscription<bool>? _chromeSubscription;
  bool _disposed = false;

  /// Whether [dispose] has been called on this tab.
  bool get isDisposed => _disposed;

  /// Called with each `target="_blank"` URL this tab's web view asked to open
  /// in a new tab. Set by the owning workspace.
  void Function(String url)? onOpenNewTab;

  /// The last URL the user submitted (or a load error we retried), or the
  /// address a restored tab was seeded with. It backs the address bar before
  /// the web view reports its first navigation.
  String _address;
  String? _bookmarkUrl;
  String _title = '';

  static String? _normalizeSlot(String? url) {
    if (url == null || url.trim().isEmpty) {
      return null;
    }
    final normalized = normalizeBrowserSlotUrl(url);
    return normalized.isEmpty ? null : normalized;
  }

  /// Normalized bookmark slot URL owned by this tab, or null for an unbound
  /// temporary tab.
  String? get bookmarkUrl => _bookmarkUrl;

  /// Binds this tab to [url]'s normalized bookmark slot, or clears ownership
  /// when null/empty.
  void setBookmarkUrl(String? url) {
    if (_disposed) {
      return;
    }
    final next = _normalizeSlot(url);
    if (_bookmarkUrl == next) {
      return;
    }
    _bookmarkUrl = next;
    notifyListeners();
  }

  BrowserNavigationState? get _navigation => driver.navigation.value;

  /// The current page URL: the web view's reported URL once it has one, else the
  /// last address the user submitted. While the last navigation failed, the
  /// attempted URL is kept — a provisional failure leaves the web view reporting
  /// the *previous* page, and the address bar must not silently revert to it.
  String get url {
    final failure = lastError;
    if (failure != null && failure.url.isNotEmpty) {
      return failure.url;
    }
    final navigation = _navigation;
    if (navigation != null && navigation.url.isNotEmpty) {
      return navigation.url;
    }
    return _address;
  }

  /// The current page title, or `""` before it is known. Preserves the last
  /// reported title across native platform-view detach/reattach cycles.
  String get title {
    final navigation = _navigation;
    if (navigation != null) {
      return navigation.title;
    }
    return _title;
  }

  bool get canGoBack => _navigation?.canGoBack ?? false;

  bool get canGoForward => _navigation?.canGoForward ?? false;

  bool get isLoading => _navigation?.isLoading ?? false;

  /// The load progress, 0..1.
  double get progress => _navigation?.progress ?? 0;

  final ValueNotifier<double> _progress = ValueNotifier<double>(0);

  /// The load progress, 0..1, on its own notifier so a navigation-progress tick
  /// updates just the AppBar's progress strip instead of every listener of the
  /// workspace. `notifyListeners()` only fires on a discrete change now.
  ValueListenable<double> get progressListenable => _progress;

  Object? _lastDiscrete;
  BrowserLoadError? _lastError;

  /// The last load failure, or null when the last navigation did not fail.
  BrowserLoadError? get lastError => driver.error.value;

  /// The current page's favicon (a `data:image/` URI), or null. Read when the
  /// page is pinned, so the bookmark carries the icon.
  String? get favicon => driver.favicon.value;

  /// Whether this tab has a page to show (a submitted URL or a navigation the
  /// web view reported), as opposed to its empty new-tab state.
  bool get hasPage =>
      _address.isNotEmpty || (_navigation?.url.isNotEmpty ?? false);

  /// The `estimatedProgress` below which a still-loading document has not
  /// painted its content yet. The page shows the subtle connecting state while
  /// a fresh load is under this mark, so a cold tab never looks frozen.
  static const double connectingProgress = 0.15;

  /// Whether this tab has ever finished loading a page (a navigation state that
  /// reported a URL with `isLoading == false`). Once true, a new load paints
  /// over the page already on screen, so the connecting state is not needed.
  bool _hasRenderedContent = false;

  /// Whether the tab is waiting on a fresh document that has not painted yet:
  /// it is loading, has no failure, has never rendered a page, and its progress
  /// is still early. The page covers the otherwise blank (black) viewport with
  /// a minimal connecting state while this is true.
  bool get isConnecting {
    if (!isLoading || lastError != null || _hasRenderedContent) {
      return false;
    }
    final navigation = _navigation;
    return navigation != null &&
        navigation.url.isNotEmpty &&
        progress < connectingProgress;
  }

  /// The native web-view controller, when the driver is a real
  /// [NativeBrowserController] (i.e. not a test fake). Null means the page
  /// should render its "browsing is unavailable" placeholder instead of a
  /// platform view.
  NativeBrowserController? get nativeController {
    final d = driver;
    return d is NativeBrowserController ? d : null;
  }

  /// Navigates this tab to an already-resolved [url]. A blank URL is a no-op.
  Future<void> navigate(String url) {
    if (_disposed || url.isEmpty) {
      return Future<void>.value();
    }
    if (url != _address) {
      _title = '';
    }
    _address = url;
    notifyListeners();
    return driver.loadUrl(url);
  }

  Future<void> goBack() => driver.goBack();

  Future<void> goForward() => driver.goForward();

  Future<void> reload() => driver.reload();

  Future<void> stop() => driver.stopLoading();

  bool _chromeCollapsed = false;

  /// Whether this tab's web view reports the browser chrome should collapse
  /// (the user scrolled down in the page). Always false until the native view
  /// says otherwise; the page forces it back to false on a tab switch.
  bool get chromeCollapsed => _chromeCollapsed;

  /// Expands this tab's chrome again (used when the page forces the bars back,
  /// e.g. on a tab switch).
  void expandChrome() {
    if (_disposed || !_chromeCollapsed) {
      return;
    }
    _chromeCollapsed = false;
    notifyListeners();
  }

  bool _standalone = false;

  /// Whether this tab is in fullscreen (standalone) mode: the browser header
  /// (the address bar) is hidden so the page gets the height, while the bottom
  /// toolbar stays. Set when a bookmark with `standalone: true` opens, or by
  /// the page-actions `Fullscreen` toggle. Per-tab, so one fullscreen tab does
  /// not affect the others.
  bool get standalone => _standalone;

  /// Enters or leaves this tab's fullscreen (standalone) mode. A no-op (and no
  /// notify) when [value] already matches, so a repeated toggle is cheap.
  void setStandalone(bool value) {
    if (_disposed || _standalone == value) {
      return;
    }
    _standalone = value;
    notifyListeners();
  }

  bool _commentModeEnabled;

  /// Whether the in-terminal Comment mode overlay is enabled for this tab.
  /// Defaults to `true` for loopback dev-server links opened from TUI and
  /// `false` for non-loopback links.
  bool get commentModeEnabled => _commentModeEnabled;

  /// Toggles Comment mode for this tab while preserving any queued [comments].
  void setCommentModeEnabled(bool value) {
    if (_disposed || _commentModeEnabled == value) {
      return;
    }
    _commentModeEnabled = value;
    notifyListeners();
  }

  List<TerminalInlineComment> _comments;

  /// Queued inline comments anchored to this tab's web page, preserved across
  /// tab switches, Comment mode toggles, and floating/restoring.
  List<TerminalInlineComment> get comments => _comments;

  /// Number of queued inline comments for this tab.
  int get commentCount => _comments.length;

  /// Replaces the queued inline comments for this tab and notifies listeners
  /// when the list changed.
  void setComments(List<TerminalInlineComment> comments) {
    if (_disposed) {
      return;
    }
    final next = List<TerminalInlineComment>.unmodifiable(comments);
    if (listEquals(_comments, next)) {
      return;
    }
    _comments = next;
    notifyListeners();
  }

  double _pageZoom = defaultPageZoom;

  /// This tab's page-zoom factor (1.0 is the site's natural size). Per-tab, so
  /// zooming one tab leaves the others alone.
  double get pageZoom => _pageZoom;

  /// Whether the tab can zoom in further.
  bool get canZoomIn => _pageZoom < maxPageZoom;

  /// Whether the tab can zoom out further.
  bool get canZoomOut => _pageZoom > minPageZoom;

  /// Highlights [query] in this tab's page and reports the active match and the
  /// total. See [BrowserWebViewDriver.findInPage].
  Future<BrowserFindResult> findInPage(String query, {bool forward = true}) =>
      driver.findInPage(query, forward: forward);

  /// Removes this tab's find-in-page highlights.
  Future<void> clearFindInPage() => driver.clearFindInPage();

  /// Sets this tab's page zoom, clamping to [minPageZoom]..[maxPageZoom]. Flips
  /// the value (and notifies, so the menu reflects it at once) before the web
  /// view applies it. A no-op when the clamped zoom already matches.
  Future<void> setPageZoom(double zoom) {
    if (_disposed) {
      return Future<void>.value();
    }
    final clamped = zoom.clamp(minPageZoom, maxPageZoom);
    if (_pageZoom == clamped) {
      return Future<void>.value();
    }
    _pageZoom = clamped;
    notifyListeners();
    return driver.setPageZoom(clamped);
  }

  /// Steps this tab's zoom up to the next factor. A no-op at the maximum.
  Future<void> zoomIn() {
    for (final step in zoomSteps) {
      if (step > _pageZoom) {
        return setPageZoom(step);
      }
    }
    return Future<void>.value();
  }

  /// Steps this tab's zoom down to the previous factor. A no-op at the minimum.
  Future<void> zoomOut() {
    for (final step in zoomSteps.reversed) {
      if (step < _pageZoom) {
        return setPageZoom(step);
      }
    }
    return Future<void>.value();
  }

  /// Returns this tab to the site's natural zoom (100%).
  Future<void> resetZoom() => setPageZoom(defaultPageZoom);

  /// Clears every site's cookies, cache, and local storage.
  Future<void> clearSiteData() => driver.clearSiteData();

  /// Captures the visible web view viewport as PNG bytes, or null when
  /// unattached or capture failed.
  Future<Uint8List?> takeSnapshot() => driver.takeSnapshot();

  /// Re-points this tab's web view at [endpoint], after a foreground resume
  /// re-bound the room proxy's loopback listener on a new port.
  Future<void> updateProxy(TunnSocksEndpoint endpoint) => driver.updateProxy(
    host: endpoint.host,
    port: endpoint.port,
  );

  /// Clears this tab's SOCKS5 proxy configuration so traffic flows directly
  /// through the OS network stack (used when System VPN mode is active).
  Future<void> clearProxy() => driver.updateProxy(host: '', port: 0);

  /// Clears the last load error and re-navigates to the failed URL (or the
  /// current one), so the Retry button recovers a transient failure.
  Future<void> retry() {
    if (_disposed) {
      return Future<void>.value();
    }
    final failure = lastError;
    driver.clearError();
    final target = (failure != null && failure.url.isNotEmpty)
        ? failure.url
        : url;
    if (target.isEmpty) {
      notifyListeners();
      return Future<void>.value();
    }
    _address = target;
    notifyListeners();
    return driver.loadUrl(target);
  }

  void _onDriverChanged() {
    if (_disposed) {
      return;
    }
    final navigation = _navigation;
    final error = driver.error.value;
    if (navigation != null && navigation.url.isNotEmpty) {
      if (error == null) {
        // Keep the fallback address/title in sync with live in-page navigations
        // so reattaching a pooled native view never flashes an older URL/title.
        _address = navigation.url;
        if (navigation.title.isNotEmpty) {
          _title = navigation.title;
        }
      }
      if (!navigation.isLoading) {
        // The document finished: keep the connecting state off from now on.
        _hasRenderedContent = true;
      }
    }
    // A navigation tick carries `estimatedProgress`, which changes far more
    // often than anything the page draws: publish it on its own notifier and
    // notify the listeners only when a discrete value moved, or every tick
    // rebuilds the whole page.
    _progress.value = progress;
    final discrete = navigation == null
        ? null
        : (
            navigation.url,
            navigation.title,
            navigation.canGoBack,
            navigation.canGoForward,
            navigation.isLoading,
            // Included so crossing `connectingProgress` still notifies: the body
            // swaps its connecting overlay at that threshold.
            isConnecting,
          );
    if (discrete == _lastDiscrete && error == _lastError) {
      return;
    }
    _lastDiscrete = discrete;
    _lastError = error;
    notifyListeners();
  }

  void _onOpenNewTab(String url) {
    if (_disposed) {
      return;
    }
    onOpenNewTab?.call(url);
  }

  void _onChromeCollapsed(bool collapsed) {
    if (_disposed || _chromeCollapsed == collapsed) {
      return;
    }
    _chromeCollapsed = collapsed;
    notifyListeners();
  }

  @override
  void dispose() {
    if (_disposed) {
      return;
    }
    _disposed = true;
    onOpenNewTab = null;
    unawaited(_newTabSubscription?.cancel());
    _newTabSubscription = null;
    unawaited(_chromeSubscription?.cancel());
    _chromeSubscription = null;
    driver.navigation.removeListener(_onDriverChanged);
    driver.error.removeListener(_onDriverChanged);
    _progress.dispose();
    nativeController?.dispose();
    super.dispose();
  }
}
