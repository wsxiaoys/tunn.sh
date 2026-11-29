import 'package:conduit/core/presentation/conduit_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:flutter/material.dart';

/// The room home: the room's name, your identity in it, and the live list of
/// nodes you can reach — the same shape `app.tunn.sh` renders. Tapping an
/// online node opens a two-hop terminal; the file action opens SFTP.
class RoomPage extends StatelessWidget {
  const RoomPage({
    required this.controller,
    required this.palette,
    required this.onOpenTerminal,
    required this.onOpenFiles,
    required this.onOpenMachines,
    required this.onOpenTrustedKeys,
    required this.onLock,
    super.key,
  });

  final RoomController controller;
  final AppPalette palette;
  final ValueChanged<RoomNode> onOpenTerminal;
  final ValueChanged<RoomNode> onOpenFiles;
  final VoidCallback onOpenMachines;
  final VoidCallback onOpenTrustedKeys;
  final VoidCallback onLock;

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(
        title: const Text('Room'),
        actions: [
          IconButton(
            tooltip: 'Refresh',
            onPressed: controller.refresh,
            icon: const Icon(Icons.refresh_rounded),
          ),
          PopupMenuButton<_RoomMenuAction>(
            onSelected: (action) => _handleMenu(context, action),
            itemBuilder: (context) => const [
              PopupMenuItem(
                value: _RoomMenuAction.machines,
                child: Text('Saved machines'),
              ),
              PopupMenuItem(
                value: _RoomMenuAction.trustedKeys,
                child: Text('Trusted host keys'),
              ),
              PopupMenuItem(value: _RoomMenuAction.lock, child: Text('Lock')),
            ],
          ),
        ],
      ),
      body: ConduitBackdrop(
        palette: palette,
        child: SafeArea(
          child: ListenableBuilder(
            listenable: controller,
            builder: (context, _) => _buildBody(context),
          ),
        ),
      ),
    );
  }

  void _handleMenu(BuildContext context, _RoomMenuAction action) {
    switch (action) {
      case _RoomMenuAction.machines:
        onOpenMachines();
      case _RoomMenuAction.trustedKeys:
        onOpenTrustedKeys();
      case _RoomMenuAction.lock:
        onLock();
    }
  }

  Widget _buildBody(BuildContext context) {
    final room = controller.room;
    if (room == null) {
      if (controller.status == RoomStatus.error) {
        return _ErrorState(
          message: controller.errorMessage ?? 'Could not load the room.',
          onRetry: controller.refresh,
          onReenroll: controller.showOnboarding,
        );
      }
      return const Center(child: CircularProgressIndicator());
    }

    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return RefreshIndicator(
      color: colorScheme.primary,
      onRefresh: controller.refresh,
      child: ListView(
        padding: const EdgeInsets.fromLTRB(18, 12, 18, 40),
        children: [
          _RoomHeader(room: room),
          const SizedBox(height: 16),
          Row(
            children: [
              const ConduitSectionLabel('Nodes'),
              const SizedBox(width: 8),
              if (controller.status == RoomStatus.connecting)
                const SizedBox(
                  width: 13,
                  height: 13,
                  child: CircularProgressIndicator(strokeWidth: 2),
                ),
            ],
          ),
          const SizedBox(height: 10),
          if (room.nodes.isEmpty)
            _EmptyNodes(isAdmin: room.admin)
          else
            for (final node in room.nodes) ...[
              _NodeCard(
                node: node,
                onOpenTerminal: () => onOpenTerminal(node),
                onOpenFiles: () => onOpenFiles(node),
              ),
              const SizedBox(height: 8),
            ],
          if (controller.errorMessage != null) ...[
            const SizedBox(height: 12),
            Text(
              controller.errorMessage!,
              style: TextStyle(color: colorScheme.error),
            ),
          ],
        ],
      ),
    );
  }
}

enum _RoomMenuAction { machines, trustedKeys, lock }

class _RoomHeader extends StatelessWidget {
  const _RoomHeader({required this.room});

  final RoomInfo room;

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
                Icon(Icons.groups_rounded, color: colorScheme.primary),
                const SizedBox(width: 10),
                Expanded(
                  child: Text(
                    room.room,
                    style: theme.textTheme.titleLarge?.copyWith(
                      fontWeight: FontWeight.w800,
                    ),
                  ),
                ),
                if (room.admin)
                  const ConduitStatusPill(
                    label: 'admin',
                    color: Color(0xFF3B82F6),
                  ),
              ],
            ),
            const SizedBox(height: 6),
            Text(
              'you are ${room.self.isEmpty ? 'unknown' : room.self}',
              style: theme.textTheme.bodyMedium?.copyWith(
                color: colorScheme.onSurfaceVariant,
              ),
            ),
          ],
        ),
      ),
    );
  }
}

class _NodeCard extends StatelessWidget {
  const _NodeCard({
    required this.node,
    required this.onOpenTerminal,
    required this.onOpenFiles,
  });

  final RoomNode node;
  final VoidCallback onOpenTerminal;
  final VoidCallback onOpenFiles;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    final online = node.online;
    return Opacity(
      opacity: online ? 1.0 : 0.55,
      child: Card(
        elevation: 0,
        color: colorScheme.surfaceContainerHighest,
        child: ListTile(
          onTap: online ? onOpenTerminal : null,
          leading: Container(
            width: 10,
            height: 10,
            decoration: BoxDecoration(
              shape: BoxShape.circle,
              color: online ? const Color(0xFF22C55E) : colorScheme.outline,
            ),
          ),
          title: Text(
            node.name,
            style: theme.textTheme.titleMedium?.copyWith(
              fontWeight: FontWeight.w700,
            ),
          ),
          subtitle: Text(
            [
              online ? (node.platform.isEmpty ? 'online' : node.platform) : 'offline',
              if (node.note.isNotEmpty) node.note,
            ].join(' · '),
            maxLines: 2,
            overflow: TextOverflow.ellipsis,
          ),
          trailing: online
              ? IconButton(
                  tooltip: 'Files',
                  onPressed: onOpenFiles,
                  icon: const Icon(Icons.folder_outlined),
                )
              : null,
        ),
      ),
    );
  }
}

class _EmptyNodes extends StatelessWidget {
  const _EmptyNodes({required this.isAdmin});

  final bool isAdmin;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      elevation: 0,
      color: theme.colorScheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(16),
        child: Text(
          isAdmin
              ? 'No nodes yet. On the machine you want to reach, run '
                    '`ssh tunn.sh connect | sh`.'
              : 'No nodes are reachable with your key yet. Ask an admin to '
                    'make nodes reachable.',
          style: theme.textTheme.bodyMedium?.copyWith(height: 1.35),
        ),
      ),
    );
  }
}

class _ErrorState extends StatelessWidget {
  const _ErrorState({
    required this.message,
    required this.onRetry,
    required this.onReenroll,
  });

  final String message;
  final VoidCallback onRetry;
  final VoidCallback onReenroll;

  @override
  Widget build(BuildContext context) {
    final colorScheme = Theme.of(context).colorScheme;
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(24),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.cloud_off_rounded, size: 40, color: colorScheme.error),
            const SizedBox(height: 12),
            Text(message, textAlign: TextAlign.center),
            const SizedBox(height: 16),
            Row(
              mainAxisAlignment: MainAxisAlignment.center,
              children: [
                TextButton(onPressed: onReenroll, child: const Text('Re-enroll')),
                const SizedBox(width: 8),
                FilledButton(onPressed: onRetry, child: const Text('Retry')),
              ],
            ),
          ],
        ),
      ),
    );
  }
}
