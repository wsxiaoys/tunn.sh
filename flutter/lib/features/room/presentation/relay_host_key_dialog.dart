import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

/// Explains why a relay host-key mismatch happened when offering recovery.
const String relayHostKeyMismatchHint =
    "The relay's SSH host key changed. This usually happens after a server "
    'reinstall or key rotation, or it could indicate a man-in-the-middle '
    'attack.';

/// Prompts the user to confirm clearing the pinned relay SSH host key (the
/// Flutter equivalent of `ssh-keygen -R <host>`). When confirmed, calls
/// [RoomController.clearRelayHostKey] and returns `true`.
Future<bool> confirmResetRelayHostKey(
  BuildContext context,
  RoomController controller,
) async {
  final confirmed = await showDialog<bool>(
    context: context,
    builder: (context) => AlertDialog(
      title: const Text('Reset relay host key?'),
      content: Text(
        'This clears the pinned SSH host key for ${controller.relay.endpoint} '
        "and trusts the server's key on the next connection. Only continue if "
        'the relay server was reinstalled or rotated its key.',
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.of(context).pop(false),
          child: const Text('Cancel'),
        ),
        FilledButton(
          onPressed: () => Navigator.of(context).pop(true),
          child: const Text('Reset'),
        ),
      ],
    ),
  );
  if (confirmed ?? false) {
    await controller.clearRelayHostKey();
    return true;
  }
  return false;
}

/// Inline recovery hint + action shown under a room error banner when a pinned
/// relay host key failed verification.
class RelayHostKeyMismatchNotice extends StatelessWidget {
  const RelayHostKeyMismatchNotice({
    required this.onResetHostKey,
    super.key,
  });

  final VoidCallback onResetHostKey;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Column(
      key: const ValueKey('relay-host-key-mismatch-notice'),
      crossAxisAlignment: CrossAxisAlignment.start,
      children: [
        Text(
          relayHostKeyMismatchHint,
          style: theme.textTheme.bodySmall?.copyWith(
            color: theme.colorScheme.onSurfaceVariant,
            height: 1.35,
          ),
        ),
        const SizedBox(height: TunnSpace.sm),
        OutlinedButton(
          key: const ValueKey('room-error-reset-host-key'),
          onPressed: onResetHostKey,
          child: const Text('Reset host key'),
        ),
      ],
    );
  }
}
