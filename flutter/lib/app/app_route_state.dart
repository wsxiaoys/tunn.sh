import 'package:flutter/widgets.dart';

/// Full-screen pushed routes managed by `AppShell`.
enum AppShellPage {
  terminal,
  browser,
  demo,
  roomInfo,
  networkDiagnostics,
  dialRecorder,
}

/// Modal sheets and confirmation dialogs managed by `AppShell`.
enum AppShellModal {
  webHubSheet,
  pairingConfirmDialog,
}

/// Single typed tracker for active pushed pages, modal overlays, route handles,
/// and floating-browser context in `AppShell`.
///
/// Replaces manual boolean flags across `app_shell*.dart` so visibility guards
/// (`isRootVisible`, `isTerminalTopmost`, `isTerminalRouteActive`) stay
/// consistent automatically when new routes are added.
class AppRouteState {
  final Set<AppShellPage> _openPages = <AppShellPage>{};
  final Set<AppShellModal> _openModals = <AppShellModal>{};
  final Map<AppShellPage, Route<void>> _pageRoutes =
      <AppShellPage, Route<void>>{};
  String? _activeFloatingBrowserNodeId;

  /// Whether [page] is currently pushed onto the shell navigator.
  bool isPageOpen(AppShellPage page) => _openPages.contains(page);

  /// Whether [modal] is currently presented.
  bool isModalOpen(AppShellModal modal) => _openModals.contains(modal);

  /// The tracked Navigator [Route] for [page], if attached.
  Route<void>? routeFor(AppShellPage page) => _pageRoutes[page];

  /// The terminal node ID associated with the currently open floating Browser
  /// route, or `null` when Browser is closed or opened as a room-wide tab.
  String? get activeFloatingBrowserNodeId => _activeFloatingBrowserNodeId;

  /// True when no full-screen pushed page is covering the root Room/Inbox tabs.
  bool get isRootVisible => _openPages.isEmpty;

  /// True when the Terminal route is open and no other pushed page (Browser,
  /// RoomInfo, NetworkDiagnostics, DialRecorder, Demo) is covering it.
  bool get isTerminalTopmost =>
      _openPages.length == 1 && _openPages.contains(AppShellPage.terminal);

  /// True when the Terminal route is open and currently active on its
  /// [Navigator].
  bool get isTerminalRouteActive {
    final route = _pageRoutes[AppShellPage.terminal];
    return isPageOpen(AppShellPage.terminal) && route != null && route.isActive;
  }

  /// Marks [page] open, returning `false` if it is already open.
  bool enterPage(AppShellPage page, {String? floatingBrowserNodeId}) {
    if (!_openPages.add(page)) {
      return false;
    }
    if (page == AppShellPage.browser) {
      _activeFloatingBrowserNodeId = floatingBrowserNodeId;
    }
    return true;
  }

  /// Associates a pushed [route] with [page].
  void attachRoute(AppShellPage page, Route<void> route) {
    _pageRoutes[page] = route;
  }

  /// Marks [page] closed and clears its tracked route handle (when matching
  /// [route] or when [route] is omitted) and floating browser node ID.
  void exitPage(
    AppShellPage page, {
    Route<void>? route,
    String? floatingBrowserNodeId,
  }) {
    _openPages.remove(page);
    if (route == null || identical(_pageRoutes[page], route)) {
      _pageRoutes.remove(page);
    }
    if (page == AppShellPage.browser &&
        (floatingBrowserNodeId == null ||
            _activeFloatingBrowserNodeId == floatingBrowserNodeId)) {
      _activeFloatingBrowserNodeId = null;
    }
  }

  /// Runs [action] guarded against re-entrant pushes of [page], guaranteeing
  /// cleanup in a `finally` block. Returns `true` if [action] ran, or `false`
  /// if [page] was already open.
  Future<bool> runPage(
    AppShellPage page,
    Future<void> Function() action, {
    String? floatingBrowserNodeId,
  }) async {
    if (!enterPage(page, floatingBrowserNodeId: floatingBrowserNodeId)) {
      return false;
    }
    try {
      await action();
    } finally {
      exitPage(page, floatingBrowserNodeId: floatingBrowserNodeId);
    }
    return true;
  }

  /// Runs [action] guarded against re-entrant presentation of [modal],
  /// guaranteeing cleanup in a `finally` block. Returns `true` if [action]
  /// ran, or `false` if [modal] was already open.
  Future<bool> runModal(
    AppShellModal modal,
    Future<void> Function() action,
  ) async {
    if (!_openModals.add(modal)) {
      return false;
    }
    try {
      await action();
    } finally {
      _openModals.remove(modal);
    }
    return true;
  }
}
