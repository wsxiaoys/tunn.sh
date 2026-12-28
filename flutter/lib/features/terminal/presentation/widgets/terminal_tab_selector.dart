import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/adaptive_modal_sheet.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_folder_browser_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_new_tab_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_list_items.dart';

export 'package:tunn_app/core/domain/agent_display.dart'
    show agentStatusLabel, agentStatusSubtitle;
export 'package:tunn_app/features/terminal/presentation/widgets/terminal_folder_browser_view.dart'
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
export 'package:tunn_app/features/terminal/presentation/widgets/terminal_new_tab_view.dart'
    show
        TerminalHarnessChoice,
        TerminalNewTabView,
        defaultNewTabHarness,
        terminalHarnessChoices,
        terminalNewTabBackKey,
        terminalNewTabBrowseKey,
        terminalNewTabDirectoryFieldKey,
        terminalNewTabDirectoryPillKey,
        terminalNewTabHarnessKey,
        terminalNewTabPromptFieldKey,
        terminalNewTabRecentDirKey,
        terminalNewTabSubmitKey,
        terminalNewTabViewKey,
        terminalNewTabWorkspaceBadgeKey;
export 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_badge.dart'
    show
        TerminalTabBadge,
        TerminalTabSwipeDetector,
        terminalTabAlertDotKey,
        terminalTabCountButtonKey;
export 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_list_items.dart'
    show
        TerminalTabGroup,
        TerminalTabWorkspace,
        TerminalTabWorkspaceBar,
        groupTerminalTabs,
        groupTerminalTabsByFolder,
        groupTerminalWorkspaces,
        terminalTabActionErrorKey,
        terminalTabCloseKey,
        terminalTabRowKey,
        terminalTabSelectorGroupNewTabKey,
        terminalTabStatusDotKey,
        terminalTabWorkspaceAlertDotKey,
        terminalTabWorkspaceBarKey,
        terminalTabWorkspaceTabKey;

/// The wide floating dialog wrapper for the tab selector / new tab sheet.
const terminalTabSelectorWideDialogKey = Key('terminalTabSelectorWideDialog');

/// The tab selector bottom sheet (or floating dialog on wide surfaces).
const terminalTabSelectorKey = Key('terminalTabSelector');

/// The sheet's footer action that opens the in-sheet New tab configurator.
const terminalTabSelectorNewTabKey = Key('terminalTabSelectorNewTab');

/// The sheet's footer 1-tap quick default-Agent button.
const terminalTabSelectorQuickAgentKey = Key('terminalTabSelectorQuickAgent');

Future<void> _showTerminalTabSelectorWideDialog({
  required BuildContext context,
  required AppPalette palette,
  required Brightness brightness,
  required Widget child,
}) {
  return showDialog<void>(
    context: context,
    barrierColor: Colors.black.withValues(
      alpha: brightness == Brightness.dark ? 0.48 : 0.28,
    ),
    builder: (dialogContext) {
      final outline = Theme.of(
        dialogContext,
      ).colorScheme.outlineVariant.withValues(alpha: 0.45);
      return Dialog(
        key: terminalTabSelectorWideDialogKey,
        backgroundColor: palette.panelFor(brightness),
        surfaceTintColor: Colors.transparent,
        elevation: 16,
        shadowColor: Colors.black.withValues(
          alpha: brightness == Brightness.dark ? 0.5 : 0.22,
        ),
        insetPadding: const EdgeInsets.symmetric(horizontal: 32, vertical: 40),
        shape: RoundedRectangleBorder(
          borderRadius: BorderRadius.circular(14),
          side: BorderSide(color: outline),
        ),
        clipBehavior: Clip.antiAlias,
        child: ConstrainedBox(
          constraints: const BoxConstraints(maxWidth: 460, maxHeight: 540),
          child: child,
        ),
      );
    },
  );
}

/// Opens the tab selector: the attached muxer's tabs as a bottom sheet on
/// compact/mobile viewports or a centered floating dialog on tablet/wide
/// layouts, with in-sheet quick-launch, New tab configuration, and SFTP folder
/// browsing.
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
  if (isAdaptiveSheetWide(context)) {
    return _showTerminalTabSelectorWideDialog(
      context: context,
      palette: palette,
      brightness: brightness,
      child: TerminalTabSelectorSheet(
        session: session,
        palette: palette,
        brightness: brightness,
        lastUsedHarness: lastUsedHarness,
        onHarnessSelected: onHarnessSelected,
        recentFolders: recentFolders,
        onDirectorySelected: onDirectorySelected,
        clock: clock,
        wideDialog: true,
      ),
    );
  }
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

/// Opens the New tab configurator directly in a bottom sheet on mobile or a
/// centered floating dialog on wide layouts, prefilled with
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
  if (isAdaptiveSheetWide(context)) {
    return _showTerminalTabSelectorWideDialog(
      context: context,
      palette: palette,
      brightness: brightness,
      child: TerminalTabSelectorSheet(
        session: session,
        palette: palette,
        brightness: brightness,
        lastUsedHarness: lastUsedHarness,
        onHarnessSelected: onHarnessSelected,
        recentFolders: recentFolders,
        onDirectorySelected: onDirectorySelected,
        startOnNewTab: true,
        initialNewTabDirectory: initialDirectory,
        wideDialog: true,
      ),
    );
  }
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

enum _TabSelectorView { tabs, newTab, browseFolder }

/// The unified tab-selector bottom sheet.
///
/// Hosts three in-place views without stacking nested modals:
/// 1. The live tab list (grouped by workspace/folder when present) with a
///    persistent bottom quick-launch bar (`Shell`, default agent, `New in…`).
/// 2. The New tab view: flat launch-target chips (`Shell` + installed agents),
///    directory input / recent folder chips (when a muxer is attached), and an
///    optional initial prompt field.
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
    this.wideDialog = false,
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
  final bool wideDialog;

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

  String? _selectedWorkspaceId;
  String? _home;
  bool _homeResolveStarted = false;
  bool _userEditedDir = false;
  bool _hasPrompt = false;
  bool _submitting = false;
  final TextEditingController _dirController = TextEditingController();
  final TextEditingController _promptController = TextEditingController();

  bool get _supportsCwd => widget.session.muxer.isNotEmpty;

  @override
  void initState() {
    super.initState();
    if (widget.startOnNewTab) {
      _prepareNewTab(cwd: widget.initialNewTabDirectory);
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

  static bool _isFolderPathLike(String value) =>
      value.startsWith('/') || value == '~' || value.startsWith('~/');

  TerminalTabWorkspace? _resolvedSelectedWorkspace(
    List<TerminalTabWorkspace> workspaces,
  ) {
    if (workspaces.length <= 1) {
      return null;
    }
    final wanted = _selectedWorkspaceId;
    if (wanted != null) {
      for (final ws in workspaces) {
        if (ws.id == wanted) {
          return ws;
        }
      }
    }
    for (final ws in workspaces) {
      if (ws.hasActive) {
        return ws;
      }
    }
    return workspaces.first;
  }

  String? _quickLaunchCwd({TerminalTabWorkspace? targetWorkspace}) {
    if (!_supportsCwd) {
      return null;
    }
    if (targetWorkspace != null && !targetWorkspace.hasActive) {
      for (final tab in targetWorkspace.tabs) {
        if (tab.cwd.isNotEmpty && _isFolderPathLike(tab.cwd)) {
          return tab.cwd.startsWith('/')
              ? normalizeFolderPath(tab.cwd)
              : tab.cwd;
        }
        if (tab.workspace.startsWith('/')) {
          final normalized = normalizeFolderPath(tab.workspace);
          if (normalized.isNotEmpty) {
            return normalized;
          }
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

  void _prepareNewTab({String? cwd, TerminalTabWorkspace? targetWorkspace}) {
    _userEditedDir = false;
    _promptController.clear();
    _hasPrompt = false;
    _selectedHarness = defaultNewTabHarness(
      widget.session,
      lastUsedHarness: widget.lastUsedHarness,
    ).harness;
    if (_supportsCwd) {
      _ensureHomeResolved();
      final String initialDir;
      if (cwd != null && _isFolderPathLike(cwd)) {
        initialDir = cwd.startsWith('/') ? normalizeFolderPath(cwd) : cwd;
      } else {
        initialDir = _quickLaunchCwd(targetWorkspace: targetWorkspace) ?? '';
      }
      _setDirectoryText(
        initialDir.isEmpty
            ? ''
            : (initialDir.startsWith('/')
                  ? tildePath(initialDir, _home ?? '')
                  : initialDir),
      );
    }
  }

  void _openNewTabView({String? cwd, TerminalTabWorkspace? targetWorkspace}) {
    setState(() {
      _prepareNewTab(cwd: cwd, targetWorkspace: targetWorkspace);
      _view = _TabSelectorView.newTab;
    });
  }

  String _effectiveHarness() {
    final choices = terminalHarnessChoices(widget.session);
    if (_selectedHarness.isEmpty || choices.isEmpty) {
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
    required String? cwd,
    String? prompt,
    String? workspace,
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
        cwd: cwd,
        harness: harness,
        prompt: prompt,
        workspace: workspace,
      ),
    );
  }

  Future<void> _runNewTab(
    ScaffoldMessengerState? messenger, {
    required String? cwd,
    required String harness,
    String? prompt,
    String? workspace,
  }) async {
    final ok = await widget.session.newTab(
      cwd: cwd,
      harness: harness,
      prompt: prompt,
      workspace: workspace,
    );
    if (!ok) {
      showTunnToastForMessenger(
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
      showTunnToastForMessenger(
        messenger,
        widget.session.tabActionFailure ??
            'Could not switch tab: control channel unavailable',
      );
    }
  }

  void _submitNewTab(TerminalTabWorkspace? selectedWorkspace) {
    final harness = _effectiveHarness();
    final expanded = _supportsCwd
        ? expandTildePath(_dirController.text, _home)
        : '';
    final cwd = expanded.isNotEmpty ? expanded : null;
    final trimmedPrompt = _promptController.text.trim();
    final prompt = harness.isEmpty || trimmedPrompt.isEmpty
        ? null
        : trimmedPrompt;
    final targetWorkspace =
        selectedWorkspace != null && selectedWorkspace.id.isNotEmpty
        ? selectedWorkspace.id
        : null;
    _launch(
      harness: harness,
      cwd: cwd,
      prompt: prompt,
      workspace: targetWorkspace,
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
    add(_home);
    if (out.length > 10) {
      return out.sublist(0, 10);
    }
    return out;
  }

  @override
  Widget build(BuildContext context) {
    final viewInsetsBottom = MediaQuery.viewInsetsOf(context).bottom;
    final maxHeight = widget.wideDialog
        ? 540.0
        : MediaQuery.sizeOf(context).height * 0.78;
    final closeDialog = widget.wideDialog
        ? () => Navigator.of(context).pop()
        : null;
    return PopScope(
      canPop: _canPopSheet,
      onPopInvokedWithResult: (didPop, _) {
        if (!didPop) {
          _handleBack();
        }
      },
      child: Padding(
        padding: EdgeInsets.only(
          bottom: widget.wideDialog ? 0 : viewInsetsBottom,
        ),
        child: ListenableBuilder(
          listenable: widget.session,
          builder: (context, _) {
            final workspaces = groupTerminalWorkspaces(widget.session.tabs);
            final selectedWorkspace = _resolvedSelectedWorkspace(workspaces);
            return ConstrainedBox(
              key: terminalTabSelectorKey,
              constraints: BoxConstraints(maxHeight: maxHeight),
              child: switch (_view) {
                _TabSelectorView.tabs => _buildTabsView(
                  context,
                  onCloseDialog: closeDialog,
                  workspaces: workspaces,
                  selectedWorkspace: selectedWorkspace,
                ),
                _TabSelectorView.newTab => TerminalNewTabView(
                  palette: widget.palette,
                  brightness: widget.brightness,
                  showBackButton: !widget.startOnNewTab,
                  onBack: () => setState(() => _view = _TabSelectorView.tabs),
                  choices: terminalHarnessChoices(widget.session),
                  effectiveHarness: _effectiveHarness(),
                  onSelectHarness: (h) => setState(() => _selectedHarness = h),
                  supportsCwd: _supportsCwd,
                  dirController: _dirController,
                  onDirChanged: () => setState(() => _userEditedDir = true),
                  onOpenFolderBrowser: _openFolderBrowser,
                  recentDirs: _supportsCwd
                      ? _recentFolderSuggestions()
                      : const <String>[],
                  home: _home,
                  onSelectRecentDir: (dir) => setState(() {
                    _userEditedDir = true;
                    _setDirectoryText(tildePath(dir, _home ?? ''));
                  }),
                  promptController: _promptController,
                  targetWorkspaceLabel: selectedWorkspace?.displayLabel,
                  onSubmit: () => _submitNewTab(selectedWorkspace),
                  wideDialog: widget.wideDialog,
                  onCloseDialog: closeDialog,
                ),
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
                  wideDialog: widget.wideDialog,
                  onCloseDialog: closeDialog,
                ),
              },
            );
          },
        ),
      ),
    );
  }

  Widget _buildTabsView(
    BuildContext context, {
    required List<TerminalTabWorkspace> workspaces,
    required TerminalTabWorkspace? selectedWorkspace,
    VoidCallback? onCloseDialog,
  }) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final defaultAgent = defaultNewTabHarness(
      widget.session,
      lastUsedHarness: widget.lastUsedHarness,
    );
    final targetWorkspaceId =
        selectedWorkspace != null && selectedWorkspace.id.isNotEmpty
        ? selectedWorkspace.id
        : null;
    final footer = SafeArea(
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
                    cwd: _quickLaunchCwd(targetWorkspace: selectedWorkspace),
                    workspace: targetWorkspaceId,
                  ),
                ),
              ),
            ),
            const SizedBox(width: 8),
            TextButton(
              key: terminalTabSelectorNewTabKey,
              onPressed: () => _openNewTabView(
                cwd: _quickLaunchCwd(targetWorkspace: selectedWorkspace),
                targetWorkspace: selectedWorkspace,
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
                  Icon(Icons.chevron_right_rounded, size: 18, color: muted),
                ],
              ),
            ),
          ],
        ),
      ),
    );
    return TerminalTabListView(
      session: widget.session,
      palette: palette,
      brightness: brightness,
      now: widget.clock(),
      footer: footer,
      wideDialog: widget.wideDialog,
      onCloseDialog: onCloseDialog,
      workspaces: workspaces,
      selectedWorkspaceId: selectedWorkspace?.id,
      onSelectWorkspace: (workspaceId) =>
          setState(() => _selectedWorkspaceId = workspaceId),
      onSelectTab: (tab) => unawaited(_selectTab(context, tab)),
      onCloseTab: widget.session.closeTab,
      onOpenNewTab: (folderCwd) => _openNewTabView(
        cwd: folderCwd ?? _quickLaunchCwd(targetWorkspace: selectedWorkspace),
        targetWorkspace: selectedWorkspace,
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
              AgentHarnessIcon(harness: harness, size: 15, color: foreground),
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
