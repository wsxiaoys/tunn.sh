import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/room/domain/netcheck_probe.dart';
import 'package:conduit/features/room/domain/netcheck_result.dart';
import 'package:conduit/features/room/domain/ping_probe.dart';
import 'package:conduit/features/room/domain/ping_result.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/inbox_page.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_info_page.dart';
import 'package:conduit/features/room/presentation/room_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

class _StubNetcheckProbe implements NetcheckProbe {
  @override
  Future<NetcheckResult> run(String relay) async => const NetcheckResult(
    nat: 'cone',
    external: '203.0.113.1:1234',
    relayRtt: Duration(milliseconds: 12),
    relayRegion: 'sjc',
  );
}

class _StubPingProbe implements PingProbe {
  @override
  Future<PingResult> run({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) async => const PingResult(
    target: 'laptop',
    routes: [],
    verdict: 'ok',
  );
}

void main() {
  const pinnedKey = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestRelayKey123';
  const rotatedKey = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIRotatedKey7890';

  group('RoomInfoPage relay host-key reset', () {
    testWidgets(
      'shows pinned fingerprint and Reset button when hostKey is set, and confirming calls clearRelayHostKey',
      (tester) async {
        final repo = InMemoryRoomRepository(
          relay: const RelayConfig(hostKey: pinnedKey),
          paired: true,
        );
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'meng',
            relayHostKey: rotatedKey,
            nodes: [RoomNode(name: 'laptop', online: true)],
          ),
        );
        final controller = RoomController(repo, client);
        await controller.init();
        expect(controller.relay.hostKey, pinnedKey);

        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: controller,
              palette: AppPalette.catppuccin,
              netcheckProbe: _StubNetcheckProbe(),
              pingProbe: _StubPingProbe(),
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('room-info-relay-host-key')),
          findsOneWidget,
        );
        expect(
          find.text(formatSshHostKeyFingerprint(pinnedKey)),
          findsOneWidget,
        );
        final resetButton = find.byKey(
          const ValueKey('room-info-relay-host-key-reset'),
        );
        expect(resetButton, findsOneWidget);

        // Cancel leaves the pinned key untouched.
        await tester.tap(resetButton);
        await tester.pumpAndSettle();
        expect(find.text('Reset relay host key?'), findsOneWidget);
        await tester.tap(find.text('Cancel'));
        await tester.pumpAndSettle();
        expect(controller.relay.hostKey, pinnedKey);
        expect(client.fetchCount, 1);

        // Confirm clears the old key, refreshes, and re-pins rotatedKey.
        await tester.tap(resetButton);
        await tester.pumpAndSettle();
        await tester.tap(find.widgetWithText(FilledButton, 'Reset'));
        await tester.pumpAndSettle();

        expect(client.fetchCount, 2);
        expect(controller.relay.hostKey, rotatedKey);
        expect(repo.relay.hostKey, rotatedKey);
        expect(
          find.text(formatSshHostKeyFingerprint(rotatedKey)),
          findsOneWidget,
        );
      },
    );

    testWidgets('hides relay host key row when relay.hostKey is empty', (
      tester,
    ) async {
      final repo = InMemoryRoomRepository(
        relay: const RelayConfig(hostKey: ''),
        paired: true,
      );
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'laptop', online: true)],
        ),
      );
      final controller = RoomController(repo, client);
      await controller.init();
      expect(controller.relay.hostKey, isEmpty);

      await tester.pumpWidget(
        MaterialApp(
          home: RoomInfoPage(
            roomController: controller,
            palette: AppPalette.catppuccin,
            netcheckProbe: _StubNetcheckProbe(),
            pingProbe: _StubPingProbe(),
          ),
        ),
      );
      await tester.pumpAndSettle();

      expect(
        find.byKey(const ValueKey('room-info-relay-host-key')),
        findsNothing,
      );
      expect(
        find.byKey(const ValueKey('room-info-relay-host-key-reset')),
        findsNothing,
      );
    });
  });

  group('RoomPage & InboxPage host-key mismatch recovery', () {
    Widget wrapRoomPage(RoomController controller) {
      final ws = TerminalWorkspaceController(NoNetworkTerminalRepository());
      addTearDown(ws.dispose);
      return MaterialApp(
        home: RoomPage(
          controller: controller,
          hasOpenWork: () => ws.sessions.isNotEmpty,
          palette: AppPalette.catppuccin,
          onOpenTerminal: (_, {String? initialTabId}) {},
          onOpenAppearance: () {},
          onOpenRoomInfo: () {},
          onLock: () {},
          onDisconnect: () {},
        ),
      );
    }

    Widget wrapInboxPage(RoomController controller) {
      final ws = TerminalWorkspaceController(NoNetworkTerminalRepository());
      addTearDown(ws.dispose);
      return MaterialApp(
        home: InboxPage(
          controller: controller,
          hasOpenWork: () => ws.sessions.isNotEmpty,
          palette: AppPalette.catppuccin,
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
      );
    }

    testWidgets(
      'RoomPage error view shows Reset host key on mismatch and recovers after confirmation',
      (tester) async {
        final repo = InMemoryRoomRepository(
          relay: const RelayConfig(hostKey: pinnedKey),
          paired: true,
        );
        final client = FakeRoomClient(
          error: const AppFailure(
            'The relay refused the room request.',
            'ssh: handshake failed: knownhosts: key mismatch',
          ),
        );
        final controller = RoomController(repo, client);
        await controller.init();
        expect(controller.isHostKeyMismatch, isTrue);

        await tester.pumpWidget(wrapRoomPage(controller));
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('room-error-host-key-hint')),
          findsOneWidget,
        );
        final resetButton = find.byKey(
          const ValueKey('room-error-reset-host-key'),
        );
        expect(resetButton, findsOneWidget);
        expect(find.text('Retry'), findsOneWidget);

        // Next fetch succeeds with the rotated key once the pin is cleared.
        client.error = null;
        client.info = const RoomInfo(
          room: 'ab12',
          self: 'meng',
          relayHostKey: rotatedKey,
          nodes: [RoomNode(name: 'laptop', online: true)],
        );

        await tester.tap(resetButton);
        await tester.pumpAndSettle();
        expect(find.text('Reset relay host key?'), findsOneWidget);
        await tester.tap(find.widgetWithText(FilledButton, 'Reset'));
        await tester.pumpAndSettle();

        expect(controller.status, RoomStatus.ready);
        expect(controller.relay.hostKey, rotatedKey);
        expect(find.text('ab12'), findsOneWidget);
      },
    );

    testWidgets(
      'RoomPage error view hides Reset host key for unrelated errors',
      (tester) async {
        final repo = InMemoryRoomRepository(
          relay: const RelayConfig(hostKey: pinnedKey),
          paired: true,
        );
        final client = FakeRoomClient(
          error: const AppFailure(
            'The relay refused the room request.',
            'connection refused',
          ),
        );
        final controller = RoomController(repo, client);
        await controller.init();
        expect(controller.status, RoomStatus.error);
        expect(controller.isHostKeyMismatch, isFalse);

        await tester.pumpWidget(wrapRoomPage(controller));
        await tester.pumpAndSettle();

        expect(find.text('Retry'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('room-error-host-key-hint')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('room-error-reset-host-key')),
          findsNothing,
        );
      },
    );

    testWidgets(
      'InboxPage error view shows Reset host key on mismatch and hides it for unrelated errors',
      (tester) async {
        final repo = InMemoryRoomRepository(
          relay: const RelayConfig(hostKey: pinnedKey),
          paired: true,
        );
        final client = FakeRoomClient(
          error: const AppFailure(
            'The relay refused the room request.',
            'Host key verification failed',
          ),
        );
        final controller = RoomController(repo, client);
        await controller.init();
        expect(controller.isHostKeyMismatch, isTrue);

        await tester.pumpWidget(wrapInboxPage(controller));
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('room-error-host-key-hint')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('room-error-reset-host-key')),
          findsOneWidget,
        );

        // Unrelated error hides the reset action.
        client.error = const AppFailure('Network unreachable.');
        await controller.refresh();
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('room-error-reset-host-key')),
          findsNothing,
        );
      },
    );
  });
}
