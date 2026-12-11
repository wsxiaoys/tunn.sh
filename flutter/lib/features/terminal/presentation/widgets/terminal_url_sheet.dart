import 'package:flutter/material.dart';

/// What the user chose in [TerminalUrlSheet].
enum TerminalUrlAction { openInApp, openExternal, copy }

/// Compact confirmation shown when a terminal tap lands on a URL.
class TerminalUrlSheet extends StatelessWidget {
  const TerminalUrlSheet({
    required this.url,
    this.rewrittenFrom,
    this.external = false,
    this.preferDevPreview = false,
    this.canOpenInApp = true,
    super.key,
  });

  final String url;

  /// True for non-loopback links, which offer Copy, External (system browser),
  /// and Open (in-app Browser, primary when [canOpenInApp] is true) on a
  /// single row; false for loopback links, which only open in the in-app
  /// Browser or Dev Preview through the room's SOCKS5 proxy.
  final bool external;

  /// True when an in-app loopback URL should open in the in-terminal Dev
  /// Preview overlay instead of the full Browser tab.
  final bool preferDevPreview;

  /// True when the in-app Browser action is available for this link.
  final bool canOpenInApp;

  /// The URL as printed in the terminal, when it differed — a loopback host
  /// rewritten to the node's room name. Null when no rewrite happened.
  final String? rewrittenFrom;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final inAppIcon = preferDevPreview
        ? Icons.web_asset_rounded
        : Icons.language_rounded;
    final inAppLabel = preferDevPreview ? 'Preview' : 'Open';
    return SafeArea(
      child: Padding(
        padding: const EdgeInsets.fromLTRB(20, 8, 20, 20),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Text('Open link', style: theme.textTheme.titleMedium),
            const SizedBox(height: 8),
            Text(
              url,
              style: theme.textTheme.bodyMedium,
              maxLines: 3,
              overflow: TextOverflow.ellipsis,
            ),
            if (rewrittenFrom != null) ...[
              const SizedBox(height: 4),
              Text(
                'Rewritten from $rewrittenFrom',
                style: theme.textTheme.bodySmall?.copyWith(
                  color: theme.hintColor,
                ),
              ),
            ],
            const SizedBox(height: 16),
            if (external)
              Row(
                children: [
                  OutlinedButton.icon(
                    style: OutlinedButton.styleFrom(
                      padding: const EdgeInsets.symmetric(horizontal: 10),
                      minimumSize: const Size(0, 40),
                    ),
                    onPressed: () =>
                        Navigator.of(context).pop(TerminalUrlAction.copy),
                    icon: const Icon(Icons.copy_outlined, size: 18),
                    label: const Text('Copy'),
                  ),
                  if (canOpenInApp) ...[
                    const SizedBox(width: 8),
                    OutlinedButton.icon(
                      style: OutlinedButton.styleFrom(
                        padding: const EdgeInsets.symmetric(horizontal: 10),
                        minimumSize: const Size(0, 40),
                      ),
                      onPressed: () => Navigator.of(
                        context,
                      ).pop(TerminalUrlAction.openExternal),
                      icon: const Icon(Icons.launch, size: 18),
                      label: const Text('External'),
                    ),
                  ],
                  const SizedBox(width: 8),
                  Expanded(
                    child: FilledButton.icon(
                      style: FilledButton.styleFrom(
                        padding: const EdgeInsets.symmetric(horizontal: 12),
                        minimumSize: const Size(0, 40),
                      ),
                      onPressed: () => Navigator.of(context).pop(
                        canOpenInApp
                            ? TerminalUrlAction.openInApp
                            : TerminalUrlAction.openExternal,
                      ),
                      icon: Icon(
                        canOpenInApp ? Icons.language_rounded : Icons.launch,
                        size: 18,
                      ),
                      label: Text(
                        canOpenInApp ? 'Open' : 'External',
                        maxLines: 1,
                        softWrap: false,
                        overflow: TextOverflow.ellipsis,
                      ),
                    ),
                  ),
                ],
              )
            else
              Row(
                children: [
                  // `Copy` is sized to its own content, so the primary
                  // `Open` / `Preview` action keeps the rest of the row and
                  // stays on one line at a phone width.
                  OutlinedButton.icon(
                    onPressed: () =>
                        Navigator.of(context).pop(TerminalUrlAction.copy),
                    icon: const Icon(Icons.copy_outlined),
                    label: const Text('Copy'),
                  ),
                  const SizedBox(width: 12),
                  Expanded(
                    child: FilledButton.icon(
                      onPressed: () => Navigator.of(
                        context,
                      ).pop(TerminalUrlAction.openInApp),
                      icon: Icon(inAppIcon),
                      label: Text(
                        inAppLabel,
                        maxLines: 1,
                        softWrap: false,
                        overflow: TextOverflow.ellipsis,
                      ),
                    ),
                  ),
                ],
              ),
          ],
        ),
      ),
    );
  }
}
