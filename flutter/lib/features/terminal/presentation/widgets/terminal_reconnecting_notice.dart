import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// A non-destructive banner shown over the terminal while the embedded dial
/// bridge reports its resume link detached and redialing.
///
/// The bridge holds the SSH session inside its resume engine, so a dropped
/// transport does not end anything: the shell keeps running, the keystrokes
/// typed now are buffered and delivered when the link returns, and the engine
/// reattaches on its own. That is why this is deliberately NOT
/// [TerminalDisconnectedOverlay] — that one's copy promises a fresh shell, which
/// is false here, and its full-bleed scrim would cover the compose input the
/// user can still type into.
class TerminalReconnectingNotice extends StatefulWidget {
  const TerminalReconnectingNotice({
    required this.palette,
    required this.brightness,
    this.reconnectInfo,
    this.hostName,
    this.routeKind,
    this.onReconnect,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final TunnelReconnectInfo? reconnectInfo;
  final String? hostName;
  final String? routeKind;
  final VoidCallback? onReconnect;

  @override
  State<TerminalReconnectingNotice> createState() =>
      _TerminalReconnectingNoticeState();
}

class _TerminalReconnectingNoticeState
    extends State<TerminalReconnectingNotice> {
  bool _expanded = false;
  bool _copied = false;
  Timer? _copiedTimer;

  @override
  void dispose() {
    _copiedTimer?.cancel();
    super.dispose();
  }

  String _diagnosticLine() {
    final parts = <String>[];
    final host = widget.hostName?.trim();
    if (host != null && host.isNotEmpty) {
      parts.add('host=$host');
    }
    final route = widget.routeKind?.trim();
    if (route != null && route.isNotEmpty) {
      parts.add('route=$route');
    }
    final info = widget.reconnectInfo;
    if (info != null) {
      parts.add(info.summary);
    } else {
      parts.add('status=reconnecting');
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

  @override
  Widget build(BuildContext context) {
    final accent = widget.palette.accentFor(widget.brightness);
    final fg = widget.palette.foregroundFor(widget.brightness);
    final muted = widget.palette.mutedForegroundFor(widget.brightness);
    final info = widget.reconnectInfo;

    return Container(
      margin: const EdgeInsets.fromLTRB(10, 10, 10, 0),
      decoration: BoxDecoration(
        color: widget.palette.panelFor(widget.brightness).withValues(alpha: 0.94),
        borderRadius: BorderRadius.circular(10),
        border: Border.all(color: accent.withValues(alpha: 0.35)),
      ),
      child: Material(
        type: MaterialType.transparency,
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Row(
              children: [
                Expanded(
                  child: InkWell(
                    key: const ValueKey('reconnecting_notice_toggle'),
                    borderRadius: BorderRadius.circular(10),
                    onTap: () => setState(() => _expanded = !_expanded),
                    child: Padding(
                      padding: const EdgeInsets.symmetric(
                        horizontal: 12,
                        vertical: 8,
                      ),
                      child: Row(
                        children: [
                          SizedBox(
                            width: 14,
                            height: 14,
                            child: CircularProgressIndicator(
                              strokeWidth: 2,
                              color: accent,
                            ),
                          ),
                          const SizedBox(width: 10),
                          Expanded(
                            child: Column(
                              crossAxisAlignment: CrossAxisAlignment.start,
                              mainAxisSize: MainAxisSize.min,
                              children: [
                                Row(
                                  children: [
                                    Text(
                                      'Reconnecting…',
                                      style: TextStyle(
                                        color: fg,
                                        fontSize: 12.5,
                                        fontWeight: FontWeight.w700,
                                      ),
                                    ),
                                    const SizedBox(width: 4),
                                    Icon(
                                      _expanded
                                          ? Icons.expand_less
                                          : Icons.expand_more,
                                      size: 14,
                                      color: muted,
                                    ),
                                  ],
                                ),
                                const SizedBox(height: 2),
                                Text(
                                  'The shell keeps running; keystrokes are '
                                  'delivered when the link returns.',
                                  style: TextStyle(
                                    color: muted,
                                    fontSize: 11.5,
                                    height: 1.25,
                                  ),
                                ),
                              ],
                            ),
                          ),
                        ],
                      ),
                    ),
                  ),
                ),
                if (widget.onReconnect != null)
                  Padding(
                    padding: const EdgeInsets.only(right: 8),
                    child: TextButton(
                      key: const ValueKey('reconnecting_notice_reconnect'),
                      onPressed: widget.onReconnect,
                      style: TextButton.styleFrom(
                        foregroundColor: accent,
                        padding: const EdgeInsets.symmetric(
                          horizontal: 10,
                          vertical: 6,
                        ),
                        minimumSize: Size.zero,
                        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                      ),
                      child: const Text(
                        'Reconnect',
                        style: TextStyle(
                          fontSize: 12,
                          fontWeight: FontWeight.w600,
                        ),
                      ),
                    ),
                  ),
              ],
            ),
            if (_expanded)
              Container(
                key: const ValueKey('reconnecting_notice_details'),
                padding: const EdgeInsets.fromLTRB(12, 6, 8, 8),
                decoration: BoxDecoration(
                  border: Border(
                    top: BorderSide(
                      color: widget.palette
                          .borderFor(widget.brightness)
                          .withValues(alpha: 0.6),
                    ),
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
                                ? 'Phase: ${info.phase}  ·  Attempt #${info.attempt}'
                                : 'Waiting for reconnect status…',
                            style: TextStyle(
                              color: fg,
                              fontSize: 11.5,
                              fontWeight: FontWeight.w600,
                            ),
                          ),
                          if (info?.lastError != null &&
                              info!.lastError!.trim().isNotEmpty) ...[
                            const SizedBox(height: 2),
                            Text(
                              info.lastError!,
                              style: TextStyle(
                                color: muted,
                                fontSize: 11,
                                height: 1.25,
                              ),
                              maxLines: 3,
                              overflow: TextOverflow.ellipsis,
                            ),
                          ],
                        ],
                      ),
                    ),
                    const SizedBox(width: 6),
                    TextButton.icon(
                      key: const ValueKey('reconnecting_notice_copy'),
                      onPressed: () => unawaited(_copyDiagnostics()),
                      icon: Icon(
                        _copied ? Icons.check : Icons.copy,
                        size: 13,
                      ),
                      label: Text(
                        _copied ? 'Copied' : 'Copy',
                        style: const TextStyle(fontSize: 11.5),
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
        ),
      ),
    );
  }
}
