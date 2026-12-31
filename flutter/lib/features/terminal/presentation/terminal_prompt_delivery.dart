import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:vt/vt.dart' show TerminalMode, VtKey;

/// Delay between writing a prompt line and delivering the trailing Enter key
/// so Ink/readline TUIs (e.g. Claude Code) classify Enter as a submit keypress
/// rather than a pasted newline.
const Duration terminalDelayedEnterDuration = Duration(milliseconds: 120);

/// Sends [line] to [session], then delivers [VtKey.enter] as a separate write
/// after [delay] and triggers [TerminalSessionController.notifyBlockedReplySent].
///
/// When [bracketedMultiline] is true (the default) and [line] contains a
/// newline (`\n` or `\r`), routes through [TerminalSessionController.paste]
/// whenever the terminal has DEC Mode 2004 (bracketed paste) enabled so shells
/// and TUIs receive `\x1b[200~...\x1b[201~` framing instead of executing each
/// line separately. When Mode 2004 is off, falls back to
/// [TerminalSessionController.sendText] so `\n` bytes are preserved verbatim
/// rather than rewritten to `\r` by unbracketed PTY paste encoding.
///
/// Returns the scheduled [Timer] so callers that handle rapid back-to-back
/// compose sends can cancel or flush a pending Enter before the next write.
Timer sendTerminalLineWithDelayedEnter(
  TerminalSessionController session,
  String line, {
  bool bracketedMultiline = true,
  Duration delay = terminalDelayedEnterDuration,
  bool Function()? shouldSubmitEnter,
  VoidCallback? onEnterTimerFired,
}) {
  final hasNewline = line.contains('\n') || line.contains('\r');
  final useBracketedPaste =
      bracketedMultiline &&
      hasNewline &&
      !session.terminal.isDisposed &&
      session.terminal.isModeEnabled(TerminalMode.bracketedPaste);
  if (useBracketedPaste) {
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
