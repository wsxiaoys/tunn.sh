import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/agent_launcher_widgets.dart';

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

/// Tappable display area of the compact directory pill in the New tab view.
const terminalNewTabDirectoryPillKey = Key('terminalNewTabDirectoryPill');

/// Multiline initial prompt field in the New tab view (shown for coding agents).
const terminalNewTabPromptFieldKey = Key('terminalNewTabPromptField');

/// Browse button opening the in-sheet folder browser.
const terminalNewTabBrowseKey = Key('terminalNewTabBrowse');

/// One recent-folder suggestion chip in the New tab view.
Key terminalNewTabRecentDirKey(String path) =>
    Key('terminalNewTabRecentDir:$path');

/// Primary submit button in the New tab view.
const terminalNewTabSubmitKey = Key('terminalNewTabSubmit');

/// Optional target workspace/session badge shown in the New tab header for
/// multi-session / multi-workspace muxers.
const terminalNewTabWorkspaceBadgeKey = Key('terminalNewTabWorkspaceBadge');

/// One choice of the new-tab launch chips: the wire [harness] value (`claude` /
/// `codex` / `opencode` / `pi` / `antigravity`) and its display [label].
class TerminalHarnessChoice {
  const TerminalHarnessChoice(this.harness, this.label);

  final String harness;
  final String label;
}

/// The launchable coding-agent harnesses for [session]: the node's advertised
/// installed list, or an empty list when the node reports no coding agents
/// (leaving only Shell in the picker).
List<TerminalHarnessChoice> terminalHarnessChoices(
  TerminalSessionController session,
) {
  final reported = session.availableHarnesses;
  if (reported.isEmpty) {
    return const <TerminalHarnessChoice>[];
  }
  return [for (final h in reported) TerminalHarnessChoice(h.id, h.label)];
}

/// The target a new tab starts by default: the most recently launched agent
/// when this node offers it, otherwise the first available agent, or Shell
/// (`harness: ''`) when the node advertises no coding agents.
TerminalHarnessChoice defaultNewTabHarness(
  TerminalSessionController session, {
  String? lastUsedHarness,
}) {
  final choices = terminalHarnessChoices(session);
  if (choices.isEmpty) {
    return const TerminalHarnessChoice('', 'Shell');
  }
  if (lastUsedHarness != null && lastUsedHarness.isNotEmpty) {
    for (final choice in choices) {
      if (choice.harness == lastUsedHarness) {
        return choice;
      }
    }
  }
  return choices.first;
}

/// The in-sheet New tab configurator view: launch-target chips, optional
/// directory picker + recent folders, and optional initial prompt input.
class TerminalNewTabView extends StatefulWidget {
  const TerminalNewTabView({
    required this.palette,
    required this.brightness,
    required this.showBackButton,
    required this.onBack,
    required this.choices,
    required this.effectiveHarness,
    required this.onSelectHarness,
    required this.supportsCwd,
    required this.dirController,
    required this.onDirChanged,
    required this.onOpenFolderBrowser,
    required this.recentDirs,
    required this.home,
    required this.onSelectRecentDir,
    required this.promptController,
    required this.onSubmit,
    this.targetWorkspaceLabel,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final bool showBackButton;
  final VoidCallback onBack;
  final List<TerminalHarnessChoice> choices;
  final String effectiveHarness;
  final ValueChanged<String> onSelectHarness;
  final bool supportsCwd;
  final TextEditingController dirController;
  final VoidCallback onDirChanged;
  final VoidCallback onOpenFolderBrowser;
  final List<String> recentDirs;
  final String? home;
  final ValueChanged<String> onSelectRecentDir;
  final TextEditingController promptController;
  final VoidCallback onSubmit;
  final String? targetWorkspaceLabel;

  @override
  State<TerminalNewTabView> createState() => _TerminalNewTabViewState();
}

class _TerminalNewTabViewState extends State<TerminalNewTabView> {
  bool _editingDir = false;
  final FocusNode _dirFocusNode = FocusNode();

  @override
  void initState() {
    super.initState();
    _dirFocusNode.addListener(_onDirFocusChanged);
  }

  @override
  void dispose() {
    _dirFocusNode.removeListener(_onDirFocusChanged);
    _dirFocusNode.dispose();
    super.dispose();
  }

  void _onDirFocusChanged() {
    if (!_dirFocusNode.hasFocus && _editingDir && mounted) {
      setState(() => _editingDir = false);
    }
  }

  void _startEditingDir() {
    setState(() => _editingDir = true);
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (mounted && _editingDir) {
        _dirFocusNode.requestFocus();
      }
    });
  }

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final canvas = palette.canvasFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final panelElevated = palette.panelElevatedFor(brightness);

    final isAgent = widget.effectiveHarness.isNotEmpty;
    String selectedLabel = 'Shell';
    for (final c in widget.choices) {
      if (c.harness == widget.effectiveHarness) {
        selectedLabel = c.label;
        break;
      }
    }

    final currentExpandedDir = widget.supportsCwd
        ? expandTildePath(widget.dirController.text, widget.home)
        : '';

    final hasPrompt = widget.promptController.text.trim().isNotEmpty;

    return Column(
      key: terminalNewTabViewKey,
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Padding(
          padding: EdgeInsets.fromLTRB(
            widget.showBackButton ? 8 : 20,
            0,
            20,
            6,
          ),
          child: Row(
            children: [
              if (widget.showBackButton)
                IconButton(
                  key: terminalNewTabBackKey,
                  tooltip: 'Back',
                  visualDensity: VisualDensity.compact,
                  color: foreground,
                  icon: const Icon(Icons.chevron_left_rounded, size: 22),
                  onPressed: widget.onBack,
                ),
              Expanded(
                child: Row(
                  children: [
                    Text(
                      'New tab',
                      style: TextStyle(
                        color: foreground,
                        fontSize: 15,
                        fontWeight: FontWeight.w800,
                      ),
                    ),
                    if (widget.targetWorkspaceLabel != null &&
                        widget.targetWorkspaceLabel!.isNotEmpty) ...[
                      const SizedBox(width: 8),
                      Flexible(
                        child: Container(
                          key: terminalNewTabWorkspaceBadgeKey,
                          padding: const EdgeInsets.symmetric(
                            horizontal: 8,
                            vertical: 2.5,
                          ),
                          decoration: BoxDecoration(
                            color: panelElevated,
                            borderRadius: BorderRadius.circular(6),
                            border: Border.all(color: hairline),
                          ),
                          child: Text(
                            widget.targetWorkspaceLabel!,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: TextStyle(
                              color: muted,
                              fontSize: 11.5,
                              fontWeight: FontWeight.w600,
                            ),
                          ),
                        ),
                      ),
                    ],
                  ],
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
                      for (final choice in widget.choices) ...[
                        AgentLauncherChoiceChip(
                          key: terminalNewTabHarnessKey(choice.harness),
                          leading: AgentHarnessIcon(
                            harness: choice.harness,
                            size: 15,
                            color: widget.effectiveHarness == choice.harness
                                ? foreground
                                : muted,
                          ),
                          label: choice.label,
                          selected: widget.effectiveHarness == choice.harness,
                          palette: palette,
                          brightness: brightness,
                          onTap: () => widget.onSelectHarness(choice.harness),
                        ),
                        const SizedBox(width: 8),
                      ],
                      AgentLauncherChoiceChip(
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
                        onTap: () => widget.onSelectHarness(''),
                      ),
                    ],
                  ),
                ),
                if (widget.supportsCwd) ...[
                  const SizedBox(height: 12),
                  AgentLauncherDirectoryField(
                    fieldKey: terminalNewTabDirectoryFieldKey,
                    pillKey: terminalNewTabDirectoryPillKey,
                    dirController: widget.dirController,
                    dirFocusNode: _dirFocusNode,
                    editingDir: _editingDir,
                    home: widget.home,
                    palette: palette,
                    brightness: brightness,
                    onStartEditing: _startEditingDir,
                    onChanged: widget.onDirChanged,
                    onSubmitted: widget.onSubmit,
                    trailingAction: Tooltip(
                      message: 'Browse folders',
                      child: InkWell(
                        key: terminalNewTabBrowseKey,
                        onTap: widget.onOpenFolderBrowser,
                        child: Padding(
                          padding: const EdgeInsets.symmetric(horizontal: 11),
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
                  ),
                  if (widget.recentDirs.isNotEmpty) ...[
                    const SizedBox(height: 8),
                    AgentLauncherRecentDirsRow(
                      recentDirs: widget.recentDirs,
                      home: widget.home,
                      currentExpandedDir: currentExpandedDir,
                      keyForDir: terminalNewTabRecentDirKey,
                      palette: palette,
                      brightness: brightness,
                      onSelectDir: (dir) {
                        if (_editingDir) {
                          _dirFocusNode.unfocus();
                          setState(() => _editingDir = false);
                        }
                        widget.onSelectRecentDir(dir);
                      },
                    ),
                  ],
                ],
                if (isAgent) ...[
                  const SizedBox(height: 12),
                  AgentLauncherPromptField(
                    fieldKey: terminalNewTabPromptFieldKey,
                    controller: widget.promptController,
                    hintText: 'Ask $selectedLabel (optional)…',
                    foreground: foreground,
                    muted: muted,
                    hairline: hairline,
                    panelElevated: panelElevated,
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
              onPressed: widget.onSubmit,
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

}
