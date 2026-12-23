import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';

/// Below this width (or below [kShellCompactMaxHeight]) the shell renders the
/// mobile bottom-navigation layout.
const double kShellCompactMaxWidth = 600.0;
const double kShellCompactMaxHeight = 480.0;

/// At or above this width an iPad portrait/docked window keeps the sidebar
/// permanently inline; between 600 and 1023 it becomes a left-side overlay
/// once a terminal is visible.
const double kShellTabletDockedMinWidth = 1024.0;

/// Adaptive shell layout category derived from the available window size on
/// iPad.
enum ShellLayoutClass {
  /// Phone-style bottom navigation + pushed terminal route.
  compact,

  /// iPad narrow/portrait window (600–1023 wide): sidebar is inline when no
  /// terminal is open and an overlay while a terminal is visible.
  tabletOverlay,

  /// iPad wide window (>=1024 wide): persistent collapsible sidebar, embedded
  /// terminal.
  tabletDocked,
}

extension ShellLayoutClassDetails on ShellLayoutClass {
  bool get isCompact => this == ShellLayoutClass.compact;

  bool get isTablet =>
      this == ShellLayoutClass.tabletOverlay ||
      this == ShellLayoutClass.tabletDocked;

  /// Whether the active terminal is embedded in the shell workspace rather
  /// than pushed as a mobile route.
  bool get embedsTerminal => !isCompact;

  /// Whether modals should use the floating dialog / right-drawer form.
  bool get usesFloatingModals => !isCompact;
}

/// Whether [window] is large enough for the iPad tablet shell on [platform].
/// This gates the iPad tablet layout and iPad-only controls; only tablet
/// windows honor the virtual keyboard bar preference (compact phone and iPad
/// Slide Over layouts always keep it).
bool isTabletShellWindow(Size window, TargetPlatform platform) {
  return platform == TargetPlatform.iOS &&
      window.width >= kShellCompactMaxWidth &&
      window.height >= kShellCompactMaxHeight;
}

/// Resolves the layout class. The tablet shell is currently iOS-only;
/// everything else keeps the mobile bottom-navigation layout.
ShellLayoutClass resolveShellLayoutClass(
  Size window,
  TargetPlatform platform,
) {
  if (!isTabletShellWindow(window, platform)) {
    return ShellLayoutClass.compact;
  }
  return window.width >= kShellTabletDockedMinWidth
      ? ShellLayoutClass.tabletDocked
      : ShellLayoutClass.tabletOverlay;
}

ShellLayoutClass shellLayoutClassOf(BuildContext context) {
  return resolveShellLayoutClass(
    MediaQuery.sizeOf(context),
    defaultTargetPlatform,
  );
}
