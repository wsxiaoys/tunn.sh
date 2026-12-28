import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/data/native_room_management_service.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/presentation/onboarding_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_info_page.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/room/presentation/widgets/invite_sheet.dart';

import '../../support/mock_room_management_service.dart';
import '../../support/room_doubles.dart';

final DateTime _fixedNow = DateTime.utc(2026, 4, 1, 12);

/// Pumps enough frames for sheet/tab animations to finish when an indeterminate
/// spinner (e.g. waiting status or in-flight netcheck) prevents [pumpAndSettle].
Future<void> _pumpAnimation(WidgetTester tester) async {
  for (var i = 0; i < 10; i++) {
    await tester.pump(const Duration(milliseconds: 50));
  }
}

String _ok(Map<String, Object?> payload) =>
    jsonEncode({'ok': true, 'stdout': jsonEncode(payload)});

String _err(String message) => jsonEncode({'ok': false, 'error': message});

/// Stateful fake control-plane harness wired behind [NativeRoomManagementService]
/// so widget tests exercise the real SSH command builder, JSON parsing,
/// visibility-scoped polling, and RoomController snapshot sync.
class _ControlPlaneHarness {
  _ControlPlaneHarness({
    List<RoomNode>? nodes,
    List<RoomDevice>? devices,
    bool paired = true,
  }) : nodes = List<RoomNode>.from(nodes ?? defaultNodes),
       devices = List<RoomDevice>.from(devices ?? defaultDevices),
       repository = InMemoryRoomRepository(
         paired: paired,
         relay: const RelayConfig(
           host: 'relay.test',
           hostKey: 'ssh-ed25519 AAAA pin',
         ),
       ) {
    roomClient = FakeRoomClient(
      info: _snapshot(),
    );
    roomController = RoomController(repository, roomClient);
    service = NativeRoomManagementService(
      readRoom: () => roomController.room,
      readIdentity: () => roomController.identity,
      readRelay: () => roomController.relay,
      repository: repository,
      clock: () => _fixedNow,
      invoke: _invoke,
    );
    managementController = RoomManagementController(
      service: service,
      clock: () => _fixedNow,
      invitePollInterval: const Duration(milliseconds: 200),
    );
  }

  static final List<RoomNode> defaultNodes = <RoomNode>[
    const RoomNode(
      name: 'workstation-a',
      status: NodeStatus.online,
      platform: 'linux/amd64',
      note: 'primary dev box',
    ),
    const RoomNode(
      name: 'build-box',
      status: NodeStatus.online,
      platform: 'linux/arm64',
      note: 'CI runner',
      restricted: true,
    ),
  ];

  static final List<RoomDevice> defaultDevices = <RoomDevice>[
    RoomDevice(
      name: 'phone-1',
      fingerprint: 'SHA256:9xK4mN2pQ7vR1sT8wY3zA6bC5dE0fG2hJ4kL8mN1pQ0',
      isSelf: true,
      addedAt: DateTime.utc(2026, 3, 12),
    ),
    RoomDevice(
      name: 'laptop-1',
      fingerprint: 'SHA256:4bC8dE2fG6hJ0kL4mN8pQ2rS6tU0vW4xY8zA2bC6dE1',
      isSelf: false,
      addedAt: DateTime.utc(2026, 3, 18),
    ),
  ];

  final String roomId = 'calm-otter-42';
  final List<RoomNode> nodes;
  final List<RoomDevice> devices;
  final InMemoryRoomRepository repository;
  late final FakeRoomClient roomClient;
  late final RoomController roomController;
  late final NativeRoomManagementService service;
  late final RoomManagementController managementController;

  final List<String> commands = <String>[];
  Map<String, Object?>? nextInviteStatus;
  String? inviteCreateError;
  Completer<void>? deviceInviteCreateGate;
  String? denyError;
  String? cancelError;

  Future<void> init() async {
    await roomController.init();
    await managementController.refresh();
  }

  void dispose() {
    managementController.dispose();
    roomController.dispose();
  }

  RoomInfo _snapshot() => RoomInfo(
    room: roomId,
    self: 'phone-1',
    nodes: List<RoomNode>.unmodifiable(nodes),
    devices: List<RoomDevice>.unmodifiable(devices),
  );

  void _pushRoomSnapshot() {
    roomClient.info = _snapshot();
    if (roomController.status != RoomStatus.needsSetup) {
      roomController.applyWatchedRoom(_snapshot());
    }
  }

  Future<String?> _invoke({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String cmd,
  }) async {
    commands.add(cmd);
    if (cmd == 'room create --json') {
      roomClient.info = _snapshot();
      return _ok({'room': roomId, 'self': 'phone-1', 'rev': 1});
    }
    if (cmd == 'invite create --kind node --json') {
      if (inviteCreateError != null) return _err(inviteCreateError!);
      nextInviteStatus = {
        'secret': 'sec-node-1',
        'kind': 'node',
        'state': 'waiting',
        'expires_at': _fixedNow
            .add(const Duration(minutes: 9, seconds: 42))
            .toIso8601String(),
      };
      return _ok({
        'secret': 'sec-node-1',
        'kind': 'node',
        'code': 'K7QW2-9XM4T',
        'command': 'ssh tunn.sh connect --code K7QW2-9XM4T | sh',
        'expires_at': _fixedNow
            .add(const Duration(minutes: 9, seconds: 42))
            .toIso8601String(),
      });
    }
    if (cmd == 'invite create --kind device --json') {
      final gate = deviceInviteCreateGate;
      if (gate != null && !gate.isCompleted) {
        await gate.future;
      }
      if (inviteCreateError != null) return _err(inviteCreateError!);
      nextInviteStatus = {
        'secret': 'sec-dev-1',
        'kind': 'device',
        'state': 'waiting',
        'expires_at': _fixedNow
            .add(const Duration(minutes: 5))
            .toIso8601String(),
      };
      return _ok({
        'secret': 'sec-dev-1',
        'kind': 'device',
        'link': 'https://app.tunn.sh/#t=real-pair-token-D4RP8',
        'expires_at': _fixedNow
            .add(const Duration(minutes: 5))
            .toIso8601String(),
      });
    }
    if (cmd.startsWith('invite status ')) {
      return _ok(
        nextInviteStatus ?? {'secret': 'sec-node-1', 'state': 'waiting'},
      );
    }
    if (cmd.startsWith('invite approve ')) {
      final restricted = cmd.contains('--restricted');
      final nameMatch = RegExp(r'--name\s+("([^"]+)"|(\S+))').firstMatch(cmd);
      final name = nameMatch?.group(2) ?? nameMatch?.group(3) ?? 'auto-node';
      if (cmd.contains('sec-node-')) {
        nodes.add(
          RoomNode(
            name: name,
            status: NodeStatus.online,
            platform: 'linux/amd64',
            restricted: restricted,
          ),
        );
      } else {
        devices.add(
          RoomDevice(
            name: name,
            fingerprint: 'SHA256:paired-device',
            isSelf: false,
            addedAt: _fixedNow,
          ),
        );
      }
      _pushRoomSnapshot();
      return _ok({'kind': 'node', 'name': name, 'fingerprint': 'SHA256:ok'});
    }
    if (cmd.startsWith('invite deny ')) {
      if (denyError != null) return _err(denyError!);
      return _ok({'secret': 'sec-node-1', 'state': 'denied'});
    }
    if (cmd.startsWith('invite cancel ')) {
      if (cancelError != null) return _err(cancelError!);
      return _ok({'secret': 'sec-node-1', 'state': 'canceled'});
    }
    if (cmd.startsWith('device add ')) {
      if (cmd.contains('not-a-key')) {
        return _err('tunn.sh: invalid OpenSSH public key');
      }
      final nameMatch = RegExp(r'--name\s+("([^"]+)"|(\S+))').firstMatch(cmd);
      final name = nameMatch?.group(2) ?? nameMatch?.group(3) ?? 'device-new';
      final dev = RoomDevice(
        name: name,
        fingerprint: 'SHA256:added-ssh-key',
        isSelf: false,
        addedAt: _fixedNow,
      );
      devices.add(dev);
      _pushRoomSnapshot();
      return _ok(dev.toJson());
    }
    if (cmd.startsWith('node edit ')) {
      final parts = cmd.split(' ');
      final target = parts[2];
      final idx = nodes.indexWhere((n) => n.name == target);
      if (idx == -1) return _err('tunn.sh: node not found');
      final existing = nodes[idx];
      var nextName = existing.name;
      var nextNote = existing.note;
      var nextRestricted = existing.restricted;
      final nameMatch = RegExp(r'--name\s+("([^"]+)"|(\S+))').firstMatch(cmd);
      if (nameMatch != null) {
        nextName = nameMatch.group(2) ?? nameMatch.group(3) ?? nextName;
      }
      if (cmd.contains('--restricted=true')) {
        nextRestricted = true;
      } else if (cmd.contains('--restricted=false')) {
        nextRestricted = false;
      }
      nodes[idx] = RoomNode(
        name: nextName,
        status: existing.status,
        platform: existing.platform,
        note: nextNote,
        restricted: nextRestricted,
      );
      _pushRoomSnapshot();
      return _ok({'name': nextName, 'restricted': nextRestricted});
    }
    if (cmd.startsWith('node revoke ')) {
      final target = cmd.split(' ')[2];
      nodes.removeWhere((n) => n.name == target);
      _pushRoomSnapshot();
      return _ok({'revoked': target});
    }
    if (cmd.startsWith('device revoke ')) {
      if (devices.length <= 1) {
        return _err('tunn.sh: cannot revoke the last device');
      }
      final target = cmd.split(' ')[2];
      devices.removeWhere((d) => d.name == target);
      _pushRoomSnapshot();
      return _ok({'revoked': target});
    }
    if (cmd.startsWith('room close --confirm ')) {
      nodes.clear();
      devices.clear();
      return _ok({'room': roomId, 'closed': true});
    }
    return _err('unexpected command: $cmd');
  }
}

void main() {
  group('OnboardingPage create-room path', () {
    testWidgets('Create a room sends room create --json and connects room', (
      tester,
    ) async {
      final harness = _ControlPlaneHarness(paired: false, nodes: const []);
      await harness.init();
      addTearDown(harness.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: ListenableBuilder(
            listenable: harness.roomController,
            builder: (context, _) => OnboardingPage(
              controller: harness.roomController,
              palette: AppPalette.catppuccin,
              scanQr: (_) async => null,
              onCreateRoom: () async {
                await harness.service.createRoom();
                await harness.roomController.connect();
              },
            ),
          ),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.text('Connect your machines'), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('onboarding-create-room')));
      await tester.pumpAndSettle();

      expect(harness.commands, ['room create --json']);
      expect(harness.roomController.status, RoomStatus.ready);
      expect(harness.roomController.room?.room, 'calm-otter-42');
    });
  });

  group('RoomPage management integration', () {
    testWidgets(
      'shows clean empty nodes card without Add button, and active invite banner updated by polling',
      (tester) async {
        final harness = _ControlPlaneHarness(nodes: const <RoomNode>[]);
        await harness.init();
        addTearDown(harness.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: RoomPage(
              controller: harness.roomController,
              managementController: harness.managementController,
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
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('room-empty-add-computer')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('room-empty-nodes-card')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('room-active-invite-banner')),
          findsNothing,
        );

        // Start a background invite (as if started from Members and dismissed).
        await harness.managementController.startInvite(InviteKind.node);
        await tester.pump();

        // Waiting banner appears below the room header.
        expect(
          find.text('Invite K7QW2-9XM4T active · Tap to open'),
          findsOneWidget,
        );

        // Server reports a pending claim on the next poll tick.
        harness.nextInviteStatus = {
          'secret': 'sec-node-1',
          'kind': 'node',
          'state': 'pending',
          'claim': {
            'fingerprint': 'SHA256:7fA3bC9dE1fG5hJ2kL8mN4pQ0rS6tU3vW9xY1zA5bC2',
            'label': 'workstation-a',
          },
        };
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();
        expect(
          find.text('Approval needed: workstation-a · Tap to review'),
          findsOneWidget,
        );

        // Tapping the banner opens the sheet directly in approval state.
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
      'AddComputerSheet polls pending claim, approves with Restricted switch, and supports deny/cancel',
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

        final harness = _ControlPlaneHarness(nodes: const <RoomNode>[]);
        await harness.init();
        addTearDown(harness.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Builder(
                builder: (context) => Center(
                  child: FilledButton(
                    onPressed: () => showAddComputerSheet(
                      context,
                      controller: harness.managementController,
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

        // Poll delivers pending claim.
        harness.nextInviteStatus = {
          'secret': 'sec-node-1',
          'kind': 'node',
          'state': 'pending',
          'claim': {
            'fingerprint': 'SHA256:7fA3bC9dE1fG5hJ2kL8mN4pQ0rS6tU3vW9xY1zA5bC2',
            'label': 'workstation-a',
          },
        };
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();

        expect(find.text('Connection request'), findsOneWidget);
        expect(
          find.textContaining('SHA256:7fA3bC9dE1fG5hJ2kL8mN4pQ0rS6tU3vW9xY1zA5bC2'),
          findsOneWidget,
        );

        // Toggle Restricted switch ON, rename, and approve.
        await tester.enterText(
          find.byKey(const ValueKey('invite-approval-name-input')),
          'gpu-runner',
        );
        await tester.tap(find.byKey(const ValueKey('invite-approval-restricted')));
        await tester.pump();
        await tester.tap(find.byKey(const ValueKey('invite-approval-approve')));
        await _pumpAnimation(tester);

        expect(find.byType(AddComputerSheet), findsNothing);
        expect(
          harness.commands,
          contains('invite approve sec-node-1 --name gpu-runner --restricted --json'),
        );
        expect(harness.managementController.activeInvite, isNull);
        expect(
          harness.managementController.nodes.map((n) => n.name),
          contains('gpu-runner'),
        );

        // Re-open, poll pending claim, and deny (terminal).
        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);
        harness.nextInviteStatus = {
          'secret': 'sec-node-1',
          'kind': 'node',
          'state': 'pending',
          'claim': {
            'fingerprint': 'SHA256:deny-fp',
            'label': 'stranger',
          },
        };
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();
        await tester.tap(find.byKey(const ValueKey('invite-approval-deny')));
        await _pumpAnimation(tester);
        expect(find.byType(AddComputerSheet), findsNothing);
        expect(harness.commands, contains('invite deny sec-node-1 --json'));

        // Re-open and cancel invite.
        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);
        await tester.tap(find.byKey(const ValueKey('add-computer-cancel')));
        await _pumpAnimation(tester);
        expect(harness.commands, contains('invite cancel sec-node-1 --json'));
        expect(harness.managementController.activeInvite, isNull);
      },
    );

    testWidgets(
      'AddDeviceSheet renders InviteQrPainter with full link, hides Restricted on approval, and adds SSH key',
      (tester) async {
        final harness = _ControlPlaneHarness();
        await harness.init();
        addTearDown(harness.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Builder(
                builder: (context) => Center(
                  child: FilledButton(
                    onPressed: () => showAddDeviceSheet(
                      context,
                      controller: harness.managementController,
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
        final qrPlate = find.byKey(const ValueKey('add-device-qr-plate'));
        expect(qrPlate, findsOneWidget);
        final qrPaintFinder = find.descendant(
          of: qrPlate,
          matching: find.byKey(const ValueKey('add-device-qr')),
        );
        final customPaint = tester.widget<CustomPaint>(qrPaintFinder);
        expect(customPaint.painter, isA<InviteQrPainter>());
        expect(
          (customPaint.painter! as InviteQrPainter).data,
          'https://app.tunn.sh/#t=real-pair-token-D4RP8',
        );

        // Device pending approval must NOT show Restricted switch.
        harness.nextInviteStatus = {
          'secret': 'sec-dev-1',
          'kind': 'device',
          'state': 'pending',
          'claim': {
            'fingerprint': 'SHA256:tablet-fp',
            'label': 'tablet-1',
          },
        };
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();
        expect(find.byKey(const ValueKey('add-device-approval')), findsOneWidget);
        expect(
          find.byKey(const ValueKey('invite-approval-restricted')),
          findsNothing,
        );

        // Switch to SSH key tab and test error + valid addition.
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
          find.textContaining('invalid OpenSSH public key'),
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
        expect(
          harness.commands,
          contains(
            'device add --key "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockKeyData1234567890 phone-2" --name work-laptop --json',
          ),
        );
        expect(
          harness.managementController.devices.map((d) => d.name),
          contains('work-laptop'),
        );
        expect(harness.managementController.activeInvite, isNull);
        expect(harness.commands, contains('invite cancel sec-dev-1 --json'));
      },
    );

    testWidgets(
      'AddDeviceSheet scopes pairing invite to Pair app tab, supports tab switching without duplicates, and cancels SSH key offline locally',
      (tester) async {
        final harness = _ControlPlaneHarness();
        await harness.init();
        addTearDown(harness.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Builder(
                builder: (context) => Center(
                  child: FilledButton(
                    onPressed: () => showAddDeviceSheet(
                      context,
                      controller: harness.managementController,
                    ),
                    child: const Text('Open'),
                  ),
                ),
              ),
            ),
          ),
        );

        // Open sheet -> starts a single device invite.
        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);
        expect(
          harness.commands
              .where((c) => c == 'invite create --kind device --json')
              .length,
          1,
        );
        expect(harness.managementController.activeInvite, isNotNull);

        // Switch to SSH key -> cancels auto-started invite without popping sheet.
        await tester.tap(find.text('SSH key'));
        await _pumpAnimation(tester);
        expect(find.byType(AddDeviceSheet), findsOneWidget);
        expect(harness.managementController.activeInvite, isNull);
        expect(
          harness.commands.where((c) => c == 'invite cancel sec-dev-1 --json').length,
          1,
        );

        // Switch back to Pair app -> starts one fresh invite, stays mounted.
        await tester.tap(find.text('Pair app'));
        await _pumpAnimation(tester);
        expect(find.byType(AddDeviceSheet), findsOneWidget);
        expect(harness.managementController.activeInvite, isNotNull);
        expect(
          harness.commands
              .where((c) => c == 'invite create --kind device --json')
              .length,
          2,
        );

        // Switch to SSH key and cancel -> closes cleanly with no orphan invite.
        await tester.tap(find.text('SSH key'));
        await _pumpAnimation(tester);
        expect(harness.managementController.activeInvite, isNull);
        await tester.tap(find.byKey(const ValueKey('add-device-ssh-cancel')));
        await _pumpAnimation(tester);
        expect(find.byType(AddDeviceSheet), findsNothing);
        expect(harness.managementController.activeInvite, isNull);

        // Offline: invite create fails and cancel would fail over network,
        // yet Cancel on SSH key tab pops locally with no network call or trap.
        harness.inviteCreateError = 'tunn.sh: relay offline';
        harness.cancelError = 'tunn.sh: relay offline';
        final cancelsBefore = harness.commands
            .where((c) => c.startsWith('invite cancel '))
            .length;
        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);
        await tester.tap(find.text('SSH key'));
        await _pumpAnimation(tester);
        await tester.tap(find.byKey(const ValueKey('add-device-ssh-cancel')));
        await _pumpAnimation(tester);
        expect(find.byType(AddDeviceSheet), findsNothing);
        expect(
          harness.commands
              .where((c) => c.startsWith('invite cancel '))
              .length,
          cancelsBefore,
        );

        // Switching to SSH key while startInvite is still in flight cancels the
        // invite once creation resolves.
        harness.inviteCreateError = null;
        harness.cancelError = null;
        final gate = Completer<void>();
        harness.deviceInviteCreateGate = gate;
        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);
        await tester.tap(find.text('SSH key'));
        await _pumpAnimation(tester);
        gate.complete();
        await _pumpAnimation(tester);
        expect(find.byType(AddDeviceSheet), findsOneWidget);
        expect(harness.managementController.activeInvite, isNull);
        await tester.tap(find.byKey(const ValueKey('add-device-ssh-cancel')));
        await _pumpAnimation(tester);
        expect(find.byType(AddDeviceSheet), findsNothing);
      },
    );

    testWidgets(
      'AddComputerSheet and AddDeviceSheet hide Share button when onShare is null and wire it when provided',
      (tester) async {
        final harness = _ControlPlaneHarness();
        await harness.init();
        addTearDown(harness.dispose);

        final shared = <String>[];
        ValueChanged<String>? shareHandler;

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Builder(
                builder: (context) => Column(
                  mainAxisAlignment: MainAxisAlignment.center,
                  children: [
                    FilledButton(
                      onPressed: () => showAddComputerSheet(
                        context,
                        controller: harness.managementController,
                        onShare: shareHandler,
                      ),
                      child: const Text('OpenComputer'),
                    ),
                    FilledButton(
                      onPressed: () => showAddDeviceSheet(
                        context,
                        controller: harness.managementController,
                        onShare: shareHandler,
                      ),
                      child: const Text('OpenDevice'),
                    ),
                  ],
                ),
              ),
            ),
          ),
        );

        // onShare == null: Share button hidden on AddComputerSheet.
        await tester.tap(find.text('OpenComputer'));
        await _pumpAnimation(tester);
        expect(find.byKey(const ValueKey('add-computer-share')), findsNothing);
        await tester.tap(find.byKey(const ValueKey('add-computer-cancel')));
        await _pumpAnimation(tester);

        // onShare == null: Share button hidden on AddDeviceSheet.
        await tester.tap(find.text('OpenDevice'));
        await _pumpAnimation(tester);
        expect(find.byKey(const ValueKey('add-device-share')), findsNothing);
        await tester.tap(find.byKey(const ValueKey('add-device-cancel')));
        await _pumpAnimation(tester);

        // onShare provided: both sheets render Share… and invoke callback.
        shareHandler = shared.add;
        await tester.tap(find.text('OpenComputer'));
        await _pumpAnimation(tester);
        expect(find.byKey(const ValueKey('add-computer-share')), findsOneWidget);
        await tester.tap(find.byKey(const ValueKey('add-computer-share')));
        await tester.pump();
        expect(shared, ['ssh tunn.sh connect --code K7QW2-9XM4T | sh']);
        await tester.tap(find.byKey(const ValueKey('add-computer-cancel')));
        await _pumpAnimation(tester);

        await tester.tap(find.text('OpenDevice'));
        await _pumpAnimation(tester);
        expect(find.byKey(const ValueKey('add-device-share')), findsOneWidget);
        await tester.tap(find.byKey(const ValueKey('add-device-share')));
        await tester.pump();
        expect(shared.last, 'https://app.tunn.sh/#t=real-pair-token-D4RP8');
        await tester.tap(find.byKey(const ValueKey('add-device-cancel')));
        await _pumpAnimation(tester);
      },
    );

    testWidgets(
      'a terminal notice produced while dismissed does not pop a newly opened sheet',
      (tester) async {
        final harness = _ControlPlaneHarness(nodes: const <RoomNode>[]);
        await harness.init();
        addTearDown(harness.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: RoomPage(
              controller: harness.roomController,
              managementController: harness.managementController,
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

        final roomContext = tester.element(find.byType(RoomPage));
        unawaited(
          showAddComputerSheet(
            roomContext,
            controller: harness.managementController,
          ),
        );
        await _pumpAnimation(tester);
        expect(find.byType(AddComputerSheet), findsOneWidget);
        expect(
          find.byKey(const ValueKey('add-computer-minimize')),
          findsNothing,
        );

        // Dismiss the sheet (barrier/drag dismissal): only the RoomPage banner
        // view stays registered.
        Navigator.of(roomContext).pop();
        await _pumpAnimation(tester);
        expect(find.byType(AddComputerSheet), findsNothing);

        // Invite expires while no sheet is mounted; RoomPage does not consume
        // the terminal notice.
        harness.nextInviteStatus = {
          'secret': 'sec-node-1',
          'kind': 'node',
          'state': 'expired',
        };
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();
        expect(harness.managementController.activeInvite, isNull);

        final createsBefore = harness.commands
            .where((c) => c == 'invite create --kind node --json')
            .length;
        unawaited(
          showAddComputerSheet(
            roomContext,
            controller: harness.managementController,
          ),
        );
        await _pumpAnimation(tester);

        // Sheet stays mounted and issues a fresh invite create.
        expect(find.byType(AddComputerSheet), findsOneWidget);
        expect(
          harness.commands
              .where((c) => c == 'invite create --kind node --json')
              .length,
          createsBefore + 1,
        );
        await tester.pump(const Duration(milliseconds: 250));
        expect(find.byType(AddComputerSheet), findsOneWidget);
      },
    );

    testWidgets(
      'failed invite create, deny, and cancel keep the computer sheet open with the error',
      (tester) async {
        final harness = _ControlPlaneHarness();
        await harness.init();
        addTearDown(harness.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Builder(
                builder: (context) => Center(
                  child: FilledButton(
                    onPressed: () => showAddComputerSheet(
                      context,
                      controller: harness.managementController,
                    ),
                    child: const Text('Open'),
                  ),
                ),
              ),
            ),
          ),
        );

        // Failed invite create surfaces in the waiting body.
        harness.inviteCreateError = 'tunn.sh: relay is not connected';
        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);
        expect(find.byType(AddComputerSheet), findsOneWidget);
        expect(find.byKey(const ValueKey('add-computer-error')), findsOneWidget);
        expect(find.textContaining('relay is not connected'), findsOneWidget);

        // Close and re-open with invite create working; cancel failure keeps
        // the sheet open and shows the error.
        expect(
          find.byKey(const ValueKey('add-computer-minimize')),
          findsNothing,
        );
        expect(find.text('Cancel'), findsOneWidget);
        expect(find.text('Cancel invite'), findsNothing);
        // Tapping the overlay barrier does not dismiss the sheet.
        await tester.tapAt(const Offset(10, 10));
        await _pumpAnimation(tester);
        expect(find.byType(AddComputerSheet), findsOneWidget);
        Navigator.of(tester.element(find.byType(AddComputerSheet))).pop();
        await _pumpAnimation(tester);
        harness.inviteCreateError = null;
        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);

        harness.cancelError = 'tunn.sh: relay unreachable during cancel';
        await tester.tap(find.byKey(const ValueKey('add-computer-cancel')));
        await _pumpAnimation(tester);
        expect(find.byType(AddComputerSheet), findsOneWidget);
        expect(find.textContaining('relay unreachable during cancel'), findsOneWidget);
        expect(harness.managementController.activeInvite, isNotNull);
        expect(
          find.byKey(const ValueKey('add-computer-close-anyway')),
          findsOneWidget,
        );

        // Retry succeeds and closes.
        harness.cancelError = null;
        await tester.tap(find.byKey(const ValueKey('add-computer-cancel')));
        await _pumpAnimation(tester);
        expect(find.byType(AddComputerSheet), findsNothing);
        expect(harness.managementController.activeInvite, isNull);

        // Pending claim: deny failure keeps approval state open with error.
        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);
        harness.nextInviteStatus = {
          'secret': 'sec-node-1',
          'kind': 'node',
          'state': 'pending',
          'claim': {'fingerprint': 'SHA256:deny-fail-fp', 'label': 'stranger'},
        };
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();
        expect(
          find.byKey(const ValueKey('invite-approval-deny')),
          findsOneWidget,
        );

        harness.denyError = 'tunn.sh: invite already decided';
        await tester.tap(find.byKey(const ValueKey('invite-approval-deny')));
        await _pumpAnimation(tester);
        expect(find.byType(AddComputerSheet), findsOneWidget);
        expect(find.textContaining('invite already decided'), findsOneWidget);
        expect(harness.managementController.activeInvite, isNotNull);
        expect(
          find.byKey(const ValueKey('invite-approval-close')),
          findsOneWidget,
        );

        harness.denyError = null;
        await tester.tap(find.byKey(const ValueKey('invite-approval-deny')));
        await _pumpAnimation(tester);
        expect(find.byType(AddComputerSheet), findsNothing);
      },
    );

    testWidgets(
      'failed invite create, deny, and cancel keep the device sheet open with the error',
      (tester) async {
        final harness = _ControlPlaneHarness();
        await harness.init();
        addTearDown(harness.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Builder(
                builder: (context) => Center(
                  child: FilledButton(
                    onPressed: () => showAddDeviceSheet(
                      context,
                      controller: harness.managementController,
                    ),
                    child: const Text('Open'),
                  ),
                ),
              ),
            ),
          ),
        );

        harness.inviteCreateError = 'tunn.sh: cannot mint device invite';
        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);
        expect(find.byType(AddDeviceSheet), findsOneWidget);
        expect(
          find.byKey(const ValueKey('add-device-pair-error')),
          findsOneWidget,
        );
        expect(find.textContaining('cannot mint device invite'), findsOneWidget);

        expect(
          find.byKey(const ValueKey('add-device-minimize')),
          findsNothing,
        );
        expect(find.text('Cancel'), findsOneWidget);
        expect(find.text('Cancel invite'), findsNothing);
        // Tapping the overlay barrier does not dismiss the sheet.
        await tester.tapAt(const Offset(10, 10));
        await _pumpAnimation(tester);
        expect(find.byType(AddDeviceSheet), findsOneWidget);
        Navigator.of(tester.element(find.byType(AddDeviceSheet))).pop();
        await _pumpAnimation(tester);
        harness.inviteCreateError = null;
        await tester.tap(find.text('Open'));
        await _pumpAnimation(tester);

        harness.cancelError = 'tunn.sh: device cancel failed';
        await tester.tap(find.byKey(const ValueKey('add-device-cancel')));
        await _pumpAnimation(tester);
        expect(find.byType(AddDeviceSheet), findsOneWidget);
        expect(find.textContaining('device cancel failed'), findsOneWidget);
        expect(harness.managementController.activeInvite, isNotNull);
        expect(
          find.byKey(const ValueKey('add-device-close-anyway')),
          findsOneWidget,
        );

        // Pending device claim: deny failure keeps approval state open.
        harness.cancelError = null;
        harness.nextInviteStatus = {
          'secret': 'sec-dev-1',
          'kind': 'device',
          'state': 'pending',
          'claim': {'fingerprint': 'SHA256:tablet-deny-fp', 'label': 'tablet-1'},
        };
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();
        expect(
          find.byKey(const ValueKey('invite-approval-deny')),
          findsOneWidget,
        );

        harness.denyError = 'tunn.sh: pairing already denied';
        await tester.tap(find.byKey(const ValueKey('invite-approval-deny')));
        await _pumpAnimation(tester);
        expect(find.byType(AddDeviceSheet), findsOneWidget);
        expect(find.textContaining('pairing already denied'), findsOneWidget);
      },
    );

    test('invite_sheet.dart no longer contains _DeterministicQrPainter', () {
      final source = File(
        'lib/features/room/presentation/widgets/invite_sheet.dart',
      ).readAsStringSync();
      expect(source.contains('_DeterministicQrPainter'), isFalse);
    });
  });

  group('RoomInfoPage Members', () {
    testWidgets(
      'shows Nodes | Devices tabs, consolidated Edit/Revoke menus, guards last device, and closes room from overflow menu',
      (tester) async {
        final harness = _ControlPlaneHarness();
        await harness.init();
        addTearDown(harness.dispose);

        var diagnosticsCallbackCount = 0;
        var closedCallbackCount = 0;

        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: harness.roomController,
              managementController: harness.managementController,
              palette: AppPalette.catppuccin,
              onOpenDiagnostics: () => diagnosticsCallbackCount += 1,
              onRoomClosed: () => closedCallbackCount += 1,
            ),
          ),
        );
        await tester.pump();

        // AppBar title is Members; SegmentedButton defaults to Nodes.
        expect(find.text('Members'), findsOneWidget);
        expect(find.text('Room info'), findsNothing);
        expect(find.byKey(const ValueKey('room-info-tabs')), findsOneWidget);
        expect(find.text('Diagnostics'), findsNothing);
        expect(find.text('workstation-a'), findsOneWidget);
        expect(find.text('build-box'), findsOneWidget);
        // Devices are hidden on the Nodes tab.
        expect(find.text('phone-1'), findsNothing);
        // Danger zone card is removed from scroll body.
        expect(find.text('DANGER ZONE'), findsNothing);
        expect(find.byKey(const ValueKey('close-room-button')), findsNothing);

        // Restricted tag shown ONLY for build-box, not workstation-a.
        expect(
          find.byKey(const ValueKey('member-node-restricted:build-box')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('member-node-restricted:workstation-a')),
          findsNothing,
        );

        // Node menu has ONLY Edit and Revoke (no Rename / Edit note).
        await tester.tap(
          find.byKey(const ValueKey('member-node-menu:workstation-a')),
        );
        await tester.pumpAndSettle();
        expect(find.text('Edit'), findsOneWidget);
        expect(find.text('Revoke'), findsOneWidget);
        expect(find.text('Rename'), findsNothing);
        expect(find.text('Edit note'), findsNothing);

        // Edit workstation-a -> rename and toggle Restricted ON -> Save.
        await tester.tap(
          find.byKey(const ValueKey('member-node-edit:workstation-a')),
        );
        await tester.pumpAndSettle();
        expect(find.byKey(const ValueKey('node-edit-note')), findsNothing);
        await tester.enterText(
          find.byKey(const ValueKey('node-edit-name')),
          'workstation-prime',
        );
        await tester.tap(find.byKey(const ValueKey('node-edit-restricted')));
        await tester.pump();
        await tester.tap(find.byKey(const ValueKey('node-edit-save')));
        await tester.pumpAndSettle();

        expect(find.text('workstation-prime'), findsOneWidget);
        expect(
          harness.commands,
          contains('node edit workstation-prime --restricted=true --json'),
        );
        expect(
          find.byKey(const ValueKey('member-node-restricted:workstation-prime')),
          findsOneWidget,
        );

        // Edit workstation-prime -> toggle Restricted OFF -> Save.
        await tester.tap(
          find.byKey(const ValueKey('member-node-menu:workstation-prime')),
        );
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('member-node-edit:workstation-prime')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('node-edit-restricted')));
        await tester.pump();
        await tester.tap(find.byKey(const ValueKey('node-edit-save')));
        await tester.pumpAndSettle();

        expect(
          harness.commands,
          contains('node edit workstation-prime --restricted=false --json'),
        );
        expect(
          find.byKey(const ValueKey('member-node-restricted:workstation-prime')),
          findsNothing,
        );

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

        // Switch to Devices tab.
        await tester.tap(find.text('Devices'));
        await _pumpAnimation(tester);
        expect(find.text('phone-1'), findsOneWidget);
        expect(find.text('This device'), findsOneWidget);
        expect(find.text('laptop-1'), findsOneWidget);
        expect(find.text('workstation-prime'), findsNothing);

        // Device menu shows Edit (not Rename) and opens 'Edit device' dialog.
        await tester.tap(
          find.byKey(const ValueKey('member-device-menu:laptop-1')),
        );
        await tester.pumpAndSettle();
        expect(find.text('Edit'), findsOneWidget);
        expect(find.text('Rename'), findsNothing);
        await tester.tap(
          find.byKey(const ValueKey('member-device-edit:laptop-1')),
        );
        await tester.pumpAndSettle();
        expect(find.text('Edit device'), findsOneWidget);
        await tester.tap(find.text('Cancel'));
        await tester.pumpAndSettle();

        // Revoke second device (laptop-1).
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

        // Overflow menu: Network diagnostics sits above Close room.
        await tester.tap(
          find.byKey(const ValueKey('members-overflow-menu')),
        );
        await tester.pumpAndSettle();
        final diagItem = find.byKey(
          const ValueKey('members-overflow-network-diagnostics'),
        );
        final closeItem = find.byKey(
          const ValueKey('members-overflow-close-room'),
        );
        expect(diagItem, findsOneWidget);
        expect(closeItem, findsOneWidget);
        expect(
          tester.getTopLeft(diagItem).dy,
          lessThan(tester.getTopLeft(closeItem).dy),
        );
        final diagText = tester.widget<Text>(
          find.descendant(of: diagItem, matching: find.byType(Text)),
        );
        final closeText = tester.widget<Text>(
          find.descendant(of: closeItem, matching: find.byType(Text)),
        );
        final scheme = Theme.of(tester.element(diagItem)).colorScheme;
        expect(diagText.style?.color, isNull);
        expect(closeText.style?.color, scheme.error);

        await tester.tap(diagItem);
        await tester.pumpAndSettle();
        expect(diagnosticsCallbackCount, 1);

        // Overflow menu: Close room requires typing exact room ID.
        await tester.tap(
          find.byKey(const ValueKey('members-overflow-menu')),
        );
        await tester.pumpAndSettle();
        await tester.tap(closeItem);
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
        expect(
          harness.commands,
          contains('room close --confirm calm-otter-42 --json'),
        );
        expect(harness.managementController.roomClosed, isTrue);
        expect(closedCallbackCount, 1);
      },
    );

    testWidgets(
      'shows Network diagnostics without Close room when managementController is null',
      (tester) async {
        final harness = _ControlPlaneHarness();
        await harness.init();
        addTearDown(harness.dispose);

        var diagnosticsOpened = 0;

        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: harness.roomController,
              palette: AppPalette.catppuccin,
              onOpenDiagnostics: () => diagnosticsOpened += 1,
            ),
          ),
        );
        await tester.pump();

        expect(
          find.byKey(const ValueKey('members-overflow-menu')),
          findsOneWidget,
        );
        await tester.tap(
          find.byKey(const ValueKey('members-overflow-menu')),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('members-overflow-network-diagnostics')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('members-overflow-close-room')),
          findsNothing,
        );

        await tester.tap(
          find.byKey(const ValueKey('members-overflow-network-diagnostics')),
        );
        await tester.pumpAndSettle();
        expect(diagnosticsOpened, 1);
      },
    );

    testWidgets(
      'hides overflow menu when both managementController and onOpenDiagnostics are null',
      (tester) async {
        final harness = _ControlPlaneHarness();
        await harness.init();
        addTearDown(harness.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: harness.roomController,
              palette: AppPalette.catppuccin,
            ),
          ),
        );
        await tester.pump();

        expect(
          find.byKey(const ValueKey('members-overflow-menu')),
          findsNothing,
        );
      },
    );
  });

  group('InviteSheet isolated countdown timer', () {
    testWidgets(
      'updates countdown locally without rebuilding AddComputerSheet and stops on expiry',
      (tester) async {
        var now = DateTime.utc(2026, 4, 1, 12, 0, 0);
        final invite = ActiveInvite(
          code: 'inv-1',
          kind: InviteKind.node,
          commandOrLink: 'tunn join calm-otter-42',
          expiresAt: now.add(const Duration(seconds: 2)),
        );
        final mgmt = RoomManagementController(
          service: MockRoomManagementService(
            roomId: 'calm-otter-42',
            initialInvite: invite,
            clock: () => now,
          ),
          clock: () => now,
        );
        await mgmt.restore();
        addTearDown(mgmt.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(body: AddComputerSheet(controller: mgmt)),
          ),
        );
        await tester.pump();

        final countdownFinder = find.byKey(
          const ValueKey('add-computer-countdown'),
        );
        expect(
          find.descendant(of: countdownFinder, matching: find.text('00:02')),
          findsOneWidget,
        );

        // Advance 1s: countdown updates to 00:01.
        now = now.add(const Duration(seconds: 1));
        await tester.pump(const Duration(seconds: 1));
        expect(
          find.descendant(of: countdownFinder, matching: find.text('00:01')),
          findsOneWidget,
        );

        // Advance another 1s: reaches 00:00 and cancels its periodic timer cleanly.
        now = now.add(const Duration(seconds: 1));
        await tester.pump(const Duration(seconds: 1));
        expect(
          find.descendant(of: countdownFinder, matching: find.text('00:00')),
          findsOneWidget,
        );

        // Unmount without leaking pending timers.
        await tester.pumpWidget(const SizedBox.shrink());
        await tester.pump();
      },
    );
  });
}
