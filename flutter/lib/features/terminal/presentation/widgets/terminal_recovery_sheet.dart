import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/adaptive_modal_sheet.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

/// The unified recovery bottom sheet.
const terminalRecoverySheetKey = Key('terminalRecoverySheet');

/// The live diagnostics block shown in [TerminalRecoveryMode.linkResuming].
const terminalRecoveryDiagnosticsKey = Key('terminalRecoveryDiagnostics');

/// The Copy button inside the diagnostics block.
const terminalRecoveryCopyKey = Key('terminalRecoveryCopy');

/// The primary Reconnect action button in the recovery sheet.
const terminalRecoveryReconnectKey = Key('terminalRecoveryReconnect');

/// Which recovery situation the unified bottom sheet is explaining.
enum TerminalRecoveryMode {
  /// The resume transport link is detached and redialing while the SSH session
  /// stays alive.
  linkResuming,

  /// The live shell is up, but the `tunn.ctrl:0` control channel is degraded.
  ctrlDegraded,
}

/// Opens the unified terminal recovery bottom sheet for [mode].
Future<void> showTerminalRecoverySheet({
  required BuildContext context,
  required TerminalSessionController session,
  required TerminalRecoveryMode mode,
  required AppPalette palette,
  required Brightness brightness,
}) {
  return showTunnAdaptiveSheet<void>(
    context: context,
    showDragHandle: true,
    backgroundColor: palette.panelFor(brightness),
    builder: (context) => TerminalRecoverySheet(
      session: session,
      mode: mode,
      palette: palette,
      brightness: brightness,
    ),
  );
}

/// Unified bottom sheet for live-session recovery states: transport link
/// resuming (with live diagnostics + copy) and degraded control channel.
class TerminalRecoverySheet extends StatefulWidget {
  const TerminalRecoverySheet({
    required this.session,
    required this.mode,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final TerminalSessionController session;
  final TerminalRecoveryMode mode;
  final AppPalette palette;
  final Brightness brightness;

  @override
  State<TerminalRecoverySheet> createState() => _TerminalRecoverySheetState();
}

class _TerminalRecoverySheetState extends State<TerminalRecoverySheet> {
  bool _copied = false;
  bool _dismissed = false;
  Timer? _copiedTimer;

  @override
  void initState() {
    super.initState();
    widget.session.addListener(_handleSessionChanged);
  }

  @override
  void didUpdateWidget(TerminalRecoverySheet oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.session != widget.session) {
      oldWidget.session.removeListener(_handleSessionChanged);
      widget.session.addListener(_handleSessionChanged);
    }
  }

  @override
  void dispose() {
    widget.session.removeListener(_handleSessionChanged);
    _copiedTimer?.cancel();
    super.dispose();
  }

  TerminalRecoveryMode get _effectiveMode {
    if (widget.session.tunnelRoute?.linkDown ?? false) {
      return TerminalRecoveryMode.linkResuming;
    }
    return widget.mode;
  }

  void _handleSessionChanged() {
    if (_dismissed || !mounted) {
      return;
    }
    final session = widget.session;
    final disconnected = !session.isConnected;
    final linkDown = session.tunnelRoute?.linkDown ?? false;
    final recovered = switch (widget.mode) {
      TerminalRecoveryMode.linkResuming => !linkDown,
      TerminalRecoveryMode.ctrlDegraded =>
        !linkDown && !(session.isCtrlDegraded || session.isUsingSnapshotTabs),
    };
    if (!disconnected && !recovered) {
      return;
    }
    final route = ModalRoute.of(context);
    if (route == null || !route.isCurrent) {
      return;
    }
    _dismissed = true;
    Navigator.of(context).pop();
  }

  String _diagnosticLine() {
    final session = widget.session;
    final parts = <String>[];
    final host = session.host.name.trim();
    if (host.isNotEmpty) {
      parts.add('host=$host');
    }
    final route = session.tunnelRoute?.kind.trim();
    if (route != null && route.isNotEmpty) {
      parts.add('route=$route');
    }
    final info = session.tunnelRoute?.reconnect;
    if (info != null) {
      parts.add(info.summary);
    } else {
      parts.add('status=resuming');
    }
    return parts.join(' ');
  }

  Future<void> _copyDiagnostics() async {
    await Clipboard.setData(ClipboardData(text: _diagnosticLine()));
    if (!mounted) {
      return;
    }
    setState(() => _copied = true);
    _copiedTimer?.cancel();
    _copiedTimer = Timer(const Duration(seconds: 2), () {
      if (mounted) {
        setState(() => _copied = false);
      }
    });
  }

  void _handleReconnect() {
    if (_dismissed || !mounted) {
      return;
    }
    final route = ModalRoute.of(context);
    if (route == null || !route.isCurrent) {
      return;
    }
    _dismissed = true;
    Navigator.of(context).pop();
    unawaited(widget.session.reconnect());
  }

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final warning = palette.warningFor(brightness);

    return SafeArea(
      top: false,
      child: ListenableBuilder(
        listenable: widget.session,
        builder: (context, _) {
          final mode = _effectiveMode;
          final (title, subtitle) = switch (mode) {
            TerminalRecoveryMode.linkResuming => (
              'Resuming…',
              'The shell keeps running; keystrokes are delivered when the link returns.',
            ),
            TerminalRecoveryMode.ctrlDegraded => (
              'Control channel unavailable',
              'The terminal is still live, but tab and status sync is retrying.',
            ),
          };
          final info = widget.session.tunnelRoute?.reconnect;
          return Padding(
            key: terminalRecoverySheetKey,
            padding: const EdgeInsets.fromLTRB(20, 0, 20, 20),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                Row(
                  children: [
                    Icon(
                      mode == TerminalRecoveryMode.linkResuming
                          ? Icons.sync_rounded
                          : Icons.sync_problem_rounded,
                      size: 18,
                      color: warning,
                    ),
                    const SizedBox(width: 10),
                    Expanded(
                      child: Text(
                        title,
                        style: TextStyle(
                          color: fg,
                          fontSize: 16,
                          fontWeight: FontWeight.w800,
                        ),
                      ),
                    ),
                  ],
                ),
                const SizedBox(height: 8),
                Text(
                  subtitle,
                  style: TextStyle(
                    color: muted,
                    fontSize: 13,
                    height: 1.35,
                  ),
                ),
                if (mode == TerminalRecoveryMode.linkResuming) ...[
                  const SizedBox(height: 14),
                  Container(
                    key: terminalRecoveryDiagnosticsKey,
                    padding: const EdgeInsets.fromLTRB(12, 10, 8, 10),
                    decoration: BoxDecoration(
                      color: palette.panelElevatedFor(brightness),
                      borderRadius: BorderRadius.circular(10),
                      border: Border.all(
                        color: palette.borderFor(brightness),
                      ),
                    ),
                    child: Row(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        Expanded(
                          child: Column(
                            crossAxisAlignment: CrossAxisAlignment.start,
                            mainAxisSize: MainAxisSize.min,
                            children: [
                              Text(
                                info != null
                                    ? 'Phase: ${info.phase} · Attempt #${info.attempt}'
                                    : 'Waiting for resume status…',
                                style: TextStyle(
                                  color: fg,
                                  fontSize: 12,
                                  fontWeight: FontWeight.w600,
                                ),
                              ),
                              if (info?.lastError != null &&
                                  info!.lastError!.trim().isNotEmpty) ...[
                                const SizedBox(height: 4),
                                Text(
                                  info.lastError!,
                                  style: TextStyle(
                                    color: muted,
                                    fontSize: 11.5,
                                    height: 1.3,
                                  ),
                                  maxLines: 3,
                                  overflow: TextOverflow.ellipsis,
                                ),
                              ],
                            ],
                          ),
                        ),
                        const SizedBox(width: 8),
                        TextButton.icon(
                          key: terminalRecoveryCopyKey,
                          onPressed: () => unawaited(_copyDiagnostics()),
                          icon: Icon(
                            _copied ? Icons.check_rounded : Icons.copy_rounded,
                            size: 14,
                          ),
                          label: Text(
                            _copied ? 'Copied' : 'Copy',
                            style: const TextStyle(fontSize: 12),
                          ),
                          style: TextButton.styleFrom(
                            foregroundColor: muted,
                            padding: const EdgeInsets.symmetric(
                              horizontal: 8,
                              vertical: 4,
                            ),
                            minimumSize: Size.zero,
                            tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                          ),
                        ),
                      ],
                    ),
                  ),
                ],
                const SizedBox(height: 16),
                FilledButton(
                  key: terminalRecoveryReconnectKey,
                  onPressed: _handleReconnect,
                  child: const Text('Reconnect'),
                ),
              ],
            ),
          );
        },
      ),
    );
  }
}
