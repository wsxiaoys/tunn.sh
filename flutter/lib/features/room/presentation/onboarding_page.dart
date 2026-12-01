import 'package:conduit/core/demo_mode.dart';
import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// First-run enrollment: the app has generated its Ed25519 identity, and the
/// caller must add its public key to their room by pasting it into
/// `ssh tunn.sh` (the TUI), then come back and connect. No new pairing protocol
/// on the server — this is the same copy/paste enrolment the desktop client's
/// first setup uses.
class OnboardingPage extends StatefulWidget {
  const OnboardingPage({
    required this.controller,
    required this.palette,
    this.onOpenDemo,
    super.key,
  });

  final RoomController controller;
  final AppPalette palette;

  /// Opens the in-app demo. Null (or a build without the demo compiled in)
  /// hides the entry; when set, "Try the demo" opens a fully local terminal and
  /// files tree so the client can be exercised with no room, key or node.
  final VoidCallback? onOpenDemo;

  @override
  State<OnboardingPage> createState() => _OnboardingPageState();
}

class _OnboardingPageState extends State<OnboardingPage> {
  late final TextEditingController _hostController;
  late final TextEditingController _portController;
  bool _copied = false;

  @override
  void initState() {
    super.initState();
    _hostController = TextEditingController(text: widget.controller.relay.host);
    _portController = TextEditingController(
      text: '${widget.controller.relay.port}',
    );
  }

  @override
  void dispose() {
    _hostController.dispose();
    _portController.dispose();
    super.dispose();
  }

  Future<void> _copyKey(String publicKey) async {
    await Clipboard.setData(ClipboardData(text: publicKey));
    if (!mounted) return;
    setState(() => _copied = true);
    ScaffoldMessenger.of(
      context,
    ).showSnackBar(const SnackBar(content: Text('Public key copied')));
  }

  Future<void> _connect() async {
    final port = int.tryParse(_portController.text.trim());
    final config = RelayConfig(
      host: _hostController.text.trim(),
      port: port ?? RelayConfig.defaultPort,
    );
    if (!config.isValid) {
      ScaffoldMessenger.of(context).showSnackBar(
        const SnackBar(content: Text('Enter a valid relay host and port.')),
      );
      return;
    }
    await widget.controller.setRelay(config);
    await widget.controller.connect();
  }

  @override
  Widget build(BuildContext context) {
    final identity = widget.controller.identity;
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return Scaffold(
      appBar: AppBar(
        title: const Text('Join your room'),
        actions: [
          IconButton(
            tooltip: 'New key',
            onPressed: _confirmRegenerate,
            icon: const Icon(Icons.refresh_rounded),
          ),
        ],
      ),
      body: TunnBackdrop(
        palette: widget.palette,
        child: SafeArea(
          child: ListView(
            padding: const EdgeInsets.fromLTRB(20, 16, 20, 32),
            children: [
              Text(
                'Add this public key to your room',
                style: theme.textTheme.titleLarge?.copyWith(
                  fontWeight: FontWeight.w800,
                ),
              ),
              const SizedBox(height: 6),
              Text(
                'Run `ssh tunn.sh` on any machine, add the key below in the '
                'room TUI, then tap Connect.',
                style: theme.textTheme.bodyMedium?.copyWith(
                  color: colorScheme.onSurfaceVariant,
                  height: 1.35,
                ),
              ),
              const SizedBox(height: 18),
              _PublicKeyCard(
                identity: identity,
                copied: _copied,
                onCopy: identity == null
                    ? null
                    : () => _copyKey(identity.publicKeyOpenSsh),
              ),
              const SizedBox(height: 24),
              Text(
                'Relay',
                style: theme.textTheme.titleMedium?.copyWith(
                  fontWeight: FontWeight.w700,
                ),
              ),
              const SizedBox(height: 10),
              Row(
                children: [
                  Expanded(
                    flex: 3,
                    child: TextField(
                      controller: _hostController,
                      autocorrect: false,
                      decoration: const InputDecoration(
                        labelText: 'Host',
                        hintText: RelayConfig.defaultHost,
                      ),
                    ),
                  ),
                  const SizedBox(width: 10),
                  Expanded(
                    child: TextField(
                      controller: _portController,
                      keyboardType: TextInputType.number,
                      decoration: const InputDecoration(labelText: 'Port'),
                    ),
                  ),
                ],
              ),
              const SizedBox(height: 20),
              if (widget.controller.status == RoomStatus.connecting)
                const Center(child: CircularProgressIndicator())
              else
                FilledButton.icon(
                  onPressed: _connect,
                  icon: const Icon(Icons.link_rounded),
                  label: const Text('Connect'),
                ),
              if (widget.controller.errorMessage != null) ...[
                const SizedBox(height: 14),
                Text(
                  widget.controller.errorMessage!,
                  style: TextStyle(color: colorScheme.error),
                ),
              ],
              if (tunnDemoEnabled && widget.onOpenDemo != null) ...[
                const SizedBox(height: 32),
                const Divider(),
                const SizedBox(height: 12),
                Text(
                  'No room yet?',
                  style: theme.textTheme.titleSmall?.copyWith(
                    fontWeight: FontWeight.w700,
                  ),
                ),
                const SizedBox(height: 4),
                Text(
                  'Try the demo to exercise the terminal and the file browser '
                  'with no account, no key and no network.',
                  style: theme.textTheme.bodySmall?.copyWith(
                    color: colorScheme.onSurfaceVariant,
                    height: 1.35,
                  ),
                ),
                const SizedBox(height: 12),
                OutlinedButton.icon(
                  onPressed: widget.onOpenDemo,
                  icon: const Icon(Icons.play_circle_outline_rounded),
                  label: const Text('Try the demo'),
                ),
              ],
            ],
          ),
        ),
      ),
    );
  }

  Future<void> _confirmRegenerate() async {
    final confirmed = await showDialog<bool>(
      context: context,
      builder: (context) => AlertDialog(
        title: const Text('Generate a new key?'),
        content: const Text(
          'The current key will be replaced. You will need to add the new key '
          'in `ssh tunn.sh` again.',
        ),
        actions: [
          TextButton(
            onPressed: () => Navigator.of(context).pop(false),
            child: const Text('Cancel'),
          ),
          FilledButton(
            onPressed: () => Navigator.of(context).pop(true),
            child: const Text('Generate'),
          ),
        ],
      ),
    );
    if (confirmed ?? false) {
      await widget.controller.regenerateIdentity();
    }
  }
}

class _PublicKeyCard extends StatelessWidget {
  const _PublicKeyCard({
    required this.identity,
    required this.copied,
    required this.onCopy,
  });

  final RoomIdentity? identity;
  final bool copied;
  final VoidCallback? onCopy;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return Card(
      elevation: 0,
      color: colorScheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(16),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Row(
              children: [
                Icon(Icons.key_rounded, size: 18, color: colorScheme.primary),
                const SizedBox(width: 8),
                Text(
                  'Your public key',
                  style: theme.textTheme.titleSmall?.copyWith(
                    fontWeight: FontWeight.w700,
                  ),
                ),
              ],
            ),
            const SizedBox(height: 10),
            SelectableText(
              identity?.publicKeyOpenSsh ?? 'Generating key…',
              style: const TextStyle(fontFamily: 'monospace', fontSize: 12),
            ),
            if (identity != null && identity!.fingerprintSha256.isNotEmpty) ...[
              const SizedBox(height: 8),
              Text(
                identity!.fingerprintSha256,
                style: theme.textTheme.bodySmall?.copyWith(
                  color: colorScheme.onSurfaceVariant,
                ),
              ),
            ],
            const SizedBox(height: 10),
            Align(
              alignment: Alignment.centerRight,
              child: TextButton.icon(
                onPressed: onCopy,
                icon: Icon(copied ? Icons.check_rounded : Icons.copy_rounded),
                label: Text(copied ? 'Copied' : 'Copy key'),
              ),
            ),
          ],
        ),
      ),
    );
  }
}
