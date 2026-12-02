import 'dart:async';

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// The `[N]` tab button.
const terminalTabCountButtonKey = Key('terminalTabCountButton');

/// The tab selector bottom sheet.
const terminalTabSelectorKey = Key('terminalTabSelector');

/// The sheet's `+ New tab` footer action.
const terminalTabSelectorNewTabKey = Key('terminalTabSelectorNewTab');

/// One tab's row in the sheet.
Key terminalTabRowKey(String id) => Key('terminalTabRow:$id');

/// One tab's close button in the sheet.
Key terminalTabCloseKey(String id) => Key('terminalTabClose:$id');

/// A mobile-browser-style tab counter: the muxer's tab count in a rounded
/// square. Renders nothing for a plain shell or a muxer with no tabs, so it
/// never costs a pixel when there is nothing to switch to.
class TerminalTabCountButton extends StatelessWidget {
  const TerminalTabCountButton({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.onPressed,
    this.color,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onPressed;

  /// The glyph colour; defaults to the palette foreground.
  final Color? color;

  @override
  Widget build(BuildContext context) {
    if (!session.hasTabs) {
      return const SizedBox.shrink();
    }
    final count = session.tabs.length;
    final foreground = color ?? palette.foregroundFor(brightness);
    return Tooltip(
      message: '$count ${count == 1 ? 'tab' : 'tabs'}',
      child: Semantics(
        button: true,
        label: 'Tabs, $count open',
        child: InkResponse(
          key: terminalTabCountButtonKey,
          onTap: onPressed,
          radius: 20,
          child: SizedBox(
            width: 40,
            height: 40,
            child: Center(
              child: Container(
                constraints: const BoxConstraints(minWidth: 20),
                height: 20,
                padding: const EdgeInsets.symmetric(horizontal: 4),
                alignment: Alignment.center,
                decoration: BoxDecoration(
                  borderRadius: BorderRadius.circular(5),
                  border: Border.all(color: foreground, width: 1.6),
                ),
                child: Text(
                  count > 99 ? '99+' : '$count',
                  style: TextStyle(
                    color: foreground,
                    fontSize: 11,
                    height: 1,
                    fontWeight: FontWeight.w800,
                    fontFeatures: const [FontFeature.tabularFigures()],
                  ),
                ),
              ),
            ),
          ),
        ),
      ),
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

/// Opens the tab selector: the attached muxer's tabs as a bottom sheet.
Future<void> showTerminalTabSelector({
  required BuildContext context,
  required TerminalSessionController session,
  required AppPalette palette,
  required Brightness brightness,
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
    ),
  );
}

/// The tab selector's content: tabs only (no panes), grouped under compact
/// workspace headers when the muxer has workspaces (herdr), otherwise a flat
/// list. Tapping a tab selects it and closes the sheet; a tab closes from its
/// trailing button or a swipe; the footer opens a new tab.
class TerminalTabSelectorSheet extends StatelessWidget {
  const TerminalTabSelectorSheet({
    required this.session,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: session,
      builder: (context, _) {
        final tabs = session.tabs;
        final groups = groupTerminalTabs(tabs);
        final grouped = groups.length > 1 || groups.first.workspace.isNotEmpty;
        final maxHeight = MediaQuery.sizeOf(context).height * 0.7;
        return ConstrainedBox(
          key: terminalTabSelectorKey,
          constraints: BoxConstraints(maxHeight: maxHeight),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              Padding(
                padding: const EdgeInsets.fromLTRB(20, 0, 20, 8),
                child: Text(
                  _title(session.muxer, tabs.length),
                  style: TextStyle(
                    color: palette.foregroundFor(brightness),
                    fontSize: 15,
                    fontWeight: FontWeight.w800,
                  ),
                ),
              ),
              Flexible(
                child: tabs.isEmpty
                    ? Padding(
                        padding: const EdgeInsets.all(20),
                        child: Text(
                          'No tabs',
                          style: TextStyle(
                            color: palette.mutedForegroundFor(brightness),
                          ),
                        ),
                      )
                    : ListView(
                        shrinkWrap: true,
                        padding: const EdgeInsets.symmetric(horizontal: 12),
                        children: [
                          for (final group in groups) ...[
                            if (grouped)
                              _WorkspaceHeader(
                                workspace: group.workspace,
                                palette: palette,
                                brightness: brightness,
                              ),
                            for (final tab in group.tabs)
                              _TabRow(
                                tab: tab,
                                palette: palette,
                                brightness: brightness,
                                onSelect: () {
                                  Navigator.of(context).pop();
                                  if (!tab.active) {
                                    unawaited(session.selectTab(tab.id));
                                  }
                                },
                                onClose: () =>
                                    unawaited(session.closeTab(tab.id)),
                              ),
                          ],
                        ],
                      ),
              ),
              Divider(height: 1, color: palette.hairlineFor(brightness)),
              SafeArea(
                top: false,
                child: Padding(
                  padding: const EdgeInsets.symmetric(
                    horizontal: 12,
                    vertical: 6,
                  ),
                  child: Align(
                    alignment: Alignment.centerLeft,
                    child: TextButton.icon(
                      key: terminalTabSelectorNewTabKey,
                      onPressed: () {
                        Navigator.of(context).pop();
                        // A herdr tab is opened in the active tab's workspace.
                        unawaited(
                          session.newTab(
                            workspace: session.activeTab?.workspace,
                          ),
                        );
                      },
                      icon: const Icon(Icons.add_rounded, size: 20),
                      label: const Text('New tab'),
                      style: TextButton.styleFrom(
                        foregroundColor: palette.accentFor(brightness),
                      ),
                    ),
                  ),
                ),
              ),
            ],
          ),
        );
      },
    );
  }

  static String _title(String muxer, int count) {
    final noun = count == 1 ? 'tab' : 'tabs';
    return muxer.isEmpty ? '$count $noun' : '$count $noun · $muxer';
  }
}

/// Tabs sharing one workspace, in first-seen order.
class TerminalTabGroup {
  const TerminalTabGroup(this.workspace, this.tabs);

  final String workspace;
  final List<TerminalTab> tabs;
}

/// Groups [tabs] by workspace, keeping the muxer's order inside each group and
/// the groups in the order their first tab appears. With no workspaces at all
/// the result is one group with an empty workspace — a flat list.
List<TerminalTabGroup> groupTerminalTabs(List<TerminalTab> tabs) {
  final order = <String>[];
  final byWorkspace = <String, List<TerminalTab>>{};
  for (final tab in tabs) {
    final list = byWorkspace.putIfAbsent(tab.workspace, () {
      order.add(tab.workspace);
      return [];
    });
    list.add(tab);
  }
  if (order.isEmpty) {
    return const [TerminalTabGroup('', [])];
  }
  return [
    for (final workspace in order)
      TerminalTabGroup(workspace, byWorkspace[workspace]!),
  ];
}

class _WorkspaceHeader extends StatelessWidget {
  const _WorkspaceHeader({
    required this.workspace,
    required this.palette,
    required this.brightness,
  });

  final String workspace;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.fromLTRB(8, 10, 8, 4),
      child: Text(
        workspace.isEmpty ? 'Other' : workspace,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: TextStyle(
          color: palette.mutedForegroundFor(brightness),
          fontSize: 11,
          fontWeight: FontWeight.w700,
          letterSpacing: 0.4,
        ),
      ),
    );
  }
}

class _TabRow extends StatelessWidget {
  const _TabRow({
    required this.tab,
    required this.palette,
    required this.brightness,
    required this.onSelect,
    required this.onClose,
  });

  final TerminalTab tab;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onSelect;
  final VoidCallback onClose;

  @override
  Widget build(BuildContext context) {
    final accent = palette.accentFor(brightness);
    final foreground = palette.foregroundFor(brightness);
    final title = tab.title.isEmpty ? tab.id : tab.title;
    return Dismissible(
      key: ValueKey('dismiss:${tab.id}'),
      direction: DismissDirection.endToStart,
      onDismissed: (_) => onClose(),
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
              ? accent.withValues(alpha: 0.14)
              : Colors.transparent,
          shape: RoundedRectangleBorder(
            borderRadius: BorderRadius.circular(10),
            side: tab.active
                ? BorderSide(color: accent.withValues(alpha: 0.55))
                : BorderSide.none,
          ),
          clipBehavior: Clip.antiAlias,
          child: InkWell(
            key: terminalTabRowKey(tab.id),
            onTap: onSelect,
            child: SizedBox(
              height: 48,
              child: Row(
                children: [
                  const SizedBox(width: 12),
                  Icon(
                    tab.active
                        ? Icons.radio_button_checked_rounded
                        : Icons.tab_rounded,
                    size: 18,
                    color: tab.active
                        ? accent
                        : palette.mutedForegroundFor(brightness),
                  ),
                  const SizedBox(width: 12),
                  Expanded(
                    child: Text(
                      title,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: TextStyle(
                        color: foreground,
                        fontSize: 14,
                        fontWeight: tab.active
                            ? FontWeight.w700
                            : FontWeight.w500,
                      ),
                    ),
                  ),
                  IconButton(
                    key: terminalTabCloseKey(tab.id),
                    tooltip: 'Close tab',
                    onPressed: onClose,
                    icon: Icon(
                      Icons.close_rounded,
                      size: 18,
                      color: palette.mutedForegroundFor(brightness),
                    ),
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
