import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';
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

/// Toggle expanding or collapsing the compact directory pill in the New tab view.
const terminalNewTabDirectoryToggleKey = Key('terminalNewTabDirectoryToggle');

/// Multiline initial prompt field in the New tab view (shown for coding agents).
const terminalNewTabPromptFieldKey = Key('terminalNewTabPromptField');

/// Browse button opening the in-sheet folder browser.
const terminalNewTabBrowseKey = Key('terminalNewTabBrowse');

/// One recent-folder suggestion chip in the New tab view.
Key terminalNewTabRecentDirKey(String path) =>
    Key('terminalNewTabRecentDir:$path');

/// Primary submit button in the New tab view.
const terminalNewTabSubmitKey = Key('terminalNewTabSubmit');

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
List<TerminalHarnessChoice> terminalHarnessChoices(
  TerminalSessionController session,
) {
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
  final choices = terminalHarnessChoices(session);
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
class TerminalNewTabView extends StatelessWidget {
  const TerminalNewTabView({
    required this.palette,
    required this.brightness,
    required this.showBackButton,
    required this.onBack,
    required this.choices,
    required this.effectiveHarness,
    required this.onSelectHarness,
    required this.supportsCwd,
    required this.dirExpanded,
    required this.onDirExpandedChanged,
    required this.dirController,
    required this.onDirChanged,
    required this.onOpenFolderBrowser,
    required this.recentDirs,
    required this.home,
    required this.onSelectRecentDir,
    required this.promptController,
    required this.onSubmit,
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
  final bool dirExpanded;
  final ValueChanged<bool> onDirExpandedChanged;
  final TextEditingController dirController;
  final VoidCallback onDirChanged;
  final VoidCallback onOpenFolderBrowser;
  final List<String> recentDirs;
  final String? home;
  final ValueChanged<String> onSelectRecentDir;
  final TextEditingController promptController;
  final VoidCallback onSubmit;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final canvas = palette.canvasFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final panelElevated = palette.panelElevatedFor(brightness);

    final isAgent = effectiveHarness.isNotEmpty;
    String selectedLabel = 'Shell';
    for (final c in choices) {
      if (c.harness == effectiveHarness) {
        selectedLabel = c.label;
        break;
      }
    }

    final recentLabels = disambiguatedFolderLabels(recentDirs, home: home);
    final currentExpandedDir = supportsCwd
        ? expandTildePath(dirController.text, home)
        : '';
    final rawDirText = dirController.text.trim();
    final hasDirText = rawDirText.isNotEmpty;
    final dirDisplayText = !hasDirText
        ? 'Default folder'
        : (home != null && rawDirText.startsWith('/')
              ? tildePath(normalizeFolderPath(rawDirText), home!)
              : rawDirText);

    final hasPrompt = promptController.text.trim().isNotEmpty;

    return Column(
      key: terminalNewTabViewKey,
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Padding(
          padding: EdgeInsets.fromLTRB(showBackButton ? 8 : 20, 0, 20, 6),
          child: Row(
            children: [
              if (showBackButton)
                IconButton(
                  key: terminalNewTabBackKey,
                  tooltip: 'Back',
                  visualDensity: VisualDensity.compact,
                  color: foreground,
                  icon: const Icon(Icons.chevron_left_rounded, size: 22),
                  onPressed: onBack,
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
                          onTap: () => onSelectHarness(choice.harness),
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
                        onTap: () => onSelectHarness(''),
                      ),
                    ],
                  ),
                ),
                if (supportsCwd) ...[
                  const SizedBox(height: 12),
                  if (isAgent && !dirExpanded)
                    _buildCompactDirectoryPill(
                      foreground: foreground,
                      muted: muted,
                      hairline: hairline,
                      panelElevated: panelElevated,
                      hasDirText: hasDirText,
                      dirDisplayText: dirDisplayText,
                    )
                  else
                    ..._buildExpandedDirectorySection(
                      foreground: foreground,
                      muted: muted,
                      hairline: hairline,
                      isAgent: isAgent,
                      recentLabels: recentLabels,
                      currentExpandedDir: currentExpandedDir,
                    ),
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
          child: Padding(
            padding: const EdgeInsets.fromLTRB(16, 10, 16, 10),
            child: FilledButton(
              key: terminalNewTabSubmitKey,
              onPressed: onSubmit,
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
                  onTap: () => onDirExpandedChanged(true),
                  child: Padding(
                    padding: const EdgeInsets.symmetric(
                      horizontal: 10,
                      vertical: 9,
                    ),
                    child: Row(
                      children: [
                        Icon(Icons.folder_outlined, size: 16, color: muted),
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
                        const SizedBox(width: 6),
                        Icon(Icons.expand_more_rounded, size: 18, color: muted),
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
                  onTap: onOpenFolderBrowser,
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

  List<Widget> _buildExpandedDirectorySection({
    required Color foreground,
    required Color muted,
    required Color hairline,
    required bool isAgent,
    required Map<String, String> recentLabels,
    required String currentExpandedDir,
  }) {
    return [
      Row(
        children: [
          Expanded(child: _SectionLabel('DIRECTORY', color: muted)),
          if (isAgent)
            InkWell(
              key: terminalNewTabDirectoryToggleKey,
              borderRadius: BorderRadius.circular(6),
              onTap: () => onDirExpandedChanged(false),
              child: Padding(
                padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 2),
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
                    Icon(Icons.expand_less_rounded, size: 16, color: muted),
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
              controller: dirController,
              onChanged: (_) => onDirChanged(),
              textInputAction: TextInputAction.done,
              onSubmitted: (_) => onSubmit(),
              style: TextStyle(
                color: foreground,
                fontSize: 13,
                fontFamily: kMonospaceFontFamily,
                fontFamilyFallback: kMonospaceFontFallback,
              ),
              decoration: InputDecoration(
                hintText: home != null ? '~/Projects/app' : '/path/to/folder',
                hintStyle: TextStyle(
                  color: muted.withValues(alpha: 0.7),
                  fontSize: 13,
                  fontFamily: kMonospaceFontFamily,
                  fontFamilyFallback: kMonospaceFontFallback,
                ),
                isDense: true,
                contentPadding: const EdgeInsets.symmetric(
                  horizontal: 12,
                  vertical: 10,
                ),
                border: _inputBorder(8, hairline),
                enabledBorder: _inputBorder(8, hairline),
                focusedBorder: _inputBorder(
                  8,
                  foreground.withValues(alpha: 0.55),
                ),
              ),
            ),
          ),
          const SizedBox(width: 8),
          OutlinedButton.icon(
            key: terminalNewTabBrowseKey,
            onPressed: onOpenFolderBrowser,
            icon: Icon(Icons.folder_open_rounded, size: 16, color: muted),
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
                  label: recentLabels[recentDirs[i]] ?? baseName(recentDirs[i]),
                  selected: currentExpandedDir == recentDirs[i],
                  compact: true,
                  palette: palette,
                  brightness: brightness,
                  onTap: () => onSelectRecentDir(recentDirs[i]),
                ),
              ],
            ],
          ),
        ),
      ],
    ];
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
      controller: promptController,
      cursorColor: foreground,
      minLines: 2,
      maxLines: 5,
      keyboardType: TextInputType.multiline,
      textInputAction: TextInputAction.newline,
      style: TextStyle(color: foreground, fontSize: 14, height: 1.35),
      decoration: InputDecoration(
        hintText: 'Ask $selectedLabel (optional)…',
        hintStyle: TextStyle(color: muted.withValues(alpha: 0.75), fontSize: 14),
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
