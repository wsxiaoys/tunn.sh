import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/ipad_mock/domain/ipad_mock_models.dart';
import 'package:tunn_app/features/ipad_mock/presentation/widgets/desktop_mock_modals.dart';
import 'package:tunn_app/features/ipad_mock/presentation/widgets/ipad_inbox_view.dart';
import 'package:tunn_app/features/ipad_mock/presentation/widgets/ipad_inspector_pane.dart';
import 'package:tunn_app/features/ipad_mock/presentation/widgets/ipad_mock_soft_keyboard.dart';
import 'package:tunn_app/features/ipad_mock/presentation/widgets/ipad_quick_switcher.dart';
import 'package:tunn_app/features/ipad_mock/presentation/widgets/ipad_sidebar.dart';
import 'package:tunn_app/features/ipad_mock/presentation/widgets/ipad_terminal_canvas.dart';
import 'package:tunn_app/features/ipad_mock/presentation/widgets/ipad_web_preview_pane.dart';
import 'package:tunn_app/features/ipad_mock/presentation/widgets/ipad_workspace_header.dart';

/// Top-level interactive iPad workspace UI mock.
///
/// Self-contained and driven by [IpadWorkspaceMockController]. Adapts across
/// wide landscape (`>= 960pt`) and portrait/split-view (`< 960pt`) viewports
/// without overflowing, and supports hardware keyboard shortcuts (`⌘K`, `⌘\`,
/// `⌘B`, `⌘I`, `Esc`).
class IpadWorkspaceMockPage extends StatefulWidget {
  const IpadWorkspaceMockPage({
    super.key,
    this.controller,
  });

  static const double wideBreakpoint = 960;
  static const double splitInspectorBreakpoint = 1100;

  final IpadWorkspaceMockController? controller;

  @override
  State<IpadWorkspaceMockPage> createState() => _IpadWorkspaceMockPageState();
}

class _IpadWorkspaceMockPageState extends State<IpadWorkspaceMockPage> {
  IpadWorkspaceMockController? _ownedController;

  IpadWorkspaceMockController get _controller =>
      widget.controller ?? _ownedController!;

  @override
  void initState() {
    super.initState();
    if (widget.controller == null) {
      _ownedController = IpadWorkspaceMockController();
    }
  }

  @override
  void dispose() {
    _ownedController?.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: _controller,
      builder: (context, _) {
        final baseTheme = AppTheme.build(
          brightness: _controller.brightness,
          palette: _controller.palette,
        );
        final buttonTextStyle = WidgetStatePropertyAll<TextStyle?>(
          baseTheme.textTheme.labelLarge?.copyWith(
            fontWeight: FontWeight.w600,
            letterSpacing: 0.1,
          ),
        );
        final theme = baseTheme.copyWith(
          filledButtonTheme: FilledButtonThemeData(
            style: baseTheme.filledButtonTheme.style?.copyWith(
              textStyle: buttonTextStyle,
            ),
          ),
          textButtonTheme: TextButtonThemeData(
            style: baseTheme.textButtonTheme.style?.copyWith(
              textStyle: buttonTextStyle,
            ),
          ),
        );
        return Theme(
          data: theme,
          child: _controller.onboardingOpen
              ? DesktopOnboardingMockView(controller: _controller)
              : LayoutBuilder(
            builder: (context, constraints) {
              final width = constraints.maxWidth;
              final isWide = width >= IpadWorkspaceMockPage.wideBreakpoint;
              final canInlineInspector =
                  width >= IpadWorkspaceMockPage.splitInspectorBreakpoint;
              final showInspector =
                  _controller.filesInspectorOpen &&
                  _controller.destination == IpadMainDestination.terminal;

              return CallbackShortcuts(
                bindings: <ShortcutActivator, VoidCallback>{
                  const SingleActivator(LogicalKeyboardKey.keyK, meta: true):
                      () {
                        if (_controller.quickSwitcherOpen) {
                          _controller.closeQuickSwitcher();
                        } else {
                          _controller.openQuickSwitcher();
                        }
                      },
                  const SingleActivator(
                    LogicalKeyboardKey.backslash,
                    meta: true,
                  ): () {
                    if (isWide) {
                      _controller.toggleSidebarMode();
                    } else {
                      _controller.setPortraitDrawerOpen(
                        !_controller.portraitDrawerOpen,
                      );
                    }
                  },
                  const SingleActivator(LogicalKeyboardKey.keyB, meta: true):
                      _controller.toggleFilesInspector,
                  const SingleActivator(LogicalKeyboardKey.keyI, meta: true):
                      _controller.openInbox,
                  const SingleActivator(LogicalKeyboardKey.escape): () {
                    if (_controller.quickSwitcherOpen) {
                      _controller.closeQuickSwitcher();
                    } else if (_controller.portraitDrawerOpen) {
                      _controller.setPortraitDrawerOpen(false);
                    } else if (_controller.filesInspectorOpen &&
                        !canInlineInspector) {
                      _controller.closeFilesInspector();
                    }
                  },
                },
                child: Focus(
                  autofocus: true,
                  child: Scaffold(
                    backgroundColor: _controller.palette.canvasFor(
                      _controller.brightness,
                    ),
                    body: SafeArea(
                      child: Column(
                        children: <Widget>[
                          Expanded(
                            child: Stack(
                              children: <Widget>[
                                // Base horizontal workspace layout
                                Row(
                                  children: <Widget>[
                                    if (isWide)
                                      _buildWideSidebar()
                                    else
                                      IpadSlimRail(
                                        key: const Key('ipad_slim_rail'),
                                        controller: _controller,
                                        onExpand: () => _controller
                                            .setPortraitDrawerOpen(true),
                                      ),

                                    // Main workspace pane (Terminal or Inbox)
                                    Expanded(
                                      child:
                                          _controller.destination ==
                                              IpadMainDestination.inbox
                                          ? IpadInboxView(
                                              controller: _controller,
                                            )
                                          : Column(
                                              children: <Widget>[
                                                IpadWorkspaceHeader(
                                                  controller: _controller,
                                                ),
                                                Expanded(
                                                  child: _buildTerminalArea(
                                                    isWide: isWide,
                                                  ),
                                                ),
                                              ],
                                            ),
                                    ),

                                    // Inline split right inspector on wide viewports
                                    if (showInspector && canInlineInspector)
                                      IpadInspectorPane(
                                        controller: _controller,
                                      ),
                                  ],
                                ),

                                // Portrait slide-over expanded sidebar overlay
                                if (!isWide && _controller.portraitDrawerOpen)
                                  Positioned.fill(
                                    child: Stack(
                                      children: <Widget>[
                                        GestureDetector(
                                          key: const Key(
                                            'portrait_drawer_scrim',
                                          ),
                                          onTap: () => _controller
                                              .setPortraitDrawerOpen(false),
                                          child: ColoredBox(
                                            color: Colors.black.withValues(
                                              alpha: 0.45,
                                            ),
                                            child: const SizedBox.expand(),
                                          ),
                                        ),
                                        Align(
                                          alignment: Alignment.centerLeft,
                                          child: IpadExpandedSidebar(
                                            key: const Key(
                                              'portrait_expanded_sidebar',
                                            ),
                                            controller: _controller,
                                            isOverlay: true,
                                            onCollapse: () => _controller
                                                .setPortraitDrawerOpen(false),
                                          ),
                                        ),
                                      ],
                                    ),
                                  ),

                                // Overlay right inspector on narrower viewports (< 1100pt)
                                if (showInspector && !canInlineInspector)
                                  Positioned.fill(
                                    child: Stack(
                                      children: <Widget>[
                                        GestureDetector(
                                          key: const Key(
                                            'inspector_overlay_scrim',
                                          ),
                                          onTap:
                                              _controller.closeFilesInspector,
                                          child: ColoredBox(
                                            color: Colors.black.withValues(
                                              alpha: 0.4,
                                            ),
                                            child: const SizedBox.expand(),
                                          ),
                                        ),
                                        Align(
                                          alignment: Alignment.centerRight,
                                          child: IpadInspectorPane(
                                            controller: _controller,
                                            isOverlay: true,
                                          ),
                                        ),
                                      ],
                                    ),
                                  ),

                                // Floating Quick Switcher (⌘K)
                                if (_controller.quickSwitcherOpen)
                                  IpadQuickSwitcherOverlay(
                                    controller: _controller,
                                  ),

                                // Centered Room Info & Diagnostics Modal
                                if (_controller.roomInfoOpen)
                                  DesktopRoomInfoModal(
                                    controller: _controller,
                                  ),
                              ],
                            ),
                          ),

                          // Simulated iPadOS full-width soft keyboard
                          if (_controller.softKeyboardOpen)
                            IpadMockSoftKeyboard(
                              palette: _controller.palette,
                              brightness: _controller.brightness,
                              onDismiss: () =>
                                  _controller.setSoftKeyboardOpen(false),
                            ),
                        ],
                      ),
                    ),
                  ),
                ),
              );
            },
          ),
        );
      },
    );
  }

  Widget _buildTerminalArea({required bool isWide}) {
    final hairline = _controller.palette.hairlineFor(_controller.brightness);
    return switch (_controller.previewMode) {
      IpadPreviewMode.closed => IpadTerminalCanvas(controller: _controller),
      IpadPreviewMode.full => IpadWebPreviewPane(controller: _controller),
      IpadPreviewMode.split =>
        isWide
            ? Row(
                children: <Widget>[
                  Expanded(child: IpadTerminalCanvas(controller: _controller)),
                  VerticalDivider(width: 1, thickness: 1, color: hairline),
                  Expanded(child: IpadWebPreviewPane(controller: _controller)),
                ],
              )
            : Column(
                children: <Widget>[
                  Expanded(child: IpadTerminalCanvas(controller: _controller)),
                  Divider(height: 1, thickness: 1, color: hairline),
                  Expanded(child: IpadWebPreviewPane(controller: _controller)),
                ],
              ),
    };
  }

  Widget _buildWideSidebar() {
    return switch (_controller.sidebarMode) {
      IpadSidebarMode.expanded => IpadExpandedSidebar(
        key: const Key('ipad_expanded_sidebar'),
        controller: _controller,
        onCollapse: _controller.toggleSidebarMode,
      ),
      IpadSidebarMode.rail => IpadSlimRail(
        key: const Key('ipad_slim_rail'),
        controller: _controller,
        onExpand: _controller.toggleSidebarMode,
      ),
      IpadSidebarMode.hidden => const SizedBox.shrink(),
    };
  }
}
