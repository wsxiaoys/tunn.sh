import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/onboarding_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/core_doubles.dart';
import '../support/room_doubles.dart';
import '../support/terminal_doubles.dart';
import 'app_shell_test_support.dart';

class _ErroringRoomClient implements RoomClient {
  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async {
    throw const AppFailure('relay unreachable');
  }
}

void main() {
  group('AppShell room-leaving teardown', () {
    testWidgets(
      'tapping Re-enroll from room error state closes terminal sessions, closes browser tabs, and stops SOCKS proxy',
      (tester) async {
        final terminalRepo = FakeTerminalRepository.immediate(
          FakeTerminalSession(),
        );
        final workspace = TerminalWorkspaceController(terminalRepo);
        addTearDown(workspace.dispose);

        final socksBackend = FakeSocksBackend();
        final proxy = TunnSocksProxy(socksBackend);
        final browserStorage = BrowserStorageRepository(MemoryKvStore());
        final browserWorkspace = BrowserWorkspaceController(
          startProxy: () async =>
              proxy.start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY'),
          socksProxy: proxy,
          storage: browserStorage,
        );
        addTearDown(browserWorkspace.dispose);

        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          _ErroringRoomClient(),
        );
        addTearDown(roomController.dispose);

        await mountAppShell(
          tester,
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspace,
          browserStorage: browserStorage,
          deps: AppShellDeps(
            socksProxy: proxy,
            controllers: AppShellControllers(
              browserWorkspace: browserWorkspace,
            ),
          ),
        );

        expect(roomController.status, RoomStatus.error);

        // Simulate active terminal session, browser tab, and running SOCKS proxy.
        final session = workspace.open(buildHost('gpu'));
        await session.connect();
        browserWorkspace.newTab(url: 'http://gpu.tunn:8080');
        proxy.start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY');
        expect(workspace.sessions, hasLength(1));
        expect(browserWorkspace.tabCount, 1);
        expect(proxy.isRunning, isTrue);

        // Tap Re-enroll on the error page (Inbox tab is selected by default).
        final reenroll = find.text('Re-enroll');
        expect(reenroll, findsOneWidget);
        await tester.tap(reenroll);
        await settleAppShell(tester);

        expect(roomController.status, RoomStatus.needsSetup);
        expect(find.byType(OnboardingPage), findsOneWidget);
        expect(workspace.sessions, isEmpty);
        expect(browserWorkspace.tabCount, 0);
        expect(proxy.isRunning, isFalse);
        expect(socksBackend.stoppedAddrs, ['127.0.0.1:54321']);
      },
    );

    testWidgets(
      'Room-menu Disconnect closes terminal sessions, closes browser tabs, and stops SOCKS proxy',
      (tester) async {
        final terminalRepo = FakeTerminalRepository.immediate(
          FakeTerminalSession(),
        );
        final workspace = TerminalWorkspaceController(terminalRepo);
        addTearDown(workspace.dispose);

        final socksBackend = FakeSocksBackend();
        final proxy = TunnSocksProxy(socksBackend);
        final browserStorage = BrowserStorageRepository(MemoryKvStore());
        final browserWorkspace = BrowserWorkspaceController(
          startProxy: () async =>
              proxy.start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY'),
          socksProxy: proxy,
          storage: browserStorage,
        );
        addTearDown(browserWorkspace.dispose);

        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'r1',
              self: 'ios',
              nodes: [
                RoomNode(
                  name: 'gpu',
                  status: NodeStatus.online,
                  hostKey: 'ssh-ed25519 AAAA',
                ),
              ],
            ),
          ),
        );
        addTearDown(roomController.dispose);

        await mountAppShell(
          tester,
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspace,
          browserStorage: browserStorage,
          deps: AppShellDeps(
            socksProxy: proxy,
            controllers: AppShellControllers(
              browserWorkspace: browserWorkspace,
            ),
          ),
        );

        expect(roomController.status, RoomStatus.ready);

        // Open a terminal session, browser tab, and start SOCKS proxy.
        final session = workspace.open(buildHost('gpu'));
        await session.connect();
        browserWorkspace.newTab(url: 'http://gpu.tunn:8080');
        proxy.start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: 'KEY');
        expect(workspace.sessions, hasLength(1));
        expect(browserWorkspace.tabCount, 1);
        expect(proxy.isRunning, isTrue);

        // Switch to Room tab, open overflow menu, tap Disconnect, confirm dialog.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);

        await tester.tap(
          find.byWidgetPredicate((widget) => widget is PopupMenuButton),
        );
        await settleAppShell(tester);

        await tester.tap(find.text('Disconnect'));
        await settleAppShell(tester);

        // Confirm the disconnect dialog (open work triggers confirmation).
        final confirmButton = find.widgetWithText(FilledButton, 'Disconnect');
        if (confirmButton.evaluate().isNotEmpty) {
          await tester.tap(confirmButton);
          await settleAppShell(tester);
        } else {
          final textConfirm = find.widgetWithText(TextButton, 'Disconnect');
          if (textConfirm.evaluate().isNotEmpty) {
            await tester.tap(textConfirm);
            await settleAppShell(tester);
          }
        }

        expect(roomController.status, RoomStatus.needsSetup);
        expect(find.byType(OnboardingPage), findsOneWidget);
        expect(workspace.sessions, isEmpty);
        expect(browserWorkspace.tabCount, 0);
        expect(proxy.isRunning, isFalse);
        expect(socksBackend.stoppedAddrs, ['127.0.0.1:54321']);
      },
    );

    testWidgets(
      'disconnecting while a pushed route is open pops routes to root so OnboardingPage is not covered',
      (tester) async {
        final terminalRepo = FakeTerminalRepository.completing();
        final workspace = TerminalWorkspaceController(terminalRepo);
        addTearDown(workspace.dispose);

        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'r1',
              self: 'ios',
              nodes: [
                RoomNode(
                  name: 'gpu',
                  status: NodeStatus.online,
                  hostKey: 'ssh-ed25519 AAAA',
                ),
              ],
            ),
          ),
        );
        addTearDown(roomController.dispose);

        await mountAppShell(
          tester,
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspace,
        );

        // Open Room tab and push TerminalPage.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(find.text('gpu'));
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsOneWidget);

        // Invoke shell _disconnect while TerminalPage is pushed on top.
        final roomPage = tester.widget<RoomPage>(
          find.byType(RoomPage, skipOffstage: false),
        );
        roomPage.onDisconnect();
        await settleAppShell(tester);

        expect(roomController.status, RoomStatus.needsSetup);
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.byType(OnboardingPage), findsOneWidget);
      },
    );
  });
}
