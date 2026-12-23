import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/ipad_mock/domain/ipad_mock_models.dart';

/// Unified 52pt desktop-class workspace top bar for the iPad terminal pane.
class IpadWorkspaceHeader extends StatelessWidget {
  const IpadWorkspaceHeader({
    required this.controller,
    super.key,
  });

  static const double height = 52;

  final IpadWorkspaceMockController controller;

  @override
  Widget build(BuildContext context) {
    final brightness = controller.brightness;
    final palette = controller.palette;
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);

    final node = controller.selectedNode;
    final tab = controller.selectedTab;
    final otherAttention = controller.otherAttentionCount;
    final blockedColor = agentStatusColor(
      AgentState.blocked,
      palette,
      brightness,
    )!;

    return Container(
      height: height,
      padding: const EdgeInsets.symmetric(horizontal: 14),
      decoration: BoxDecoration(
        color: panel,
        border: Border(bottom: BorderSide(color: hairline)),
      ),
      child: LayoutBuilder(
        builder: (context, constraints) {
          final showPathAndBranch = constraints.maxWidth >= 1220;
          final showStats = constraints.maxWidth >= 960;
          final showRoutePill = constraints.maxWidth >= 760;
          final showShortcutChip = constraints.maxWidth >= 600;

          return Row(
            children: <Widget>[
              // Breadcrumb: node / [harness] tabTitle
              Expanded(
                child: Row(
                  children: <Widget>[
                    Flexible(
                      child: Text(
                        node.name,
                        key: const Key('header_node_name'),
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(
                          color: muted,
                          fontSize: 13,
                          fontWeight: FontWeight.w600,
                        ),
                      ),
                    ),
                    if (tab != null) ...<Widget>[
                      Padding(
                        padding: const EdgeInsets.symmetric(horizontal: 7),
                        child: Text(
                          '/',
                          style: TextStyle(
                            color: palette.subtleForegroundFor(brightness),
                            fontSize: 13,
                          ),
                        ),
                      ),
                      AgentHarnessIcon(
                        harness: tab.harness,
                        color: tab.needsAttention
                            ? (agentStatusColor(
                                    tab.state,
                                    palette,
                                    brightness,
                                  ) ??
                                  fg)
                            : fg,
                        size: 15,
                      ),
                      const SizedBox(width: 7),
                      Flexible(
                        flex: 2,
                        child: Text(
                          tab.title,
                          key: const Key('header_tab_title'),
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(
                            color: fg,
                            fontSize: 13.5,
                            fontWeight: FontWeight.w700,
                          ),
                        ),
                      ),
                    ],
                    if (showRoutePill) ...<Widget>[
                      const SizedBox(width: 10),
                      TunnStatusPill(
                        label: node.routeLabel,
                        color: node.isOnline
                            ? palette.success
                            : (node.isSleeping
                                  ? palette.warningFor(brightness)
                                  : muted),
                        compact: true,
                      ),
                    ],
                  ],
                ),
              ),

              // Compact meta cluster (cwd + git branch + CPU/MEM)
              if (showPathAndBranch && tab != null && node.isOnline) ...<Widget>[
                const SizedBox(width: 12),
                Icon(Icons.folder_outlined, size: 13, color: muted),
                const SizedBox(width: 4),
                Text(
                  tab.cwd,
                  style: TextStyle(
                    color: muted,
                    fontSize: 11.5,
                    fontFamily: 'IoskeleyMonoTermNerdFontMono',
                  ),
                ),
                const SizedBox(width: 10),
                Icon(Icons.call_split_rounded, size: 13, color: muted),
                const SizedBox(width: 3),
                Text(
                  tab.gitBranch,
                  style: TextStyle(
                    color: muted,
                    fontSize: 11.5,
                    fontWeight: FontWeight.w500,
                  ),
                ),
              ],
              if (showStats && tab != null && node.isOnline) ...<Widget>[
                const SizedBox(width: 12),
                Text(
                  'CPU ${node.cpuPercent}% · MEM ${node.memPercent}%',
                  style: TextStyle(
                    color: palette.subtleForegroundFor(brightness),
                    fontSize: 11,
                    fontWeight: FontWeight.w600,
                    fontFeatures: const <FontFeature>[
                      FontFeature.tabularFigures(),
                    ],
                  ),
                ),
              ],

              // Next Blocked 1-tap triage pill
              if (otherAttention > 0) ...<Widget>[
                const SizedBox(width: 10),
                InkWell(
                  key: const Key('header_next_blocked_button'),
                  borderRadius: BorderRadius.circular(999),
                  onTap: controller.jumpToNextBlocked,
                  child: TunnStatusPill(
                    label: '$otherAttention attention',
                    icon: Icons.north_east_rounded,
                    color: blockedColor,
                    compact: true,
                  ),
                ),
              ],

              const SizedBox(width: 8),

              // Inspector & Compose action icons
              _HeaderToggleIcon(
                key: const Key('header_files_button'),
                icon: Icons.difference_outlined,
                tooltip: 'Files Inspector (⌘B)',
                active:
                    controller.inspectorOpen &&
                    controller.inspectorTab == IpadInspectorTab.files,
                accent: accent,
                muted: muted,
                onPressed: () =>
                    controller.toggleInspector(IpadInspectorTab.files),
              ),
              const SizedBox(width: 2),
              _HeaderToggleIcon(
                key: const Key('header_preview_button'),
                icon: Icons.language_rounded,
                tooltip: 'Web Preview Inspector',
                active:
                    controller.inspectorOpen &&
                    controller.inspectorTab == IpadInspectorTab.preview,
                accent: accent,
                muted: muted,
                onPressed: () =>
                    controller.toggleInspector(IpadInspectorTab.preview),
              ),
              if (!controller.desktopMode) ...<Widget>[
                const SizedBox(width: 2),
                _HeaderToggleIcon(
                  key: const Key('header_compose_button'),
                  icon: Icons.edit_note_rounded,
                  tooltip: 'Toggle Compose Bar',
                  active: controller.composeBarOpen,
                  accent: accent,
                  muted: muted,
                  onPressed: controller.toggleComposeBar,
                ),
              ],

              if (showShortcutChip) ...<Widget>[
                const SizedBox(width: 6),
                InkWell(
                  key: const Key('header_quick_switcher_button'),
                  borderRadius: BorderRadius.circular(TunnRadius.well),
                  onTap: controller.openQuickSwitcher,
                  child: Container(
                    padding: const EdgeInsets.symmetric(
                      horizontal: 8,
                      vertical: 5,
                    ),
                    decoration: BoxDecoration(
                      color: palette.panelElevatedFor(brightness),
                      borderRadius: BorderRadius.circular(TunnRadius.well),
                      border: Border.all(color: hairline),
                    ),
                    child: Row(
                      mainAxisSize: MainAxisSize.min,
                      children: <Widget>[
                        Icon(Icons.search_rounded, size: 13, color: muted),
                        const SizedBox(width: 4),
                        Text(
                          '⌘K',
                          style: TextStyle(
                            color: muted,
                            fontSize: 11,
                            fontWeight: FontWeight.w600,
                            fontFamilyFallback: const [
                              'IoskeleyMonoTermNerdFontMono',
                            ],
                          ),
                        ),
                      ],
                    ),
                  ),
                ),
              ],
            ],
          );
        },
      ),
    );
  }
}

class _HeaderToggleIcon extends StatelessWidget {
  const _HeaderToggleIcon({
    required this.icon,
    required this.tooltip,
    required this.active,
    required this.accent,
    required this.muted,
    required this.onPressed,
    super.key,
  });

  final IconData icon;
  final String tooltip;
  final bool active;
  final Color accent;
  final Color muted;
  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    return IconButton(
      tooltip: tooltip,
      icon: Icon(icon, size: 18, color: active ? accent : muted),
      onPressed: onPressed,
      style: IconButton.styleFrom(
        backgroundColor: active
            ? accent.withValues(alpha: 0.14)
            : Colors.transparent,
        fixedSize: const Size.square(32),
        minimumSize: const Size.square(32),
        padding: EdgeInsets.zero,
        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
        shape: RoundedRectangleBorder(
          borderRadius: BorderRadius.circular(TunnRadius.well),
        ),
      ),
    );
  }
}
