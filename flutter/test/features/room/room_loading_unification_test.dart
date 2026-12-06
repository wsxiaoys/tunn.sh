import 'dart:async';
import 'dart:convert';

import 'package:conduit/app/app_shell.dart';
import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/core/presentation/tunn_loading.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:conduit/features/browser/presentation/browser_hub_page.dart';
import 'package:conduit/features/browser/presentation/browser_workspace_controller.dart';
import 'package:conduit/features/room/data/pairing_client.dart';
import 'package:conduit/features/room/domain/netcheck_probe.dart';
import 'package:conduit/features/room/domain/netcheck_result.dart';
import 'package:conduit/features/room/domain/ping_probe.dart';
import 'package:conduit/features/room/domain/ping_result.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/inbox_page.dart';
import 'package:conduit/features/room/presentation/onboarding_page.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_info_page.dart';
import 'package:conduit/features/room/presentation/room_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

class _HangingNetcheckProbe implements NetcheckProbe {
  @override
  Future<NetcheckResult> run(String relayHost) =>
      Completer<NetcheckResult>().future;
}

class _HangingPingProbe implements PingProbe {
  @override
  Future<PingResult> run({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) => Completer<PingResult>().future;
}

class _ScriptedSocket implements PairingSocket {
  final StreamController<Object?> server = StreamController<Object?>();

  @override
  Stream<Object?> get messages => server.stream;

  @override
  void send(String text) {}

  @override
  Future<void> close() async {
    if (!server.isClosed) unawaited(server.close());
  }

  void push(Map<String, Object?> m) => server.add(jsonEncode(m));
}

class _HangingRoomRepository extends InMemoryRoomRepository {
  @override
  Future<RelayConfig> loadRelay() => Completer<RelayConfig>().future;
}

void main() {
  group('Room / Inbox / RoomInfo / Onboarding loading unification', () {
    testWidgets(
      'RoomPage pull-to-refresh shows only RefreshIndicator with no duplicate spinner',
      (tester) async {
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [RoomNode(name: 'workstation-a', online: true)],
          ),
        );
        final controller = RoomController(
          InMemoryRoomRepository(paired: true),
          client,
        );
        await controller.init();
        final ws = TerminalWorkspaceController(NoNetworkTerminalRepository());
        addTearDown(ws.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: RoomPage(
              controller: controller,
              hasOpenWork: () => ws.sessions.isNotEmpty,
              palette: AppPalette.tunn,
              onOpenTerminal: (_, {String? initialTabId}) {},
              onOpenAppearance: () {},
              onOpenRoomInfo: () {},
              onLock: () {},
              onDisconnect: () {},
            ),
          ),
        );
        await tester.pumpAndSettle();

        client.gate = Completer<void>();
        await tester.fling(find.text('ab12'), const Offset(0, 320), 800);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 250));

        expect(controller.refreshTrigger, RefreshTrigger.pull);
        // AppBar refresh button must NOT show a second spinner while
        // RefreshIndicator is active, and no inline Nodes spinner exists.
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('room-appbar-refresh')),
            matching: find.byType(CircularProgressIndicator),
          ),
          findsNothing,
        );
        expect(find.byType(CircularProgressIndicator), findsNothing);

        client.gate!.complete();
        await tester.pumpAndSettle();
      },
    );

    testWidgets(
      'InboxPage manual refresh shows AppBar spinner and deduplicates concurrent taps',
      (tester) async {
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                online: true,
                agents: [
                  RoomAgent(
                    tab: 't1',
                    title: 'api-server',
                    status: AgentStatus(
                      state: AgentState.blocked,
                      kind: AgentBlockedKind.permission,
                    ),
                  ),
                ],
              ),
            ],
          ),
        );
        final controller = RoomController(
          InMemoryRoomRepository(paired: true),
          client,
        );
        await controller.init();
        final initialFetches = client.fetchCount;
        final ws = TerminalWorkspaceController(NoNetworkTerminalRepository());
        addTearDown(ws.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: InboxPage(
              controller: controller,
              hasOpenWork: () => ws.sessions.isNotEmpty,
              palette: AppPalette.tunn,
              entries: const [],
              onMarkRead: (_) {},
              onMarkUnread: (_) {},
              onArchive: (_) {},
              onUnarchive: (_, {bool asUnread = false}) {},
              onMarkAllRead: () {},
              onArchiveRead: () {},
              onOpenItem: (_) {},
              onOpenRoomTab: () {},
              onOpenAppearance: () {},
              onLock: () {},
              onDisconnect: () {},
            ),
          ),
        );
        await tester.pumpAndSettle();

        client.gate = Completer<void>();
        await tester.tap(find.byKey(const ValueKey('room-appbar-refresh')));
        await tester.pump();

        expect(controller.refreshTrigger, RefreshTrigger.manual);
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('room-appbar-refresh')),
            matching: find.byType(CircularProgressIndicator),
          ),
          findsOneWidget,
        );
        // Repeat tap & direct concurrent refresh() are deduplicated.
        await tester.tap(find.byKey(const ValueKey('room-appbar-refresh')));
        unawaited(controller.refresh());
        await tester.pump();
        expect(client.fetchCount, initialFetches + 1);

        client.gate!.complete();
        await tester.pumpAndSettle();
        expect(find.byType(CircularProgressIndicator), findsNothing);
      },
    );

    testWidgets(
      'RoomInfoPage spins only running node pings and renders static queue icon for queued nodes',
      (tester) async {
        final controller = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'ab12',
              self: 'dev',
              nodes: [
                RoomNode(name: 'workstation-a', online: true),
                RoomNode(name: 'gpu-box', online: true),
                RoomNode(name: 'build-host', online: true),
              ],
            ),
          ),
        );
        await controller.init();

        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: controller,
              palette: AppPalette.tunn,
              netcheckProbe: _HangingNetcheckProbe(),
              pingProbe: _HangingPingProbe(),
              maxConcurrentPings: 1,
            ),
          ),
        );
        await tester.pump();

        await tester.tap(
          find.byKey(const ValueKey('room-info-ping-workstation-a')),
        );
        await tester.pump();
        await tester.tap(find.byKey(const ValueKey('room-info-ping-gpu-box')));
        await tester.pump();
        await tester.tap(
          find.byKey(const ValueKey('room-info-ping-build-host')),
        );
        await tester.pump();

        // 1 spinner in Netcheck + 1 spinner in the single running node = 2 total
        // (queued nodes show static schedule icons instead of spinners).
        expect(find.byType(CircularProgressIndicator), findsNWidgets(2));
        expect(
          find.byKey(const ValueKey('room-info-ping-queued-gpu-box')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('room-info-ping-queued-build-host')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'Onboarding pairing approval stays on OnboardingPage Connecting status until room loads',
      (tester) async {
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [RoomNode(name: 'workstation-a', online: true)],
          ),
        )..gate = Completer<void>();
        final socket = _ScriptedSocket();
        final controller = RoomController(
          InMemoryRoomRepository(),
          client,
          pairingClient: SocketPairingClient(
            connect: (uri, {required origin}) async => socket,
          ),
        );
        final ws = TerminalWorkspaceController(NoNetworkTerminalRepository());
        addTearDown(ws.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: AppShell(
              roomController: controller,
              terminalRepository: NoNetworkTerminalRepository(),
              workspaceController: ws,
              themeController: ThemeController(InMemoryThemePreferences()),
              lockController: AppLockController(AlwaysAuthenticates()),
              sftpRepository: NoNetworkSftpRepository(),
              browserStorage: BrowserStorageRepository(MemoryKvStore()),
            ),
          ),
        );
        for (var i = 0; i < 10; i++) {
          await tester.pump(const Duration(milliseconds: 20));
        }
        expect(find.byType(OnboardingPage), findsOneWidget);

        final pairDone = controller.pairWithLink(
          'https://app.tunn.sh/pair#t=secret123',
        );
        await tester.pump();
        socket.push({
          'type': 'challenge',
          'nonce': base64.encode(List<int>.filled(32, 7)),
        });
        await tester.pump();
        socket.push({
          'type': 'welcome',
          'room': 'ab12',
          'name': 'dev',
          'jump': 'tunn.sh',
        });
        for (var i = 0; i < 10; i++) {
          await tester.pump(const Duration(milliseconds: 20));
        }

        // Still on OnboardingPage with its dedicated _ConnectingStatus (never
        // snapped to a blank bare-spinner Scaffold).
        expect(find.byType(OnboardingPage), findsOneWidget);
        expect(find.byKey(const ValueKey('onboarding-connecting')), findsOneWidget);
        expect(find.text('Connecting to your room…'), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);

        client.gate!.complete();
        await pairDone;
        for (var i = 0; i < 10; i++) {
          await tester.pump(const Duration(milliseconds: 20));
        }
        expect(find.byType(OnboardingPage), findsNothing);
      },
    );

    testWidgets(
      'RoomPage and InboxPage suppress AppBar refresh spinner while room is null and loading',
      (tester) async {
        final repo = InMemoryRoomRepository(paired: true);
        await repo.createIdentity();
        final client = FakeRoomClient()..gate = Completer<void>();
        final controller = RoomController(repo, client);
        unawaited(controller.init());
        final ws = TerminalWorkspaceController(NoNetworkTerminalRepository());
        addTearDown(ws.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: RoomPage(
              controller: controller,
              hasOpenWork: () => ws.sessions.isNotEmpty,
              palette: AppPalette.tunn,
              onOpenTerminal: (_, {String? initialTabId}) {},
              onOpenAppearance: () {},
              onOpenRoomInfo: () {},
              onLock: () {},
              onDisconnect: () {},
            ),
          ),
        );
        await tester.pump();

        expect(controller.room, isNull);
        expect(controller.status, RoomStatus.connecting);
        expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('room-appbar-refresh')),
            matching: find.byType(CircularProgressIndicator),
          ),
          findsNothing,
        );

        await tester.pumpWidget(
          MaterialApp(
            home: InboxPage(
              controller: controller,
              hasOpenWork: () => ws.sessions.isNotEmpty,
              palette: AppPalette.tunn,
              entries: const [],
              onMarkRead: (_) {},
              onMarkUnread: (_) {},
              onArchive: (_) {},
              onUnarchive: (_, {bool asUnread = false}) {},
              onMarkAllRead: () {},
              onArchiveRead: () {},
              onOpenItem: (_) {},
              onOpenRoomTab: () {},
              onOpenAppearance: () {},
              onLock: () {},
              onDisconnect: () {},
            ),
          ),
        );
        await tester.pump();

        expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('room-appbar-refresh')),
            matching: find.byType(CircularProgressIndicator),
          ),
          findsNothing,
        );

        // BrowserHubPage renders its hub immediately instead of a null-room
        // surface overlay, so its AppBar refresh button must keep spinning.
        final browserWs = BrowserWorkspaceController(
          startProxy: () => Completer<TunnSocksEndpoint>().future,
        );
        addTearDown(browserWs.dispose);
        await tester.pumpWidget(
          MaterialApp(
            home: BrowserHubPage(
              workspace: browserWs,
              roomController: controller,
              hasOpenWork: () =>
                  ws.sessions.isNotEmpty || browserWs.tabCount > 0,
              palette: AppPalette.tunn,
              onOpenBrowser: () {},
              onOpenAppearance: () {},
              onLock: () {},
              onDisconnect: () {},
            ),
          ),
        );
        await tester.pump();

        expect(find.byType(TunnSurfaceOverlay), findsNothing);
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('room-appbar-refresh')),
            matching: find.byType(CircularProgressIndicator),
          ),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'AppShell uses unified TunnSurfaceOverlay in RoomStatus.loading before connecting',
      (tester) async {
        final controller = RoomController(
          _HangingRoomRepository(),
          FakeRoomClient(),
        );
        final ws = TerminalWorkspaceController(NoNetworkTerminalRepository());
        addTearDown(ws.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: AppShell(
              roomController: controller,
              terminalRepository: NoNetworkTerminalRepository(),
              workspaceController: ws,
              themeController: ThemeController(InMemoryThemePreferences()),
              lockController: AppLockController(AlwaysAuthenticates()),
              sftpRepository: NoNetworkSftpRepository(),
              browserStorage: BrowserStorageRepository(MemoryKvStore()),
            ),
          ),
        );
        await tester.pump();

        expect(controller.status, RoomStatus.loading);
        expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
      },
    );
  });
}
