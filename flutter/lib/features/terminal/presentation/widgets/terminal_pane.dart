import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_ctrl_degraded_notice.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_reconnecting_notice.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';

/// The live terminal pane: surface with connection/switching overlays,
/// optional compose input line, and bottom keyboard bar.
class TerminalPane extends StatelessWidget {
  const TerminalPane({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.fontFamily,
    required this.fontSize,
    required this.onFontSizeChanged,
    required this.terminalMouseInput,
    required this.keyboardRows,
    required this.focusNode,
    required this.scrollController,
    required this.scrollToBottomSignal,
    required this.composeController,
    required this.inputLineActive,
    required this.keyboardUp,
    required this.onTapTerminal,
    required this.onTapUrl,
    required this.onTapFilePath,
    required this.onComposeSend,
    required this.onComposeInsert,
    required this.onOpenTabs,
    required this.onDismissKeyboard,
    required this.onUpload,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;
  final String fontFamily;
  final double fontSize;
  final ValueChanged<double> onFontSizeChanged;
  final bool terminalMouseInput;
  final List<TerminalKeyboardRow> keyboardRows;
  final FocusNode focusNode;
  final ScrollController scrollController;
  final ValueListenable<int> scrollToBottomSignal;
  final TextEditingController composeController;
  final bool inputLineActive;
  final bool keyboardUp;
  final VoidCallback onTapTerminal;
  final ValueChanged<String>? onTapUrl;
  final ValueChanged<TerminalFilePathTarget> onTapFilePath;
  final ValueChanged<String> onComposeSend;
  final ValueChanged<String> onComposeInsert;
  final VoidCallback onOpenTabs;
  final VoidCallback onDismissKeyboard;
  final VoidCallback onUpload;

  @override
  Widget build(BuildContext context) {
    return Column(
      children: [
        Expanded(
          child: Stack(
            children: [
              Container(
                color: palette.terminalBackgroundFor(brightness),
                // One terminal page = one node. Only the active session
                // is mounted; the VT buffer lives on the session's
                // Terminal, so re-attaching repaints the scrollback.
                child: TerminalSurface(
                  key: ValueKey(session.host.id),
                  session: session,
                  palette: palette,
                  brightness: brightness,
                  fontFamily: fontFamily,
                  fontSize: fontSize,
                  onFontSizeChanged: onFontSizeChanged,
                  terminalMouseInput: terminalMouseInput,
                  focusNode: focusNode,
                  scrollController: scrollController,
                  scrollToBottomSignal: scrollToBottomSignal,
                  readOnly: inputLineActive,
                  onTapTerminal: onTapTerminal,
                  onTapUrl: onTapUrl,
                  onTapFilePath: onTapFilePath,
                ),
              ),
              switch (resolveTerminalOverlayState(session)) {
                TerminalOverlayLive() => const SizedBox.shrink(),
                TerminalOverlaySwitching(
                  :final tabTitle,
                  :final blocker,
                  :final previewSnippet,
                  :final previewTimestamp,
                  :final previewAlertState,
                ) =>
                  Positioned.fill(
                    child: TerminalSwitchingOverlay(
                      palette: palette,
                      brightness: brightness,
                      tabTitle: tabTitle,
                      blocker: blocker,
                      previewSnippet: previewSnippet,
                      previewTimestamp: previewTimestamp,
                      previewAlertState: previewAlertState,
                    ),
                  ),
                // The resume link is detached but the session is intact: a
                // compact banner, not a takeover — the engine is redialing,
                // the shell keeps running, and the compose input below stays
                // usable (buffered keystrokes replay on reattach). Wrapped in
                // TunnTransientBanner so it yields automatically while a modal
                // sheet covers the terminal.
                TerminalOverlayReconnectingBanner() => Positioned(
                  top: 0,
                  left: 0,
                  right: 0,
                  child: TunnTransientBanner(
                    child: TerminalReconnectingNotice(
                      palette: palette,
                      brightness: brightness,
                      reconnectInfo: session.tunnelRoute?.reconnect,
                      hostName: session.host.name,
                      routeKind: session.tunnelRoute?.kind,
                      onReconnect: () => unawaited(session.reconnect()),
                    ),
                  ),
                ),
                TerminalOverlayCtrlDegradedBanner(:final usingSnapshotTabs) =>
                  Positioned(
                    top: 0,
                    left: 0,
                    right: 0,
                    child: TunnTransientBanner(
                      child: IgnorePointer(
                        child: TerminalCtrlDegradedNotice(
                          palette: palette,
                          brightness: brightness,
                          usingSnapshotTabs: usingSnapshotTabs,
                        ),
                      ),
                    ),
                  ),
                TerminalOverlayDisconnected(
                  :final isReconnecting,
                  :final failed,
                ) =>
                  Positioned.fill(
                    child: TerminalDisconnectedOverlay(
                      isReconnecting: isReconnecting,
                      failed: failed,
                      palette: palette,
                      brightness: brightness,
                      onReconnect: () => unawaited(session.reconnect()),
                    ),
                  ),
              },
            ],
          ),
        ),
        if (inputLineActive)
          TerminalComposeInputBar(
            palette: palette,
            brightness: brightness,
            controller: composeController,
            onSend: onComposeSend,
            onInsert: onComposeInsert,
            modifiersArmed: () => session.keyboard.ctrl || session.keyboard.alt,
            onModifierChord: session.sendModifierChord,
          ),
        TerminalKeyboardBar(
          controller: session,
          focusNode: focusNode,
          palette: palette,
          brightness: brightness,
          rows: keyboardRows,
          inputLineActive: inputLineActive,
          keyboardUp: keyboardUp,
          onOpenTabs: onOpenTabs,
          onDismissKeyboard: onDismissKeyboard,
          onUpload: onUpload,
        ),
      ],
    );
  }
}
