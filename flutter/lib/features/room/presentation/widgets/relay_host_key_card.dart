import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';

/// Displays the pinned relay SSH host key fingerprint with a reset action.
class RelayHostKeyCard extends StatelessWidget {
  const RelayHostKeyCard({
    required this.endpoint,
    required this.fingerprint,
    required this.onReset,
    super.key,
  });

  final String endpoint;
  final String fingerprint;
  final VoidCallback onReset;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return Card(
      key: const ValueKey('room-info-relay-host-key'),
      elevation: 0,
      color: scheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.fromLTRB(
          TunnSpace.lg,
          TunnSpace.sm,
          TunnSpace.sm,
          TunnSpace.sm,
        ),
        child: Row(
          children: [
            Expanded(
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                mainAxisSize: MainAxisSize.min,
                children: [
                  Text(
                    'Relay host key · $endpoint',
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: scheme.onSurfaceVariant,
                    ),
                  ),
                  const SizedBox(height: 2),
                  Text(
                    fingerprint,
                    key: const ValueKey('room-info-relay-host-key-fingerprint'),
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: theme.textTheme.bodySmall?.copyWith(
                      fontFamily: kMonospaceFontFamily,
                      fontFamilyFallback: kMonospaceFontFallback,
                    ),
                  ),
                ],
              ),
            ),
            const SizedBox(width: TunnSpace.sm),
            TextButton(
              key: const ValueKey('room-info-relay-host-key-reset'),
              onPressed: onReset,
              child: const Text('Reset'),
            ),
          ],
        ),
      ),
    );
  }
}
