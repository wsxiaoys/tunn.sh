import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/ipad_mock/domain/ipad_mock_models.dart';

/// Floating centered macOS/iPadOS Command Palette (`⌘K`) over a dimmed scrim.
class IpadQuickSwitcherOverlay extends StatefulWidget {
  const IpadQuickSwitcherOverlay({
    required this.controller,
    super.key,
  });

  final IpadWorkspaceMockController controller;

  @override
  State<IpadQuickSwitcherOverlay> createState() =>
      _IpadQuickSwitcherOverlayState();
}

class _IpadQuickSwitcherOverlayState extends State<IpadQuickSwitcherOverlay> {
  late final TextEditingController _searchController;

  @override
  void initState() {
    super.initState();
    _searchController = TextEditingController(
      text: widget.controller.quickSwitcherQuery,
    );
  }

  @override
  void dispose() {
    _searchController.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final controller = widget.controller;
    final brightness = controller.brightness;
    final palette = controller.palette;
    final elevated = palette.panelElevatedFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);

    final query = controller.quickSwitcherQuery.trim().toLowerCase();
    final entries = _buildFilteredEntries(controller, query);

    return Positioned.fill(
      child: Stack(
        children: <Widget>[
          // Dimmed scrim
          GestureDetector(
            key: const Key('quick_switcher_scrim'),
            onTap: controller.closeQuickSwitcher,
            child: ColoredBox(
              color: Colors.black.withValues(alpha: 0.5),
              child: const SizedBox.expand(),
            ),
          ),

          // Centered palette modal
          Align(
            alignment: const Alignment(0, -0.35),
            child: Padding(
              padding: const EdgeInsets.symmetric(horizontal: 20),
              child: ConstrainedBox(
                constraints: const BoxConstraints(
                  maxWidth: 520,
                  maxHeight: 460,
                ),
                child: Material(
                  key: const Key('ipad_quick_switcher'),
                  color: elevated,
                  elevation: 20,
                  borderRadius: BorderRadius.circular(TunnRadius.tile),
                  clipBehavior: Clip.antiAlias,
                  child: DecoratedBox(
                    decoration: BoxDecoration(
                      borderRadius: BorderRadius.circular(TunnRadius.tile),
                      border: Border.all(color: palette.borderFor(brightness)),
                    ),
                    child: Column(
                      mainAxisSize: MainAxisSize.min,
                      children: <Widget>[
                        // Search input
                        Padding(
                          padding: const EdgeInsets.fromLTRB(14, 12, 10, 12),
                          child: Row(
                            children: <Widget>[
                              Icon(Icons.search_rounded, size: 19, color: muted),
                              const SizedBox(width: 10),
                              Expanded(
                                child: TextField(
                                  key: const Key('quick_switcher_input'),
                                  controller: _searchController,
                                  autofocus: true,
                                  onChanged: controller.setQuickSwitcherQuery,
                                  style: TextStyle(color: fg, fontSize: 14),
                                  decoration: InputDecoration(
                                    isDense: true,
                                    border: InputBorder.none,
                                    hintText:
                                        'Jump to node, agent tab, or command…',
                                    hintStyle: TextStyle(
                                      color: muted,
                                      fontSize: 14,
                                    ),
                                  ),
                                ),
                              ),
                              IconButton(
                                key: const Key('quick_switcher_close'),
                                tooltip: 'Close',
                                icon: Icon(
                                  Icons.close_rounded,
                                  size: 18,
                                  color: muted,
                                ),
                                onPressed: controller.closeQuickSwitcher,
                                style: IconButton.styleFrom(
                                  fixedSize: const Size.square(30),
                                  minimumSize: const Size.square(30),
                                  padding: EdgeInsets.zero,
                                ),
                              ),
                            ],
                          ),
                        ),
                        Divider(height: 1, thickness: 1, color: hairline),

                        // Results list
                        Flexible(
                          child: entries.isEmpty
                              ? Padding(
                                  padding: const EdgeInsets.all(28),
                                  child: Text(
                                    'No matching tabs, nodes, or actions',
                                    style: TextStyle(
                                      color: muted,
                                      fontSize: 13,
                                    ),
                                  ),
                                )
                              : ListView.builder(
                                  shrinkWrap: true,
                                  padding: const EdgeInsets.symmetric(
                                    vertical: 6,
                                  ),
                                  itemCount: entries.length,
                                  itemBuilder: (context, index) {
                                    final entry = entries[index];
                                    return _QuickSwitcherRow(
                                      entry: entry,
                                      palette: palette,
                                      brightness: brightness,
                                    );
                                  },
                                ),
                        ),
                      ],
                    ),
                  ),
                ),
              ),
            ),
          ),
        ],
      ),
    );
  }

  List<_SwitcherEntry> _buildFilteredEntries(
    IpadWorkspaceMockController controller,
    String query,
  ) {
    final all = <_SwitcherEntry>[];

    // Tabs across nodes
    for (final node in controller.nodes) {
      for (final tab in node.tabs) {
        all.add(
          _SwitcherEntry(
            id: 'tab_${tab.id}',
            category: 'Tab',
            title: tab.title,
            subtitle: '${node.name} · ${tab.cwd}',
            harness: tab.harness,
            agentState: tab.state,
            onSelect: () {
              controller.selectTab(node.id, tab.id);
              controller.closeQuickSwitcher();
            },
          ),
        );
      }
    }

    // Nodes
    for (final node in controller.nodes) {
      all.add(
        _SwitcherEntry(
          id: 'node_${node.id}',
          category: 'Node',
          title: node.name,
          subtitle: '${node.platform} · ${node.routeLabel}',
          icon: Icons.dns_outlined,
          onSelect: () {
            controller.selectNode(node.id);
            controller.closeQuickSwitcher();
          },
        ),
      );
    }

    // Quick actions
    all.addAll(<_SwitcherEntry>[
      _SwitcherEntry(
        id: 'action_sidebar',
        category: 'Action',
        title: 'Toggle Sidebar',
        subtitle: 'Switch between Expanded Sidebar and Slim Rail (⌘\\)',
        icon: Icons.view_sidebar_outlined,
        onSelect: () {
          controller.toggleSidebarMode();
          controller.closeQuickSwitcher();
        },
      ),
      _SwitcherEntry(
        id: 'action_files',
        category: 'Action',
        title: 'Toggle Files Inspector',
        subtitle: 'Inspect changed files and inline diffs (⌘B)',
        icon: Icons.difference_outlined,
        onSelect: () {
          controller.toggleInspector(IpadInspectorTab.files);
          controller.closeQuickSwitcher();
        },
      ),
      _SwitcherEntry(
        id: 'action_preview',
        category: 'Action',
        title: 'Toggle Web Preview',
        subtitle: 'Preview forwarded loopback dev server',
        icon: Icons.language_rounded,
        onSelect: () {
          controller.toggleInspector(IpadInspectorTab.preview);
          controller.closeQuickSwitcher();
        },
      ),
      _SwitcherEntry(
        id: 'action_inbox',
        category: 'Action',
        title: 'Open Inbox',
        subtitle: 'Review blocked approvals and completed runs (⌘I)',
        icon: Icons.inbox_rounded,
        onSelect: () {
          controller.openInbox();
          controller.closeQuickSwitcher();
        },
      ),
      _SwitcherEntry(
        id: 'action_theme',
        category: 'Action',
        title: 'Switch Light/Dark Theme',
        subtitle: 'Toggle workspace brightness',
        icon: Icons.brightness_6_outlined,
        onSelect: () {
          controller.toggleBrightness();
          controller.closeQuickSwitcher();
        },
      ),
    ]);

    if (query.isEmpty) return all;

    return all.where((entry) {
      return entry.title.toLowerCase().contains(query) ||
          entry.subtitle.toLowerCase().contains(query) ||
          entry.category.toLowerCase().contains(query);
    }).toList();
  }
}

class _SwitcherEntry {
  const _SwitcherEntry({
    required this.id,
    required this.category,
    required this.title,
    required this.subtitle,
    required this.onSelect,
    this.icon,
    this.harness,
    this.agentState,
  });

  final String id;
  final String category;
  final String title;
  final String subtitle;
  final VoidCallback onSelect;
  final IconData? icon;
  final String? harness;
  final AgentState? agentState;
}

class _QuickSwitcherRow extends StatelessWidget {
  const _QuickSwitcherRow({
    required this.entry,
    required this.palette,
    required this.brightness,
  });

  final _SwitcherEntry entry;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final statusColor = entry.agentState != null
        ? agentStatusColor(entry.agentState!, palette, brightness)
        : null;

    return InkWell(
      key: Key('quick_switcher_item_${entry.id}'),
      onTap: entry.onSelect,
      child: Padding(
        padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 9),
        child: Row(
          children: <Widget>[
            SizedBox(
              width: 22,
              child: Center(
                child: entry.harness != null
                    ? AgentHarnessIcon(
                        harness: entry.harness!,
                        color: statusColor ?? muted,
                        size: 16,
                      )
                    : Icon(
                        entry.icon ?? Icons.bolt_rounded,
                        size: 16,
                        color: muted,
                      ),
              ),
            ),
            const SizedBox(width: 10),
            Expanded(
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                mainAxisSize: MainAxisSize.min,
                children: <Widget>[
                  Text(
                    entry.title,
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(
                      color: fg,
                      fontSize: 13.5,
                      fontWeight: FontWeight.w600,
                    ),
                  ),
                  Text(
                    entry.subtitle,
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(color: muted, fontSize: 11.5),
                  ),
                ],
              ),
            ),
            const SizedBox(width: 8),
            if (entry.agentState == AgentState.blocked ||
                entry.agentState == AgentState.error)
              TunnStatusPill(
                label: entry.agentState == AgentState.blocked
                    ? 'Blocked'
                    : 'Error',
                color: statusColor!,
                compact: true,
              )
            else
              Text(
                entry.category,
                style: TextStyle(
                  color: palette.subtleForegroundFor(brightness),
                  fontSize: 11,
                  fontWeight: FontWeight.w600,
                ),
              ),
          ],
        ),
      ),
    );
  }
}
