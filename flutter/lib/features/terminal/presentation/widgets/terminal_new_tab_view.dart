import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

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
    this.wideDialog = false,
    this.onCloseDialog,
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
  final bool wideDialog;
  final VoidCallback? onCloseDialog;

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

    final recentLabels = disambiguatedFolderLabels(
      widget.recentDirs,
      home: widget.home,
    );
    final currentExpandedDir = widget.supportsCwd
        ? expandTildePath(widget.dirController.text, widget.home)
        : '';
    final rawDirText = widget.dirController.text.trim();
    final hasDirText = rawDirText.isNotEmpty;
    final dirDisplayText = !hasDirText
        ? 'Default folder'
        : (widget.home != null && rawDirText.startsWith('/')
              ? tildePath(normalizeFolderPath(rawDirText), widget.home!)
              : rawDirText);

    final hasPrompt = widget.promptController.text.trim().isNotEmpty;

    return Column(
      key: terminalNewTabViewKey,
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Padding(
          padding: widget.wideDialog
              ? EdgeInsets.fromLTRB(widget.showBackButton ? 6 : 16, 10, 8, 10)
              : EdgeInsets.fromLTRB(widget.showBackButton ? 8 : 20, 0, 20, 6),
          child: Row(
            children: [
              if (widget.showBackButton)
                IconButton(
                  key: terminalNewTabBackKey,
                  tooltip: 'Back',
                  visualDensity: widget.wideDialog
                      ? VisualDensity.standard
                      : VisualDensity.compact,
                  color: foreground,
                  padding: widget.wideDialog ? EdgeInsets.zero : null,
                  constraints: widget.wideDialog
                      ? const BoxConstraints.tightFor(width: 44, height: 44)
                      : null,
                  icon: Icon(
                    Icons.chevron_left_rounded,
                    size: widget.wideDialog ? 20 : 22,
                  ),
                  onPressed: widget.onBack,
                ),
              Expanded(
                child: Row(
                  children: [
                    Text(
                      'New tab',
                      style: TextStyle(
                        color: foreground,
                        fontSize: widget.wideDialog ? 13.5 : 15,
                        fontWeight: widget.wideDialog
                            ? FontWeight.w700
                            : FontWeight.w800,
                        letterSpacing: widget.wideDialog ? -0.1 : null,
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
              if (widget.wideDialog && widget.onCloseDialog != null)
                IconButton(
                  key: const ValueKey('terminalTabSelectorCloseDialog'),
                  tooltip: 'Close',
                  onPressed: widget.onCloseDialog,
                  iconSize: 17,
                  color: muted,
                  padding: EdgeInsets.zero,
                  constraints: const BoxConstraints.tightFor(
                    width: 44,
                    height: 44,
                  ),
                  icon: const Icon(Icons.close_rounded),
                ),
            ],
          ),
        ),
        if (widget.wideDialog) Divider(height: 1, color: hairline),
        Flexible(
          child: SingleChildScrollView(
            padding: widget.wideDialog
                ? const EdgeInsets.fromLTRB(14, 12, 14, 12)
                : const EdgeInsets.fromLTRB(16, 4, 16, 12),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                SingleChildScrollView(
                  scrollDirection: Axis.horizontal,
                  child: Row(
                    children: [
                      for (final choice in widget.choices) ...[
                        _ChoiceChip(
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
                        onTap: () => widget.onSelectHarness(''),
                      ),
                    ],
                  ),
                ),
                if (widget.supportsCwd) ...[
                  const SizedBox(height: 12),
                  _buildCompactDirectoryPill(
                    foreground: foreground,
                    muted: muted,
                    hairline: hairline,
                    panelElevated: panelElevated,
                    hasDirText: hasDirText,
                    dirDisplayText: dirDisplayText,
                  ),
                  if (widget.recentDirs.isNotEmpty) ...[
                    const SizedBox(height: 8),
                    SingleChildScrollView(
                      scrollDirection: Axis.horizontal,
                      child: Row(
                        children: [
                          for (
                            var i = 0;
                            i < widget.recentDirs.length;
                            i += 1
                          ) ...[
                            if (i > 0) const SizedBox(width: 6),
                            _ChoiceChip(
                              key: terminalNewTabRecentDirKey(
                                widget.recentDirs[i],
                              ),
                              label:
                                  recentLabels[widget.recentDirs[i]] ??
                                  baseName(widget.recentDirs[i]),
                              selected:
                                  currentExpandedDir == widget.recentDirs[i],
                              compact: true,
                              palette: palette,
                              brightness: brightness,
                              onTap: () {
                                if (_editingDir) {
                                  _dirFocusNode.unfocus();
                                  setState(() => _editingDir = false);
                                }
                                widget.onSelectRecentDir(widget.recentDirs[i]);
                              },
                            ),
                          ],
                        ],
                      ),
                    ),
                  ],
                ],
                if (isAgent) ...[
                  const SizedBox(height: 12),
                  _buildPromptField(
                    selectedLabel: selectedLabel,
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
          bottom: !widget.wideDialog,
          child: Padding(
            padding: widget.wideDialog
                ? const EdgeInsets.fromLTRB(14, 10, 14, 10)
                : const EdgeInsets.fromLTRB(16, 10, 16, 10),
            child: FilledButton(
              key: terminalNewTabSubmitKey,
              onPressed: widget.onSubmit,
              style: FilledButton.styleFrom(
                backgroundColor: foreground,
                foregroundColor: canvas,
                minimumSize: const Size.fromHeight(44),
                shape: RoundedRectangleBorder(
                  borderRadius: BorderRadius.circular(
                    widget.wideDialog ? 8 : 10,
                  ),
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

  Widget _buildCompactDirectoryPill({
    required Color foreground,
    required Color muted,
    required Color hairline,
    required Color panelElevated,
    required bool hasDirText,
    required String dirDisplayText,
  }) {
    return Material(
      color: panelElevated,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(8),
        side: BorderSide(
          color: _editingDir ? foreground.withValues(alpha: 0.55) : hairline,
        ),
      ),
      clipBehavior: Clip.antiAlias,
      child: ConstrainedBox(
        constraints: const BoxConstraints(minHeight: 40),
        child: IntrinsicHeight(
          child: Row(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              Expanded(
                child: _editingDir
                    ? Center(
                        child: TextField(
                          key: terminalNewTabDirectoryFieldKey,
                          focusNode: _dirFocusNode,
                          controller: widget.dirController,
                          onChanged: (_) => widget.onDirChanged(),
                          textInputAction: TextInputAction.done,
                          onSubmitted: (_) => widget.onSubmit(),
                          cursorColor: foreground,
                          style: TextStyle(
                            color: foreground,
                            fontSize: 13,
                            fontFamily: kMonospaceFontFamily,
                            fontFamilyFallback: kMonospaceFontFallback,
                          ),
                          decoration: InputDecoration(
                            border: InputBorder.none,
                            isDense: true,
                            contentPadding: const EdgeInsets.symmetric(
                              horizontal: 10,
                              vertical: 10,
                            ),
                            hintText: widget.home != null
                                ? '~/Projects/app'
                                : '/path/to/folder',
                            hintStyle: TextStyle(
                              color: muted.withValues(alpha: 0.7),
                              fontSize: 13,
                              fontFamily: kMonospaceFontFamily,
                              fontFamilyFallback: kMonospaceFontFallback,
                            ),
                          ),
                        ),
                      )
                    : InkWell(
                        key: terminalNewTabDirectoryPillKey,
                        onTap: _startEditingDir,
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
                                    color: hasDirText ? foreground : muted,
                                    fontSize: 13,
                                    fontFamily: hasDirText
                                        ? kMonospaceFontFamily
                                        : null,
                                    fontFamilyFallback: hasDirText
                                        ? kMonospaceFontFallback
                                        : null,
                                  ),
                                ),
                              ),
                            ],
                          ),
                        ),
                      ),
              ),
              VerticalDivider(width: 1, thickness: 1, color: hairline),
              Tooltip(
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
            ],
          ),
        ),
      ),
    );
  }

  Widget _buildPromptField({
    required String selectedLabel,
    required Color foreground,
    required Color muted,
    required Color hairline,
    required Color panelElevated,
  }) {
    return TextField(
      key: terminalNewTabPromptFieldKey,
      controller: widget.promptController,
      cursorColor: foreground,
      minLines: 2,
      maxLines: 5,
      keyboardType: TextInputType.multiline,
      textInputAction: TextInputAction.newline,
      style: TextStyle(color: foreground, fontSize: 14, height: 1.35),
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
        border: _inputBorder(10, hairline),
        enabledBorder: _inputBorder(10, hairline),
        focusedBorder: _inputBorder(10, foreground.withValues(alpha: 0.55)),
      ),
    );
  }

  OutlineInputBorder _inputBorder(double radius, Color color) =>
      OutlineInputBorder(
        borderRadius: BorderRadius.circular(radius),
        borderSide: BorderSide(color: color),
      );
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
              if (leading != null) ...[leading!, const SizedBox(width: 7)],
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
