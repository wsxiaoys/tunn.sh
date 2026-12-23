import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';

/// Opens the modal bottom sheet for adding a computer (node) to the room.
Future<void> showAddComputerSheet(
  BuildContext context, {
  required RoomManagementController controller,
  ValueChanged<String>? onShare,
}) {
  return showModalBottomSheet<void>(
    context: context,
    isScrollControlled: true,
    useSafeArea: true,
    showDragHandle: true,
    builder: (context) =>
        AddComputerSheet(controller: controller, onShare: onShare),
  );
}

/// Opens the modal bottom sheet for adding a client device (app pairing or
/// standalone SSH public key) to the room.
Future<void> showAddDeviceSheet(
  BuildContext context, {
  required RoomManagementController controller,
  ValueChanged<String>? onShare,
}) {
  return showModalBottomSheet<void>(
    context: context,
    isScrollControlled: true,
    useSafeArea: true,
    showDragHandle: true,
    builder: (context) =>
        AddDeviceSheet(controller: controller, onShare: onShare),
  );
}

String _formatCountdown(DateTime expiresAt, DateTime now) {
  final remaining = expiresAt.difference(now);
  if (remaining <= Duration.zero) {
    return '00:00';
  }
  final totalSeconds = remaining.inSeconds;
  final minutes = (totalSeconds ~/ 60).toString().padLeft(2, '0');
  final seconds = (totalSeconds % 60).toString().padLeft(2, '0');
  return '$minutes:$seconds';
}

/// Modal sheet for enrolling a computer (node) via a one-time invite command
/// and approving its incoming connection request.
class AddComputerSheet extends StatefulWidget {
  const AddComputerSheet({
    required this.controller,
    this.onShare,
    super.key,
  });

  final RoomManagementController controller;
  final ValueChanged<String>? onShare;

  @override
  State<AddComputerSheet> createState() => _AddComputerSheetState();
}

class _AddComputerSheetState extends State<AddComputerSheet> {
  final TextEditingController _nameController = TextEditingController();
  Timer? _countdownTimer;
  String? _lastClaimFingerprint;

  @override
  void initState() {
    super.initState();
    final active = widget.controller.activeInvite;
    if (active == null || active.kind != InviteKind.node) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted) return;
        final current = widget.controller.activeInvite;
        if (current == null || current.kind != InviteKind.node) {
          unawaited(widget.controller.startInvite(InviteKind.node));
        }
      });
    } else {
      _syncClaimName(active.pendingClaim);
    }
    widget.controller.addListener(_onControllerChanged);
    _countdownTimer = Timer.periodic(const Duration(seconds: 1), (_) {
      if (mounted) setState(() {});
    });
  }

  @override
  void didUpdateWidget(covariant AddComputerSheet oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.controller != widget.controller) {
      oldWidget.controller.removeListener(_onControllerChanged);
      widget.controller.addListener(_onControllerChanged);
      _syncClaimName(widget.controller.activeInvite?.pendingClaim);
    }
  }

  @override
  void dispose() {
    widget.controller.removeListener(_onControllerChanged);
    _countdownTimer?.cancel();
    _nameController.dispose();
    super.dispose();
  }

  void _onControllerChanged() {
    _syncClaimName(widget.controller.activeInvite?.pendingClaim);
  }

  void _syncClaimName(InviteClaim? claim) {
    if (claim == null) {
      _lastClaimFingerprint = null;
      return;
    }
    if (claim.fingerprint != _lastClaimFingerprint) {
      _lastClaimFingerprint = claim.fingerprint;
      _nameController.text = claim.suggestedName;
    }
  }

  Future<void> _copy(String text) async {
    await Clipboard.setData(ClipboardData(text: text));
    if (!mounted) return;
    showTunnToast(context, 'Command copied');
  }

  Future<void> _share(String text) async {
    final handler = widget.onShare;
    if (handler != null) {
      handler(text);
      return;
    }
    await Clipboard.setData(ClipboardData(text: text));
    if (!mounted) return;
    showTunnToast(context, 'Command ready to share');
  }

  Future<void> _approve() async {
    final name = _nameController.text.trim();
    final messenger = ScaffoldMessenger.maybeOf(context);
    final ok = await widget.controller.approveInvite(name: name);
    if (!mounted || !ok) return;
    Navigator.of(context).pop();
    showTunnToastForMessenger(messenger, 'Added $name to the room');
  }

  Future<void> _deny() async {
    await widget.controller.denyInvite();
    if (!mounted) return;
    showTunnToast(context, 'Connection request denied');
  }

  Future<void> _cancelInvite() async {
    final messenger = ScaffoldMessenger.maybeOf(context);
    await widget.controller.cancelInvite();
    if (!mounted) return;
    Navigator.of(context).pop();
    showTunnToastForMessenger(messenger, 'Invite cancelled');
  }

  @override
  Widget build(BuildContext context) {
    final bottomInset = MediaQuery.viewInsetsOf(context).bottom;
    return ListenableBuilder(
      listenable: widget.controller,
      builder: (context, _) {
        final invite = widget.controller.activeInvite;
        final isNodeInvite = invite != null && invite.kind == InviteKind.node;
        final claim = isNodeInvite ? invite.pendingClaim : null;
        return SingleChildScrollView(
          padding: EdgeInsets.fromLTRB(
            TunnSpace.lg,
            TunnSpace.xs,
            TunnSpace.lg,
            TunnSpace.xl + bottomInset,
          ),
          child: claim != null
              ? _PendingApprovalBody(
                  key: const ValueKey('add-computer-approval'),
                  title: 'Add a computer',
                  nameLabel: 'Node name',
                  nameController: _nameController,
                  claim: claim,
                  verifyHint:
                      'Verify this fingerprint matches the one printed on '
                      'your computer before approving.',
                  busy: widget.controller.busy,
                  errorMessage: widget.controller.errorMessage,
                  onApprove: () => unawaited(_approve()),
                  onDeny: () => unawaited(_deny()),
                )
              : _buildWaitingBody(context, isNodeInvite ? invite : null),
        );
      },
    );
  }

  Widget _buildWaitingBody(BuildContext context, ActiveInvite? invite) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final countdown = invite == null
        ? '--:--'
        : _formatCountdown(invite.expiresAt, widget.controller.clock());
    final command = invite?.commandOrLink ?? '';
    return Column(
      key: const ValueKey('add-computer-waiting'),
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Row(
          children: [
            Expanded(
              child: Text(
                'Add a computer',
                style: theme.textTheme.titleLarge?.copyWith(
                  fontWeight: FontWeight.w700,
                ),
              ),
            ),
            _CountdownChip(
              key: const ValueKey('add-computer-countdown'),
              text: countdown,
            ),
          ],
        ),
        const SizedBox(height: TunnSpace.sm),
        Text(
          'Run this command on the computer you want to reach:',
          style: theme.textTheme.bodyMedium?.copyWith(
            color: scheme.onSurfaceVariant,
          ),
        ),
        const SizedBox(height: TunnSpace.md),
        _MonospaceWell(
          key: const ValueKey('add-computer-command'),
          text: command.isEmpty ? 'Generating invite…' : command,
        ),
        const SizedBox(height: TunnSpace.md),
        Row(
          children: [
            Expanded(
              child: FilledButton.icon(
                key: const ValueKey('add-computer-copy'),
                onPressed: command.isEmpty
                    ? null
                    : () => unawaited(_copy(command)),
                icon: const Icon(Icons.copy_rounded, size: 18),
                label: const Text('Copy command'),
              ),
            ),
            const SizedBox(width: TunnSpace.sm),
            OutlinedButton.icon(
              key: const ValueKey('add-computer-share'),
              onPressed: command.isEmpty
                  ? null
                  : () => unawaited(_share(command)),
              icon: const Icon(Icons.ios_share_rounded, size: 18),
              label: const Text('Share…'),
            ),
          ],
        ),
        const SizedBox(height: TunnSpace.lg),
        const _WaitingStatusRow('Waiting for your computer to connect…'),
        const SizedBox(height: TunnSpace.lg),
        const Divider(height: 1),
        const SizedBox(height: TunnSpace.md),
        Row(
          children: [
            Expanded(
              child: OutlinedButton(
                key: const ValueKey('add-computer-minimize'),
                onPressed: () => Navigator.of(context).pop(),
                child: const Text('Minimize'),
              ),
            ),
            const SizedBox(width: TunnSpace.sm),
            Expanded(
              child: TextButton(
                key: const ValueKey('add-computer-cancel'),
                style: TextButton.styleFrom(foregroundColor: scheme.error),
                onPressed: widget.controller.busy
                    ? null
                    : () => unawaited(_cancelInvite()),
                child: const Text('Cancel invite'),
              ),
            ),
          ],
        ),
      ],
    );
  }
}

enum _AddDeviceTab { pairApp, sshKey }

/// Modal sheet for adding a client device either by app pairing (QR / link)
/// or by pasting a raw OpenSSH public key.
class AddDeviceSheet extends StatefulWidget {
  const AddDeviceSheet({
    required this.controller,
    this.onShare,
    super.key,
  });

  final RoomManagementController controller;
  final ValueChanged<String>? onShare;

  @override
  State<AddDeviceSheet> createState() => _AddDeviceSheetState();
}

class _AddDeviceSheetState extends State<AddDeviceSheet> {
  _AddDeviceTab _tab = _AddDeviceTab.pairApp;
  final TextEditingController _claimNameController = TextEditingController();
  final TextEditingController _sshKeyController = TextEditingController();
  final TextEditingController _sshNameController = TextEditingController();
  Timer? _countdownTimer;
  String? _lastClaimFingerprint;

  @override
  void initState() {
    super.initState();
    final active = widget.controller.activeInvite;
    if (active == null || active.kind != InviteKind.device) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted) return;
        final current = widget.controller.activeInvite;
        if (current == null || current.kind != InviteKind.device) {
          unawaited(widget.controller.startInvite(InviteKind.device));
        }
      });
    } else {
      _syncClaimName(active.pendingClaim);
    }
    widget.controller.addListener(_onControllerChanged);
    _countdownTimer = Timer.periodic(const Duration(seconds: 1), (_) {
      if (mounted) setState(() {});
    });
  }

  @override
  void didUpdateWidget(covariant AddDeviceSheet oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.controller != widget.controller) {
      oldWidget.controller.removeListener(_onControllerChanged);
      widget.controller.addListener(_onControllerChanged);
      _syncClaimName(widget.controller.activeInvite?.pendingClaim);
    }
  }

  @override
  void dispose() {
    widget.controller.removeListener(_onControllerChanged);
    _countdownTimer?.cancel();
    _claimNameController.dispose();
    _sshKeyController.dispose();
    _sshNameController.dispose();
    super.dispose();
  }

  void _onControllerChanged() {
    _syncClaimName(widget.controller.activeInvite?.pendingClaim);
  }

  void _syncClaimName(InviteClaim? claim) {
    if (claim == null) {
      _lastClaimFingerprint = null;
      return;
    }
    if (claim.fingerprint != _lastClaimFingerprint) {
      _lastClaimFingerprint = claim.fingerprint;
      _claimNameController.text = claim.suggestedName;
    }
  }

  Future<void> _copyLink(String link) async {
    await Clipboard.setData(ClipboardData(text: link));
    if (!mounted) return;
    showTunnToast(context, 'Pairing link copied');
  }

  Future<void> _shareLink(String link) async {
    final handler = widget.onShare;
    if (handler != null) {
      handler(link);
      return;
    }
    await Clipboard.setData(ClipboardData(text: link));
    if (!mounted) return;
    showTunnToast(context, 'Pairing link ready to share');
  }

  Future<void> _approveDevice() async {
    final name = _claimNameController.text.trim();
    final messenger = ScaffoldMessenger.maybeOf(context);
    final ok = await widget.controller.approveInvite(name: name);
    if (!mounted || !ok) return;
    Navigator.of(context).pop();
    showTunnToastForMessenger(messenger, 'Paired $name');
  }

  Future<void> _denyDevice() async {
    await widget.controller.denyInvite();
    if (!mounted) return;
    showTunnToast(context, 'Pairing request denied');
  }

  Future<void> _cancelInvite() async {
    final messenger = ScaffoldMessenger.maybeOf(context);
    await widget.controller.cancelInvite();
    if (!mounted) return;
    Navigator.of(context).pop();
    showTunnToastForMessenger(messenger, 'Invite cancelled');
  }

  Future<void> _addSshKey() async {
    final messenger = ScaffoldMessenger.maybeOf(context);
    final ok = await widget.controller.addSshKey(
      publicKey: _sshKeyController.text,
      name: _sshNameController.text,
    );
    if (!mounted || !ok) return;
    Navigator.of(context).pop();
    showTunnToastForMessenger(messenger, 'SSH key added');
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final bottomInset = MediaQuery.viewInsetsOf(context).bottom;
    return ListenableBuilder(
      listenable: widget.controller,
      builder: (context, _) {
        final invite = widget.controller.activeInvite;
        final isDeviceInvite =
            invite != null && invite.kind == InviteKind.device;
        final claim = isDeviceInvite ? invite.pendingClaim : null;
        return SingleChildScrollView(
          padding: EdgeInsets.fromLTRB(
            TunnSpace.lg,
            TunnSpace.xs,
            TunnSpace.lg,
            TunnSpace.xl + bottomInset,
          ),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              Row(
                children: [
                  Expanded(
                    child: Text(
                      'Add a device',
                      style: theme.textTheme.titleLarge?.copyWith(
                        fontWeight: FontWeight.w700,
                      ),
                    ),
                  ),
                  if (_tab == _AddDeviceTab.pairApp &&
                      isDeviceInvite &&
                      claim == null)
                    _CountdownChip(
                      key: const ValueKey('add-device-countdown'),
                      text: _formatCountdown(
                        invite.expiresAt,
                        widget.controller.clock(),
                      ),
                    ),
                ],
              ),
              const SizedBox(height: TunnSpace.md),
              SegmentedButton<_AddDeviceTab>(
                key: const ValueKey('add-device-tabs'),
                segments: const <ButtonSegment<_AddDeviceTab>>[
                  ButtonSegment<_AddDeviceTab>(
                    value: _AddDeviceTab.pairApp,
                    icon: Icon(Icons.qr_code_2_rounded, size: 18),
                    label: Text('Pair app'),
                  ),
                  ButtonSegment<_AddDeviceTab>(
                    value: _AddDeviceTab.sshKey,
                    icon: Icon(Icons.key_rounded, size: 18),
                    label: Text('SSH key'),
                  ),
                ],
                selected: <_AddDeviceTab>{_tab},
                onSelectionChanged: (selection) {
                  widget.controller.clearError();
                  setState(() => _tab = selection.first);
                },
              ),
              const SizedBox(height: TunnSpace.lg),
              if (_tab == _AddDeviceTab.pairApp)
                claim != null
                    ? _PendingApprovalBody(
                        key: const ValueKey('add-device-approval'),
                        nameLabel: 'Device name',
                        nameController: _claimNameController,
                        claim: claim,
                        verifyHint:
                            'Confirm this fingerprint matches the one shown on '
                            'the device you are pairing.',
                        busy: widget.controller.busy,
                        errorMessage: widget.controller.errorMessage,
                        onApprove: () => unawaited(_approveDevice()),
                        onDeny: () => unawaited(_denyDevice()),
                      )
                    : _buildPairAppWaiting(
                        context,
                        isDeviceInvite ? invite : null,
                      )
              else
                _buildSshKeyForm(context),
            ],
          ),
        );
      },
    );
  }

  Widget _buildPairAppWaiting(BuildContext context, ActiveInvite? invite) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final link = invite?.commandOrLink ?? '';
    return Column(
      key: const ValueKey('add-device-pair-waiting'),
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Center(
          child: Container(
            key: const ValueKey('add-device-qr-plate'),
            padding: const EdgeInsets.all(TunnSpace.md),
            decoration: BoxDecoration(
              color: Colors.white,
              borderRadius: BorderRadius.circular(TunnRadius.tile),
              border: Border.all(
                color: scheme.onSurface.withValues(alpha: 0.12),
              ),
            ),
            child: SizedBox.square(
              dimension: 172,
              child: CustomPaint(
                painter: _DeterministicQrPainter(
                  seed: link.isEmpty ? 'tunn.sh-pair' : link,
                ),
              ),
            ),
          ),
        ),
        const SizedBox(height: TunnSpace.md),
        Container(
          key: const ValueKey('add-device-link-chip'),
          padding: const EdgeInsets.symmetric(
            horizontal: TunnSpace.md,
            vertical: TunnSpace.sm,
          ),
          decoration: BoxDecoration(
            color: scheme.onSurface.withValues(alpha: 0.06),
            borderRadius: BorderRadius.circular(TunnRadius.pill),
          ),
          child: Row(
            children: [
              Icon(
                Icons.link_rounded,
                size: 16,
                color: scheme.onSurfaceVariant,
              ),
              const SizedBox(width: TunnSpace.sm),
              Expanded(
                child: Text(
                  link.isEmpty ? 'Generating pairing link…' : link,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    fontFamily: kMonospaceFontFamily,
                    fontFamilyFallback: kMonospaceFontFallback,
                    fontSize: 12,
                    color: scheme.onSurface,
                  ),
                ),
              ),
            ],
          ),
        ),
        const SizedBox(height: TunnSpace.md),
        Row(
          children: [
            Expanded(
              child: FilledButton.icon(
                key: const ValueKey('add-device-copy'),
                onPressed: link.isEmpty
                    ? null
                    : () => unawaited(_copyLink(link)),
                icon: const Icon(Icons.copy_rounded, size: 18),
                label: const Text('Copy link'),
              ),
            ),
            const SizedBox(width: TunnSpace.sm),
            OutlinedButton.icon(
              key: const ValueKey('add-device-share'),
              onPressed: link.isEmpty
                  ? null
                  : () => unawaited(_shareLink(link)),
              icon: const Icon(Icons.ios_share_rounded, size: 18),
              label: const Text('Share…'),
            ),
          ],
        ),
        const SizedBox(height: TunnSpace.lg),
        const _WaitingStatusRow('Waiting for the other device to scan…'),
        const SizedBox(height: TunnSpace.lg),
        const Divider(height: 1),
        const SizedBox(height: TunnSpace.md),
        Row(
          children: [
            Expanded(
              child: OutlinedButton(
                key: const ValueKey('add-device-minimize'),
                onPressed: () => Navigator.of(context).pop(),
                child: const Text('Minimize'),
              ),
            ),
            const SizedBox(width: TunnSpace.sm),
            Expanded(
              child: TextButton(
                key: const ValueKey('add-device-cancel'),
                style: TextButton.styleFrom(foregroundColor: scheme.error),
                onPressed: widget.controller.busy
                    ? null
                    : () => unawaited(_cancelInvite()),
                child: const Text('Cancel invite'),
              ),
            ),
          ],
        ),
      ],
    );
  }

  Widget _buildSshKeyForm(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final error = widget.controller.errorMessage;
    return Column(
      key: const ValueKey('add-device-ssh-form'),
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Text(
          'Paste an OpenSSH public key to authorize a workstation or CLI client.',
          style: theme.textTheme.bodyMedium?.copyWith(
            color: scheme.onSurfaceVariant,
          ),
        ),
        const SizedBox(height: TunnSpace.md),
        TextField(
          key: const ValueKey('add-device-ssh-key-input'),
          controller: _sshKeyController,
          minLines: 3,
          maxLines: 5,
          style: const TextStyle(
            fontFamily: kMonospaceFontFamily,
            fontFamilyFallback: kMonospaceFontFallback,
            fontSize: 12.5,
          ),
          decoration: const InputDecoration(
            labelText: 'Public key',
            hintText: 'ssh-ed25519 AAAA…',
            alignLabelWithHint: true,
            border: OutlineInputBorder(),
          ),
        ),
        const SizedBox(height: TunnSpace.md),
        TextField(
          key: const ValueKey('add-device-ssh-name-input'),
          controller: _sshNameController,
          textInputAction: TextInputAction.done,
          decoration: const InputDecoration(
            labelText: 'Device name (optional)',
            hintText: 'e.g. laptop-2',
            border: OutlineInputBorder(),
          ),
        ),
        if (error != null) ...[
          const SizedBox(height: TunnSpace.sm),
          Text(
            error,
            style: theme.textTheme.bodySmall?.copyWith(color: scheme.error),
          ),
        ],
        const SizedBox(height: TunnSpace.lg),
        FilledButton.icon(
          key: const ValueKey('add-device-ssh-submit'),
          onPressed: widget.controller.busy
              ? null
              : () => unawaited(_addSshKey()),
          icon: const Icon(Icons.add_rounded, size: 18),
          label: const Text('Add device'),
        ),
      ],
    );
  }
}

class _PendingApprovalBody extends StatelessWidget {
  const _PendingApprovalBody({
    required this.nameLabel,
    required this.nameController,
    required this.claim,
    required this.verifyHint,
    required this.busy,
    required this.errorMessage,
    required this.onApprove,
    required this.onDeny,
    this.title,
    super.key,
  });

  final String? title;
  final String nameLabel;
  final TextEditingController nameController;
  final InviteClaim claim;
  final String verifyHint;
  final bool busy;
  final String? errorMessage;
  final VoidCallback onApprove;
  final VoidCallback onDeny;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        if (title != null) ...[
          Text(
            title!,
            style: theme.textTheme.titleLarge?.copyWith(
              fontWeight: FontWeight.w700,
            ),
          ),
          const SizedBox(height: TunnSpace.sm),
        ],
        Align(
          alignment: Alignment.centerLeft,
          child: TunnStatusPill(
            label: 'Connection request',
            color: scheme.primary,
            icon: Icons.verified_user_outlined,
          ),
        ),
        const SizedBox(height: TunnSpace.md),
        TextField(
          key: const ValueKey('invite-approval-name-input'),
          controller: nameController,
          decoration: InputDecoration(
            labelText: nameLabel,
            border: const OutlineInputBorder(),
          ),
        ),
        const SizedBox(height: TunnSpace.md),
        Card(
          elevation: 0,
          color: scheme.surfaceContainerHighest,
          margin: EdgeInsets.zero,
          child: Padding(
            padding: const EdgeInsets.all(TunnSpace.md),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                const TunnSectionLabel('SHA-256 fingerprint'),
                const SizedBox(height: TunnSpace.xs),
                SelectableText(
                  claim.fingerprint,
                  key: const ValueKey('invite-approval-fingerprint'),
                  style: TextStyle(
                    fontFamily: kMonospaceFontFamily,
                    fontFamilyFallback: kMonospaceFontFallback,
                    fontSize: 12.5,
                    height: 1.4,
                    color: scheme.onSurface,
                  ),
                ),
                const SizedBox(height: TunnSpace.sm),
                Text(
                  verifyHint,
                  style: theme.textTheme.bodySmall?.copyWith(
                    color: scheme.onSurfaceVariant,
                  ),
                ),
              ],
            ),
          ),
        ),
        if (errorMessage != null) ...[
          const SizedBox(height: TunnSpace.sm),
          Text(
            errorMessage!,
            style: theme.textTheme.bodySmall?.copyWith(color: scheme.error),
          ),
        ],
        const SizedBox(height: TunnSpace.lg),
        Row(
          children: [
            Expanded(
              child: OutlinedButton(
                key: const ValueKey('invite-approval-deny'),
                onPressed: busy ? null : onDeny,
                child: const Text('Deny'),
              ),
            ),
            const SizedBox(width: TunnSpace.sm),
            Expanded(
              child: FilledButton(
                key: const ValueKey('invite-approval-approve'),
                onPressed: busy ? null : onApprove,
                child: const Text('Approve'),
              ),
            ),
          ],
        ),
      ],
    );
  }
}

class _CountdownChip extends StatelessWidget {
  const _CountdownChip({required this.text, super.key});

  final String text;

  @override
  Widget build(BuildContext context) {
    final scheme = Theme.of(context).colorScheme;
    return Container(
      padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 5),
      decoration: BoxDecoration(
        color: scheme.onSurface.withValues(alpha: 0.08),
        borderRadius: BorderRadius.circular(TunnRadius.pill),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          Icon(
            Icons.timer_outlined,
            size: 14,
            color: scheme.onSurfaceVariant,
          ),
          const SizedBox(width: 4),
          Text(
            text,
            style: TextStyle(
              fontFamily: kMonospaceFontFamily,
              fontFamilyFallback: kMonospaceFontFallback,
              fontSize: 12,
              fontWeight: FontWeight.w600,
              color: scheme.onSurface,
            ),
          ),
        ],
      ),
    );
  }
}

class _MonospaceWell extends StatelessWidget {
  const _MonospaceWell({required this.text, super.key});

  final String text;

  @override
  Widget build(BuildContext context) {
    final scheme = Theme.of(context).colorScheme;
    return Container(
      padding: const EdgeInsets.all(TunnSpace.md),
      decoration: BoxDecoration(
        color: scheme.onSurface.withValues(alpha: 0.06),
        borderRadius: BorderRadius.circular(TunnRadius.control),
        border: Border.all(color: scheme.onSurface.withValues(alpha: 0.10)),
      ),
      child: SelectableText(
        text,
        style: TextStyle(
          fontFamily: kMonospaceFontFamily,
          fontFamilyFallback: kMonospaceFontFallback,
          fontSize: 13,
          height: 1.4,
          color: scheme.onSurface,
        ),
      ),
    );
  }
}

class _WaitingStatusRow extends StatelessWidget {
  const _WaitingStatusRow(this.label);

  final String label;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Row(
      children: [
        const SizedBox.square(
          dimension: 16,
          child: CircularProgressIndicator(strokeWidth: 2),
        ),
        const SizedBox(width: TunnSpace.md),
        Expanded(
          child: Text(
            label,
            style: theme.textTheme.bodyMedium?.copyWith(
              color: theme.colorScheme.onSurfaceVariant,
            ),
          ),
        ),
      ],
    );
  }
}

/// Deterministic QR-like preview matrix drawn without external dependencies.
/// Renders standard 7×7 finder patterns in three corners, timing tracks, and
/// repeatable data modules hashed from [seed].
class _DeterministicQrPainter extends CustomPainter {
  const _DeterministicQrPainter({required this.seed});

  final String seed;

  static const int _modules = 25;

  @override
  void paint(Canvas canvas, Size size) {
    final cell = size.width / _modules;
    final dark = Paint()..color = const Color(0xFF111111);

    void drawFinder(int ox, int oy) {
      for (var y = 0; y < 7; y++) {
        for (var x = 0; x < 7; x++) {
          final isOuter = x == 0 || y == 0 || x == 6 || y == 6;
          final isInner = x >= 2 && x <= 4 && y >= 2 && y <= 4;
          if (isOuter || isInner) {
            canvas.drawRect(
              Rect.fromLTWH((ox + x) * cell, (oy + y) * cell, cell, cell),
              dark,
            );
          }
        }
      }
    }

    drawFinder(0, 0);
    drawFinder(_modules - 7, 0);
    drawFinder(0, _modules - 7);

    var state = 0x811c9dc5;
    for (final unit in seed.codeUnits) {
      state ^= unit;
      state = (state * 0x01000193) & 0x7fffffff;
    }

    bool inReserved(int x, int y) {
      final topLeft = x < 8 && y < 8;
      final topRight = x >= _modules - 8 && y < 8;
      final bottomLeft = x < 8 && y >= _modules - 8;
      final timing = x == 6 || y == 6;
      return topLeft || topRight || bottomLeft || timing;
    }

    for (var i = 8; i < _modules - 8; i++) {
      if (i.isEven) {
        canvas.drawRect(Rect.fromLTWH(i * cell, 6 * cell, cell, cell), dark);
        canvas.drawRect(Rect.fromLTWH(6 * cell, i * cell, cell, cell), dark);
      }
    }

    for (var y = 0; y < _modules; y++) {
      for (var x = 0; x < _modules; x++) {
        if (inReserved(x, y)) continue;
        state = ((state * 1103515245) + 12345) & 0x7fffffff;
        if ((state >> 16).isOdd) {
          canvas.drawRect(Rect.fromLTWH(x * cell, y * cell, cell, cell), dark);
        }
      }
    }
  }

  @override
  bool shouldRepaint(_DeterministicQrPainter oldDelegate) =>
      oldDelegate.seed != seed;
}
