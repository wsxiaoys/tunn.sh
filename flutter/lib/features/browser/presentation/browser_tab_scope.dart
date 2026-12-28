import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/browser_view_pool.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';

/// Explicit tab-collection contract consumed by `BrowserPage` and its widgets.
///
/// Implemented both by the root Room/Inbox [BrowserTabState] and by each
/// node-scoped floating view returned from
/// `BrowserTabState.scopedForFloatingNode`, without leaking root-only
/// persistence or floating-store management APIs onto scoped views.
abstract class BrowserTabScope extends ChangeNotifier {
  final ValueNotifier<double> _idleProgress = ValueNotifier<double>(0);
  final ValueNotifier<bool> _standalone = ValueNotifier<bool>(false);

  /// The global keep-alive pool for pooled native WebViews, if wired.
  BrowserViewPool? get browserViews;

  /// Open tabs in this scope, in order.
  List<BrowserTab> get tabs;

  /// The index of the active tab into [tabs], always in range.
  int get activeIndex;

  /// The active tab in this scope, or null when no tab is open.
  BrowserTab? get activeTab;

  /// How many tabs are open in this scope.
  int get tabCount => tabs.length;

  /// Whether at least one tab is open in this scope.
  bool get hasTabs => tabs.isNotEmpty;

  /// Returns the open tab with [id] in this scope, or null if absent.
  BrowserTab? tabById(String id) {
    for (final tab in tabs) {
      if (tab.id == id) {
        return tab;
      }
    }
    return null;
  }

  /// Whether the active tab is in fullscreen (standalone) mode. False when no
  /// tab is open. Backs the page hiding the browser header.
  bool get activeStandalone => activeTab?.standalone ?? false;

  /// Emits `activeStandalone && hasPage`, so the page's outer `Scaffold` can
  /// rebuild only when fullscreen visibility actually changes.
  ValueListenable<bool> get standaloneListenable => _standalone;

  /// Updates [standaloneListenable] from the current active tab state.
  @protected
  void syncStandaloneNotifier() {
    _standalone.value = activeStandalone && hasPage;
  }

  /// Enters or leaves the active tab's fullscreen (standalone) mode. A no-op
  /// with no tab open.
  void setStandalone(bool value) => activeTab?.setStandalone(value);

  /// Whether Comment mode is enabled on the active tab. False when no tab is
  /// open.
  bool get activeCommentMode => activeTab?.commentModeEnabled ?? false;

  /// Enables or disables Comment mode on the active tab. A no-op with no tab
  /// open.
  void setCommentMode(bool value) => activeTab?.setCommentModeEnabled(value);

  /// The active tab's URL, or `""` when no tab is open.
  String get url => activeTab?.url ?? '';

  /// The active tab's title, or `""`.
  String get title => activeTab?.title ?? '';

  bool get canGoBack => activeTab?.canGoBack ?? false;

  bool get canGoForward => activeTab?.canGoForward ?? false;

  bool get isLoading => activeTab?.isLoading ?? false;

  /// The active tab's load progress, 0..1.
  double get progress => activeTab?.progress ?? 0;

  /// The active tab's load progress on its own notifier, so a progress tick
  /// updates only the AppBar's progress strip. Falls back to a constant zero
  /// while no tab is open.
  ValueListenable<double> get progressListenable =>
      activeTab?.progressListenable ?? _idleProgress;

  /// The active tab's last load failure, or null.
  BrowserLoadError? get lastError => activeTab?.lastError;

  /// Whether the active tab has a page to show.
  bool get hasPage => activeTab?.hasPage ?? false;

  /// The active tab's native controller, when it has one.
  NativeBrowserController? get nativeController => activeTab?.nativeController;

  /// Whether the active tab's web view reports the browser chrome should
  /// collapse (the user scrolled down). False when no tab is open.
  bool get chromeCollapsed => activeTab?.chromeCollapsed ?? false;

  /// Expands the active tab's chrome again, e.g. when the page forces the bars
  /// back on a tab switch or a tap on the reveal strip.
  void expandChrome() => activeTab?.expandChrome();

  /// The active tab's page-zoom factor, or 1.0 when no tab is open.
  double get pageZoom => activeTab?.pageZoom ?? BrowserTab.defaultPageZoom;

  /// Whether the active tab can zoom in further. False with no tab open.
  bool get canZoomIn => activeTab?.canZoomIn ?? false;

  /// Whether the active tab can zoom out further. False with no tab open.
  bool get canZoomOut => activeTab?.canZoomOut ?? false;

  /// Sets the active tab's page zoom. A no-op with no tab open.
  Future<void> setPageZoom(double zoom) =>
      activeTab?.setPageZoom(zoom) ?? Future<void>.value();

  /// Steps the active tab's zoom up. A no-op with no tab open.
  Future<void> zoomIn() => activeTab?.zoomIn() ?? Future<void>.value();

  /// Steps the active tab's zoom down. A no-op with no tab open.
  Future<void> zoomOut() => activeTab?.zoomOut() ?? Future<void>.value();

  /// Returns the active tab to 100% zoom. A no-op with no tab open.
  Future<void> resetZoom() => activeTab?.resetZoom() ?? Future<void>.value();

  /// Finds [query] in the active tab's page. A no-op returning
  /// [BrowserFindResult.none] with no tab open.
  Future<BrowserFindResult> findInPage(String query, {bool forward = true}) =>
      activeTab?.findInPage(query, forward: forward) ??
      Future<BrowserFindResult>.value(BrowserFindResult.none);

  /// Removes the active tab's find-in-page highlights.
  Future<void> clearFindInPage() =>
      activeTab?.clearFindInPage() ?? Future<void>.value();

  /// Reloads the active tab. A no-op with no tab open.
  Future<void> reload() => activeTab?.reload() ?? Future<void>.value();

  /// Clears every site's cookies, cache, and local storage.
  Future<void> clearSiteData() =>
      activeTab?.clearSiteData() ?? Future<void>.value();

  /// Explicit user Host-rewrite overrides (`"<host>:<port>" -> bool`),
  /// ordered from oldest to most recently updated.
  Map<String, bool> get rewriteHostOverrides;

  /// Sorted map of all known `<host>:<port>` Host-rewrite origins (explicit
  /// overrides plus active loopback dev-server defaults) to their current
  /// enabled state.
  Map<String, bool> get rewriteHostOrigins;

  /// Sorted list of `<host>:<port>` origins that currently rewrite `Host` to
  /// `localhost`.
  List<String> get effectiveRewriteHostOrigins;

  /// Whether "Rewrite Host to localhost" is enabled for [url]'s origin.
  bool rewriteHostEnabledForUrl(String url);

  /// Registers [url]'s origin as an active loopback dev-server origin
  /// (defaulting Host rewriting ON unless an explicit override exists).
  bool registerDefaultRewriteOrigin(String url);

  /// Records an explicit Host-rewrite override for [url]'s origin. Returns
  /// `null` when [url] is not a supported `http://*.tunn` URL.
  bool? setRewriteHostForUrl(String url, bool enabled);

  /// Whether the active page currently has Host rewriting enabled.
  bool get activeRewriteHost => hasPage && rewriteHostEnabledForUrl(url);

  /// Flips the Host-rewrite flag for the active page's origin. Returns `null`
  /// if the active URL is not a supported `http://*.tunn` URL.
  bool? toggleRewriteHostForActivePage() {
    if (!hasPage) {
      return null;
    }
    return setRewriteHostForUrl(url, !rewriteHostEnabledForUrl(url));
  }

  /// Opens a new tab in this scope.
  BrowserTab newTab({
    String? url,
    bool activate = true,
    String? bookmarkUrl,
    bool commentModeEnabled = false,
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
  });

  /// Makes the tab with [id] active in this scope.
  void switchTab(String id);

  /// Moves the active tab [delta] positions within this scope.
  bool switchAdjacentTab(int delta);

  /// Closes the tab with [id] in this scope.
  Future<void> closeTab(String id);

  /// Closes every tab in this scope.
  Future<void> closeAllTabs();

  @override
  void dispose() {
    _idleProgress.dispose();
    _standalone.dispose();
    super.dispose();
  }
}
