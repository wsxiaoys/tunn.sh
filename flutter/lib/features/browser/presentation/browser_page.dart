import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/image_markup/image_markup_page.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_address_suggestions.dart';
import 'package:tunn_app/features/browser/presentation/browser_comment_js.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/browser/presentation/browser_surface_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_comment_overlay.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_body.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_chrome.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_state_views.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_tab_switcher_sheet.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_toolbar.dart';
import 'package:tunn_app/features/browser/presentation/widgets/network_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/core/presentation/inline_comments/inline_comments_controller.dart';
import 'package:tunn_app/core/presentation/inline_comments/inline_comments_widgets.dart';

export 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart'
    show BrowserPortSheet, defaultBrowserPorts, showBrowserPortSheet;
export 'package:tunn_app/features/browser/presentation/widgets/browser_tab_switcher_sheet.dart'
    show TabSwitcherSheet;

part 'browser_page_actions.dart';
part 'browser_page_comments.dart';

/// The room-wide Browser: an editable address bar with submit-on-Enter, a thin
/// progress line, bookmark star, room-node `.tunn` quick launcher, error
/// overlay with Retry, in-browser Start Page (`BrowserStartPageView`), and one
/// native `WKWebView` per open tab routed through the room's SOCKS5 proxy.
///
/// The bottom toolbar adapts cleanly across three symmetrical 5-button modes:
/// - **Bookmark tab**: `[Back, Forward, Home (bookmark home URL), Reload/Stop, More]`
///   (defaults to fullscreen app mode; `••• -> Back to Web` or system back
///   exits to `WebHubPage`).
/// - **Web tab**: `[Back, Forward, + New tab (in-browser Start Page), Tabs, More]`
///   (horizontal swipe switches among temporary tabs).
/// - **TUI preview**: `[Back, Forward, Minimize to float, Comment mode, More]`
///   (never escapes to `WebHubPage`; system back returns to `TerminalPage`).
///
/// Every tab's view stays mounted (in an [IndexedStack]) so switching tabs — or
/// leaving the page and coming back — never recreates the `WKWebView`s. The
/// tabs themselves live in the [BrowserWorkspaceController] owned by the room
/// shell, so they survive this page being popped.
class BrowserPage extends StatefulWidget {
  const BrowserPage({
    required this.workspace,
    required this.palette,
    this.initialUrl,
    this.quickPorts = defaultBrowserPorts,
    this.onExitToHub,
    this.onLastTabClosed,
    this.onFloatToTerminal,
    this.enableCommentMode = false,
    this.onSendComments,
    this.onCaptureScreenshot,
    this.disposeWorkspace = false,
    this.tabBodyBuilder,
    super.key,
  });

  static const Key screenshotCommentButtonKey = Key(
    'browser_comment_screenshot',
  );
  static const Key elementPickerButtonKey = Key(
    'browser_comment_element_picker',
  );
  static const Key elementPickerHintKey = Key(
    'browser_comment_element_picker_hint',
  );
  static const Key addCommentButtonKey = Key('browser_comment_add');
  static const Key commentsTrayTriggerKey = Key(
    'browser_comments_tray_trigger',
  );
  static const Key commentsTrayKey = Key('browser_comments_tray');
  static const Key commentsSummaryFieldKey = Key('browser_comments_summary');
  static const Key sendCommentsButtonKey = Key('browser_comments_send');
  static const Key inlineCommentPopoverKey = Key(
    'browser_inline_comment_popover',
  );
  static const Key inlineCommentInputKey = Key(
    'browser_inline_comment_input',
  );
  static const Key inlineCommentSubmitKey = Key(
    'browser_inline_comment_submit',
  );

  static Key commentRemoveKeyFor(String id) =>
      Key('browser_comment_remove_$id');

  static Key commentEditKeyFor(String id) => Key('browser_comment_edit_$id');

  /// The tabs, recents, and proxy lifecycle, owned by the room shell.
  final BrowserWorkspaceController workspace;

  /// The active palette, so the backdrop matches the rest of the app.
  final AppPalette palette;

  /// A URL to open as soon as the page appears, or null.
  final String? initialUrl;

  /// The one-tap ports offered in the node launcher.
  final List<int> quickPorts;

  /// Returns to the Room tab's inline Web section. When [focusAddress] is true
  /// (e.g. from `Tabs -> New tab`), the inline address bar focuses on return.
  final void Function({bool focusAddress})? onExitToHub;

  /// Called when the user closes the last open tab while this page is active.
  /// When omitted, closing the last tab falls back to [onExitToHub] (or pops
  /// this route if [onExitToHub] is also null).
  final VoidCallback? onLastTabClosed;

  /// Minimizes the current page into the terminal's floating dock. Null when
  /// opened outside a terminal session, hiding the float control.
  final VoidCallback? onFloatToTerminal;

  /// Whether the toggleable Comment mode is available in the `•••` sheet and
  /// body overlay. Automatically enabled whenever [onSendComments] is wired.
  final bool enableCommentMode;

  /// Sends queued inline comments on [tab] to the active terminal agent.
  /// Returns `true` when delivery succeeded so the tab's queue clears, or
  /// `false` to preserve queued comments on failure.
  final FutureOr<bool> Function(
    BrowserTab tab,
    List<TerminalInlineComment> comments, {
    String? summary,
  })?
  onSendComments;

  /// Optional screenshot capture override for deterministic tests; defaults to
  /// calling `tab.takeSnapshot()`.
  final Future<Uint8List?> Function(BrowserTab tab)? onCaptureScreenshot;

  /// Whether this page owns [workspace] (e.g. a per-route scoped view) and
  /// should dispose it once the page unmounts.
  final bool disposeWorkspace;

  /// Optional custom body builder for rendering a tab (used in widget tests /
  /// visual mocks when no platform WebView is mounted).
  final Widget Function(BuildContext context, BrowserTab tab)? tabBodyBuilder;

  @override
  State<BrowserPage> createState() => _BrowserPageState();
}

class _BrowserPageState extends State<BrowserPage>
    with SingleTickerProviderStateMixin {
  // Seeded from the active tab's address so re-opening the Browser with a tab
  // already loaded shows its URL before the web view reports a navigation. The
  // seed is the clean, scheme-stripped display form: the bar only shows the raw
  // URL while it is focused for editing.
  late final TextEditingController _addressController = TextEditingController(
    text: formatBrowserDisplayUrl(widget.workspace.url),
  );
  final FocusNode _addressFocus = FocusNode();

  /// Whether the user has typed (or cleared) in the address bar since it gained
  /// focus. While it is false the suggestions filter on an empty query, so the
  /// instant focus on an active page lists the top Bookmarks and Online Nodes
  /// rather than filtering against the page's own URL.
  bool _addressEditedSinceFocus = false;

  /// Whether the address bar is in its editable form. The blurred bar is a
  /// read-only display (a `TextField` in an app bar would clip the URL mid-glyph
  /// and cannot ellipsize), so the editable field is swapped in only while this
  /// is true — which the page drives, because the field's `FocusNode` is not
  /// attached while the display is showing.
  bool _addressEditing = false;

  bool _initialHandled = false;

  /// Whether the inline find-in-page bar is showing, and which tab it belongs
  /// to (so its highlights are cleared on that tab even after a switch).
  bool _findVisible = false;
  BrowserTab? _findTab;
  int _findGeneration = 0;

  /// The find bar's query field and its result (the `active/total` counter).
  final TextEditingController _findController = TextEditingController();
  final FocusNode _findFocus = FocusNode();
  BrowserFindResult _findResult = BrowserFindResult.none;

  /// The tabs whose `NativeBrowserView` has been mounted. A restored tab's view
  /// is built only once the tab is actually shown, so background tabs do not
  /// spin up an idle `WKWebView`. Once mounted, a tab stays mounted across
  /// switches (the M1 keep-alive behavior).
  final Set<String> _mountedTabIds = <String>{};

  /// Tab ids currently marked visible in `workspace.tabState.browserViews` by this
  /// mounted [BrowserPage], so `dispose()` marks them hidden (parked) once
  /// the page closes.
  final Set<String> _visiblePoolTabIds = <String>{};

  /// Per-tab inline comment controller (scoped by `tab.id`).
  late final TerminalInlineCommentsController _commentsController =
      TerminalInlineCommentsController();
  BrowserTab? _commentTab;
  String _commentTabUrl = '';
  bool _elementPickerActive = false;
  BrowserTab? _elementPickerTab;
  Timer? _elementPickerTimer;
  bool _pollingPickedElement = false;

  /// Drives the Safari-style collapse of the top AppBar and the bottom toolbar,
  /// from 1.0 (fully expanded) to 0.0 (fully collapsed).
  late final AnimationController _chromeController = AnimationController(
    vsync: this,
    duration: const Duration(milliseconds: 180),
    value: 1.0,
  );

  /// Whether the chrome is currently collapsed, so the body can show the
  /// tap-to-expand strip. Mirrors the animation's target, not its exact value.
  bool _chromeCollapsed = false;

  /// The tab the last collapse decision was made for, so a tab switch can force
  /// the chrome back open.
  BrowserTab? _chromeTab;

  /// Whether this page has ever observed at least one open tab, so closing the
  /// last tab automatically returns to the Browser Hub while directly mounting
  /// an empty page in tests does not immediately pop.
  bool _hadTabs = false;

  /// Guards against duplicate calls to [_exitToHub] while popping back to the
  /// Browser Hub.
  bool _exitingToHub = false;

  /// Drops the ids of tabs that are no longer open and marks the active tab as
  /// mounted once it has a page.
  void _syncMountedTabs(BrowserWorkspaceController workspace) {
    if (workspace.status != BrowserProxyStatus.ready) {
      return;
    }
    final tabs = workspace.tabs;
    if (tabs.isEmpty) {
      _mountedTabIds.clear();
      _visiblePoolTabIds.clear();
      return;
    }
    final open = <String>{for (final tab in tabs) tab.id};
    _mountedTabIds.removeWhere((id) => !open.contains(id));
    _visiblePoolTabIds.removeWhere((id) => !open.contains(id));
    // Mount a tab's web view only once the tab is actually shown: a restored
    // background tab is a zero-cost placeholder until the user switches to
    // it, so no `WKWebView` is created for it at startup.
    final active = workspace.activeTab!;
    if (active.hasPage) {
      final wasAlreadyMounted = _mountedTabIds.contains(active.id);
      _mountedTabIds.add(active.id);
      if (_visiblePoolTabIds.add(active.id)) {
        final pool = workspace.tabState.browserViews;
        final wasDead = pool?.takeViewDead(active.id) ?? false;
        pool?.markVisible(active.id);
        final native = active.nativeController;
        if (wasDead && native != null && !wasAlreadyMounted) {
          // A fresh NativeBrowserView(initialUrl: active.url) is mounting right
          // now, so native `.recreateFromDead` will already restore
          // interactionState or load `initialUrl`. Drop any identical queued
          // post-attach load to avoid a redundant reload.
          if (native.pendingLoadUrl == active.url) {
            native.clearPendingLoadUrl();
          }
        }
        final canReloadInPlace =
            native == null || (wasAlreadyMounted && native.viewId != null);
        if (wasDead && active.url.isNotEmpty && canReloadInPlace) {
          final targetUrl = active.url;
          WidgetsBinding.instance.addPostFrameCallback((_) {
            if (!mounted ||
                widget.workspace.isDisposed ||
                widget.workspace.tabById(active.id) == null) {
              return;
            }
            if (active.url.isNotEmpty) {
              unawaited(active.navigate(targetUrl));
            }
          });
        }
      }
    }
  }

  @override
  void initState() {
    super.initState();
    _hadTabs = widget.workspace.hasTabs;
    _commentTab = widget.workspace.activeTab;
    _commentTabUrl = _commentTab?.url ?? '';
    if (_commentTab != null) {
      _hydrateCommentsForTab(_commentTab!);
    }
    widget.workspace.proxyState.addListener(_onProxyChanged);
    widget.workspace.tabState.addListener(_onTabsChanged);
    _addressFocus.addListener(_onAddressFocusChanged);
    _addressController.addListener(_onAddressTextChanged);
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted) return;
      _openInitialTarget();
    });
  }

  /// Detaches native channels and parks visible pooled views for mounted tabs
  /// on [workspace], then clears local tab-mount tracking.
  void _detachAndParkMountedTabs(BrowserWorkspaceController workspace) {
    if (!workspace.isDisposed) {
      for (final id in _mountedTabIds) {
        workspace.tabById(id)?.nativeController?.detachChannel();
      }
      final pool = workspace.tabState.browserViews;
      if (pool != null) {
        for (final id in _visiblePoolTabIds) {
          if (workspace.tabById(id) != null) {
            unawaited(pool.markHidden(id));
          }
        }
      }
    }
    _mountedTabIds.clear();
    _visiblePoolTabIds.clear();
  }

  @override
  void didUpdateWidget(covariant BrowserPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.workspace != widget.workspace) {
      oldWidget.workspace.proxyState.removeListener(_onProxyChanged);
      oldWidget.workspace.tabState.removeListener(_onTabsChanged);
      widget.workspace.proxyState.addListener(_onProxyChanged);
      widget.workspace.tabState.addListener(_onTabsChanged);
      _detachAndParkMountedTabs(oldWidget.workspace);
      _disableElementPicker(notify: false);
      _commentsController.dismissTransientUi(notify: false);
      _commentsController.clearScopes();
      _commentTab = widget.workspace.activeTab;
      _commentTabUrl = _commentTab?.url ?? '';
      if (_commentTab != null) {
        _hydrateCommentsForTab(_commentTab!);
      }
      _hadTabs = widget.workspace.hasTabs;
      _chromeTab = null;
      if (!_addressEditing) {
        final display = formatBrowserDisplayUrl(widget.workspace.url);
        if (_addressController.text != display) {
          _addressController.text = display;
        }
      }
      if (_findVisible && widget.workspace.activeTab != _findTab) {
        final tab = _findTab;
        _findGeneration += 1;
        _findTab = null;
        _findResult = BrowserFindResult.none;
        _findController.clear();
        _findVisible = false;
        if (tab != null) {
          unawaited(tab.clearFindInPage().catchError((Object _) {}));
        }
      }
      if (oldWidget.disposeWorkspace && !oldWidget.workspace.isDisposed) {
        oldWidget.workspace.dispose();
      }
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted) return;
        _syncChrome();
      });
    }
  }

  @override
  void dispose() {
    _disableElementPicker(notify: false);
    _detachAndParkMountedTabs(widget.workspace);
    _findGeneration += 1;
    final findTab = _findTab;
    _findTab = null;
    _findVisible = false;
    if (findTab != null) {
      unawaited(findTab.clearFindInPage().catchError((Object _) {}));
    }
    widget.workspace.proxyState.removeListener(_onProxyChanged);
    widget.workspace.tabState.removeListener(_onTabsChanged);
    _addressFocus.removeListener(_onAddressFocusChanged);
    _addressController.removeListener(_onAddressTextChanged);
    _addressController.dispose();
    _addressFocus.dispose();
    _findController.dispose();
    _findFocus.dispose();
    _commentsController.dispose();
    _chromeController.dispose();
    super.dispose();
    if (widget.disposeWorkspace && !widget.workspace.isDisposed) {
      widget.workspace.dispose();
    }
  }

  /// Enters the address bar's editable form: shows the full URL (the blurred bar
  /// hides the scheme), selects it all so typing replaces it and copying keeps
  /// the scheme, and swaps the read-only display for the autofocusing field.
  void _beginAddressEditing() {
    if (_addressEditing || !mounted) {
      return;
    }
    _addressEditedSinceFocus = false;
    final full = widget.workspace.url;
    if (_addressController.text != full) {
      _addressController.text = full;
    }
    _addressController.selection = TextSelection(
      baseOffset: 0,
      extentOffset: _addressController.text.length,
    );
    setState(() => _addressEditing = true);
    _syncChrome();
  }

  /// Leaves the editable form: blurs the field (hiding the keyboard) and puts
  /// the read-only display back. Works whether or not the field ever took
  /// focus, so `Cancel` is never a no-op.
  void _endAddressEditing() {
    if (_addressFocus.hasFocus) {
      _addressFocus.unfocus();
      return;
    }
    if (!_addressEditing) {
      return;
    }
    _addressEditedSinceFocus = false;
    final display = formatBrowserDisplayUrl(widget.workspace.url);
    if (_addressController.text != display) {
      _addressController.text = display;
    }
    setState(() => _addressEditing = false);
    _syncChrome();
  }

  void _onAddressFocusChanged() {
    if (_addressFocus.hasFocus) {
      // The field autofocuses when it is swapped in: keep the full URL selected
      // so typing immediately replaces it and copying keeps the scheme. An
      // untouched selection is not an edit, so the suggestions still list the
      // top Bookmarks and Online Nodes until the user actually types.
      _addressEditedSinceFocus = false;
      final full = widget.workspace.url;
      if (_addressController.text != full) {
        _addressController.text = full;
      }
      _addressController.selection = TextSelection(
        baseOffset: 0,
        extentOffset: _addressController.text.length,
      );
    } else {
      // Back to the clean host display when the bar loses focus, and out of the
      // editable form (the field is removed from the tree).
      _addressEditedSinceFocus = false;
      final display = formatBrowserDisplayUrl(widget.workspace.url);
      if (_addressController.text != display) {
        _addressController.text = display;
      }
      _addressEditing = false;
    }
    // Focusing or leaving the bar shows / dismisses the autocomplete dropdown,
    // and always brings the chrome back (the whole bar must be visible to type).
    if (mounted) {
      setState(() {});
    }
    _syncChrome();
  }

  /// Rebuilds for the autocomplete dropdown as the user types, but only while
  /// the bar is focused: an unfocused programmatic text update (keeping the bar
  /// in step with the active tab) must not trigger a rebuild.
  void _onAddressTextChanged() {
    if (_addressEditing && mounted) {
      setState(() {});
    }
  }

  /// The user typed or cleared the field (the `TextField`'s `onChanged` fires
  /// only for user edits, never for our programmatic swaps), so the suggestions
  /// start filtering on what is actually in the bar.
  void _onAddressEdited(String _) {
    if (!_addressEditedSinceFocus) {
      _addressEditedSinceFocus = true;
    }
    if (mounted) {
      setState(() {});
    }
  }

  void _onProxyChanged() {
    _syncChrome();
  }

  void _onTabsChanged() {
    if (widget.workspace.hasTabs) {
      _hadTabs = true;
    }
    // Keep the address bar in step with the active tab, unless the user is
    // editing it right now. An empty URL is applied too, so switching to a
    // blank new tab (or closing the last one) clears the previous address. The
    // shown text is the clean host form; the full URL is restored on focus.
    if (!_addressEditing) {
      final display = formatBrowserDisplayUrl(widget.workspace.url);
      if (_addressController.text != display) {
        _addressController.text = display;
      }
    }
    // The find bar is about the page it was opened on: switching tabs (or the
    // page going away) drops it, so a stale match count never sits over a
    // different page.
    if (_findVisible && widget.workspace.activeTab != _findTab) {
      _hideFindBar();
    }
    _syncActiveTabCommentState();
    _syncChrome();
    if (_hadTabs && widget.workspace.tabs.isEmpty && mounted) {
      // Do not exit if this route is already being popped (e.g. when transient
      // tabs are cleaned up on return to TerminalPage).
      final route = ModalRoute.of(context);
      if (route == null || route.isActive) {
        _handleLastTabClosed();
      }
    }
  }

  /// The chrome-collapse state the page wants right now: the active tab's web
  /// view asked for it, and nothing overrides that. The bars stay expanded
  /// while there is no page, while the address bar is focused or the find bar
  /// is open, and until the proxy is ready.
  bool get _chromeShouldCollapse {
    final workspace = widget.workspace;
    return workspace.tabState.chromeCollapsed &&
        workspace.tabState.hasPage &&
        !_addressEditing &&
        !_findVisible &&
        !_standaloneActive &&
        _commentsController.activeDraft == null &&
        !_commentsController.trayOpen &&
        workspace.status == BrowserProxyStatus.ready;
  }

  /// Settles the chrome animation and the reveal-strip visibility. Any tab
  /// switch force-expands the chrome, so a page the user has not scrolled in
  /// this session never opens already collapsed.
  void _syncChrome() {
    if (!mounted) {
      return;
    }
    final active = widget.workspace.activeTab;
    if (active != _chromeTab) {
      _chromeTab = active;
      active?.expandChrome();
    }
    final collapsed = _chromeShouldCollapse;
    if (collapsed != _chromeCollapsed) {
      setState(() => _chromeCollapsed = collapsed);
    }
    if (collapsed) {
      _chromeController.reverse();
    } else {
      _chromeController.forward();
    }
  }

  /// Brings the chrome back from the collapsed state (the reveal strip's tap).
  void _expandChrome() {
    widget.workspace.tabState.expandChrome();
    _syncChrome();
  }

  /// Handles closing the last open tab while this page is active, guarding
  /// against duplicate pop or hub-exit calls.
  void _handleLastTabClosed() {
    if (_exitingToHub || !mounted) {
      return;
    }
    final onLastTabClosed = widget.onLastTabClosed;
    if (onLastTabClosed != null) {
      _exitingToHub = true;
      onLastTabClosed();
      return;
    }
    _exitToHub();
  }

  /// Exits back to the Browser Hub, guarding against duplicate exit calls.
  void _exitToHub({bool focusAddress = false}) {
    if (_exitingToHub || !mounted) {
      return;
    }
    final onExitToHub = widget.onExitToHub;
    if (onExitToHub != null) {
      _exitingToHub = true;
      onExitToHub(focusAddress: focusAddress);
      return;
    }
    final navigator = Navigator.of(context);
    if (!navigator.canPop()) {
      return;
    }
    _exitingToHub = true;
    unawaited(navigator.maybePop());
  }

  /// Whether the active tab is in fullscreen (standalone) mode right now, so
  /// the browser header is hidden while the bottom toolbar stays put (it never
  /// collapses in this mode). Never while an overlay (find / address edit) is
  /// up.
  bool get _standaloneActive {
    final workspace = widget.workspace;
    return workspace.tabState.activeStandalone &&
        workspace.tabState.hasPage &&
        !_addressEditing &&
        !_findVisible;
  }

  void _openInitialTarget() {
    if (!mounted || _initialHandled) {
      return;
    }
    _initialHandled = true;
    final initial = widget.initialUrl;
    if (initial != null && initial.trim().isNotEmpty) {
      unawaited(widget.workspace.openUrl(initial));
    }
  }

  List<RoomNode> get _onlineNodes => [
    for (final node in widget.workspace.nodes)
      if (node.online) node,
  ];

  void _submit(String value) {
    final url = normalizeBrowserUrl(
      value,
      knownNodes: [for (final node in widget.workspace.nodes) node.name],
    );
    if (url.isEmpty) {
      return;
    }
    _addressController.text = url;
    _addressFocus.unfocus();
    unawaited(widget.workspace.openUrl(url));
  }

  /// Opens the [suggestion] the user tapped in the address bar's dropdown: a
  /// node suggestion opens that node's port picker, while a bookmark or recent
  /// navigates the active tab to its URL (a bookmark with its fullscreen
  /// setting). Either way the bar is left unfocused,
  /// which dismisses the dropdown.
  void _selectSuggestion(BrowserAddressSuggestion suggestion) {
    final node = suggestion.node;
    if (suggestion.kind == BrowserSuggestionKind.node && node != null) {
      _addressController.text = suggestion.url;
      _addressFocus.unfocus();
      unawaited(_launchNode(node));
      return;
    }
    if (suggestion.kind == BrowserSuggestionKind.bookmark) {
      final bookmark = _bookmarkFor(suggestion.url);
      if (bookmark != null) {
        // A bookmark opens with its fullscreen setting, wherever it is picked.
        _addressController.text = suggestion.url;
        _addressFocus.unfocus();
        _openBookmark(bookmark);
        return;
      }
    }
    _submit(suggestion.url);
  }

  /// Safe `setState` wrapper callable from part-scoped extensions.
  void _updateState(VoidCallback fn) {
    if (mounted) {
      setState(fn);
    }
  }

  Future<void> _reloadActive() async {
    final tab = widget.workspace.activeTab;
    if (tab == null) {
      return;
    }
    if (tab.lastError != null) {
      await tab.retry();
      return;
    }
    await tab.reload();
  }

  Future<void> _stopActive() async {
    final tab = widget.workspace.activeTab;
    if (tab != null) {
      await tab.stop();
    }
  }

  /// Opens [bookmark] from the address-bar suggestions with its fullscreen
  /// setting applied to the tab.
  void _openBookmark(BrowserBookmark bookmark) {
    unawaited(widget.workspace.openBookmark(bookmark));
  }

  /// The pinned bookmark for [url], or null.
  BrowserBookmark? _bookmarkFor(String url) {
    for (final bookmark in widget.workspace.libraryState.bookmarks) {
      if (bookmark.url == url) {
        return bookmark;
      }
    }
    return null;
  }

  BrowserToolbarMode get _toolbarMode {
    if (widget.onFloatToTerminal != null) {
      return BrowserToolbarMode.tui;
    }
    if (widget.workspace.activeTab?.bookmarkUrl != null) {
      return BrowserToolbarMode.bookmark;
    }
    return BrowserToolbarMode.web;
  }

  /// Navigates the active bookmark tab back to its saved bookmark home URL.
  void _handleBookmarkHome() {
    if (_addressEditing) {
      _endAddressEditing();
    }
    if (_findVisible) {
      _hideFindBar();
    }
    unawaited(widget.workspace.navigateActiveBookmarkHome());
  }

  /// Opens a blank in-browser Start Page tab without auto-focusing the address
  /// bar (no-op if the active tab is already an empty Start Page tab).
  void _handleNewTab() {
    if (_addressEditing) {
      _endAddressEditing();
    }
    if (_findVisible) {
      _hideFindBar();
    }
    final active = widget.workspace.activeTab;
    if (active == null || active.hasPage || active.bookmarkUrl != null) {
      widget.workspace.newTab();
    }
  }

  /// Steps the active tab [delta] places on a bottom-bar swipe, with a light
  /// haptic tick only when a switch actually happened (so a swipe at a boundary
  /// stays silent rather than falsely confirming).
  void _switchAdjacentTab(int delta) {
    if (widget.workspace.tabState.switchAdjacentTab(delta)) {
      unawaited(HapticFeedback.selectionClick());
    }
  }

  @override
  Widget build(BuildContext context) {
    final workspace = widget.workspace;
    // Rebuild on every tick of the collapse animation or when fullscreen
    // (standalone) mode toggles, so the reserved height of the AppBar (and the
    // bottom bar) follows the bars' visible portion.
    return ListenableBuilder(
      listenable: Listenable.merge([
        _chromeController,
        workspace.tabState.standaloneListenable,
      ]),
      builder: (context, _) {
        final size = _chromeController.value;
        // A fullscreen (standalone) tab drops only the browser header; the
        // bottom toolbar stays fully shown so the tab is never a dead end.
        final standalone = _standaloneActive;
        final fullTopHeight =
            kToolbarHeight + MediaQuery.paddingOf(context).top + 2;
        return Scaffold(
          appBar: standalone
              ? null
              : BrowserChromeTopBar(
                  key: const ValueKey('browser-top-chrome'),
                  fullHeight: fullTopHeight,
                  size: size,
                  child: BrowserPageAppBar(
                    workspace: workspace,
                    palette: widget.palette,
                    addressController: _addressController,
                    addressFocus: _addressFocus,
                    editing: _addressEditing,
                    onBeginEditing: _beginAddressEditing,
                    onEndEditing: _endAddressEditing,
                    onSubmitted: _submit,
                    onChanged: _onAddressEdited,
                    onReload: _reloadActive,
                    onStop: _stopActive,
                    hideReloadOnBookmarkTab: widget.onFloatToTerminal == null,
                    onTapExitBadge: () => unawaited(_openExitPicker()),
                  ),
                ),
          body: TunnBackdrop(
            palette: widget.palette,
            child: SafeArea(
              child: ListenableBuilder(
                listenable: Listenable.merge([
                  workspace.proxyState,
                  workspace.tabState,
                  _commentsController,
                ]),
                builder: (context, _) {
                  _syncMountedTabs(workspace);
                  final activeTab = workspace.activeTab;
                  final brightness = Theme.of(context).brightness;
                  final showCommentView =
                      _commentsAvailable &&
                      workspace.status == BrowserProxyStatus.ready &&
                      activeTab != null &&
                      activeTab.hasPage &&
                      activeTab.commentModeEnabled &&
                      !_addressEditing &&
                      !_findVisible;
                  final activeComments = activeTab == null
                      ? const <TerminalInlineComment>[]
                      : _commentsController.commentsForScope(activeTab.id);
                  final activeDraft = _commentsController.activeDraft;
                  final showTray = activeTab != null && _commentsController.showTrayForScope(activeTab.id);
                  return Stack(
                    children: [
                      Positioned.fill(
                        child: BrowserPageBody(
                          workspace: workspace,
                          mountedTabIds: _mountedTabIds,
                          addressEditing: _addressEditing,
                          suggestionQuery: _addressEditedSinceFocus
                              ? _addressController.text
                              : '',
                          findVisible: _findVisible,
                          findController: _findController,
                          findFocus: _findFocus,
                          findResult: _findResult,
                          onDismissSuggestions: _endAddressEditing,
                          onSelectSuggestion: _selectSuggestion,
                          onOpenNodePicker: () => unawaited(_openNodePicker()),
                          onFindChanged: (_) => unawaited(_runFind()),
                          onFindPrevious: () =>
                              unawaited(_runFind(forward: false)),
                          onFindNext: () => unawaited(_runFind()),
                          onFindClose: _hideFindBar,
                          tabBodyBuilder: widget.tabBodyBuilder,
                        ),
                      ),
                      if (showCommentView &&
                          _elementPickerActive &&
                          activeDraft == null &&
                          !showTray)
                        Positioned(
                          top: 12,
                          left: 16,
                          right: 16,
                          child: Center(
                            child: BrowserElementPickerHintPill(
                              key: BrowserPage.elementPickerHintKey,
                              palette: widget.palette,
                              brightness: brightness,
                              onDone: _toggleElementPicker,
                            ),
                          ),
                        ),
                      if (showCommentView && activeDraft == null && !showTray)
                        Positioned(
                          left: 14,
                          right: 14,
                          bottom: 16,
                          child: Align(
                            alignment: Alignment.bottomRight,
                            child: BrowserCommentFloatingBar(
                              commentCount: activeComments.length,
                              elementPickerActive: _elementPickerActive,
                              palette: widget.palette,
                              brightness: brightness,
                              screenshotButtonKey:
                                  BrowserPage.screenshotCommentButtonKey,
                              elementPickerButtonKey:
                                  BrowserPage.elementPickerButtonKey,
                              commentButtonKey: BrowserPage.addCommentButtonKey,
                              commentsTrayTriggerKey:
                                  BrowserPage.commentsTrayTriggerKey,
                              onCaptureScreenshot: () =>
                                  unawaited(_handleCaptureCommentScreenshot()),
                              onToggleElementPicker: _toggleElementPicker,
                              onAddComment: () =>
                                  unawaited(_openDefaultPageComment()),
                              onOpenCommentsTray: _openCommentsTray,
                            ),
                          ),
                        ),
                      if (showCommentView)
                        ...buildTerminalInlineCommentsOverlayLayers(
                          context: context,
                          comments: activeComments,
                          activeDraft: activeDraft,
                          showTray: showTray,
                          sending: _commentsController.sending,
                          palette: widget.palette,
                          brightness: brightness,
                          commentController:
                              _commentsController.commentController,
                          summaryController:
                              _commentsController.summaryController,
                          onCloseTray: () {
                            _commentsController.closeTray();
                            _syncChrome();
                          },
                          onRemoveComment: _removeComment,
                          onEditComment: _editComment,
                          onClearAll: _clearAllComments,
                          onSendComments: _sendQueuedComments,
                          onCancelDraft: () {
                            _commentsController.cancelDraft();
                            _syncChrome();
                          },
                          onSaveComment: _commitCommentDraft,
                          onSendDraftToAgent: () =>
                              _commitCommentDraft(sendImmediately: true),
                          keys: const TerminalInlineCommentsOverlayKeys(
                            trayKey: BrowserPage.commentsTrayKey,
                            summaryFieldKey:
                                BrowserPage.commentsSummaryFieldKey,
                            traySendButtonKey:
                                BrowserPage.sendCommentsButtonKey,
                            removeKeyFor: BrowserPage.commentRemoveKeyFor,
                            editKeyFor: BrowserPage.commentEditKeyFor,
                            popoverKey: BrowserPage.inlineCommentPopoverKey,
                            inputKey: BrowserPage.inlineCommentInputKey,
                            submitKey: BrowserPage.inlineCommentSubmitKey,
                          ),
                        ),
                      // A collapsed page can be non-scrollable (or the scroll
                      // position can be restored), so the bars are also
                      // restorable with a tap on this strip.
                      if (_chromeCollapsed && !standalone)
                        Positioned(
                          top: 0,
                          left: 0,
                          right: 0,
                          child: Center(
                            child: BrowserChromeRevealStrip(
                              onTap: _expandChrome,
                            ),
                          ),
                        ),
                    ],
                  );
                },
              ),
            ),
          ),
          bottomNavigationBar: BrowserChromeBottomBar(
            key: const ValueKey('browser-bottom-chrome'),
            size: standalone ? 1.0 : size,
            child: ListenableBuilder(
              listenable: Listenable.merge([
                workspace.tabState,
                workspace.proxyState,
              ]),
              builder: (context, _) => BrowserPageToolbar(
                workspace: workspace,
                palette: widget.palette,
                mode: _toolbarMode,
                addressEditing: _addressEditing,
                onSwitchAdjacentTab: _switchAdjacentTab,
                onBookmarkHome: _handleBookmarkHome,
                onNewTab: _handleNewTab,
                onReload: () => unawaited(_reloadActive()),
                onStop: () => unawaited(_stopActive()),
                onOpenTabSwitcher: () => unawaited(_openTabSwitcher()),
                onOpenPageActions: () => unawaited(_openPageActions()),
                onFloatToTerminal: widget.onFloatToTerminal == null
                    ? null
                    : _handleFloatToTerminal,
                commentModeAvailable: _commentsAvailable,
                onToggleCommentMode: _toggleCommentModeForActiveTab,
              ),
            ),
          ),
        );
      },
    );
  }
}
