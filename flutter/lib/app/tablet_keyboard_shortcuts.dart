import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';

/// Wraps the tablet shell with the iPad hardware-keyboard shortcuts
/// (`CallbackShortcuts`) and a focus node the shell can reclaim while the
/// sidebar overlay is open.
class TabletKeyboardShortcuts extends StatefulWidget {
  const TabletKeyboardShortcuts({
    required this.child,
    required this.themeController,
    required this.hasActiveSession,
    required this.onOpenAppearance,
    required this.onOpenQuickSwitcher,
    required this.onRefreshRoom,
    required this.onNewTab,
    required this.onCloseTab,
    required this.onSelectTabIndex,
    required this.onToggleSidebar,
    this.onEscape,
    this.focusNode,
    super.key,
  });

  final Widget child;
  final ThemeController themeController;
  final bool hasActiveSession;
  final VoidCallback onOpenAppearance;
  final VoidCallback onOpenQuickSwitcher;
  final VoidCallback onRefreshRoom;
  final VoidCallback onNewTab;
  final VoidCallback onCloseTab;
  final ValueChanged<int> onSelectTabIndex;
  final VoidCallback onToggleSidebar;

  /// Optional Escape binding used to close the tablet sidebar overlay.
  final VoidCallback? onEscape;

  /// Focus node owned by the shell for the tablet hardware-shortcut layer so
  /// it can reclaim focus while the sidebar overlay is open.
  final FocusNode? focusNode;

  @override
  State<TabletKeyboardShortcuts> createState() =>
      _TabletKeyboardShortcutsState();
}

class _TabletKeyboardShortcutsState extends State<TabletKeyboardShortcuts> {
  static const List<LogicalKeyboardKey> _digitKeys = <LogicalKeyboardKey>[
    LogicalKeyboardKey.digit1,
    LogicalKeyboardKey.digit2,
    LogicalKeyboardKey.digit3,
    LogicalKeyboardKey.digit4,
    LogicalKeyboardKey.digit5,
    LogicalKeyboardKey.digit6,
    LogicalKeyboardKey.digit7,
    LogicalKeyboardKey.digit8,
    LogicalKeyboardKey.digit9,
  ];

  void _toggleInputLine() {
    unawaited(
      widget.themeController.setTerminalInputLineMode(
        !widget.themeController.terminalInputLineMode,
      ),
    );
  }

  Map<ShortcutActivator, VoidCallback> _buildBindings() {
    SingleActivator primary(LogicalKeyboardKey key, {bool shift = false}) =>
        SingleActivator(key, meta: true, shift: shift);

    return <ShortcutActivator, VoidCallback>{
      primary(LogicalKeyboardKey.comma): widget.onOpenAppearance,
      primary(LogicalKeyboardKey.keyK): widget.onOpenQuickSwitcher,
      primary(LogicalKeyboardKey.keyR): widget.onRefreshRoom,
      primary(LogicalKeyboardKey.backslash): widget.onToggleSidebar,
      primary(LogicalKeyboardKey.keyT): () {
        if (widget.hasActiveSession) {
          widget.onNewTab();
        }
      },
      primary(LogicalKeyboardKey.keyW): () {
        if (widget.hasActiveSession) {
          widget.onCloseTab();
        }
      },
      primary(LogicalKeyboardKey.enter, shift: true): _toggleInputLine,
      for (var i = 0; i < _digitKeys.length; i++)
        primary(_digitKeys[i]): () {
          if (widget.hasActiveSession) {
            widget.onSelectTabIndex(i);
          }
        },
      if (widget.onEscape != null)
        const SingleActivator(LogicalKeyboardKey.escape): widget.onEscape!,
    };
  }

  @override
  Widget build(BuildContext context) {
    return CallbackShortcuts(
      bindings: _buildBindings(),
      child: Focus(
        focusNode: widget.focusNode,
        autofocus: true,
        debugLabel: 'TabletShellFocus',
        child: widget.child,
      ),
    );
  }
}
