import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:vt/vt.dart' show VtKey;

/// Delay between writing a prompt line and delivering the trailing Enter key
/// so Ink/readline TUIs (e.g. Claude Code) classify Enter as a submit keypress
/// rather than a pasted newline.
const Duration terminalDelayedEnterDuration = Duration(milliseconds: 120);

/// Sends [line] to [session], then delivers [VtKey.enter] as a separate write
/// after [delay] and triggers [TerminalSessionController.notifyBlockedReplySent].
///
/// Returns the scheduled [Timer] so callers that handle rapid back-to-back
/// compose sends can cancel or flush a pending Enter before the next write.
Timer sendTerminalLineWithDelayedEnter(
  TerminalSessionController session,
  String line, {
  bool bracketedMultiline = false,
  Duration delay = terminalDelayedEnterDuration,
  bool Function()? shouldSubmitEnter,
  VoidCallback? onEnterTimerFired,
}) {
  if (bracketedMultiline && (line.contains('\n') || line.contains('\r'))) {
    session.paste(line);
  } else {
    session.sendText(line);
  }
  return Timer(delay, () {
    onEnterTimerFired?.call();
    if (shouldSubmitEnter != null && !shouldSubmitEnter()) {
      return;
    }
    if (!session.isConnected) {
      return;
    }
    session.sendKey(VtKey.enter);
    session.notifyBlockedReplySent();
  });
}
