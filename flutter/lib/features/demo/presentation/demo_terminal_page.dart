import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

/// The in-app demo: the ordinary terminal screen, running the bundled local
/// demo session and offering the bundled files tree from the header's files
/// button — no room, no key, no node, no socket. It exists so an App Review
/// can exercise the client from a review device, and it is the answer to App
/// Store guideline 4.2.
///
/// It owns its own [TerminalWorkspaceController], so the demo's session never
/// touches the room's live sessions; entering and leaving the demo writes
/// nothing to the saved targets or the room identity.
class DemoTerminalPage extends StatefulWidget {
  const DemoTerminalPage({
    required this.themeController,
    required this.terminalRepository,
    required this.sftpRepository,
    required this.target,
    super.key,
  });

  final ThemeController themeController;
  final SshTerminalRepository terminalRepository;
  final SftpRepository sftpRepository;
  final RoomTarget target;

  @override
  State<DemoTerminalPage> createState() => _DemoTerminalPageState();
}

class _DemoTerminalPageState extends State<DemoTerminalPage> {
  late final TerminalWorkspaceController _workspace;

  @override
  void initState() {
    super.initState();
    _workspace = TerminalWorkspaceController(widget.terminalRepository);
    _workspace.open(widget.target);
  }

  @override
  void dispose() {
    // Disposing the workspace tears its sessions down (which closes the demo
    // session and cancels its timers) and releases the notifier.
    _workspace.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return TerminalPage(
      workspace: _workspace,
      themeController: widget.themeController,
      sftpRepository: widget.sftpRepository,
    );
  }
}
