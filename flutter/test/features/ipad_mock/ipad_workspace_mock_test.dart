import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/ipad_mock/domain/ipad_mock_models.dart';
import 'package:tunn_app/features/ipad_mock/presentation/ipad_workspace_mock_page.dart';

void main() {
  Future<IpadWorkspaceMockController> pumpWorkspace(
    WidgetTester tester, {
    required Size size,
    IpadWorkspaceMockController? controller,
  }) async {
    final ctrl = controller ?? IpadWorkspaceMockController();
    await tester.binding.setSurfaceSize(size);
    addTearDown(() async {
      await tester.binding.setSurfaceSize(null);
      if (controller == null) {
        ctrl.dispose();
      }
    });
    await tester.pumpWidget(
      MaterialApp(
        home: IpadWorkspaceMockPage(controller: ctrl),
      ),
    );
    await tester.pumpAndSettle();
    return ctrl;
  }

  group('IpadWorkspaceMockPage responsive layout', () {
    testWidgets('renders landscape iPad Pro 11" (1194x834) without overflow', (
      tester,
    ) async {
      await pumpWorkspace(tester, size: const Size(1194, 834));

      expect(find.byKey(const Key('ipad_expanded_sidebar')), findsOneWidget);
      expect(find.byKey(const Key('ipad_slim_rail')), findsNothing);
      expect(find.text('calm-cedar-42'), findsOneWidget);
      expect(find.byKey(const Key('header_node_name')), findsOneWidget);
      expect(find.byKey(const Key('blocked_approval_bar')), findsOneWidget);
      expect(tester.takeException(), isNull);
    });

    testWidgets('renders landscape iPad Pro 13" (1366x1024) without overflow', (
      tester,
    ) async {
      final controller = await pumpWorkspace(
        tester,
        size: const Size(1366, 1024),
      );
      controller.toggleFilesInspector();
      await tester.pumpAndSettle();

      expect(find.byKey(const Key('ipad_expanded_sidebar')), findsOneWidget);
      expect(find.byKey(const Key('ipad_inspector_pane')), findsOneWidget);
      expect(find.byKey(const Key('inspector_overlay_scrim')), findsNothing);
      expect(tester.takeException(), isNull);
    });

    testWidgets(
      'renders portrait (834x1194) with slim rail and slide-over sidebar overlay',
      (tester) async {
        await pumpWorkspace(tester, size: const Size(834, 1194));

        expect(find.byKey(const Key('ipad_slim_rail')), findsOneWidget);
        expect(find.byKey(const Key('ipad_expanded_sidebar')), findsNothing);
        expect(
          find.byKey(const Key('portrait_expanded_sidebar')),
          findsNothing,
        );

        await tester.tap(find.byKey(const Key('rail_expand_button')));
        await tester.pumpAndSettle();

        expect(
          find.byKey(const Key('portrait_expanded_sidebar')),
          findsOneWidget,
        );
        expect(find.byKey(const Key('portrait_drawer_scrim')), findsOneWidget);

        await tester.tap(find.byKey(const Key('portrait_drawer_scrim')));
        await tester.pumpAndSettle();

        expect(
          find.byKey(const Key('portrait_expanded_sidebar')),
          findsNothing,
        );
        expect(tester.takeException(), isNull);
      },
    );
  });

  group('IpadWorkspaceMockPage sidebar & node interactions', () {
    testWidgets(
      'collapsing a node hides nested tabs and shows collapsed attention pill',
      (tester) async {
        await pumpWorkspace(tester, size: const Size(1194, 834));

        expect(find.byKey(const Key('sidebar_tab_ws-claude')), findsOneWidget);
        expect(
          find.byKey(const Key('node_collapsed_attention_workstation-a')),
          findsNothing,
        );

        await tester.tap(find.byKey(const Key('node_header_workstation-a')));
        await tester.pumpAndSettle();

        expect(find.byKey(const Key('sidebar_tab_ws-claude')), findsNothing);
        expect(
          find.byKey(const Key('node_collapsed_attention_workstation-a')),
          findsOneWidget,
        );
        expect(find.text('1 blocked'), findsOneWidget);
      },
    );

    testWidgets('switching tabs across nodes updates header and terminal', (
      tester,
    ) async {
      await pumpWorkspace(tester, size: const Size(1194, 834));

      expect(
        tester.widget<Text>(find.byKey(const Key('header_node_name'))).data,
        'workstation-a',
      );
      expect(
        tester.widget<Text>(find.byKey(const Key('header_tab_title'))).data,
        'Claude · DB Migration',
      );

      await tester.tap(find.byKey(const Key('sidebar_tab_bl-pi')));
      await tester.pumpAndSettle();

      expect(
        tester.widget<Text>(find.byKey(const Key('header_node_name'))).data,
        'build-linux',
      );
      expect(
        tester.widget<Text>(find.byKey(const Key('header_tab_title'))).data,
        'Pi · Release Artifacts',
      );
      expect(find.byKey(const Key('terminal_output_bl-pi')), findsOneWidget);
    });

    testWidgets('filtering nodes (All, Active, Attention) updates list', (
      tester,
    ) async {
      await pumpWorkspace(tester, size: const Size(1194, 834));

      // All: 4 nodes
      expect(find.byKey(const Key('node_header_workstation-a')), findsOneWidget);
      expect(find.byKey(const Key('node_header_gpu-box')), findsOneWidget);
      expect(find.byKey(const Key('node_header_dev-laptop')), findsOneWidget);

      // Active: only online nodes
      await tester.tap(find.byKey(const Key('node_filter_active')));
      await tester.pumpAndSettle();
      expect(find.byKey(const Key('node_header_workstation-a')), findsOneWidget);
      expect(find.byKey(const Key('node_header_build-linux')), findsOneWidget);
      expect(find.byKey(const Key('node_header_gpu-box')), findsNothing);
      expect(find.byKey(const Key('node_header_dev-laptop')), findsNothing);

      // Attention: nodes with blocked/error tabs
      await tester.tap(find.byKey(const Key('node_filter_attention')));
      await tester.pumpAndSettle();
      expect(find.byKey(const Key('node_header_workstation-a')), findsOneWidget);
      expect(find.byKey(const Key('node_header_build-linux')), findsOneWidget);
      expect(find.byKey(const Key('node_header_gpu-box')), findsNothing);

      // Back to All
      await tester.tap(find.byKey(const Key('node_filter_all')));
      await tester.pumpAndSettle();
      expect(find.byKey(const Key('node_header_gpu-box')), findsOneWidget);
    });

    testWidgets('adding a new tab to an online node selects it immediately', (
      tester,
    ) async {
      final controller = await pumpWorkspace(
        tester,
        size: const Size(1194, 834),
      );
      final beforeCount = controller.selectedNode.tabs.length;

      await tester.tap(find.byKey(const Key('node_add_tab_workstation-a')));
      await tester.pumpAndSettle();

      expect(controller.selectedNode.tabs.length, beforeCount + 1);
      expect(
        tester.widget<Text>(find.byKey(const Key('header_tab_title'))).data,
        'zsh #4',
      );
    });
  });

  group('IpadWorkspaceMockPage workflows', () {
    testWidgets(
      'approving a blocked agent clears approval bar and decrements inbox badge',
      (tester) async {
        final controller = await pumpWorkspace(
          tester,
          size: const Size(1194, 834),
        );

        expect(controller.unreadInboxCount, 2);
        expect(find.byKey(const Key('blocked_approval_bar')), findsOneWidget);

        await tester.tap(find.byKey(const Key('approve_blocked_button')));
        await tester.pumpAndSettle();

        expect(controller.selectedTab?.state, AgentState.working);
        expect(find.byKey(const Key('blocked_approval_bar')), findsNothing);
        expect(controller.unreadInboxCount, 1);
      },
    );

    testWidgets(
      'Files inspector and wide Web Preview (50/50 split & full expand)',
      (tester) async {
        final controller = await pumpWorkspace(
          tester,
          size: const Size(1366, 1024),
        );

        expect(find.byKey(const Key('ipad_inspector_pane')), findsNothing);
        expect(find.byKey(const Key('ipad_web_preview_pane')), findsNothing);

        // Open Files inspector
        await tester.tap(find.byKey(const Key('header_files_button')));
        await tester.pumpAndSettle();

        expect(find.byKey(const Key('ipad_inspector_pane')), findsOneWidget);
        expect(find.byKey(const Key('inspector_diff_preview')), findsOneWidget);

        await tester.tap(find.byKey(const Key('inspector_file_1')));
        await tester.pumpAndSettle();
        expect(find.textContaining('0042_ipad_layout_prefs.py'), findsWidgets);

        // Open Web Preview -> closes narrow Files inspector and enters 50/50 split
        await tester.tap(find.byKey(const Key('header_preview_button')));
        await tester.pumpAndSettle();

        expect(controller.previewMode, IpadPreviewMode.split);
        expect(find.byKey(const Key('ipad_inspector_pane')), findsNothing);
        expect(find.byKey(const Key('ipad_web_preview_pane')), findsOneWidget);
        expect(find.byKey(const Key('terminal_output_ws-claude')), findsOneWidget);
        expect(find.text('http://localhost:3000/dashboard'), findsOneWidget);

        // Expand Web Preview to full main canvas
        await tester.tap(find.byKey(const Key('preview_expand_toggle')));
        await tester.pumpAndSettle();

        expect(controller.previewMode, IpadPreviewMode.full);
        expect(find.byKey(const Key('ipad_web_preview_pane')), findsOneWidget);
        expect(find.byKey(const Key('terminal_output_ws-claude')), findsNothing);

        // Close Web Preview -> returns to terminal
        await tester.tap(find.byKey(const Key('preview_close_button')));
        await tester.pumpAndSettle();

        expect(controller.previewMode, IpadPreviewMode.closed);
        expect(find.byKey(const Key('ipad_web_preview_pane')), findsNothing);
        expect(find.byKey(const Key('terminal_output_ws-claude')), findsOneWidget);
      },
    );

    testWidgets('switching to Inbox view and jumping back to a terminal tab', (
      tester,
    ) async {
      await pumpWorkspace(tester, size: const Size(1194, 834));

      await tester.tap(find.byKey(const Key('sidebar_inbox_row')));
      await tester.pumpAndSettle();

      expect(find.byKey(const Key('ipad_inbox_view')), findsOneWidget);
      expect(find.byKey(const Key('inbox_card_inbox-1')), findsOneWidget);

      await tester.tap(find.byKey(const Key('inbox_open_terminal_bl-claude')));
      await tester.pumpAndSettle();

      expect(find.byKey(const Key('ipad_inbox_view')), findsNothing);
      expect(
        tester.widget<Text>(find.byKey(const Key('header_node_name'))).data,
        'build-linux',
      );
      expect(
        tester.widget<Text>(find.byKey(const Key('header_tab_title'))).data,
        'Claude · Retry Test',
      );
    });

    testWidgets('opening and filtering the Quick Switcher (⌘K)', (
      tester,
    ) async {
      await pumpWorkspace(tester, size: const Size(1194, 834));

      await tester.tap(find.byKey(const Key('header_quick_switcher_button')));
      await tester.pumpAndSettle();

      expect(find.byKey(const Key('ipad_quick_switcher')), findsOneWidget);

      await tester.enterText(
        find.byKey(const Key('quick_switcher_input')),
        'Codex',
      );
      await tester.pumpAndSettle();

      expect(
        find.byKey(const Key('quick_switcher_item_tab_ws-codex')),
        findsOneWidget,
      );

      await tester.tap(
        find.byKey(const Key('quick_switcher_item_tab_ws-codex')),
      );
      await tester.pumpAndSettle();

      expect(find.byKey(const Key('ipad_quick_switcher')), findsNothing);
      expect(
        tester.widget<Text>(find.byKey(const Key('header_tab_title'))).data,
        'Codex · Layout Tests',
      );
    });

    testWidgets('toggling Dark/Light theme, palette, and Sidebar ↔ Slim Rail', (
      tester,
    ) async {
      final controller = await pumpWorkspace(
        tester,
        size: const Size(1194, 834),
      );

      expect(controller.brightness, Brightness.dark);
      expect(controller.palette, AppPalette.tunn);
      expect(controller.sidebarMode, IpadSidebarMode.expanded);

      await tester.tap(find.byKey(const Key('sidebar_brightness_button')));
      await tester.pumpAndSettle();
      expect(controller.brightness, Brightness.light);

      await tester.tap(find.byKey(const Key('sidebar_palette_button')));
      await tester.pumpAndSettle();
      expect(controller.palette, AppPalette.tokyoNight);

      await tester.tap(find.byKey(const Key('sidebar_collapse_button')));
      await tester.pumpAndSettle();
      expect(controller.sidebarMode, IpadSidebarMode.rail);
      expect(find.byKey(const Key('ipad_slim_rail')), findsOneWidget);
      expect(find.byKey(const Key('ipad_expanded_sidebar')), findsNothing);

      await tester.tap(find.byKey(const Key('rail_expand_button')));
      await tester.pumpAndSettle();
      expect(controller.sidebarMode, IpadSidebarMode.expanded);
      expect(find.byKey(const Key('ipad_expanded_sidebar')), findsOneWidget);
    });

    testWidgets(
      'soft keyboard with compose bar and compact approval bar in landscape (no overflow)',
      (tester) async {
        final controller = await pumpWorkspace(
          tester,
          size: const Size(1194, 834),
        );

        expect(controller.softKeyboardOpen, isFalse);
        expect(find.byKey(const Key('ipad_mock_soft_keyboard')), findsNothing);

        // Tapping Send reply… opens compose bar + soft keyboard and compacts approval bar.
        await tester.tap(find.byKey(const Key('reply_blocked_button')));
        await tester.pumpAndSettle();

        expect(controller.composeBarOpen, isTrue);
        expect(controller.softKeyboardOpen, isTrue);
        expect(find.byKey(const Key('ipad_mock_soft_keyboard')), findsOneWidget);
        expect(find.byKey(const Key('terminal_compose_input')), findsOneWidget);
        expect(find.byKey(const Key('blocked_approval_bar')), findsOneWidget);
        expect(find.byKey(const Key('reply_blocked_button')), findsNothing);

        // Dismiss via soft keyboard's bottom-right hide key.
        await tester.tap(find.byKey(const Key('soft_keyboard_dismiss_key')));
        await tester.pumpAndSettle();

        expect(controller.softKeyboardOpen, isFalse);
        expect(find.byKey(const Key('ipad_mock_soft_keyboard')), findsNothing);
      },
    );

    testWidgets('soft keyboard in portrait (834x1194) renders without overflow', (
      tester,
    ) async {
      final controller = await pumpWorkspace(
        tester,
        size: const Size(834, 1194),
      );

      await tester.tap(find.byKey(const Key('accessory_soft_keyboard_toggle')));
      await tester.pumpAndSettle();

      expect(controller.softKeyboardOpen, isTrue);
      expect(find.byKey(const Key('ipad_mock_soft_keyboard')), findsOneWidget);
      expect(find.byKey(const Key('ipad_slim_rail')), findsOneWidget);

      await tester.tap(find.byKey(const Key('accessory_soft_keyboard_toggle')));
      await tester.pumpAndSettle();
      expect(controller.softKeyboardOpen, isFalse);
    });

    testWidgets(
      'desktop mode (1440x900) hides touch keybar and shows macOS window controls',
      (tester) async {
        final controller = await pumpWorkspace(
          tester,
          size: const Size(1440, 900),
        );
        controller.setDesktopMode(true);
        controller.toggleFilesInspector();
        await tester.pumpAndSettle();

        expect(find.byKey(const Key('desktop_window_controls')), findsOneWidget);
        expect(
          find.byKey(const Key('desktop_terminal_status_strip')),
          findsOneWidget,
        );
        expect(
          find.byKey(const Key('accessory_soft_keyboard_toggle')),
          findsNothing,
        );
        expect(find.byKey(const Key('blocked_approval_bar')), findsNothing);
        expect(find.byKey(const Key('header_compose_button')), findsNothing);
        expect(find.byKey(const Key('ipad_inspector_pane')), findsOneWidget);

        // Clicking room header opens centered Room Info & Diagnostics modal
        await tester.tap(find.byKey(const Key('sidebar_room_header')));
        await tester.pumpAndSettle();
        expect(find.byKey(const Key('desktop_room_info_modal')), findsOneWidget);

        await tester.tap(find.byKey(const Key('room_info_close_button')));
        await tester.pumpAndSettle();
        expect(find.byKey(const Key('desktop_room_info_modal')), findsNothing);

        // Desktop Onboarding (~/.ssh/id_ed25519) transitions cleanly into workspace
        controller.setOnboardingOpen(true);
        await tester.pumpAndSettle();
        expect(find.byKey(const Key('desktop_onboarding_view')), findsOneWidget);

        await tester.tap(find.byKey(const Key('desktop_onboarding_connect')));
        await tester.pumpAndSettle();
        expect(find.byKey(const Key('desktop_onboarding_view')), findsNothing);
        expect(find.byKey(const Key('ipad_expanded_sidebar')), findsOneWidget);
      },
    );
  });
}
