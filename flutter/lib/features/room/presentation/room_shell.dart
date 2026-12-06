import 'dart:async';

import 'package:conduit/app_resume_coordinator.dart';
import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/demo_mode.dart';
import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/core/native/tunn_dial_library.dart';
import 'package:conduit/core/presentation/theme_sheet.dart';
import 'package:conduit/core/presentation/tunn_loading.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/alerts/domain/agent_alert_event.dart';
import 'package:conduit/features/alerts/presentation/in_app_alert_banner.dart';
import 'package:conduit/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:conduit/features/browser/presentation/browser_hub_page.dart';
import 'package:conduit/features/browser/presentation/browser_page.dart';
import 'package:conduit/features/browser/presentation/browser_workspace_controller.dart';
import 'package:conduit/features/demo/presentation/demo_terminal_page.dart';
import 'package:conduit/features/push/domain/push_models.dart';
import 'package:conduit/features/push/presentation/push_controller.dart';
import 'package:conduit/features/room/data/inbox_ack_repository.dart';
import 'package:conduit/features/room/data/native_room_watch.dart';
import 'package:conduit/features/room/data/netcheck_probe.dart';
import 'package:conduit/features/room/data/ping_probe.dart';
import 'package:conduit/features/room/domain/inbox.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/inbox_page.dart';
import 'package:conduit/features/room/presentation/onboarding_page.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_info_page.dart';
import 'package:conduit/features/room/presentation/room_page.dart';
import 'package:conduit/features/sftp/domain/sftp_repository.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';

/// The room-first home. It routes between onboarding and the room, opens the
/// two-hop terminal for a tapped node, and coordinates the room's SOCKS5 proxy
/// that backs the standalone Browser.
class RoomShell extends StatefulWidget {
  const RoomShell({
    required this.roomController,
    required this.terminalRepository,
    required this.workspaceController,
    required this.themeController,
    required this.lockController,
    required this.sftpRepository,
    required this.browserStorage,
    this.inboxAckRepository,
    this.socksProxy,
    this.dialLibrary,
    this.resetRelay,
    this.roomWatch,
    this.resumeCoordinator,
    this.pushController,
    this.netcheckProbe = const IsolateNetcheckProbe(),
    this.pingProbe = const IsolatePingProbe(),
    this.relayHostKey = '',
    this.clock = DateTime.now,
    this.alertAutoDismissAfter = const Duration(seconds: 5),
    super.key,
  });

  final RoomController roomController;
  final SshTerminalRepository terminalRepository;
  final TerminalWorkspaceController workspaceController;
  final ThemeController themeController;
  final AppLockController lockController;
  final SftpRepository sftpRepository;

  /// Where the Browser's bookmarks and recent URLs are persisted, so they
  /// survive an app restart.
  final BrowserStorageRepository browserStorage;

  /// Where per-room Inbox acknowledgements are persisted across app restarts.
  /// Defaults to an in-memory store when omitted (e.g. in widget tests).
  final InboxAckRepository? inboxAckRepository;

  /// Injectable clock for Inbox relative timestamps (for tests).
  final DateTime Function() clock;

  /// Auto-dismiss duration for floating in-app agent alert banners.
  final Duration alertAutoDismissAfter;

  /// The room's in-process SOCKS5 proxy, or null when the embedded native
  /// engine is missing from this build (browsing then reports it unavailable).
  final TunnSocksProxy? socksProxy;

  /// The embedded dial engine, or null when this build has no engine. A
  /// foreground resume drops its pooled relay connections so a half-open socket
  /// left by a suspend is not reused.
  final TunnDialBackend? dialLibrary;

  /// Optional override for dropping pooled relay connections on foreground
  /// resume (used in tests to verify async resume ordering without FFI).
  final Future<void> Function()? resetRelay;

  /// Live `info --json --watch` source, or null to disable watching (tests and
  /// builds without the embedded engine).
  final RoomWatchSource? roomWatch;

  /// App-wide resume lifecycle coordinator owned by [TunnApp], or null when
  /// [RoomShell] is mounted standalone (in which case it owns its own).
  final AppResumeCoordinator? resumeCoordinator;

  /// Optional push coordinator handling APNs registration, shared Keychain
  /// sync, tap routing, and the passive denied-permission Inbox hint.
  final PushController? pushController;

  /// The local NAT/edge probe the Room info page runs. Injectable for tests.
  final NetcheckProbe netcheckProbe;

  /// The per-node four-route probe the Room info page runs. Injectable for
  /// tests.
  final PingProbe pingProbe;

  /// The relay's pinned `authorized_keys` line passed to the embedded engine,
  /// or `""` to accept any — the same trust the room refresh
  /// (`NativeRoomClient`) and terminal dials use.
  final String relayHostKey;

  @override
  State<RoomShell> createState() => _RoomShellState();
}

class _RoomShellState extends State<RoomShell> with WidgetsBindingObserver {
  static const _tabJumpTimeout = Duration(seconds: 15);
  static const _watchReconnectBaseDelay = Duration(seconds: 1);
  static const _watchReconnectMaxDelay = Duration(seconds: 30);

  bool _terminalPageOpen = false;
  bool _browserPageOpen = false;
  bool _demoPageOpen = false;
  bool _roomInfoPageOpen = false;

  AppResumeCoordinator? _ownedResumeCoordinator;
  late AppResumeCoordinator _resumeCoordinator;

  int _selectedTab = 0;
  bool _pendingBrowserHubFocus = false;
  late final InboxAckRepository _ackRepository;
  Map<String, String> _ackedSince = const <String, String>{};
  String? _acksLoadedForRoom;
  String? _acksLoadingForRoom;

  RoomWatchHandle? _watchHandle;
  StreamSubscription<String>? _watchSubscription;
  RoomWatchSource? _watchedSource;
  RelayConfig? _watchedRelay;
  String? _watchedIdentityKey;
  String? _watchedRelayHostKey;
  Timer? _watchReconnectTimer;
  int _watchReconnectAttempt = 0;

  TerminalSessionController? _pendingJumpSession;
  VoidCallback? _pendingJumpListener;
  Timer? _pendingJumpTimer;

  late final InAppAlertController _alertController;
  OverlayEntry? _alertOverlayEntry;
  Route<void>? _terminalRoute;
  bool _preparingTerminalSession = false;
  PushTapPayload? _pendingPushTap;

  /// The room-wide Browser tabs, owned here so they outlive any single Browser
  /// page: navigating back to Room or Terminal keeps every tab alive, and they
  /// are disposed only with the shell or when the room is reset.
  late final BrowserWorkspaceController _browserWorkspace;

  /// The node list last pushed to the running proxy, so an unchanged refresh
  /// does not re-send it.
  List<SocksNode>? _socksNodesSynced;

  @override
  void initState() {
    super.initState();
    _ackRepository =
        widget.inboxAckRepository ?? InboxAckRepository(MemoryKvStore());
    _alertController = InAppAlertController(
      autoDismissAfter: widget.alertAutoDismissAfter,
    );
    _browserWorkspace = BrowserWorkspaceController(
      startProxy: _ensureSocksProxy,
      storage: widget.browserStorage,
    );
    _syncBrowserNodes();
    _syncTerminalSnapshots();
    unawaited(_browserWorkspace.loadPersisted());
    _attachResumeCoordinator();
    widget.pushController?.attachTapHandler(_handlePushTap);
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted) return;
      _mountAlertOverlay();
      widget.pushController?.start();
      unawaited(widget.roomController.init());
    });
    widget.roomController.addListener(_onRoomControllerChanged);
    widget.workspaceController.addListener(_onWorkspaceControllerChanged);
    widget.lockController.addListener(_onLockControllerChanged);
    _syncInboxAcks();
    _syncRoomWatch();
  }

  @override
  void didUpdateWidget(covariant RoomShell oldWidget) {
    super.didUpdateWidget(oldWidget);
    var resyncWatch = false;
    var deferAlertSync = false;
    var deferOverlayRebuild = false;
    if (oldWidget.roomController != widget.roomController) {
      oldWidget.roomController.removeListener(_onRoomControllerChanged);
      widget.roomController.addListener(_onRoomControllerChanged);
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          _syncBrowserNodes();
          _syncTerminalSnapshots();
        }
      });
      _syncSocksProxy();
      deferAlertSync = true;
      resyncWatch = true;
    }
    if (oldWidget.workspaceController != widget.workspaceController) {
      oldWidget.workspaceController.removeListener(
        _onWorkspaceControllerChanged,
      );
      widget.workspaceController.addListener(_onWorkspaceControllerChanged);
    }
    if (oldWidget.lockController != widget.lockController) {
      oldWidget.lockController.removeListener(_onLockControllerChanged);
      widget.lockController.addListener(_onLockControllerChanged);
      resyncWatch = true;
      deferOverlayRebuild = true;
    }
    if (oldWidget.themeController != widget.themeController) {
      deferOverlayRebuild = true;
    }
    if (deferAlertSync || deferOverlayRebuild) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted) return;
        if (deferAlertSync) {
          _syncInAppAlerts();
        }
        if (deferOverlayRebuild) {
          _alertOverlayEntry?.markNeedsBuild();
        }
      });
    }
    if (oldWidget.resumeCoordinator != widget.resumeCoordinator) {
      _detachResumeCoordinator();
      _attachResumeCoordinator();
      resyncWatch = true;
    } else if (_ownedResumeCoordinator != null) {
      _ownedResumeCoordinator!.update(
        roomController: widget.roomController,
        workspaceController: widget.workspaceController,
        socksProxy: widget.socksProxy,
        dialLibrary: widget.dialLibrary,
        resetRelay: widget.resetRelay,
        pushController: widget.pushController,
      );
    }
    if (oldWidget.pushController != widget.pushController) {
      oldWidget.pushController?.detachTapHandler(_handlePushTap);
      widget.pushController?.attachTapHandler(_handlePushTap);
      widget.pushController?.start();
    }
    if (oldWidget.roomWatch != widget.roomWatch ||
        oldWidget.relayHostKey != widget.relayHostKey) {
      resyncWatch = true;
    }
    if (resyncWatch) {
      _syncRoomWatch();
    }
  }

  @override
  void dispose() {
    _cancelPendingTabJump();
    _stopRoomWatch();
    _detachResumeCoordinator();
    widget.pushController?.detachTapHandler(_handlePushTap);
    _alertOverlayEntry?.remove();
    _alertOverlayEntry?.dispose();
    _alertOverlayEntry = null;
    _alertController.dispose();
    widget.roomController.removeListener(_onRoomControllerChanged);
    widget.workspaceController.removeListener(_onWorkspaceControllerChanged);
    widget.lockController.removeListener(_onLockControllerChanged);
    widget.socksProxy?.stop();
    _browserWorkspace.dispose();
    super.dispose();
  }

  void _attachResumeCoordinator() {
    final parentCoordinator = widget.resumeCoordinator;
    if (parentCoordinator != null) {
      _resumeCoordinator = parentCoordinator;
    } else {
      final owned = AppResumeCoordinator(
        roomController: widget.roomController,
        workspaceController: widget.workspaceController,
        socksProxy: widget.socksProxy,
        dialLibrary: widget.dialLibrary,
        resetRelay: widget.resetRelay,
        pushController: widget.pushController,
      );
      _ownedResumeCoordinator = owned;
      _resumeCoordinator = owned;
      WidgetsBinding.instance.addObserver(this);
    }
    _resumeCoordinator.attachShell(
      onBackground: _handleAppBackground,
      onResumedAfterReset: _handleAppResumedAfterReset,
      onSocksEndpointChanged: _onSocksEndpointChanged,
    );
  }

  void _detachResumeCoordinator() {
    _resumeCoordinator.detachShell(
      onBackground: _handleAppBackground,
      onResumedAfterReset: _handleAppResumedAfterReset,
      onSocksEndpointChanged: _onSocksEndpointChanged,
    );
    final owned = _ownedResumeCoordinator;
    if (owned != null) {
      WidgetsBinding.instance.removeObserver(this);
      owned.dispose();
      _ownedResumeCoordinator = null;
    }
  }

  void _onSocksEndpointChanged(TunnSocksEndpoint endpoint) {
    if (!mounted) return;
    unawaited(_browserWorkspace.updateProxyEndpoint(endpoint));
  }

  void _handleAppBackground() {
    _alertController.suspendForBackground(widget.roomController.room);
    _syncRoomWatch();
  }

  void _handleAppResumedAfterReset() {
    _syncRoomWatch();
  }

  void _onLockControllerChanged() {
    if (!widget.lockController.isUnlocked) {
      _alertController.suspendForBackground(widget.roomController.room);
    } else {
      _flushPendingPushTap();
    }
    _syncRoomWatch();
  }

  void _dismissWatchedTargetAlert() {
    if (!_terminalPageOpen || _browserPageOpen || _roomInfoPageOpen) {
      return;
    }
    final session = widget.workspaceController.activeSession;
    if (session == null) return;
    final watchedTab =
        session.switchingTabId ??
        session.activeTab?.id ??
        session.effectiveActiveTabId;
    if (watchedTab != null && watchedTab.isNotEmpty) {
      _alertController.dismissTarget(session.host.name, watchedTab);
    }
  }

  void _onWorkspaceControllerChanged() {
    if (_preparingTerminalSession) return;
    _dismissWatchedTargetAlert();
    _maybeAutoAckViewedDoneTab();
  }

  void _onRoomControllerChanged() {
    _syncBrowserNodes();
    _syncTerminalSnapshots();
    _syncSocksProxy();
    _syncInboxAcks();
    _syncInAppAlerts();
    _maybeAutoAckViewedDoneTab();
    _flushPendingPushTap();
    _syncRoomWatch(
      allowBypassBackoff: widget.roomController.status == RoomStatus.ready,
    );
  }

  void _syncBrowserNodes() {
    _browserWorkspace.updateNodes(
      widget.roomController.room?.nodes ?? const <RoomNode>[],
    );
  }

  void _syncTerminalSnapshots() {
    final room = widget.roomController.room;
    if (room == null) {
      return;
    }
    widget.workspaceController.syncRoomNodes(room.nodes);
  }

  void _syncInboxAcks() {
    final controller = widget.roomController;
    if (controller.status == RoomStatus.needsSetup) {
      _ackedSince = const <String, String>{};
      _acksLoadedForRoom = null;
      _acksLoadingForRoom = null;
      return;
    }
    final room = controller.room;
    if (room == null || room.room.isEmpty) {
      return;
    }
    final roomId = room.room;
    if (_acksLoadedForRoom != roomId) {
      if (_acksLoadingForRoom == roomId) return;
      _acksLoadingForRoom = roomId;
      unawaited(_loadInboxAcks(roomId));
      return;
    }
    if (controller.status == RoomStatus.ready) {
      _gcInboxAcks(room);
    }
  }

  Future<void> _loadInboxAcks(String roomId) async {
    final loaded = await _ackRepository.load(roomId);
    if (!mounted) return;
    final currentRoom = widget.roomController.room;
    if (currentRoom == null || currentRoom.room != roomId) return;
    _acksLoadingForRoom = null;
    _acksLoadedForRoom = roomId;
    var next = Map<String, String>.from(loaded)..addAll(_ackedSince);
    if (widget.roomController.status == RoomStatus.ready) {
      final pruned = pruneAckedSince(currentRoom, next);
      if (pruned.length != next.length || next.length != loaded.length) {
        next = pruned;
        unawaited(_ackRepository.save(roomId, pruned));
      }
    }
    setState(() {
      _ackedSince = next;
    });
    _maybeAutoAckViewedDoneTab();
  }

  void _gcInboxAcks(RoomInfo room) {
    if (_ackedSince.isEmpty) return;
    final pruned = pruneAckedSince(room, _ackedSince);
    if (pruned.length == _ackedSince.length) return;
    _ackedSince = pruned;
    unawaited(_ackRepository.save(room.room, pruned));
  }

  void _ackInboxItem(InboxItem item) {
    final room = widget.roomController.room;
    if (room == null || room.room.isEmpty) return;
    final updated = Map<String, String>.from(_ackedSince)
      ..[item.ackKey] = item.agent.since;
    setState(() {
      _ackedSince = updated;
    });
    unawaited(_ackRepository.save(room.room, updated));
  }

  /// Auto-acks a `done` agent in the Inbox when the user is actively viewing
  /// its `(node, tab)` in [TerminalPage]. Never auto-acks `error` or `blocked`.
  void _maybeAutoAckViewedDoneTab() {
    if (!_resumeCoordinator.isForeground ||
        !widget.lockController.isUnlocked ||
        !_terminalPageOpen ||
        _browserPageOpen ||
        _roomInfoPageOpen) {
      return;
    }
    final controller = widget.roomController;
    final room = controller.room;
    if (room == null ||
        room.room.isEmpty ||
        controller.status != RoomStatus.ready ||
        _acksLoadedForRoom != room.room) {
      return;
    }
    final session = widget.workspaceController.activeSession;
    if (session == null || session.isSwitchingTab) {
      return;
    }
    final activeTabId = session.activeTab?.id;
    if (activeTabId == null || activeTabId.isEmpty) {
      return;
    }
    final nodeName = session.host.name;

    for (final node in room.nodes) {
      if (!node.online || node.name != nodeName) continue;
      for (final agent in node.agents) {
        if (agent.tab != activeTabId) continue;
        if (agent.state != AgentState.done) return;
        final ackKey = inboxAckKey(node.name, agent.tab);
        if (_ackedSince[ackKey] == agent.since) return;
        final updated = Map<String, String>.from(_ackedSince)
          ..[ackKey] = agent.since;
        if (mounted) {
          setState(() {
            _ackedSince = updated;
          });
        } else {
          _ackedSince = updated;
        }
        unawaited(_ackRepository.save(room.room, updated));
        return;
      }
    }
  }

  bool get _shouldSuppressAllAlerts =>
      !_resumeCoordinator.isForeground ||
      !widget.lockController.isUnlocked ||
      _demoPageOpen ||
      (_isRoomPageVisible && _selectedTab == 0);

  bool _isWatchingAlertTarget(String nodeName, String tab) {
    if (!_terminalPageOpen || _browserPageOpen || _roomInfoPageOpen) {
      return false;
    }
    final session = widget.workspaceController.activeSession;
    if (session == null || session.host.name != nodeName) {
      return false;
    }
    final switching = session.switchingTabId;
    if (switching != null) {
      return switching == tab;
    }
    return session.activeTab?.id == tab ||
        session.effectiveActiveTabId == tab;
  }

  void _syncInAppAlerts() {
    final controller = widget.roomController;
    _alertController.ingestSnapshot(
      status: controller.status,
      room: controller.room,
      suspended:
          !_resumeCoordinator.isForeground || !widget.lockController.isUnlocked,
      suppressAll: _shouldSuppressAllAlerts,
      isWatchingTarget: _isWatchingAlertTarget,
    );
  }

  void _mountAlertOverlay() {
    if (_alertOverlayEntry != null || !mounted) return;
    final overlay = Overlay.maybeOf(context, rootOverlay: true);
    if (overlay == null) return;
    final entry = OverlayEntry(builder: _buildAlertOverlay);
    _alertOverlayEntry = entry;
    overlay.insert(entry);
  }

  Widget _buildAlertOverlay(BuildContext overlayContext) {
    return ListenableBuilder(
      listenable: Listenable.merge([
        _alertController,
        widget.themeController,
        widget.lockController,
      ]),
      builder: (context, _) {
        final unlocked = widget.lockController.isUnlocked;
        return Positioned(
          top: 0,
          left: 0,
          right: 0,
          child: InAppAlertBanner(
            alert: unlocked ? _alertController.currentAlert : null,
            overflowCount: unlocked ? _alertController.overflowCount : 0,
            palette: widget.themeController.palette,
            onTapAlert: _onTapAlertBanner,
            onTapOverflow: _onTapAlertOverflow,
            onDismiss: _alertController.dismiss,
          ),
        );
      },
    );
  }

  void _onTapAlertBanner(AgentAlertEvent event) {
    _alertController.consumeAll();
    if (!mounted) return;
    _navigateToAgentTarget(nodeName: event.nodeName, tab: event.tab);
  }

  /// Navigates to `(nodeName, tab)` when that node is still online in the
  /// room, or falls back to the Inbox when the target is stale or missing.
  /// Shared by the in-app alert banner and push notification taps.
  void _navigateToAgentTarget({required String nodeName, required String tab}) {
    RoomNode? targetNode;
    final nodes = widget.roomController.room?.nodes;
    if (nodes != null) {
      for (final node in nodes) {
        if (node.name == nodeName && node.online) {
          targetNode = node;
          break;
        }
      }
    }
    if (targetNode == null) {
      _navigateToInboxTab();
      return;
    }
    final terminalRoute = _terminalRoute;
    if (_terminalPageOpen && terminalRoute != null && terminalRoute.isActive) {
      Navigator.of(context).popUntil(
        (route) => identical(route, terminalRoute) || route.isFirst,
      );
      _preparingTerminalSession = true;
      try {
        _cancelPendingTabJump(
          clearExpectedBlocked: true,
          clearTabSwitch: true,
        );
        _prepareTerminalSession(targetNode, initialTabId: tab);
      } finally {
        _preparingTerminalSession = false;
      }
      _dismissWatchedTargetAlert();
      _maybeAutoAckViewedDoneTab();
      return;
    }
    Navigator.of(context).popUntil((route) => route.isFirst);
    unawaited(_openTerminal(targetNode, initialTabId: tab));
  }

  void _handlePushTap(PushTapPayload payload) {
    _pendingPushTap = payload;
    _flushPendingPushTap();
  }

  void _flushPendingPushTap() {
    final payload = _pendingPushTap;
    if (payload == null || !mounted || !widget.lockController.isUnlocked) {
      return;
    }
    final status = widget.roomController.status;
    final room = widget.roomController.room;
    if (status == RoomStatus.loading ||
        (status == RoomStatus.connecting && room == null)) {
      return;
    }
    _pendingPushTap = null;
    if (status == RoomStatus.needsSetup) {
      return;
    }
    _alertController.consumeAll();
    if (payload.hasTerminalTarget) {
      _navigateToAgentTarget(nodeName: payload.node!, tab: payload.tab!);
      final push = widget.pushController;
      if (push != null) {
        unawaited(
          push.clearDeliveredNotifications(
            node: payload.node,
            tab: payload.tab,
          ),
        );
      }
    } else {
      _navigateToInboxTab();
      final push = widget.pushController;
      if (push != null) {
        unawaited(push.clearDeliveredNotifications());
      }
    }
  }

  void _onTapAlertOverflow() {
    _alertController.consumeAll();
    if (!mounted) return;
    _navigateToInboxTab();
  }

  void _navigateToInboxTab() {
    Navigator.of(context).popUntil((route) => route.isFirst);
    if (_selectedTab != 0) {
      setState(() => _selectedTab = 0);
    }
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    _ownedResumeCoordinator?.handleLifecycleState(state);
  }

  bool get _isRoomPageVisible =>
      !_terminalPageOpen &&
      !_browserPageOpen &&
      !_demoPageOpen &&
      !_roomInfoPageOpen;

  bool get _shouldWatchRoom {
    if (widget.roomWatch == null ||
        !_resumeCoordinator.isForeground ||
        !widget.lockController.isUnlocked ||
        _demoPageOpen) {
      return false;
    }
    final controller = widget.roomController;
    return controller.room != null &&
        controller.identity != null &&
        controller.status != RoomStatus.needsSetup &&
        controller.status != RoomStatus.loading;
  }

  String get _effectiveRelayHostKey => widget.relayHostKey.isNotEmpty
      ? widget.relayHostKey
      : widget.roomController.relay.hostKey;

  /// Keeps the `info --json --watch` stream subscribed whenever the app is
  /// foregrounded, unlocked, and the room is loaded — including while
  /// [TerminalPage], [BrowserPage], or [RoomInfoPage] is pushed.
  void _syncRoomWatch({
    bool resetBackoff = true,
    bool allowBypassBackoff = true,
  }) {
    if (!_shouldWatchRoom) {
      _stopRoomWatch();
      return;
    }
    final source = widget.roomWatch!;
    final controller = widget.roomController;
    final relay = controller.relay;
    final identity = controller.identity!;
    final idKey = identity.publicKeyOpenSsh;
    final relayHostKey = _effectiveRelayHostKey;
    final sameTarget =
        identical(_watchedSource, source) &&
        _watchedRelay == relay &&
        _watchedIdentityKey == idKey &&
        _watchedRelayHostKey == relayHostKey;
    if (_watchHandle != null && sameTarget) {
      return;
    }
    if (_watchReconnectTimer != null && !allowBypassBackoff && sameTarget) {
      return;
    }
    _stopRoomWatch(resetBackoff: resetBackoff);
    final handle = source.start(
      relay: relay,
      identity: identity,
      relayHostKey: relayHostKey,
    );
    _watchHandle = handle;
    _watchedSource = source;
    _watchedRelay = relay;
    _watchedIdentityKey = idKey;
    _watchedRelayHostKey = relayHostKey;
    _watchSubscription = handle.lines.listen(
      (line) {
        if (!identical(_watchHandle, handle)) return;
        final parsed = RoomInfo.tryParse(line);
        if (parsed != null) {
          _watchReconnectAttempt = 0;
          widget.roomController.applyWatchedRoom(parsed);
        }
      },
      onError: (Object _) {
        // Ignore watch stream errors: never enter RoomStatus.error or wipe the
        // room. Exponential-backoff reconnect and resume refresh recover it.
      },
      onDone: () {
        if (identical(_watchHandle, handle)) {
          _watchSubscription = null;
          _watchHandle = null;
          _scheduleWatchReconnect();
        }
      },
    );
  }

  void _scheduleWatchReconnect() {
    if (!mounted || !_shouldWatchRoom || _watchReconnectTimer != null) {
      return;
    }
    final shift = _watchReconnectAttempt.clamp(0, 10);
    final rawMs = _watchReconnectBaseDelay.inMilliseconds << shift;
    final cappedMs = rawMs > _watchReconnectMaxDelay.inMilliseconds
        ? _watchReconnectMaxDelay.inMilliseconds
        : rawMs;
    _watchReconnectAttempt += 1;
    _watchReconnectTimer = Timer(Duration(milliseconds: cappedMs), () {
      _watchReconnectTimer = null;
      if (!mounted || !_shouldWatchRoom) return;
      _syncRoomWatch(resetBackoff: false);
    });
  }

  void _stopRoomWatch({bool resetBackoff = true}) {
    _watchReconnectTimer?.cancel();
    _watchReconnectTimer = null;
    if (resetBackoff) {
      _watchReconnectAttempt = 0;
    }
    final handle = _watchHandle;
    final sub = _watchSubscription;
    _watchHandle = null;
    _watchSubscription = null;
    _watchedSource = null;
    _watchedRelay = null;
    _watchedIdentityKey = null;
    _watchedRelayHostKey = null;
    if (sub != null) {
      unawaited(sub.cancel());
    }
    handle?.stop();
  }

  /// Keeps the running proxy's node list in step with the room, and stops it
  /// when the room is re-enrolled (a new identity invalidates the key it holds).
  void _syncSocksProxy() {
    if (widget.roomController.status == RoomStatus.needsSetup) {
      // Disconnected or re-enrolled: tear the proxy down and drop every tab,
      // even when this build has no embedded engine (socksProxy == null).
      widget.socksProxy?.stop();
      _socksNodesSynced = null;
      unawaited(_browserWorkspace.closeAllTabs());
      return;
    }
    final proxy = widget.socksProxy;
    if (proxy == null) {
      return;
    }
    if (!proxy.isRunning) {
      return;
    }
    final nodes = _socksNodes();
    if (_sameNodes(nodes, _socksNodesSynced)) {
      return;
    }
    try {
      proxy.updateNodes(nodes);
      _socksNodesSynced = nodes;
    } catch (_) {
      // Leave the previous list in place; the next refresh retries.
    }
  }

  List<SocksNode> _socksNodes() => [
    for (final node in widget.roomController.room?.nodes ?? const <RoomNode>[])
      SocksNode(name: node.name, hostKey: node.hostKey),
  ];

  bool _sameNodes(List<SocksNode> a, List<SocksNode>? b) {
    if (b == null || a.length != b.length) {
      return false;
    }
    for (var i = 0; i < a.length; i++) {
      if (a[i] != b[i]) {
        return false;
      }
    }
    return true;
  }

  /// Lazily starts the room's SOCKS5 proxy (once) and returns its endpoint.
  /// Throws [AppFailure] when the native engine is missing or the bridge
  /// refuses to start, which the Browser renders as its unavailable state.
  Future<TunnSocksEndpoint> _ensureSocksProxy() async {
    final proxy = widget.socksProxy;
    if (proxy == null) {
      throw const AppFailure(
        'Browsing needs the embedded tunn.sh engine, which is missing from '
        'this build.',
      );
    }
    final running = proxy.endpoint;
    if (running != null) {
      return running;
    }
    final relay = widget.roomController.relay;
    final keyPem = widget.roomController.identity?.privateKeyPem ?? '';
    final nodes = _socksNodes();
    final endpoint = proxy.start(
      relay: _relayAddress(relay),
      user: 'tunn.sh',
      keyPem: keyPem,
      relayHostKey: _effectiveRelayHostKey,
      nodes: nodes,
    );
    _socksNodesSynced = nodes;
    return endpoint;
  }

  /// The relay host the C API dials: `host`, unless the port is not the default.
  String _relayAddress(RelayConfig relay) {
    final host = relay.host.trim();
    if (relay.port == RelayConfig.defaultPort || relay.port <= 0) {
      return host;
    }
    return '$host:${relay.port}';
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: widget.roomController,
      builder: (context, _) {
        final controller = widget.roomController;
        switch (controller.status) {
          case RoomStatus.loading:
            return const Scaffold(
              body: TunnSurfaceOverlay(loading: true, title: ''),
            );
          case RoomStatus.needsSetup:
            return OnboardingPage(
              controller: controller,
              palette: widget.themeController.palette,
              onOpenDemo: tunnDemoEnabled
                  ? () => unawaited(_openDemo())
                  : null,
            );
          case RoomStatus.connecting:
            final room = controller.room;
            if (room == null) {
              if (controller.isFinishingPairing) {
                return OnboardingPage(
                  controller: controller,
                  palette: widget.themeController.palette,
                  onOpenDemo: tunnDemoEnabled
                      ? () => unawaited(_openDemo())
                      : null,
                );
              }
              return const Scaffold(
                body: TunnSurfaceOverlay(
                  loading: true,
                  title: 'Connecting to your room…',
                ),
              );
            }
            return _roomPage(controller);
          case RoomStatus.ready:
          case RoomStatus.error:
            return _roomPage(controller);
        }
      },
    );
  }

  Widget _roomPage(RoomController controller) {
    final room = controller.room;
    final inboxCount = room == null
        ? 0
        : projectInbox(room, _ackedSince).items.length;
    return Scaffold(
      body: IndexedStack(
        index: _selectedTab,
        children: [
          _buildInboxPage(controller),
          RoomPage(
            controller: controller,
            workspace: widget.workspaceController,
            palette: widget.themeController.palette,
            onOpenTerminal: _openTerminal,
            onOpenAppearance: _openAppearance,
            onOpenRoomInfo: () => unawaited(_openRoomInfo()),
            onLock: _lock,
            onDisconnect: _disconnect,
            browser: _browserWorkspace,
          ),
          if (_selectedTab == 2)
            BrowserHubPage(
              workspace: _browserWorkspace,
              roomController: controller,
              terminalWorkspace: widget.workspaceController,
              palette: widget.themeController.palette,
              onOpenBrowser: () => unawaited(_openBrowser()),
              onOpenAppearance: _openAppearance,
              onLock: _lock,
              onDisconnect: _disconnect,
              focusAddress: _pendingBrowserHubFocus,
              onAddressFocused: () {
                if (_pendingBrowserHubFocus && mounted) {
                  setState(() => _pendingBrowserHubFocus = false);
                }
              },
            )
          else
            const SizedBox.shrink(),
        ],
      ),
      bottomNavigationBar: NavigationBar(
        key: const ValueKey('room-shell-nav-bar'),
        selectedIndex: _selectedTab,
        onDestinationSelected: (index) {
          if (_selectedTab != index) {
            setState(() => _selectedTab = index);
            if (index == 0) {
              _alertController.dismiss();
            }
          }
        },
        destinations: [
          NavigationDestination(
            key: const ValueKey('nav-tab-inbox'),
            icon: Badge.count(
              key: const ValueKey('nav-inbox-badge'),
              count: inboxCount,
              isLabelVisible: inboxCount > 0,
              child: const Icon(Icons.inbox_outlined),
            ),
            selectedIcon: Badge.count(
              key: const ValueKey('nav-inbox-badge'),
              count: inboxCount,
              isLabelVisible: inboxCount > 0,
              child: const Icon(Icons.inbox_rounded),
            ),
            label: 'Inbox',
          ),
          const NavigationDestination(
            key: ValueKey('nav-tab-room'),
            icon: Icon(Icons.groups_outlined),
            selectedIcon: Icon(Icons.groups_rounded),
            label: 'Room',
          ),
          const NavigationDestination(
            key: ValueKey('nav-tab-browser'),
            icon: Icon(Icons.public_outlined),
            selectedIcon: Icon(Icons.public_rounded),
            label: 'Browser',
          ),
        ],
      ),
    );
  }

  Widget _buildInboxPage(RoomController controller) {
    final push = widget.pushController;
    Widget buildPage({required bool showDeniedHint}) => InboxPage(
      controller: controller,
      workspace: widget.workspaceController,
      palette: widget.themeController.palette,
      ackedSince: _ackedSince,
      onAck: _ackInboxItem,
      onOpenTerminal: _openTerminal,
      onOpenRoomTab: () => setState(() => _selectedTab = 1),
      onOpenAppearance: _openAppearance,
      onLock: _lock,
      onDisconnect: _disconnect,
      browser: _browserWorkspace,
      showPushDeniedHint: showDeniedHint,
      onOpenPushSettings: push == null
          ? null
          : () => unawaited(push.openSystemSettings()),
      onDismissPushDeniedHint: push?.dismissDeniedHint,
      clock: widget.clock,
    );
    if (push == null) {
      return buildPage(showDeniedHint: false);
    }
    return ListenableBuilder(
      listenable: push,
      builder: (context, _) => buildPage(showDeniedHint: push.showDeniedHint),
    );
  }

  TerminalSessionController _prepareTerminalSession(
    RoomNode node, {
    String? initialTabId,
  }) {
    final session = widget.workspaceController.open(
      widget.roomController.hostFor(node),
      snapshotAgents: node.agents,
    );
    final expectBlocked =
        initialTabId != null &&
        initialTabId.isNotEmpty &&
        node.agents.any(
          (agent) => agent.tab == initialTabId && agent.status.isBlocked,
        );
    if (expectBlocked) {
      session.expectBlockedTab(initialTabId);
    } else {
      session.clearExpectedBlockedTab();
    }
    if (initialTabId != null && initialTabId.isNotEmpty) {
      String? initialTabTitle;
      for (final agent in node.agents) {
        if (agent.tab == initialTabId && agent.title.isNotEmpty) {
          initialTabTitle = agent.title;
          break;
        }
      }
      _scheduleTabJump(session, initialTabId, title: initialTabTitle);
    } else {
      session.cancelTabSwitch();
    }
    return session;
  }

  Future<void> _openTerminal(RoomNode node, {String? initialTabId}) async {
    if (_terminalPageOpen) return;
    _terminalPageOpen = true;
    _preparingTerminalSession = true;
    try {
      _prepareTerminalSession(node, initialTabId: initialTabId);
    } finally {
      _preparingTerminalSession = false;
    }
    _dismissWatchedTargetAlert();
    _maybeAutoAckViewedDoneTab();
    final route = MaterialPageRoute<void>(
      builder: (_) => TerminalPage(
        workspace: widget.workspaceController,
        themeController: widget.themeController,
        sftpRepository: widget.sftpRepository,
        onOpenBrowserUrl: _openTerminalUrl,
      ),
    );
    _terminalRoute = route;
    await Navigator.of(context).push(route);
    _terminalPageOpen = false;
    if (identical(_terminalRoute, route)) {
      _terminalRoute = null;
    }
    _cancelPendingTabJump(clearExpectedBlocked: true, clearTabSwitch: true);
    for (final s in List<TerminalSessionController>.of(
      widget.workspaceController.sessions,
    )) {
      s.clearExpectedBlockedTab();
      s.cancelTabSwitch();
    }
  }

  void _scheduleTabJump(
    TerminalSessionController session,
    String tabId, {
    String? title,
  }) {
    _cancelPendingTabJump(clearTabSwitch: true);
    if (session.isConnected &&
        session.activeTab?.id == tabId &&
        !session.isSwitchingTab) {
      return;
    }
    session.beginTabSwitch(tabId, title: title);
    if (session.isConnected &&
        !session.isUsingSnapshotTabs &&
        session.tabs.any((tab) => tab.id == tabId)) {
      unawaited(session.selectTab(tabId));
      return;
    }
    if (session.isConnected) {
      session.refreshState();
    }
    void startJumpTimeoutIfConnected() {
      if (_pendingJumpTimer != null || !session.isConnected) {
        return;
      }
      _pendingJumpTimer = Timer(
        _tabJumpTimeout,
        () => _cancelPendingTabJump(
          clearExpectedBlocked: true,
          clearTabSwitch: true,
        ),
      );
    }

    void onSessionChanged() {
      if (session.status == TerminalConnectionStatus.failed ||
          session.status == TerminalConnectionStatus.disconnected) {
        _cancelPendingTabJump(
          clearExpectedBlocked: true,
          clearTabSwitch: true,
        );
        return;
      }
      if (session.isConnected &&
          !session.isUsingSnapshotTabs &&
          session.tabs.any((tab) => tab.id == tabId)) {
        _cancelPendingTabJump();
        if (session.activeTab?.id == tabId) {
          session.cancelTabSwitch();
        } else {
          unawaited(session.selectTab(tabId));
        }
      } else if (session.isConnected &&
          session.isCtrlDegraded &&
          session.isUsingSnapshotTabs) {
        _cancelPendingTabJump();
        unawaited(session.selectTab(tabId));
      } else {
        startJumpTimeoutIfConnected();
      }
    }

    _pendingJumpSession = session;
    _pendingJumpListener = onSessionChanged;
    session.addListener(onSessionChanged);
    startJumpTimeoutIfConnected();
  }

  void _cancelPendingTabJump({
    bool clearExpectedBlocked = false,
    bool clearTabSwitch = false,
  }) {
    _pendingJumpTimer?.cancel();
    _pendingJumpTimer = null;
    final session = _pendingJumpSession;
    final listener = _pendingJumpListener;
    _pendingJumpSession = null;
    _pendingJumpListener = null;
    if (session != null &&
        widget.workspaceController.sessions.contains(session)) {
      if (listener != null) {
        session.removeListener(listener);
      }
      if (clearExpectedBlocked) {
        session.clearExpectedBlockedTab();
      }
      if (clearTabSwitch) {
        session.cancelTabSwitch();
      }
    }
  }

  /// Opens [url] in the room Browser from a tap on a terminal-printed link:
  /// activate a tab for it, then push [BrowserPage] on top of the Terminal so
  /// Back returns straight to the terminal.
  void _openTerminalUrl(String url) {
    _browserWorkspace.newTab(url: url);
    unawaited(_openBrowser());
  }

  /// Opens the in-app demo: the ordinary terminal screen running the bundled,
  /// fully local session (and its bundled files tree). It shares nothing with
  /// the room's live sessions or its store, so a reviewer can exercise the
  /// client with no room, key or node.
  Future<void> _openDemo() async {
    if (_demoPageOpen) return;
    _demoPageOpen = true;
    _alertController.dismiss();
    _syncRoomWatch();
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => DemoTerminalPage(
          themeController: widget.themeController,
          sshRepository: widget.terminalRepository,
        ),
      ),
    );
    _demoPageOpen = false;
    if (mounted) {
      _syncRoomWatch();
    }
  }

  /// Exits [BrowserPage] back to the shell's Browser Hub tab, optionally
  /// focusing the hub's address input (e.g. from `Tabs -> New tab`).
  void _exitBrowserToHub({bool focusAddress = false}) {
    if (focusAddress) {
      _pendingBrowserHubFocus = true;
    }
    if (_selectedTab != 2) {
      setState(() => _selectedTab = 2);
    } else if (focusAddress) {
      setState(() {});
    }
    Navigator.of(context).popUntil((route) => route.isFirst);
  }

  /// Opens the room-wide Browser on its active tab, starting the room's SOCKS5
  /// proxy lazily. The tabs belong to the shell, so popping the page keeps
  /// every tab (and its `WKWebView`) alive.
  Future<void> _openBrowser() async {
    if (_browserPageOpen) return;
    _browserPageOpen = true;
    unawaited(_browserWorkspace.ensureProxy());
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => BrowserPage(
          workspace: _browserWorkspace,
          roomController: widget.roomController,
          palette: widget.themeController.palette,
          onExitToHub: _exitBrowserToHub,
        ),
      ),
    );
    _browserPageOpen = false;
    if (mounted) {
      _dismissWatchedTargetAlert();
      _maybeAutoAckViewedDoneTab();
    }
  }

  Future<void> _openAppearance() async {
    await showThemeSheet(
      context: context,
      controller: widget.themeController,
    );
  }

  /// Opens the Room info page from the room header card: the device-global
  /// netcheck runs on open, and each online node is pinged only on demand.
  Future<void> _openRoomInfo() async {
    if (_roomInfoPageOpen) return;
    _roomInfoPageOpen = true;
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => RoomInfoPage(
          roomController: widget.roomController,
          palette: widget.themeController.palette,
          netcheckProbe: widget.netcheckProbe,
          pingProbe: widget.pingProbe,
          relayHostKey: _effectiveRelayHostKey,
        ),
      ),
    );
    _roomInfoPageOpen = false;
    if (mounted) {
      _dismissWatchedTargetAlert();
      _maybeAutoAckViewedDoneTab();
    }
  }

  /// Locks the app at once; the terminal sessions are torn down in the
  /// background, so a stalled SSH close (a half-open socket after
  /// backgrounding) never delays the lock screen.
  void _lock() {
    widget.lockController.lock();
    unawaited(widget.workspaceController.closeAll());
  }

  /// Disconnects from the room: stops the room's SOCKS5 proxy and returns to
  /// onboarding at once (via [RoomController.disconnect], which persists the
  /// disconnected state), while every live terminal session and browser tab is
  /// torn down in the background so a slow SSH close never freezes the UI.
  Future<void> _disconnect() async {
    final proxy = widget.socksProxy;
    if (proxy != null && proxy.isRunning) {
      proxy.stop();
    }
    _socksNodesSynced = null;
    unawaited(widget.workspaceController.closeAll());
    unawaited(_browserWorkspace.closeAllTabs());
    await widget.roomController.disconnect();
  }
}
