import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/room_web_hub_view.dart';

/// Top-level `Web` tab scaffold hosting [RoomWebHubView] with shared room
/// AppBar actions.
class WebHubPage extends StatelessWidget {
  const WebHubPage({
    required this.workspace,
    required this.palette,
    required this.onOpenBrowser,
    required this.appBarActions,
    this.isActive = true,
    this.focusAddress = false,
    this.onFocusAddressConsumed,
    super.key,
  });

  final BrowserWorkspaceController workspace;
  final AppPalette palette;
  final VoidCallback onOpenBrowser;
  final List<Widget> appBarActions;
  final bool isActive;
  final bool focusAddress;
  final VoidCallback? onFocusAddressConsumed;

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(
        title: const Text('Web'),
        actions: appBarActions,
      ),
      body: TunnBackdrop(
        palette: palette,
        child: SafeArea(
          child: SingleChildScrollView(
            padding: const EdgeInsets.fromLTRB(
              TunnSpace.lg,
              TunnSpace.md,
              TunnSpace.lg,
              TunnSpace.xxl,
            ),
            child: RoomWebHubView(
              workspace: workspace,
              onOpenBrowser: onOpenBrowser,
              isActive: isActive,
              focusAddress: focusAddress,
              onFocusAddressConsumed: onFocusAddressConsumed,
            ),
          ),
        ),
      ),
    );
  }
}
