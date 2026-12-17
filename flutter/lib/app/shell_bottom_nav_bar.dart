import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// A single destination rendered inside [ShellBottomNavBar].
class ShellBottomNavItem {
  const ShellBottomNavItem({
    this.key,
    required this.icon,
    this.selectedIcon,
    required this.label,
  });

  final Key? key;
  final Widget icon;
  final Widget? selectedIcon;
  final String label;
}

/// Minimal, iOS-inspired custom bottom tab bar for `AppShell`.
///
/// Reads its height, background color, icon theme, and label text style from
/// `Theme.of(context).navigationBarTheme` and draws a 1px top hairline border
/// using `Theme.of(context).colorScheme.outlineVariant`. Pressing a tab gives
/// unified opacity + subtle scale feedback to the icon and label together.
class ShellBottomNavBar extends StatelessWidget {
  const ShellBottomNavBar({
    super.key,
    required this.selectedIndex,
    required this.onSelected,
    required this.items,
  }) : assert(items.length > 0),
       assert(selectedIndex >= 0 && selectedIndex < items.length);

  final int selectedIndex;
  final ValueChanged<int> onSelected;
  final List<ShellBottomNavItem> items;

  static const double _defaultHeight = 60;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    final navTheme = theme.navigationBarTheme;
    final height = navTheme.height ?? _defaultHeight;
    final backgroundColor = navTheme.backgroundColor ?? colorScheme.surface;

    return ColoredBox(
      color: backgroundColor,
      child: DecoratedBox(
        position: DecorationPosition.foreground,
        decoration: BoxDecoration(
          border: Border(top: BorderSide(color: colorScheme.outlineVariant)),
        ),
        child: SafeArea(
          top: false,
          child: MediaQuery.withClampedTextScaling(
            maxScaleFactor: 1.5,
            child: SizedBox(
              height: height,
              child: Row(
                crossAxisAlignment: CrossAxisAlignment.stretch,
                children: [
                  for (var i = 0; i < items.length; i++)
                    Expanded(
                      child: _ShellBottomNavTab(
                        key: items[i].key,
                        item: items[i],
                        selected: i == selectedIndex,
                        onTap: () => onSelected(i),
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

class _ShellBottomNavTab extends StatefulWidget {
  const _ShellBottomNavTab({
    super.key,
    required this.item,
    required this.selected,
    required this.onTap,
  });

  final ShellBottomNavItem item;
  final bool selected;
  final VoidCallback onTap;

  @override
  State<_ShellBottomNavTab> createState() => _ShellBottomNavTabState();
}

class _ShellBottomNavTabState extends State<_ShellBottomNavTab> {
  static const Duration _pressDuration = Duration(milliseconds: 90);
  static const double _pressedOpacity = 0.55;
  static const double _pressedScale = 0.95;

  bool _pressed = false;

  void _setPressed(bool value) {
    if (_pressed == value) return;
    setState(() => _pressed = value);
  }

  void _handleTap() {
    if (!widget.selected) {
      unawaited(HapticFeedback.selectionClick());
    }
    widget.onTap();
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    final navTheme = theme.navigationBarTheme;
    final states = widget.selected
        ? const <WidgetState>{WidgetState.selected}
        : const <WidgetState>{};

    final fallbackColor = widget.selected
        ? colorScheme.primary
        : colorScheme.onSurfaceVariant;
    final iconThemeData =
        navTheme.iconTheme?.resolve(states) ??
        IconThemeData(color: fallbackColor, size: 22);
    final labelStyle =
        navTheme.labelTextStyle?.resolve(states) ??
        theme.textTheme.labelSmall?.copyWith(color: fallbackColor);
    final iconWidget = widget.selected
        ? (widget.item.selectedIcon ?? widget.item.icon)
        : widget.item.icon;

    return Semantics(
      container: true,
      button: true,
      selected: widget.selected,
      child: FocusableActionDetector(
        mouseCursor: SystemMouseCursors.click,
        actions: <Type, Action<Intent>>{
          ActivateIntent: CallbackAction<ActivateIntent>(
            onInvoke: (_) {
              _handleTap();
              return null;
            },
          ),
        },
        child: GestureDetector(
          behavior: HitTestBehavior.opaque,
          onTapDown: (_) => _setPressed(true),
          onTapUp: (_) => _setPressed(false),
          onTapCancel: () => _setPressed(false),
          onTap: _handleTap,
          child: Center(
            child: AnimatedOpacity(
              opacity: _pressed ? _pressedOpacity : 1.0,
              duration: _pressDuration,
              curve: Curves.easeOut,
              child: AnimatedScale(
                scale: _pressed ? _pressedScale : 1.0,
                duration: _pressDuration,
                curve: Curves.easeOut,
                child: Padding(
                  padding: const EdgeInsets.symmetric(horizontal: 4),
                  child: Column(
                    mainAxisAlignment: MainAxisAlignment.center,
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      IconTheme(data: iconThemeData, child: iconWidget),
                      const SizedBox(height: 3),
                      Text(
                        widget.item.label,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: labelStyle,
                      ),
                    ],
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
