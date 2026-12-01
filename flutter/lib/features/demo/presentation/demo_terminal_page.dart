import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/sftp/data/demo_sftp_repository.dart';
import 'package:conduit/features/sftp/domain/upload_manifest.dart';
import 'package:conduit/features/terminal/data/demo_ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';

/// The in-app demo: the ordinary terminal screen, running the bundled
/// [DemoTerminalSession] and offering the bundled files tree from the header's
/// files button — no room, no key, no node, no socket. It exists so an App
/// Review can exercise the client from a review device, and it is the answer to
/// App Store guideline 4.2.
///
/// It owns its own [TerminalWorkspaceController], so the demo's session never
/// touches the room's live sessions; entering and leaving the demo writes
/// nothing to the saved targets or the room identity.
class DemoTerminalPage extends StatefulWidget {
  const DemoTerminalPage({
    required this.themeController,
    this.sshRepository,
    super.key,
  });

  final ThemeController themeController;

  /// The app's real terminal repository. The demo opens only [demoRoomTarget],
  /// which is served locally, so this is never connected through; it is here so
  /// a test can pass an instrumented repository that throws on any use and
  /// prove the demo path opens no SSH client.
  final SshTerminalRepository? sshRepository;

  @override
  State<DemoTerminalPage> createState() => _DemoTerminalPageState();
}

class _DemoTerminalPageState extends State<DemoTerminalPage> {
  late final TerminalWorkspaceController _workspace;

  @override
  void initState() {
    super.initState();
    _workspace = TerminalWorkspaceController(
      DemoSshTerminalRepository(fallback: widget.sshRepository),
    );
    _workspace.open(demoRoomTarget);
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
      sftpRepository: const DemoSftpRepository(),
      uploadManifestRepository: const _DemoUploadManifestRepository(),
    );
  }
}

/// An upload manifest that keeps nothing: the demo's uploads are in-memory, so
/// there is no cleanup ledger to persist.
class _DemoUploadManifestRepository implements UploadManifestRepository {
  const _DemoUploadManifestRepository();

  @override
  Future<List<UploadManifestEntry>> entriesFor(String hostId) async =>
      const <UploadManifestEntry>[];

  @override
  Future<void> setEntries(
    String hostId,
    List<UploadManifestEntry> entries,
  ) async {}
}
