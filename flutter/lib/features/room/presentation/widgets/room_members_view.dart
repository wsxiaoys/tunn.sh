import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';
import 'package:tunn_app/features/room/presentation/widgets/invite_sheet.dart';

/// Active section displayed by [RoomMembersView].
enum RoomMembersTab { nodes, devices }

/// Prompts the user to confirm and permanently close the room.
Future<void> showCloseRoomDialog(
  BuildContext context, {
  required RoomManagementController controller,
  String? roomId,
  VoidCallback? onRoomClosed,
}) async {
  final targetRoomId = (roomId != null && roomId.isNotEmpty)
      ? roomId
      : controller.roomId;
  final confirmed = await showDialog<bool>(
    context: context,
    builder: (context) => _CloseRoomConfirmDialog(roomId: targetRoomId),
  );
  if (confirmed != true || !context.mounted) return;
  final ok = await controller.closeRoom(confirmRoomId: targetRoomId);
  if (!context.mounted) return;
  if (ok) {
    showTunnToast(context, 'Room $targetRoomId closed');
    onRoomClosed?.call();
  } else {
    showTunnToast(
      context,
      controller.errorMessage ?? 'Could not close room',
    );
  }
}

/// Displays and manages the room's nodes or authorized devices.
class RoomMembersView extends StatelessWidget {
  const RoomMembersView({
    required this.controller,
    this.activeTab = RoomMembersTab.nodes,
    this.identity,
    this.canUpgradeToHardwareKey = false,
    this.isUpgradingHardwareKey = false,
    this.hardwareUpgradeError,
    this.onUpgradeHardwareKey,
    super.key,
  });

  final RoomManagementController controller;
  final RoomMembersTab activeTab;
  final RoomIdentity? identity;
  final bool canUpgradeToHardwareKey;
  final bool isUpgradingHardwareKey;
  final String? hardwareUpgradeError;
  final Future<void> Function()? onUpgradeHardwareKey;

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        final nodes = controller.nodes;
        final devices = controller.devices;
        return Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            if (activeTab == RoomMembersTab.nodes) ...[
              TunnSectionHeader(
                label: const TunnSectionLabel('Nodes'),
                action: _SectionAddButton(
                  key: const ValueKey('members-add-node'),
                  onPressed: () => unawaited(
                    showAddComputerSheet(context, controller: controller),
                  ),
                ),
              ),
              const SizedBox(height: TunnSpace.md),
              if (nodes.isEmpty)
                _EmptyMembersCard(
                  message: 'No computers in this room yet.',
                  actionLabel: 'Add a computer',
                  onAction: () => unawaited(
                    showAddComputerSheet(context, controller: controller),
                  ),
                )
              else
                for (final node in nodes) ...[
                  _MemberNodeRow(
                    node: node,
                    onEdit: () => unawaited(_editNode(context, node)),
                    onRevoke: () => unawaited(_revokeNode(context, node)),
                  ),
                  const SizedBox(height: TunnSpace.sm),
                ],
            ] else ...[
              if (identity != null) ...[
                _DeviceKeySecurityCard(
                  identity: identity!,
                  canUpgrade:
                      canUpgradeToHardwareKey && onUpgradeHardwareKey != null,
                  upgrading: isUpgradingHardwareKey,
                  busy: controller.busy,
                  errorMessage: hardwareUpgradeError,
                  onUpgrade: onUpgradeHardwareKey == null
                      ? null
                      : () => unawaited(onUpgradeHardwareKey!()),
                ),
                const SizedBox(height: TunnSpace.xl),
              ],
              TunnSectionHeader(
                label: const TunnSectionLabel('Devices'),
                action: _SectionAddButton(
                  key: const ValueKey('members-add-device'),
                  onPressed: () => unawaited(
                    showAddDeviceSheet(context, controller: controller),
                  ),
                ),
              ),
              const SizedBox(height: TunnSpace.md),
              for (final device in devices) ...[
                _MemberDeviceRow(
                  device: device,
                  canRevoke: controller.canRevokeDevice,
                  onEdit: () => unawaited(_editDevice(context, device)),
                  onRevoke: () => unawaited(_revokeDevice(context, device)),
                ),
                const SizedBox(height: TunnSpace.sm),
              ],
            ],
          ],
        );
      },
    );
  }

  Future<void> _editNode(BuildContext context, RoomNode node) async {
    final result = await showModalBottomSheet<_NodeEditResult>(
      context: context,
      isScrollControlled: true,
      useSafeArea: true,
      showDragHandle: true,
      builder: (context) => _EditNodeSheet(node: node),
    );
    if (result == null || !context.mounted) return;
    var activeName = node.name;
    var changed = false;
    if (result.name != node.name) {
      final ok = await controller.renameNode(
        oldName: activeName,
        newName: result.name,
      );
      if (!context.mounted) return;
      if (!ok) {
        showTunnToast(context, controller.errorMessage ?? 'Rename failed');
        return;
      }
      activeName = result.name;
      changed = true;
    }
    if (result.restricted != node.restricted) {
      final ok = await controller.setNodeRestricted(
        activeName,
        result.restricted,
      );
      if (!context.mounted) return;
      if (!ok) {
        showTunnToast(
          context,
          controller.errorMessage ?? 'Update restricted failed',
        );
        return;
      }
      changed = true;
    }
    if (changed) {
      showTunnToast(context, 'Updated $activeName');
    }
  }

  Future<void> _revokeNode(BuildContext context, RoomNode node) async {
    final confirmed = await _confirmDestructiveDialog(
      context,
      title: 'Revoke ${node.name}?',
      body:
          'This computer will be disconnected and will need a new invite to '
          'rejoin the room.',
      confirmLabel: 'Revoke',
    );
    if (!confirmed || !context.mounted) return;
    final ok = await controller.revokeNode(node.name);
    if (!context.mounted) return;
    showTunnToast(
      context,
      ok ? 'Revoked ${node.name}' : (controller.errorMessage ?? 'Revoke failed'),
    );
  }

  Future<void> _editDevice(BuildContext context, RoomDevice device) async {
    final nextName = await _promptTextDialog(
      context,
      title: 'Edit device',
      label: 'Device name',
      initialValue: device.name,
      confirmLabel: 'Save',
    );
    if (nextName == null || !context.mounted) return;
    final ok = await controller.renameDevice(
      oldName: device.name,
      newName: nextName,
    );
    if (!context.mounted) return;
    showTunnToast(
      context,
      ok ? 'Renamed to $nextName' : (controller.errorMessage ?? 'Rename failed'),
    );
  }

  Future<void> _revokeDevice(BuildContext context, RoomDevice device) async {
    final confirmed = await _confirmDestructiveDialog(
      context,
      title: 'Revoke ${device.name}?',
      body:
          'This device will lose access to the room immediately and will need '
          'to be paired again.',
      confirmLabel: 'Revoke',
    );
    if (!confirmed || !context.mounted) return;
    final ok = await controller.revokeDevice(device.name);
    if (!context.mounted) return;
    showTunnToast(
      context,
      ok ? 'Revoked ${device.name}' : (controller.errorMessage ?? 'Revoke failed'),
    );
  }
}

class _SectionAddButton extends StatelessWidget {
  const _SectionAddButton({required this.onPressed, super.key});

  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    return TextButton.icon(
      onPressed: onPressed,
      style: TextButton.styleFrom(
        padding: const EdgeInsets.symmetric(horizontal: TunnSpace.sm),
        minimumSize: const Size(0, 24),
        tapTargetSize: MaterialTapTargetSize.shrinkWrap,
        visualDensity: VisualDensity.compact,
      ),
      icon: const Icon(Icons.add_rounded, size: 16),
      label: const Text('Add'),
    );
  }
}

class _EmptyMembersCard extends StatelessWidget {
  const _EmptyMembersCard({
    required this.message,
    required this.actionLabel,
    required this.onAction,
  });

  final String message;
  final String actionLabel;
  final VoidCallback onAction;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      elevation: 0,
      color: theme.colorScheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.lg),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Text(
              message,
              style: theme.textTheme.bodyMedium?.copyWith(
                color: theme.colorScheme.onSurfaceVariant,
              ),
            ),
            const SizedBox(height: TunnSpace.md),
            FilledButton.icon(
              onPressed: onAction,
              icon: const Icon(Icons.add_rounded, size: 18),
              label: Text(actionLabel),
            ),
          ],
        ),
      ),
    );
  }
}

enum _NodeMenuAction { edit, revoke }

class _MemberNodeRow extends StatelessWidget {
  const _MemberNodeRow({
    required this.node,
    required this.onEdit,
    required this.onRevoke,
  });

  final RoomNode node;
  final VoidCallback onEdit;
  final VoidCallback onRevoke;

  static const Color _online = Color(0xFF22C55E);
  static const Color _sleeping = Color(0xFFF59E0B);

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final dotColor = switch (node.status) {
      NodeStatus.online => _online,
      NodeStatus.sleeping => _sleeping,
      NodeStatus.offline => scheme.outline,
    };
    final subtitleParts = <String>[
      if (node.platform.isNotEmpty) node.platform else node.status.wireName,
      if (node.note.isNotEmpty) node.note,
    ];
    return TunnListRow(
      key: ValueKey('member-node-row:${node.name}'),
      leading: SizedBox.square(
        dimension: 36,
        child: Stack(
          clipBehavior: Clip.none,
          children: [
            TunnIconWell.icon(Icons.computer_rounded),
            Positioned(
              right: -3,
              bottom: -3,
              child: Container(
                width: 12,
                height: 12,
                decoration: BoxDecoration(
                  shape: BoxShape.circle,
                  color: dotColor,
                  border: Border.all(
                    color: scheme.surfaceContainerHighest,
                    width: 2,
                  ),
                ),
              ),
            ),
          ],
        ),
      ),
      title: node.name,
      subtitle: subtitleParts.join(' · '),
      subtitleMaxLines: 2,
      accessory: node.restricted
          ? Text(
              'Restricted',
              key: ValueKey('member-node-restricted:${node.name}'),
              maxLines: 1,
              softWrap: false,
              overflow: TextOverflow.visible,
              style: theme.textTheme.bodySmall?.copyWith(
                color: scheme.onSurfaceVariant,
              ),
            )
          : null,
      trailing: [
        PopupMenuButton<_NodeMenuAction>(
          key: ValueKey('member-node-menu:${node.name}'),
          tooltip: 'Node actions',
          icon: Icon(
            Icons.more_vert_rounded,
            size: 20,
            color: scheme.onSurfaceVariant,
          ),
          onSelected: (action) {
            switch (action) {
              case _NodeMenuAction.edit:
                onEdit();
              case _NodeMenuAction.revoke:
                onRevoke();
            }
          },
          itemBuilder: (context) => [
            PopupMenuItem<_NodeMenuAction>(
              key: ValueKey('member-node-edit:${node.name}'),
              value: _NodeMenuAction.edit,
              child: const Text('Edit'),
            ),
            PopupMenuItem<_NodeMenuAction>(
              key: ValueKey('member-node-revoke:${node.name}'),
              value: _NodeMenuAction.revoke,
              child: Text('Revoke', style: TextStyle(color: scheme.error)),
            ),
          ],
        ),
      ],
    );
  }
}

class _NodeEditResult {
  const _NodeEditResult({
    required this.name,
    required this.restricted,
  });

  final String name;
  final bool restricted;
}

class _EditNodeSheet extends StatefulWidget {
  const _EditNodeSheet({required this.node});

  final RoomNode node;

  @override
  State<_EditNodeSheet> createState() => _EditNodeSheetState();
}

class _EditNodeSheetState extends State<_EditNodeSheet> {
  late final TextEditingController _nameController = TextEditingController(
    text: widget.node.name,
  );
  late bool _restricted = widget.node.restricted;

  @override
  void dispose() {
    _nameController.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final bottomInset = MediaQuery.viewInsetsOf(context).bottom;
    final canSave = _nameController.text.trim().isNotEmpty;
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
          Text(
            'Edit node',
            style: theme.textTheme.titleLarge?.copyWith(
              fontWeight: FontWeight.w700,
            ),
          ),
          const SizedBox(height: TunnSpace.md),
          TextField(
            key: const ValueKey('node-edit-name'),
            controller: _nameController,
            onChanged: (_) => setState(() {}),
            decoration: const InputDecoration(
              labelText: 'Node name',
              border: OutlineInputBorder(),
            ),
          ),
          const SizedBox(height: TunnSpace.sm),
          SwitchListTile(
            key: const ValueKey('node-edit-restricted'),
            contentPadding: EdgeInsets.zero,
            title: const Text('Restricted'),
            subtitle: const Text(
              'Only accepts inbound connections; cannot dial other nodes.',
            ),
            value: _restricted,
            onChanged: (value) => setState(() => _restricted = value),
          ),
          const SizedBox(height: TunnSpace.lg),
          FilledButton(
            key: const ValueKey('node-edit-save'),
            onPressed: canSave
                ? () => Navigator.of(context).pop(
                    _NodeEditResult(
                      name: _nameController.text.trim(),
                      restricted: _restricted,
                    ),
                  )
                : null,
            child: const Text('Save'),
          ),
        ],
      ),
    );
  }
}

enum _DeviceMenuAction { edit, revoke }

class _MemberDeviceRow extends StatelessWidget {
  const _MemberDeviceRow({
    required this.device,
    required this.canRevoke,
    required this.onEdit,
    required this.onRevoke,
  });

  final RoomDevice device;
  final bool canRevoke;
  final VoidCallback onEdit;
  final VoidCallback onRevoke;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return TunnListRow(
      key: ValueKey('member-device-row:${device.name}'),
      leading: TunnIconWell.icon(
        device.isSelf ? Icons.smartphone_rounded : Icons.devices_rounded,
        tint: device.isSelf ? scheme.primary : null,
      ),
      title: device.name,
      accessory: device.isSelf
          ? TunnStatusPill(
              label: 'This device',
              color: scheme.primary,
              compact: true,
            )
          : null,
      subtitleWidget: Text(
        formatCompactFingerprint(device.fingerprint),
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: TextStyle(
          fontFamily: kMonospaceFontFamily,
          fontFamilyFallback: kMonospaceFontFallback,
          fontSize: 11.5,
          color: scheme.onSurfaceVariant,
        ),
      ),
      trailing: [
        PopupMenuButton<_DeviceMenuAction>(
          key: ValueKey('member-device-menu:${device.name}'),
          tooltip: 'Device actions',
          icon: Icon(
            Icons.more_vert_rounded,
            size: 20,
            color: scheme.onSurfaceVariant,
          ),
          onSelected: (action) {
            switch (action) {
              case _DeviceMenuAction.edit:
                onEdit();
              case _DeviceMenuAction.revoke:
                onRevoke();
            }
          },
          itemBuilder: (context) => [
            PopupMenuItem<_DeviceMenuAction>(
              key: ValueKey('member-device-edit:${device.name}'),
              value: _DeviceMenuAction.edit,
              child: const Text('Edit'),
            ),
            PopupMenuItem<_DeviceMenuAction>(
              key: ValueKey('member-device-revoke:${device.name}'),
              value: _DeviceMenuAction.revoke,
              enabled: canRevoke,
              child: Tooltip(
                message: canRevoke
                    ? 'Revoke device access'
                    : 'At least one device must remain in the room',
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  mainAxisSize: MainAxisSize.min,
                  children: [
                    Text(
                      'Revoke',
                      style: TextStyle(
                        color: canRevoke
                            ? scheme.error
                            : scheme.onSurfaceVariant,
                      ),
                    ),
                    if (!canRevoke)
                      Text(
                        'Last device cannot be revoked',
                        style: theme.textTheme.bodySmall?.copyWith(
                          color: scheme.onSurfaceVariant,
                        ),
                      ),
                  ],
                ),
              ),
            ),
          ],
        ),
      ],
    );
  }
}

class _DeviceKeySecurityCard extends StatelessWidget {
  const _DeviceKeySecurityCard({
    required this.identity,
    required this.canUpgrade,
    required this.upgrading,
    required this.busy,
    required this.errorMessage,
    required this.onUpgrade,
  });

  final RoomIdentity identity;
  final bool canUpgrade;
  final bool upgrading;
  final bool busy;
  final String? errorMessage;
  final VoidCallback? onUpgrade;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final isHardware = identity.isHardwareBacked;
    final badgeColor = isHardware ? scheme.primary : scheme.onSurfaceVariant;
    final description = isHardware
        ? 'Private key stays inside device hardware and cannot be exported.'
        : canUpgrade
        ? 'Upgrade to store your private key inside device hardware so it '
              'cannot be exported.'
        : 'Stored in the platform software keychain.';

    return Card(
      key: const ValueKey('device-key-security-card'),
      elevation: 0,
      margin: EdgeInsets.zero,
      color: scheme.surfaceContainerHighest,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(TunnRadius.tile),
        side: BorderSide(color: scheme.outlineVariant.withValues(alpha: 0.4)),
      ),
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.md),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Row(
              children: [
                TunnIconWell.icon(
                  isHardware
                      ? Icons.verified_user_rounded
                      : Icons.key_rounded,
                  tint: isHardware ? scheme.primary : null,
                ),
                const SizedBox(width: TunnSpace.md),
                Expanded(
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Text(
                        'Device key protection',
                        style: theme.textTheme.titleSmall?.copyWith(
                          fontWeight: FontWeight.w600,
                        ),
                      ),
                      const SizedBox(height: 4),
                      TunnStatusPill(
                        key: const ValueKey('device-key-backing-badge'),
                        label: identity.keyBackingLabel,
                        color: badgeColor,
                        compact: true,
                      ),
                    ],
                  ),
                ),
              ],
            ),
            const SizedBox(height: TunnSpace.sm),
            Text(
              description,
              style: theme.textTheme.bodySmall?.copyWith(
                color: scheme.onSurfaceVariant,
              ),
            ),
            if (errorMessage != null && errorMessage!.trim().isNotEmpty) ...[
              const SizedBox(height: TunnSpace.sm),
              Text(
                errorMessage!,
                key: const ValueKey('upgrade-hardware-key-error'),
                style: theme.textTheme.bodySmall?.copyWith(color: scheme.error),
              ),
            ],
            if (!isHardware && canUpgrade && onUpgrade != null) ...[
              const SizedBox(height: TunnSpace.md),
              FilledButton.icon(
                key: const ValueKey('upgrade-hardware-key-button'),
                onPressed: (upgrading || busy) ? null : onUpgrade,
                icon: upgrading
                    ? SizedBox(
                        width: 16,
                        height: 16,
                        child: CircularProgressIndicator(
                          strokeWidth: 2,
                          color: scheme.onPrimary,
                        ),
                      )
                    : const Icon(Icons.verified_user_outlined, size: 18),
                label: Text(
                  upgrading ? 'Upgrading…' : 'Upgrade to Hardware Key',
                ),
              ),
            ],
          ],
        ),
      ),
    );
  }
}

class _CloseRoomConfirmDialog extends StatefulWidget {
  const _CloseRoomConfirmDialog({required this.roomId});

  final String roomId;

  @override
  State<_CloseRoomConfirmDialog> createState() =>
      _CloseRoomConfirmDialogState();
}

class _CloseRoomConfirmDialogState extends State<_CloseRoomConfirmDialog> {
  final TextEditingController _inputController = TextEditingController();

  @override
  void dispose() {
    _inputController.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final scheme = Theme.of(context).colorScheme;
    final matches = _inputController.text.trim() == widget.roomId;
    return AlertDialog(
      title: const Text('Close room?'),
      content: Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          Text(
            'Type "${widget.roomId}" to permanently close this room and '
            'revoke every member.',
          ),
          const SizedBox(height: TunnSpace.md),
          TextField(
            key: const ValueKey('close-room-confirm-input'),
            controller: _inputController,
            autofocus: true,
            onChanged: (_) => setState(() {}),
            decoration: InputDecoration(
              labelText: 'Room ID',
              hintText: widget.roomId,
              border: const OutlineInputBorder(),
            ),
          ),
        ],
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.of(context).pop(false),
          child: const Text('Cancel'),
        ),
        FilledButton(
          key: const ValueKey('close-room-confirm-submit'),
          style: FilledButton.styleFrom(
            backgroundColor: scheme.error,
            foregroundColor: scheme.onError,
          ),
          onPressed: matches ? () => Navigator.of(context).pop(true) : null,
          child: const Text('Close room'),
        ),
      ],
    );
  }
}

Future<String?> _promptTextDialog(
  BuildContext context, {
  required String title,
  required String label,
  required String initialValue,
  required String confirmLabel,
  bool allowEmpty = false,
}) {
  return showDialog<String>(
    context: context,
    builder: (context) => _TextPromptDialog(
      title: title,
      label: label,
      initialValue: initialValue,
      confirmLabel: confirmLabel,
      allowEmpty: allowEmpty,
    ),
  );
}

class _TextPromptDialog extends StatefulWidget {
  const _TextPromptDialog({
    required this.title,
    required this.label,
    required this.initialValue,
    required this.confirmLabel,
    required this.allowEmpty,
  });

  final String title;
  final String label;
  final String initialValue;
  final String confirmLabel;
  final bool allowEmpty;

  @override
  State<_TextPromptDialog> createState() => _TextPromptDialogState();
}

class _TextPromptDialogState extends State<_TextPromptDialog> {
  late final TextEditingController _controller = TextEditingController(
    text: widget.initialValue,
  );

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final canSubmit = widget.allowEmpty || _controller.text.trim().isNotEmpty;
    return AlertDialog(
      title: Text(widget.title),
      content: TextField(
        key: const ValueKey('member-prompt-input'),
        controller: _controller,
        autofocus: true,
        onChanged: (_) => setState(() {}),
        decoration: InputDecoration(
          labelText: widget.label,
          border: const OutlineInputBorder(),
        ),
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.of(context).pop(),
          child: const Text('Cancel'),
        ),
        FilledButton(
          key: const ValueKey('member-prompt-confirm'),
          onPressed: canSubmit
              ? () => Navigator.of(context).pop(_controller.text.trim())
              : null,
          child: Text(widget.confirmLabel),
        ),
      ],
    );
  }
}

Future<bool> _confirmDestructiveDialog(
  BuildContext context, {
  required String title,
  required String body,
  required String confirmLabel,
}) async {
  final confirmed = await showDialog<bool>(
    context: context,
    builder: (context) {
      final scheme = Theme.of(context).colorScheme;
      return AlertDialog(
        title: Text(title),
        content: Text(body),
        actions: [
          TextButton(
            onPressed: () => Navigator.of(context).pop(false),
            child: const Text('Cancel'),
          ),
          FilledButton(
            key: const ValueKey('member-revoke-confirm'),
            style: FilledButton.styleFrom(
              backgroundColor: scheme.error,
              foregroundColor: scheme.onError,
            ),
            onPressed: () => Navigator.of(context).pop(true),
            child: Text(confirmLabel),
          ),
        ],
      );
    },
  );
  return confirmed ?? false;
}
