import 'dart:async';

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/terminal/domain/agent_display.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_files_paths.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/agent_harness_icon.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_folder_browser_view.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

export 'package:conduit/features/terminal/domain/agent_display.dart'
    show agentStatusLabel, agentStatusSubtitle;
export 'package:conduit/features/terminal/presentation/widgets/terminal_folder_browser_view.dart'
    show
        terminalFolderBrowserBackKey,
        terminalFolderBrowserHomeKey,
        terminalFolderBrowserMkdirConfirmKey,
        terminalFolderBrowserMkdirFieldKey,
        terminalFolderBrowserMkdirKey,
        terminalFolderBrowserParentKey,
        terminalFolderBrowserRowKey,
        terminalFolderBrowserSelectKey,
        terminalFolderBrowserViewKey;

/// The `[N]` tab button.
const terminalTabCountButtonKey = Key('terminalTabCountButton');

/// The tab selector bottom sheet.
const terminalTabSelectorKey = Key('terminalTabSelector');

/// The sheet's footer action that opens the in-sheet New tab configurator.
const terminalTabSelectorNewTabKey = Key('terminalTabSelectorNewTab');

/// The sheet's footer 1-tap quick default-Agent button.
const terminalTabSelectorQuickAgentKey = Key('terminalTabSelectorQuickAgent');

/// One workspace group's `+` in the sheet: opens the in-sheet New tab view
/// prefilled with that workspace/folder.
Key terminalTabSelectorGroupNewTabKey(String workspace) =>
    Key('terminalTabSelectorGroupNew:$workspace');

/// The in-sheet New tab configurator view.
const terminalNewTabViewKey = Key('terminalNewTabView');

/// Back button returning from the New tab view to the tab list.
const terminalNewTabBackKey = Key('terminalNewTabBack');

/// One launch-target chip in the New tab view: `''` is Shell, any other value
/// is a coding-agent harness id.
Key terminalNewTabHarnessKey(String harness) =>
    Key('terminalNewTabHarness:$harness');

/// Directory text field in the New tab view (shown for cwd-capable muxers).
const terminalNewTabDirectoryFieldKey = Key('terminalNewTabDirectoryField');

/// Toggle expanding or collapsing the compact directory pill in the New tab view.
const terminalNewTabDirectoryToggleKey = Key('terminalNewTabDirectoryToggle');

/// Multiline initial prompt field in the New tab view (shown for coding agents).
const terminalNewTabPromptFieldKey = Key('terminalNewTabPromptField');

/// Browse button opening the in-sheet folder browser.
const terminalNewTabBrowseKey = Key('terminalNewTabBrowse');

/// One recent-folder suggestion chip in the New tab view.
Key terminalNewTabRecentDirKey(String path) =>
    Key('terminalNewTabRecentDir:$path');

/// One native workspace chip in the New tab view (`herdr`, `tuios`).
Key terminalNewTabWorkspaceKey(String workspace) =>
    Key('terminalNewTabWorkspace:$workspace');

/// Primary submit button in the New tab view.
const terminalNewTabSubmitKey = Key('terminalNewTabSubmit');

/// One tab's row in the sheet.
Key terminalTabRowKey(String id) => Key('terminalTabRow:$id');

/// One tab's close button in the sheet.
Key terminalTabCloseKey(String id) => Key('terminalTabClose:$id');

/// The `[N]` button's corner dot: a background tab's agent is blocked.
const terminalTabAlertDotKey = Key('terminalTabAlertDot');

/// One tab's agent status dot in the sheet.
Key terminalTabStatusDotKey(String id) => Key('terminalTabStatusDot:$id');

/// The subtle degraded-control-channel notice banner inside the tab sheet.
const terminalTabDegradedNoticeKey = Key('terminalTabDegradedNotice');

/// The inline tab-action failure banner inside the tab sheet.
const terminalTabActionErrorKey = Key('terminalTabActionError');

/// The chromatic accent colour for an attention-worthy agent [state], or null
/// for passive states ([AgentState.working] and [AgentState.idle]) that do not
/// need human attention and render in toned-down monochrome instead.
Color? agentStatusColor(
  AgentState state,
  AppPalette palette,
  Brightness brightness,
) => switch (state) {
  AgentState.idle || AgentState.working => null,
  // Warm coral: urgent, but distinct from a hard error's red.
  AgentState.blocked => Color.lerp(
    palette.dangerFor(brightness),
    palette.warningFor(brightness),
    0.35,
  )!,
  AgentState.done => palette.success,
  AgentState.error => palette.dangerFor(brightness),
};

/// The dot colour for an agent [state] in compact tab rows: chromatic for
/// attention states ([AgentState.blocked], [AgentState.done],
/// [AgentState.error]), muted monochrome for [AgentState.working], and null
/// for [AgentState.idle] so resting tabs draw nothing.
Color? agentStatusDotColor(
  AgentState state,
  AppPalette palette,
  Brightness brightness,
) =>
    agentStatusColor(state, palette, brightness) ??
    switch (state) {
      AgentState.working => palette
          .foregroundFor(brightness)
          .withValues(alpha: 0.45),
      AgentState.idle => null,
      _ => null,
    };

/// A small status dot (solid by default, or a hollow ring when [outlined]).
class AgentStatusDot extends StatelessWidget {
  const AgentStatusDot({
    required this.color,
    this.size = 8,
    this.ring,
    this.outlined = false,
    super.key,
  });

  final Color color;
  final double size;

  /// An optional outline that separates a solid dot from what it overlaps.
  final Color? ring;

  /// Draws a hollow monochrome ring instead of a solid filled circle.
  final bool outlined;

  @override
  Widget build(BuildContext context) {
    final ring = this.ring;
    return Container(
      width: size,
      height: size,
      decoration: BoxDecoration(
        color: outlined ? Colors.transparent : color,
        shape: BoxShape.circle,
        border: outlined
            ? Border.all(color: color, width: 1.5)
            : (ring == null ? null : Border.all(color: ring, width: 1.5)),
      ),
    );
  }
}

/// The `[N]` badge itself: the muxer's tab count in a rounded square, plus the
/// coral corner dot when a background tab's agent is blocked. Drawn by the
/// key bar's `[N]` keycap.
class TerminalTabBadge extends StatelessWidget {
  const TerminalTabBadge({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.foreground,
    required this.ring,
    this.height = 20,
    this.minWidth = 20,
    this.radius = 5,
    this.fontSize = 11,
    this.padding = 4,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;

  /// The badge's border and count colour.
  final Color foreground;

  /// The surface the badge sits on, used to cut the alert dot out cleanly.
  final Color ring;

  /// The badge's box metrics. The key bar's `[N]` uses the small defaults; a
  /// larger badge scales them up so the count matches its row.
  final double height;
  final double minWidth;
  final double radius;
  final double fontSize;

  /// The horizontal padding inside the badge's border.
  final double padding;

  @override
  Widget build(BuildContext context) {
    final count = session.tabs.length;
    final badge = Container(
      constraints: BoxConstraints(minWidth: minWidth),
      height: height,
      padding: EdgeInsets.symmetric(horizontal: padding),
      alignment: Alignment.center,
      decoration: BoxDecoration(
        borderRadius: BorderRadius.circular(radius),
        border: Border.all(color: foreground, width: 1.6),
      ),
      child: Text(
        count > 99 ? '99+' : '$count',
        style: TextStyle(
          color: foreground,
          fontSize: fontSize,
          height: 1,
          fontWeight: FontWeight.w800,
          fontFeatures: const [FontFeature.tabularFigures()],
        ),
      ),
    );
    if (!session.hasBackgroundBlockedTab) {
      return badge;
    }
    return Stack(
      clipBehavior: Clip.none,
      children: [
        badge,
        Positioned(
          top: -3.5,
          right: -3.5,
          child: AgentStatusDot(
            key: terminalTabAlertDotKey,
            color: agentStatusColor(AgentState.blocked, palette, brightness)!,
            size: 9,
            // A ring in the surface's colour cuts the dot cleanly out of the
            // badge's border.
            ring: ring,
          ),
        ),
      ],
    );
  }
}

/// Wraps the terminal header so a horizontal swipe moves to the previous
/// (swipe right) or next (swipe left) muxer tab. Inert with fewer than two
/// tabs, so it never steals a drag on a plain shell.
class TerminalTabSwipeDetector extends StatelessWidget {
  const TerminalTabSwipeDetector({
    required this.session,
    required this.child,
    super.key,
  });

  final TerminalSessionController session;
  final Widget child;

  /// The fling speed (logical px/s) a swipe needs to switch tabs.
  static const double minVelocity = 250;

  @override
  Widget build(BuildContext context) {
    if (session.tabs.length < 2 || !session.hasTabs) {
      return child;
    }
    return GestureDetector(
      behavior: HitTestBehavior.translucent,
      onHorizontalDragEnd: (details) {
        final velocity = details.primaryVelocity ?? 0;
        if (velocity.abs() < minVelocity) {
          return;
        }
        unawaited(HapticFeedback.selectionClick());
        unawaited(session.selectAdjacentTab(velocity < 0 ? 1 : -1));
      },
      child: child,
    );
  }
}

/// Whether [muxer] supports starting a new tab in a chosen working directory
/// (`--cwd`).
bool muxerSupportsCwdNewTab(String muxer) => switch (muxer
    .trim()
    .toLowerCase()) {
  'herdr' || 'tuios' || 'rex' || 'hc' || 'zellij' => true,
  _ => false,
};

/// Whether [muxer] has native workspaces (`--workspace`) orthogonal to `--cwd`.
bool muxerSupportsNativeWorkspaces(String muxer) => switch (muxer
    .trim()
    .toLowerCase()) {
  'herdr' || 'tuios' => true,
  _ => false,
};

/// Opens the tab selector: the attached muxer's tabs as a bottom sheet, with
/// in-sheet quick-launch, New tab configuration, and SFTP folder browsing.
Future<void> showTerminalTabSelector({
  required BuildContext context,
  required TerminalSessionController session,
  required AppPalette palette,
  required Brightness brightness,
  String? lastUsedHarness,
  ValueChanged<String>? onHarnessSelected,
  List<String> recentFolders = const [],
  ValueChanged<String>? onDirectorySelected,
  DateTime Function() clock = DateTime.now,
}) {
  session.clearTabActionFailure();
  return showModalBottomSheet<void>(
    context: context,
    useSafeArea: true,
    isScrollControlled: true,
    showDragHandle: true,
    backgroundColor: palette.panelFor(brightness),
    builder: (context) => TerminalTabSelectorSheet(
      session: session,
      palette: palette,
      brightness: brightness,
      lastUsedHarness: lastUsedHarness,
      onHarnessSelected: onHarnessSelected,
      recentFolders: recentFolders,
      onDirectorySelected: onDirectorySelected,
      clock: clock,
    ),
  );
}

/// Opens the New tab configurator directly in a bottom sheet, prefilled with
/// [initialDirectory] (e.g. from the Files panel).
Future<void> showTerminalNewTabSheet({
  required BuildContext context,
  required TerminalSessionController session,
  required AppPalette palette,
  required Brightness brightness,
  String? initialDirectory,
  String? lastUsedHarness,
  ValueChanged<String>? onHarnessSelected,
  List<String> recentFolders = const [],
  ValueChanged<String>? onDirectorySelected,
}) {
  return showModalBottomSheet<void>(
    context: context,
    useSafeArea: true,
    isScrollControlled: true,
    showDragHandle: true,
    backgroundColor: palette.panelFor(brightness),
    builder: (context) => TerminalTabSelectorSheet(
      session: session,
      palette: palette,
      brightness: brightness,
      lastUsedHarness: lastUsedHarness,
      onHarnessSelected: onHarnessSelected,
      recentFolders: recentFolders,
      onDirectorySelected: onDirectorySelected,
      startOnNewTab: true,
      initialNewTabDirectory: initialDirectory,
    ),
  );
}

/// One choice of the new-tab launch chips: the wire [harness] value (`claude` /
/// `codex` / `opencode` / `pi` / `antigravity`) and its display [label].
class TerminalHarnessChoice {
  const TerminalHarnessChoice(this.harness, this.label);

  final String harness;
  final String label;
}

/// The coding agents a new tab can start. Claude leads the list so it is the
/// default when the node reports no agent in any tab; the rest follow
/// alphabetical by label. The wire values are the node's fixed launch list.
const terminalNewTabHarnesses = <TerminalHarnessChoice>[
  TerminalHarnessChoice('claude', 'Claude Code'),
  TerminalHarnessChoice('antigravity', 'Antigravity'),
  TerminalHarnessChoice('codex', 'Codex'),
  TerminalHarnessChoice('opencode', 'OpenCode'),
  TerminalHarnessChoice('pi', 'Pi'),
];

/// The launchable harnesses for [session]: the node's advertised installed list
/// when present, or the static 5-item fallback for older nodes that omit
/// `harnesses`.
List<TerminalHarnessChoice> _harnessChoices(TerminalSessionController session) {
  final reported = session.availableHarnesses;
  if (reported.isEmpty) {
    return terminalNewTabHarnesses;
  }
  return [for (final h in reported) TerminalHarnessChoice(h.id, h.label)];
}

/// The agent a new tab starts by default: the most recently launched agent
/// when this node offers it, otherwise the first available agent.
TerminalHarnessChoice defaultNewTabHarness(
  TerminalSessionController session, {
  String? lastUsedHarness,
}) {
  final choices = _harnessChoices(session);
  if (lastUsedHarness != null && lastUsedHarness.isNotEmpty) {
    for (final choice in choices) {
      if (choice.harness == lastUsedHarness) {
        return choice;
      }
    }
  }
  return choices.first;
}

enum _TabSelectorView { tabs, newTab, browseFolder }

/// The unified tab-selector bottom sheet.
///
/// Hosts three in-place views without stacking nested modals:
/// 1. The live tab list (grouped by workspace/folder when present) with a
///    persistent bottom quick-launch bar (`Shell`, default agent, `New in…`).
/// 2. The New tab view: flat launch-target chips (`Shell` + installed agents),
///    directory input / recent folder chips (for cwd-capable muxers), and
///    native workspace chips (`herdr`, `tuios`).
/// 3. The SFTP folder browser backed by [TerminalSessionController.filesCache].
class TerminalTabSelectorSheet extends StatefulWidget {
  const TerminalTabSelectorSheet({
    required this.session,
    required this.palette,
    required this.brightness,
    this.lastUsedHarness,
    this.onHarnessSelected,
    this.recentFolders = const [],
    this.onDirectorySelected,
    this.startOnNewTab = false,
    this.initialNewTabDirectory,
    this.clock = DateTime.now,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final String? lastUsedHarness;
  final ValueChanged<String>? onHarnessSelected;
  final List<String> recentFolders;
  final ValueChanged<String>? onDirectorySelected;
  final bool startOnNewTab;
  final String? initialNewTabDirectory;

  /// Injectable clock for deterministic relative time formatting in tests.
  final DateTime Function() clock;

  @override
  State<TerminalTabSelectorSheet> createState() =>
      _TerminalTabSelectorSheetState();
}

class _TerminalTabSelectorSheetState extends State<TerminalTabSelectorSheet> {
  late _TabSelectorView _view = widget.startOnNewTab
      ? _TabSelectorView.newTab
      : _TabSelectorView.tabs;
  late String _selectedHarness = defaultNewTabHarness(
    widget.session,
    lastUsedHarness: widget.lastUsedHarness,
  ).harness;

  String? _selectedNativeWorkspace;
  String? _home;
  bool _homeResolveStarted = false;
  bool _userEditedDir = false;
  bool _dirExpanded = false;
  bool _hasPrompt = false;
  bool _submitting = false;
  final TextEditingController _dirController = TextEditingController();
  final TextEditingController _promptController = TextEditingController();

  bool get _supportsCwd => muxerSupportsCwdNewTab(widget.session.muxer);
  bool get _supportsNativeWorkspaces =>
      muxerSupportsNativeWorkspaces(widget.session.muxer);

  @override
  void initState() {
    super.initState();
    if (widget.startOnNewTab) {
      _prepareNewTab(
        workspace: _quickLaunchWorkspace(),
        cwd: widget.initialNewTabDirectory,
      );
    }
    _promptController.addListener(_onPromptChanged);
  }

  @override
  void dispose() {
    _promptController.removeListener(_onPromptChanged);
    _promptController.dispose();
    _dirController.dispose();
    super.dispose();
  }

  void _onPromptChanged() {
    final next = _promptController.text.trim().isNotEmpty;
    if (next != _hasPrompt && mounted) {
      setState(() => _hasPrompt = next);
    }
  }

  void _ensureHomeResolved() {
    if (_homeResolveStarted || !_supportsCwd) {
      return;
    }
    _homeResolveStarted = true;
    unawaited(_resolveHome());
  }

  Future<void> _resolveHome() async {
    try {
      final home = await widget.session.filesCache.resolveHome();
      if (!mounted) {
        return;
      }
      final normalized = normalizeFolderPath(home);
      if (normalized.isEmpty) {
        return;
      }
      setState(() {
        _home = normalized;
        if (!_userEditedDir) {
          final current = expandTildePath(_dirController.text, normalized);
          if (current.isNotEmpty && current.startsWith('/')) {
            _setDirectoryText(tildePath(current, normalized));
          }
        }
      });
    } catch (_) {
      // SFTP may be unavailable (e.g. plain/offline test doubles); directory
      // paths still work verbatim.
    }
  }

  void _setDirectoryText(String value) {
    _dirController.value = TextEditingValue(
      text: value,
      selection: TextSelection.collapsed(offset: value.length),
    );
  }

  String? _quickLaunchWorkspace() {
    if (!_supportsNativeWorkspaces) {
      return null;
    }
    final activeWorkspace = widget.session.activeTab?.workspace;
    if (activeWorkspace != null && activeWorkspace.isNotEmpty) {
      return activeWorkspace;
    }
    return null;
  }

  String? _quickLaunchCwd() {
    if (!_supportsCwd) {
      return null;
    }
    if (!_supportsNativeWorkspaces) {
      final activeWorkspace = widget.session.activeTab?.workspace ?? '';
      if (activeWorkspace.startsWith('/')) {
        final normalized = normalizeFolderPath(activeWorkspace);
        if (normalized.isNotEmpty) {
          return normalized;
        }
      }
    }
    final cwd = widget.session.cwd ?? '';
    if (cwd.startsWith('/')) {
      final normalized = normalizeFolderPath(cwd);
      if (normalized.isNotEmpty) {
        return normalized;
      }
    }
    return null;
  }

  void _prepareNewTab({String? workspace, String? cwd}) {
    _userEditedDir = false;
    _dirExpanded = false;
    _promptController.clear();
    _hasPrompt = false;
    _selectedHarness = defaultNewTabHarness(
      widget.session,
      lastUsedHarness: widget.lastUsedHarness,
    ).harness;
    if (_supportsCwd) {
      _ensureHomeResolved();
      final initialDir = (cwd != null && cwd.startsWith('/'))
          ? normalizeFolderPath(cwd)
          : (_quickLaunchCwd() ?? '');
      _setDirectoryText(
        initialDir.isEmpty ? '' : tildePath(initialDir, _home ?? ''),
      );
    }
    if (_supportsNativeWorkspaces) {
      final groups = groupTerminalTabs(widget.session.tabs);
      final named = [
        for (final g in groups)
          if (g.workspace.isNotEmpty) g.workspace,
      ];
      if (workspace != null && workspace.isNotEmpty) {
        _selectedNativeWorkspace = workspace;
      } else if (widget.session.activeTab?.workspace.isNotEmpty == true) {
        _selectedNativeWorkspace = widget.session.activeTab!.workspace;
      } else if (named.isNotEmpty) {
        _selectedNativeWorkspace = named.first;
      } else {
        _selectedNativeWorkspace = null;
      }
    } else {
      _selectedNativeWorkspace = null;
    }
  }

  void _openNewTabView({String? workspace, String? cwd}) {
    setState(() {
      _prepareNewTab(workspace: workspace, cwd: cwd);
      _view = _TabSelectorView.newTab;
    });
  }

  String _effectiveHarness() {
    final choices = _harnessChoices(widget.session);
    if (_selectedHarness.isEmpty) {
      return '';
    }
    for (final c in choices) {
      if (c.harness == _selectedHarness) {
        return _selectedHarness;
      }
    }
    return choices.first.harness;
  }

  void _openFolderBrowser() {
    FocusScope.of(context).unfocus();
    setState(() => _view = _TabSelectorView.browseFolder);
  }

  void _launch({
    required String harness,
    required String? workspace,
    required String? cwd,
    String? prompt,
  }) {
    if (_submitting) {
      return;
    }
    _submitting = true;
    if (harness.isNotEmpty) {
      widget.onHarnessSelected?.call(harness);
    }
    if (_supportsCwd && cwd != null && cwd.startsWith('/')) {
      final normalized = normalizeFolderPath(cwd);
      if (normalized.isNotEmpty) {
        widget.onDirectorySelected?.call(normalized);
      }
    }
    final messenger = ScaffoldMessenger.maybeOf(context);
    Navigator.of(context).pop();
    unawaited(
      _runNewTab(
        messenger,
        workspace: workspace,
        cwd: cwd,
        harness: harness,
        prompt: prompt,
      ),
    );
  }

  Future<void> _runNewTab(
    ScaffoldMessengerState? messenger, {
    required String? workspace,
    required String? cwd,
    required String harness,
    String? prompt,
  }) async {
    final ok = await widget.session.newTab(
      workspace: workspace,
      cwd: cwd,
      harness: harness,
      prompt: prompt,
    );
    if (!ok) {
      _showFailureSnackBar(
        messenger,
        widget.session.tabActionFailure ??
            'Could not create tab: control channel unavailable',
      );
    }
  }

  Future<void> _selectTab(BuildContext context, TerminalTab tab) async {
    final messenger = ScaffoldMessenger.maybeOf(context);
    Navigator.of(context).pop();
    if (tab.active) {
      return;
    }
    final ok = await widget.session.selectTab(tab.id);
    if (!ok) {
      _showFailureSnackBar(
        messenger,
        widget.session.tabActionFailure ??
            'Could not switch tab: control channel unavailable',
      );
    }
  }

  void _showFailureSnackBar(ScaffoldMessengerState? messenger, String message) {
    if (messenger == null || !messenger.mounted) {
      return;
    }
    messenger.showSnackBar(SnackBar(content: Text(message)));
  }

  void _submitNewTab() {
    final harness = _effectiveHarness();
    final workspace =
        _supportsNativeWorkspaces &&
            (_selectedNativeWorkspace?.isNotEmpty ?? false)
        ? _selectedNativeWorkspace
        : null;
    final expanded = _supportsCwd
        ? expandTildePath(_dirController.text, _home)
        : '';
    final cwd = expanded.isNotEmpty ? expanded : null;
    final trimmedPrompt = _promptController.text.trim();
    final prompt = harness.isEmpty || trimmedPrompt.isEmpty
        ? null
        : trimmedPrompt;
    _launch(
      harness: harness,
      workspace: workspace,
      cwd: cwd,
      prompt: prompt,
    );
  }

  bool get _canPopSheet {
    if (_view == _TabSelectorView.browseFolder) {
      return false;
    }
    if (_view == _TabSelectorView.newTab && !widget.startOnNewTab) {
      return false;
    }
    return true;
  }

  void _handleBack() {
    if (_view == _TabSelectorView.browseFolder) {
      setState(() => _view = _TabSelectorView.newTab);
      return;
    }
    if (_view == _TabSelectorView.newTab && !widget.startOnNewTab) {
      setState(() => _view = _TabSelectorView.tabs);
    }
  }

  List<String> _recentFolderSuggestions() {
    final seen = <String>{};
    final out = <String>[];
    void add(String? raw) {
      if (raw == null || raw.isEmpty) {
        return;
      }
      final normalized = normalizeFolderPath(raw);
      if (normalized.isEmpty ||
          isTransientFolderPath(normalized) ||
          !seen.add(normalized)) {
        return;
      }
      out.add(normalized);
    }

    for (final folder in widget.recentFolders) {
      add(folder);
    }
    add(widget.session.cwd);
    if (!_supportsNativeWorkspaces) {
      for (final tab in widget.session.tabs) {
        if (tab.workspace.startsWith('/')) {
          add(tab.workspace);
        }
      }
    }
    add(_home);
    if (out.length > 10) {
      return out.sublist(0, 10);
    }
    return out;
  }

  @override
  Widget build(BuildContext context) {
    final viewInsetsBottom = MediaQuery.viewInsetsOf(context).bottom;
    final maxHeight = MediaQuery.sizeOf(context).height * 0.78;
    return PopScope(
      canPop: _canPopSheet,
      onPopInvokedWithResult: (didPop, _) {
        if (!didPop) {
          _handleBack();
        }
      },
      child: Padding(
        padding: EdgeInsets.only(bottom: viewInsetsBottom),
        child: ListenableBuilder(
          listenable: widget.session,
          builder: (context, _) {
            return ConstrainedBox(
              key: terminalTabSelectorKey,
              constraints: BoxConstraints(maxHeight: maxHeight),
              child: switch (_view) {
                _TabSelectorView.tabs => _buildTabsView(context),
                _TabSelectorView.newTab => _buildNewTabView(context),
                _TabSelectorView.browseFolder => TerminalFolderBrowserView(
                  session: widget.session,
                  palette: widget.palette,
                  brightness: widget.brightness,
                  initialPath: expandTildePath(_dirController.text, _home),
                  knownHome: _home,
                  onBack: () => setState(() => _view = _TabSelectorView.newTab),
                  onSelect: (path) {
                    final normalized = normalizeFolderPath(path);
                    setState(() {
                      _userEditedDir = true;
                      _setDirectoryText(tildePath(normalized, _home ?? ''));
                      _view = _TabSelectorView.newTab;
                    });
                  },
                ),
              },
            );
          },
        ),
      ),
    );
  }

  Widget _buildTabsView(BuildContext context) {
    final session = widget.session;
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);

    final tabs = session.tabs;
    final groups = groupTerminalTabs(tabs);
    final grouped = groups.length > 1 || groups.first.workspace.isNotEmpty;
    final degraded = session.isCtrlDegraded || session.isUsingSnapshotTabs;
    final actionError = session.tabActionFailure;
    final now = widget.clock();
    final defaultAgent = defaultNewTabHarness(
      session,
      lastUsedHarness: widget.lastUsedHarness,
    );

    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Padding(
          padding: const EdgeInsets.fromLTRB(20, 0, 20, 8),
          child: Text(
            _title(session.muxer, tabs.length),
            style: TextStyle(
              color: foreground,
              fontSize: 15,
              fontWeight: FontWeight.w800,
            ),
          ),
        ),
        if (actionError != null)
          Padding(
            padding: const EdgeInsets.fromLTRB(16, 0, 16, 8),
            child: _SheetStatusBanner(
              key: terminalTabActionErrorKey,
              icon: Icons.error_outline_rounded,
              color: palette.dangerFor(brightness),
              textColor: foreground,
              message: actionError,
            ),
          )
        else if (degraded)
          Padding(
            padding: const EdgeInsets.fromLTRB(16, 0, 16, 8),
            child: _SheetStatusBanner(
              key: terminalTabDegradedNoticeKey,
              icon: Icons.sync_problem_rounded,
              color: palette.warningFor(brightness),
              textColor: muted,
              message: session.isUsingSnapshotTabs
                  ? 'Control channel unavailable · showing room snapshot'
                  : 'Control channel unavailable · retrying',
            ),
          ),
        Flexible(
          child: tabs.isEmpty
              ? Padding(
                  padding: const EdgeInsets.all(20),
                  child: Text(
                    'No tabs',
                    style: TextStyle(color: muted),
                  ),
                )
              : ListView(
                  shrinkWrap: true,
                  padding: const EdgeInsets.fromLTRB(12, 0, 12, 8),
                  children: [
                    for (final group in groups) ...[
                      if (grouped)
                        _WorkspaceHeader(
                          workspace: group.workspace,
                          label: group.label,
                          palette: palette,
                          brightness: brightness,
                          onNewTab: () => _supportsNativeWorkspaces
                              ? _openNewTabView(
                                  workspace: group.workspace,
                                  cwd: _quickLaunchCwd(),
                                )
                              : _openNewTabView(cwd: group.workspace),
                        ),
                      for (final tab in group.tabs)
                        _TabRow(
                          tab: tab,
                          palette: palette,
                          brightness: brightness,
                          now: now,
                          groupLabel: grouped
                              ? (group.label.isNotEmpty
                                    ? group.label
                                    : group.workspace)
                              : '',
                          confirmCloseBeforeDismiss:
                              session.isUsingSnapshotTabs,
                          onSelect: () => unawaited(_selectTab(context, tab)),
                          onClose: () => session.closeTab(tab.id),
                        ),
                    ],
                  ],
                ),
        ),
        Divider(height: 1, color: hairline),
        SafeArea(
          top: false,
          child: Padding(
            padding: const EdgeInsets.fromLTRB(12, 8, 12, 8),
            child: Row(
              children: [
                Expanded(
                  child: Align(
                    alignment: Alignment.centerLeft,
                    child: _QuickLaunchButton(
                      key: terminalTabSelectorQuickAgentKey,
                      harness: defaultAgent.harness,
                      label: defaultAgent.label,
                      palette: palette,
                      brightness: brightness,
                      onTap: () => _launch(
                        harness: defaultAgent.harness,
                        workspace: _quickLaunchWorkspace(),
                        cwd: _quickLaunchCwd(),
                      ),
                    ),
                  ),
                ),
                const SizedBox(width: 8),
                TextButton(
                  key: terminalTabSelectorNewTabKey,
                  onPressed: () => _openNewTabView(
                    workspace: _quickLaunchWorkspace(),
                    cwd: _quickLaunchCwd(),
                  ),
                  style: TextButton.styleFrom(
                    foregroundColor: foreground,
                    padding: const EdgeInsets.symmetric(
                      horizontal: 10,
                      vertical: 8,
                    ),
                    minimumSize: const Size(0, 36),
                    tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  ),
                  child: Row(
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      Text(
                        _supportsCwd ? 'New in…' : 'New…',
                        style: const TextStyle(
                          fontSize: 13,
                          fontWeight: FontWeight.w600,
                        ),
                      ),
                      const SizedBox(width: 2),
                      Icon(
                        Icons.chevron_right_rounded,
                        size: 18,
                        color: muted,
                      ),
                    ],
                  ),
                ),
              ],
            ),
          ),
        ),
      ],
    );
  }

  Widget _buildNewTabView(BuildContext context) {
    final session = widget.session;
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final canvas = palette.canvasFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final panelElevated = palette.panelElevatedFor(brightness);

    final choices = _harnessChoices(session);
    final effectiveHarness = _effectiveHarness();
    final isAgent = effectiveHarness.isNotEmpty;
    String selectedLabel = 'Shell';
    for (final c in choices) {
      if (c.harness == effectiveHarness) {
        selectedLabel = c.label;
        break;
      }
    }

    final recentDirs = _supportsCwd
        ? _recentFolderSuggestions()
        : const <String>[];
    final recentLabels = disambiguatedFolderLabels(recentDirs, home: _home);
    final currentExpandedDir = _supportsCwd
        ? expandTildePath(_dirController.text, _home)
        : '';
    final rawDirText = _dirController.text.trim();
    final hasDirText = rawDirText.isNotEmpty;
    final dirDisplayText = !hasDirText
        ? 'Default folder'
        : (_home != null && rawDirText.startsWith('/')
              ? tildePath(normalizeFolderPath(rawDirText), _home!)
              : rawDirText);

    final nativeGroups = _supportsNativeWorkspaces
        ? [
            for (final g in groupTerminalTabs(session.tabs))
              if (g.workspace.isNotEmpty) g,
          ]
        : const <TerminalTabGroup>[];
    final hasPrompt = _promptController.text.trim().isNotEmpty;

    return Column(
      key: terminalNewTabViewKey,
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Padding(
          padding: EdgeInsets.fromLTRB(
            widget.startOnNewTab ? 20 : 8,
            0,
            20,
            6,
          ),
          child: Row(
            children: [
              if (!widget.startOnNewTab)
                IconButton(
                  key: terminalNewTabBackKey,
                  tooltip: 'Back',
                  visualDensity: VisualDensity.compact,
                  color: foreground,
                  icon: const Icon(Icons.chevron_left_rounded, size: 22),
                  onPressed: () =>
                      setState(() => _view = _TabSelectorView.tabs),
                ),
              Expanded(
                child: Text(
                  'New tab',
                  style: TextStyle(
                    color: foreground,
                    fontSize: 15,
                    fontWeight: FontWeight.w800,
                  ),
                ),
              ),
            ],
          ),
        ),
        Flexible(
          child: SingleChildScrollView(
            padding: const EdgeInsets.fromLTRB(16, 4, 16, 12),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                SingleChildScrollView(
                  scrollDirection: Axis.horizontal,
                  child: Row(
                    children: [
                      for (final choice in choices) ...[
                        _ChoiceChip(
                          key: terminalNewTabHarnessKey(choice.harness),
                          leading: AgentHarnessIcon(
                            harness: choice.harness,
                            size: 15,
                            color: effectiveHarness == choice.harness
                                ? foreground
                                : muted,
                          ),
                          label: choice.label,
                          selected: effectiveHarness == choice.harness,
                          palette: palette,
                          brightness: brightness,
                          onTap: () =>
                              setState(() => _selectedHarness = choice.harness),
                        ),
                        const SizedBox(width: 8),
                      ],
                      _ChoiceChip(
                        key: terminalNewTabHarnessKey(''),
                        leading: AgentHarnessIcon(
                          harness: '',
                          size: 15,
                          color: !isAgent ? foreground : muted,
                        ),
                        label: 'Shell',
                        selected: !isAgent,
                        palette: palette,
                        brightness: brightness,
                        onTap: () => setState(() => _selectedHarness = ''),
                      ),
                    ],
                  ),
                ),
                if (_supportsCwd) ...[
                  const SizedBox(height: 12),
                  if (isAgent && !_dirExpanded)
                    Material(
                      color: panelElevated,
                      shape: RoundedRectangleBorder(
                        borderRadius: BorderRadius.circular(8),
                        side: BorderSide(color: hairline),
                      ),
                      clipBehavior: Clip.antiAlias,
                      child: ConstrainedBox(
                        constraints: const BoxConstraints(minHeight: 40),
                        child: IntrinsicHeight(
                          child: Row(
                            crossAxisAlignment: CrossAxisAlignment.stretch,
                            children: [
                              Expanded(
                                child: InkWell(
                                  key: terminalNewTabDirectoryToggleKey,
                                  onTap: () =>
                                      setState(() => _dirExpanded = true),
                                  child: Padding(
                                    padding: const EdgeInsets.symmetric(
                                      horizontal: 10,
                                      vertical: 9,
                                    ),
                                    child: Row(
                                      children: [
                                        Icon(
                                          Icons.folder_outlined,
                                          size: 16,
                                          color: muted,
                                        ),
                                        const SizedBox(width: 8),
                                        Expanded(
                                          child: Text(
                                            dirDisplayText,
                                            maxLines: 1,
                                            overflow: TextOverflow.ellipsis,
                                            style: TextStyle(
                                              color: hasDirText
                                                  ? foreground
                                                  : muted,
                                              fontSize: 13,
                                              fontFamily: hasDirText
                                                  ? 'monospace'
                                                  : null,
                                            ),
                                          ),
                                        ),
                                        const SizedBox(width: 6),
                                        Icon(
                                          Icons.expand_more_rounded,
                                          size: 18,
                                          color: muted,
                                        ),
                                      ],
                                    ),
                                  ),
                                ),
                              ),
                              VerticalDivider(
                                width: 1,
                                thickness: 1,
                                color: hairline,
                              ),
                              Tooltip(
                                message: 'Browse folders',
                                child: InkWell(
                                  key: terminalNewTabBrowseKey,
                                  onTap: _openFolderBrowser,
                                  child: Padding(
                                    padding: const EdgeInsets.symmetric(
                                      horizontal: 11,
                                    ),
                                    child: Center(
                                      child: Text(
                                        'Browse',
                                        style: TextStyle(
                                          color: foreground,
                                          fontSize: 12,
                                          fontWeight: FontWeight.w600,
                                        ),
                                      ),
                                    ),
                                  ),
                                ),
                              ),
                            ],
                          ),
                        ),
                      ),
                    )
                  else ...[
                    Row(
                      children: [
                        Expanded(
                          child: _SectionLabel('DIRECTORY', color: muted),
                        ),
                        if (isAgent)
                          InkWell(
                            key: terminalNewTabDirectoryToggleKey,
                            borderRadius: BorderRadius.circular(6),
                            onTap: () => setState(() => _dirExpanded = false),
                            child: Padding(
                              padding: const EdgeInsets.symmetric(
                                horizontal: 6,
                                vertical: 2,
                              ),
                              child: Row(
                                mainAxisSize: MainAxisSize.min,
                                children: [
                                  Text(
                                    'Done',
                                    style: TextStyle(
                                      color: muted,
                                      fontSize: 12,
                                      fontWeight: FontWeight.w600,
                                    ),
                                  ),
                                  const SizedBox(width: 2),
                                  Icon(
                                    Icons.expand_less_rounded,
                                    size: 16,
                                    color: muted,
                                  ),
                                ],
                              ),
                            ),
                          ),
                      ],
                    ),
                    const SizedBox(height: 8),
                    Row(
                      children: [
                        Expanded(
                          child: TextField(
                            key: terminalNewTabDirectoryFieldKey,
                            controller: _dirController,
                            onChanged: (_) => setState(() {
                              _userEditedDir = true;
                            }),
                            textInputAction: TextInputAction.done,
                            onSubmitted: (_) => _submitNewTab(),
                            style: TextStyle(
                              color: foreground,
                              fontSize: 13,
                              fontFamily: 'monospace',
                            ),
                            decoration: InputDecoration(
                              hintText: _home != null
                                  ? '~/Projects/app'
                                  : '/path/to/folder',
                              hintStyle: TextStyle(
                                color: muted.withValues(alpha: 0.7),
                                fontSize: 13,
                                fontFamily: 'monospace',
                              ),
                              isDense: true,
                              contentPadding: const EdgeInsets.symmetric(
                                horizontal: 12,
                                vertical: 10,
                              ),
                              border: OutlineInputBorder(
                                borderRadius: BorderRadius.circular(8),
                                borderSide: BorderSide(color: hairline),
                              ),
                              enabledBorder: OutlineInputBorder(
                                borderRadius: BorderRadius.circular(8),
                                borderSide: BorderSide(color: hairline),
                              ),
                              focusedBorder: OutlineInputBorder(
                                borderRadius: BorderRadius.circular(8),
                                borderSide: BorderSide(
                                  color: foreground.withValues(alpha: 0.55),
                                ),
                              ),
                            ),
                          ),
                        ),
                        const SizedBox(width: 8),
                        OutlinedButton.icon(
                          key: terminalNewTabBrowseKey,
                          onPressed: _openFolderBrowser,
                          icon: Icon(
                            Icons.folder_open_rounded,
                            size: 16,
                            color: muted,
                          ),
                          label: const Text('Browse'),
                          style: OutlinedButton.styleFrom(
                            foregroundColor: foreground,
                            side: BorderSide(color: hairline),
                            minimumSize: const Size(0, 40),
                            padding: const EdgeInsets.symmetric(horizontal: 10),
                            shape: RoundedRectangleBorder(
                              borderRadius: BorderRadius.circular(8),
                            ),
                          ),
                        ),
                      ],
                    ),
                    if (recentDirs.isNotEmpty) ...[
                      const SizedBox(height: 10),
                      SingleChildScrollView(
                        scrollDirection: Axis.horizontal,
                        child: Row(
                          children: [
                            for (var i = 0; i < recentDirs.length; i += 1) ...[
                              if (i > 0) const SizedBox(width: 6),
                              _ChoiceChip(
                                key: terminalNewTabRecentDirKey(recentDirs[i]),
                                label:
                                    recentLabels[recentDirs[i]] ??
                                    baseName(recentDirs[i]),
                                selected: currentExpandedDir == recentDirs[i],
                                compact: true,
                                palette: palette,
                                brightness: brightness,
                                onTap: () => setState(() {
                                  _userEditedDir = true;
                                  _setDirectoryText(
                                    tildePath(recentDirs[i], _home ?? ''),
                                  );
                                }),
                              ),
                            ],
                          ],
                        ),
                      ),
                    ],
                  ],
                ],
                if (_supportsNativeWorkspaces && nativeGroups.isNotEmpty) ...[
                  const SizedBox(height: 12),
                  _SectionLabel('WORKSPACE', color: muted),
                  const SizedBox(height: 6),
                  SingleChildScrollView(
                    scrollDirection: Axis.horizontal,
                    child: Row(
                      children: [
                        for (var i = 0; i < nativeGroups.length; i += 1) ...[
                          if (i > 0) const SizedBox(width: 8),
                          _ChoiceChip(
                            key: terminalNewTabWorkspaceKey(
                              nativeGroups[i].workspace,
                            ),
                            label: nativeGroups[i].label.isNotEmpty
                                ? nativeGroups[i].label
                                : nativeGroups[i].workspace,
                            selected:
                                _selectedNativeWorkspace ==
                                nativeGroups[i].workspace,
                            compact: true,
                            palette: palette,
                            brightness: brightness,
                            onTap: () => setState(
                              () => _selectedNativeWorkspace =
                                  nativeGroups[i].workspace,
                            ),
                          ),
                        ],
                      ],
                    ),
                  ),
                ],
                if (isAgent) ...[
                  const SizedBox(height: 12),
                  TextField(
                    key: terminalNewTabPromptFieldKey,
                    controller: _promptController,
                    cursorColor: foreground,
                    minLines: 2,
                    maxLines: 5,
                    keyboardType: TextInputType.multiline,
                    textInputAction: TextInputAction.newline,
                    style: TextStyle(
                      color: foreground,
                      fontSize: 14,
                      height: 1.35,
                    ),
                    decoration: InputDecoration(
                      hintText: 'Ask $selectedLabel (optional)…',
                      hintStyle: TextStyle(
                        color: muted.withValues(alpha: 0.75),
                        fontSize: 14,
                      ),
                      filled: true,
                      fillColor: panelElevated,
                      isDense: true,
                      contentPadding: const EdgeInsets.symmetric(
                        horizontal: 12,
                        vertical: 10,
                      ),
                      border: OutlineInputBorder(
                        borderRadius: BorderRadius.circular(10),
                        borderSide: BorderSide(color: hairline),
                      ),
                      enabledBorder: OutlineInputBorder(
                        borderRadius: BorderRadius.circular(10),
                        borderSide: BorderSide(color: hairline),
                      ),
                      focusedBorder: OutlineInputBorder(
                        borderRadius: BorderRadius.circular(10),
                        borderSide: BorderSide(
                          color: foreground.withValues(alpha: 0.55),
                        ),
                      ),
                    ),
                  ),
                ],
              ],
            ),
          ),
        ),
        Divider(height: 1, color: hairline),
        SafeArea(
          top: false,
          child: Padding(
            padding: const EdgeInsets.fromLTRB(16, 10, 16, 10),
            child: FilledButton(
              key: terminalNewTabSubmitKey,
              onPressed: _submitNewTab,
              style: FilledButton.styleFrom(
                backgroundColor: foreground,
                foregroundColor: canvas,
                minimumSize: const Size.fromHeight(44),
                shape: RoundedRectangleBorder(
                  borderRadius: BorderRadius.circular(10),
                ),
              ),
              child: !isAgent
                  ? const Text(
                      'Open Shell',
                      style: TextStyle(fontWeight: FontWeight.w700),
                    )
                  : hasPrompt
                  ? Row(
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        Flexible(
                          child: Text(
                            'Start $selectedLabel & Send',
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: const TextStyle(fontWeight: FontWeight.w700),
                          ),
                        ),
                        const SizedBox(width: 6),
                        const Icon(Icons.arrow_upward_rounded, size: 16),
                      ],
                    )
                  : Text(
                      'Start $selectedLabel',
                      style: const TextStyle(fontWeight: FontWeight.w700),
                    ),
            ),
          ),
        ),
      ],
    );
  }

  static String _title(String muxer, int count) {
    final noun = count == 1 ? 'tab' : 'tabs';
    return muxer.isEmpty ? '$count $noun' : '$count $noun · $muxer';
  }
}

class _SectionLabel extends StatelessWidget {
  const _SectionLabel(this.text, {required this.color});

  final String text;
  final Color color;

  @override
  Widget build(BuildContext context) {
    return Text(
      text,
      style: TextStyle(
        color: color,
        fontSize: 11,
        fontWeight: FontWeight.w700,
        letterSpacing: 0.5,
      ),
    );
  }
}

class _QuickLaunchButton extends StatelessWidget {
  const _QuickLaunchButton({
    required this.harness,
    required this.label,
    required this.palette,
    required this.brightness,
    required this.onTap,
    super.key,
  });

  final String harness;
  final String label;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final border = palette.borderFor(brightness);
    return Material(
      color: palette.panelElevatedFor(brightness),
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(8),
        side: BorderSide(color: border),
      ),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: onTap,
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 11, vertical: 8),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              AgentHarnessIcon(
                harness: harness,
                size: 15,
                color: foreground,
              ),
              const SizedBox(width: 7),
              Flexible(
                child: Text(
                  label,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    color: foreground,
                    fontSize: 13,
                    fontWeight: FontWeight.w600,
                  ),
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}

class _ChoiceChip extends StatelessWidget {
  const _ChoiceChip({
    required this.label,
    required this.selected,
    required this.palette,
    required this.brightness,
    required this.onTap,
    this.leading,
    this.compact = false,
    super.key,
  });

  final Widget? leading;
  final String label;
  final bool selected;
  final bool compact;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    return Material(
      color: selected
          ? foreground.withValues(alpha: 0.14)
          : palette.panelElevatedFor(brightness),
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(8),
        side: BorderSide(
          color: selected ? foreground.withValues(alpha: 0.65) : hairline,
        ),
      ),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: onTap,
        child: Padding(
          padding: EdgeInsets.symmetric(
            horizontal: compact ? 10 : 12,
            vertical: compact ? 6 : 8,
          ),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              if (leading != null) ...[
                leading!,
                const SizedBox(width: 7),
              ],
              Text(
                label,
                style: TextStyle(
                  color: selected ? foreground : muted,
                  fontSize: compact ? 12 : 13,
                  fontWeight: selected ? FontWeight.w700 : FontWeight.w500,
                ),
              ),
              if (selected && !compact) ...[
                const SizedBox(width: 5),
                Icon(Icons.check_rounded, size: 15, color: foreground),
              ],
            ],
          ),
        ),
      ),
    );
  }
}

/// Tabs sharing one workspace, in first-seen order.
class TerminalTabGroup {
  const TerminalTabGroup(this.workspace, this.tabs, {this.label = ''});

  /// The opaque herdr workspace id; empty in a flat list.
  final String workspace;

  /// The workspace's human label, taken from the first tab that carries one;
  /// empty when herdr reports none for the workspace.
  final String label;

  final List<TerminalTab> tabs;
}

/// Groups [tabs] by workspace, keeping the muxer's order inside each group and
/// the groups in the order their first tab appears. With no workspaces at all
/// the result is one group with an empty workspace — a flat list.
List<TerminalTabGroup> groupTerminalTabs(List<TerminalTab> tabs) {
  final order = <String>[];
  final byWorkspace = <String, List<TerminalTab>>{};
  final labels = <String, String>{};
  for (final tab in tabs) {
    final list = byWorkspace.putIfAbsent(tab.workspace, () {
      order.add(tab.workspace);
      return [];
    });
    if ((labels[tab.workspace] ?? '').isEmpty &&
        tab.workspaceLabel.isNotEmpty) {
      labels[tab.workspace] = tab.workspaceLabel;
    }
    list.add(tab);
  }
  if (order.isEmpty) {
    return const [TerminalTabGroup('', [])];
  }
  return [
    for (final workspace in order)
      TerminalTabGroup(
        workspace,
        byWorkspace[workspace]!,
        label: labels[workspace] ?? '',
      ),
  ];
}

class _WorkspaceHeader extends StatelessWidget {
  const _WorkspaceHeader({
    required this.workspace,
    required this.label,
    required this.palette,
    required this.brightness,
    required this.onNewTab,
  });

  final String workspace;

  /// The workspace's human label; the opaque [workspace] id is the fallback,
  /// and `Other` the last resort for a tab in no workspace at all.
  final String label;

  final AppPalette palette;
  final Brightness brightness;

  /// Opens a new tab in this workspace.
  final VoidCallback onNewTab;

  @override
  Widget build(BuildContext context) {
    final text = label.isNotEmpty
        ? label
        : (workspace.isEmpty ? 'Other' : workspace);
    return Padding(
      padding: const EdgeInsets.fromLTRB(8, 10, 4, 4),
      child: Row(
        children: [
          Expanded(
            child: Text(
              text,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: palette.mutedForegroundFor(brightness),
                fontSize: 11,
                fontWeight: FontWeight.w700,
                letterSpacing: 0.4,
              ),
            ),
          ),
          IconButton(
            key: terminalTabSelectorGroupNewTabKey(workspace),
            tooltip: 'New tab in $text',
            onPressed: onNewTab,
            iconSize: 18,
            visualDensity: VisualDensity.compact,
            padding: EdgeInsets.zero,
            constraints: const BoxConstraints(minWidth: 32, minHeight: 32),
            icon: Icon(
              Icons.add_rounded,
              color: palette.mutedForegroundFor(brightness),
            ),
          ),
        ],
      ),
    );
  }
}

class _SheetStatusBanner extends StatelessWidget {
  const _SheetStatusBanner({
    required this.icon,
    required this.color,
    required this.textColor,
    required this.message,
    super.key,
  });

  final IconData icon;
  final Color color;
  final Color textColor;
  final String message;

  @override
  Widget build(BuildContext context) {
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 7),
      decoration: BoxDecoration(
        color: color.withValues(alpha: 0.12),
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: color.withValues(alpha: 0.35)),
      ),
      child: Row(
        children: [
          Icon(icon, size: 15, color: color),
          const SizedBox(width: 8),
          Expanded(
            child: Text(
              message,
              style: TextStyle(
                color: textColor,
                fontSize: 12,
                height: 1.25,
                fontWeight: FontWeight.w500,
              ),
            ),
          ),
        ],
      ),
    );
  }
}

class _TabRow extends StatelessWidget {
  const _TabRow({
    required this.tab,
    required this.palette,
    required this.brightness,
    required this.now,
    required this.groupLabel,
    required this.confirmCloseBeforeDismiss,
    required this.onSelect,
    required this.onClose,
  });

  final TerminalTab tab;
  final AppPalette palette;
  final Brightness brightness;
  final DateTime now;
  final String groupLabel;
  final bool confirmCloseBeforeDismiss;
  final VoidCallback onSelect;
  final Future<bool> Function() onClose;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final status = tab.status;
    final dotColor = status == null
        ? null
        : agentStatusDotColor(status.state, palette, brightness);
    final display = resolveAgentRowDisplay(
      title: tab.title,
      app: tab.app,
      status: status,
      fallbackId: tab.id,
    );
    final rawCwdLabel = tab.cwdLabel.trim();
    final effectiveCwdLabel =
        rawCwdLabel.isNotEmpty &&
            rawCwdLabel != groupLabel &&
            rawCwdLabel != display.primaryText
        ? rawCwdLabel
        : '';
    final hasSecondary =
        display.secondaryMsg != null || effectiveCwdLabel.isNotEmpty;
    final metaText = formatAgentStatusMeta(status, now: now);

    final Color primaryColor;
    final FontWeight primaryWeight;
    if (display.primaryIsPrevMsg) {
      primaryColor = foreground.withValues(alpha: tab.active ? 0.85 : 0.72);
      primaryWeight = tab.active ? FontWeight.w500 : FontWeight.w400;
    } else if (display.primaryIsBlockedFallback) {
      primaryColor = dotColor ?? foreground;
      primaryWeight = tab.active ? FontWeight.w700 : FontWeight.w500;
    } else {
      primaryColor = foreground;
      primaryWeight = tab.active ? FontWeight.w700 : FontWeight.w500;
    }

    final Color secondaryMsgColor =
        status != null && status.isBlocked && !display.secondaryIsPrevMsg
        ? (dotColor ?? muted)
        : display.secondaryIsPrevMsg
        ? muted.withValues(alpha: 0.72)
        : muted;
    // A placeholder for a tab the node has not created yet has no muxer id to
    // close: it can be neither swiped away nor closed until the reply lands.
    final pending = TerminalSessionController.isPendingTabId(tab.id);
    return Dismissible(
      key: ValueKey('dismiss:${tab.id}'),
      direction: pending ? DismissDirection.none : DismissDirection.endToStart,
      confirmDismiss: confirmCloseBeforeDismiss ? (_) => onClose() : null,
      onDismissed: confirmCloseBeforeDismiss
          ? null
          : (_) => unawaited(onClose()),
      background: Container(
        alignment: Alignment.centerRight,
        padding: const EdgeInsets.only(right: 20),
        decoration: BoxDecoration(
          color: palette.dangerFor(brightness).withValues(alpha: 0.16),
          borderRadius: BorderRadius.circular(10),
        ),
        child: Icon(Icons.close_rounded, color: palette.dangerFor(brightness)),
      ),
      child: Padding(
        padding: const EdgeInsets.symmetric(vertical: 2),
        child: Material(
          color: tab.active
              ? foreground.withValues(alpha: 0.08)
              : Colors.transparent,
          shape: RoundedRectangleBorder(
            borderRadius: BorderRadius.circular(10),
            side: tab.active
                ? BorderSide(color: foreground.withValues(alpha: 0.28))
                : BorderSide.none,
          ),
          clipBehavior: Clip.antiAlias,
          child: InkWell(
            key: terminalTabRowKey(tab.id),
            onTap: onSelect,
            child: ConstrainedBox(
              constraints: const BoxConstraints(minHeight: 48),
              child: Row(
                children: [
                  const SizedBox(width: 12),
                  AgentHarnessIcon(
                    harness: tab.app,
                    size: 18,
                    color: tab.active ? foreground : muted,
                  ),
                  const SizedBox(width: 12),
                  Expanded(
                    child: Padding(
                      padding: EdgeInsets.symmetric(
                        vertical: hasSecondary ? 6 : 0,
                      ),
                      child: Column(
                        mainAxisSize: MainAxisSize.min,
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Text(
                            display.primaryText,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: TextStyle(
                              color: primaryColor,
                              fontSize: 14,
                              fontWeight: primaryWeight,
                            ),
                          ),
                          if (hasSecondary) ...[
                            const SizedBox(height: 2),
                            if (display.secondaryMsg != null &&
                                effectiveCwdLabel.isNotEmpty)
                              Text.rich(
                                TextSpan(
                                  children: [
                                    TextSpan(
                                      text: '$effectiveCwdLabel · ',
                                      style: TextStyle(color: muted),
                                    ),
                                    TextSpan(
                                      text: display.secondaryMsg!,
                                      style: TextStyle(
                                        color: secondaryMsgColor,
                                      ),
                                    ),
                                  ],
                                ),
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: const TextStyle(
                                  fontSize: 12,
                                  height: 1.2,
                                ),
                              )
                            else
                              Text(
                                display.secondaryMsg ?? effectiveCwdLabel,
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: TextStyle(
                                  color: display.secondaryMsg != null
                                      ? secondaryMsgColor
                                      : muted,
                                  fontSize: 12,
                                  height: 1.2,
                                ),
                              ),
                          ],
                        ],
                      ),
                    ),
                  ),
                  if (dotColor != null) ...[
                    const SizedBox(width: 8),
                    if (metaText.isNotEmpty) ...[
                      Text(
                        metaText,
                        style: TextStyle(
                          color: muted,
                          fontSize: 11.5,
                          fontWeight: FontWeight.w500,
                          fontFeatures: const [FontFeature.tabularFigures()],
                        ),
                      ),
                      const SizedBox(width: 6),
                    ],
                    Tooltip(
                      message: agentStatusLabel(status!),
                      child: AgentStatusDot(
                        key: terminalTabStatusDotKey(tab.id),
                        color: dotColor,
                      ),
                    ),
                  ],
                  IconButton(
                    key: terminalTabCloseKey(tab.id),
                    tooltip: 'Close tab',
                    onPressed: pending ? null : () => unawaited(onClose()),
                    icon: Icon(Icons.close_rounded, size: 18, color: muted),
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }
}
