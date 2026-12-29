import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:qr/qr.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';

Future<void> _showLockedInviteSheet(BuildContext context, Widget child) =>
    showModalBottomSheet<void>(
      context: context,
      isScrollControlled: true,
      useSafeArea: true,
      isDismissible: false,
      enableDrag: false,
      showDragHandle: false,
      builder: (_) => PopScope(canPop: false, child: child),
    );

/// Opens the modal bottom sheet for adding a computer (node) to the room.
Future<void> showAddComputerSheet(
  BuildContext context, {
  required RoomManagementController controller,
  ValueChanged<String>? onShare,
}) => _showLockedInviteSheet(
  context,
  AddComputerSheet(controller: controller, onShare: onShare),
);

/// Opens the modal bottom sheet for adding a client device (app pairing or
/// standalone SSH public key) to the room.
Future<void> showAddDeviceSheet(
  BuildContext context, {
  required RoomManagementController controller,
  ValueChanged<String>? onShare,
}) => _showLockedInviteSheet(
  context,
  AddDeviceSheet(controller: controller, onShare: onShare),
);

String _formatCountdown(DateTime expiresAt, DateTime now) {
  final remaining = expiresAt.difference(now);
  if (remaining <= Duration.zero) return '00:00';
  final totalSeconds = remaining.inSeconds;
  final minutes = (totalSeconds ~/ 60).toString().padLeft(2, '0');
  final seconds = (totalSeconds % 60).toString().padLeft(2, '0');
  return '$minutes:$seconds';
}

TextStyle _monoStyle({
  required double fontSize,
  double? height,
  FontWeight? fontWeight,
  Color? color,
}) => TextStyle(
  fontFamily: kMonospaceFontFamily,
  fontFamilyFallback: kMonospaceFontFallback,
  fontSize: fontSize,
  height: height,
  fontWeight: fontWeight,
  color: color,
);

Widget _sheetTitle(BuildContext context, String title) => Text(
  title,
  style: Theme.of(
    context,
  ).textTheme.titleLarge?.copyWith(fontWeight: FontWeight.w700),
);

Widget _buildErrorText(BuildContext context, String error, {Key? key}) {
  final theme = Theme.of(context);
  return Text(
    error,
    key: key,
    style: theme.textTheme.bodySmall?.copyWith(color: theme.colorScheme.error),
  );
}

abstract class _InviteSheet extends StatefulWidget {
  const _InviteSheet({required this.controller, this.onShare, super.key});

  final RoomManagementController controller;
  final ValueChanged<String>? onShare;
}

mixin _InviteSheetControllerMixin<T extends _InviteSheet> on State<T> {
  final TextEditingController claimNameController = TextEditingController();
  String? _lastClaimFingerprint;
  bool _closingFromAction = false;
  int _suppressingInviteNotice = 0;
  bool cancelFailed = false;

  InviteKind get inviteKind;
  bool get shouldHandleInviteNotice => true;

  void onStartInviteIfNeeded() {
    final current = widget.controller.activeInvite;
    if (current == null || current.kind != inviteKind) {
      unawaited(widget.controller.startInvite(inviteKind));
    }
  }

  void onClaimReset() {}
  void onInviteCleared() {}

  @override
  void initState() {
    super.initState();
    // Discard any terminal notice left over from an earlier invite so opening
    // this sheet cannot immediately pop it.
    widget.controller
      ..takeInviteNotice()
      ..registerInviteView();
    final active = widget.controller.activeInvite;
    if (active == null || active.kind != inviteKind) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) onStartInviteIfNeeded();
      });
    } else {
      syncClaimName(active.pendingClaim);
    }
    widget.controller.addListener(_onControllerChanged);
  }

  @override
  void didUpdateWidget(covariant T oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.controller == widget.controller) return;
    oldWidget.controller
      ..removeListener(_onControllerChanged)
      ..unregisterInviteView();
    onInviteCleared();
    widget.controller
      ..registerInviteView()
      ..addListener(_onControllerChanged);
    syncClaimName(widget.controller.activeInvite?.pendingClaim);
  }

  @override
  void dispose() {
    widget.controller
      ..removeListener(_onControllerChanged)
      ..unregisterInviteView();
    claimNameController.dispose();
    super.dispose();
  }

  void _onControllerChanged() {
    syncClaimName(widget.controller.activeInvite?.pendingClaim);
    if (_closingFromAction ||
        _suppressingInviteNotice > 0 ||
        !mounted ||
        !shouldHandleInviteNotice) {
      return;
    }
    final notice = widget.controller.takeInviteNotice();
    if (notice != null) {
      final messenger = ScaffoldMessenger.maybeOf(context);
      Navigator.of(context).pop();
      showTunnToastForMessenger(messenger, notice);
    }
  }

  void syncClaimName(InviteClaim? claim) {
    if (claim == null) {
      _lastClaimFingerprint = null;
      onClaimReset();
      return;
    }
    if (claim.fingerprint != _lastClaimFingerprint) {
      _lastClaimFingerprint = claim.fingerprint;
      claimNameController.text = claim.suggestedName;
      onClaimReset();
    }
  }

  Future<void> copyInvitePayload(String payload, String toastMessage) async {
    await Clipboard.setData(ClipboardData(text: payload));
    if (mounted) showTunnToast(context, toastMessage);
  }

  Future<void> _performTerminalAction(
    Future<bool> Function() action,
    String toast, {
    VoidCallback? onFailure,
  }) async {
    final messenger = ScaffoldMessenger.maybeOf(context);
    _closingFromAction = true;
    try {
      final ok = await action();
      if (!mounted) return;
      if (!ok) {
        onFailure?.call();
        return;
      }
      onInviteCleared();
      widget.controller.takeInviteNotice();
      Navigator.of(context).pop();
      showTunnToastForMessenger(messenger, toast);
    } finally {
      _closingFromAction = false;
    }
  }

  Future<void> approveActiveInvite(
    String Function(String name) successMessage, {
    bool restricted = true,
  }) {
    final name = claimNameController.text.trim();
    return _performTerminalAction(
      () => widget.controller.approveInvite(name: name, restricted: restricted),
      successMessage(name),
    );
  }

  Future<void> denyActiveInvite(String toast) =>
      _performTerminalAction(widget.controller.denyInvite, toast);

  Future<void> cancelActiveInvite() {
    if (widget.controller.activeInvite == null) {
      widget.controller.clearError();
      Navigator.of(context).pop();
      return Future<void>.value();
    }
    return _performTerminalAction(
      widget.controller.cancelInvite,
      'Invite cancelled',
      onFailure: () => setState(() => cancelFailed = true),
    );
  }

  Widget buildInviteSheetShell(
    BuildContext context,
    Widget Function(BuildContext context, ActiveInvite? invite) builder,
  ) {
    final bottomInset = MediaQuery.viewInsetsOf(context).bottom;
    return ListenableBuilder(
      listenable: widget.controller,
      builder: (context, _) {
        final active = widget.controller.activeInvite;
        final invite = active != null && active.kind == inviteKind
            ? active
            : null;
        return SingleChildScrollView(
          padding: EdgeInsets.fromLTRB(
            TunnSpace.lg,
            TunnSpace.lg,
            TunnSpace.lg,
            TunnSpace.xl + bottomInset,
          ),
          child: builder(context, invite),
        );
      },
    );
  }
}

/// Modal sheet for enrolling a computer (node) via a one-time invite command
/// and approving its incoming connection request.
class AddComputerSheet extends _InviteSheet {
  const AddComputerSheet({required super.controller, super.onShare, super.key});

  @override
  State<AddComputerSheet> createState() => _AddComputerSheetState();
}

class _AddComputerSheetState extends State<AddComputerSheet>
    with _InviteSheetControllerMixin<AddComputerSheet> {
  bool _restricted = true;

  @override
  InviteKind get inviteKind => InviteKind.node;

  @override
  void onClaimReset() => _restricted = true;

  @override
  Widget build(BuildContext context) {
    return buildInviteSheetShell(context, (context, invite) {
      final claim = invite?.pendingClaim;
      return claim != null
          ? _PendingApprovalBody(
              key: const ValueKey('add-computer-approval'),
              title: 'Add a computer',
              nameLabel: 'Node name',
              nameController: claimNameController,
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
              onApprove: () => unawaited(
                approveActiveInvite(
                  (name) => 'Added $name to the room',
                  restricted: _restricted,
                ),
              ),
              onDeny: () =>
                  unawaited(denyActiveInvite('Connection request denied')),
              onDismissAfterError: () => Navigator.of(context).pop(),
            )
          : _buildWaitingBody(context, invite);
    });
  }

  Widget _buildWaitingBody(BuildContext context, ActiveInvite? invite) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final command = invite?.commandOrLink ?? '';
    final share = widget.onShare;
    return Column(
      key: const ValueKey('add-computer-waiting'),
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Row(
          children: [
            Expanded(child: _sheetTitle(context, 'Add a computer')),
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
        Container(
          key: const ValueKey('add-computer-command'),
          padding: const EdgeInsets.all(TunnSpace.md),
          decoration: BoxDecoration(
            color: scheme.onSurface.withValues(alpha: 0.06),
            borderRadius: BorderRadius.circular(TunnRadius.control),
            border: Border.all(color: scheme.onSurface.withValues(alpha: 0.10)),
          ),
          child: SelectableText(
            command.isEmpty ? 'Generating invite…' : command,
            style: _monoStyle(
              fontSize: 13,
              height: 1.4,
              color: scheme.onSurface,
            ),
          ),
        ),
        const SizedBox(height: TunnSpace.md),
        _InviteCopyShareRow(
          copyKey: const ValueKey('add-computer-copy'),
          copyLabel: 'Copy command',
          onCopy: command.isEmpty
              ? null
              : () => unawaited(copyInvitePayload(command, 'Command copied')),
          shareKey: const ValueKey('add-computer-share'),
          onShare: share == null ? null : () => share(command),
        ),
        const SizedBox(height: TunnSpace.lg),
        _InviteWaitingFooter(
          waitingLabel: 'Waiting for your computer to connect…',
          errorKey: const ValueKey('add-computer-error'),
          errorMessage: widget.controller.errorMessage,
          cancelKey: const ValueKey('add-computer-cancel'),
          closeAnywayKey: const ValueKey('add-computer-close-anyway'),
          busy: widget.controller.busy,
          cancelFailed: cancelFailed,
          onCancel: () => unawaited(cancelActiveInvite()),
          onCloseAnyway: () => Navigator.of(context).pop(),
        ),
      ],
    );
  }
}

enum _AddDeviceTab { pairApp, sshKey }

/// Modal sheet for adding a client device either by app pairing (QR / link)
/// or by pasting a raw OpenSSH public key.
class AddDeviceSheet extends _InviteSheet {
  const AddDeviceSheet({required super.controller, super.onShare, super.key});

  @override
  State<AddDeviceSheet> createState() => _AddDeviceSheetState();
}

class _AddDeviceSheetState extends State<AddDeviceSheet>
    with _InviteSheetControllerMixin<AddDeviceSheet> {
  _AddDeviceTab _tab = _AddDeviceTab.pairApp;
  final TextEditingController _sshKeyController = TextEditingController();
  final TextEditingController _sshNameController = TextEditingController();
  String? _autoStartedInviteSecret;
  bool _startingInvite = false;
  bool _submittingSshKey = false;

  @override
  InviteKind get inviteKind => InviteKind.device;

  @override
  bool get shouldHandleInviteNotice => _tab == _AddDeviceTab.pairApp;

  bool get _hasAutoStartedDeviceInvite {
    final secret = _autoStartedInviteSecret;
    if (secret == null) return false;
    final active = widget.controller.activeInvite;
    return active != null &&
        active.kind == InviteKind.device &&
        active.secret == secret;
  }

  @override
  void onStartInviteIfNeeded() {
    if (_tab == _AddDeviceTab.pairApp) unawaited(_ensureDeviceInvite());
  }

  @override
  void onInviteCleared() => _autoStartedInviteSecret = null;

  @override
  void dispose() {
    _sshKeyController.dispose();
    _sshNameController.dispose();
    super.dispose();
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
      syncClaimName(current.pendingClaim);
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
    if (await controller.cancelInvite()) {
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
      cancelFailed = false;
    });
    switch (next) {
      case _AddDeviceTab.sshKey:
        unawaited(_cancelAutoStartedInviteSilently());
      case _AddDeviceTab.pairApp:
        unawaited(_ensureDeviceInvite());
    }
  }

  Future<void> _cancelSshKey() async {
    if (!_hasAutoStartedDeviceInvite) {
      widget.controller.clearError();
      Navigator.of(context).pop();
      return;
    }
    await _cancelAutoStartedInviteSilently();
    if (mounted) Navigator.of(context).pop();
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
      if (mounted) setState(() => _submittingSshKey = false);
    }
  }

  @override
  Widget build(BuildContext context) {
    return buildInviteSheetShell(context, (context, invite) {
      final claim = invite?.pendingClaim;
      return Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          Row(
            children: [
              Expanded(child: _sheetTitle(context, 'Add a device')),
              if (_tab == _AddDeviceTab.pairApp &&
                  invite != null &&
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
            onSelectionChanged: (selection) => _onTabSelected(selection.first),
          ),
          const SizedBox(height: TunnSpace.lg),
          if (_tab == _AddDeviceTab.pairApp)
            claim != null
                ? _PendingApprovalBody(
                    key: const ValueKey('add-device-approval'),
                    nameLabel: 'Device name',
                    nameController: claimNameController,
                    claim: claim,
                    verifyHint:
                        'Confirm this fingerprint matches the one shown on '
                        'the device you are pairing.',
                    busy: widget.controller.busy,
                    errorMessage: widget.controller.errorMessage,
                    onApprove: () => unawaited(
                      approveActiveInvite((name) => 'Paired $name'),
                    ),
                    onDeny: () =>
                        unawaited(denyActiveInvite('Pairing request denied')),
                    onDismissAfterError: () => Navigator.of(context).pop(),
                  )
                : _buildPairAppWaiting(context, invite)
          else
            _buildSshKeyForm(context),
        ],
      );
    });
  }

  Widget _buildPairAppWaiting(BuildContext context, ActiveInvite? invite) {
    final scheme = Theme.of(context).colorScheme;
    final link = invite?.commandOrLink ?? '';
    final share = widget.onShare;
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
                  style: _monoStyle(fontSize: 12, color: scheme.onSurface),
                ),
              ),
            ],
          ),
        ),
        const SizedBox(height: TunnSpace.md),
        _InviteCopyShareRow(
          copyKey: const ValueKey('add-device-copy'),
          copyLabel: 'Copy link',
          onCopy: link.isEmpty
              ? null
              : () => unawaited(copyInvitePayload(link, 'Pairing link copied')),
          shareKey: const ValueKey('add-device-share'),
          onShare: share == null ? null : () => share(link),
        ),
        const SizedBox(height: TunnSpace.lg),
        _InviteWaitingFooter(
          waitingLabel: 'Waiting for the other device to scan…',
          errorKey: const ValueKey('add-device-pair-error'),
          errorMessage: widget.controller.errorMessage,
          cancelKey: const ValueKey('add-device-cancel'),
          closeAnywayKey: const ValueKey('add-device-close-anyway'),
          busy: widget.controller.busy,
          cancelFailed: cancelFailed,
          onCancel: () => unawaited(cancelActiveInvite()),
          onCloseAnyway: () => Navigator.of(context).pop(),
        ),
      ],
    );
  }

  Widget _buildSshKeyForm(BuildContext context) {
    final theme = Theme.of(context);
    final error = widget.controller.errorMessage;
    return Column(
      key: const ValueKey('add-device-ssh-form'),
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Text(
          'Paste an OpenSSH public key to authorize a workstation or CLI client.',
          style: theme.textTheme.bodyMedium?.copyWith(
            color: theme.colorScheme.onSurfaceVariant,
          ),
        ),
        const SizedBox(height: TunnSpace.md),
        TextField(
          key: const ValueKey('add-device-ssh-key-input'),
          controller: _sshKeyController,
          minLines: 3,
          maxLines: 5,
          style: _monoStyle(fontSize: 12.5),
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
          _buildErrorText(context, error),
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
          onPressed: _submittingSshKey
              ? null
              : () => unawaited(_cancelSshKey()),
          child: const Text('Cancel'),
        ),
      ],
    );
  }
}

class _InviteCopyShareRow extends StatelessWidget {
  const _InviteCopyShareRow({
    required this.copyKey,
    required this.copyLabel,
    required this.onCopy,
    required this.shareKey,
    this.onShare,
  });

  final Key copyKey;
  final String copyLabel;
  final VoidCallback? onCopy;
  final Key shareKey;
  final VoidCallback? onShare;

  @override
  Widget build(BuildContext context) => Row(
    children: [
      Expanded(
        child: FilledButton.icon(
          key: copyKey,
          onPressed: onCopy,
          icon: const Icon(Icons.copy_rounded, size: 18),
          label: Text(copyLabel),
        ),
      ),
      if (onShare != null) ...[
        const SizedBox(width: TunnSpace.sm),
        OutlinedButton.icon(
          key: shareKey,
          onPressed: onCopy == null ? null : onShare,
          icon: const Icon(Icons.ios_share_rounded, size: 18),
          label: const Text('Share…'),
        ),
      ],
    ],
  );
}

class _InviteWaitingFooter extends StatelessWidget {
  const _InviteWaitingFooter({
    required this.waitingLabel,
    required this.errorKey,
    required this.errorMessage,
    required this.cancelKey,
    required this.closeAnywayKey,
    required this.busy,
    required this.cancelFailed,
    required this.onCancel,
    required this.onCloseAnyway,
  });

  final String waitingLabel;
  final Key errorKey;
  final String? errorMessage;
  final Key cancelKey;
  final Key closeAnywayKey;
  final bool busy;
  final bool cancelFailed;
  final VoidCallback onCancel;
  final VoidCallback onCloseAnyway;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Row(
          children: [
            const SizedBox.square(
              dimension: 16,
              child: CircularProgressIndicator(strokeWidth: 2),
            ),
            const SizedBox(width: TunnSpace.md),
            Expanded(
              child: Text(
                waitingLabel,
                style: theme.textTheme.bodyMedium?.copyWith(
                  color: scheme.onSurfaceVariant,
                ),
              ),
            ),
          ],
        ),
        if (errorMessage != null) ...[
          const SizedBox(height: TunnSpace.sm),
          _buildErrorText(context, errorMessage!, key: errorKey),
        ],
        const SizedBox(height: TunnSpace.lg),
        const Divider(height: 1),
        const SizedBox(height: TunnSpace.md),
        TextButton(
          key: cancelKey,
          style: TextButton.styleFrom(foregroundColor: scheme.error),
          onPressed: busy ? null : onCancel,
          child: const Text('Cancel'),
        ),
        if (cancelFailed) ...[
          const SizedBox(height: TunnSpace.xs),
          TextButton(
            key: closeAnywayKey,
            onPressed: onCloseAnyway,
            child: const Text('Close anyway'),
          ),
        ],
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
          _sheetTitle(context, title!),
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
                  style: _monoStyle(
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
          _buildErrorText(context, errorMessage!),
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
    if (expiresAt == null ||
        expiresAt.difference(widget.clock()) <= Duration.zero) {
      return;
    }
    _timer = Timer.periodic(const Duration(seconds: 1), (timer) {
      if (!mounted) {
        timer.cancel();
        return;
      }
      final target = widget.expiresAt;
      if (target == null ||
          target.difference(widget.clock()) <= Duration.zero) {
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
          Icon(Icons.timer_outlined, size: 14, color: scheme.onSurfaceVariant),
          const SizedBox(width: 4),
          Text(
            text,
            style: _monoStyle(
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
    if (data.isEmpty) return;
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
