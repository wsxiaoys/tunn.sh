import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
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
import 'package:tunn_app/features/room/presentation/widgets/room_node_group_card.dart';

import '../../support/mock_room_management_service.dart';
import '../../support/room_doubles.dart';
import 'room_widget_test_support.dart';

final DateTime _fixedNow = DateTime.utc(2026, 4, 1, 12);

Future<void> _pumpAnim(WidgetTester tester) =>
    pumpRoomFrames(tester, allowEarlyExit: false);

String _ok(Map<String, Object?> payload) =>
    jsonEncode({'ok': true, 'stdout': jsonEncode(payload)});

String _err(String message) => jsonEncode({'ok': false, 'error': message});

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
    roomClient = FakeRoomClient(info: _snapshot());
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
      final exp = _fixedNow
          .add(const Duration(minutes: 9, seconds: 42))
          .toIso8601String();
      nextInviteStatus = {
        'secret': 'sec-node-1',
        'kind': 'node',
        'state': 'waiting',
        'expires_at': exp,
      };
      return _ok({
        'secret': 'sec-node-1',
        'kind': 'node',
        'code': 'K7QW2-9XM4T',
        'command': 'ssh tunn.sh connect --code K7QW2-9XM4T | sh',
        'expires_at': exp,
      });
    }
    if (cmd == 'invite create --kind device --json') {
      if (deviceInviteCreateGate != null &&
          !deviceInviteCreateGate!.isCompleted) {
        await deviceInviteCreateGate!.future;
      }
      if (inviteCreateError != null) return _err(inviteCreateError!);
      final exp = _fixedNow.add(const Duration(minutes: 5)).toIso8601String();
      nextInviteStatus = {
        'secret': 'sec-dev-1',
        'kind': 'device',
        'state': 'waiting',
        'expires_at': exp,
      };
      return _ok({
        'secret': 'sec-dev-1',
        'kind': 'device',
        'link': 'https://app.tunn.sh/#t=real-pair-token-D4RP8',
        'expires_at': exp,
      });
    }
    if (cmd.startsWith('invite status ')) {
      return _ok(
        nextInviteStatus ?? {'secret': 'sec-node-1', 'state': 'waiting'},
      );
    }
    if (cmd.startsWith('invite approve ')) {
      final m = RegExp(r'--name\s+("([^"]+)"|(\S+))').firstMatch(cmd);
      final name = m?.group(2) ?? m?.group(3) ?? 'auto-node';
      if (cmd.contains('sec-node-')) {
        final restricted = cmd.contains('--restricted=false')
            ? false
            : true;
        nodes.add(
          RoomNode(
            name: name,
            status: NodeStatus.online,
            platform: 'linux/amd64',
            restricted: restricted,
          ),
        );
      } else {
        if (cmd.contains('--restricted')) {
          return _err('tunn.sh: --restricted is only valid for node invites');
        }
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
      return denyError != null
          ? _err(denyError!)
          : _ok({'secret': 'sec-node-1', 'state': 'denied'});
    }
    if (cmd.startsWith('invite cancel ')) {
      return cancelError != null
          ? _err(cancelError!)
          : _ok({'secret': 'sec-node-1', 'state': 'canceled'});
    }
    if (cmd.startsWith('device add ')) {
      if (cmd.contains('not-a-key')) {
        return _err('tunn.sh: invalid OpenSSH public key');
      }
      final m = RegExp(r'--name\s+("([^"]+)"|(\S+))').firstMatch(cmd);
      final name = m?.group(2) ?? m?.group(3) ?? 'device-new';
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
      final target = cmd.split(' ')[2];
      final idx = nodes.indexWhere((n) => n.name == target);
      if (idx == -1) return _err('tunn.sh: node not found');
      final existing = nodes[idx];
      final m = RegExp(r'--name\s+("([^"]+)"|(\S+))').firstMatch(cmd);
      final nextName = m?.group(2) ?? m?.group(3) ?? existing.name;
      final nextRestricted = cmd.contains('--restricted=true')
          ? true
          : cmd.contains('--restricted=false')
          ? false
          : existing.restricted;
      nodes[idx] = RoomNode(
        name: nextName,
        status: existing.status,
        platform: existing.platform,
        note: existing.note,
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

Widget _sheetLauncherHost(
  RoomManagementController controller, {
  ValueChanged<String>? Function()? shareProvider,
}) {
  return MaterialApp(
    home: Scaffold(
      body: Builder(
        builder: (context) => Column(
          mainAxisAlignment: MainAxisAlignment.center,
          children: [
            FilledButton(
              onPressed: () => showAddComputerSheet(
                context,
                controller: controller,
                onShare: shareProvider?.call(),
              ),
              child: const Text('OpenComputer'),
            ),
            FilledButton(
              onPressed: () => showAddDeviceSheet(
                context,
                controller: controller,
                onShare: shareProvider?.call(),
              ),
              child: const Text('OpenDevice'),
            ),
          ],
        ),
      ),
    ),
  );
}

void main() {
  group('Onboarding create-room & RoomPage invite banner', () {
    testWidgets('Create a room sends room create --json and connects room', (
      tester,
    ) async {
      final h = _ControlPlaneHarness(paired: false, nodes: const []);
      await h.init();
      addTearDown(h.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: ListenableBuilder(
            listenable: h.roomController,
            builder: (context, _) => OnboardingPage(
              controller: h.roomController,
              palette: AppPalette.catppuccin,
              scanQr: (_) async => null,
              onCreateRoom: () async {
                await h.service.createRoom();
                await h.roomController.connect();
              },
            ),
          ),
        ),
      );
      await tester.pump();
      await tester.tap(find.byKey(const ValueKey('onboarding-create-room')));
      await tester.pumpAndSettle();

      expect(h.commands, ['room create --json']);
      expect(h.roomController.status, RoomStatus.ready);
      expect(h.roomController.room?.room, 'calm-otter-42');
    });

    testWidgets(
      'RoomPage active invite banner polls pending claim, opens approval sheet, and ignores stale terminal notices on re-open',
      (tester) async {
        final h = _ControlPlaneHarness(nodes: const []);
        await h.init();
        addTearDown(h.dispose);

        await tester.pumpWidget(
          wrapRoomPage(
            h.roomController,
            managementController: h.managementController,
            hasOpenWork: () => false,
            clock: () => _fixedNow,
          ),
        );
        await tester.pump();

        expect(find.byKey(const ValueKey('room-empty-nodes-card')), findsOneWidget);
        expect(find.byKey(const ValueKey('room-active-invite-banner')), findsNothing);

        await h.managementController.startInvite(InviteKind.node);
        await tester.pump();
        expect(
          find.text('Invite K7QW2-9XM4T active · Tap to open'),
          findsOneWidget,
        );

        h.nextInviteStatus = {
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

        await tester.tap(find.byKey(const ValueKey('room-active-invite-banner')));
        await _pumpAnim(tester);
        expect(find.text('Connection request'), findsOneWidget);
        expect(find.byKey(const ValueKey('add-computer-minimize')), findsNothing);

        // Dismiss sheet, let invite expire while dismissed, then re-open -> stays mounted with fresh invite.
        final roomContext = tester.element(find.byType(RoomPage));
        Navigator.of(roomContext).pop();
        await _pumpAnim(tester);
        h.nextInviteStatus = {
          'secret': 'sec-node-1',
          'kind': 'node',
          'state': 'expired',
        };
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();
        expect(h.managementController.activeInvite, isNull);

        final createsBefore = h.commands
            .where((c) => c == 'invite create --kind node --json')
            .length;
        unawaited(
          showAddComputerSheet(roomContext, controller: h.managementController),
        );
        await _pumpAnim(tester);
        expect(find.byType(AddComputerSheet), findsOneWidget);
        expect(
          h.commands.where((c) => c == 'invite create --kind node --json').length,
          createsBefore + 1,
        );
      },
    );
  });

  group('Invite sheets', () {
    testWidgets(
      'AddComputerSheet copies command, approves with Restricted, denies, cancels, and wires optional onShare',
      (tester) async {
        String? copied;
        mockClipboard(tester, onWrite: (v) => copied = v);
        final shared = <String>[];
        ValueChanged<String>? shareHandler;

        final h = _ControlPlaneHarness(nodes: const []);
        await h.init();
        addTearDown(h.dispose);

        await tester.pumpWidget(
          _sheetLauncherHost(
            h.managementController,
            shareProvider: () => shareHandler,
          ),
        );

        await tester.tap(find.text('OpenComputer'));
        await _pumpAnim(tester);
        expect(find.text('09:42'), findsOneWidget);
        expect(find.byKey(const ValueKey('add-computer-share')), findsNothing);

        await tester.tap(find.byKey(const ValueKey('add-computer-copy')));
        await tester.pump();
        expect(copied, 'ssh tunn.sh connect --code K7QW2-9XM4T | sh');

        h.nextInviteStatus = {
          'secret': 'sec-node-1',
          'kind': 'node',
          'state': 'pending',
          'claim': {'fingerprint': 'SHA256:fp1', 'label': 'workstation-a'},
        };
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();

        // Restricted defaults to ON (true) for new node invites.
        final restrictedSwitch = tester.widget<SwitchListTile>(
          find.byKey(const ValueKey('invite-approval-restricted')),
        );
        expect(restrictedSwitch.value, isTrue);

        await tester.enterText(
          find.byKey(const ValueKey('invite-approval-name-input')),
          'gpu-runner',
        );
        await tester.tap(find.byKey(const ValueKey('invite-approval-approve')));
        await _pumpAnim(tester);
        expect(find.byType(AddComputerSheet), findsNothing);
        expect(
          h.commands,
          contains('invite approve sec-node-1 --name gpu-runner --restricted=true --json'),
        );
        final gpuRunner = h.managementController.nodes.firstWhere(
          (n) => n.name == 'gpu-runner',
        );
        expect(gpuRunner.restricted, isTrue);

        // Re-open, toggle Restricted OFF, and approve -> sends --restricted=false.
        await tester.tap(find.text('OpenComputer'));
        await _pumpAnim(tester);
        h.nextInviteStatus = {
          'secret': 'sec-node-1',
          'kind': 'node',
          'state': 'pending',
          'claim': {'fingerprint': 'SHA256:fp-open', 'label': 'open-runner'},
        };
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();
        expect(
          tester
              .widget<SwitchListTile>(
                find.byKey(const ValueKey('invite-approval-restricted')),
              )
              .value,
          isTrue,
        );
        await tester.tap(find.byKey(const ValueKey('invite-approval-restricted')));
        await tester.pump();
        expect(
          tester
              .widget<SwitchListTile>(
                find.byKey(const ValueKey('invite-approval-restricted')),
              )
              .value,
          isFalse,
        );
        await tester.tap(find.byKey(const ValueKey('invite-approval-approve')));
        await _pumpAnim(tester);
        expect(find.byType(AddComputerSheet), findsNothing);
        expect(
          h.commands,
          contains('invite approve sec-node-1 --name open-runner --restricted=false --json'),
        );
        final openRunner = h.managementController.nodes.firstWhere(
          (n) => n.name == 'open-runner',
        );
        expect(openRunner.restricted, isFalse);

        // Re-open with onShare -> Share button visible, then deny pending claim.
        shareHandler = shared.add;
        await tester.tap(find.text('OpenComputer'));
        await _pumpAnim(tester);
        await tester.tap(find.byKey(const ValueKey('add-computer-share')));
        await tester.pump();
        expect(shared.last, 'ssh tunn.sh connect --code K7QW2-9XM4T | sh');

        h.nextInviteStatus = {
          'secret': 'sec-node-1',
          'kind': 'node',
          'state': 'pending',
          'claim': {'fingerprint': 'SHA256:deny-fp', 'label': 'stranger'},
        };
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();
        await tester.tap(find.byKey(const ValueKey('invite-approval-deny')));
        await _pumpAnim(tester);
        expect(h.commands, contains('invite deny sec-node-1 --json'));

        // Re-open and cancel invite.
        await tester.tap(find.text('OpenComputer'));
        await _pumpAnim(tester);
        await tester.tap(find.byKey(const ValueKey('add-computer-cancel')));
        await _pumpAnim(tester);
        expect(h.commands, contains('invite cancel sec-node-1 --json'));
        expect(h.managementController.activeInvite, isNull);
      },
    );

    testWidgets(
      'AddDeviceSheet renders InviteQrPainter, hides Restricted, scopes pairing invite to Pair tab, and adds SSH key',
      (tester) async {
        final h = _ControlPlaneHarness();
        await h.init();
        addTearDown(h.dispose);
        final shared = <String>[];

        await tester.pumpWidget(
          _sheetLauncherHost(
            h.managementController,
            shareProvider: () => shared.add,
          ),
        );

        await tester.tap(find.text('OpenDevice'));
        await _pumpAnim(tester);

        final customPaint = tester.widget<CustomPaint>(
          find.descendant(
            of: find.byKey(const ValueKey('add-device-qr-plate')),
            matching: find.byKey(const ValueKey('add-device-qr')),
          ),
        );
        expect(
          (customPaint.painter! as InviteQrPainter).data,
          'https://app.tunn.sh/#t=real-pair-token-D4RP8',
        );
        await tester.tap(find.byKey(const ValueKey('add-device-share')));
        await tester.pump();
        expect(shared, ['https://app.tunn.sh/#t=real-pair-token-D4RP8']);

        // Device pending approval must NOT show Restricted switch.
        h.nextInviteStatus = {
          'secret': 'sec-dev-1',
          'kind': 'device',
          'state': 'pending',
          'claim': {'fingerprint': 'SHA256:tablet-fp', 'label': 'tablet-1'},
        };
        await tester.pump(const Duration(milliseconds: 250));
        await tester.pump();
        expect(find.byKey(const ValueKey('add-device-approval')), findsOneWidget);
        expect(
          find.byKey(const ValueKey('invite-approval-restricted')),
          findsNothing,
        );

        // Switching to SSH key cancels device invite without popping sheet;
        // switching back creates one fresh invite.
        await tester.tap(find.text('SSH key'));
        await _pumpAnim(tester);
        expect(find.byType(AddDeviceSheet), findsOneWidget);
        expect(h.managementController.activeInvite, isNull);
        expect(h.commands, contains('invite cancel sec-dev-1 --json'));

        await tester.tap(find.text('Pair app'));
        await _pumpAnim(tester);
        expect(h.managementController.activeInvite, isNotNull);

        // Switch to SSH key -> test invalid key error + valid key submission.
        await tester.tap(find.text('SSH key'));
        await _pumpAnim(tester);
        await tester.enterText(
          find.byKey(const ValueKey('add-device-ssh-key-input')),
          'not-a-key',
        );
        await tester.tap(find.byKey(const ValueKey('add-device-ssh-submit')));
        await tester.pump();
        expect(find.textContaining('invalid OpenSSH public key'), findsOneWidget);

        await tester.enterText(
          find.byKey(const ValueKey('add-device-ssh-key-input')),
          'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockKeyData1234567890 phone-2',
        );
        await tester.enterText(
          find.byKey(const ValueKey('add-device-ssh-name-input')),
          'work-laptop',
        );
        await tester.tap(find.byKey(const ValueKey('add-device-ssh-submit')));
        await _pumpAnim(tester);
        expect(find.byType(AddDeviceSheet), findsNothing);
        expect(
          h.managementController.devices.map((d) => d.name),
          contains('work-laptop'),
        );

        // Offline SSH key cancel pops locally without network cancel; in-flight invite cancels on tab switch.
        h.inviteCreateError = 'tunn.sh: relay offline';
        h.cancelError = 'tunn.sh: relay offline';
        final cancelsBefore = h.commands
            .where((c) => c.startsWith('invite cancel '))
            .length;
        await tester.tap(find.text('OpenDevice'));
        await _pumpAnim(tester);
        await tester.tap(find.text('SSH key'));
        await _pumpAnim(tester);
        await tester.tap(find.byKey(const ValueKey('add-device-ssh-cancel')));
        await _pumpAnim(tester);
        expect(find.byType(AddDeviceSheet), findsNothing);
        expect(
          h.commands.where((c) => c.startsWith('invite cancel ')).length,
          cancelsBefore,
        );

        h.inviteCreateError = null;
        h.cancelError = null;
        final gate = Completer<void>();
        h.deviceInviteCreateGate = gate;
        await tester.tap(find.text('OpenDevice'));
        await _pumpAnim(tester);
        await tester.tap(find.text('SSH key'));
        await _pumpAnim(tester);
        gate.complete();
        await _pumpAnim(tester);
        expect(h.managementController.activeInvite, isNull);
        await tester.tap(find.byKey(const ValueKey('add-device-ssh-cancel')));
        await _pumpAnim(tester);
      },
    );

    testWidgets(
      'failed invite create, cancel, and deny keep computer and device sheets open with errors and non-dismissible barrier',
      (tester) async {
        final h = _ControlPlaneHarness();
        await h.init();
        addTearDown(h.dispose);
        await tester.pumpWidget(_sheetLauncherHost(h.managementController));

        for (final spec in const [
          (
            button: 'OpenComputer',
            kind: 'node',
            secret: 'sec-node-1',
            sheetType: AddComputerSheet,
            errKey: 'add-computer-error',
            cancelKey: 'add-computer-cancel',
            closeAnywayKey: 'add-computer-close-anyway',
          ),
          (
            button: 'OpenDevice',
            kind: 'device',
            secret: 'sec-dev-1',
            sheetType: AddDeviceSheet,
            errKey: 'add-device-pair-error',
            cancelKey: 'add-device-cancel',
            closeAnywayKey: 'add-device-close-anyway',
          ),
        ]) {
          // 1. Failed invite create shows error and resists barrier tap.
          h.inviteCreateError = 'tunn.sh: relay offline';
          await tester.tap(find.text(spec.button));
          await _pumpAnim(tester);
          expect(find.byKey(ValueKey(spec.errKey)), findsOneWidget);
          await tester.tapAt(const Offset(10, 10));
          await _pumpAnim(tester);
          expect(find.byType(spec.sheetType), findsOneWidget);
          Navigator.of(tester.element(find.byType(spec.sheetType))).pop();
          await _pumpAnim(tester);

          // 2. Failed cancel keeps sheet open and exposes Close anyway.
          h.inviteCreateError = null;
          await tester.tap(find.text(spec.button));
          await _pumpAnim(tester);
          h.cancelError = 'tunn.sh: cancel failed';
          await tester.tap(find.byKey(ValueKey(spec.cancelKey)));
          await _pumpAnim(tester);
          expect(find.textContaining('cancel failed'), findsOneWidget);
          expect(find.byKey(ValueKey(spec.closeAnywayKey)), findsOneWidget);
          h.cancelError = null;

          // 3. Pending claim deny failure keeps approval open; retry closes.
          h.nextInviteStatus = {
            'secret': spec.secret,
            'kind': spec.kind,
            'state': 'pending',
            'claim': {'fingerprint': 'SHA256:deny-fp', 'label': 'stranger'},
          };
          await tester.pump(const Duration(milliseconds: 250));
          await tester.pump();
          h.denyError = 'tunn.sh: already decided';
          await tester.tap(find.byKey(const ValueKey('invite-approval-deny')));
          await _pumpAnim(tester);
          expect(find.textContaining('already decided'), findsOneWidget);
          expect(
            find.byKey(const ValueKey('invite-approval-close')),
            findsOneWidget,
          );
          h.denyError = null;
          await tester.tap(find.byKey(const ValueKey('invite-approval-deny')));
          await _pumpAnim(tester);
          expect(find.byType(spec.sheetType), findsNothing);
        }
      },
    );

    testWidgets(
      'offline cancel without active invite clears error and pops computer and device sheets locally without RPC',
      (tester) async {
        final h = _ControlPlaneHarness();
        await h.init();
        addTearDown(h.dispose);
        await tester.pumpWidget(_sheetLauncherHost(h.managementController));

        for (final spec in const [
          (
            button: 'OpenComputer',
            sheetType: AddComputerSheet,
            errKey: 'add-computer-error',
            cancelKey: 'add-computer-cancel',
            closeAnywayKey: 'add-computer-close-anyway',
          ),
          (
            button: 'OpenDevice',
            sheetType: AddDeviceSheet,
            errKey: 'add-device-pair-error',
            cancelKey: 'add-device-cancel',
            closeAnywayKey: 'add-device-close-anyway',
          ),
        ]) {
          h.inviteCreateError = 'tunn.sh: relay offline';
          h.cancelError = 'tunn.sh: relay offline';
          final cancelsBefore = h.commands
              .where((c) => c.startsWith('invite cancel '))
              .length;

          await tester.tap(find.text(spec.button));
          await _pumpAnim(tester);
          expect(h.managementController.activeInvite, isNull);
          expect(find.byKey(ValueKey(spec.errKey)), findsOneWidget);

          await tester.tap(find.byKey(ValueKey(spec.cancelKey)));
          await _pumpAnim(tester);

          expect(find.byType(spec.sheetType), findsNothing);
          expect(find.byKey(ValueKey(spec.closeAnywayKey)), findsNothing);
          expect(h.managementController.errorMessage, isNull);
          expect(
            h.commands.where((c) => c.startsWith('invite cancel ')).length,
            cancelsBefore,
          );
        }
      },
    );

    testWidgets(
      'countdown timer updates locally and cancels cleanly on expiry',
      (tester) async {
        var now = DateTime.utc(2026, 4, 1, 12);
        final mgmt = RoomManagementController(
          service: MockRoomManagementService(
            initialInvite: ActiveInvite(
              code: 'inv-1',
              kind: InviteKind.node,
              commandOrLink: 'tunn join calm-otter-42',
              expiresAt: now.add(const Duration(seconds: 2)),
            ),
            clock: () => now,
          ),
          clock: () => now,
        );
        await mgmt.restore();
        addTearDown(mgmt.dispose);

        await tester.pumpWidget(
          MaterialApp(home: Scaffold(body: AddComputerSheet(controller: mgmt))),
        );
        await tester.pump();

        final countdown = find.byKey(const ValueKey('add-computer-countdown'));
        expect(find.descendant(of: countdown, matching: find.text('00:02')), findsOneWidget);
        now = now.add(const Duration(seconds: 1));
        await tester.pump(const Duration(seconds: 1));
        expect(find.descendant(of: countdown, matching: find.text('00:01')), findsOneWidget);
        now = now.add(const Duration(seconds: 1));
        await tester.pump(const Duration(seconds: 1));
        expect(find.descendant(of: countdown, matching: find.text('00:00')), findsOneWidget);
        await tester.pumpWidget(const SizedBox.shrink());
      },
    );

    test('invite_sheet.dart does not contain _DeterministicQrPainter', () {
      final source = File(
        'lib/features/room/presentation/widgets/invite_sheet.dart',
      ).readAsStringSync();
      expect(source.contains('_DeterministicQrPainter'), isFalse);
    });
  });

  group('RoomInfoPage Members', () {
    testWidgets(
      'shows Nodes/Devices tabs, consolidated Edit/Revoke menus, guards last device, and closes room from overflow menu',
      (tester) async {
        final h = _ControlPlaneHarness();
        await h.init();
        addTearDown(h.dispose);
        var diagnosticsCalls = 0;
        var closedCalls = 0;

        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: h.roomController,
              managementController: h.managementController,
              palette: AppPalette.catppuccin,
              onOpenDiagnostics: () => diagnosticsCalls += 1,
              onRoomClosed: () => closedCalls += 1,
            ),
          ),
        );
        await tester.pump();

        expect(find.text('Members'), findsOneWidget);
        expect(find.byKey(const ValueKey('room-info-tabs')), findsOneWidget);
        expect(find.text('DANGER ZONE'), findsNothing);
        // Unrestricted node shows inline Full access pill with key icon and tooltip.
        final fullAccessPill = find.byKey(
          const ValueKey('member-node-full-access:workstation-a'),
        );
        expect(fullAccessPill, findsOneWidget);
        final pillWidget = tester.widget<TunnStatusPill>(fullAccessPill);
        expect(pillWidget.icon, Icons.key_rounded);
        expect(
          find.descendant(
            of: fullAccessPill,
            matching: find.byIcon(Icons.key_rounded),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: fullAccessPill,
            matching: find.text('Full access'),
          ),
          findsOneWidget,
        );
        expect(
          tester
              .widget<Tooltip>(
                find
                    .ancestor(
                      of: fullAccessPill,
                      matching: find.byType(Tooltip),
                    )
                    .first,
              )
              .message,
          RoomNodeFullAccessIndicator.tooltipMessage,
        );

        // Restricted node renders silently: no pill, no lock icon, no Restricted text.
        expect(
          find.byKey(const ValueKey('member-node-full-access:build-box')),
          findsNothing,
        );
        expect(find.byIcon(Icons.lock_outline_rounded), findsNothing);
        expect(find.text('Restricted'), findsNothing);

        // Edit node: rename + toggle Restricted ON (hides Full access pill),
        // then toggle OFF (restores Full access pill).
        await tester.tap(
          find.byKey(const ValueKey('member-node-menu:workstation-a')),
        );
        await tester.pumpAndSettle();
        expect(find.text('Rename'), findsNothing);
        await tester.tap(
          find.byKey(const ValueKey('member-node-edit:workstation-a')),
        );
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(const ValueKey('node-edit-name')),
          'workstation-prime',
        );
        await tester.tap(find.byKey(const ValueKey('node-edit-restricted')));
        await tester.tap(find.byKey(const ValueKey('node-edit-save')));
        await tester.pumpAndSettle();
        expect(
          h.commands,
          contains('node edit workstation-prime --restricted=true --json'),
        );
        expect(
          find.byKey(
            const ValueKey('member-node-full-access:workstation-prime'),
          ),
          findsNothing,
        );
        expect(find.byIcon(Icons.lock_outline_rounded), findsNothing);

        await tester.tap(
          find.byKey(const ValueKey('member-node-menu:workstation-prime')),
        );
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('member-node-edit:workstation-prime')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('node-edit-restricted')));
        await tester.tap(find.byKey(const ValueKey('node-edit-save')));
        await tester.pumpAndSettle();
        expect(
          h.commands,
          contains('node edit workstation-prime --restricted=false --json'),
        );
        expect(
          find.byKey(
            const ValueKey('member-node-full-access:workstation-prime'),
          ),
          findsOneWidget,
        );

        // Revoke node.
        await tester.tap(
          find.byKey(const ValueKey('member-node-menu:build-box')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Revoke'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('member-revoke-confirm')));
        await tester.pumpAndSettle();
        expect(find.text('build-box'), findsNothing);

        // Devices tab: Edit dialog, revoke second device, last device guarded.
        await tester.tap(find.text('Devices'));
        await _pumpAnim(tester);
        await tester.tap(
          find.byKey(const ValueKey('member-device-menu:laptop-1')),
        );
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('member-device-edit:laptop-1')),
        );
        await tester.pumpAndSettle();
        expect(find.text('Edit device'), findsOneWidget);
        await tester.tap(find.text('Cancel'));
        await tester.pumpAndSettle();

        await tester.tap(
          find.byKey(const ValueKey('member-device-menu:laptop-1')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Revoke'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('member-revoke-confirm')));
        await tester.pumpAndSettle();

        await tester.tap(
          find.byKey(const ValueKey('member-device-menu:phone-1')),
        );
        await tester.pumpAndSettle();
        expect(
          tester
              .widget<PopupMenuItem<Object?>>(
                find.byKey(const ValueKey('member-device-revoke:phone-1')),
              )
              .enabled,
          isFalse,
        );
        await tester.tapAt(const Offset(10, 10));
        await tester.pumpAndSettle();

        // Overflow menu: Network diagnostics above Close room + exact room ID guard.
        await tester.tap(find.byKey(const ValueKey('members-overflow-menu')));
        await tester.pumpAndSettle();
        final diagItem = find.byKey(
          const ValueKey('members-overflow-network-diagnostics'),
        );
        final closeItem = find.byKey(
          const ValueKey('members-overflow-close-room'),
        );
        expect(
          tester.getTopLeft(diagItem).dy,
          lessThan(tester.getTopLeft(closeItem).dy),
        );
        await tester.tap(diagItem);
        await tester.pumpAndSettle();
        expect(diagnosticsCalls, 1);

        await tester.tap(find.byKey(const ValueKey('members-overflow-menu')));
        await tester.pumpAndSettle();
        await tester.tap(closeItem);
        await tester.pumpAndSettle();
        final submit = find.byKey(const ValueKey('close-room-confirm-submit'));
        expect(tester.widget<FilledButton>(submit).onPressed, isNull);
        await tester.enterText(
          find.byKey(const ValueKey('close-room-confirm-input')),
          'wrong-room',
        );
        await tester.pump();
        expect(tester.widget<FilledButton>(submit).onPressed, isNull);
        await tester.enterText(
          find.byKey(const ValueKey('close-room-confirm-input')),
          'calm-otter-42',
        );
        await tester.pump();
        await tester.tap(submit);
        await tester.pumpAndSettle();
        expect(
          h.commands,
          contains('room close --confirm calm-otter-42 --json'),
        );
        expect(closedCalls, 1);

        // Overflow menu visibility when managementController and/or onOpenDiagnostics is null.
        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: h.roomController,
              palette: AppPalette.catppuccin,
              onOpenDiagnostics: () => diagnosticsCalls += 1,
            ),
          ),
        );
        await tester.pump();
        await tester.tap(find.byKey(const ValueKey('members-overflow-menu')));
        await tester.pumpAndSettle();
        expect(closeItem, findsNothing);
        await tester.tap(diagItem);
        await tester.pumpAndSettle();
        expect(diagnosticsCalls, 2);

        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: h.roomController,
              palette: AppPalette.catppuccin,
            ),
          ),
        );
        await tester.pump();
        expect(find.byKey(const ValueKey('members-overflow-menu')), findsNothing);
      },
    );

    testWidgets(
      'long unrestricted node name ellipsizes cleanly beside Full access pill without overflow at 360px and 1.3x text scale',
      (tester) async {
        tester.view.physicalSize = const Size(360, 800);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);
        tester.platformDispatcher.textScaleFactorTestValue = 1.3;
        addTearDown(tester.platformDispatcher.clearTextScaleFactorTestValue);

        const longName =
            'very-long-unrestricted-member-node-hostname-that-must-ellipsize';
        final h = _ControlPlaneHarness(
          nodes: const [
            RoomNode(
              name: longName,
              status: NodeStatus.online,
              platform: 'linux/amd64',
              note: 'primary unrestricted gateway host',
            ),
            RoomNode(
              name: 'build-box',
              status: NodeStatus.online,
              platform: 'linux/arm64',
              note: 'CI runner',
              restricted: true,
            ),
          ],
        );
        await h.init();
        addTearDown(h.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: h.roomController,
              managementController: h.managementController,
              palette: AppPalette.catppuccin,
              onOpenDiagnostics: () {},
              onRoomClosed: () {},
            ),
          ),
        );
        await tester.pump();
        expect(tester.takeException(), isNull);

        final pill = find.byKey(
          const ValueKey('member-node-full-access:$longName'),
        );
        final menu = find.byKey(
          const ValueKey('member-node-menu:$longName'),
        );
        final subtitle = find.text(
          'linux/amd64 · primary unrestricted gateway host',
        );
        expect(pill, findsOneWidget);
        expect(tester.widget<TunnStatusPill>(pill).icon, Icons.key_rounded);
        expect(menu, findsOneWidget);
        expect(subtitle, findsOneWidget);
        expect(
          tester.getRect(pill).right,
          lessThanOrEqualTo(tester.getRect(menu).left),
        );
        expect(tester.getRect(menu).right, lessThanOrEqualTo(360));
        // Pill sits inline with the title so the subtitle sits below it at full width.
        expect(
          tester.getRect(subtitle).top,
          greaterThanOrEqualTo(tester.getRect(pill).bottom),
        );
        expect(
          find.byKey(const ValueKey('member-node-full-access:build-box')),
          findsNothing,
        );
        expect(find.byIcon(Icons.lock_outline_rounded), findsNothing);
        expect(find.text('Restricted'), findsNothing);
      },
    );
  });
}
