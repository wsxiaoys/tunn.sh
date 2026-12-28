import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';
import 'package:tunn_app/features/room/presentation/widgets/room_members_view.dart';

/// The Members page, opened from the room header card: manages the room's
/// computers (Nodes) and authorized client devices (Devices), with Network
/// diagnostics and destructive room closure in the AppBar overflow menu.
class RoomInfoPage extends StatefulWidget {
  const RoomInfoPage({
    required this.roomController,
    required this.palette,
    this.managementController,
    this.onOpenDiagnostics,
    this.onRoomClosed,
    super.key,
  });

  final RoomController roomController;
  final AppPalette palette;

  /// Room management controller powering Nodes, Devices, invites, and closing
  /// the room.
  final RoomManagementController? managementController;

  /// Invoked when the user opens Network diagnostics from the overflow menu.
  final VoidCallback? onOpenDiagnostics;

  /// Invoked when the user closes the room from the overflow menu.
  final VoidCallback? onRoomClosed;

  @override
  State<RoomInfoPage> createState() => _RoomInfoPageState();
}

enum _MembersOverflowAction { networkDiagnostics, closeRoom }

class _RoomInfoPageState extends State<RoomInfoPage> {
  RoomMembersTab _tab = RoomMembersTab.nodes;

  @override
  Widget build(BuildContext context) {
    final mgmt = widget.managementController;
    final scheme = Theme.of(context).colorScheme;
    return Scaffold(
      appBar: AppBar(
        title: const Text('Members'),
        actions: [
          if (widget.onOpenDiagnostics != null || mgmt != null)
            PopupMenuButton<_MembersOverflowAction>(
              key: const ValueKey('members-overflow-menu'),
              tooltip: 'More actions',
              icon: const Icon(Icons.more_vert_rounded),
              onSelected: (action) {
                switch (action) {
                  case _MembersOverflowAction.networkDiagnostics:
                    widget.onOpenDiagnostics?.call();
                  case _MembersOverflowAction.closeRoom:
                    if (mgmt != null) {
                      unawaited(
                        showCloseRoomDialog(
                          context,
                          controller: mgmt,
                          roomId: widget.roomController.room?.room,
                          onRoomClosed: widget.onRoomClosed,
                        ),
                      );
                    }
                }
              },
              itemBuilder: (context) => [
                if (widget.onOpenDiagnostics != null)
                  const PopupMenuItem<_MembersOverflowAction>(
                    key: ValueKey('members-overflow-network-diagnostics'),
                    value: _MembersOverflowAction.networkDiagnostics,
                    child: Text('Network diagnostics'),
                  ),
                if (mgmt != null)
                  PopupMenuItem<_MembersOverflowAction>(
                    key: const ValueKey('members-overflow-close-room'),
                    value: _MembersOverflowAction.closeRoom,
                    child: Text(
                      'Close room',
                      style: TextStyle(color: scheme.error),
                    ),
                  ),
              ],
            ),
        ],
      ),
      body: TunnBackdrop(
        palette: widget.palette,
        child: SafeArea(
          child: ListenableBuilder(
            listenable: widget.roomController,
            builder: (context, _) {
              if (mgmt == null) {
                return Padding(
                  padding: const EdgeInsets.all(TunnSpace.lg),
                  child: SizedBox(
                    width: double.infinity,
                    child: Card(
                      elevation: 0,
                      color: scheme.surfaceContainerHighest,
                      child: Padding(
                        padding: const EdgeInsets.all(TunnSpace.lg),
                        child: Text(
                          'Room management is unavailable for this connection.',
                          style: Theme.of(context).textTheme.bodyMedium
                              ?.copyWith(color: scheme.onSurfaceVariant),
                        ),
                      ),
                    ),
                  ),
                );
              }
              return SingleChildScrollView(
                padding: const EdgeInsets.fromLTRB(
                  TunnSpace.lg,
                  TunnSpace.md,
                  TunnSpace.lg,
                  TunnSpace.xxl,
                ),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.stretch,
                  children: [
                    SegmentedButton<RoomMembersTab>(
                      key: const ValueKey('room-info-tabs'),
                      segments: const <ButtonSegment<RoomMembersTab>>[
                        ButtonSegment<RoomMembersTab>(
                          value: RoomMembersTab.nodes,
                          icon: Icon(Icons.computer_rounded, size: 18),
                          label: Text('Nodes'),
                        ),
                        ButtonSegment<RoomMembersTab>(
                          value: RoomMembersTab.devices,
                          icon: Icon(Icons.devices_rounded, size: 18),
                          label: Text('Devices'),
                        ),
                      ],
                      selected: <RoomMembersTab>{_tab},
                      onSelectionChanged: (selection) =>
                          setState(() => _tab = selection.first),
                    ),
                    const SizedBox(height: TunnSpace.xl),
                    RoomMembersView(
                      controller: mgmt,
                      activeTab: _tab,
                      identity: widget.roomController.identity,
                      canUpgradeToHardwareKey:
                          widget.roomController.canUpgradeToHardwareKey,
                      isUpgradingHardwareKey:
                          widget.roomController.isUpgradingHardwareKey,
                      hardwareUpgradeError:
                          widget.roomController.hardwareUpgradeError,
                      onUpgradeHardwareKey: () async {
                        final result = await mgmt.upgradeDeviceToHardwareKey(
                          widget.roomController,
                        );
                        if (!context.mounted) return;
                        if (result.succeeded) {
                          showTunnToast(
                            context,
                            result.warning ??
                                'Upgraded to ${result.backingLabel}',
                          );
                        } else if (result.errorMessage != null) {
                          showTunnToast(context, result.errorMessage!);
                        }
                      },
                    ),
                  ],
                ),
              );
            },
          ),
        ),
      ),
    );
  }
}
