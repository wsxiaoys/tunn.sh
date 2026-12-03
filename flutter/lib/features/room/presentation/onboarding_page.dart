import 'dart:async';

import 'package:conduit/core/demo_mode.dart';
import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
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

/// First-run enrollment. Pairing is the only enrolment path: the user pairs
/// this app from the room TUI's devices tab in `ssh tunn.sh`, scanning the QR
/// code it shows or pasting its pairing link. The handshake runs over the
/// relay's `/v1/control` WebSocket — the same one the web app runs — the admin
/// approves the request, and the app connects on its own; a self-hosted relay's
/// SSH address arrives in that handshake.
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
  PairingQrScanner? get _scanner => widget.scanQr ?? defaultPairingQrScanner();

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
          // Fill the viewport: the header sits at the top, the pairing actions
          // take the middle, the demo block anchors at the bottom, and the whole
          // column scrolls only when the screen (or a keyboard inset) is short.
          child: LayoutBuilder(
            builder: (context, constraints) => SingleChildScrollView(
              child: ConstrainedBox(
                constraints: BoxConstraints(minHeight: constraints.maxHeight),
                child: IntrinsicHeight(
                  child: Padding(
                    padding: const EdgeInsets.fromLTRB(20, 16, 20, 24),
                    child: Column(
                      crossAxisAlignment: CrossAxisAlignment.stretch,
                      children: [
                        Text(
                          'Pair with your room',
                          style: theme.textTheme.titleLarge?.copyWith(
                            fontWeight: FontWeight.w800,
                          ),
                        ),
                        const SizedBox(height: 6),
                        Text(
                          'Run `ssh tunn.sh` on any machine and pair an app from '
                          'the devices tab. Then scan the QR code it shows, or '
                          'copy the pairing link and paste it here.',
                          style: theme.textTheme.bodyMedium?.copyWith(
                            color: colorScheme.onSurfaceVariant,
                            height: 1.35,
                          ),
                        ),
                        const Spacer(),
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
                        const Spacer(),
                        if (tunnDemoEnabled && widget.onOpenDemo != null) ...[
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
                            'Try the demo to exercise the terminal and the file '
                            'browser with no account, no key and no network.',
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
              ),
            ),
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
