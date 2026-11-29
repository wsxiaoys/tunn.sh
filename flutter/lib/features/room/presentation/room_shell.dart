import 'dart:async';

import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:conduit/features/hosts/presentation/hosts_controller.dart';
import 'package:conduit/features/hosts/presentation/hosts_page.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/onboarding_page.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_page.dart';
import 'package:conduit/features/sftp/domain/file_export.dart';
import 'package:conduit/features/sftp/domain/sftp_repository.dart';
import 'package:conduit/features/sftp/domain/upload_manifest.dart';
import 'package:conduit/features/sftp/presentation/sftp_browser_page.dart';
import 'package:conduit/features/terminal/domain/host_key_prompt.dart';
import 'package:conduit/features/terminal/domain/host_key_verifier.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/presentation/host_key_prompt_coordinator.dart';
import 'package:conduit/features/terminal/presentation/host_key_prompt_dialog.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/trusted_keys_page.dart';
import 'package:flutter/material.dart';

/// The room-first home. It routes between onboarding and the room, owns the
/// global host-key prompt loop (so a key prompt raised while connecting to a
/// node is shown even when the room screen is not the top route), and opens the
/// two-hop terminal and SFTP screens for a tapped node.
class RoomShell extends StatefulWidget {
  const RoomShell({
    required this.roomController,
    required this.hostsController,
    required this.terminalRepository,
    required this.workspaceController,
    required this.themeController,
    required this.lockController,
    required this.hostKeyVerifier,
    required this.promptCoordinator,
    required this.sftpRepository,
    required this.uploadManifestRepository,
    required this.fileExport,
    super.key,
  });

  final RoomController roomController;
  final HostsController hostsController;
  final SshTerminalRepository terminalRepository;
  final TerminalWorkspaceController workspaceController;
  final ThemeController themeController;
  final AppLockController lockController;
  final HostKeyVerifier hostKeyVerifier;
  final HostKeyPromptCoordinator promptCoordinator;
  final SftpRepository sftpRepository;
  final UploadManifestRepository uploadManifestRepository;
  final FileExport fileExport;

  @override
  State<RoomShell> createState() => _RoomShellState();
}

class _RoomShellState extends State<RoomShell> {
  bool _terminalPageOpen = false;
  bool _showingHostKeyPrompt = false;

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addPostFrameCallback((_) {
      unawaited(widget.roomController.init());
      _handlePromptChanged();
    });
    widget.promptCoordinator.addListener(_handlePromptChanged);
  }

  @override
  void dispose() {
    widget.promptCoordinator.removeListener(_handlePromptChanged);
    widget.promptCoordinator.rejectAll();
    super.dispose();
  }

  void _handlePromptChanged() {
    if (_showingHostKeyPrompt || !mounted) return;
    if (widget.promptCoordinator.current == null) return;
    _showingHostKeyPrompt = true;
    Future<void>.microtask(() async {
      try {
        while (true) {
          final next = widget.promptCoordinator.current;
          if (next == null) break;
          final decision = await _requestHostKeyDecision(next);
          widget.promptCoordinator.resolve(next, decision);
        }
      } finally {
        _showingHostKeyPrompt = false;
      }
    });
  }

  Future<HostKeyDecision> _requestHostKeyDecision(
    HostKeyPromptRequest request,
  ) async {
    if (!mounted) return HostKeyDecision.reject;
    return await showHostKeyPromptDialog(context: context, request: request) ??
        HostKeyDecision.reject;
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: widget.roomController,
      builder: (context, _) {
        final controller = widget.roomController;
        switch (controller.status) {
          case RoomStatus.loading:
            return const Scaffold(
              body: Center(child: CircularProgressIndicator()),
            );
          case RoomStatus.needsSetup:
            return OnboardingPage(
              controller: controller,
              palette: widget.themeController.palette,
            );
          case RoomStatus.connecting:
            final room = controller.room;
            if (room == null) {
              return const Scaffold(
                body: Center(child: CircularProgressIndicator()),
              );
            }
            return _roomPage(controller);
          case RoomStatus.ready:
          case RoomStatus.error:
            return _roomPage(controller);
        }
      },
    );
  }

  Widget _roomPage(RoomController controller) {
    return RoomPage(
      controller: controller,
      palette: widget.themeController.palette,
      onOpenTerminal: _openTerminal,
      onOpenFiles: _openFiles,
      onOpenMachines: _openMachines,
      onOpenTrustedKeys: _openTrustedKeys,
      onLock: _lock,
    );
  }

  Future<void> _openTerminal(RoomNode node) async {
    if (_terminalPageOpen) return;
    _terminalPageOpen = true;
    widget.workspaceController.open(widget.roomController.hostFor(node));
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => TerminalPage(
          workspace: widget.workspaceController,
          themeController: widget.themeController,
          sftpRepository: widget.sftpRepository,
          uploadManifestRepository: widget.uploadManifestRepository,
        ),
      ),
    );
    _terminalPageOpen = false;
  }

  Future<void> _openFiles(RoomNode node) async {
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => SftpBrowserPage(
          host: widget.roomController.hostFor(node),
          repository: widget.sftpRepository,
          fileExport: widget.fileExport,
          themeController: widget.themeController,
        ),
      ),
    );
  }

  Future<void> _openMachines() async {
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => HostsPage(
          hostsController: widget.hostsController,
          lockController: widget.lockController,
          terminalRepository: widget.terminalRepository,
          workspaceController: widget.workspaceController,
          themeController: widget.themeController,
          hostKeyVerifier: widget.hostKeyVerifier,
          sftpRepository: widget.sftpRepository,
          uploadManifestRepository: widget.uploadManifestRepository,
          fileExport: widget.fileExport,
        ),
      ),
    );
  }

  Future<void> _openTrustedKeys() async {
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => TrustedKeysPage(
          verifier: widget.hostKeyVerifier,
          themeController: widget.themeController,
        ),
      ),
    );
  }

  Future<void> _lock() async {
    await widget.workspaceController.closeAll();
    widget.lockController.lock();
  }
}
