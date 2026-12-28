import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:qr/qr.dart';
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
    isDismissible: false,
    enableDrag: false,
    showDragHandle: false,
    builder: (context) => PopScope(
      canPop: false,
      child: AddComputerSheet(controller: controller, onShare: onShare),
    ),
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
    isDismissible: false,
    enableDrag: false,
    showDragHandle: false,
    builder: (context) => PopScope(
      canPop: false,
      child: AddDeviceSheet(controller: controller, onShare: onShare),
    ),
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
  String? _lastClaimFingerprint;
  bool _restricted = true;
  bool _closingFromAction = false;
  bool _cancelFailed = false;

  @override
  void initState() {
    super.initState();
    // Discard any terminal notice left over from an earlier invite so opening
    // this sheet cannot immediately pop it.
    widget.controller.takeInviteNotice();
    widget.controller.registerInviteView();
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
  }

  @override
  void didUpdateWidget(covariant AddComputerSheet oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.controller != widget.controller) {
      oldWidget.controller.removeListener(_onControllerChanged);
      oldWidget.controller.unregisterInviteView();
      widget.controller.registerInviteView();
      widget.controller.addListener(_onControllerChanged);
      _syncClaimName(widget.controller.activeInvite?.pendingClaim);
    }
  }

  @override
  void dispose() {
    widget.controller.removeListener(_onControllerChanged);
    widget.controller.unregisterInviteView();
    _nameController.dispose();
    super.dispose();
  }

  void _onControllerChanged() {
    _syncClaimName(widget.controller.activeInvite?.pendingClaim);
    if (_closingFromAction || !mounted) return;
    final notice = widget.controller.takeInviteNotice();
    if (notice != null) {
      final messenger = ScaffoldMessenger.maybeOf(context);
      Navigator.of(context).pop();
      showTunnToastForMessenger(messenger, notice);
    }
  }

  void _syncClaimName(InviteClaim? claim) {
    if (claim == null) {
      _lastClaimFingerprint = null;
      _restricted = true;
      return;
    }
    if (claim.fingerprint != _lastClaimFingerprint) {
      _lastClaimFingerprint = claim.fingerprint;
      _nameController.text = claim.suggestedName;
      _restricted = true;
    }
  }

  Future<void> _copy(String text) async {
    await Clipboard.setData(ClipboardData(text: text));
    if (!mounted) return;
    showTunnToast(context, 'Command copied');
  }

  void _share(String text) {
    widget.onShare?.call(text);
  }

  Future<void> _approve() async {
    final name = _nameController.text.trim();
    final messenger = ScaffoldMessenger.maybeOf(context);
    _closingFromAction = true;
    try {
      final ok = await widget.controller.approveInvite(
        name: name,
        restricted: _restricted,
      );
      if (!mounted || !ok) return;
      widget.controller.takeInviteNotice();
      Navigator.of(context).pop();
      showTunnToastForMessenger(messenger, 'Added $name to the room');
    } finally {
      _closingFromAction = false;
    }
  }

  Future<void> _deny() async {
    final messenger = ScaffoldMessenger.maybeOf(context);
    _closingFromAction = true;
    try {
      final ok = await widget.controller.denyInvite();
      if (!mounted || !ok) return;
      widget.controller.takeInviteNotice();
      Navigator.of(context).pop();
      showTunnToastForMessenger(messenger, 'Connection request denied');
    } finally {
      _closingFromAction = false;
    }
  }

  Future<void> _cancelInvite() async {
    final messenger = ScaffoldMessenger.maybeOf(context);
    final hadActiveInvite = widget.controller.activeInvite != null;
    _closingFromAction = true;
    try {
      final ok = await widget.controller.cancelInvite();
      if (!mounted) return;
      if (!ok) {
        setState(() => _cancelFailed = true);
        return;
      }
      widget.controller.takeInviteNotice();
      Navigator.of(context).pop();
      if (hadActiveInvite) {
        showTunnToastForMessenger(messenger, 'Invite cancelled');
      }
    } finally {
      _closingFromAction = false;
    }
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
            TunnSpace.lg,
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
                  extraControl: SwitchListTile(
                    key: const ValueKey('invite-approval-restricted'),
                    contentPadding: EdgeInsets.zero,
                    title: const Text('Restricted'),
                    subtitle: const Text(
                      'Only accepts inbound connections; cannot dial other nodes.',
                    ),
                    value: _restricted,
                    onChanged: widget.controller.busy
                        ? null
                        : (value) => setState(() => _restricted = value),
                  ),
                  busy: widget.controller.busy,
                  errorMessage: widget.controller.errorMessage,
                  onApprove: () => unawaited(_approve()),
                  onDeny: () => unawaited(_deny()),
                  onDismissAfterError: () => Navigator.of(context).pop(),
                )
              : _buildWaitingBody(context, isNodeInvite ? invite : null),
        );
      },
    );
  }

  Widget _buildWaitingBody(BuildContext context, ActiveInvite? invite) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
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
              expiresAt: invite?.expiresAt,
              clock: widget.controller.clock,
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
            if (widget.onShare != null) ...[
              const SizedBox(width: TunnSpace.sm),
              OutlinedButton.icon(
                key: const ValueKey('add-computer-share'),
                onPressed: command.isEmpty ? null : () => _share(command),
                icon: const Icon(Icons.ios_share_rounded, size: 18),
                label: const Text('Share…'),
              ),
            ],
          ],
        ),
        const SizedBox(height: TunnSpace.lg),
        const _WaitingStatusRow('Waiting for your computer to connect…'),
        if (widget.controller.errorMessage != null) ...[
          const SizedBox(height: TunnSpace.sm),
          Text(
            widget.controller.errorMessage!,
            key: const ValueKey('add-computer-error'),
            style: theme.textTheme.bodySmall?.copyWith(color: scheme.error),
          ),
        ],
        const SizedBox(height: TunnSpace.lg),
        const Divider(height: 1),
        const SizedBox(height: TunnSpace.md),
        TextButton(
          key: const ValueKey('add-computer-cancel'),
          style: TextButton.styleFrom(foregroundColor: scheme.error),
          onPressed: widget.controller.busy
              ? null
              : () => unawaited(_cancelInvite()),
          child: const Text('Cancel'),
        ),
        if (_cancelFailed) ...[
          const SizedBox(height: TunnSpace.xs),
          TextButton(
            key: const ValueKey('add-computer-close-anyway'),
            onPressed: () => Navigator.of(context).pop(),
            child: const Text('Close anyway'),
          ),
        ],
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
  String? _lastClaimFingerprint;
  String? _autoStartedInviteSecret;
  bool _startingInvite = false;
  int _suppressingInviteNotice = 0;
  bool _submittingSshKey = false;
  bool _closingFromAction = false;
  bool _cancelFailed = false;

  bool get _hasAutoStartedDeviceInvite {
    final secret = _autoStartedInviteSecret;
    if (secret == null) return false;
    final active = widget.controller.activeInvite;
    return active != null &&
        active.kind == InviteKind.device &&
        active.secret == secret;
  }

  @override
  void initState() {
    super.initState();
    // Discard any terminal notice left over from an earlier invite so opening
    // this sheet cannot immediately pop it.
    widget.controller.takeInviteNotice();
    widget.controller.registerInviteView();
    final active = widget.controller.activeInvite;
    if (active == null || active.kind != InviteKind.device) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted || _tab != _AddDeviceTab.pairApp) return;
        unawaited(_ensureDeviceInvite());
      });
    } else {
      _syncClaimName(active.pendingClaim);
    }
    widget.controller.addListener(_onControllerChanged);
  }

  @override
  void didUpdateWidget(covariant AddDeviceSheet oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.controller != widget.controller) {
      oldWidget.controller.removeListener(_onControllerChanged);
      oldWidget.controller.unregisterInviteView();
      _autoStartedInviteSecret = null;
      widget.controller.registerInviteView();
      widget.controller.addListener(_onControllerChanged);
      _syncClaimName(widget.controller.activeInvite?.pendingClaim);
    }
  }

  @override
  void dispose() {
    widget.controller.removeListener(_onControllerChanged);
    widget.controller.unregisterInviteView();
    _claimNameController.dispose();
    _sshKeyController.dispose();
    _sshNameController.dispose();
    super.dispose();
  }

  void _onControllerChanged() {
    _syncClaimName(widget.controller.activeInvite?.pendingClaim);
    if (_closingFromAction ||
        _suppressingInviteNotice > 0 ||
        !mounted ||
        _tab != _AddDeviceTab.pairApp) {
      return;
    }
    final notice = widget.controller.takeInviteNotice();
    if (notice != null) {
      final messenger = ScaffoldMessenger.maybeOf(context);
      Navigator.of(context).pop();
      showTunnToastForMessenger(messenger, notice);
    }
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

  Future<void> _ensureDeviceInvite() async {
    if (!mounted ||
        _tab != _AddDeviceTab.pairApp ||
        _startingInvite ||
        _suppressingInviteNotice > 0) {
      return;
    }
    final current = widget.controller.activeInvite;
    if (current != null && current.kind == InviteKind.device) {
      _syncClaimName(current.pendingClaim);
      return;
    }
    final controller = widget.controller;
    _startingInvite = true;
    try {
      final started = await controller.startInvite(InviteKind.device);
      if (started == null) return;
      if (!mounted) {
        if (_tab != _AddDeviceTab.pairApp &&
            controller.activeInvite?.secret == started.secret) {
          unawaited(_cancelUnmountedInvite(controller, started.secret));
        }
        return;
      }
      _autoStartedInviteSecret = started.secret;
      if (_tab != _AddDeviceTab.pairApp) {
        await _cancelAutoStartedInviteSilently();
      }
    } finally {
      _startingInvite = false;
    }
  }

  static Future<void> _cancelUnmountedInvite(
    RoomManagementController controller,
    String secret,
  ) async {
    if (controller.activeInvite?.secret != secret) return;
    final ok = await controller.cancelInvite();
    if (ok) {
      controller.takeInviteNotice();
    }
  }

  Future<void> _cancelAutoStartedInviteSilently() async {
    if (!_hasAutoStartedDeviceInvite) return;
    _suppressingInviteNotice += 1;
    try {
      final ok = await widget.controller.cancelInvite();
      if (ok) {
        _autoStartedInviteSecret = null;
        widget.controller.takeInviteNotice();
      } else if (mounted && _tab == _AddDeviceTab.sshKey) {
        widget.controller.clearError();
      }
    } finally {
      _suppressingInviteNotice -= 1;
    }
    if (mounted && _tab == _AddDeviceTab.pairApp) {
      unawaited(_ensureDeviceInvite());
    }
  }

  void _onTabSelected(_AddDeviceTab next) {
    if (next == _tab) return;
    widget.controller.clearError();
    setState(() {
      _tab = next;
      _cancelFailed = false;
    });
    switch (next) {
      case _AddDeviceTab.sshKey:
        unawaited(_cancelAutoStartedInviteSilently());
      case _AddDeviceTab.pairApp:
        unawaited(_ensureDeviceInvite());
    }
  }

  Future<void> _copyLink(String link) async {
    await Clipboard.setData(ClipboardData(text: link));
    if (!mounted) return;
    showTunnToast(context, 'Pairing link copied');
  }

  void _shareLink(String link) {
    widget.onShare?.call(link);
  }

  Future<void> _approveDevice() async {
    final name = _claimNameController.text.trim();
    final messenger = ScaffoldMessenger.maybeOf(context);
    _closingFromAction = true;
    try {
      final ok = await widget.controller.approveInvite(name: name);
      if (!mounted || !ok) return;
      _autoStartedInviteSecret = null;
      widget.controller.takeInviteNotice();
      Navigator.of(context).pop();
      showTunnToastForMessenger(messenger, 'Paired $name');
    } finally {
      _closingFromAction = false;
    }
  }

  Future<void> _denyDevice() async {
    final messenger = ScaffoldMessenger.maybeOf(context);
    _closingFromAction = true;
    try {
      final ok = await widget.controller.denyInvite();
      if (!mounted || !ok) return;
      _autoStartedInviteSecret = null;
      widget.controller.takeInviteNotice();
      Navigator.of(context).pop();
      showTunnToastForMessenger(messenger, 'Pairing request denied');
    } finally {
      _closingFromAction = false;
    }
  }

  Future<void> _cancelInvite() async {
    final messenger = ScaffoldMessenger.maybeOf(context);
    final hadActiveInvite = widget.controller.activeInvite != null;
    if (!hadActiveInvite) {
      widget.controller.clearError();
      Navigator.of(context).pop();
      return;
    }
    _closingFromAction = true;
    try {
      final ok = await widget.controller.cancelInvite();
      if (!mounted) return;
      if (!ok) {
        setState(() => _cancelFailed = true);
        return;
      }
      _autoStartedInviteSecret = null;
      widget.controller.takeInviteNotice();
      Navigator.of(context).pop();
      showTunnToastForMessenger(messenger, 'Invite cancelled');
    } finally {
      _closingFromAction = false;
    }
  }

  Future<void> _cancelSshKey() async {
    if (!_hasAutoStartedDeviceInvite) {
      widget.controller.clearError();
      Navigator.of(context).pop();
      return;
    }
    await _cancelAutoStartedInviteSilently();
    if (!mounted) return;
    Navigator.of(context).pop();
  }

  Future<void> _addSshKey() async {
    final messenger = ScaffoldMessenger.maybeOf(context);
    setState(() => _submittingSshKey = true);
    try {
      final ok = await widget.controller.addSshKey(
        publicKey: _sshKeyController.text,
        name: _sshNameController.text,
      );
      if (!mounted || !ok) return;
      if (_hasAutoStartedDeviceInvite) {
        await _cancelAutoStartedInviteSilently();
        if (!mounted) return;
      }
      Navigator.of(context).pop();
      showTunnToastForMessenger(messenger, 'SSH key added');
    } finally {
      if (mounted) {
        setState(() => _submittingSshKey = false);
      }
    }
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
            TunnSpace.lg,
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
                      expiresAt: invite.expiresAt,
                      clock: widget.controller.clock,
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
                onSelectionChanged: (selection) =>
                    _onTabSelected(selection.first),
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
                        onDismissAfterError: () => Navigator.of(context).pop(),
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
                key: const ValueKey('add-device-qr'),
                painter: InviteQrPainter(data: link),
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
            if (widget.onShare != null) ...[
              const SizedBox(width: TunnSpace.sm),
              OutlinedButton.icon(
                key: const ValueKey('add-device-share'),
                onPressed: link.isEmpty ? null : () => _shareLink(link),
                icon: const Icon(Icons.ios_share_rounded, size: 18),
                label: const Text('Share…'),
              ),
            ],
          ],
        ),
        const SizedBox(height: TunnSpace.lg),
        const _WaitingStatusRow('Waiting for the other device to scan…'),
        if (widget.controller.errorMessage != null) ...[
          const SizedBox(height: TunnSpace.sm),
          Text(
            widget.controller.errorMessage!,
            key: const ValueKey('add-device-pair-error'),
            style: theme.textTheme.bodySmall?.copyWith(color: scheme.error),
          ),
        ],
        const SizedBox(height: TunnSpace.lg),
        const Divider(height: 1),
        const SizedBox(height: TunnSpace.md),
        TextButton(
          key: const ValueKey('add-device-cancel'),
          style: TextButton.styleFrom(foregroundColor: scheme.error),
          onPressed: widget.controller.busy
              ? null
              : () => unawaited(_cancelInvite()),
          child: const Text('Cancel'),
        ),
        if (_cancelFailed) ...[
          const SizedBox(height: TunnSpace.xs),
          TextButton(
            key: const ValueKey('add-device-close-anyway'),
            onPressed: () => Navigator.of(context).pop(),
            child: const Text('Close anyway'),
          ),
        ],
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
        const SizedBox(height: TunnSpace.sm),
        TextButton(
          key: const ValueKey('add-device-ssh-cancel'),
          onPressed: _submittingSshKey ? null : () => unawaited(_cancelSshKey()),
          child: const Text('Cancel'),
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
    this.onDismissAfterError,
    this.title,
    this.extraControl,
    super.key,
  });

  final String? title;
  final String nameLabel;
  final TextEditingController nameController;
  final InviteClaim claim;
  final String verifyHint;
  final Widget? extraControl;
  final bool busy;
  final String? errorMessage;
  final VoidCallback onApprove;
  final VoidCallback onDeny;
  final VoidCallback? onDismissAfterError;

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
        if (extraControl != null) ...[
          const SizedBox(height: TunnSpace.sm),
          extraControl!,
        ],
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
        if (errorMessage != null && onDismissAfterError != null) ...[
          const SizedBox(height: TunnSpace.sm),
          TextButton(
            key: const ValueKey('invite-approval-close'),
            onPressed: busy ? null : onDismissAfterError,
            child: const Text('Close'),
          ),
        ],
      ],
    );
  }
}

class _CountdownChip extends StatefulWidget {
  const _CountdownChip({
    required this.expiresAt,
    required this.clock,
    super.key,
  });

  final DateTime? expiresAt;
  final DateTime Function() clock;

  @override
  State<_CountdownChip> createState() => _CountdownChipState();
}

class _CountdownChipState extends State<_CountdownChip> {
  Timer? _timer;

  @override
  void initState() {
    super.initState();
    _syncTimer();
  }

  @override
  void didUpdateWidget(covariant _CountdownChip oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.expiresAt != widget.expiresAt ||
        oldWidget.clock != widget.clock) {
      _syncTimer();
    }
  }

  @override
  void dispose() {
    _timer?.cancel();
    super.dispose();
  }

  void _syncTimer() {
    _timer?.cancel();
    _timer = null;
    final expiresAt = widget.expiresAt;
    if (expiresAt == null) return;
    if (expiresAt.difference(widget.clock()) <= Duration.zero) return;
    _timer = Timer.periodic(const Duration(seconds: 1), (timer) {
      if (!mounted) {
        timer.cancel();
        return;
      }
      final target = widget.expiresAt;
      if (target == null || target.difference(widget.clock()) <= Duration.zero) {
        timer.cancel();
        _timer = null;
      }
      setState(() {});
    });
  }

  @override
  Widget build(BuildContext context) {
    final scheme = Theme.of(context).colorScheme;
    final expiresAt = widget.expiresAt;
    final text = expiresAt == null
        ? '--:--'
        : _formatCountdown(expiresAt, widget.clock());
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

/// Paints a scannable QR code for [data] with a 4-module quiet zone on a solid
/// white background so it scans reliably on both light and dark themes.
class InviteQrPainter extends CustomPainter {
  const InviteQrPainter({required this.data});

  final String data;

  static const int _quietZone = 4;

  @override
  void paint(Canvas canvas, Size size) {
    final background = Paint()..color = const Color(0xFFFFFFFF);
    canvas.drawRect(Offset.zero & size, background);
    if (data.isEmpty) {
      return;
    }
    final qrCode = QrCode.fromData(
      data: data,
      errorCorrectLevel: QrErrorCorrectLevel.M,
    );
    final qrImage = QrImage(qrCode);
    final modules = qrImage.moduleCount;
    final total = modules + _quietZone * 2;
    final side = size.shortestSide;
    final cell = side / total;
    final offsetX = (size.width - side) / 2;
    final offsetY = (size.height - side) / 2;
    final dark = Paint()..color = const Color(0xFF000000);

    for (var y = 0; y < modules; y++) {
      for (var x = 0; x < modules; x++) {
        if (!qrImage.isDark(y, x)) continue;
        final left = offsetX + (x + _quietZone) * cell;
        final top = offsetY + (y + _quietZone) * cell;
        canvas.drawRect(
          Rect.fromLTRB(left, top, left + cell, top + cell),
          dark,
        );
      }
    }
  }

  @override
  bool shouldRepaint(InviteQrPainter oldDelegate) => oldDelegate.data != data;
}
