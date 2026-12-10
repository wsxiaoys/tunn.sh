import 'package:flutter/material.dart';

/// What the user chose in [TerminalUrlSheet].
enum TerminalUrlAction { open, copy }

/// Compact confirmation shown when a terminal tap lands on a URL.
class TerminalUrlSheet extends StatelessWidget {
  const TerminalUrlSheet({
    required this.url,
    this.rewrittenFrom,
    this.external = false,
    this.preferDevPreview = false,
    super.key,
  });

  final String url;

  /// True when the primary action leaves the app for the system browser;
  /// false when it opens the in-app Browser or Dev Preview through the room.
  final bool external;

  /// True when an in-app loopback URL should open in the in-terminal Dev
  /// Preview overlay instead of the full Browser tab.
  final bool preferDevPreview;

  /// The URL as printed in the terminal, when it differed — a loopback host
  /// rewritten to the node's room name. Null when no rewrite happened.
  final String? rewrittenFrom;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final IconData primaryIcon;
    final String primaryLabel;
    if (external) {
      primaryIcon = Icons.launch;
      primaryLabel = 'Open';
    } else if (preferDevPreview) {
      primaryIcon = Icons.web_asset_rounded;
      primaryLabel = 'Preview';
    } else {
      primaryIcon = Icons.open_in_new;
      primaryLabel = 'Open in Browser';
    }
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
            Row(
              children: [
                // `Copy` is sized to its own content, so the primary
                // `Open in Browser` / `Preview` action keeps the rest of the
                // row and stays on one line at a phone width.
                OutlinedButton.icon(
                  onPressed: () =>
                      Navigator.of(context).pop(TerminalUrlAction.copy),
                  icon: const Icon(Icons.copy_outlined),
                  label: const Text('Copy'),
                ),
                const SizedBox(width: 12),
                Expanded(
                  child: FilledButton.icon(
                    onPressed: () =>
                        Navigator.of(context).pop(TerminalUrlAction.open),
                    icon: Icon(primaryIcon),
                    label: Text(
                      primaryLabel,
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
