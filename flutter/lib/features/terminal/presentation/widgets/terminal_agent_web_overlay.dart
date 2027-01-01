import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page_deps.dart';

/// Below-header chromeless container for a terminal tab's paired
/// `tunn-sh-chat` mobile embed WebView.
///
/// Docked strictly below `TerminalHeader` so the header owns Back, tab swipe,
/// live route/meta status, 1-tap Terminal/Chat toggle (long-press to reload),
/// and Files with zero floating chrome over the chat viewport.
class TerminalAgentWebOverlay extends StatelessWidget {
  const TerminalAgentWebOverlay({
    required this.request,
    required this.palette,
    required this.brightness,
    required this.onReturnToTerminal,
    this.webViewBuilder,
    super.key,
  });

  static const Key overlayKey = Key('terminal_agent_web_overlay');

  final TerminalAgentWebViewRequest request;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onReturnToTerminal;
  final TerminalAgentWebViewBuilder? webViewBuilder;

  @override
  Widget build(BuildContext context) {
    return ColoredBox(
      key: TerminalAgentWebOverlay.overlayKey,
      color: palette.canvasFor(brightness),
      child:
          webViewBuilder?.call(context, request) ??
          _DefaultStandaloneAgentWebSurface(
            request: request,
            palette: palette,
            brightness: brightness,
            onReturnToTerminal: onReturnToTerminal,
          ),
    );
  }
}

class _DefaultStandaloneAgentWebSurface extends StatelessWidget {
  const _DefaultStandaloneAgentWebSurface({
    required this.request,
    required this.palette,
    required this.brightness,
    required this.onReturnToTerminal,
  });

  final TerminalAgentWebViewRequest request;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onReturnToTerminal;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final accent = palette.accentFor(brightness);

    return Center(
      child: Padding(
        padding: const EdgeInsets.all(24),
        child: Container(
          constraints: const BoxConstraints(maxWidth: 320),
          padding: const EdgeInsets.all(18),
          decoration: BoxDecoration(
            color: panel,
            borderRadius: BorderRadius.circular(14),
            border: Border.all(color: hairline),
          ),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              Icon(Icons.forum_outlined, size: 28, color: accent),
              const SizedBox(height: 10),
              Text(
                request.tabTitle.isNotEmpty
                    ? request.tabTitle
                    : 'Standalone Chat View',
                textAlign: TextAlign.center,
                style: TextStyle(
                  color: foreground,
                  fontSize: 15,
                  fontWeight: FontWeight.w700,
                ),
              ),
              const SizedBox(height: 6),
              Text(
                request.url,
                textAlign: TextAlign.center,
                style: TextStyle(
                  color: muted,
                  fontSize: 12,
                  fontFamily: 'IoskeleyMonoTermNerdFontMono',
                ),
              ),
              const SizedBox(height: 14),
              OutlinedButton(
                onPressed: onReturnToTerminal,
                child: const Text('Terminal'),
              ),
            ],
          ),
        ),
      ),
    );
  }
}
