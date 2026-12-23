import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// Opens a centered centered quick switcher listing all
/// online Room nodes and active agents.
Future<void> showWideQuickSwitcher({
  required BuildContext context,
  required RoomInfo? room,
  required AppPalette palette,
  required void Function(RoomNode node, {String? initialTabId}) onSelect,
}) {
  return showDialog<void>(
    context: context,
    barrierColor: Colors.black.withValues(alpha: 0.45),
    builder: (dialogContext) => _WideQuickSwitcherDialog(
      room: room,
      palette: palette,
      onSelect: (node, {String? initialTabId}) {
        Navigator.of(dialogContext).pop();
        onSelect(node, initialTabId: initialTabId);
      },
    ),
  );
}

class _QuickSwitchItem {
  const _QuickSwitchItem.node(this.node) : agent = null;
  const _QuickSwitchItem.agent(this.node, RoomAgent this.agent);

  final RoomNode node;
  final RoomAgent? agent;

  String? get tabId => agent?.tab;

  String get title {
    final agent = this.agent;
    if (agent == null) {
      return node.name;
    }
    final display = resolveAgentRowDisplay(
      title: agent.title,
      app: agent.app,
      status: agent.status,
      fallbackId: agent.tab,
      cwd: agent.cwd,
      cwdLabel: agent.cwdLabel,
      workspaceLabel: agent.workspaceLabel,
    );
    return display.primaryText;
  }

  String get subtitle {
    final agent = this.agent;
    if (agent == null) {
      final parts = <String>[
        if (node.sleeping)
          'sleeps · wakes on connect'
        else if (node.platform.isNotEmpty)
          node.platform
        else
          'online',
        if (node.note.isNotEmpty) node.note,
      ];
      return parts.join(' · ');
    }
    final location = agent.cwdLabel.isNotEmpty
        ? agent.cwdLabel
        : agent.workspaceLabel;
    final target = location.isNotEmpty ? '${node.name}:$location' : node.name;
    return node.sleeping ? 'sleeps · wakes on connect · $target' : target;
  }

  String get searchHaystack {
    final agent = this.agent;
    if (agent == null) {
      return '${node.name} ${node.platform} ${node.note}'.toLowerCase();
    }
    return '${node.name} ${agent.title} ${agent.app} ${agent.tab} '
            '${agent.cwdLabel} ${agent.workspaceLabel} ${agent.status.msg}'
        .toLowerCase();
  }
}

/// Returns a match score (`> 0` on match, higher is better) for [query]
/// against [haystack], preferring prefix/substring matches and falling back to
/// ordered fuzzy subsequence matching.
int _scoreQuickSwitchMatch(String haystack, String query) {
  if (query.isEmpty) return 1;
  if (haystack.startsWith(query)) return 100;
  final substringIdx = haystack.indexOf(query);
  if (substringIdx >= 0) {
    return 70 - substringIdx.clamp(0, 40);
  }
  var q = 0;
  for (var i = 0; i < haystack.length && q < query.length; i++) {
    if (haystack.codeUnitAt(i) == query.codeUnitAt(q)) {
      q++;
    }
  }
  if (q == query.length) {
    return 20;
  }
  return 0;
}

class _WideQuickSwitcherDialog extends StatefulWidget {
  const _WideQuickSwitcherDialog({
    required this.room,
    required this.palette,
    required this.onSelect,
  });

  final RoomInfo? room;
  final AppPalette palette;
  final void Function(RoomNode node, {String? initialTabId}) onSelect;

  @override
  State<_WideQuickSwitcherDialog> createState() =>
      _WideQuickSwitcherDialogState();
}

class _WideQuickSwitcherDialogState extends State<_WideQuickSwitcherDialog> {
  final TextEditingController _queryController = TextEditingController();
  final FocusNode _inputFocusNode = FocusNode();
  int _selectedIndex = 0;
  bool _submitted = false;
  late final List<_QuickSwitchItem> _allItems;
  late List<_QuickSwitchItem> _filteredItems;

  @override
  void initState() {
    super.initState();
    _allItems = _buildAllItems(widget.room);
    _filteredItems = _allItems;
    _queryController.addListener(_handleQueryChanged);
  }

  @override
  void dispose() {
    _queryController.removeListener(_handleQueryChanged);
    _queryController.dispose();
    _inputFocusNode.dispose();
    super.dispose();
  }

  List<_QuickSwitchItem> _buildAllItems(RoomInfo? room) {
    if (room == null) return const [];
    final items = <_QuickSwitchItem>[];
    for (final node in room.nodes) {
      if (!node.online && !node.sleeping) continue;
      items.add(_QuickSwitchItem.node(node));
    }
    for (final node in room.nodes) {
      if (!node.online && !node.sleeping) continue;
      for (final agent in node.agents) {
        items.add(_QuickSwitchItem.agent(node, agent));
      }
    }
    return items;
  }

  void _handleQueryChanged() {
    final query = _queryController.text.trim().toLowerCase();
    final List<_QuickSwitchItem> next;
    if (query.isEmpty) {
      next = _allItems;
    } else {
      final scored = <({_QuickSwitchItem item, int score})>[];
      for (final item in _allItems) {
        final score = _scoreQuickSwitchMatch(item.searchHaystack, query);
        if (score > 0) {
          scored.add((item: item, score: score));
        }
      }
      scored.sort((a, b) => b.score.compareTo(a.score));
      next = [for (final entry in scored) entry.item];
    }
    setState(() {
      _filteredItems = next;
      _selectedIndex = 0;
    });
  }

  void _moveSelection(int delta) {
    if (_filteredItems.isEmpty) return;
    setState(() {
      _selectedIndex = (_selectedIndex + delta) % _filteredItems.length;
      if (_selectedIndex < 0) {
        _selectedIndex += _filteredItems.length;
      }
    });
  }

  void _submitSelection([int? index]) {
    if (_submitted || _filteredItems.isEmpty) return;
    final targetIndex = index ?? _selectedIndex;
    if (targetIndex < 0 || targetIndex >= _filteredItems.length) return;
    _submitted = true;
    _selectedIndex = targetIndex;
    final item = _filteredItems[targetIndex];
    widget.onSelect(item.node, initialTabId: item.tabId);
  }

  KeyEventResult _handleKeyEvent(FocusNode node, KeyEvent event) {
    if (event is! KeyDownEvent && event is! KeyRepeatEvent) {
      return KeyEventResult.ignored;
    }
    if (event.logicalKey == LogicalKeyboardKey.arrowDown) {
      _moveSelection(1);
      return KeyEventResult.handled;
    }
    if (event.logicalKey == LogicalKeyboardKey.arrowUp) {
      _moveSelection(-1);
      return KeyEventResult.handled;
    }
    if (event.logicalKey == LogicalKeyboardKey.escape) {
      Navigator.of(context).pop();
      return KeyEventResult.handled;
    }
    if (event.logicalKey == LogicalKeyboardKey.enter) {
      _submitSelection();
      return KeyEventResult.handled;
    }
    return KeyEventResult.ignored;
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final brightness = theme.brightness;
    final panel = widget.palette.panelFor(brightness);
    final border = widget.palette.borderFor(brightness);
    final hairline = widget.palette.hairlineFor(brightness);
    final foreground = widget.palette.foregroundFor(brightness);
    final muted = widget.palette.mutedForegroundFor(brightness);
    final accent = widget.palette.accentFor(brightness);

    return Dialog(
      key: const ValueKey('wide-quick-switcher-dialog'),
      alignment: Alignment.topCenter,
      backgroundColor: panel,
      elevation: 12,
      insetPadding: const EdgeInsets.fromLTRB(32, 72, 32, 48),
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(14),
        side: BorderSide(color: border),
      ),
      clipBehavior: Clip.antiAlias,
      child: Focus(
        onKeyEvent: _handleKeyEvent,
        child: ConstrainedBox(
          constraints: const BoxConstraints(maxWidth: 520, maxHeight: 460),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              Padding(
                padding: const EdgeInsets.fromLTRB(14, 10, 12, 10),
                child: Row(
                  children: [
                    Icon(Icons.search_rounded, size: 20, color: muted),
                    const SizedBox(width: 10),
                    Expanded(
                      child: TextField(
                        key: const ValueKey('wide-quick-switcher-input'),
                        controller: _queryController,
                        focusNode: _inputFocusNode,
                        autofocus: true,
                        onSubmitted: (_) => _submitSelection(),
                        style: TextStyle(color: foreground, fontSize: 15),
                        decoration: InputDecoration(
                          isDense: true,
                          border: InputBorder.none,
                          enabledBorder: InputBorder.none,
                          focusedBorder: InputBorder.none,
                          filled: false,
                          hintText: 'Switch to node or agent…',
                          hintStyle: TextStyle(color: muted),
                        ),
                      ),
                    ),
                    Container(
                      padding: const EdgeInsets.symmetric(
                        horizontal: 6,
                        vertical: 2,
                      ),
                      decoration: BoxDecoration(
                        color: foreground.withValues(alpha: 0.08),
                        borderRadius: BorderRadius.circular(4),
                      ),
                      child: Text(
                        'ESC',
                        style: TextStyle(
                          color: muted,
                          fontSize: 10,
                          fontWeight: FontWeight.w700,
                        ),
                      ),
                    ),
                  ],
                ),
              ),
              Divider(height: 1, color: hairline),
              Flexible(
                child: _filteredItems.isEmpty
                    ? Padding(
                        padding: const EdgeInsets.all(24),
                        child: Text(
                          _allItems.isEmpty
                              ? 'No reachable nodes in this room.'
                              : 'No matching nodes or agents.',
                          textAlign: TextAlign.center,
                          style: TextStyle(color: muted, fontSize: 13),
                        ),
                      )
                    : ListView.builder(
                        shrinkWrap: true,
                        padding: const EdgeInsets.symmetric(
                          horizontal: 8,
                          vertical: 6,
                        ),
                        itemCount: _filteredItems.length,
                        itemBuilder: (context, index) {
                          final item = _filteredItems[index];
                          final selected = index == _selectedIndex;
                          return _QuickSwitchRow(
                            item: item,
                            selected: selected,
                            palette: widget.palette,
                            brightness: brightness,
                            accent: accent,
                            onHover: () {
                              if (_selectedIndex != index) {
                                setState(() => _selectedIndex = index);
                              }
                            },
                            onTap: () => _submitSelection(index),
                          );
                        },
                      ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}

class _QuickSwitchRow extends StatelessWidget {
  const _QuickSwitchRow({
    required this.item,
    required this.selected,
    required this.palette,
    required this.brightness,
    required this.accent,
    required this.onHover,
    required this.onTap,
  });

  final _QuickSwitchItem item;
  final bool selected;
  final AppPalette palette;
  final Brightness brightness;
  final Color accent;
  final VoidCallback onHover;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final agent = item.agent;
    final keyValue = agent == null
        ? 'quick-switch-node:${item.node.name}'
        : 'quick-switch-agent:${item.node.name}:${agent.tab}';

    Widget leading;
    if (agent == null) {
      leading = TunnIconWell.icon(
        Icons.computer_rounded,
        size: 32,
        tint: selected ? accent : null,
      );
    } else {
      final dotColor = agentStatusDotColor(agent.state, palette, brightness);
      final hasHarness = agent.app.trim().isNotEmpty;
      leading = TunnIconWell(
        size: 32,
        tint: selected ? accent : null,
        child: hasHarness
            ? AgentHarnessIcon(
                harness: agent.app,
                size: 16,
                color: selected ? accent : foreground.withValues(alpha: 0.78),
              )
            : (dotColor != null
                  ? AgentStatusDot(color: dotColor, size: 8)
                  : Icon(Icons.terminal_rounded, size: 16, color: muted)),
      );
    }

    return MouseRegion(
      cursor: SystemMouseCursors.click,
      onEnter: (_) => onHover(),
      child: GestureDetector(
        key: ValueKey(keyValue),
        behavior: HitTestBehavior.opaque,
        onTap: onTap,
        child: Container(
          constraints: BoxConstraints(
            minHeight: defaultTargetPlatform == TargetPlatform.iOS ? 44 : 0,
          ),
          padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 8),
          decoration: BoxDecoration(
            color: selected
                ? accent.withValues(alpha: 0.14)
                : Colors.transparent,
            borderRadius: BorderRadius.circular(TunnRadius.control),
          ),
          child: Row(
            children: [
              leading,
              const SizedBox(width: 10),
              Expanded(
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  mainAxisSize: MainAxisSize.min,
                  children: [
                    Text(
                      item.title,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: TextStyle(
                        color: foreground,
                        fontSize: 14,
                        fontWeight: selected
                            ? FontWeight.w700
                            : FontWeight.w500,
                      ),
                    ),
                    if (item.subtitle.isNotEmpty)
                      Text(
                        item.subtitle,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(color: muted, fontSize: 12),
                      ),
                  ],
                ),
              ),
              if (agent != null) ...[
                const SizedBox(width: 8),
                Text(
                  'agent',
                  style: TextStyle(
                    color: muted,
                    fontSize: 11,
                    fontWeight: FontWeight.w600,
                  ),
                ),
              ],
              if (selected) ...[
                const SizedBox(width: 8),
                Icon(Icons.keyboard_return_rounded, size: 15, color: accent),
              ],
            ],
          ),
        ),
      ),
    );
  }
}
