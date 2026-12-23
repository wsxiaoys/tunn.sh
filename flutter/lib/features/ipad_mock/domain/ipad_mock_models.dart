import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// Sidebar layout mode on wide iPad screens.
enum IpadSidebarMode {
  expanded,
  rail,
  hidden,
}

/// Active primary surface in the iPad main pane.
enum IpadMainDestination {
  terminal,
  inbox,
}

/// Display mode for the wide-screen Web Preview surface.
enum IpadPreviewMode {
  closed,
  split,
  full,
}

/// Node filter segment in the sidebar.
enum IpadNodeFilter {
  all,
  active,
  attention,
}

/// Connectivity state of a mock room node.
enum MockNodeStatus {
  online,
  sleeping,
  offline,
}

/// Visual tone for a rendered line in the mock terminal canvas or diff viewer.
enum MockTerminalLineKind {
  normal,
  prompt,
  command,
  added,
  removed,
  info,
  warning,
  accent,
}

@immutable
class MockTerminalLine {
  const MockTerminalLine(
    this.text, {
    this.kind = MockTerminalLineKind.normal,
    this.prefix,
  });

  final String text;
  final MockTerminalLineKind kind;
  final String? prefix;
}

@immutable
class MockChangedFile {
  const MockChangedFile({
    required this.path,
    required this.status,
    required this.additions,
    required this.deletions,
    required this.diffLines,
  });

  final String path;
  final String status; // 'M', 'A', or 'D'
  final int additions;
  final int deletions;
  final List<MockTerminalLine> diffLines;
}

@immutable
class MockPreviewRow {
  const MockPreviewRow({
    required this.label,
    required this.value,
    this.badge,
  });

  final String label;
  final String value;
  final String? badge;
}

@immutable
class MockWebPreview {
  const MockWebPreview({
    required this.port,
    required this.title,
    required this.url,
    required this.statusBadge,
    required this.previewRows,
  });

  final int port;
  final String title;
  final String url;
  final String statusBadge;
  final List<MockPreviewRow> previewRows;
}

@immutable
class MockIpadTab {
  const MockIpadTab({
    required this.id,
    required this.nodeId,
    required this.title,
    required this.harness,
    required this.state,
    required this.statusMessage,
    required this.cwd,
    required this.gitBranch,
    required this.relativeTime,
    required this.lines,
    this.progress,
    this.blockedPrompt,
    this.blockedOptions = const <String>[],
    this.changedFiles = const <MockChangedFile>[],
    this.webPreview,
  });

  final String id;
  final String nodeId;
  final String title;
  final String harness; // 'claude', 'codex', 'pi', or '' (plain shell)
  final AgentState state;
  final int? progress;
  final String statusMessage;
  final String cwd;
  final String gitBranch;
  final String relativeTime;
  final List<MockTerminalLine> lines;
  final String? blockedPrompt;
  final List<String> blockedOptions;
  final List<MockChangedFile> changedFiles;
  final MockWebPreview? webPreview;

  bool get needsAttention =>
      state == AgentState.blocked || state == AgentState.error;

  MockIpadTab copyWith({
    String? title,
    AgentState? state,
    int? progress,
    bool clearProgress = false,
    String? statusMessage,
    String? relativeTime,
    List<MockTerminalLine>? lines,
    String? blockedPrompt,
    bool clearBlockedPrompt = false,
    List<String>? blockedOptions,
  }) {
    return MockIpadTab(
      id: id,
      nodeId: nodeId,
      title: title ?? this.title,
      harness: harness,
      state: state ?? this.state,
      progress: clearProgress ? null : (progress ?? this.progress),
      statusMessage: statusMessage ?? this.statusMessage,
      cwd: cwd,
      gitBranch: gitBranch,
      relativeTime: relativeTime ?? this.relativeTime,
      lines: lines ?? this.lines,
      blockedPrompt: clearBlockedPrompt
          ? null
          : (blockedPrompt ?? this.blockedPrompt),
      blockedOptions: blockedOptions ?? this.blockedOptions,
      changedFiles: changedFiles,
      webPreview: webPreview,
    );
  }
}

@immutable
class MockIpadNode {
  const MockIpadNode({
    required this.id,
    required this.name,
    required this.status,
    required this.platform,
    required this.routeLabel,
    required this.cpuPercent,
    required this.memPercent,
    required this.note,
    required this.tabs,
    this.webPorts = const <int>[],
  });

  final String id;
  final String name;
  final MockNodeStatus status;
  final String platform;
  final String routeLabel;
  final int cpuPercent;
  final int memPercent;
  final String note;
  final List<MockIpadTab> tabs;
  final List<int> webPorts;

  bool get isOnline => status == MockNodeStatus.online;
  bool get isSleeping => status == MockNodeStatus.sleeping;

  int get blockedCount =>
      tabs.where((t) => t.state == AgentState.blocked).length;
  int get errorCount => tabs.where((t) => t.state == AgentState.error).length;
  int get attentionCount => tabs.where((t) => t.needsAttention).length;

  MockIpadNode copyWith({
    MockNodeStatus? status,
    String? routeLabel,
    int? cpuPercent,
    int? memPercent,
    String? note,
    List<MockIpadTab>? tabs,
  }) {
    return MockIpadNode(
      id: id,
      name: name,
      status: status ?? this.status,
      platform: platform,
      routeLabel: routeLabel ?? this.routeLabel,
      cpuPercent: cpuPercent ?? this.cpuPercent,
      memPercent: memPercent ?? this.memPercent,
      note: note ?? this.note,
      tabs: tabs ?? this.tabs,
      webPorts: webPorts,
    );
  }
}

@immutable
class MockInboxItem {
  const MockInboxItem({
    required this.id,
    required this.nodeId,
    required this.tabId,
    required this.nodeName,
    required this.tabTitle,
    required this.harness,
    required this.state,
    required this.summary,
    required this.detail,
    required this.relativeTime,
    required this.unread,
  });

  final String id;
  final String nodeId;
  final String tabId;
  final String nodeName;
  final String tabTitle;
  final String harness;
  final AgentState state;
  final String summary;
  final String detail;
  final String relativeTime;
  final bool unread;

  bool get needsAttention =>
      state == AgentState.blocked || state == AgentState.error;

  MockInboxItem copyWith({
    AgentState? state,
    String? summary,
    String? detail,
    String? relativeTime,
    bool? unread,
  }) {
    return MockInboxItem(
      id: id,
      nodeId: nodeId,
      tabId: tabId,
      nodeName: nodeName,
      tabTitle: tabTitle,
      harness: harness,
      state: state ?? this.state,
      summary: summary ?? this.summary,
      detail: detail ?? this.detail,
      relativeTime: relativeTime ?? this.relativeTime,
      unread: unread ?? this.unread,
    );
  }
}

/// Interactive state controller for the iPad workspace UI mock.
class IpadWorkspaceMockController extends ChangeNotifier {
  IpadWorkspaceMockController() {
    _nodes = _buildInitialNodes();
    _inboxItems = _buildInitialInbox();
    _expandedNodeIds = <String>{'workstation-a', 'build-linux'};
    _selectedNodeId = 'workstation-a';
    _selectedTabId = 'ws-claude';
  }

  static const List<AppPalette> _cyclePalettes = <AppPalette>[
    AppPalette.tunn,
    AppPalette.tokyoNight,
    AppPalette.catppuccin,
    AppPalette.nord,
  ];

  final String roomName = 'calm-cedar-42';
  final String selfLabel = 'dev';

  late List<MockIpadNode> _nodes;
  late List<MockInboxItem> _inboxItems;
  late Set<String> _expandedNodeIds;
  late String _selectedNodeId;
  String? _selectedTabId;

  IpadSidebarMode _sidebarMode = IpadSidebarMode.expanded;
  bool _portraitDrawerOpen = false;
  IpadMainDestination _destination = IpadMainDestination.terminal;
  IpadNodeFilter _nodeFilter = IpadNodeFilter.all;
  bool _filesInspectorOpen = false;
  IpadPreviewMode _previewMode = IpadPreviewMode.closed;
  int _selectedFileIndex = 0;
  bool _composeBarOpen = false;
  bool _softKeyboardOpen = false;
  bool _desktopMode = false;
  bool _onboardingOpen = false;
  bool _roomInfoOpen = false;
  bool _quickSwitcherOpen = false;
  String _quickSwitcherQuery = '';
  AppPalette _palette = AppPalette.tunn;
  Brightness _brightness = Brightness.dark;
  bool _exitNodeEnabled = false;
  int _createdTabCounter = 0;

  List<MockIpadNode> get nodes => List<MockIpadNode>.unmodifiable(_nodes);
  List<MockInboxItem> get inboxItems =>
      List<MockInboxItem>.unmodifiable(_inboxItems);
  Set<String> get expandedNodeIds => Set<String>.unmodifiable(_expandedNodeIds);
  String get selectedNodeId => _selectedNodeId;
  String? get selectedTabId => _selectedTabId;

  IpadSidebarMode get sidebarMode => _sidebarMode;
  bool get portraitDrawerOpen => _portraitDrawerOpen;
  IpadMainDestination get destination => _destination;
  IpadNodeFilter get nodeFilter => _nodeFilter;
  bool get filesInspectorOpen => _filesInspectorOpen;
  IpadPreviewMode get previewMode => _previewMode;
  bool get webPreviewOpen => _previewMode != IpadPreviewMode.closed;
  int get selectedFileIndex => _selectedFileIndex;
  bool get composeBarOpen => _composeBarOpen;
  bool get softKeyboardOpen => _softKeyboardOpen;
  bool get desktopMode => _desktopMode;
  bool get onboardingOpen => _onboardingOpen;
  bool get roomInfoOpen => _roomInfoOpen;
  bool get quickSwitcherOpen => _quickSwitcherOpen;
  String get quickSwitcherQuery => _quickSwitcherQuery;
  AppPalette get palette => _palette;
  Brightness get brightness => _brightness;
  bool get exitNodeEnabled => _exitNodeEnabled;
  String get exitNodeLabel => _exitNodeEnabled ? 'VPN · tokyo-edge' : 'Direct';

  int get onlineNodeCount => _nodes.where((n) => n.isOnline).length;

  int get unreadInboxCount => _inboxItems.where((i) => i.unread).length;

  int get attentionInboxCount =>
      _inboxItems.where((i) => i.needsAttention).length;

  MockIpadNode get selectedNode => _nodes.firstWhere(
    (n) => n.id == _selectedNodeId,
    orElse: () => _nodes.first,
  );

  MockIpadTab? get selectedTab {
    final node = selectedNode;
    if (node.tabs.isEmpty) {
      return null;
    }
    for (final tab in node.tabs) {
      if (tab.id == _selectedTabId) {
        return tab;
      }
    }
    return node.tabs.first;
  }

  /// All tabs across all nodes that currently require attention (blocked/error).
  List<({MockIpadNode node, MockIpadTab tab})> get attentionTabs {
    final result = <({MockIpadNode node, MockIpadTab tab})>[];
    for (final node in _nodes) {
      for (final tab in node.tabs) {
        if (tab.needsAttention) {
          result.add((node: node, tab: tab));
        }
      }
    }
    return result;
  }

  /// Attention tabs other than the currently selected terminal tab.
  int get otherAttentionCount {
    final currentId = _destination == IpadMainDestination.terminal
        ? _selectedTabId
        : null;
    return attentionTabs.where((e) => e.tab.id != currentId).length;
  }

  List<MockIpadNode> get filteredNodes {
    return switch (_nodeFilter) {
      IpadNodeFilter.all => _nodes,
      IpadNodeFilter.active => _nodes.where((n) => n.isOnline).toList(),
      IpadNodeFilter.attention =>
        _nodes.where((n) => n.attentionCount > 0).toList(),
    };
  }

  bool isNodeExpanded(String nodeId) => _expandedNodeIds.contains(nodeId);

  void selectTab(String nodeId, String tabId) {
    _selectedNodeId = nodeId;
    _selectedTabId = tabId;
    _destination = IpadMainDestination.terminal;
    _expandedNodeIds.add(nodeId);
    _portraitDrawerOpen = false;
    _selectedFileIndex = 0;
    notifyListeners();
  }

  void selectNode(String nodeId) {
    final node = _nodes.firstWhere(
      (n) => n.id == nodeId,
      orElse: () => _nodes.first,
    );
    _selectedNodeId = node.id;
    _selectedTabId = node.tabs.isNotEmpty ? node.tabs.first.id : null;
    _destination = IpadMainDestination.terminal;
    if (node.isOnline) {
      _expandedNodeIds.add(node.id);
    }
    _portraitDrawerOpen = false;
    _selectedFileIndex = 0;
    notifyListeners();
  }

  void wakeNode(String nodeId) {
    final index = _nodes.indexWhere((n) => n.id == nodeId);
    if (index < 0) return;
    final node = _nodes[index];
    if (node.isOnline) return;
    final newTab = MockIpadTab(
      id: '$nodeId-shell-${++_createdTabCounter}',
      nodeId: nodeId,
      title: 'zsh',
      harness: '',
      state: AgentState.idle,
      statusMessage: 'Connected after wake',
      cwd: '~/workspace',
      gitBranch: 'main',
      relativeTime: 'just now',
      lines: const <MockTerminalLine>[
        MockTerminalLine(
          'Waking node via room relay… online in 1.4s.',
          kind: MockTerminalLineKind.info,
        ),
        MockTerminalLine(
          'dev@gpu-box ~/workspace (main) % ',
          kind: MockTerminalLineKind.prompt,
        ),
      ],
    );
    _nodes[index] = node.copyWith(
      status: MockNodeStatus.online,
      routeLabel: 'Peer · 19ms',
      cpuPercent: 12,
      memPercent: 28,
      note: 'Online',
      tabs: <MockIpadTab>[newTab],
    );
    _expandedNodeIds.add(nodeId);
    _selectedNodeId = nodeId;
    _selectedTabId = newTab.id;
    _destination = IpadMainDestination.terminal;
    notifyListeners();
  }

  void openInbox() {
    _destination = IpadMainDestination.inbox;
    _portraitDrawerOpen = false;
    notifyListeners();
  }

  void toggleNodeExpanded(String nodeId) {
    if (_expandedNodeIds.contains(nodeId)) {
      _expandedNodeIds.remove(nodeId);
    } else {
      _expandedNodeIds.add(nodeId);
    }
    notifyListeners();
  }

  void addTab(String nodeId) {
    final index = _nodes.indexWhere((n) => n.id == nodeId);
    if (index < 0) return;
    final node = _nodes[index];
    if (!node.isOnline) return;

    _createdTabCounter += 1;
    final tabId = '$nodeId-shell-$_createdTabCounter';
    final newTab = MockIpadTab(
      id: tabId,
      nodeId: nodeId,
      title: 'zsh #${node.tabs.length + 1}',
      harness: '',
      state: AgentState.idle,
      statusMessage: 'Interactive shell',
      cwd: '~/p/tunn.sh',
      gitBranch: 'main',
      relativeTime: 'just now',
      lines: <MockTerminalLine>[
        MockTerminalLine(
          'Connected to ${node.name} (${node.routeLabel})',
          kind: MockTerminalLineKind.info,
        ),
        MockTerminalLine(
          '$selfLabel@${node.name} ~/p/tunn.sh (main) % ',
          kind: MockTerminalLineKind.prompt,
        ),
      ],
    );
    _nodes[index] = node.copyWith(
      tabs: <MockIpadTab>[...node.tabs, newTab],
    );
    _expandedNodeIds.add(nodeId);
    _selectedNodeId = nodeId;
    _selectedTabId = tabId;
    _destination = IpadMainDestination.terminal;
    _portraitDrawerOpen = false;
    notifyListeners();
  }

  void approveBlockedTab(String tabId) {
    _resolveBlockedTab(
      tabId: tabId,
      approved: true,
    );
  }

  void denyBlockedTab(String tabId) {
    _resolveBlockedTab(
      tabId: tabId,
      approved: false,
    );
  }

  void _resolveBlockedTab({
    required String tabId,
    required bool approved,
  }) {
    for (var n = 0; n < _nodes.length; n++) {
      final node = _nodes[n];
      final tIndex = node.tabs.indexWhere((t) => t.id == tabId);
      if (tIndex < 0) continue;
      final tab = node.tabs[tIndex];
      final updatedLines = <MockTerminalLine>[
        ...tab.lines,
        MockTerminalLine(
          approved
              ? '✓ Approved by $selfLabel — running alembic upgrade head…'
              : '✕ Denied by $selfLabel — skipped migration step.',
          kind: approved
              ? MockTerminalLineKind.added
              : MockTerminalLineKind.warning,
        ),
        MockTerminalLine(
          approved
              ? 'INFO  [alembic.runtime.migration] Running upgrade 0041 -> 0042, add_ipad_layout_prefs'
              : 'Waiting for next instruction…',
          kind: MockTerminalLineKind.info,
        ),
      ];
      final updatedTab = tab.copyWith(
        state: approved ? AgentState.working : AgentState.idle,
        progress: approved ? 72 : null,
        clearProgress: !approved,
        statusMessage: approved
            ? 'Applying schema migration (0042)'
            : 'Migration skipped',
        relativeTime: 'just now',
        lines: updatedLines,
        clearBlockedPrompt: true,
        blockedOptions: const <String>[],
      );
      final updatedTabs = List<MockIpadTab>.of(node.tabs);
      updatedTabs[tIndex] = updatedTab;
      _nodes[n] = node.copyWith(tabs: updatedTabs);

      for (var i = 0; i < _inboxItems.length; i++) {
        if (_inboxItems[i].tabId == tabId) {
          _inboxItems[i] = _inboxItems[i].copyWith(
            state: approved ? AgentState.working : AgentState.idle,
            summary: approved
                ? 'Approved: alembic upgrade head'
                : 'Denied: alembic upgrade head',
            relativeTime: 'just now',
            unread: false,
          );
        }
      }
      notifyListeners();
      return;
    }
  }

  void sendComposeMessage(String rawText) {
    final text = rawText.trim();
    final tab = selectedTab;
    if (text.isEmpty || tab == null) return;

    final nIndex = _nodes.indexWhere((n) => n.id == tab.nodeId);
    if (nIndex < 0) return;
    final node = _nodes[nIndex];
    final tIndex = node.tabs.indexWhere((t) => t.id == tab.id);
    if (tIndex < 0) return;

    final updatedLines = <MockTerminalLine>[
      ...tab.lines,
      MockTerminalLine(
        '$selfLabel> $text',
        kind: MockTerminalLineKind.command,
      ),
    ];
    final updatedTabs = List<MockIpadTab>.of(node.tabs);
    updatedTabs[tIndex] = tab.copyWith(
      lines: updatedLines,
      relativeTime: 'just now',
    );
    _nodes[nIndex] = node.copyWith(tabs: updatedTabs);
    notifyListeners();
  }

  void jumpToNextBlocked() {
    final items = attentionTabs;
    if (items.isEmpty) return;
    final currentIndex = items.indexWhere((e) => e.tab.id == _selectedTabId);
    final next = items[(currentIndex + 1) % items.length];
    selectTab(next.node.id, next.tab.id);
  }

  void toggleFilesInspector() {
    _filesInspectorOpen = !_filesInspectorOpen;
    if (_filesInspectorOpen && _previewMode != IpadPreviewMode.closed) {
      _previewMode = IpadPreviewMode.closed;
    }
    notifyListeners();
  }

  void closeFilesInspector() {
    if (!_filesInspectorOpen) return;
    _filesInspectorOpen = false;
    notifyListeners();
  }

  void toggleWebPreview([IpadPreviewMode? mode]) {
    if (mode != null) {
      _previewMode = _previewMode == mode ? IpadPreviewMode.closed : mode;
    } else {
      _previewMode = _previewMode == IpadPreviewMode.closed
          ? IpadPreviewMode.split
          : IpadPreviewMode.closed;
    }
    if (_previewMode != IpadPreviewMode.closed) {
      _filesInspectorOpen = false;
      _destination = IpadMainDestination.terminal;
    }
    notifyListeners();
  }

  void openWebPreview({bool full = false}) {
    _previewMode = full ? IpadPreviewMode.full : IpadPreviewMode.split;
    _filesInspectorOpen = false;
    _destination = IpadMainDestination.terminal;
    notifyListeners();
  }

  void toggleWebPreviewExpanded() {
    if (_previewMode == IpadPreviewMode.closed) {
      _previewMode = IpadPreviewMode.full;
    } else if (_previewMode == IpadPreviewMode.split) {
      _previewMode = IpadPreviewMode.full;
    } else {
      _previewMode = IpadPreviewMode.split;
    }
    _filesInspectorOpen = false;
    notifyListeners();
  }

  void closeWebPreview() {
    if (_previewMode == IpadPreviewMode.closed) return;
    _previewMode = IpadPreviewMode.closed;
    notifyListeners();
  }

  void selectFileIndex(int index) {
    if (_selectedFileIndex == index) return;
    _selectedFileIndex = index;
    notifyListeners();
  }

  void toggleComposeBar() {
    _composeBarOpen = !_composeBarOpen;
    if (_composeBarOpen) {
      _softKeyboardOpen = true;
    }
    notifyListeners();
  }

  void toggleSoftKeyboard() {
    _softKeyboardOpen = !_softKeyboardOpen;
    notifyListeners();
  }

  void setSoftKeyboardOpen(bool open) {
    if (_softKeyboardOpen == open) return;
    _softKeyboardOpen = open;
    notifyListeners();
  }

  void setDesktopMode(bool enabled) {
    if (_desktopMode == enabled) return;
    _desktopMode = enabled;
    if (enabled) {
      _softKeyboardOpen = false;
    }
    notifyListeners();
  }

  void setOnboardingOpen(bool open) {
    if (_onboardingOpen == open) return;
    _onboardingOpen = open;
    notifyListeners();
  }

  void openRoomInfo() {
    if (_roomInfoOpen) return;
    _roomInfoOpen = true;
    notifyListeners();
  }

  void closeRoomInfo() {
    if (!_roomInfoOpen) return;
    _roomInfoOpen = false;
    notifyListeners();
  }

  void toggleSidebarMode() {
    _sidebarMode = _sidebarMode == IpadSidebarMode.expanded
        ? IpadSidebarMode.rail
        : IpadSidebarMode.expanded;
    notifyListeners();
  }

  void setPortraitDrawerOpen(bool open) {
    if (_portraitDrawerOpen == open) return;
    _portraitDrawerOpen = open;
    notifyListeners();
  }

  void setNodeFilter(IpadNodeFilter filter) {
    if (_nodeFilter == filter) return;
    _nodeFilter = filter;
    notifyListeners();
  }

  void openQuickSwitcher() {
    _quickSwitcherOpen = true;
    _quickSwitcherQuery = '';
    notifyListeners();
  }

  void closeQuickSwitcher() {
    if (!_quickSwitcherOpen) return;
    _quickSwitcherOpen = false;
    _quickSwitcherQuery = '';
    notifyListeners();
  }

  void setQuickSwitcherQuery(String query) {
    if (_quickSwitcherQuery == query) return;
    _quickSwitcherQuery = query;
    notifyListeners();
  }

  void toggleBrightness() {
    _brightness = _brightness == Brightness.dark
        ? Brightness.light
        : Brightness.dark;
    notifyListeners();
  }

  void cyclePalette() {
    final idx = _cyclePalettes.indexOf(_palette);
    _palette = _cyclePalettes[(idx + 1) % _cyclePalettes.length];
    notifyListeners();
  }

  void toggleExitNode() {
    _exitNodeEnabled = !_exitNodeEnabled;
    notifyListeners();
  }

  void markAllInboxRead() {
    _inboxItems = _inboxItems
        .map((item) => item.copyWith(unread: false))
        .toList();
    notifyListeners();
  }

  List<MockIpadNode> _buildInitialNodes() {
    return <MockIpadNode>[
      const MockIpadNode(
        id: 'workstation-a',
        name: 'workstation-a',
        status: MockNodeStatus.online,
        platform: 'darwin/arm64',
        routeLabel: 'Direct · 8ms',
        cpuPercent: 18,
        memPercent: 42,
        note: 'Online',
        webPorts: <int>[3000, 5173],
        tabs: <MockIpadTab>[
          MockIpadTab(
            id: 'ws-claude',
            nodeId: 'workstation-a',
            title: 'Claude · DB Migration',
            harness: 'claude',
            state: AgentState.blocked,
            statusMessage: 'Waiting for migration approval',
            cwd: '~/p/tunn.sh',
            gitBranch: 'feat/ipad-shell',
            relativeTime: '2m',
            blockedPrompt: 'Run database migration: alembic upgrade head?',
            blockedOptions: <String>['Approve', 'Deny'],
            lines: <MockTerminalLine>[
              MockTerminalLine(
                'dev@workstation-a ~/p/tunn.sh (feat/ipad-shell) % claude',
                kind: MockTerminalLineKind.prompt,
              ),
              MockTerminalLine(
                '● Read(migrations/versions/0042_ipad_layout_prefs.py)',
                kind: MockTerminalLineKind.info,
              ),
              MockTerminalLine(
                '● Edit(server/store/workspace_prefs.go)  +48 -6',
                kind: MockTerminalLineKind.accent,
              ),
              MockTerminalLine(
                '  + func (s *Store) SaveLayoutPrefs(ctx context.Context, p LayoutPrefs) error {',
                kind: MockTerminalLineKind.added,
              ),
              MockTerminalLine(
                '  - func (s *Store) SaveLayout(ctx context.Context, raw []byte) error {',
                kind: MockTerminalLineKind.removed,
              ),
              MockTerminalLine(
                '● Bash(alembic check)  → 1 pending head revision (0042)',
                kind: MockTerminalLineKind.info,
              ),
              MockTerminalLine(
                '⚠ Permission required: execute `alembic upgrade head` against local dev DB.',
                kind: MockTerminalLineKind.warning,
              ),
            ],
            changedFiles: <MockChangedFile>[
              MockChangedFile(
                path: 'server/store/workspace_prefs.go',
                status: 'M',
                additions: 48,
                deletions: 6,
                diffLines: <MockTerminalLine>[
                  MockTerminalLine(
                    '@@ -84,9 +84,15 @@ type LayoutPrefs struct {',
                    kind: MockTerminalLineKind.info,
                  ),
                  MockTerminalLine(
                    '   SidebarMode   string `json:"sidebar_mode"`',
                  ),
                  MockTerminalLine(
                    '+  InspectorOpen bool   `json:"inspector_open"`',
                    kind: MockTerminalLineKind.added,
                  ),
                  MockTerminalLine(
                    '+  InspectorTab  string `json:"inspector_tab"`',
                    kind: MockTerminalLineKind.added,
                  ),
                  MockTerminalLine(
                    '-  DrawerWidth   int    `json:"drawer_width"`',
                    kind: MockTerminalLineKind.removed,
                  ),
                ],
              ),
              MockChangedFile(
                path: 'migrations/versions/0042_ipad_layout_prefs.py',
                status: 'A',
                additions: 34,
                deletions: 0,
                diffLines: <MockTerminalLine>[
                  MockTerminalLine(
                    '@@ -0,0 +1,12 @@',
                    kind: MockTerminalLineKind.info,
                  ),
                  MockTerminalLine(
                    '+ def upgrade() -> None:',
                    kind: MockTerminalLineKind.added,
                  ),
                  MockTerminalLine(
                    '+     op.add_column("workspace_prefs", sa.Column("inspector_open", sa.Boolean()))',
                    kind: MockTerminalLineKind.added,
                  ),
                ],
              ),
              MockChangedFile(
                path: 'flutter/lib/features/ipad_mock/ipad_workspace_mock_page.dart',
                status: 'M',
                additions: 112,
                deletions: 14,
                diffLines: <MockTerminalLine>[
                  MockTerminalLine(
                    '@@ -18,6 +18,12 @@ class IpadWorkspaceMockPage extends StatelessWidget {',
                    kind: MockTerminalLineKind.info,
                  ),
                  MockTerminalLine(
                    '+  static const double wideBreakpoint = 960;',
                    kind: MockTerminalLineKind.added,
                  ),
                  MockTerminalLine(
                    '+  static const double splitInspectorBreakpoint = 1100;',
                    kind: MockTerminalLineKind.added,
                  ),
                ],
              ),
            ],
            webPreview: MockWebPreview(
              port: 3000,
              title: 'tunn.sh Local Dashboard',
              url: 'http://localhost:3000/dashboard',
              statusBadge: '200 OK · Vite HMR',
              previewRows: <MockPreviewRow>[
                MockPreviewRow(
                  label: 'Active Tunnel',
                  value: 'workstation-a:3000 via loopback',
                  badge: 'Live',
                ),
                MockPreviewRow(
                  label: 'Room Peers',
                  value: '2 online · 1 sleeping · 1 offline',
                ),
                MockPreviewRow(
                  label: 'Hot Reload',
                  value: 'Last rebuild 140ms ago',
                  badge: 'Synced',
                ),
              ],
            ),
          ),
          MockIpadTab(
            id: 'ws-codex',
            nodeId: 'workstation-a',
            title: 'Codex · Layout Tests',
            harness: 'codex',
            state: AgentState.working,
            progress: 64,
            statusMessage: 'Running responsive breakpoint suite',
            cwd: '~/p/tunn.sh/flutter',
            gitBranch: 'feat/ipad-shell',
            relativeTime: 'now',
            lines: <MockTerminalLine>[
              MockTerminalLine(
                'dev@workstation-a ~/p/tunn.sh/flutter (feat/ipad-shell) % codex',
                kind: MockTerminalLineKind.prompt,
              ),
              MockTerminalLine(
                '› Running widget tests across 1194×834, 1366×1024, and 834×1194…',
                kind: MockTerminalLineKind.accent,
              ),
              MockTerminalLine(
                '  00:02 +7: landscape rail collapse preserves active terminal',
                kind: MockTerminalLineKind.added,
              ),
              MockTerminalLine(
                '  00:03 +11: portrait drawer opens over scrim without overflow',
                kind: MockTerminalLineKind.added,
              ),
              MockTerminalLine(
                '  64% · verifying keyboard shortcuts (⌘K, ⌘\\, ⌘B, ⌘I)…',
                kind: MockTerminalLineKind.info,
              ),
            ],
            changedFiles: <MockChangedFile>[
              MockChangedFile(
                path: 'flutter/test/features/ipad_mock/ipad_workspace_mock_test.dart',
                status: 'A',
                additions: 210,
                deletions: 0,
                diffLines: <MockTerminalLine>[
                  MockTerminalLine(
                    '@@ -0,0 +1,14 @@',
                    kind: MockTerminalLineKind.info,
                  ),
                  MockTerminalLine(
                    '+ testWidgets("landscape 1194x834 renders cleanly", (tester) async {',
                    kind: MockTerminalLineKind.added,
                  ),
                  MockTerminalLine(
                    '+   await tester.binding.setSurfaceSize(const Size(1194, 834));',
                    kind: MockTerminalLineKind.added,
                  ),
                ],
              ),
            ],
          ),
          MockIpadTab(
            id: 'ws-zsh',
            nodeId: 'workstation-a',
            title: 'zsh',
            harness: '',
            state: AgentState.idle,
            statusMessage: 'Idle shell',
            cwd: '~/p/tunn.sh',
            gitBranch: 'feat/ipad-shell',
            relativeTime: '12m',
            lines: <MockTerminalLine>[
              MockTerminalLine(
                'dev@workstation-a ~/p/tunn.sh (feat/ipad-shell) % git status -sb',
                kind: MockTerminalLineKind.prompt,
              ),
              MockTerminalLine('## feat/ipad-shell...origin/main'),
              MockTerminalLine(
                ' M server/store/workspace_prefs.go',
                kind: MockTerminalLineKind.warning,
              ),
              MockTerminalLine(
                '?? migrations/versions/0042_ipad_layout_prefs.py',
                kind: MockTerminalLineKind.added,
              ),
              MockTerminalLine(
                'dev@workstation-a ~/p/tunn.sh (feat/ipad-shell) % ',
                kind: MockTerminalLineKind.prompt,
              ),
            ],
          ),
        ],
      ),
      const MockIpadNode(
        id: 'build-linux',
        name: 'build-linux',
        status: MockNodeStatus.online,
        platform: 'linux/amd64',
        routeLabel: 'Peer · 24ms',
        cpuPercent: 41,
        memPercent: 58,
        note: 'Online',
        webPorts: <int>[8080],
        tabs: <MockIpadTab>[
          MockIpadTab(
            id: 'bl-pi',
            nodeId: 'build-linux',
            title: 'Pi · Release Artifacts',
            harness: 'pi',
            state: AgentState.done,
            statusMessage: 'Published linux/arm64 tarball',
            cwd: '~/builds/runner',
            gitBranch: 'main',
            relativeTime: '6m',
            lines: <MockTerminalLine>[
              MockTerminalLine(
                'dev@build-linux ~/builds/runner (main) % pi --ship',
                kind: MockTerminalLineKind.prompt,
              ),
              MockTerminalLine(
                '✓ Built tunn-linux-arm64.tar.gz (14.2 MB)',
                kind: MockTerminalLineKind.added,
              ),
              MockTerminalLine(
                '✓ Verified SHA-256 checksums and uploaded to staging bucket.',
                kind: MockTerminalLineKind.added,
              ),
            ],
            webPreview: MockWebPreview(
              port: 8080,
              title: 'Build Runner Telemetry',
              url: 'http://localhost:8080/status',
              statusBadge: 'Healthy · 0 queued',
              previewRows: <MockPreviewRow>[
                MockPreviewRow(
                  label: 'Last Artifact',
                  value: 'tunn-linux-arm64.tar.gz',
                  badge: 'Passed',
                ),
                MockPreviewRow(
                  label: 'Runner Load',
                  value: '41% CPU · 58% RAM',
                ),
              ],
            ),
          ),
          MockIpadTab(
            id: 'bl-claude',
            nodeId: 'build-linux',
            title: 'Claude · Retry Test',
            harness: 'claude',
            state: AgentState.error,
            statusMessage: 'Integration test suite exited 1',
            cwd: '~/builds/api',
            gitBranch: 'fix/ws-retry',
            relativeTime: '4m',
            lines: <MockTerminalLine>[
              MockTerminalLine(
                'dev@build-linux ~/builds/api (fix/ws-retry) % go test ./internal/relay/...',
                kind: MockTerminalLineKind.prompt,
              ),
              MockTerminalLine(
                '--- FAIL: TestReconnectBackoffCeiling (0.42s)',
                kind: MockTerminalLineKind.removed,
              ),
              MockTerminalLine(
                '    relay_test.go:118: expected <= 5s backoff, got 8.2s',
                kind: MockTerminalLineKind.removed,
              ),
              MockTerminalLine(
                'FAIL    tunn.sh/internal/relay  0.614s',
                kind: MockTerminalLineKind.warning,
              ),
            ],
            changedFiles: <MockChangedFile>[
              MockChangedFile(
                path: 'internal/relay/reconnect.go',
                status: 'M',
                additions: 12,
                deletions: 4,
                diffLines: <MockTerminalLine>[
                  MockTerminalLine(
                    '@@ -41,7 +41,10 @@ func nextBackoff(attempt int) time.Duration {',
                    kind: MockTerminalLineKind.info,
                  ),
                  MockTerminalLine(
                    '- return base << attempt',
                    kind: MockTerminalLineKind.removed,
                  ),
                  MockTerminalLine(
                    '+ return min(base<<attempt, 5*time.Second)',
                    kind: MockTerminalLineKind.added,
                  ),
                ],
              ),
            ],
          ),
        ],
      ),
      const MockIpadNode(
        id: 'gpu-box',
        name: 'gpu-box',
        status: MockNodeStatus.sleeping,
        platform: 'linux/amd64',
        routeLabel: 'sleeps · wakes on connect',
        cpuPercent: 0,
        memPercent: 0,
        note: 'Sleeping after 30m idle',
        tabs: <MockIpadTab>[],
      ),
      const MockIpadNode(
        id: 'dev-laptop',
        name: 'dev-laptop',
        status: MockNodeStatus.offline,
        platform: 'darwin/arm64',
        routeLabel: 'offline',
        cpuPercent: 0,
        memPercent: 0,
        note: 'Last seen 3h ago',
        tabs: <MockIpadTab>[],
      ),
    ];
  }

  List<MockInboxItem> _buildInitialInbox() {
    return <MockInboxItem>[
      const MockInboxItem(
        id: 'inbox-1',
        nodeId: 'workstation-a',
        tabId: 'ws-claude',
        nodeName: 'workstation-a',
        tabTitle: 'Claude · DB Migration',
        harness: 'claude',
        state: AgentState.blocked,
        summary: 'Run database migration: alembic upgrade head?',
        detail:
            'Generated revision 0042_ipad_layout_prefs.py and updated workspace_prefs.go. Waiting for confirmation before running against local dev DB.',
        relativeTime: '2m',
        unread: true,
      ),
      const MockInboxItem(
        id: 'inbox-2',
        nodeId: 'build-linux',
        tabId: 'bl-claude',
        nodeName: 'build-linux',
        tabTitle: 'Claude · Retry Test',
        harness: 'claude',
        state: AgentState.error,
        summary: 'TestReconnectBackoffCeiling failed (expected <= 5s, got 8.2s)',
        detail:
            'go test ./internal/relay/... exited with status 1 in ~/builds/api on branch fix/ws-retry.',
        relativeTime: '4m',
        unread: true,
      ),
      const MockInboxItem(
        id: 'inbox-3',
        nodeId: 'build-linux',
        tabId: 'bl-pi',
        nodeName: 'build-linux',
        tabTitle: 'Pi · Release Artifacts',
        harness: 'pi',
        state: AgentState.done,
        summary: 'Published linux/arm64 tarball (14.2 MB)',
        detail:
            'Checksums verified and uploaded to staging bucket from ~/builds/runner.',
        relativeTime: '6m',
        unread: false,
      ),
    ];
  }
}
