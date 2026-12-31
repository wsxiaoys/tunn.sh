import 'package:flutter/material.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';

/// Shared selectable chip used for harness pickers and recent-folder pills in
/// both the New Tab view and Share-to-Agent sheet.
class AgentLauncherChoiceChip extends StatelessWidget {
  const AgentLauncherChoiceChip({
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
  final VoidCallback? onTap;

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

/// Shared compact directory pill that switches into an inline monospace
/// [TextField] when tapped, with an optional trailing action (e.g. `Browse`).
class AgentLauncherDirectoryField extends StatelessWidget {
  const AgentLauncherDirectoryField({
    required this.fieldKey,
    required this.pillKey,
    required this.dirController,
    required this.dirFocusNode,
    required this.editingDir,
    required this.home,
    required this.palette,
    required this.brightness,
    required this.onStartEditing,
    required this.onChanged,
    required this.onSubmitted,
    this.enabled = true,
    this.trailingAction,
    super.key,
  });

  final Key fieldKey;
  final Key pillKey;
  final TextEditingController dirController;
  final FocusNode dirFocusNode;
  final bool editingDir;
  final String? home;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onStartEditing;
  final VoidCallback onChanged;
  final VoidCallback onSubmitted;
  final bool enabled;
  final Widget? trailingAction;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final panelElevated = palette.panelElevatedFor(brightness);

    final rawDirText = dirController.text.trim();
    final hasDirText = rawDirText.isNotEmpty;
    final normalizedDirText = hasDirText ? normalizeFolderPath(rawDirText) : '';
    final dirDisplayText = !hasDirText
        ? 'Default folder'
        : (home != null && normalizedDirText.isNotEmpty
              ? tildePath(normalizedDirText, home!)
              : rawDirText);

    final Widget mainField = editingDir
        ? Center(
            child: TextField(
              key: fieldKey,
              focusNode: dirFocusNode,
              controller: dirController,
              enabled: enabled,
              onChanged: (_) => onChanged(),
              textInputAction: TextInputAction.done,
              onSubmitted: (_) => onSubmitted(),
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
                hintText: home != null ? '~/Projects/app' : '/path/to/folder',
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
            key: pillKey,
            onTap: enabled ? onStartEditing : null,
            child: Padding(
              padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 9),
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
                        fontFamily: hasDirText ? kMonospaceFontFamily : null,
                        fontFamilyFallback: hasDirText
                            ? kMonospaceFontFallback
                            : null,
                      ),
                    ),
                  ),
                ],
              ),
            ),
          );

    return Material(
      color: panelElevated,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(8),
        side: BorderSide(
          color: editingDir ? foreground.withValues(alpha: 0.55) : hairline,
        ),
      ),
      clipBehavior: Clip.antiAlias,
      child: ConstrainedBox(
        constraints: const BoxConstraints(minHeight: 40),
        child: trailingAction == null
            ? mainField
            : IntrinsicHeight(
                child: Row(
                  crossAxisAlignment: CrossAxisAlignment.stretch,
                  children: [
                    Expanded(child: mainField),
                    VerticalDivider(width: 1, thickness: 1, color: hairline),
                    trailingAction!,
                  ],
                ),
              ),
      ),
    );
  }
}

/// Shared horizontal row of compact recent-folder suggestion chips.
class AgentLauncherRecentDirsRow extends StatelessWidget {
  const AgentLauncherRecentDirsRow({
    required this.recentDirs,
    required this.home,
    required this.currentExpandedDir,
    required this.keyForDir,
    required this.palette,
    required this.brightness,
    required this.onSelectDir,
    this.enabled = true,
    super.key,
  });

  final List<String> recentDirs;
  final String? home;
  final String currentExpandedDir;
  final Key Function(String path) keyForDir;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<String> onSelectDir;
  final bool enabled;

  @override
  Widget build(BuildContext context) {
    final recentLabels = disambiguatedFolderLabels(recentDirs, home: home);
    return SingleChildScrollView(
      scrollDirection: Axis.horizontal,
      child: Row(
        children: [
          for (var i = 0; i < recentDirs.length; i += 1) ...[
            if (i > 0) const SizedBox(width: 6),
            AgentLauncherChoiceChip(
              key: keyForDir(recentDirs[i]),
              label: recentLabels[recentDirs[i]] ?? baseName(recentDirs[i]),
              selected: currentExpandedDir == recentDirs[i],
              compact: true,
              palette: palette,
              brightness: brightness,
              onTap: enabled ? () => onSelectDir(recentDirs[i]) : null,
            ),
          ],
        ],
      ),
    );
  }
}

/// Shared multiline prompt input used in both the New Tab view and the
/// Share-to-Agent sheet.
class AgentLauncherPromptField extends StatelessWidget {
  const AgentLauncherPromptField({
    required this.fieldKey,
    required this.controller,
    required this.hintText,
    required this.foreground,
    required this.muted,
    required this.hairline,
    required this.panelElevated,
    this.enabled = true,
    super.key,
  });

  final Key fieldKey;
  final TextEditingController controller;
  final String hintText;
  final Color foreground;
  final Color muted;
  final Color hairline;
  final Color panelElevated;
  final bool enabled;

  @override
  Widget build(BuildContext context) {
    return TextField(
      key: fieldKey,
      controller: controller,
      enabled: enabled,
      cursorColor: foreground,
      minLines: 2,
      maxLines: 5,
      keyboardType: TextInputType.multiline,
      textInputAction: TextInputAction.newline,
      style: TextStyle(color: foreground, fontSize: 14, height: 1.35),
      decoration: InputDecoration(
        hintText: hintText,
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
        disabledBorder: _inputBorder(10, hairline),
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
