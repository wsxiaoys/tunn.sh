import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/presentation/onboarding_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_info_page.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/room/presentation/widgets/invite_sheet.dart';

import '../../support/room_doubles.dart';

final DateTime _fixedNow = DateTime.utc(2026, 4, 1, 12);

/// Pumps enough frames for sheet/tab animations to finish when an indeterminate
/// spinner (e.g. waiting status or in-flight netcheck) prevents [pumpAndSettle].
Future<void> _pumpAnimation(WidgetTester tester) async {
  for (var i = 0; i < 10; i++) {
    await tester.pump(const Duration(milliseconds: 50));
  }
}

Future<RoomController> _readyRoomController({
  String roomId = 'calm-otter-42',
  List<RoomNode> nodes = const <RoomNode>[],
}) async {
  final repository = InMemoryRoomRepository(paired: true);
  final client = FakeRoomClient(
    info: RoomInfo(room: roomId, self: 'phone-1', nodes: nodes),
  );
  final controller = RoomController(repository, client);
  await controller.init();
  return controller;
}

RoomManagementController _mockManagementController({
  String roomId = 'calm-otter-42',
  List<RoomNode>? nodes,
  List<RoomDevice>? devices,
  ActiveInvite? invite,
}) {
  return RoomManagementController(
    service: MockRoomManagementService(
      roomId: roomId,
      initialNodes: nodes,
      initialDevices: devices,
      initialInvite: invite,
      clock: () => _fixedNow,
    ),
    clock: () => _fixedNow,
  );
}

void main() {
  group('OnboardingPage two-path flow', () {
    testWidgets('shows create/join options and toggles cleanly to pairing', (
      tester,
    ) async {
      final repository = InMemoryRoomRepository(paired: false);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'calm-otter-42',
          self: 'phone-1',
          nodes: <RoomNode>[],
        ),
      );
      final controller = RoomController(repository, client);
      await controller.init();
      addTearDown(controller.dispose);

      var createCalls = 0;
      await tester.pumpWidget(
        MaterialApp(
          home: ListenableBuilder(
            listenable: controller,
            builder: (context, _) => OnboardingPage(
              controller: controller,
              palette: AppPalette.catppuccin,
              scanQr: (_) async => null,
              onCreateRoom: () async {
                createCalls += 1;
              },
            ),
          ),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.text('Connect your machines'), findsOneWidget);
      expect(
        find.widgetWithText(FilledButton, 'Create a room'),
        findsOneWidget,
      );
      expect(
        find.widgetWithText(OutlinedButton, 'Join an existing room'),
        findsOneWidget,
      );

      await tester.tap(find.byKey(const ValueKey('onboarding-create-room')));
      await tester.pumpAndSettle();
      expect(createCalls, 1);

      // Switch to existing-room pairing view.
      await tester.tap(find.byKey(const ValueKey('onboarding-join-existing')));
      await tester.pumpAndSettle();
      expect(find.text('Pair with your room'), findsOneWidget);
      expect(find.text('Scan QR code'), findsOneWidget);
      expect(find.text('Paste pairing link'), findsOneWidget);

      // Switch back to create/join options.
      final backButton = find.byKey(
        const ValueKey('onboarding-back-to-choose'),
      );
      await tester.ensureVisible(backButton);
      await tester.tap(backButton);
      await tester.pumpAndSettle();
      expect(find.text('Connect your machines'), findsOneWidget);
      expect(find.text('Create a room'), findsOneWidget);
    });
  });

  group('RoomPage management integration', () {
    testWidgets(
      'shows upgraded empty nodes card, + Add header button, and active invite banner states',
      (tester) async {
        final roomController = await _readyRoomController();
        addTearDown(roomController.dispose);
        final mgmt = _mockManagementController(nodes: const <RoomNode>[]);
        addTearDown(mgmt.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: RoomPage(
              controller: roomController,
              managementController: mgmt,
              hasOpenWork: () => false,
              palette: AppPalette.catppuccin,
              onOpenTerminal: (_, {String? initialTabId}) {},
              onOpenAppearance: () {},
              onOpenRoomInfo: () {},
              onDisconnect: () {},
              clock: () => _fixedNow,
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('room-add-node-button')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('room-empty-add-computer')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('room-active-invite-banner')),
          findsNothing,
        );

        // Start an invite via the empty-state primary button, then minimize.
        await tester.tap(find.byKey(const ValueKey('room-empty-add-computer')));
        await _pumpAnimation(tester);
        expect(find.byType(AddComputerSheet), findsOneWidget);
        expect(
          find.text('ssh tunn.sh connect --code K7QW2-9XM4T | sh'),
          findsOneWidget,
        );

        await tester.tap(find.byKey(const ValueKey('add-computer-minimize')));
        await _pumpAnimation(tester);
        expect(find.byType(AddComputerSheet), findsNothing);

        // Waiting banner appears below the room header.
        expect(
          find.text('Invite K7QW2-9XM4T active · Tap to open'),
          findsOneWidget,
        );

        // Simulate an incoming claim and verify pending approval banner.
        await mgmt.simulateIncomingClaim(suggestedName: 'workstation-a');
        await tester.pump();
        expect(
          find.text('Approval needed: workstation-a · Tap to review'),
          findsOneWidget,
        );

        // Tapping the banner re-opens the sheet directly in approval state.
        await tester.tap(
          find.byKey(const ValueKey('room-active-invite-banner')),
        );
        await _pumpAnimation(tester);
        expect(find.text('Connection request'), findsOneWidget);
        expect(find.text('Approve'), findsOneWidget);
      },
    );
  });

  group('Invite sheets', () {
    testWidgets(
      'AddComputerSheet handles waiting, copy, pending approval, deny, approve, and cancel',
      (tester) async {
        String? copied;
        tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
          SystemChannels.platform,
          (call) async {
            if (call.method == 'Clipboard.setData') {
              final args = call.arguments as Map<Object?, Object?>;
              copied = args['text'] as String?;
            }
            return null;
          },
        );
        addTearDown(
          () => tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
            SystemChannels.platform,
            null,
          ),
        );

        final mgmt = _mockManagementController(nodes: const <RoomNode>[]);
        addTearDown(mgmt.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Builder(
                builder: (context) => Center(
                  child: FilledButton(
                    onPressed: () => showAddComputerSheet(
                      context,
                      controller: mgmt,
                    ),
                    child: const Text('Open'),
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);

        expect(find.text('Add a computer'), findsOneWidget);
        expect(find.text('09:42'), findsOneWidget);
        expect(
          find.text('Waiting for your computer to connect…'),
          findsOneWidget,
        );

        await tester.tap(find.byKey(const ValueKey('add-computer-copy')));
        await tester.pump();
        expect(copied, 'ssh tunn.sh connect --code K7QW2-9XM4T | sh');

        // Incoming claim switches to approval state.
        await mgmt.simulateIncomingClaim(suggestedName: 'workstation-a');
        await tester.pump();
        expect(find.text('Connection request'), findsOneWidget);
        expect(
          find.textContaining('SHA256:7fA3bC9dE1fG5hJ2kL8mN4pQ0rS6tU3vW9xY1zA5bC2'),
          findsOneWidget,
        );

        // Deny returns to waiting state.
        await tester.tap(find.byKey(const ValueKey('invite-approval-deny')));
        await tester.pump();
        expect(
          find.text('Waiting for your computer to connect…'),
          findsOneWidget,
        );

        // New claim, rename, and approve.
        await mgmt.simulateIncomingClaim(suggestedName: 'workstation-a');
        await tester.pump();
        await tester.enterText(
          find.byKey(const ValueKey('invite-approval-name-input')),
          'gpu-runner',
        );
        await tester.tap(find.byKey(const ValueKey('invite-approval-approve')));
        await _pumpAnimation(tester);

        expect(find.byType(AddComputerSheet), findsNothing);
        expect(mgmt.activeInvite, isNull);
        expect(mgmt.nodes.map((n) => n.name), contains('gpu-runner'));

        // Re-open and cancel invite.
        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);
        await tester.tap(find.byKey(const ValueKey('add-computer-cancel')));
        await _pumpAnimation(tester);
        expect(mgmt.activeInvite, isNull);
      },
    );

    testWidgets(
      'AddDeviceSheet supports Pair app QR/approval and SSH key tabs',
      (tester) async {
        final mgmt = _mockManagementController();
        addTearDown(mgmt.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Builder(
                builder: (context) => Center(
                  child: FilledButton(
                    onPressed: () => showAddDeviceSheet(
                      context,
                      controller: mgmt,
                    ),
                    child: const Text('Open'),
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);

        expect(find.text('Add a device'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('add-device-qr-plate')),
          findsOneWidget,
        );
        expect(find.text('05:00'), findsOneWidget);
        expect(
          find.text('https://app.tunn.sh/#t=mock-pair-D4RP8-3VN6K'),
          findsOneWidget,
        );

        // Switch to SSH key tab and test validation + valid addition.
        await tester.tap(find.text('SSH key'));
        await _pumpAnimation(tester);
        expect(
          find.byKey(const ValueKey('add-device-ssh-form')),
          findsOneWidget,
        );

        await tester.enterText(
          find.byKey(const ValueKey('add-device-ssh-key-input')),
          'not-a-key',
        );
        await tester.tap(find.byKey(const ValueKey('add-device-ssh-submit')));
        await tester.pump();
        expect(
          find.textContaining('valid OpenSSH public key'),
          findsOneWidget,
        );

        await tester.enterText(
          find.byKey(const ValueKey('add-device-ssh-key-input')),
          'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockKeyData1234567890 phone-2',
        );
        await tester.enterText(
          find.byKey(const ValueKey('add-device-ssh-name-input')),
          'work-laptop',
        );
        await tester.tap(find.byKey(const ValueKey('add-device-ssh-submit')));
        await _pumpAnimation(tester);

        expect(find.byType(AddDeviceSheet), findsNothing);
        expect(mgmt.devices.map((d) => d.name), contains('work-laptop'));
      },
    );
  });

  group('RoomInfoPage Members & Diagnostics', () {
    testWidgets(
      'defaults to Members, switches to Diagnostics, manages nodes/devices, guards last device, and confirms close room',
      (tester) async {
        final roomController = await _readyRoomController(
          nodes: MockRoomManagementService.defaultNodes,
        );
        addTearDown(roomController.dispose);
        final mgmt = _mockManagementController();
        addTearDown(mgmt.dispose);

        var closedCallbackCount = 0;
        final netcheck = FakeNetcheckProbe.manual();
        final ping = FakePingProbe.manual();

        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: roomController,
              managementController: mgmt,
              palette: AppPalette.catppuccin,
              netcheckProbe: netcheck,
              pingProbe: ping,
              onRoomClosed: () => closedCallbackCount += 1,
            ),
          ),
        );
        await tester.pump();

        // SegmentedButton defaults to Members.
        expect(find.byKey(const ValueKey('room-info-tabs')), findsOneWidget);
        expect(find.text('workstation-a'), findsOneWidget);
        expect(find.text('build-box'), findsOneWidget);
        expect(find.text('phone-1'), findsOneWidget);
        expect(find.text('This device'), findsOneWidget);
        expect(find.text('laptop-1'), findsOneWidget);

        // Switch to Diagnostics and verify existing netcheck card is shown.
        await tester.tap(find.text('Diagnostics'));
        await _pumpAnimation(tester);
        expect(find.text('LOCAL NETWORK'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('room-info-netcheck')),
          findsOneWidget,
        );

        // Switch back to Members.
        await tester.tap(find.text('Members'));
        await _pumpAnimation(tester);

        // Rename node.
        await tester.tap(
          find.byKey(const ValueKey('member-node-menu:workstation-a')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Rename'));
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(const ValueKey('member-prompt-input')),
          'workstation-prime',
        );
        await tester.tap(find.byKey(const ValueKey('member-prompt-confirm')));
        await tester.pumpAndSettle();
        expect(find.text('workstation-prime'), findsOneWidget);

        // Edit node note.
        await tester.tap(
          find.byKey(const ValueKey('member-node-menu:workstation-prime')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Edit note'));
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(const ValueKey('member-prompt-input')),
          'GPU dev box',
        );
        await tester.tap(find.byKey(const ValueKey('member-prompt-confirm')));
        await tester.pumpAndSettle();
        expect(find.textContaining('GPU dev box'), findsOneWidget);

        // Revoke node with confirmation dialog.
        await tester.tap(
          find.byKey(const ValueKey('member-node-menu:build-box')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Revoke'));
        await tester.pumpAndSettle();
        expect(find.text('Revoke build-box?'), findsOneWidget);
        await tester.tap(find.byKey(const ValueKey('member-revoke-confirm')));
        await tester.pumpAndSettle();
        expect(find.text('build-box'), findsNothing);

        // Revoke second device (laptop-1).
        await tester.ensureVisible(
          find.byKey(const ValueKey('member-device-menu:laptop-1')),
        );
        await tester.tap(
          find.byKey(const ValueKey('member-device-menu:laptop-1')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Revoke'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('member-revoke-confirm')));
        await tester.pumpAndSettle();
        expect(find.text('laptop-1'), findsNothing);

        // With only 1 device left (phone-1), Revoke is disabled with clear subtitle.
        await tester.ensureVisible(
          find.byKey(const ValueKey('member-device-menu:phone-1')),
        );
        await tester.tap(
          find.byKey(const ValueKey('member-device-menu:phone-1')),
        );
        await tester.pumpAndSettle();
        final lastRevokeItem = tester.widget<PopupMenuItem<Object?>>(
          find.byKey(const ValueKey('member-device-revoke:phone-1')),
        );
        expect(lastRevokeItem.enabled, isFalse);
        expect(find.text('Last device cannot be revoked'), findsOneWidget);

        // Dismiss popup menu.
        await tester.tapAt(const Offset(10, 10));
        await tester.pumpAndSettle();

        // Danger zone: Close room requires typing exact room ID.
        await tester.ensureVisible(
          find.byKey(const ValueKey('close-room-button')),
        );
        await tester.tap(find.byKey(const ValueKey('close-room-button')));
        await tester.pumpAndSettle();

        final submitFinder = find.byKey(
          const ValueKey('close-room-confirm-submit'),
        );
        expect(tester.widget<FilledButton>(submitFinder).onPressed, isNull);

        await tester.enterText(
          find.byKey(const ValueKey('close-room-confirm-input')),
          'wrong-room',
        );
        await tester.pump();
        expect(tester.widget<FilledButton>(submitFinder).onPressed, isNull);

        await tester.enterText(
          find.byKey(const ValueKey('close-room-confirm-input')),
          'calm-otter-42',
        );
        await tester.pump();
        expect(tester.widget<FilledButton>(submitFinder).onPressed, isNotNull);

        await tester.tap(submitFinder);
        await tester.pumpAndSettle();
        expect(mgmt.roomClosed, isTrue);
        expect(closedCallbackCount, 1);
      },
    );
  });
}
