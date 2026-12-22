import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';

/// Visual and terminal-surface configuration for [TerminalPane].
@immutable
class TerminalPaneStyle {
  const TerminalPaneStyle({
    required this.palette,
    required this.brightness,
    required this.fontFamily,
    required this.fontSize,
    required this.onFontSizeChanged,
    required this.terminalMouseInput,
    this.autoResize = true,
  });

  final AppPalette palette;
  final Brightness brightness;
  final String fontFamily;
  final double fontSize;
  final ValueChanged<double> onFontSizeChanged;
  final bool terminalMouseInput;
  final bool autoResize;
}

/// Input, focus, scroll, and keyboard-bar state for [TerminalPane].
@immutable
class TerminalPaneInput {
  const TerminalPaneInput({
    required this.keyboardRows,
    required this.focusNode,
    required this.scrollController,
    required this.scrollToBottomSignal,
    required this.onScrollToBottom,
    required this.composeController,
    this.composeFocusNode,
    required this.inputLineActive,
    required this.keyboardUp,
    this.showKeyboardBar = true,
    this.keyboardInset = 0,
    this.hasRecentScreenshot = false,
    this.queuedCommentCount = 0,
    this.showComposeUpload = false,
  });

  final List<TerminalKeyboardRow> keyboardRows;
  final FocusNode focusNode;
  final ScrollController scrollController;
  final ValueListenable<int> scrollToBottomSignal;
  final VoidCallback onScrollToBottom;
  final TextEditingController composeController;
  final FocusNode? composeFocusNode;
  final bool inputLineActive;
  final bool keyboardUp;
  final bool showKeyboardBar;
  final double keyboardInset;
  final bool hasRecentScreenshot;
  final int queuedCommentCount;

  /// Whether the Input line trailing upload menu is shown (iPad/wide embedded
  /// workspace only; compact phone Input lines keep their original layout).
  final bool showComposeUpload;
}

/// User-interaction callbacks wired from [TerminalPane] back to its host page.
@immutable
class TerminalPaneCallbacks {
  const TerminalPaneCallbacks({
    required this.onTapTerminal,
    required this.onTapUrl,
    required this.onTapFilePath,
    required this.onComposeSend,
    required this.onComposeInsert,
    required this.onOpenTabs,
    required this.onDismissKeyboard,
    this.onDismissBlockedKeypad,
    this.onShowBlockedKeyboard,
    required this.onUpload,
    this.onClaimPlainTextFilePath,
    this.onInvalidateTapResolution,
    this.onUploadLongPress,
    this.onComposeImageInserted,
    this.onComposeLargeTextPasted,
    this.onCommentSelection,
    this.onOpenComments,
  });

  final VoidCallback onTapTerminal;
  final ValueChanged<String>? onTapUrl;
  final ValueChanged<TerminalFilePathTarget> onTapFilePath;
  final Future<PlainTextFilePathClaim> Function(TerminalFilePathTarget target)?
  onClaimPlainTextFilePath;
  final VoidCallback? onInvalidateTapResolution;
  final ValueChanged<String> onComposeSend;
  final ValueChanged<String> onComposeInsert;
  final VoidCallback onOpenTabs;
  final VoidCallback onDismissKeyboard;
  final VoidCallback? onDismissBlockedKeypad;
  final VoidCallback? onShowBlockedKeyboard;
  final VoidCallback onUpload;
  final VoidCallback? onUploadLongPress;
  final TerminalComposeImageInsertedCallback? onComposeImageInserted;
  final ValueChanged<String>? onComposeLargeTextPasted;
  final ValueChanged<String>? onCommentSelection;
  final VoidCallback? onOpenComments;
}

/// State and callbacks for the floating "Next blocked" pill inside
/// [TerminalPane].
@immutable
class TerminalPaneNextBlocked {
  const TerminalPaneNextBlocked({
    this.targets = const <BlockedAgentTarget>[],
    this.showPill = false,
    this.onSelectTarget,
    this.onDismissPill,
  });

  final List<BlockedAgentTarget> targets;
  final bool showPill;
  final ValueChanged<BlockedAgentTarget>? onSelectTarget;
  final VoidCallback? onDismissPill;
}

/// State and callbacks for the edge-docked floating windows inside
/// [TerminalPane].
@immutable
class TerminalPaneFloatingDock {
  const TerminalPaneFloatingDock({
    this.items = const <TerminalFloatingItem>[],
    this.edge = TerminalFloatingDockEdge.right,
    this.verticalFraction = 0.38,
    this.tucked = true,
    this.onPositionChanged,
    this.onTuckedChanged,
    this.onRestoreItem,
    this.onOpenSwitcher,
    this.onDismissItem,
    this.onDismissItems,
  });

  final List<TerminalFloatingItem> items;
  final TerminalFloatingDockEdge edge;
  final double verticalFraction;
  final bool tucked;
  final void Function(TerminalFloatingDockEdge edge, double verticalFraction)?
  onPositionChanged;
  final ValueChanged<bool>? onTuckedChanged;
  final ValueChanged<TerminalFloatingItem>? onRestoreItem;
  final VoidCallback? onOpenSwitcher;
  final ValueChanged<TerminalFloatingItem>? onDismissItem;
  final VoidCallback? onDismissItems;
}
