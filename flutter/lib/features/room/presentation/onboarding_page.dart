import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/demo_mode.dart';
import 'package:tunn_app/core/presentation/shell_layout_class.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/presentation/pairing_scanner_page.dart';
import 'package:tunn_app/features/room/presentation/relay_host_key_dialog.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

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
/// relay's `/v1/pair` WebSocket, the admin approves the request, and the app
/// connects on its own; a self-hosted relay's SSH address arrives in that
/// handshake.
class OnboardingPage extends StatefulWidget {
  const OnboardingPage({
    required this.controller,
    required this.palette,
    this.onOpenDemo,
    this.onCreateRoom,
    this.scanQr,
    super.key,
  });

  final RoomController controller;
  final AppPalette palette;

  /// Opens the in-app demo. Null (or a build without the demo compiled in)
  /// hides the entry; when set, "Try the demo" opens a fully local terminal and
  /// files tree so the client can be exercised with no room, key or node.
  final VoidCallback? onOpenDemo;

  /// Creates a new room directly from this device's key without needing a
  /// desktop TUI. When null, the page stays in the pairing-only layout.
  final Future<void> Function()? onCreateRoom;

  /// Scans a pairing QR code. Null uses [defaultPairingQrScanner]; with no
  /// scanner on this platform, "Scan QR code" is hidden and "Paste pairing
  /// link" is the primary action.
  final PairingQrScanner? scanQr;

  @override
  State<OnboardingPage> createState() => _OnboardingPageState();
}

class _OnboardingPageState extends State<OnboardingPage> {
  bool _joiningExisting = false;
  bool _creatingRoom = false;
  String? _createError;

  PairingQrScanner? get _scanner => widget.scanQr ?? defaultPairingQrScanner();

  Future<void> _createRoom() async {
    final handler = widget.onCreateRoom;
    if (handler == null || _creatingRoom) return;
    setState(() {
      _creatingRoom = true;
      _createError = null;
    });
    try {
      await handler();
    } catch (error) {
      if (!mounted) return;
      setState(() => _createError = '$error');
    } finally {
      if (mounted) {
        setState(() => _creatingRoom = false);
      }
    }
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
      showTunnToast(
        context,
        'The clipboard is empty. Copy the pairing link from '
        'ssh tunn.sh first.',
      );
      return;
    }
    await widget.controller.pairWithLink(text);
  }

  @override
  Widget build(BuildContext context) {
    final controller = widget.controller;
    final pairing = controller.pairingPhase != PairingPhase.idle;
    final connecting = controller.status == RoomStatus.connecting;
    final supportsCreate = widget.onCreateRoom != null;
    final showChooseMode =
        supportsCreate && !_joiningExisting && !pairing && !connecting;
    final errors = [
      ?_createError,
      ?controller.pairingError,
      ?controller.errorMessage,
    ];
    final showDemo = tunnDemoEnabled && widget.onOpenDemo != null;
    final Widget actions;
    if (pairing) {
      actions = _PairingStatus(
        phase: controller.pairingPhase,
        fingerprint: controller.pairingFingerprint,
        onCancel: controller.cancelPairing,
      );
    } else if (connecting) {
      actions = const _ConnectingStatus();
    } else {
      actions = _PairingButtons(
        scanner: _scanner,
        onScan: _scan,
        onPaste: _paste,
      );
    }
    final pairingPanel = _PairingPanel(
      errors: errors,
      actions: actions,
      showHostKeyReset: controller.isHostKeyMismatch,
      onResetHostKey: () =>
          unawaited(confirmResetRelayHostKey(context, controller)),
    );
    final demoEntry = showDemo
        ? _DemoEntry(onOpenDemo: widget.onOpenDemo!)
        : null;
    final choosePanel = _CreateOrJoinPanel(
      creating: _creatingRoom,
      errors: errors,
      showHostKeyReset: controller.isHostKeyMismatch,
      onCreateRoom: () => unawaited(_createRoom()),
      onJoinExisting: () => setState(() {
        _createError = null;
        _joiningExisting = true;
      }),
      onResetHostKey: () =>
          unawaited(confirmResetRelayHostKey(context, controller)),
    );
    final backToChoose = supportsCreate && !pairing && !connecting
        ? Align(
            child: TextButton.icon(
              key: const ValueKey('onboarding-back-to-choose'),
              onPressed: () => setState(() => _joiningExisting = false),
              icon: const Icon(Icons.arrow_back_rounded, size: 18),
              label: const Text('Back to room options'),
            ),
          )
        : null;
    return Scaffold(
      appBar: AppBar(
        titleSpacing: _gutter,
        // The refresh glyph sits ~12pt inside its 48pt button, so this puts
        // its right edge on the same 20pt gutter as the panels.
        actionsPadding: const EdgeInsets.only(right: _gutter - 12),
        title: Text(showChooseMode ? 'Get started' : 'Join your room'),
        actions: [
          IconButton(
            tooltip: 'New key',
            onPressed: pairing || _creatingRoom ? null : _confirmRegenerate,
            icon: const Icon(Icons.refresh_rounded),
          ),
        ],
      ),
      body: TunnBackdrop(
        palette: widget.palette,
        child: SafeArea(
          child: LayoutBuilder(
            builder: (context, constraints) {
              final viewport = MediaQuery.sizeOf(context);
              final isTabletWindow = isTabletShellWindow(
                viewport,
                defaultTargetPlatform,
              );
              // Only an iPad-class landscape window gets the two-column
              // composition. Phones (including landscape iPhones) and
              // non-iOS platforms stay in the single-column layout.
              final isWide = isTabletWindow && viewport.width > viewport.height;
              if (isWide) {
                // Wide landscape tablet: centered two-column
                // composition with brand context on the left and the pairing
                // panel + demo entry on the right. Scrolls on short heights
                // or when a soft keyboard inset reduces the viewport.
                return SingleChildScrollView(
                  child: ConstrainedBox(
                    constraints: BoxConstraints(
                      minHeight: constraints.maxHeight,
                    ),
                    child: Center(
                      child: Padding(
                        padding: const EdgeInsets.symmetric(
                          horizontal: TunnSpace.xxl,
                          vertical: TunnSpace.xl,
                        ),
                        child: ConstrainedBox(
                          constraints: const BoxConstraints(
                            maxWidth: _wideMaxWidth,
                          ),
                          child: Row(
                            crossAxisAlignment: CrossAxisAlignment.center,
                            children: [
                              const Expanded(flex: 10, child: _WideHeader()),
                              const SizedBox(width: _wideColumnGap),
                              Expanded(
                                flex: 11,
                                child: Column(
                                  mainAxisSize: MainAxisSize.min,
                                  crossAxisAlignment:
                                      CrossAxisAlignment.stretch,
                                  children: [
                                    if (showChooseMode)
                                      choosePanel
                                    else ...[
                                      pairingPanel,
                                      if (backToChoose != null) ...[
                                        const SizedBox(height: TunnSpace.sm),
                                        backToChoose,
                                      ],
                                    ],
                                    if (demoEntry != null) ...[
                                      const SizedBox(height: TunnSpace.md),
                                      demoEntry,
                                    ],
                                  ],
                                ),
                              ),
                            ],
                          ),
                        ),
                      ),
                    ),
                  ),
                );
              }
              // Phone and portrait tablet: one composition, not three islands.
              // The header sits over the pairing panel and the demo follows as
              // a quieter row. Only iPad tablet windows cap the column width so
              // portrait tablets don't stretch edge-to-edge; phones and other
              // platforms keep the original full-width single column. The block
              // rests a little above optical centre (2:3 free space
              // above:below) and scrolls when the screen (or a keyboard inset)
              // is short.
              final compactColumn = IntrinsicHeight(
                child: Padding(
                  padding: const EdgeInsets.fromLTRB(
                    _gutter,
                    TunnSpace.lg,
                    _gutter,
                    TunnSpace.xl,
                  ),
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.stretch,
                    children: [
                      const Spacer(flex: 2),
                      if (showChooseMode) ...[
                        _Header(
                          isTablet: isTabletWindow,
                          title: 'Connect your machines',
                          subtitle:
                              'Create a new room on this device, or join\n'
                              'one you already have.',
                        ),
                        const SizedBox(height: TunnSpace.xxl),
                        choosePanel,
                      ] else ...[
                        _Header(isTablet: isTabletWindow),
                        const SizedBox(height: TunnSpace.xxl),
                        pairingPanel,
                        if (backToChoose != null) ...[
                          const SizedBox(height: TunnSpace.sm),
                          backToChoose,
                        ],
                      ],
                      if (demoEntry != null) ...[
                        const SizedBox(height: TunnSpace.md),
                        demoEntry,
                      ],
                      const Spacer(flex: 3),
                    ],
                  ),
                ),
              );
              if (!isTabletWindow) {
                return SingleChildScrollView(
                  child: ConstrainedBox(
                    constraints: BoxConstraints(
                      minHeight: constraints.maxHeight,
                    ),
                    child: compactColumn,
                  ),
                );
              }
              return SingleChildScrollView(
                child: Center(
                  child: ConstrainedBox(
                    constraints: BoxConstraints(
                      minHeight: constraints.maxHeight,
                      maxWidth: _compactMaxWidth + _gutter * 2,
                    ),
                    child: compactColumn,
                  ),
                ),
              );
            },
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

/// Comfortable maximum width for the single-column layout on phones, portrait
/// tablets, and compact split-view windows.
const double _compactMaxWidth = 520.0;

/// Comfortable maximum width for the two-column landscape iPad
/// composition.
const double _wideMaxWidth = 920.0;

/// Horizontal breathing room between the left brand column and the right
/// pairing column in the wide two-column layout.
const double _wideColumnGap = 48.0;

/// The horizontal gutter of the page's column, shared with the app-bar title
/// so the title, the header and the panels hang off one left edge.
const double _gutter = 20;

/// The inner padding of the pairing panel and the demo row, so the step
/// discs, the buttons and the demo's icon share one inner edge.
const double _panelPadding = TunnSpace.lg;

/// The outlined secondary action: as tall as the filled primary (50pt) so the
/// stacked pair reads as one control, with an edge strong enough to read on
/// the panel fill.
ButtonStyle _secondaryStyle(BuildContext context) => OutlinedButton.styleFrom(
  minimumSize: const Size(64, 50),
  side: BorderSide(
    color: Theme.of(context).colorScheme.onSurface.withValues(alpha: 0.16),
  ),
);

/// The [TunnGlyph] framed with a subtle hairline ring so its dark plate reads
/// cleanly against both dark and light backdrops.
class _BrandGlyphBadge extends StatelessWidget {
  const _BrandGlyphBadge({required this.size});

  final double size;

  @override
  Widget build(BuildContext context) {
    final colorScheme = Theme.of(context).colorScheme;
    return DecoratedBox(
      position: DecorationPosition.foreground,
      decoration: BoxDecoration(
        borderRadius: BorderRadius.circular(size * 12 / 64),
        border: Border.all(
          color: colorScheme.onSurface.withValues(alpha: 0.14),
        ),
      ),
      child: TunnGlyph(size: size),
    );
  }
}

/// The brand mark over the title and the one-line promise under it, centred
/// over the panel on compact and portrait-tablet layouts.
class _Header extends StatelessWidget {
  const _Header({
    required this.isTablet,
    this.title = 'Pair with your room',
    this.subtitle,
  });

  final bool isTablet;
  final String title;
  final String? subtitle;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return Column(
      key: const ValueKey('onboarding-header'),
      children: [
        const _BrandGlyphBadge(size: 56),
        const SizedBox(height: TunnSpace.xl),
        Text(
          title,
          textAlign: TextAlign.center,
          style: theme.textTheme.headlineMedium?.copyWith(
            fontWeight: FontWeight.w700,
          ),
        ),
        const SizedBox(height: TunnSpace.sm),
        Text(
          subtitle ??
              (isTablet
                  ? 'Reach the machines in your tunn.sh room\nfrom this device.'
                  : 'Reach the machines in your tunn.sh room\nfrom this phone.'),
          textAlign: TextAlign.center,
          style: theme.textTheme.bodyMedium?.copyWith(
            color: colorScheme.onSurfaceVariant,
          ),
        ),
      ],
    );
  }
}

/// Two-path onboarding panel: start a brand-new room directly with this
/// device's key, or switch to pairing with an existing room.
class _CreateOrJoinPanel extends StatelessWidget {
  const _CreateOrJoinPanel({
    required this.creating,
    required this.errors,
    required this.showHostKeyReset,
    required this.onCreateRoom,
    required this.onJoinExisting,
    required this.onResetHostKey,
  });

  final bool creating;
  final List<String> errors;
  final bool showHostKeyReset;
  final VoidCallback onCreateRoom;
  final VoidCallback onJoinExisting;
  final VoidCallback onResetHostKey;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      key: const ValueKey('onboarding-choose-panel'),
      child: Padding(
        padding: const EdgeInsets.all(_panelPadding),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            FilledButton.icon(
              key: const ValueKey('onboarding-create-room'),
              onPressed: creating ? null : onCreateRoom,
              icon: creating
                  ? const SizedBox.square(
                      dimension: 18,
                      child: CircularProgressIndicator(strokeWidth: 2),
                    )
                  : const Icon(Icons.add_circle_outline_rounded),
              label: Text(creating ? 'Creating room…' : 'Create a room'),
            ),
            const SizedBox(height: TunnSpace.sm),
            OutlinedButton.icon(
              key: const ValueKey('onboarding-join-existing'),
              style: _secondaryStyle(context),
              onPressed: creating ? null : onJoinExisting,
              icon: const Icon(Icons.qr_code_rounded),
              label: const Text('Join an existing room'),
            ),
            const SizedBox(height: TunnSpace.md),
            Text(
              'Creates a private room using this device’s key. You can add '
              'computers right after.',
              textAlign: TextAlign.center,
              style: theme.textTheme.bodySmall?.copyWith(
                color: theme.colorScheme.onSurfaceVariant,
                height: 1.35,
              ),
            ),
            for (final error in errors) ...[
              const SizedBox(height: TunnSpace.md),
              _ErrorBanner(message: error),
            ],
            if (showHostKeyReset) ...[
              const SizedBox(height: TunnSpace.md),
              RelayHostKeyMismatchNotice(onResetHostKey: onResetHostKey),
            ],
          ],
        ),
      ),
    );
  }
}

/// The left-aligned brand column paired beside [_PairingPanel] on wide
/// landscape tablets and wide viewports.
class _WideHeader extends StatelessWidget {
  const _WideHeader();

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return Column(
      key: const ValueKey('onboarding-header'),
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.start,
      children: [
        const _BrandGlyphBadge(size: 64),
        const SizedBox(height: TunnSpace.xl),
        Text(
          'Pair with your room',
          style: theme.textTheme.headlineLarge?.copyWith(
            fontWeight: FontWeight.w700,
          ),
        ),
        const SizedBox(height: TunnSpace.md),
        Text(
          'Reach the machines in your tunn.sh room from this device.',
          style: theme.textTheme.bodyLarge?.copyWith(
            color: colorScheme.onSurfaceVariant,
          ),
        ),
        const SizedBox(height: TunnSpace.xl),
        const _WideFeatureRow(
          icon: Icons.terminal_rounded,
          label: 'Interactive SSH terminals across your room',
        ),
        const SizedBox(height: TunnSpace.md),
        const _WideFeatureRow(
          icon: Icons.folder_outlined,
          label: 'Browse and edit remote files over SFTP',
        ),
        const SizedBox(height: TunnSpace.md),
        const _WideFeatureRow(
          icon: Icons.verified_user_outlined,
          label: 'Key-based pairing approved in ssh tunn.sh',
        ),
      ],
    );
  }
}

/// One quiet supporting highlight in [_WideHeader] to balance the pairing card
/// on wide screens without competing with the primary pairing actions.
class _WideFeatureRow extends StatelessWidget {
  const _WideFeatureRow({required this.icon, required this.label});

  final IconData icon;
  final String label;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return Row(
      children: [
        TunnIconWell.icon(icon, size: 32),
        const SizedBox(width: TunnSpace.md),
        Expanded(
          child: Text(
            label,
            style: theme.textTheme.bodyMedium?.copyWith(
              color: colorScheme.onSurfaceVariant,
            ),
          ),
        ),
      ],
    );
  }
}

/// The one panel that holds the whole pairing flow: the steps in
/// `ssh tunn.sh` on top, a hairline, then whatever finishes them — the scan and
/// paste actions, or the pairing in flight — with any error just below.
class _PairingPanel extends StatelessWidget {
  const _PairingPanel({
    required this.errors,
    required this.actions,
    required this.showHostKeyReset,
    required this.onResetHostKey,
  });

  final List<String> errors;
  final Widget actions;
  final bool showHostKeyReset;
  final VoidCallback onResetHostKey;

  @override
  Widget build(BuildContext context) {
    return Card(
      key: const ValueKey('onboarding-panel'),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          const Padding(
            padding: EdgeInsets.fromLTRB(
              _panelPadding,
              TunnSpace.md,
              _panelPadding,
              TunnSpace.md,
            ),
            child: _PairingSteps(),
          ),
          const Divider(height: 1),
          Padding(
            padding: const EdgeInsets.all(_panelPadding),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                KeyedSubtree(
                  key: const ValueKey('onboarding-actions'),
                  child: actions,
                ),
                // Under the actions, so an error never moves the button the
                // user just tapped.
                for (final error in errors) ...[
                  const SizedBox(height: TunnSpace.md),
                  _ErrorBanner(message: error),
                ],
                if (showHostKeyReset) ...[
                  const SizedBox(height: TunnSpace.md),
                  RelayHostKeyMismatchNotice(onResetHostKey: onResetHostKey),
                ],
              ],
            ),
          ),
        ],
      ),
    );
  }
}

/// How to get a pairing link out of `ssh tunn.sh`, as three numbered steps.
class _PairingSteps extends StatelessWidget {
  const _PairingSteps();

  @override
  Widget build(BuildContext context) {
    return const Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        _Step(
          number: 1,
          parts: ['Run ', _Code('ssh tunn.sh'), ' on any machine.'],
        ),
        _Step(
          number: 2,
          parts: ['Press ', _Code('a'), ' on the devices tab and choose app.'],
        ),
        _Step(
          number: 3,
          parts: ['Scan the QR code it shows, or paste its pairing link.'],
        ),
      ],
    );
  }
}

/// One numbered step. [parts] are plain strings and inline [_Code] chips.
class _Step extends StatelessWidget {
  const _Step({required this.number, required this.parts});

  final int number;
  final List<Object> parts;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return Padding(
      padding: const EdgeInsets.symmetric(vertical: TunnSpace.sm),
      child: Row(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Container(
            width: 22,
            height: 22,
            alignment: Alignment.center,
            decoration: BoxDecoration(
              shape: BoxShape.circle,
              border: Border.all(
                color: colorScheme.primary.withValues(alpha: 0.6),
                width: 1.5,
              ),
            ),
            child: Text(
              '$number',
              style: theme.textTheme.labelSmall?.copyWith(
                color: colorScheme.primary,
                fontWeight: FontWeight.w700,
                letterSpacing: 0,
              ),
            ),
          ),
          const SizedBox(width: TunnSpace.md),
          Expanded(
            child: Text.rich(
              TextSpan(
                style: theme.textTheme.bodyMedium?.copyWith(height: 1.45),
                children: [
                  for (final part in parts)
                    if (part is _Code)
                      WidgetSpan(
                        alignment: PlaceholderAlignment.middle,
                        child: part,
                      )
                    else
                      TextSpan(text: '$part'),
                ],
              ),
            ),
          ),
        ],
      ),
    );
  }
}

/// An inline monospace chip for a command or a key the user types.
class _Code extends StatelessWidget {
  const _Code(this.text);

  final String text;

  @override
  Widget build(BuildContext context) {
    final colorScheme = Theme.of(context).colorScheme;
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 1),
      decoration: BoxDecoration(
        color: colorScheme.onSurface.withValues(alpha: 0.09),
        borderRadius: BorderRadius.circular(5),
      ),
      child: Text(
        text,
        style: TextStyle(
          fontFamily: kMonospaceFontFamily,
          fontFamilyFallback: kMonospaceFontFallback,
          fontSize: 13.5,
          color: colorScheme.primary,
        ),
      ),
    );
  }
}

/// Scan (where there is a camera) over paste; with no camera, paste is the
/// one filled action.
class _PairingButtons extends StatelessWidget {
  const _PairingButtons({
    required this.scanner,
    required this.onScan,
    required this.onPaste,
  });

  final PairingQrScanner? scanner;
  final Future<void> Function() onScan;
  final Future<void> Function() onPaste;

  @override
  Widget build(BuildContext context) {
    if (scanner == null) {
      return FilledButton.icon(
        onPressed: () => unawaited(onPaste()),
        icon: const Icon(Icons.content_paste_rounded),
        label: const Text('Paste pairing link'),
      );
    }
    return Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        FilledButton.icon(
          onPressed: () => unawaited(onScan()),
          icon: const Icon(Icons.qr_code_scanner_rounded),
          label: const Text('Scan QR code'),
        ),
        const SizedBox(height: TunnSpace.sm),
        OutlinedButton.icon(
          style: _secondaryStyle(context),
          onPressed: () => unawaited(onPaste()),
          icon: const Icon(Icons.content_paste_rounded),
          label: const Text('Paste pairing link'),
        ),
      ],
    );
  }
}

/// A pairing or room error, set off under the actions it blocked.
class _ErrorBanner extends StatelessWidget {
  const _ErrorBanner({required this.message});

  final String message;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final error = theme.colorScheme.error;
    return Container(
      padding: const EdgeInsets.all(TunnSpace.md),
      decoration: BoxDecoration(
        color: error.withValues(alpha: 0.10),
        borderRadius: BorderRadius.circular(TunnRadius.control),
      ),
      child: Row(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Icon(Icons.error_outline_rounded, size: 18, color: error),
          const SizedBox(width: TunnSpace.sm),
          Expanded(
            child: Text(
              message,
              style: theme.textTheme.bodyMedium?.copyWith(
                color: error,
                height: 1.35,
              ),
            ),
          ),
        ],
      ),
    );
  }
}

/// A spinner and one line, in the slot the buttons occupy.
class _StatusLine extends StatelessWidget {
  const _StatusLine(this.label);

  final String label;

  @override
  Widget build(BuildContext context) {
    return Row(
      children: [
        const SizedBox.square(
          dimension: 18,
          child: CircularProgressIndicator(strokeWidth: 2),
        ),
        const SizedBox(width: TunnSpace.md),
        Expanded(
          child: Text(label, style: Theme.of(context).textTheme.titleSmall),
        ),
      ],
    );
  }
}

/// The room fetch that follows a pairing.
class _ConnectingStatus extends StatelessWidget {
  const _ConnectingStatus();

  @override
  Widget build(BuildContext context) {
    return const SizedBox(
      key: ValueKey('onboarding-connecting'),
      height: 50,
      child: _StatusLine('Connecting to your room…'),
    );
  }
}

/// The pairing in flight: reaching the relay, then waiting for the admin's
/// approval with the fingerprint to compare against the TUI prompt.
class _PairingStatus extends StatelessWidget {
  const _PairingStatus({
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
    return Column(
      key: const ValueKey('onboarding-pairing'),
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        _StatusLine(
          pending
              ? 'Waiting for approval in ssh tunn.sh…'
              : 'Connecting to the relay…',
        ),
        if (pending && fp.isNotEmpty) ...[
          const SizedBox(height: TunnSpace.lg),
          Text(
            'Approve only if ssh tunn.sh shows this fingerprint:',
            style: theme.textTheme.bodySmall,
          ),
          const SizedBox(height: TunnSpace.sm),
          Container(
            padding: const EdgeInsets.symmetric(
              horizontal: TunnSpace.md,
              vertical: TunnSpace.sm + 2,
            ),
            decoration: BoxDecoration(
              color: colorScheme.onSurface.withValues(alpha: 0.06),
              borderRadius: BorderRadius.circular(TunnRadius.well),
            ),
            child: SelectableText(
              fp,
              style: TextStyle(
                fontFamily: kMonospaceFontFamily,
                fontFamilyFallback: kMonospaceFontFallback,
                fontSize: 12.5,
                height: 1.4,
                color: colorScheme.onSurface,
              ),
            ),
          ),
        ],
        const SizedBox(height: TunnSpace.lg),
        OutlinedButton(
          style: _secondaryStyle(context),
          onPressed: onCancel,
          child: const Text('Cancel'),
        ),
      ],
    );
  }
}

/// The way in for someone with no room yet: a tappable row under the panel,
/// on the panel's inner edge and quieter than the pairing actions.
class _DemoEntry extends StatelessWidget {
  const _DemoEntry({required this.onOpenDemo});

  final VoidCallback onOpenDemo;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return Card(
      key: const ValueKey('onboarding-demo'),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: onOpenDemo,
        child: Padding(
          padding: const EdgeInsets.fromLTRB(
            _panelPadding,
            TunnSpace.md,
            TunnSpace.md,
            TunnSpace.md,
          ),
          child: Row(
            children: [
              TunnIconWell.icon(
                Icons.play_arrow_rounded,
                tint: colorScheme.primary,
              ),
              const SizedBox(width: TunnSpace.md),
              Expanded(
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Text('Try the demo', style: theme.textTheme.titleSmall),
                    const SizedBox(height: 2),
                    Text(
                      'No room yet? A local terminal and files, offline.',
                      style: theme.textTheme.bodySmall,
                    ),
                  ],
                ),
              ),
              const SizedBox(width: TunnSpace.sm),
              Icon(
                Icons.chevron_right_rounded,
                color: colorScheme.onSurfaceVariant,
              ),
            ],
          ),
        ),
      ),
    );
  }
}
