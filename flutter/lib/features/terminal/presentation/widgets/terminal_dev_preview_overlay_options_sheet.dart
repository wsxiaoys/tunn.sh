part of 'terminal_dev_preview_overlay.dart';

class _DevPreviewOptionsSheet extends StatefulWidget {
  const _DevPreviewOptionsSheet({
    required this.session,
    required this.initialRewriteHost,
    required this.palette,
    required this.brightness,
    required this.onToggleRewriteHost,
  });

  final TerminalDevPreviewSession session;
  final bool initialRewriteHost;
  final AppPalette palette;
  final Brightness brightness;
  final ValueChanged<bool> onToggleRewriteHost;

  @override
  State<_DevPreviewOptionsSheet> createState() =>
      _DevPreviewOptionsSheetState();
}

class _DevPreviewOptionsSheetState extends State<_DevPreviewOptionsSheet> {
  late bool _rewriteHost = widget.initialRewriteHost;

  String get _urlSubtitle {
    final s = widget.session;
    final isDefaultPort =
        (s.scheme == 'http' && s.port == 80) ||
        (s.scheme == 'https' && s.port == 443);
    return isDefaultPort
        ? '${s.scheme}://${s.nodeName}.tunn'
        : '${s.scheme}://${s.nodeName}.tunn:${s.port}';
  }

  void _toggle(bool next) {
    if (!widget.session.supportsRewriteHost) {
      return;
    }
    setState(() {
      _rewriteHost = next;
    });
    widget.onToggleRewriteHost(next);
  }

  @override
  Widget build(BuildContext context) {
    final session = widget.session;
    final canRewrite = session.supportsRewriteHost;
    final effective = canRewrite && _rewriteHost;
    final foreground = widget.palette.foregroundFor(widget.brightness);
    final muted = widget.palette.mutedForegroundFor(widget.brightness);
    final accent = widget.palette.accentFor(widget.brightness);
    final hairline = widget.palette.hairlineFor(widget.brightness);

    final subtitleText = !canRewrite
        ? 'Only available for http:// pages'
        : effective
        ? 'Sending Host: ${session.localhostHostHeader}'
        : 'Sending Host: ${session.hostLabel}';

    return SafeArea(
      top: false,
      child: Padding(
        padding: const EdgeInsets.only(bottom: 12),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Padding(
              padding: const EdgeInsets.fromLTRB(20, 4, 20, 12),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Text(
                    'Dev Preview',
                    style: Theme.of(context).textTheme.titleMedium?.copyWith(
                      color: foreground,
                      fontWeight: FontWeight.w600,
                    ),
                  ),
                  const SizedBox(height: 2),
                  Text(
                    _urlSubtitle,
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(
                      fontFamily: kMonospaceFontFamily,
                      fontSize: 12,
                      color: muted,
                    ),
                  ),
                ],
              ),
            ),
            Divider(height: 1, color: hairline),
            ListTile(
              key: const ValueKey('dev-preview-rewrite-host-tile'),
              enabled: canRewrite,
              contentPadding: const EdgeInsets.symmetric(
                horizontal: 20,
                vertical: 4,
              ),
              leading: Icon(
                Icons.swap_horiz_rounded,
                size: 22,
                color: effective ? accent : muted,
              ),
              title: Text(
                'Rewrite Host to localhost',
                style: Theme.of(context).textTheme.bodyLarge?.copyWith(
                  fontSize: 15,
                  color: canRewrite ? foreground : muted,
                ),
              ),
              subtitle: Text(
                subtitleText,
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                style: Theme.of(
                  context,
                ).textTheme.bodySmall?.copyWith(color: muted),
              ),
              trailing: Switch.adaptive(
                key: const ValueKey('dev-preview-rewrite-host-switch'),
                value: effective,
                onChanged: canRewrite ? _toggle : null,
              ),
              onTap: canRewrite ? () => _toggle(!_rewriteHost) : null,
            ),
          ],
        ),
      ),
    );
  }
}
