import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_address_suggestions.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/browser/presentation/browser_surface_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_address_bar.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_find_bar.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_state_views.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_tab_switcher_sheet.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_toolbar.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

export 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart'
    show BrowserPortSheet, defaultBrowserPorts, showBrowserPortSheet;
export 'package:tunn_app/features/browser/presentation/widgets/browser_tab_switcher_sheet.dart'
    show TabSwitcherSheet;

/// The room-wide Browser: an editable address bar with submit-on-Enter, a thin
/// progress line, back/forward controls, a bookmark star, a tab switcher, a
/// room-node `.tunn` quick launcher, an error overlay with Retry, and one
/// native `WKWebView` per open tab, each routed through the room's SOCKS5
/// proxy. Leaving for the previous route is the system back gesture (the iOS
/// edge swipe); the header has no back button, and the bottom bar's Home
/// button returns to the Browser Hub.
///
/// Every tab's view stays mounted (in an [IndexedStack]) so switching tabs — or
/// leaving the page and coming back — never recreates the `WKWebView`s. The
/// tabs themselves live in the [BrowserWorkspaceController] owned by the room
/// shell, so they survive this page being popped.
class BrowserPage extends StatefulWidget {
  const BrowserPage({
    required this.workspace,
    required this.roomController,
    required this.palette,
    this.initialUrl,
    this.quickPorts = defaultBrowserPorts,
    this.onExitToHub,
    this.tabBodyBuilder,
    super.key,
  });

  /// The tabs, recents, and proxy lifecycle, owned by the room shell.
  final BrowserWorkspaceController workspace;

  /// The room, read live so the address bar's node auto-qualification and error
  /// node picker stay in step with node refreshes.
  final RoomController roomController;

  /// The active palette, so the backdrop matches the rest of the app.
  final AppPalette palette;

  /// A URL to open as soon as the page appears, or null.
  final String? initialUrl;

  /// The one-tap ports offered in the node launcher.
  final List<int> quickPorts;

  /// Returns to the shell's Room / Web Hub. When [focusAddress] is true (e.g.
  /// from `Tabs -> New tab`), the hub sheet opens with its address bar focused.
  final void Function({bool focusAddress})? onExitToHub;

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

  /// The find bar's query field and its result (the `active/total` counter).
  final TextEditingController _findController = TextEditingController();
  final FocusNode _findFocus = FocusNode();
  BrowserFindResult _findResult = BrowserFindResult.none;

  /// The tabs whose `NativeBrowserView` has been mounted. A restored tab's view
  /// is built only once the tab is actually shown, so background tabs do not
  /// spin up an idle `WKWebView`. Once mounted, a tab stays mounted across
  /// switches (the M1 keep-alive behavior).
  final Set<String> _mountedTabIds = <String>{};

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

  /// Drops the ids of tabs that are no longer open.
  void _pruneMountedTabs(List<BrowserTab> tabs) {
    final open = <String>{for (final tab in tabs) tab.id};
    _mountedTabIds.removeWhere((id) => !open.contains(id));
  }

  @override
  void initState() {
    super.initState();
    _hadTabs = widget.workspace.hasTabs;
    widget.workspace.proxyState.addListener(_onProxyChanged);
    widget.workspace.tabState.addListener(_onTabsChanged);
    widget.roomController.addListener(_syncNodes);
    _addressFocus.addListener(_onAddressFocusChanged);
    _addressController.addListener(_onAddressTextChanged);
    // Seed the node list after the first frame: notifying the workspace from
    // initState (which runs inside a build) would mark ancestors dirty while
    // they are still building.
    WidgetsBinding.instance.addPostFrameCallback((_) {
      _syncNodes();
      _openInitialTarget();
    });
  }

  @override
  void dispose() {
    widget.workspace.proxyState.removeListener(_onProxyChanged);
    widget.workspace.tabState.removeListener(_onTabsChanged);
    widget.roomController.removeListener(_syncNodes);
    _addressFocus.removeListener(_onAddressFocusChanged);
    _addressController.removeListener(_onAddressTextChanged);
    _addressController.dispose();
    _addressFocus.dispose();
    _findController.dispose();
    _findFocus.dispose();
    _chromeController.dispose();
    super.dispose();
  }

  /// Pushes the room's live node list into the workspace, so the address bar's
  /// node auto-qualification and error node picker are never stale.
  void _syncNodes() {
    widget.workspace.updateNodes(
      widget.roomController.room?.nodes ?? const <RoomNode>[],
    );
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
    _syncChrome();
    if (_hadTabs && widget.workspace.tabs.isEmpty && mounted) {
      // Do not exit to the hub if this route is already being popped (e.g.
      // when transient tabs are cleaned up on return to TerminalPage).
      final route = ModalRoute.of(context);
      if (route == null || route.isActive) {
        _exitToHub();
      }
    }
  }

  /// The chrome-collapse state the page wants right now: the active tab's web
  /// view asked for it, and nothing overrides that. The bars stay expanded
  /// while there is no page, while the address bar is focused or the find bar
  /// is open, and until the proxy is ready.
  bool get _chromeShouldCollapse {
    final workspace = widget.workspace;
    return workspace.chromeCollapsed &&
        workspace.hasPage &&
        !_addressEditing &&
        !_findVisible &&
        !_standaloneActive &&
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
    widget.workspace.expandChrome();
    _syncChrome();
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
    return workspace.activeStandalone &&
        workspace.hasPage &&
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

  Future<void> _launchNode(RoomNode node) async {
    final port = await showBrowserPortSheet(
      context,
      node: node,
      ports: widget.quickPorts,
    );
    if (port == null) {
      return;
    }
    await widget.workspace.openUrl('${node.name}.tunn:$port');
  }

  Future<void> _openNodePicker() async {
    final node = await showModalBottomSheet<RoomNode>(
      context: context,
      showDragHandle: true,
      builder: (context) => BrowserNodesSheet(nodes: _onlineNodes),
    );
    if (node == null) {
      return;
    }
    await _launchNode(node);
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

  /// The autocomplete dropdown shown over the page while the address bar is
  /// focused. Empty (so the body gains no overlay) when nothing is focused or no
  /// suggestion matches.
  ///
  /// Until the user types, the filter is empty, so tapping the bar on an active
  /// page immediately surfaces the top Bookmarks and Online Nodes — jumping to a
  /// saved bookmark is a one-tap action from any tab. A dark translucent scrim
  /// sits beneath the list (and over the page body), so the dropdown no longer
  /// visually slices the cards underneath; tapping the scrim blurs the bar and
  /// dismisses the overlay.
  Widget _suggestionOverlay() {
    return Positioned.fill(
      child: ListenableBuilder(
        listenable: widget.workspace.libraryState,
        builder: (context, _) {
          final suggestions = browserAddressSuggestions(
            query: _addressEditedSinceFocus ? _addressController.text : '',
            bookmarks: widget.workspace.bookmarks,
            recents: widget.workspace.recentUrls,
            nodes: widget.workspace.nodes,
          );
          if (suggestions.isEmpty) {
            return const SizedBox.shrink();
          }
          return Stack(
            children: <Widget>[
              Positioned.fill(
                key: const ValueKey('address-suggestions-scrim'),
                child: GestureDetector(
                  behavior: HitTestBehavior.opaque,
                  onTap: _endAddressEditing,
                  child: ColoredBox(
                    color: Colors.black.withValues(alpha: 0.45),
                  ),
                ),
              ),
              Positioned(
                key: const ValueKey('address-suggestions'),
                left: 0,
                right: 0,
                top: 0,
                child: BrowserAddressSuggestionsList(
                  suggestions: suggestions,
                  onSelect: _selectSuggestion,
                ),
              ),
            ],
          );
        },
      ),
    );
  }

  Future<void> _openTabSwitcher() async {
    await showModalBottomSheet<void>(
      context: context,
      showDragHandle: true,
      isScrollControlled: true,
      builder: (context) => TabSwitcherSheet(
        workspace: widget.workspace,
        onNewTab: () => _exitToHub(focusAddress: true),
      ),
    );
  }

  /// Opens the `⋮` page-actions sheet and runs whichever action was picked.
  Future<void> _openPageActions() async {
    final workspace = widget.workspace;
    final pageUrl = workspace.hasPage ? workspace.url : '';
    final action = await showModalBottomSheet<BrowserPageAction>(
      context: context,
      showDragHandle: true,
      isScrollControlled: true,
      builder: (context) => BrowserPageActionsSheet(
        canCopyUrl: workspace.hasPage && workspace.url.isNotEmpty,
        canUsePage: workspace.hasPage,
        pageZoom: workspace.pageZoom,
        canZoomIn: workspace.hasPage && workspace.canZoomIn,
        canZoomOut: workspace.hasPage && workspace.canZoomOut,
        standalone: workspace.activeStandalone,
        pageTitle: workspace.hasPage ? workspace.title : '',
        pageUrl: pageUrl,
        showRewriteHost: workspace.hasPage && isTunnHostUrl(pageUrl),
        canRewriteHost:
            workspace.hasPage && isRewriteHostSupportedUrl(pageUrl),
        rewriteHostEnabled: workspace.activeRewriteHost,
        rewriteHostTarget: rewriteHostLocalhostTarget(pageUrl),
      ),
    );
    if (!mounted || action == null) {
      return;
    }
    switch (action) {
      case BrowserPageAction.toggleStandalone:
        workspace.setStandalone(!workspace.activeStandalone);
        _syncChrome();
      case BrowserPageAction.toggleRewriteHost:
        final target = rewriteHostLocalhostTarget(workspace.url);
        final enabled = workspace.toggleRewriteHostForActivePage();
        if (enabled == null) {
          return;
        }
        await workspace.reload();
        if (!mounted) {
          return;
        }
        _showSnackBar(
          enabled
              ? 'Host rewrite on · ${target ?? 'localhost'}'
              : 'Host rewrite off',
        );
      case BrowserPageAction.copyUrl:
        await Clipboard.setData(ClipboardData(text: workspace.url));
        _showSnackBar('URL copied');
      case BrowserPageAction.findInPage:
        _openFindBar();
      case BrowserPageAction.zoomIn:
        await workspace.zoomIn();
      case BrowserPageAction.zoomOut:
        await workspace.zoomOut();
      case BrowserPageAction.resetZoom:
        await workspace.resetZoom();
      case BrowserPageAction.clearSiteData:
        await _confirmClearSiteData();
    }
  }

  void _showSnackBar(String message) {
    showTunnToast(context, message);
  }

  Future<void> _confirmClearSiteData() async {
    final confirmed = await showDialog<bool>(
      context: context,
      builder: (context) => AlertDialog(
        title: const Text('Clear site data?'),
        content: const Text(
          'Clear cookies, cache, and site storage for all sites?',
        ),
        actions: [
          TextButton(
            onPressed: () => Navigator.of(context).pop(false),
            child: const Text('Cancel'),
          ),
          FilledButton(
            onPressed: () => Navigator.of(context).pop(true),
            child: const Text('Clear'),
          ),
        ],
      ),
    );
    if (!mounted || confirmed != true) {
      return;
    }
    await widget.workspace.clearSiteData();
    if (!mounted) {
      return;
    }
    _showSnackBar('Site data cleared');
  }

  /// Reveals the inline find bar over the active page and focuses its field.
  void _openFindBar() {
    final tab = widget.workspace.activeTab;
    if (tab == null) {
      return;
    }
    setState(() {
      _findVisible = true;
      _findTab = tab;
      _findResult = BrowserFindResult.none;
      _findController.clear();
    });
    _syncChrome();
    _findFocus.requestFocus();
  }

  /// Runs the find bar's current query, stepping to the next or previous match.
  Future<void> _runFind({bool forward = true}) async {
    final query = _findController.text;
    if (query.isEmpty) {
      await widget.workspace.clearFindInPage();
      if (mounted) {
        setState(() => _findResult = BrowserFindResult.none);
      }
      return;
    }
    final result = await widget.workspace.findInPage(query, forward: forward);
    if (!mounted) {
      return;
    }
    setState(() => _findResult = result);
  }

  /// Hides the find bar, optionally clearing the highlights on the tab it was
  /// opened for.
  void _hideFindBar({bool clearHighlights = true}) {
    if (!_findVisible) {
      return;
    }
    final tab = _findTab;
    _findTab = null;
    _findResult = BrowserFindResult.none;
    _findController.clear();
    if (mounted) {
      setState(() => _findVisible = false);
    } else {
      _findVisible = false;
    }
    if (clearHighlights && tab != null) {
      unawaited(tab.clearFindInPage());
    }
    _syncChrome();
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
        return Scaffold(
          appBar: standalone
              ? null
              : _chromeTopBar(context, workspace, size),
          body: TunnBackdrop(
            palette: widget.palette,
            child: SafeArea(
              child: Stack(
                children: [
                  Positioned.fill(
                    child: ListenableBuilder(
                      listenable: Listenable.merge([
                        workspace.proxyState,
                        workspace.tabState,
                      ]),
                      builder: (context, _) => _buildBody(context),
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
              ),
            ),
          ),
          bottomNavigationBar: _chromeBottomBar(
            ListenableBuilder(
              listenable: workspace.tabState,
              builder: (context, _) => _toolbar(context),
            ),
            standalone ? 1.0 : size,
          ),
        );
      },
    );
  }

  /// The top chrome, clipped to [size] (1.0 expanded, 0.0 hidden) so scrolling
  /// down slides the AppBar up out of the way while the body takes the space.
  PreferredSizeWidget _chromeTopBar(
    BuildContext context,
    BrowserWorkspaceController workspace,
    double size,
  ) {
    final full = kToolbarHeight + MediaQuery.paddingOf(context).top + 2;
    return PreferredSize(
      key: const ValueKey('browser-top-chrome'),
      preferredSize: Size.fromHeight(full * size),
      child: ClipRect(
        child: Align(
          alignment: Alignment.bottomCenter,
          heightFactor: size,
          child: SizedBox(
            height: full,
            width: double.infinity,
            child: _appBar(context, workspace),
          ),
        ),
      ),
    );
  }

  /// The bottom toolbar, clipped to [size] so scrolling down slides it down out
  /// of the way. The bar keeps its natural height (including any safe-area
  /// inset), so only the visible fraction is reserved.
  Widget _chromeBottomBar(Widget child, double size) {
    return ClipRect(
      key: const ValueKey('browser-bottom-chrome'),
      child: Align(
        alignment: Alignment.topCenter,
        heightFactor: size,
        child: child,
      ),
    );
  }

  Widget _appBar(BuildContext context, BrowserWorkspaceController workspace) {
    // While the address bar is focused the surrounding chrome collapses: the
    // bookmark star and the reload control step aside so
    // the URL field can span the whole top bar, with a compact `Cancel` on the
    // right (the iOS editing layout). This also stops the field from being
    // squeezed into a handful of points while the selection handles are up.
    final editing = _addressEditing;
    return AppBar(
      // No leading button: leaving for the Room is the iOS edge swipe, so
      // the address bar starts at the page's edge inset.
      automaticallyImplyLeading: false,
      titleSpacing: TunnSpace.md,
      title: ListenableBuilder(
        listenable: workspace.tabState,
        builder: (context, _) => BrowserAddressBar(
          controller: _addressController,
          focusNode: _addressFocus,
          url: workspace.url,
          accent: widget.palette.accentFor(Theme.of(context).brightness),
          editing: editing,
          rewriteHostActive: workspace.activeRewriteHost,
          onTap: _beginAddressEditing,
          onSubmitted: _submit,
          onChanged: _onAddressEdited,
        ),
      ),
      actions: editing
          ? [
              // The compact `Cancel` that leaves the editing layout and
              // restores the full chrome.
              Padding(
                padding: const EdgeInsets.only(right: 6),
                child: TextButton(
                  key: const ValueKey('address-cancel'),
                  onPressed: _endAddressEditing,
                  style: TextButton.styleFrom(
                    minimumSize: Size.zero,
                    padding: const EdgeInsets.symmetric(horizontal: 10),
                    tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                    visualDensity: VisualDensity.compact,
                  ),
                  child: const Text('Cancel'),
                ),
              ),
            ]
          : [
              ListenableBuilder(
                listenable: Listenable.merge([
                  workspace.tabState,
                  workspace.libraryState,
                ]),
                builder: (context, _) {
                  final url = workspace.url;
                  final bookmarked = workspace.isBookmarked(url);
                  return IconButton(
                    tooltip: bookmarked ? 'Remove bookmark' : 'Bookmark',
                    visualDensity: VisualDensity.compact,
                    icon: Icon(
                      bookmarked
                          ? Icons.star_rounded
                          : Icons.star_border_rounded,
                      color: bookmarked
                          ? widget.palette.accentFor(
                              Theme.of(context).brightness,
                            )
                          : null,
                    ),
                    onPressed: workspace.hasPage && url.isNotEmpty
                        ? () => unawaited(
                            workspace.toggleBookmark(
                              url: url,
                              title: workspace.title,
                              iconDataUrl: workspace.activeTab?.favicon,
                            ),
                          )
                        : null,
                  );
                },
              ),
              ListenableBuilder(
                listenable: Listenable.merge([
                  workspace.proxyState,
                  workspace.tabState,
                ]),
                builder: (context, _) {
                  final surface = _surfaceState(workspace);
                  final showStop = surface.showStopAction;
                  return IconButton(
                    tooltip: showStop ? 'Stop loading' : 'Reload page',
                    visualDensity: VisualDensity.compact,
                    icon: Icon(
                      showStop ? Icons.close_rounded : Icons.refresh_rounded,
                    ),
                    onPressed: !workspace.hasPage
                        ? null
                        : () => unawaited(
                            showStop ? _stopActive() : _reloadActive(),
                          ),
                  );
                },
              ),
            ],
      bottom: PreferredSize(
        preferredSize: const Size.fromHeight(2),
        child: ListenableBuilder(
          listenable: Listenable.merge([
            workspace.proxyState,
            workspace.tabState,
          ]),
          builder: (context, _) {
            final surface = _surfaceState(workspace);
            return SizedBox(
              height: 2,
              child: surface.showTopProgressBar
                  ? ValueListenableBuilder<double>(
                      valueListenable: workspace.progressListenable,
                      builder: (context, progress, _) =>
                          LinearProgressIndicator(
                            minHeight: 2,
                            value: progress > 0 && progress < 1
                                ? progress
                                : null,
                          ),
                    )
                  // At rest (or when a full-surface overlay or address-bar
                  // dropdown is shown) the strip stays a calm hairline edge,
                  // avoiding duplicate progress indicators.
                  : Align(
                      alignment: Alignment.bottomCenter,
                      child: Divider(
                        height: 1,
                        color: Theme.of(context).colorScheme.outlineVariant,
                      ),
                    ),
            );
          },
        ),
      ),
    );
  }

  BrowserSurfaceState _surfaceState(BrowserWorkspaceController workspace) {
    return resolveBrowserSurfaceState(
      proxyStatus: workspace.status,
      hasTabs: workspace.tabs.isNotEmpty,
      addressEditing: _addressEditing,
      activeTab: workspace.activeTab,
    );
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

  Widget _buildBody(BuildContext context) {
    final workspace = widget.workspace;
    switch (workspace.status) {
      case BrowserProxyStatus.idle:
      case BrowserProxyStatus.starting:
        final active = workspace.activeTab;
        final host = active == null ? '' : _connectingHost(active);
        return TunnSurfaceOverlay(
          key: const ValueKey('browser-proxy-starting'),
          loading: true,
          framedIndicator: true,
          title: host.isEmpty ? 'Starting browser…' : 'Connecting to $host…',
          titleKey: const ValueKey('browser-proxy-starting-label'),
        );
      case BrowserProxyStatus.unavailable:
        return BrowserUnavailableState(
          message: workspace.unavailableMessage,
          onRetry: () => unawaited(workspace.ensureProxy()),
        );
      case BrowserProxyStatus.ready:
        final tabs = workspace.tabs;
        if (tabs.isEmpty) {
          return Stack(
            children: <Widget>[
              const SizedBox.expand(),
              if (_addressEditing) _suggestionOverlay(),
            ],
          );
        }
        final active = workspace.activeTab!;
        // Mount a tab's web view only once the tab is actually shown: a restored
        // background tab is a zero-cost placeholder until the user switches to
        // it, so no `WKWebView` is created for it at startup.
        _pruneMountedTabs(tabs);
        if (active.hasPage) {
          _mountedTabIds.add(active.id);
        }
        final children = <Widget>[
          Positioned.fill(
            child: IndexedStack(
              index: workspace.activeIndex,
              children: [
                for (final tab in tabs)
                  KeyedSubtree(
                    key: ValueKey(tab.id),
                    child: _mountedTabIds.contains(tab.id)
                        ? _tabView(tab, workspace.endpoint)
                        : const SizedBox.shrink(),
                  ),
              ],
            ),
          ),
        ];
        if (active.isConnecting) {
          // A fresh load that has not painted yet: a minimal connecting state
          // on the dark canvas, so the viewport never looks dead/frozen.
          children.add(
            Positioned.fill(
              key: const ValueKey('browser-connecting'),
              child: BrowserConnectingOverlay(host: _connectingHost(active)),
            ),
          );
        }
        final error = active.lastError;
        if (error != null) {
          children.add(
            Positioned.fill(
              key: const ValueKey('browser-error'),
              child: ListenableBuilder(
                listenable: workspace.libraryState,
                builder: (context, _) {
                  // A provisional failure often arrives with an empty URL (the
                  // web view's `url` is still nil), so fall back to the address
                  // the tab is on — host extraction must never see "".
                  final failingUrl = error.url.isNotEmpty
                      ? error.url
                      : active.url;
                  final offlineNode = browserOfflineNodeName(
                    failingUrl,
                    workspace.nodes,
                  );
                  return BrowserLoadErrorView(
                    title: browserLoadErrorTitle(
                      error,
                      workspace.nodes,
                      fallbackUrl: active.url,
                    ),
                    hint: browserLoadErrorHint(
                      error,
                      workspace.nodes,
                      fallbackUrl: active.url,
                    ),
                    message: error.message,
                    offline: offlineNode != null,
                    onRetry: () => unawaited(active.retry()),
                    onNodes: () => unawaited(_openNodePicker()),
                  );
                },
              ),
            ),
          );
        }
        if (_findVisible && active.hasPage) {
          // Directly beneath the AppBar, over the page.
          children.add(
            Positioned(
              key: const ValueKey('find-in-page-bar'),
              left: 0,
              right: 0,
              top: 0,
              child: BrowserFindInPageBar(
                controller: _findController,
                focusNode: _findFocus,
                result: _findResult,
                onChanged: (_) => unawaited(_runFind()),
                onPrevious: () => unawaited(_runFind(forward: false)),
                onNext: () => unawaited(_runFind()),
                onClose: _hideFindBar,
              ),
            ),
          );
        }
        // The autocomplete dropdown sits above everything else in the body,
        // so it is never hidden behind the web view or the find bar.
        if (_addressEditing) {
          children.add(_suggestionOverlay());
        }
        return Stack(children: children);
    }
  }

  /// Opens [bookmark] from the address-bar suggestions with its fullscreen
  /// setting applied to the tab.
  void _openBookmark(BrowserBookmark bookmark) {
    unawaited(widget.workspace.openBookmark(bookmark));
  }

  /// The pinned bookmark for [url], or null.
  BrowserBookmark? _bookmarkFor(String url) {
    for (final bookmark in widget.workspace.bookmarks) {
      if (bookmark.url == url) {
        return bookmark;
      }
    }
    return null;
  }

  Widget _tabView(BrowserTab tab, TunnSocksEndpoint? endpoint) {
    final customBuilder = widget.tabBodyBuilder;
    if (customBuilder != null) {
      return customBuilder(context, tab);
    }
    final native = tab.nativeController;
    if (native == null || endpoint == null) {
      return const UnsupportedBrowserBody();
    }
    return NativeBrowserView(
      controller: native,
      proxyHost: endpoint.host,
      proxyPort: endpoint.port,
      proxyUser: endpoint.user,
      proxyPass: endpoint.password,
      initialUrl: tab.url.isEmpty ? null : tab.url,
    );
  }

  /// The `<displayHost>` the connecting state names for [tab]: the host it is
  /// dialing, or its clean display form when the URL has no parseable host.
  String _connectingHost(BrowserTab tab) {
    final url = tab.url;
    return browserHostOf(url) ?? formatBrowserDisplayUrl(url);
  }

  /// Steps the active tab [delta] places on a bottom-bar swipe, with a light
  /// haptic tick only when a switch actually happened (so a swipe at a boundary
  /// stays silent rather than falsely confirming).
  void _switchAdjacentTab(int delta) {
    if (widget.workspace.switchAdjacentTab(delta)) {
      unawaited(HapticFeedback.selectionClick());
    }
  }

  Widget _toolbar(BuildContext context) {
    final workspace = widget.workspace;
    // A horizontal swipe across the bottom bar switches tabs, Safari / Arc
    // Search's one-handed gesture. The bar's own buttons keep their taps (the
    // drag recognizer only claims a horizontal drag); the whole bar is a hit
    // target, so a swipe anywhere along it works.
    return GestureDetector(
      behavior: HitTestBehavior.translucent,
      onHorizontalDragEnd: (details) {
        final velocity = details.primaryVelocity ?? 0;
        if (velocity < -200) {
          _switchAdjacentTab(1);
        } else if (velocity > 200) {
          _switchAdjacentTab(-1);
        }
      },
      child: BrowserToolbar(
        slots: [
          BrowserToolbarIconButton(
            tooltip: 'Back',
            icon: Icons.arrow_back_ios_new_rounded,
            onPressed: workspace.canGoBack
                ? () => unawaited(workspace.activeTab!.goBack())
                : null,
          ),
          BrowserToolbarIconButton(
            tooltip: 'Forward',
            icon: Icons.arrow_forward_ios_rounded,
            onPressed: workspace.canGoForward
                ? () => unawaited(workspace.activeTab!.goForward())
                : null,
          ),
          BrowserToolbarIconButton(
            key: const ValueKey('browser-home-button'),
            tooltip: 'Home',
            icon: Icons.home_outlined,
            onPressed: _exitToHub,
          ),
          BrowserTabCountButton(
            count: workspace.tabCount,
            onPressed: () => unawaited(_openTabSwitcher()),
          ),
          BrowserToolbarIconButton(
            tooltip: 'More',
            icon: Icons.more_horiz_rounded,
            onPressed: () => unawaited(_openPageActions()),
          ),
        ],
      ),
    );
  }
}
