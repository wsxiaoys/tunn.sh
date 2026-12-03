import 'dart:async';

import 'package:conduit/core/demo_mode.dart';
import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/presentation/pairing_scanner_page.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// Opens a QR scanner and resolves with the text it read (null = backed out).
typedef PairingQrScanner = Future<String?> Function(BuildContext context);

/// The camera QR scanner on platforms that have one (iOS, Android); null
/// elsewhere (macOS, desktop), where only the paste action is offered.
PairingQrScanner? defaultPairingQrScanner() {
  if (kIsWeb) return null;
  switch (defaultTargetPlatform) {
    case TargetPlatform.iOS:
    case TargetPlatform.android:
      return PairingScannerPage.scan;
    case TargetPlatform.macOS:
    case TargetPlatform.linux:
    case TargetPlatform.windows:
    case TargetPlatform.fuchsia:
      return null;
  }
}

/// First-run enrollment. The primary path pairs from the room TUI's pairing
/// link — scanned as its QR code or pasted — over the relay's `/v1/control`
/// WebSocket, the same handshake the web app runs: the admin approves the
/// request in `ssh tunn.sh`, and the app connects on its own. The fallback
/// (for a relay without web pairing) is the original copy/paste enrolment of
/// the app's public key, plus a custom relay address.
class OnboardingPage extends StatefulWidget {
  const OnboardingPage({
    required this.controller,
    required this.palette,
    this.onOpenDemo,
    this.scanQr,
    super.key,
  });

  final RoomController controller;
  final AppPalette palette;

  /// Opens the in-app demo. Null (or a build without the demo compiled in)
  /// hides the entry; when set, "Try the demo" opens a fully local terminal and
  /// files tree so the client can be exercised with no room, key or node.
  final VoidCallback? onOpenDemo;

  /// Scans a pairing QR code. Null uses [defaultPairingQrScanner]; with no
  /// scanner on this platform, "Scan QR code" is hidden and "Paste pairing
  /// link" is the primary action.
  final PairingQrScanner? scanQr;

  @override
  State<OnboardingPage> createState() => _OnboardingPageState();
}

class _OnboardingPageState extends State<OnboardingPage> {
  late final TextEditingController _hostController;
  late final TextEditingController _portController;
  bool _copied = false;

  PairingQrScanner? get _scanner => widget.scanQr ?? defaultPairingQrScanner();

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

  Future<void> _scan() async {
    final scanner = _scanner;
    if (scanner == null) return;
    final link = await scanner(context);
    if (!mounted || link == null) return;
    await widget.controller.pairWithLink(link);
  }

  Future<void> _paste() async {
    final data = await Clipboard.getData(Clipboard.kTextPlain);
    if (!mounted) return;
    final text = data?.text?.trim() ?? '';
    if (text.isEmpty) {
      ScaffoldMessenger.of(context).showSnackBar(
        const SnackBar(
          content: Text(
            'The clipboard is empty. Copy the pairing link from '
            'ssh tunn.sh first.',
          ),
        ),
      );
      return;
    }
    await widget.controller.pairWithLink(text);
  }

  @override
  Widget build(BuildContext context) {
    final controller = widget.controller;
    final identity = controller.identity;
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    final pairing = controller.pairingPhase != PairingPhase.idle;
    final connecting = controller.status == RoomStatus.connecting;
    final scanner = _scanner;
    return Scaffold(
      appBar: AppBar(
        title: const Text('Join your room'),
        actions: [
          IconButton(
            tooltip: 'New key',
            onPressed: pairing ? null : _confirmRegenerate,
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
                'Pair with your room',
                style: theme.textTheme.titleLarge?.copyWith(
                  fontWeight: FontWeight.w800,
                ),
              ),
              const SizedBox(height: 6),
              Text(
                'Run `ssh tunn.sh` on any machine and pair a device from the '
                'devices tab. Then scan the QR code it shows, or copy the '
                'pairing link and paste it here.',
                style: theme.textTheme.bodyMedium?.copyWith(
                  color: colorScheme.onSurfaceVariant,
                  height: 1.35,
                ),
              ),
              const SizedBox(height: 20),
              if (pairing)
                _PairingStatusCard(
                  phase: controller.pairingPhase,
                  fingerprint: controller.pairingFingerprint,
                  onCancel: controller.cancelPairing,
                )
              else if (connecting)
                const Center(child: CircularProgressIndicator())
              else ...[
                if (scanner != null) ...[
                  FilledButton.icon(
                    onPressed: () => unawaited(_scan()),
                    icon: const Icon(Icons.qr_code_scanner_rounded),
                    label: const Text('Scan QR code'),
                  ),
                  const SizedBox(height: 10),
                  OutlinedButton.icon(
                    onPressed: () => unawaited(_paste()),
                    icon: const Icon(Icons.content_paste_rounded),
                    label: const Text('Paste pairing link'),
                  ),
                ] else
                  FilledButton.icon(
                    onPressed: () => unawaited(_paste()),
                    icon: const Icon(Icons.content_paste_rounded),
                    label: const Text('Paste pairing link'),
                  ),
              ],
              if (controller.pairingError != null) ...[
                const SizedBox(height: 14),
                Text(
                  controller.pairingError!,
                  style: TextStyle(color: colorScheme.error),
                ),
              ],
              if (controller.errorMessage != null) ...[
                const SizedBox(height: 14),
                Text(
                  controller.errorMessage!,
                  style: TextStyle(color: colorScheme.error),
                ),
              ],
              const SizedBox(height: 24),
              Theme(
                data: theme.copyWith(dividerColor: Colors.transparent),
                // Its own transparent Material, so the tile's ink sits above
                // the backdrop's gradient rather than under it.
                child: Material(
                  type: MaterialType.transparency,
                  child: ExpansionTile(
                    key: const ValueKey('onboarding-manual'),
                    tilePadding: EdgeInsets.zero,
                    childrenPadding: EdgeInsets.zero,
                    expandedCrossAxisAlignment: CrossAxisAlignment.stretch,
                    leading: Icon(
                      Icons.key_rounded,
                      color: colorScheme.onSurfaceVariant,
                    ),
                    title: Text(
                      'Add key manually',
                      style: theme.textTheme.titleSmall?.copyWith(
                        fontWeight: FontWeight.w700,
                      ),
                    ),
                    subtitle: Text(
                      'For a relay without web pairing',
                      style: theme.textTheme.bodySmall?.copyWith(
                        color: colorScheme.onSurfaceVariant,
                      ),
                    ),
                    children: [
                      Text(
                        'Add the public key below in the room TUI of '
                        '`ssh tunn.sh`, then tap Connect.',
                        style: theme.textTheme.bodyMedium?.copyWith(
                          color: colorScheme.onSurfaceVariant,
                          height: 1.35,
                        ),
                      ),
                      const SizedBox(height: 12),
                      _PublicKeyCard(
                        identity: identity,
                        copied: _copied,
                        onCopy: identity == null
                            ? null
                            : () => _copyKey(identity.publicKeyOpenSsh),
                      ),
                      const SizedBox(height: 18),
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
                              decoration: const InputDecoration(
                                labelText: 'Port',
                              ),
                            ),
                          ),
                        ],
                      ),
                      const SizedBox(height: 16),
                      OutlinedButton.icon(
                        onPressed: pairing || connecting ? null : _connect,
                        icon: const Icon(Icons.link_rounded),
                        label: const Text('Connect'),
                      ),
                      const SizedBox(height: 8),
                    ],
                  ),
                ),
              ),
              if (tunnDemoEnabled && widget.onOpenDemo != null) ...[
                const SizedBox(height: 16),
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
          'The current key will be replaced. You will need to pair this app '
          'with your room again.',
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

/// The pairing in flight: reaching the relay, then waiting for the admin's
/// approval with the fingerprint to compare against the TUI prompt.
class _PairingStatusCard extends StatelessWidget {
  const _PairingStatusCard({
    required this.phase,
    required this.fingerprint,
    required this.onCancel,
  });

  final PairingPhase phase;
  final String? fingerprint;
  final VoidCallback onCancel;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    final pending = phase == PairingPhase.pending;
    final fp = fingerprint ?? '';
    return Card(
      key: const ValueKey('onboarding-pairing'),
      elevation: 0,
      color: colorScheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(16),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Row(
              children: [
                const SizedBox.square(
                  dimension: 18,
                  child: CircularProgressIndicator(strokeWidth: 2),
                ),
                const SizedBox(width: 12),
                Expanded(
                  child: Text(
                    pending
                        ? 'Waiting for approval in ssh tunn.sh…'
                        : 'Connecting to the relay…',
                    style: theme.textTheme.titleSmall?.copyWith(
                      fontWeight: FontWeight.w700,
                    ),
                  ),
                ),
              ],
            ),
            if (pending && fp.isNotEmpty) ...[
              const SizedBox(height: 12),
              Text(
                'Approve only if ssh tunn.sh shows this fingerprint:',
                style: theme.textTheme.bodySmall?.copyWith(
                  color: colorScheme.onSurfaceVariant,
                ),
              ),
              const SizedBox(height: 6),
              SelectableText(
                fp,
                style: const TextStyle(fontFamily: 'monospace', fontSize: 12),
              ),
            ],
            const SizedBox(height: 12),
            Align(
              alignment: Alignment.centerRight,
              child: OutlinedButton(
                onPressed: onCancel,
                child: const Text('Cancel'),
              ),
            ),
          ],
        ),
      ),
    );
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
