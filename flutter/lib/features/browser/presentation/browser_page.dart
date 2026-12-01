import 'dart:async';

import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:conduit/features/browser/presentation/browser_address_suggestions.dart';
import 'package:conduit/features/browser/presentation/browser_controller.dart';
import 'package:conduit/features/browser/presentation/browser_workspace_controller.dart';
import 'package:conduit/features/browser/presentation/native_browser_view.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// The ports offered as one-tap chips when launching a node's dev server.
const List<int> defaultBrowserPorts = <int>[3000, 5173, 8000, 8080];

/// The room-wide Browser: a back-to-room button, an editable address bar with
/// submit-on-Enter, a thin progress line, back/forward controls, a bookmark
/// star, a tab switcher, a room-node `.tunn` quick launcher, an empty home
/// state with the pinned bookmarks, the online nodes and the recent URLs (each
/// removable), an error overlay with Retry, and one native `WKWebView` per open
/// tab, each routed through the room's SOCKS5 proxy.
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
    this.initialShowHome = false,
    this.quickPorts = defaultBrowserPorts,
    super.key,
  });

  /// The tabs, recents, and proxy lifecycle, owned by the room shell.
  final BrowserWorkspaceController workspace;

  /// The room, read live so the home state and the address bar's node
  /// auto-qualification stay in step with node refreshes.
  final RoomController roomController;

  /// The active palette, so the backdrop matches the rest of the app.
  final AppPalette palette;

  /// A URL to open as soon as the page appears, or null for the empty home
  /// state.
  final String? initialUrl;

  /// Whether to land on the Home / Launcher overlay when entering the Browser
  /// even if tabs are already open (used by the Room's Browser card so saved
  /// Apps, Bookmarks, Nodes and Recent are immediately reachable; ignored when
  /// [initialUrl] is provided).
  final bool initialShowHome;

  /// The one-tap ports offered in the node launcher.
  final List<int> quickPorts;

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

  /// The status we last rebuilt for. Navigation events must not rebuild the
  /// platform view (which would recreate the native web view), so only a
  /// status change — which swaps the body between spinner / placeholder /
  /// web view — triggers a setState here.
  late BrowserProxyStatus _status = widget.workspace.status;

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

  /// Whether the Browser Home / Launcher is showing over the active tab. The
  /// bottom bar's `Home` button toggles it — it never touches the tabs, so
  /// reaching Home (Apps / Bookmarks / Nodes / Recent) costs no extra blank tab
  /// and toggling back returns to the page the user was on. Opening any saved
  /// App, bookmark, node or recent from Home clears it, so the navigation lands
  /// straight on the page.
  late bool _homeVisible = widget.initialShowHome && widget.initialUrl == null;

  /// Drops the ids of tabs that are no longer open.
  void _pruneMountedTabs(List<BrowserTab> tabs) {
    final open = <String>{for (final tab in tabs) tab.id};
    _mountedTabIds.removeWhere((id) => !open.contains(id));
  }

  @override
  void initState() {
    super.initState();
    widget.workspace.addListener(_onWorkspaceChanged);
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
    widget.workspace.removeListener(_onWorkspaceChanged);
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

  /// Pushes the room's live node list into the workspace, so the home state and
  /// the address bar's node auto-qualification are never stale.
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

  void _onWorkspaceChanged() {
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
    if (widget.workspace.status != _status) {
      _status = widget.workspace.status;
      if (mounted) {
        setState(() {});
      }
    }
    _syncChrome();
  }

  /// The chrome-collapse state the page wants right now: the active tab's web
  /// view asked for it, and nothing overrides that. The bars stay expanded
  /// while there is no page, while the address bar is focused or the find bar
  /// is open, and until the proxy is ready.
  bool get _chromeShouldCollapse {
    final workspace = widget.workspace;
    return workspace.chromeCollapsed &&
        workspace.hasPage &&
        !_homeShowing &&
        !_addressEditing &&
        !_findVisible &&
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

  /// Whether the Browser Home / Launcher is on screen right now: there are no
  /// tabs at all, the Home overlay was toggled on over a page, or the active
  /// tab has no page yet (a blank new tab).
  bool get _homeShowing {
    final workspace = widget.workspace;
    if (workspace.tabs.isEmpty) {
      return true;
    }
    final active = workspace.activeTab;
    if (active == null) {
      return true;
    }
    return _homeVisible || !active.hasPage;
  }

  /// The bottom bar's `Home` button: toggles the Home / Launcher overlay over
  /// the active tab without opening, closing, or switching any tab.
  void _toggleHome() {
    _homeVisible = !_homeVisible;
    setState(() {});
    _syncChrome();
  }

  /// Leaves the Home overlay (opening an App, bookmark, node or recent, or
  /// submitting an address), so the navigation is visible at once. A no-op when
  /// Home is not showing.
  void _exitHome() {
    if (!_homeVisible) {
      return;
    }
    setState(() => _homeVisible = false);
    _syncChrome();
  }

  /// Whether the active tab is a Standalone full-screen app right now, so the
  /// chrome is hidden and only the compact control pill shows. Never while Home
  /// is on screen or an overlay (find / address edit) is up.
  bool get _standaloneActive {
    final workspace = widget.workspace;
    return workspace.activeStandalone &&
        workspace.hasPage &&
        !_homeShowing &&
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

  List<RoomNode> get _onlineNodes =>
      [for (final node in widget.workspace.nodes) if (node.online) node];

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
    _exitHome();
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
    _exitHome();
    await widget.workspace.openUrl('${node.name}.tunn:$port');
  }

  Future<void> _openNodePicker() async {
    final node = await showModalBottomSheet<RoomNode>(
      context: context,
      showDragHandle: true,
      builder: (context) => _NodesSheet(nodes: _onlineNodes),
    );
    if (node == null) {
      return;
    }
    await _launchNode(node);
  }

  /// Opens the [suggestion] the user tapped in the address bar's dropdown: a
  /// node suggestion opens that node's port picker, while a bookmark or recent
  /// navigates the active tab to its URL. Either way the bar is left unfocused,
  /// which dismisses the dropdown.
  void _selectSuggestion(BrowserAddressSuggestion suggestion) {
    final node = suggestion.node;
    if (suggestion.kind == BrowserSuggestionKind.node && node != null) {
      _addressController.text = suggestion.url;
      _addressFocus.unfocus();
      unawaited(_launchNode(node));
      return;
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
  List<Widget> _suggestionOverlay() {
    if (!_addressEditing) {
      return const <Widget>[];
    }
    final suggestions = browserAddressSuggestions(
      query: _addressEditedSinceFocus ? _addressController.text : '',
      bookmarks: widget.workspace.bookmarks,
      recents: widget.workspace.recentUrls,
      nodes: widget.workspace.nodes,
    );
    if (suggestions.isEmpty) {
      return const <Widget>[];
    }
    return <Widget>[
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
        child: _AddressSuggestions(
          suggestions: suggestions,
          onSelect: _selectSuggestion,
        ),
      ),
    ];
  }

  Future<void> _openTabSwitcher() async {
    await showModalBottomSheet<void>(
      context: context,
      showDragHandle: true,
      isScrollControlled: true,
      builder: (context) => TabSwitcherSheet(
        workspace: widget.workspace,
        onTabSelected: _exitHome,
      ),
    );
  }

  /// Opens the `⋮` page-actions sheet and runs whichever action was picked.
  Future<void> _openPageActions() async {
    final workspace = widget.workspace;
    final action = await showModalBottomSheet<_PageAction>(
      context: context,
      showDragHandle: true,
      isScrollControlled: true,
      builder: (context) => _PageActionsSheet(
        canCopyUrl: workspace.hasPage && workspace.url.isNotEmpty,
        canUsePage: workspace.hasPage,
        pageZoom: workspace.pageZoom,
        canZoomIn: workspace.hasPage && workspace.canZoomIn,
        canZoomOut: workspace.hasPage && workspace.canZoomOut,
        detectedManifest: workspace.detectedManifest,
        savedApp: workspace.findAppForUrl(workspace.url),
        standalone: workspace.activeStandalone,
      ),
    );
    if (!mounted || action == null) {
      return;
    }
    switch (action) {
      case _PageAction.addApp:
        await _addOrEditApp(workspace);
      case _PageAction.toggleStandalone:
        workspace.setStandalone(!workspace.activeStandalone);
        _syncChrome();
      case _PageAction.copyUrl:
        await Clipboard.setData(ClipboardData(text: workspace.url));
        _showSnackBar('URL copied');
      case _PageAction.findInPage:
        _openFindBar();
      case _PageAction.zoomIn:
        await workspace.zoomIn();
      case _PageAction.zoomOut:
        await workspace.zoomOut();
      case _PageAction.resetZoom:
        await workspace.resetZoom();
      case _PageAction.clearSiteData:
        await _confirmClearSiteData();
    }
  }

  /// Opens the `Add App` / `Edit App` sheet and saves the result.
  ///
  /// The sheet is prefilled from the already-saved app when the current URL
  /// belongs to one; otherwise from the page's detected Web App Manifest (its
  /// `short_name`/`name`, `start_url`, icon and display mode), falling back to
  /// the page title and URL for a plain webpage. Saving adds the new App — or
  /// updates the saved one in place — and confirms it with a SnackBar.
  Future<void> _addOrEditApp(BrowserWorkspaceController workspace) async {
    final existing = workspace.findAppForUrl(workspace.url);
    final manifest = workspace.detectedManifest;
    final fallbackName = workspace.title.isNotEmpty
        ? workspace.title
        : formatBrowserDisplayUrl(workspace.url);
    final draft = await showModalBottomSheet<_AppDraft>(
      context: context,
      showDragHandle: true,
      isScrollControlled: true,
      builder: (context) => Padding(
        padding: EdgeInsets.only(
          bottom: MediaQuery.viewInsetsOf(context).bottom,
        ),
        child: _AddAppSheet(
          editing: existing != null,
          initialName:
              existing?.name ??
              manifest?.shortName ??
              manifest?.name ??
              fallbackName,
          initialUrl:
              existing?.startUrl ?? manifest?.startUrl ?? workspace.url,
          initialStandalone:
              existing?.standalone ?? manifest?.isStandalone ?? true,
          iconDataUrl: existing?.iconDataUrl ?? manifest?.iconDataUrl,
          themeColor: existing?.themeColor ?? manifest?.themeColor,
        ),
      ),
    );
    if (!mounted || draft == null) {
      return;
    }
    final app = WebAppEntry(
      id: existing?.id ?? 'app-${DateTime.now().microsecondsSinceEpoch}',
      name: draft.name,
      startUrl: draft.startUrl,
      iconDataUrl: existing?.iconDataUrl ?? manifest?.iconDataUrl,
      themeColor: existing?.themeColor ?? manifest?.themeColor,
      standalone: draft.standalone,
      createdAt: existing?.createdAt ?? DateTime.now(),
    );
    if (existing != null) {
      await workspace.updateApp(app);
    } else {
      await workspace.addApp(app);
    }
    if (!mounted) {
      return;
    }
    _showSnackBar(existing != null ? 'App updated' : 'App added');
  }

  void _showSnackBar(String message) {
    final messenger = ScaffoldMessenger.maybeOf(context);
    messenger
      ?..hideCurrentSnackBar()
      ..showSnackBar(
        SnackBar(content: Text(message), duration: const Duration(seconds: 2)),
      );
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

  /// Opens the Rename bookmark dialog for [bookmark] and, when the user saves a
  /// new title, renames the bookmark in place. A cancelled dialog (or one that
  /// returns no title) leaves the bookmark alone.
  Future<void> _renameBookmark(BrowserBookmark bookmark) async {
    final newTitle = await showDialog<String>(
      context: context,
      builder: (context) =>
          _RenameBookmarkDialog(initialTitle: bookmark.title),
    );
    if (!mounted || newTitle == null) {
      return;
    }
    await widget.workspace.renameBookmark(bookmark.url, newTitle);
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
    // Rebuild on every tick of the collapse animation so the reserved height of
    // the AppBar (and the bottom bar) follows the bars' visible portion.
    return ListenableBuilder(
      listenable: _chromeController,
      builder: (context, _) {
        final size = _chromeController.value;
        return ListenableBuilder(
          listenable: workspace,
          builder: (context, _) {
            // A Standalone web app drops the whole browser chrome so the view
            // fills the safe-area viewport; a compact floating pill keeps the
            // app escapable.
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
                          listenable: workspace,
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
                            child: _ChromeRevealStrip(onTap: _expandChrome),
                          ),
                        ),
                      if (standalone)
                        Positioned(
                          left: 0,
                          right: 0,
                          bottom: 0,
                          child: Center(
                            child: _StandalonePill(
                              onHome: _standaloneHome,
                              onReload: () => unawaited(_reloadActive()),
                              onShowBars: _showBrowserBars,
                            ),
                          ),
                        ),
                    ],
                  ),
                ),
              ),
              bottomNavigationBar: standalone
                  ? null
                  : _chromeBottomBar(
                      ListenableBuilder(
                        listenable: workspace,
                        builder: (context, _) => _toolbar(context),
                      ),
                      size,
                    ),
            );
          },
        );
      },
    );
  }

  /// Leaves Standalone mode and brings the Browser Home / Launcher back, the
  /// pill's `Home` action.
  void _standaloneHome() {
    widget.workspace.setStandalone(false);
    setState(() => _homeVisible = true);
    _syncChrome();
  }

  /// Leaves Standalone mode but keeps the current page, restoring the browser
  /// bars, the pill's `Show browser bar` action.
  void _showBrowserBars() {
    widget.workspace.setStandalone(false);
    _syncChrome();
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
    // room button, the bookmark star and the reload control all step aside so
    // the URL field can span the whole top bar, with a compact `Cancel` on the
    // right (the iOS editing layout). This also stops the field from being
    // squeezed into a handful of points while the selection handles are up.
    final editing = _addressEditing;
    return AppBar(
        automaticallyImplyLeading: false,
        leading: editing
            ? null
            : IconButton(
                tooltip: 'Room',
                icon: const Icon(Icons.arrow_back_rounded),
                onPressed: () => Navigator.of(context).maybePop(),
              ),
        titleSpacing: 0,
        title: ListenableBuilder(
          listenable: workspace,
          builder: (context, _) => _AddressBar(
            controller: _addressController,
            focusNode: _addressFocus,
            url: workspace.url,
            accent: widget.palette.accentFor(Theme.of(context).brightness),
            editing: editing,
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
                  listenable: workspace,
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
                              ),
                            )
                          : null,
                    );
                  },
                ),
                ListenableBuilder(
                  listenable: workspace,
                  builder: (context, _) => IconButton(
                    tooltip: workspace.isLoading
                        ? 'Stop loading'
                        : 'Reload page',
                    visualDensity: VisualDensity.compact,
                    icon: Icon(
                      workspace.isLoading
                          ? Icons.close_rounded
                          : Icons.refresh_rounded,
                    ),
                    onPressed: !workspace.hasPage
                        ? null
                        : () => unawaited(
                            workspace.isLoading
                                ? _stopActive()
                                : _reloadActive(),
                          ),
                  ),
                ),
              ],
        bottom: PreferredSize(
          preferredSize: const Size.fromHeight(2),
          child: ListenableBuilder(
            listenable: workspace,
            builder: (context, _) => SizedBox(
              height: 2,
              child: workspace.isLoading
                  ? LinearProgressIndicator(
                      minHeight: 2,
                      value: workspace.progress > 0 && workspace.progress < 1
                          ? workspace.progress
                          : null,
                    )
                  : null,
            ),
          ),
        ),
      );
  }

  Future<void> _reloadActive() async {
    final tab = widget.workspace.activeTab;
    if (tab != null) {
      await tab.reload();
    }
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
        return const Center(child: CircularProgressIndicator());
      case BrowserProxyStatus.unavailable:
        return _UnavailableState(
          message: workspace.unavailableMessage,
          onRetry: () => unawaited(workspace.ensureProxy()),
        );
      case BrowserProxyStatus.ready:
        final tabs = workspace.tabs;
        if (tabs.isEmpty) {
          return Stack(
            children: <Widget>[
              Positioned.fill(child: _home(context)),
              ..._suggestionOverlay(),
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
            child: Offstage(
              offstage: _homeShowing,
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
          ),
        ];
        if (_homeShowing) {
          // A blank new tab — or the Home button toggled over a live page —
          // shows the Home / Launcher over the tab's (kept-mounted) web view.
          children.add(Positioned.fill(child: _home(context)));
        }
        if (!_homeShowing && active.isConnecting) {
          // A fresh load that has not painted yet: a minimal connecting state
          // on the dark canvas, so the viewport never looks dead/frozen.
          children.add(
            Positioned.fill(
              key: const ValueKey('browser-connecting'),
              child: _ConnectingOverlay(host: _connectingHost(active)),
            ),
          );
        }
        final error = _homeShowing ? null : active.lastError;
        if (error != null) {
          // A provisional failure often arrives with an empty URL (the web
          // view's `url` is still nil), so fall back to the address the tab is
          // on — host extraction must never see "".
          final failingUrl = error.url.isNotEmpty ? error.url : active.url;
          final offlineNode =
              browserOfflineNodeName(failingUrl, workspace.nodes);
          children.add(
            Positioned.fill(
              key: const ValueKey('browser-error'),
              child: _LoadErrorView(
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
              ),
            ),
          );
        }
        if (_findVisible && active.hasPage && !_homeShowing) {
          // Directly beneath the AppBar, over the page.
          children.add(
            Positioned(
              key: const ValueKey('find-in-page-bar'),
              left: 0,
              right: 0,
              top: 0,
              child: _FindInPageBar(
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
        children.addAll(_suggestionOverlay());
        return Stack(children: children);
    }
  }

  Widget _home(BuildContext context) {
    final theme = Theme.of(context);
    final nodes = _onlineNodes;
    final apps = widget.workspace.apps;
    final bookmarks = widget.workspace.bookmarks;
    final recents = widget.workspace.recentUrls;
    return ColoredBox(
      key: const ValueKey('browser-home-surface'),
      color: theme.scaffoldBackgroundColor,
      child: ListView(
        padding: const EdgeInsets.fromLTRB(18, 16, 18, 32),
      children: [
        if (apps.isNotEmpty) ...[
          const TunnSectionLabel('Apps'),
          const SizedBox(height: 12),
          _AppsGrid(
            apps: apps,
            onOpen: _openAppFromHome,
            onLongPress: (app) => unawaited(_showAppActions(app)),
          ),
          const SizedBox(height: 22),
        ],
        if (bookmarks.isNotEmpty) ...[
          const TunnSectionLabel('Bookmarks'),
          const SizedBox(height: 10),
          for (final bookmark in bookmarks) ...[
            _BookmarkTile(
              bookmark: bookmark,
              onTap: () => _openUrlFromHome(bookmark.url),
              onRename: () => unawaited(_renameBookmark(bookmark)),
              onRemove: () =>
                  unawaited(widget.workspace.removeBookmark(bookmark.url)),
            ),
            const SizedBox(height: 8),
          ],
          const SizedBox(height: 20),
        ],
        const TunnSectionLabel('Nodes'),
        const SizedBox(height: 10),
        if (nodes.isEmpty)
          Text(
            'No nodes are online in this room yet.',
            style: theme.textTheme.bodyMedium?.copyWith(
              color: theme.colorScheme.onSurfaceVariant,
            ),
          )
        else
          for (final node in nodes) ...[
            _NodeLaunchTile(
              node: node,
              onTap: () => unawaited(_launchNode(node)),
            ),
            const SizedBox(height: 8),
          ],
        const SizedBox(height: 20),
        Row(
          children: [
            const TunnSectionLabel('Recent'),
            const Spacer(),
            if (recents.isNotEmpty)
              TextButton(
                onPressed: () => unawaited(widget.workspace.clearRecents()),
                // A compact button keeps the `Recent` header the same height as
                // the `Bookmarks` / `Nodes` labels, so the section spacing
                // above and below stays even. Clearing the history is a
                // secondary, destructive action, so it is muted rather than
                // accented.
                style: TextButton.styleFrom(
                  foregroundColor: theme.colorScheme.onSurfaceVariant,
                  visualDensity: VisualDensity.compact,
                  tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  minimumSize: Size.zero,
                  padding: const EdgeInsets.symmetric(horizontal: 8),
                ),
                child: const Text('Clear'),
              ),
          ],
        ),
        const SizedBox(height: 10),
        if (recents.isEmpty)
          Text(
            'Nothing yet — type an address above or pick a node.',
            style: theme.textTheme.bodyMedium?.copyWith(
              color: theme.colorScheme.onSurfaceVariant,
            ),
          )
        else
          for (final url in recents) ...[
            _RecentTile(
              url: url,
              onTap: () => _openUrlFromHome(url),
              onRemove: () => unawaited(widget.workspace.removeRecent(url)),
            ),
            const SizedBox(height: 8),
          ],
      ],
      ),
    );
  }

  /// Opens [url] from the Home overlay: leaves Home first so the navigation is
  /// visible at once, then loads it in the active tab.
  void _openUrlFromHome(String url) {
    _exitHome();
    unawaited(widget.workspace.openUrl(url));
  }

  /// Opens the saved [app] from the Home overlay, honouring its Standalone
  /// flag, and leaves Home so the app lands full-screen when it asked for it.
  void _openAppFromHome(WebAppEntry app) {
    _exitHome();
    unawaited(widget.workspace.openApp(app));
  }

  /// The long-press actions for a saved App tile: `Open`, `Edit` (the Add App
  /// sheet, prefilled) and `Remove`.
  Future<void> _showAppActions(WebAppEntry app) async {
    final action = await showModalBottomSheet<_AppAction>(
      context: context,
      showDragHandle: true,
      builder: (context) => _AppActionsSheet(app: app),
    );
    if (!mounted || action == null) {
      return;
    }
    switch (action) {
      case _AppAction.open:
        _openAppFromHome(app);
      case _AppAction.edit:
        await _editApp(app);
      case _AppAction.remove:
        await widget.workspace.removeApp(app.id);
        if (mounted) {
          _showSnackBar('${app.name} removed');
        }
    }
  }

  /// Opens the Add App sheet prefilled from the saved [app] and writes the
  /// edited values back, keeping its id and slot.
  Future<void> _editApp(WebAppEntry app) async {
    final draft = await showModalBottomSheet<_AppDraft>(
      context: context,
      showDragHandle: true,
      isScrollControlled: true,
      builder: (context) => Padding(
        padding: EdgeInsets.only(
          bottom: MediaQuery.viewInsetsOf(context).bottom,
        ),
        child: _AddAppSheet(
          editing: true,
          initialName: app.name,
          initialUrl: app.startUrl,
          initialStandalone: app.standalone,
          iconDataUrl: app.iconDataUrl,
          themeColor: app.themeColor,
        ),
      ),
    );
    if (!mounted || draft == null) {
      return;
    }
    await widget.workspace.updateApp(
      WebAppEntry(
        id: app.id,
        name: draft.name,
        startUrl: draft.startUrl,
        iconDataUrl: app.iconDataUrl,
        themeColor: app.themeColor,
        standalone: draft.standalone,
        createdAt: app.createdAt,
      ),
    );
  }

  Widget _tabView(BrowserTab tab, TunnSocksEndpoint? endpoint) {
    final native = tab.nativeController;
    if (native == null || endpoint == null) {
      return const _UnsupportedBrowserBody();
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
      child: BottomAppBar(
        height: 56,
        padding: EdgeInsets.zero,
        child: Row(
          children: [
            const SizedBox(width: 4),
            IconButton(
              tooltip: 'Back',
              icon: const Icon(Icons.arrow_back_ios_new_rounded),
              onPressed: workspace.canGoBack
                  ? () => unawaited(workspace.activeTab!.goBack())
                  : null,
            ),
            IconButton(
              tooltip: 'Forward',
              icon: const Icon(Icons.arrow_forward_ios_rounded),
              onPressed: workspace.canGoForward
                  ? () => unawaited(workspace.activeTab!.goForward())
                  : null,
            ),
            _TabCountButton(
              count: workspace.tabCount,
              onPressed: () => unawaited(_openTabSwitcher()),
            ),
            const Spacer(),
            _HomeButton(
              active: _homeShowing,
              onPressed: _toggleHome,
            ),
            IconButton(
              tooltip: 'More',
              icon: const Icon(Icons.more_vert_rounded),
              onPressed: () => unawaited(_openPageActions()),
            ),
            const SizedBox(width: 8),
          ],
        ),
      ),
    );
  }
}

/// The actions the page-actions (`⋮`) sheet can pop.
enum _PageAction {
  addApp,
  toggleStandalone,
  copyUrl,
  findInPage,
  zoomIn,
  zoomOut,
  resetZoom,
  clearSiteData,
}

/// The compact `⋮` page-actions sheet: add / edit the page's saved App, toggle
/// Standalone full-screen mode, copy the current URL, find in page, step the
/// page zoom up / down / back to 100%, or clear the site data. Each tile pops
/// its [_PageAction] (or is disabled when the page has nothing to act on).
class _PageActionsSheet extends StatelessWidget {
  const _PageActionsSheet({
    required this.canCopyUrl,
    required this.canUsePage,
    required this.pageZoom,
    required this.canZoomIn,
    required this.canZoomOut,
    required this.detectedManifest,
    required this.savedApp,
    required this.standalone,
  });

  /// Whether there is a non-empty URL to copy.
  final bool canCopyUrl;

  /// Whether the active tab has a page (find / zoom / app need one).
  final bool canUsePage;

  /// The active tab's current page zoom (1.0 is 100%).
  final double pageZoom;

  /// Whether zooming in / out is still possible.
  final bool canZoomIn;
  final bool canZoomOut;

  /// The manifest the current page declared, or null — badges the `Add App`
  /// row and prefills the save sheet.
  final DetectedWebAppManifest? detectedManifest;

  /// The saved App the current URL already belongs to, or null — swaps the
  /// `Add App` row for `App saved`.
  final WebAppEntry? savedApp;

  /// Whether the active tab is already in Standalone full-screen mode.
  final bool standalone;

  /// The label the detected manifest offers for the `Add App` row, preferring
  /// its `short_name`.
  String get _manifestLabel =>
      detectedManifest?.shortName ?? detectedManifest?.name ?? '';

  /// The zoom rendered as a whole percent, e.g. `100%`.
  String get _zoomLabel => '${(pageZoom * 100).round()}%';

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final danger = theme.colorScheme.error;
    final accent = theme.colorScheme.primary;
    final saved = savedApp;
    return SafeArea(
      child: SingleChildScrollView(
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            // The `Add App` / `App saved` row leads the sheet: a page that
            // declared a manifest is badged with its name, so it is the obvious
            // one-tap action.
            ListTile(
            key: const ValueKey('page-action-add-app'),
            enabled: canUsePage,
            leading: Icon(
              saved != null
                  ? Icons.check_circle_rounded
                  : Icons.add_to_home_screen_rounded,
              color: saved != null ? accent : null,
            ),
            title: Text(saved != null ? 'App saved' : 'Add App'),
            subtitle: saved != null
                ? Text(
                    saved.name,
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: theme.colorScheme.onSurfaceVariant,
                    ),
                  )
                : detectedManifest != null
                ? Text(
                    'Detected: $_manifestLabel',
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: accent,
                    ),
                  )
                : null,
            trailing: detectedManifest != null && saved == null
                ? Icon(Icons.auto_awesome_rounded, size: 18, color: accent)
                : null,
            onTap: canUsePage
                ? () => Navigator.of(context).pop(_PageAction.addApp)
                : null,
          ),
          const Divider(
            key: ValueKey('page-actions-app-divider'),
            height: 1,
            indent: 16,
            endIndent: 16,
          ),
          ListTile(
            enabled: canUsePage,
            leading: const Icon(Icons.link_rounded),
            title: const Text('Copy URL'),
            onTap: canCopyUrl
                ? () => Navigator.of(context).pop(_PageAction.copyUrl)
                : null,
          ),
          ListTile(
            enabled: canUsePage,
            leading: const Icon(Icons.search_rounded),
            title: const Text('Find in page'),
            onTap: canUsePage
                ? () => Navigator.of(context).pop(_PageAction.findInPage)
                : null,
          ),
          ListTile(
            enabled: canUsePage,
            leading: const Icon(Icons.text_fields_rounded),
            title: const Text('Page zoom'),
            trailing: _ZoomStepper(
              label: _zoomLabel,
              canReset: canUsePage,
              canZoomIn: canUsePage && canZoomIn,
              canZoomOut: canUsePage && canZoomOut,
              onZoomOut: () => Navigator.of(context).pop(_PageAction.zoomOut),
              onReset: () => Navigator.of(context).pop(_PageAction.resetZoom),
              onZoomIn: () => Navigator.of(context).pop(_PageAction.zoomIn),
            ),
            onTap: canUsePage
                ? () => Navigator.of(context).pop(_PageAction.resetZoom)
                : null,
          ),
          ListTile(
            key: const ValueKey('page-action-standalone'),
            enabled: canUsePage,
            leading: Icon(
              standalone
                  ? Icons.fullscreen_exit_rounded
                  : Icons.fullscreen_rounded,
            ),
            title: Text(
              standalone ? 'Exit standalone mode' : 'Standalone full-screen',
            ),
            onTap: canUsePage
                ? () =>
                      Navigator.of(context).pop(_PageAction.toggleStandalone)
                : null,
          ),
          const Divider(
            key: ValueKey('page-actions-divider'),
            height: 1,
            indent: 16,
            endIndent: 16,
          ),
          ListTile(
            leading: Icon(Icons.delete_outline_rounded, color: danger),
            title: Text(
              'Clear site data',
              key: const ValueKey('clear-site-data-label'),
              style: TextStyle(color: danger),
            ),
            onTap: () => Navigator.of(context).pop(_PageAction.clearSiteData),
          ),
          const SizedBox(height: 8),
        ],
        ),
      ),
    );
  }
}

/// The `A− / 100% / A+` page-zoom stepper: a bounded, bordered pill of two
/// round 40×40 controls around a compact percentage, so the zoom controls read
/// as buttons with comfortable touch targets rather than unbounded floating
/// text. The percentage stays legible without competing with the buttons.
class _ZoomStepper extends StatelessWidget {
  const _ZoomStepper({
    required this.label,
    required this.canReset,
    required this.canZoomIn,
    required this.canZoomOut,
    required this.onZoomOut,
    required this.onReset,
    required this.onZoomIn,
  });

  /// The zoom rendered as a whole percent, e.g. `100%`.
  final String label;
  final bool canReset;
  final bool canZoomIn;
  final bool canZoomOut;
  final VoidCallback onZoomOut;
  final VoidCallback onReset;
  final VoidCallback onZoomIn;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return Container(
      key: const ValueKey('page-zoom-stepper'),
      padding: const EdgeInsets.all(2),
      decoration: BoxDecoration(
        color: scheme.surfaceContainerHighest,
        borderRadius: BorderRadius.circular(999),
        border: Border.all(color: scheme.outlineVariant),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          _ZoomStepButton(
            tooltip: 'Zoom out',
            icon: Icons.text_decrease_rounded,
            onPressed: canZoomOut ? onZoomOut : null,
          ),
          TextButton(
            key: const ValueKey('page-zoom-reset'),
            onPressed: canReset ? onReset : null,
            style: TextButton.styleFrom(
              minimumSize: const Size(48, 40),
              padding: const EdgeInsets.symmetric(horizontal: 8),
              tapTargetSize: MaterialTapTargetSize.shrinkWrap,
              visualDensity: VisualDensity.compact,
            ),
            child: Text(
              label,
              key: const ValueKey('page-zoom-label'),
              style: theme.textTheme.labelLarge,
            ),
          ),
          _ZoomStepButton(
            tooltip: 'Zoom in',
            icon: Icons.text_increase_rounded,
            onPressed: canZoomIn ? onZoomIn : null,
          ),
        ],
      ),
    );
  }
}

/// One 40×40 control of the [_ZoomStepper]'s bounded pill.
class _ZoomStepButton extends StatelessWidget {
  const _ZoomStepButton({
    required this.tooltip,
    required this.icon,
    required this.onPressed,
  });

  final String tooltip;
  final IconData icon;
  final VoidCallback? onPressed;

  @override
  Widget build(BuildContext context) {
    return IconButton(
      tooltip: tooltip,
      icon: Icon(icon, size: 20),
      onPressed: onPressed,
      style: IconButton.styleFrom(
        minimumSize: const Size(40, 40),
        padding: EdgeInsets.zero,
        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
      ),
    );
  }
}

/// The inline find-in-page bar: a query field, the `active/total` match counter,
/// previous/next steppers, and a close button.
class _FindInPageBar extends StatelessWidget {
  const _FindInPageBar({
    required this.controller,
    required this.focusNode,
    required this.result,
    required this.onChanged,
    required this.onPrevious,
    required this.onNext,
    required this.onClose,
  });

  final TextEditingController controller;
  final FocusNode focusNode;
  final BrowserFindResult result;
  final ValueChanged<String> onChanged;
  final VoidCallback onPrevious;
  final VoidCallback onNext;
  final VoidCallback onClose;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Material(
      color: theme.colorScheme.surfaceContainerHighest,
      elevation: 2,
      child: Padding(
        padding: const EdgeInsets.fromLTRB(10, 6, 6, 6),
        child: Row(
          children: [
            Expanded(
              child: TextField(
                key: const ValueKey('find-in-page-field'),
                controller: controller,
                focusNode: focusNode,
                autocorrect: false,
                enableSuggestions: false,
                textInputAction: TextInputAction.search,
                onChanged: onChanged,
                onSubmitted: (_) => onNext(),
                decoration: const InputDecoration(
                  isDense: true,
                  hintText: 'Find in page',
                  prefixIcon: Icon(Icons.search_rounded, size: 18),
                  prefixIconConstraints: BoxConstraints(minWidth: 36),
                  border: OutlineInputBorder(),
                ),
              ),
            ),
            const SizedBox(width: 8),
            Text(
              result.label,
              key: const ValueKey('find-in-page-counter'),
              style: theme.textTheme.labelLarge,
            ),
            IconButton(
              tooltip: 'Previous match',
              icon: const Icon(Icons.keyboard_arrow_up_rounded),
              onPressed: onPrevious,
            ),
            IconButton(
              tooltip: 'Next match',
              icon: const Icon(Icons.keyboard_arrow_down_rounded),
              onPressed: onNext,
            ),
            IconButton(
              tooltip: 'Close find',
              icon: const Icon(Icons.close_rounded),
              onPressed: onClose,
            ),
          ],
        ),
      ),
    );
  }
}

/// The subtle strip shown at the top of the page while the chrome is collapsed.
/// Tapping it brings the AppBar and the bottom toolbar back, so the chrome is
/// always restorable — even on a page that cannot scroll.
class _ChromeRevealStrip extends StatelessWidget {
  const _ChromeRevealStrip({required this.onTap});

  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Padding(
      padding: const EdgeInsets.only(top: 6),
      child: Tooltip(
        message: 'Show browser controls',
        child: InkWell(
          key: const ValueKey('chrome-reveal-strip'),
          onTap: onTap,
          borderRadius: BorderRadius.circular(12),
          child: Container(
            width: 46,
            height: 22,
            alignment: Alignment.center,
            decoration: BoxDecoration(
              color: theme.colorScheme.surfaceContainerHighest.withValues(
                alpha: 0.85,
              ),
              borderRadius: BorderRadius.circular(12),
              border: Border.all(color: theme.colorScheme.outlineVariant),
            ),
            child: Icon(
              Icons.keyboard_arrow_down_rounded,
              size: 18,
              color: theme.colorScheme.onSurfaceVariant,
            ),
          ),
        ),
      ),
    );
  }
}

/// The bottom-bar tab count: a rounded square showing how many tabs are open.
/// Tapping it opens the [TabSwitcherSheet].
class _TabCountButton extends StatelessWidget {
  const _TabCountButton({required this.count, required this.onPressed});

  final int count;
  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Padding(
      padding: const EdgeInsets.symmetric(horizontal: 4),
      child: Tooltip(
        message: 'Tabs',
        child: InkWell(
          onTap: onPressed,
          borderRadius: BorderRadius.circular(10),
          child: Container(
            width: 34,
            height: 30,
            alignment: Alignment.center,
            decoration: BoxDecoration(
              border: Border.all(color: theme.colorScheme.outline),
              borderRadius: BorderRadius.circular(10),
            ),
            child: Text(
              '$count',
              style: theme.textTheme.labelLarge?.copyWith(
                fontWeight: FontWeight.w700,
              ),
            ),
          ),
        ),
      ),
    );
  }
}

/// The mobile tab switcher: every open tab (title + host/URL, active tab
/// highlighted, a close button each, swipe-left to close) and a `New tab`
/// action, with a `Close all` action in the header. Closing a tab that had a
/// URL offers a brief `Undo` SnackBar that reopens it in its old slot.
class TabSwitcherSheet extends StatelessWidget {
  const TabSwitcherSheet({
    required this.workspace,
    this.onTabSelected,
    super.key,
  });

  final BrowserWorkspaceController workspace;

  /// Called when the user picks a tab (or opens a new one), so the page can
  /// leave the Home overlay and land straight on the chosen page.
  final VoidCallback? onTabSelected;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return ListenableBuilder(
      listenable: workspace,
      builder: (context, _) {
        final tabs = workspace.tabs;
        final activeId = workspace.activeTab?.id;
        return SafeArea(
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              Padding(
                padding: const EdgeInsets.fromLTRB(18, 4, 8, 10),
                child: Row(
                  children: [
                    const TunnSectionLabel('Tabs'),
                    const Spacer(),
                    // `Close all` is only meaningful with more than one tab
                    // open — with a single tab the row's own `×` says the same
                    // thing — and it is the destructive bulk action, so it is
                    // tinted with the danger colour rather than the accent.
                    if (workspace.tabCount > 1)
                      TextButton(
                        key: const ValueKey('close-all-tabs'),
                        onPressed: () => unawaited(_closeAll(context)),
                        // Compact, so the header keeps the label's own height;
                        // the right inset lines the text up with the rows'
                        // trailing `×`.
                        style: TextButton.styleFrom(
                          foregroundColor: theme.colorScheme.error,
                          visualDensity: VisualDensity.compact,
                          tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                          minimumSize: Size.zero,
                          padding: const EdgeInsets.symmetric(horizontal: 8),
                        ),
                        child: const Text('Close all'),
                      ),
                  ],
                ),
              ),
              if (tabs.isEmpty)
                const Padding(
                  padding: EdgeInsets.fromLTRB(18, 0, 18, 12),
                  child: Text('No open tabs.'),
                )
              else
                for (final tab in tabs)
                  Dismissible(
                    key: ValueKey('dismiss-${tab.id}'),
                    direction: DismissDirection.endToStart,
                    onDismissed: (_) => unawaited(_closeTab(context, tab)),
                    background: const _RemoveBackground(
                      alignment: Alignment.centerRight,
                    ),
                    child: ListTile(
                      key: ValueKey('tab-row-${tab.id}'),
                      // The right inset matches the header's, so every row's
                      // trailing `×` sits in the same column as `Close all`.
                      contentPadding: const EdgeInsets.only(left: 16, right: 8),
                      selected: tab.id == activeId,
                      leading: Icon(
                        tab.id == activeId
                            ? Icons.check_circle_rounded
                            : Icons.public_rounded,
                        color:
                            tab.id == activeId ? theme.colorScheme.primary : null,
                      ),
                      title: Text(
                        _tabTitle(tab),
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: tab.id == activeId
                            ? theme.textTheme.bodyLarge?.copyWith(
                                color: theme.colorScheme.primary,
                                fontWeight: FontWeight.w600,
                              )
                            : null,
                      ),
                      // The URL is secondary information: always muted, even on
                      // the accented active row, and stripped of its scheme.
                      subtitle: Text(
                        _tabSubtitle(tab),
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: theme.textTheme.bodySmall?.copyWith(
                          color: theme.colorScheme.onSurfaceVariant,
                        ),
                      ),
                      onTap: () {
                        workspace.switchTab(tab.id);
                        onTabSelected?.call();
                        Navigator.of(context).pop();
                      },
                      trailing: _TabCloseButton(
                        onPressed: () => unawaited(_closeTab(context, tab)),
                      ),
                    ),
                  ),
              ListTile(
                leading: const Icon(Icons.add_rounded),
                title: const Text('New tab'),
                onTap: () {
                  workspace.newTab();
                  onTabSelected?.call();
                  Navigator.of(context).pop();
                },
              ),
              const SizedBox(height: 8),
            ],
          ),
        );
      },
    );
  }

  /// Closes [tab]. The switcher is dismissed so the page (and its `Undo`
  /// SnackBar) is visible behind it; when the closed tab had a URL, a brief
  /// `Undo` action reopens it at the slot it just left.
  Future<void> _closeTab(BuildContext context, BrowserTab tab) async {
    final url = tab.url;
    final index = workspace.tabs.indexOf(tab);
    final label = _tabTitle(tab);
    final messenger = ScaffoldMessenger.maybeOf(context);
    Navigator.of(context).pop();
    await workspace.closeTab(tab.id);
    if (url.isEmpty) {
      return;
    }
    messenger
      ?..hideCurrentSnackBar()
      ..showSnackBar(
        SnackBar(
          content: Text('Closed $label'),
          action: SnackBarAction(
            label: 'Undo',
            onPressed: () => workspace.reopenTab(url: url, index: index),
          ),
        ),
      );
  }

  /// Closes every tab. With more than one open, a brief confirmation guards the
  /// bulk action; a single tab closes directly. The switcher is dismissed
  /// afterwards.
  Future<void> _closeAll(BuildContext context) async {
    final count = workspace.tabCount;
    if (count == 0) {
      return;
    }
    final navigator = Navigator.of(context);
    if (count > 1) {
      final confirmed = await showDialog<bool>(
        context: context,
        builder: (context) => AlertDialog(
          title: Text('Close $count tabs?'),
          actions: [
            TextButton(
              onPressed: () => Navigator.of(context).pop(false),
              child: const Text('Cancel'),
            ),
            FilledButton(
              onPressed: () => Navigator.of(context).pop(true),
              child: const Text('Close all'),
            ),
          ],
        ),
      );
      if (confirmed != true) {
        return;
      }
    }
    await workspace.closeAllTabs();
    navigator.pop();
  }

  static String _tabTitle(BrowserTab tab) {
    if (tab.title.isNotEmpty) {
      return tab.title;
    }
    final host = browserHostOf(tab.url);
    return host ?? 'New tab';
  }

  /// The muted second line for [tab]: the clean, scheme-stripped URL, or
  /// `Start page` for a blank tab — never the raw `about:blank`.
  static String _tabSubtitle(BrowserTab tab) {
    final url = tab.url;
    if (url.isEmpty) {
      return 'Start page';
    }
    return formatBrowserDisplayUrl(url);
  }
}

/// The tab switcher's trailing close control: a 40×40 tap target whose glyph
/// sits in the same right-edge column as the header's `Close all`.
class _TabCloseButton extends StatelessWidget {
  const _TabCloseButton({required this.onPressed});

  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return SizedBox(
      width: 40,
      height: 40,
      child: IconButton(
        tooltip: 'Close tab',
        icon: const Icon(Icons.close_rounded),
        onPressed: onPressed,
        style: IconButton.styleFrom(
          foregroundColor: theme.colorScheme.onSurfaceVariant,
          padding: EdgeInsets.zero,
          tapTargetSize: MaterialTapTargetSize.shrinkWrap,
        ),
      ),
    );
  }
}

/// The editable address bar.
///
/// While it is blurred it renders as a read-only, input-styled display of the
/// current address in its clean host form ([formatBrowserDisplayUrl]) that
/// ellipsizes at the right edge instead of hard-clipping mid-character; tapping
/// it focuses the bar. While it is focused it becomes the editable field
/// showing the full URL, with a clear button, so the whole bar is available for
/// typing.
///
/// Its leading icon says where the current URL points: the room tunnel
/// (`*.tunn`), a secure public site (`https://`), or the open web.
class _AddressBar extends StatelessWidget {
  const _AddressBar({
    required this.controller,
    required this.focusNode,
    required this.url,
    required this.accent,
    required this.editing,
    required this.onTap,
    required this.onSubmitted,
    required this.onChanged,
  });

  final TextEditingController controller;
  final FocusNode focusNode;
  final String url;
  final Color accent;

  /// Whether the bar is in its editable form (the page drives this, because the
  /// field's focus node is not attached while the read-only display shows).
  final bool editing;

  /// Enters the editable form (tapping the read-only display).
  final VoidCallback onTap;
  final ValueChanged<String> onSubmitted;

  /// Called when the user edits the field (never for a programmatic swap), so
  /// the page can start filtering the suggestions.
  final ValueChanged<String> onChanged;

  bool get _isTunnel {
    final host = browserHostOf(url);
    return host != null && host.endsWith('.tunn');
  }

  IconData get _prefixIcon {
    if (_isTunnel) {
      return Icons.vpn_lock_rounded;
    }
    if (url.toLowerCase().startsWith('https://')) {
      return Icons.lock_outline_rounded;
    }
    return Icons.language_rounded;
  }

  @override
  Widget build(BuildContext context) {
    // Rebuild on the text change, so the read-only display keeps in step with
    // the active tab (and the clear button appears only while there is
    // something to clear — a `SizedBox.shrink()` would still reserve the suffix
    // constraint's width, which would keep clipping the port).
    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        return Padding(
          padding: const EdgeInsets.symmetric(vertical: 4),
          child: editing ? _editableField(context) : _displayField(context),
        );
      },
    );
  }

  /// The editing form: the full URL in a bordered field with a clear button,
  /// tall enough that the iOS selection handles stay clear of the focus border.
  Widget _editableField(BuildContext context) {
    return TextField(
      key: const ValueKey('address-field'),
      controller: controller,
      focusNode: focusNode,
      // The field is only built once the user asks to edit, so it takes focus
      // itself; the page's focus listener then selects the whole URL.
      autofocus: true,
      keyboardType: TextInputType.url,
      textInputAction: TextInputAction.go,
      autocorrect: false,
      enableSuggestions: false,
      onChanged: onChanged,
      onSubmitted: onSubmitted,
      decoration: InputDecoration(
        isDense: true,
        // Roomy vertical padding keeps the caret's iOS selection handles off
        // the focused border.
        contentPadding: const EdgeInsets.symmetric(
          horizontal: 12,
          vertical: 10,
        ),
        hintText: 'laptop:8080',
        prefixIcon: Icon(
          _prefixIcon,
          size: 18,
          color: _isTunnel ? accent : null,
        ),
        prefixIconConstraints: const BoxConstraints(minWidth: 38),
        border: OutlineInputBorder(
          borderRadius: BorderRadius.circular(10),
        ),
        suffixIcon: controller.text.isEmpty
            ? null
            : IconButton(
                tooltip: 'Clear',
                icon: const Icon(Icons.close_rounded, size: 18),
                onPressed: () {
                  controller.clear();
                  focusNode.requestFocus();
                },
              ),
        suffixIconConstraints: const BoxConstraints(minWidth: 38),
      ),
    );
  }

  /// The read-only form: the address on a single line, styled like the input it
  /// stands in for. The line ellipsizes so `host.tunn:port` never reads as a
  /// clipped half-glyph on a narrow phone. Tapping it opens the editor.
  Widget _displayField(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final fill =
        theme.inputDecorationTheme.fillColor ?? scheme.surfaceContainerHighest;
    final text = controller.text;
    return Material(
      key: const ValueKey('address-display'),
      color: fill,
      borderRadius: BorderRadius.circular(10),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: onTap,
        child: Container(
          height: 44,
          padding: const EdgeInsets.symmetric(horizontal: 12),
          decoration: BoxDecoration(
            borderRadius: BorderRadius.circular(10),
            border: Border.all(color: scheme.outlineVariant),
          ),
          child: Row(
            children: [
              Icon(
                _prefixIcon,
                size: 18,
                color: _isTunnel ? accent : scheme.onSurfaceVariant,
              ),
              const SizedBox(width: 8),
              Expanded(
                child: text.isEmpty
                    ? Text(
                        'laptop:8080',
                        key: const ValueKey('address-display-hint'),
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: theme.textTheme.bodyLarge?.copyWith(
                          color: scheme.onSurfaceVariant,
                        ),
                      )
                    : Text(
                        text,
                        key: const ValueKey('address-display-text'),
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: theme.textTheme.bodyLarge,
                      ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}

/// The address bar's autocomplete dropdown: the ranked suggestions, each a
/// compact two-line row (an icon for its source, a primary line, a secondary
/// line). Tapping a row calls [onSelect].
class _AddressSuggestions extends StatelessWidget {
  const _AddressSuggestions({
    required this.suggestions,
    required this.onSelect,
  });

  final List<BrowserAddressSuggestion> suggestions;
  final ValueChanged<BrowserAddressSuggestion> onSelect;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Material(
      color: theme.colorScheme.surfaceContainerHigh,
      elevation: 4,
      child: ConstrainedBox(
        constraints: const BoxConstraints(maxHeight: 320),
        child: ListView(
          shrinkWrap: true,
          padding: EdgeInsets.zero,
          children: [
            for (final suggestion in suggestions)
              ListTile(
                key: ValueKey(
                  'suggestion-${suggestion.kind.name}-${suggestion.url}',
                ),
                dense: true,
                leading: Icon(_iconFor(suggestion.kind), size: 20),
                title: Text(
                  suggestion.title,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: theme.textTheme.bodyMedium,
                ),
                subtitle: Text(
                  suggestion.subtitle,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: theme.textTheme.bodySmall?.copyWith(
                    color: theme.colorScheme.onSurfaceVariant,
                  ),
                ),
                onTap: () => onSelect(suggestion),
              ),
          ],
        ),
      ),
    );
  }

  static IconData _iconFor(BrowserSuggestionKind kind) {
    switch (kind) {
      case BrowserSuggestionKind.bookmark:
        return Icons.star_rounded;
      case BrowserSuggestionKind.recent:
        return Icons.history_rounded;
      case BrowserSuggestionKind.node:
        return Icons.vpn_lock_rounded;
    }
  }
}

/// One online node in the home state: tapping it opens the port picker.
class _NodeLaunchTile extends StatelessWidget {
  const _NodeLaunchTile({required this.node, required this.onTap});

  final RoomNode node;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      elevation: 0,
      color: theme.colorScheme.surfaceContainerHighest,
      child: ListTile(
        onTap: onTap,
        leading: const Icon(Icons.computer_rounded),
        title: Text(
          node.name,
          style: theme.textTheme.titleMedium?.copyWith(
            fontWeight: FontWeight.w600,
          ),
        ),
        subtitle: Text(
          node.platform.isEmpty ? 'online' : node.platform,
          maxLines: 1,
          overflow: TextOverflow.ellipsis,
        ),
        trailing: _TileTrailingSlot(
          key: ValueKey('node-trailing-${node.name}'),
          child: const Icon(Icons.public_rounded, size: 24),
        ),
      ),
    );
  }
}

/// One pinned bookmark in the home state: its title and host, tap to open,
/// swipe left or tap the star to unpin.
class _BookmarkTile extends StatelessWidget {
  const _BookmarkTile({
    required this.bookmark,
    required this.onTap,
    required this.onRename,
    required this.onRemove,
  });

  final BrowserBookmark bookmark;
  final VoidCallback onTap;
  final VoidCallback onRename;
  final VoidCallback onRemove;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Dismissible(
      key: ValueKey('bookmark-${bookmark.url}'),
      direction: DismissDirection.endToStart,
      onDismissed: (_) => onRemove(),
      background: const _RemoveBackground(alignment: Alignment.centerRight),
      child: Card(
        elevation: 0,
        color: theme.colorScheme.surfaceContainerHighest,
        child: ListTile(
          onTap: onTap,
          leading: Icon(
            Icons.push_pin_rounded,
            color: theme.colorScheme.primary,
          ),
          title: Text(
            bookmark.title,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            // Matches the Nodes card's title weight, so the two sections read
            // with one type hierarchy.
            style: theme.textTheme.titleMedium?.copyWith(
              fontWeight: FontWeight.w600,
            ),
          ),
          subtitle: Text(
            browserHostOf(bookmark.url) ?? bookmark.url,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: theme.textTheme.bodySmall?.copyWith(
              color: theme.colorScheme.onSurfaceVariant,
            ),
          ),
          trailing: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              IconButton(
                tooltip: 'Rename bookmark',
                icon: const Icon(Icons.edit_outlined),
                onPressed: onRename,
              ),
              IconButton(
                tooltip: 'Remove bookmark',
                icon: const Icon(Icons.star_rounded),
                onPressed: onRemove,
              ),
            ],
          ),
        ),
      ),
    );
  }
}

/// The Rename bookmark dialog: a title field pre-filled with the bookmark's
/// current title, selected so a keystroke replaces it, plus `Cancel` / `Save`.
/// Pops the trimmed title on save, or null when cancelled.
class _RenameBookmarkDialog extends StatefulWidget {
  const _RenameBookmarkDialog({required this.initialTitle});

  final String initialTitle;

  @override
  State<_RenameBookmarkDialog> createState() => _RenameBookmarkDialogState();
}

class _RenameBookmarkDialogState extends State<_RenameBookmarkDialog> {
  late final TextEditingController _controller = TextEditingController(
    text: widget.initialTitle,
  );

  @override
  void initState() {
    super.initState();
    // Pre-select the whole title so the user can type over it at once.
    _controller.selection = TextSelection(
      baseOffset: 0,
      extentOffset: widget.initialTitle.length,
    );
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  void _save() => Navigator.of(context).pop(_controller.text);

  @override
  Widget build(BuildContext context) {
    return AlertDialog(
      title: const Text('Rename bookmark'),
      content: TextField(
        controller: _controller,
        autofocus: true,
        textInputAction: TextInputAction.done,
        autocorrect: false,
        onSubmitted: (_) => _save(),
        decoration: const InputDecoration(labelText: 'Title'),
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.of(context).pop(),
          child: const Text('Cancel'),
        ),
        FilledButton(
          onPressed: _save,
          child: const Text('Save'),
        ),
      ],
    );
  }
}

/// One recent URL in the home state: tap to open, swipe left or tap the close
/// icon to drop it.
class _RecentTile extends StatelessWidget {
  const _RecentTile({
    required this.url,
    required this.onTap,
    required this.onRemove,
  });

  final String url;
  final VoidCallback onTap;
  final VoidCallback onRemove;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Dismissible(
      key: ValueKey('recent-$url'),
      direction: DismissDirection.endToStart,
      onDismissed: (_) => onRemove(),
      background: const _RemoveBackground(alignment: Alignment.centerRight),
      child: Card(
        elevation: 0,
        color: theme.colorScheme.surfaceContainerHighest,
        child: ListTile(
          onTap: onTap,
          leading: const Icon(Icons.history_rounded),
          title: Text(
            // The clean host form, so the list is not cluttered with schemes.
            formatBrowserDisplayUrl(url),
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: theme.textTheme.bodyMedium?.copyWith(fontFamily: 'monospace'),
          ),
          trailing: _TileTrailingSlot(
            child: IconButton(
              tooltip: 'Remove recent',
              // A dimmed, secondary grey — the tile's tap opens the URL, this
              // only drops it.
              icon: Icon(
                Icons.close_rounded,
                size: 24,
                color: theme.colorScheme.onSurfaceVariant,
              ),
              onPressed: onRemove,
              style: IconButton.styleFrom(
                padding: EdgeInsets.zero,
                tapTargetSize: MaterialTapTargetSize.shrinkWrap,
              ),
            ),
          ),
        ),
      ),
    );
  }
}

/// A fixed 40×40 trailing slot shared by the home cards, so every card's
/// trailing icon lands in the same right-edge column.
class _TileTrailingSlot extends StatelessWidget {
  const _TileTrailingSlot({required this.child, super.key});

  final Widget child;

  @override
  Widget build(BuildContext context) {
    return SizedBox(
      width: 40,
      height: 40,
      child: Center(child: child),
    );
  }
}

/// The remove background a swipe-left reveals behind a home tile.
class _RemoveBackground extends StatelessWidget {
  const _RemoveBackground({required this.alignment});

  final Alignment alignment;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Container(
      alignment: alignment,
      padding: const EdgeInsets.symmetric(horizontal: 20),
      decoration: BoxDecoration(
        color: theme.colorScheme.errorContainer,
        borderRadius: BorderRadius.circular(12),
      ),
      child: Icon(
        Icons.delete_outline_rounded,
        color: theme.colorScheme.onErrorContainer,
      ),
    );
  }
}

/// The node list shown by the toolbar's Nodes button.
class _NodesSheet extends StatelessWidget {
  const _NodesSheet({required this.nodes});

  final List<RoomNode> nodes;

  @override
  Widget build(BuildContext context) {
    return SafeArea(
      child: Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          const Padding(
            padding: EdgeInsets.fromLTRB(18, 4, 18, 10),
            child: TunnSectionLabel('Open a node'),
          ),
          if (nodes.isEmpty)
            const Padding(
              padding: EdgeInsets.fromLTRB(18, 0, 18, 24),
              child: Text('No nodes are online in this room yet.'),
            )
          else
            for (final node in nodes)
              ListTile(
                leading: const Icon(Icons.computer_rounded),
                title: Text(node.name),
                subtitle: Text(node.platform.isEmpty ? 'online' : node.platform),
                onTap: () => Navigator.of(context).pop(node),
              ),
          const SizedBox(height: 8),
        ],
      ),
    );
  }
}

/// The port picker for one node: quick chips plus a custom port field. Pops the
/// chosen port, or null when dismissed.
class BrowserPortSheet extends StatefulWidget {
  const BrowserPortSheet({
    required this.node,
    required this.ports,
    super.key,
  });

  final RoomNode node;
  final List<int> ports;

  @override
  State<BrowserPortSheet> createState() => _BrowserPortSheetState();
}

class _BrowserPortSheetState extends State<BrowserPortSheet> {
  final TextEditingController _portController = TextEditingController();

  @override
  void dispose() {
    _portController.dispose();
    super.dispose();
  }

  void _submitCustom() {
    final port = int.tryParse(_portController.text.trim());
    if (port == null || port <= 0 || port > 65535) {
      return;
    }
    Navigator.of(context).pop(port);
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return SafeArea(
      child: Padding(
        padding: const EdgeInsets.fromLTRB(18, 4, 18, 18),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Text(
              widget.node.name,
              style: theme.textTheme.titleMedium?.copyWith(
                fontWeight: FontWeight.w700,
              ),
            ),
            const SizedBox(height: 2),
            Text(
              'Pick a port to open http://${widget.node.name}.tunn:<port>',
              style: theme.textTheme.bodySmall?.copyWith(
                color: theme.colorScheme.onSurfaceVariant,
              ),
            ),
            const SizedBox(height: 14),
            Wrap(
              spacing: 8,
              runSpacing: 8,
              children: [
                for (final port in widget.ports)
                  ActionChip(
                    label: Text('$port'),
                    onPressed: () => Navigator.of(context).pop(port),
                  ),
              ],
            ),
            const SizedBox(height: 14),
            Row(
              children: [
                Expanded(
                  child: TextField(
                    controller: _portController,
                    keyboardType: TextInputType.number,
                    textInputAction: TextInputAction.go,
                    onSubmitted: (_) => _submitCustom(),
                    decoration: const InputDecoration(
                      isDense: true,
                      labelText: 'Custom port',
                      border: OutlineInputBorder(),
                    ),
                  ),
                ),
                const SizedBox(width: 10),
                FilledButton(
                  onPressed: _submitCustom,
                  child: const Text('Open'),
                ),
              ],
            ),
          ],
        ),
      ),
    );
  }
}

/// Shows the port picker for [node] and resolves with the chosen port, or null.
Future<int?> showBrowserPortSheet(
  BuildContext context, {
  required RoomNode node,
  required List<int> ports,
}) {
  return showModalBottomSheet<int>(
    context: context,
    isScrollControlled: true,
    showDragHandle: true,
    // Flutter's modal bottom sheet does not apply viewInsets on its own, so
    // pad by the keyboard height to keep the custom-port field above it.
    builder: (context) => Padding(
      padding: EdgeInsets.only(
        bottom: MediaQuery.viewInsetsOf(context).bottom,
      ),
      child: BrowserPortSheet(node: node, ports: ports),
    ),
  );
}

/// The full-page load-failure state shown over the web view: a subtle centred
/// icon, a concise headline, an actionable hint, `Retry` plus a `Nodes` escape,
/// and the muted technical detail. It uses the theme's surface colour, so a
/// failed navigation is a clean dark page rather than a blinding white
/// `WKWebView` under a crimson strip.
class _LoadErrorView extends StatelessWidget {
  const _LoadErrorView({
    required this.title,
    required this.hint,
    required this.message,
    required this.offline,
    required this.onRetry,
    required this.onNodes,
  });

  /// The concise headline, e.g. `Can't reach gpu.tunn` or `gpu is offline`.
  final String title;

  /// The actionable advice for the failure, or null when there is none.
  final String? hint;

  /// The technical error detail, shown muted beneath the actions.
  final String message;

  /// Whether the failing host is a room node the room reports as offline, which
  /// swaps the icon from a generic unreachable page to a severed connection.
  final bool offline;

  final VoidCallback onRetry;
  final VoidCallback onNodes;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final muted = theme.colorScheme.onSurfaceVariant;
    return ColoredBox(
      color: theme.colorScheme.surface,
      child: Center(
        child: SingleChildScrollView(
          padding: const EdgeInsets.symmetric(horizontal: 28, vertical: 24),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              Icon(
                offline ? Icons.wifi_off_rounded : Icons.cloud_off_rounded,
                size: 44,
                color: muted,
              ),
              const SizedBox(height: 16),
              Text(
                title,
                key: const ValueKey('load-error-title'),
                textAlign: TextAlign.center,
                style: theme.textTheme.titleMedium?.copyWith(
                  fontWeight: FontWeight.w600,
                ),
              ),
              if (hint != null && hint!.isNotEmpty) ...[
                const SizedBox(height: 8),
                Text(
                  hint!,
                  key: const ValueKey('load-error-hint'),
                  textAlign: TextAlign.center,
                  style: theme.textTheme.bodyMedium?.copyWith(color: muted),
                ),
              ],
              const SizedBox(height: 20),
              FilledButton.icon(
                key: const ValueKey('load-error-retry'),
                onPressed: onRetry,
                icon: const Icon(Icons.refresh_rounded, size: 18),
                label: const Text('Retry'),
              ),
              const SizedBox(height: 4),
              TextButton.icon(
                key: const ValueKey('load-error-nodes'),
                onPressed: onNodes,
                icon: const Icon(Icons.public_rounded, size: 18),
                label: const Text('Nodes'),
              ),
              const SizedBox(height: 18),
              Text(
                message,
                key: const ValueKey('load-error-detail'),
                textAlign: TextAlign.center,
                maxLines: 3,
                overflow: TextOverflow.ellipsis,
                style: theme.textTheme.bodySmall?.copyWith(color: muted),
              ),
            ],
          ),
        ),
      ),
    );
  }
}

/// The minimal connecting state shown on a fresh load before the page has
/// painted anything: a small spinner and `Connecting to <host>…` on the dark
/// canvas, so the viewport never looks like a frozen black screen.
class _ConnectingOverlay extends StatelessWidget {
  const _ConnectingOverlay({required this.host});

  /// The host being dialed, or `""` when the tab has no host yet.
  final String host;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return ColoredBox(
      color: theme.colorScheme.surface,
      child: Center(
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            const SizedBox(
              width: 26,
              height: 26,
              child: CircularProgressIndicator(strokeWidth: 2.5),
            ),
            const SizedBox(height: 14),
            Text(
              host.isEmpty ? 'Connecting…' : 'Connecting to $host…',
              key: const ValueKey('connecting-label'),
              textAlign: TextAlign.center,
              style: theme.textTheme.bodyMedium?.copyWith(
                color: theme.colorScheme.onSurfaceVariant,
              ),
            ),
          ],
        ),
      ),
    );
  }
}

/// The proxy could not start (native engine missing or a bridge error).
class _UnavailableState extends StatelessWidget {
  const _UnavailableState({required this.message, required this.onRetry});

  final String message;
  final VoidCallback onRetry;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(24),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(
              Icons.public_off_rounded,
              size: 40,
              color: theme.colorScheme.error,
            ),
            const SizedBox(height: 12),
            const Text(
              'Browsing is unavailable',
              style: TextStyle(fontWeight: FontWeight.w700),
            ),
            const SizedBox(height: 6),
            Text(message, textAlign: TextAlign.center),
            const SizedBox(height: 16),
            FilledButton(onPressed: onRetry, child: const Text('Retry')),
          ],
        ),
      ),
    );
  }
}

/// Rendered where no native platform view is available (a test, or a build
/// without the iOS/macOS `WKWebView` factory).
class _UnsupportedBrowserBody extends StatelessWidget {
  const _UnsupportedBrowserBody();

  @override
  Widget build(BuildContext context) {
    return const Center(
      child: Text(
        'Browsing is available on iOS and macOS.',
        textAlign: TextAlign.center,
      ),
    );
  }
}

/// The bottom bar's unified `Home` button: toggles the Browser Home / Launcher
/// over the active tab (never opening a tab), highlighted while Home is
/// showing.
class _HomeButton extends StatelessWidget {
  const _HomeButton({required this.active, required this.onPressed});

  /// Whether Home is currently on screen, so the label and icon are accented.
  final bool active;

  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    final accent = Theme.of(context).colorScheme.primary;
    return TextButton.icon(
      key: const ValueKey('browser-home-button'),
      onPressed: onPressed,
      icon: Icon(Icons.home_rounded, color: active ? accent : null),
      label: Text('Home', style: TextStyle(color: active ? accent : null)),
    );
  }
}

/// The Home launcher's `APPS` grid: a fixed 4-column of [_AppTile]s, sized for a
/// 390–428 pt phone so the labels stay readable. Long-press opens the tile's
/// edit / remove actions.
class _AppsGrid extends StatelessWidget {
  const _AppsGrid({
    required this.apps,
    required this.onOpen,
    required this.onLongPress,
  });

  final List<WebAppEntry> apps;
  final ValueChanged<WebAppEntry> onOpen;
  final ValueChanged<WebAppEntry> onLongPress;

  @override
  Widget build(BuildContext context) {
    return GridView.builder(
      key: const ValueKey('home-apps-grid'),
      shrinkWrap: true,
      physics: const NeverScrollableScrollPhysics(),
      padding: EdgeInsets.zero,
      gridDelegate: const SliverGridDelegateWithFixedCrossAxisCount(
        crossAxisCount: 4,
        mainAxisSpacing: 12,
        crossAxisSpacing: 10,
        childAspectRatio: 0.74,
      ),
      itemCount: apps.length,
      itemBuilder: (context, index) {
        final app = apps[index];
        return _AppTile(
          app: app,
          onTap: () => onOpen(app),
          onLongPress: () => onLongPress(app),
        );
      },
    );
  }
}

/// One launcher tile: the app's icon (a real decoded icon or a coloured
/// monogram badge) over its name. Tap launches, long-press opens the actions.
class _AppTile extends StatelessWidget {
  const _AppTile({
    required this.app,
    required this.onTap,
    required this.onLongPress,
  });

  final WebAppEntry app;
  final VoidCallback onTap;
  final VoidCallback onLongPress;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return InkWell(
      key: ValueKey('app-tile-${app.id}'),
      onTap: onTap,
      onLongPress: onLongPress,
      borderRadius: BorderRadius.circular(14),
      child: Column(
        mainAxisSize: MainAxisSize.min,
        children: [
          _AppIcon(
            name: app.name,
            iconDataUrl: app.iconDataUrl,
            themeColor: app.themeColor,
            size: 54,
          ),
          const SizedBox(height: 6),
          Expanded(
            child: Text(
              app.name,
              maxLines: 2,
              textAlign: TextAlign.center,
              overflow: TextOverflow.ellipsis,
              style: theme.textTheme.bodySmall,
            ),
          ),
        ],
      ),
    );
  }
}

/// A saved App's launcher icon: the decoded manifest icon when there is one,
/// else a monogram badge on the app's theme colour (or a deterministic colour
/// derived from the name).
class _AppIcon extends StatelessWidget {
  const _AppIcon({
    required this.name,
    required this.size,
    this.iconDataUrl,
    this.themeColor,
  });

  final String name;
  final double size;
  final String? iconDataUrl;
  final String? themeColor;

  @override
  Widget build(BuildContext context) {
    final radius = BorderRadius.circular(size * 0.26);
    final bytes = _decodeDataUrl(iconDataUrl);
    if (bytes != null) {
      return ClipRRect(
        borderRadius: radius,
        child: Image.memory(
          bytes,
          width: size,
          height: size,
          fit: BoxFit.cover,
          gaplessPlayback: true,
          errorBuilder: (context, _, _) => _monogram(context),
        ),
      );
    }
    return _monogram(context);
  }

  Widget _monogram(BuildContext context) {
    final brightness = Theme.of(context).brightness;
    final background =
        _parseCssColor(themeColor) ?? _fallbackAccent(name, brightness);
    final foreground =
        ThemeData.estimateBrightnessForColor(background) == Brightness.dark
        ? Colors.white
        : Colors.black87;
    final label = name.trim().isEmpty
        ? '?'
        : name.trim().substring(0, 1).toUpperCase();
    return Container(
      width: size,
      height: size,
      alignment: Alignment.center,
      decoration: BoxDecoration(
        color: background,
        borderRadius: BorderRadius.circular(size * 0.26),
      ),
      child: Text(
        label,
        style: TextStyle(
          color: foreground,
          fontSize: size * 0.42,
          fontWeight: FontWeight.w700,
        ),
      ),
    );
  }
}

/// The draft the Add App sheet pops: the edited name, start URL and Standalone
/// preference.
class _AppDraft {
  const _AppDraft({
    required this.name,
    required this.startUrl,
    required this.standalone,
  });

  final String name;
  final String startUrl;
  final bool standalone;
}

/// The compact dark `Add App` / `Edit App` sheet: an icon preview, the name and
/// start URL fields, and the `Standalone full-screen` switch. Pops an
/// [_AppDraft] on save, or null when cancelled.
class _AddAppSheet extends StatefulWidget {
  const _AddAppSheet({
    required this.editing,
    required this.initialName,
    required this.initialUrl,
    required this.initialStandalone,
    this.iconDataUrl,
    this.themeColor,
  });

  /// Whether an existing App is being edited (vs. a new one added).
  final bool editing;

  final String initialName;
  final String initialUrl;
  final bool initialStandalone;
  final String? iconDataUrl;
  final String? themeColor;

  @override
  State<_AddAppSheet> createState() => _AddAppSheetState();
}

class _AddAppSheetState extends State<_AddAppSheet> {
  late final TextEditingController _name = TextEditingController(
    text: widget.initialName,
  );
  late final TextEditingController _url = TextEditingController(
    text: widget.initialUrl,
  );
  late bool _standalone = widget.initialStandalone;

  @override
  void dispose() {
    _name.dispose();
    _url.dispose();
    super.dispose();
  }

  bool get _canSave =>
      _name.text.trim().isNotEmpty && _url.text.trim().isNotEmpty;

  void _save() {
    if (!_canSave) {
      return;
    }
    Navigator.of(context).pop(
      _AppDraft(
        name: _name.text.trim(),
        startUrl: _url.text.trim(),
        standalone: _standalone,
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return SafeArea(
      child: Padding(
        padding: const EdgeInsets.fromLTRB(18, 4, 18, 18),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Text(
              widget.editing ? 'Edit App' : 'Add App',
              style: theme.textTheme.titleMedium?.copyWith(
                fontWeight: FontWeight.w700,
              ),
            ),
            const SizedBox(height: 14),
            Row(
              children: [
                _AppIcon(
                  name: _name.text,
                  iconDataUrl: widget.iconDataUrl,
                  themeColor: widget.themeColor,
                  size: 56,
                ),
                const SizedBox(width: 14),
                Expanded(
                  child: TextField(
                    key: const ValueKey('add-app-name'),
                    controller: _name,
                    textInputAction: TextInputAction.next,
                    autocorrect: false,
                    onChanged: (_) => setState(() {}),
                    decoration: const InputDecoration(
                      labelText: 'Name',
                      isDense: true,
                      border: OutlineInputBorder(),
                    ),
                  ),
                ),
              ],
            ),
            const SizedBox(height: 12),
            TextField(
              key: const ValueKey('add-app-url'),
              controller: _url,
              keyboardType: TextInputType.url,
              autocorrect: false,
              enableSuggestions: false,
              onChanged: (_) => setState(() {}),
              decoration: const InputDecoration(
                labelText: 'Start URL',
                isDense: true,
                border: OutlineInputBorder(),
              ),
            ),
            const SizedBox(height: 2),
            SwitchListTile(
              key: const ValueKey('add-app-standalone'),
              contentPadding: EdgeInsets.zero,
              value: _standalone,
              onChanged: (value) => setState(() => _standalone = value),
              title: const Text('Standalone full-screen'),
              subtitle: const Text(
                'Hide the browser bars so the app fills the screen',
              ),
            ),
            const SizedBox(height: 10),
            Row(
              mainAxisAlignment: MainAxisAlignment.end,
              children: [
                TextButton(
                  onPressed: () => Navigator.of(context).pop(),
                  child: const Text('Cancel'),
                ),
                const SizedBox(width: 8),
                FilledButton(
                  key: const ValueKey('add-app-save'),
                  onPressed: _canSave ? _save : null,
                  child: Text(widget.editing ? 'Save' : 'Add'),
                ),
              ],
            ),
          ],
        ),
      ),
    );
  }
}

/// The actions a saved App tile's long-press offers.
enum _AppAction { open, edit, remove }

/// The long-press actions for a saved App: `Open`, `Edit`, `Remove`.
class _AppActionsSheet extends StatelessWidget {
  const _AppActionsSheet({required this.app});

  final WebAppEntry app;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final danger = theme.colorScheme.error;
    return SafeArea(
      child: Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          Padding(
            padding: const EdgeInsets.fromLTRB(18, 4, 18, 10),
            child: Row(
              children: [
                _AppIcon(
                  name: app.name,
                  iconDataUrl: app.iconDataUrl,
                  themeColor: app.themeColor,
                  size: 34,
                ),
                const SizedBox(width: 12),
                Expanded(
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Text(
                        app.name,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: theme.textTheme.titleMedium?.copyWith(
                          fontWeight: FontWeight.w600,
                        ),
                      ),
                      Text(
                        browserHostOf(app.startUrl) ??
                            formatBrowserDisplayUrl(app.startUrl),
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: theme.textTheme.bodySmall?.copyWith(
                          color: theme.colorScheme.onSurfaceVariant,
                        ),
                      ),
                    ],
                  ),
                ),
              ],
            ),
          ),
          ListTile(
            leading: const Icon(Icons.open_in_new_rounded),
            title: const Text('Open'),
            onTap: () => Navigator.of(context).pop(_AppAction.open),
          ),
          ListTile(
            leading: const Icon(Icons.edit_outlined),
            title: const Text('Edit'),
            onTap: () => Navigator.of(context).pop(_AppAction.edit),
          ),
          ListTile(
            leading: Icon(Icons.delete_outline_rounded, color: danger),
            title: Text('Remove', style: TextStyle(color: danger)),
            onTap: () => Navigator.of(context).pop(_AppAction.remove),
          ),
          const SizedBox(height: 8),
        ],
      ),
    );
  }
}

/// The minimal, translucent floating pill shown in Standalone full-screen app
/// mode: `Return to Home`, `Reload`, and `Show browser bar` in one tap, so a
/// chromeless app is never a dead end.
class _StandalonePill extends StatelessWidget {
  const _StandalonePill({
    required this.onHome,
    required this.onReload,
    required this.onShowBars,
  });

  final VoidCallback onHome;
  final VoidCallback onReload;
  final VoidCallback onShowBars;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Padding(
      padding: const EdgeInsets.only(bottom: 12),
      child: Material(
        key: const ValueKey('standalone-pill'),
        color: theme.colorScheme.surfaceContainerHighest.withValues(
          alpha: 0.82,
        ),
        elevation: 4,
        borderRadius: BorderRadius.circular(999),
        clipBehavior: Clip.antiAlias,
        child: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            IconButton(
              key: const ValueKey('standalone-home'),
              tooltip: 'Return to Home',
              icon: const Icon(Icons.home_rounded, size: 20),
              onPressed: onHome,
            ),
            IconButton(
              key: const ValueKey('standalone-reload'),
              tooltip: 'Reload',
              icon: const Icon(Icons.refresh_rounded, size: 20),
              onPressed: onReload,
            ),
            IconButton(
              key: const ValueKey('standalone-show-bars'),
              tooltip: 'Show browser bar',
              icon: const Icon(Icons.unfold_more_rounded, size: 20),
              onPressed: onShowBars,
            ),
          ],
        ),
      ),
    );
  }
}

/// The bytes behind a `data:` URI icon, or null when it is missing, blank, or
/// not a decodable data URI.
Uint8List? _decodeDataUrl(String? dataUrl) {
  if (dataUrl == null || dataUrl.trim().isEmpty) {
    return null;
  }
  try {
    final bytes = Uri.tryParse(dataUrl)?.data?.contentAsBytes();
    if (bytes == null || bytes.isEmpty) {
      return null;
    }
    return bytes;
  } catch (_) {
    return null;
  }
}

/// Parses a CSS colour string (`#rgb`, `#rrggbb`, `#rrggbbaa`, `rgb()` /
/// `rgba()`) into a [Color], or null when it is not one. A manifest's
/// `theme_color` is a CSS string, so a monogram badge can honour it.
Color? _parseCssColor(String? css) {
  if (css == null) {
    return null;
  }
  final value = css.trim().toLowerCase();
  if (value.startsWith('#')) {
    var hex = value.substring(1);
    if (hex.length == 3) {
      hex = '${hex[0]}${hex[0]}${hex[1]}${hex[1]}${hex[2]}${hex[2]}';
    }
    if (hex.length == 6) {
      hex = 'ff$hex';
    }
    if (hex.length != 8) {
      return null;
    }
    final parsed = int.tryParse(hex, radix: 16);
    return parsed == null ? null : Color(parsed);
  }
  final match = RegExp(r'^rgba?\(([^)]+)\)$').firstMatch(value);
  if (match == null) {
    return null;
  }
  final parts = match.group(1)!.split(',').map((part) => part.trim()).toList();
  if (parts.length < 3) {
    return null;
  }
  final r = int.tryParse(parts[0]);
  final g = int.tryParse(parts[1]);
  final b = int.tryParse(parts[2]);
  if (r == null || g == null || b == null) {
    return null;
  }
  final a = parts.length >= 4 ? double.tryParse(parts[3]) ?? 1.0 : 1.0;
  return Color.fromRGBO(r, g, b, a);
}

/// A stable accent for a monogram badge when the app declared no usable theme
/// colour: a hue derived from the name, tuned for the active brightness.
Color _fallbackAccent(String name, Brightness brightness) {
  final seed = name.isEmpty
      ? 0
      : name.codeUnits.fold<int>(0, (acc, unit) => acc + unit);
  final hue = (seed * 37) % 360;
  return HSLColor.fromAHSL(
    1,
    hue.toDouble(),
    0.5,
    brightness == Brightness.dark ? 0.42 : 0.62,
  ).toColor();
}
