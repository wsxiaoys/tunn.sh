import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/pairing_client.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/onboarding_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_info_page.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';

import '../../support/hardware_key_doubles.dart';
import '../../support/mock_room_management_service.dart';
import '../../support/room_doubles.dart';
import '../../support/test_ssh_key.dart';

class _DynamicRoomClient implements RoomClient {
  _DynamicRoomClient(this._handler);

  final Future<RoomInfo> Function(RelayConfig relay, RoomIdentity identity)
  _handler;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) => _handler(relay, identity);
}

class _PendingPairingClient implements PairingClient {
  final Completer<PairingWelcome> completer = Completer<PairingWelcome>();

  @override
  PairingSession start({
    required PairingLink link,
    required RoomIdentity identity,
    String? label,
    void Function(String fingerprint)? onPending,
  }) {
    scheduleMicrotask(() => onPending?.call(identity.fingerprintSha256));
    return PairingSession(
      result: completer.future,
      onCancel: () {
        if (!completer.isCompleted) {
          completer.completeError(
            const PairingFailure('Cancelled', cancelled: true),
          );
        }
      },
    );
  }
}

RoomInfo _sampleRoom({required String fingerprint}) => RoomInfo(
  room: 'calm-otter-42',
  self: 'phone-1',
  nodes: MockRoomManagementService.defaultNodes,
  devices: [
    RoomDevice(
      name: 'phone-1',
      fingerprint: fingerprint,
      isSelf: true,
      addedAt: DateTime.utc(2026, 3, 12),
    ),
    RoomDevice(
      name: 'laptop-1',
      fingerprint: 'SHA256:4bC8dE2fG6hJ0kL4mN8pQ2rS6tU0vW4xY8zA2bC6dE1',
      isSelf: false,
      addedAt: DateTime.utc(2026, 3, 18),
    ),
  ],
);

void main() {
  group('RoomInfoPage hardware key badge & upgrade UX', () {
    testWidgets(
      'displays hardware backing badges (Secure Enclave, StrongBox, TEE) and hides upgrade button',
      (tester) async {
        for (final entry in const <({String backing, String expectedLabel})>[
          (backing: 'secure_enclave', expectedLabel: 'Secure Enclave (P-256)'),
          (backing: 'strongbox', expectedLabel: 'StrongBox (P-256)'),
          (backing: 'tee', expectedLabel: 'TEE Keystore (P-256)'),
        ]) {
          final identity = RoomIdentity(
            publicKeyOpenSsh: testP256PublicKeyOpenSsh,
            fingerprintSha256: testP256FingerprintSha256,
            comment: 'tunn-mobile',
            hardwareKeyId: 'tunn-device-${entry.backing}',
            hardwareBacking: entry.backing,
          );
          final room = _sampleRoom(fingerprint: identity.fingerprintSha256);
          final roomController = RoomController(
            InMemoryRoomRepository(identity: identity, paired: true),
            FakeRoomClient(info: room),
            hardwareKeyService: FakeHardwareKeyService(
              supported: true,
              backing: entry.backing,
            ),
          );
          await roomController.init();
          final mgmt = RoomManagementController(
            service: MockRoomManagementService(
              roomId: room.room,
              initialNodes: room.nodes,
              initialDevices: room.devices,
            ),
          );
          await mgmt.refresh();

          await tester.pumpWidget(
            MaterialApp(
              home: RoomInfoPage(
                roomController: roomController,
                managementController: mgmt,
                palette: AppPalette.tunn,
              ),
            ),
          );
          await tester.pumpAndSettle();
          await tester.tap(find.text('Devices'));
          await tester.pumpAndSettle();

          expect(
            find.byKey(const ValueKey('device-key-security-card')),
            findsOneWidget,
          );
          expect(find.text(entry.expectedLabel), findsOneWidget);
          expect(
            find.byKey(const ValueKey('upgrade-hardware-key-button')),
            findsNothing,
          );

          mgmt.dispose();
          roomController.dispose();
        }
      },
    );

    testWidgets(
      'software identity shows Software (Ed25519) badge and hides upgrade button when unsupported',
      (tester) async {
        const swIdentity = RoomIdentity(
          privateKeyPem: testEd25519PrivateKeyPem,
          publicKeyOpenSsh: testEd25519PublicKeyOpenSsh,
          fingerprintSha256: testEd25519FingerprintSha256,
        );
        final room = _sampleRoom(fingerprint: swIdentity.fingerprintSha256);
        final roomController = RoomController(
          InMemoryRoomRepository(identity: swIdentity, paired: true),
          FakeRoomClient(info: room),
          hardwareKeyService: FakeHardwareKeyService(supported: false),
        );
        await roomController.init();
        final mgmt = RoomManagementController(
          service: MockRoomManagementService(
            roomId: room.room,
            initialNodes: room.nodes,
            initialDevices: room.devices,
          ),
        );
        await mgmt.refresh();
        addTearDown(() {
          mgmt.dispose();
          roomController.dispose();
        });

        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: roomController,
              managementController: mgmt,
              palette: AppPalette.tunn,
            ),
          ),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Devices'));
        await tester.pumpAndSettle();

        expect(find.text('Software (Ed25519)'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('upgrade-hardware-key-button')),
          findsNothing,
        );
      },
    );

    testWidgets(
      'one-tap Upgrade to Hardware Key succeeds and updates badge to Secure Enclave (P-256)',
      (tester) async {
        const swIdentity = RoomIdentity(
          privateKeyPem: testEd25519PrivateKeyPem,
          publicKeyOpenSsh: testEd25519PublicKeyOpenSsh,
          fingerprintSha256: testEd25519FingerprintSha256,
        );
        final repo = InMemoryRoomRepository(identity: swIdentity, paired: true);
        final hw = FakeHardwareKeyService(
          supported: true,
          backing: 'secure_enclave',
        );
        final roomController = RoomController(
          repo,
          _DynamicRoomClient(
            (relay, identity) async =>
                _sampleRoom(fingerprint: identity.fingerprintSha256),
          ),
          hardwareKeyService: hw,
          generateKeyId: () => 'tunn-device-ui-upgrade',
        );
        await roomController.init();
        final mgmt = RoomManagementController(
          service: MockRoomManagementService(
            roomId: 'calm-otter-42',
            initialNodes: roomController.room!.nodes,
            initialDevices: roomController.room!.devices,
          ),
        );
        await mgmt.refresh();
        addTearDown(() {
          mgmt.dispose();
          roomController.dispose();
        });

        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: roomController,
              managementController: mgmt,
              palette: AppPalette.tunn,
            ),
          ),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Devices'));
        await tester.pumpAndSettle();

        expect(find.text('Software (Ed25519)'), findsOneWidget);
        final upgradeButton = find.byKey(
          const ValueKey('upgrade-hardware-key-button'),
        );
        expect(upgradeButton, findsOneWidget);

        await tester.tap(upgradeButton);
        await tester.pumpAndSettle();

        expect(find.text('Secure Enclave (P-256)'), findsOneWidget);
        expect(upgradeButton, findsNothing);
        expect(roomController.identity!.isHardwareBacked, isTrue);
        expect(repo.identity!.privateKeyPem, isEmpty);
      },
    );

    testWidgets(
      'one-tap Upgrade to Hardware Key shows error and preserves software key on verification failure',
      (tester) async {
        const swIdentity = RoomIdentity(
          privateKeyPem: testEd25519PrivateKeyPem,
          publicKeyOpenSsh: testEd25519PublicKeyOpenSsh,
          fingerprintSha256: testEd25519FingerprintSha256,
        );
        final repo = InMemoryRoomRepository(identity: swIdentity, paired: true);
        final hw = FakeHardwareKeyService(supported: true);
        final roomController = RoomController(
          repo,
          _DynamicRoomClient((relay, identity) async {
            if (identity.isHardwareBacked) {
              throw const AppFailure('Hardware key verification failed.');
            }
            return _sampleRoom(fingerprint: identity.fingerprintSha256);
          }),
          hardwareKeyService: hw,
          generateKeyId: () => 'tunn-device-ui-fail',
        );
        await roomController.init();
        final mgmt = RoomManagementController(
          service: MockRoomManagementService(
            roomId: 'calm-otter-42',
            initialNodes: roomController.room!.nodes,
            initialDevices: roomController.room!.devices,
          ),
        );
        await mgmt.refresh();
        addTearDown(() {
          mgmt.dispose();
          roomController.dispose();
        });

        await tester.pumpWidget(
          MaterialApp(
            home: RoomInfoPage(
              roomController: roomController,
              managementController: mgmt,
              palette: AppPalette.tunn,
            ),
          ),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Devices'));
        await tester.pumpAndSettle();

        await tester.tap(
          find.byKey(const ValueKey('upgrade-hardware-key-button')),
        );
        await tester.pumpAndSettle();

        expect(find.text('Software (Ed25519)'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('upgrade-hardware-key-error')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('upgrade-hardware-key-button')),
          findsOneWidget,
        );
        expect(hw.deletedKeyIds, ['tunn-device-ui-fail']);
        expect(roomController.identity!.isHardwareBacked, isFalse);
      },
    );
  });

  group('OnboardingPage hardware key pairing badge', () {
    testWidgets(
      'shows hardware protection badge while pairing with a hardware-backed identity',
      (tester) async {
        const hwIdentity = RoomIdentity(
          publicKeyOpenSsh: testP256PublicKeyOpenSsh,
          fingerprintSha256: testP256FingerprintSha256,
          hardwareKeyId: 'tunn-device-onboard-1',
          hardwareBacking: 'strongbox',
        );
        final pairingClient = _PendingPairingClient();
        final roomController = RoomController(
          InMemoryRoomRepository(identity: hwIdentity, paired: false),
          FakeRoomClient(),
          pairingClient: pairingClient,
        );
        await roomController.init();
        addTearDown(() {
          roomController.cancelPairing();
          roomController.dispose();
        });

        unawaited(
          roomController.pairWithLink('https://app.tunn.sh/#t=testsecret'),
        );

        await tester.pumpWidget(
          MaterialApp(
            home: OnboardingPage(
              controller: roomController,
              palette: AppPalette.tunn,
            ),
          ),
        );
        await tester.pump();

        expect(
          find.byKey(const ValueKey('onboarding-hardware-key-badge')),
          findsOneWidget,
        );
        expect(find.text('StrongBox (P-256)'), findsOneWidget);
      },
    );
  });
}
