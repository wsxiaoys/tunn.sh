import 'dart:async';
import 'dart:io';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/share_to_agent_coordinator.dart';
import 'package:tunn_app/core/platform/share_handoff_service.dart';
import 'package:tunn_app/core/presentation/image_markup/image_markup_page.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet.dart';

import '../support/core_doubles.dart';
import '../support/pump_helpers.dart';
import '../support/room_doubles.dart';
import '../support/sftp_doubles.dart';
import '../support/terminal_doubles.dart';

// Valid 1x1 transparent PNG bytes.
final Uint8List _kOneByOnePng = Uint8List.fromList(const <int>[
  0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
  0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
  0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
  0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4, 0x89,
  0x00, 0x00, 0x00, 0x0A, 0x49, 0x44, 0x41, 0x54,
  0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00, 0x05, 0x00, 0x01,
  0x0D, 0x0A, 0x2D, 0xB4,
  0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44,
  0xAE, 0x42, 0x60, 0x82,
]);

DateTime _fixedClock() => DateTime(2026, 12, 13, 10, 30);

Future<void> _pumpUntil(
  WidgetTester tester,
  bool Function() predicate, {
  Duration timeout = const Duration(seconds: 2),
}) => pumpUntilCondition(
  tester,
  predicate,
  timeout: timeout,
  pumpDuration: const Duration(milliseconds: 50),
  pollInterval: Duration.zero,
  settle: true,
  checkFirst: true,
);

class _FakeShareHandoffService implements ShareHandoffService {
  _FakeShareHandoffService({this.pendingShare});

  BridgeSharePayload? pendingShare;
  final StreamController<BridgeSharePayload> _incoming =
      StreamController<BridgeSharePayload>.broadcast();
  final List<String> cleanedBatchIds = <String>[];
  int takePendingCalls = 0;

  void emitIncoming(BridgeSharePayload payload) {
    _incoming.add(payload);
  }

  @override
  Future<BridgeSharePayload?> takePendingShare() async {
    takePendingCalls += 1;
    final current = pendingShare;
    pendingShare = null;
    return current;
  }

  @override
  Stream<BridgeSharePayload> get incomingShares => _incoming.stream;

  @override
  Future<void> cleanupShareBatch(String batchId) async {
    cleanedBatchIds.add(batchId);
  }

  Future<void> dispose() => _incoming.close();
}

class _RecordedNewTabCall {
  const _RecordedNewTabCall({
    required this.cwd,
    required this.harness,
    required this.prompt,
  });

  final String? cwd;
  final String? harness;
  final String? prompt;
}

class _RecordingAuxSession extends ControllableAuxSession {
  _RecordingAuxSession({super.state, super.sftpSession, super.onOpenSftp});

  final List<_RecordedNewTabCall> newTabCalls = <_RecordedNewTabCall>[];

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  }) async {
    if (action == TerminalTabAction.newTab) {
      newTabCalls.add(
        _RecordedNewTabCall(cwd: cwd, harness: harness, prompt: prompt),
      );
    }
    return super.tabAction(
      action,
      id: id,
      cwd: cwd,
      harness: harness,
      prompt: prompt,
      workspace: workspace,
    );
  }
}

Future<
  ({
    ShareToAgentCoordinator coordinator,
    _FakeShareHandoffService shareService,
    RoomController roomController,
    TerminalWorkspaceController workspace,
    ThemeController themeController,
    _RecordingAuxSession auxSession,
    FakeTerminalRepository terminalRepo,
    List<String> openedNodes,
  })
>
_pumpCoordinatorHost(
  WidgetTester tester, {
  BridgeSharePayload? pendingShare,
  required SftpRepository sftpRepository,
  ShareToAgentImageAnnotator? annotateImage,
  SftpSession? auxSftpSession,
  Future<SftpSession> Function()? onOpenSftp,
  bool failTerminalConnect = false,
  List<RoomNode>? nodes,
  List<TermHarness>? availableHarnesses,
}) async {
  final shareService = _FakeShareHandoffService(pendingShare: pendingShare);
  addTearDown(shareService.dispose);

  final roomController = RoomController(
    InMemoryRoomRepository(paired: true),
    FakeRoomClient(
      info: RoomInfo(
        room: 'test-room',
        self: 'phone',
        nodes:
            nodes ??
            const <RoomNode>[
              RoomNode(name: 'dev-mini', status: NodeStatus.offline),
              RoomNode(name: 'workstation-a', status: NodeStatus.online),
              RoomNode(name: 'build-box', status: NodeStatus.online),
            ],
      ),
    ),
  );
  addTearDown(roomController.dispose);
  await roomController.init();

  final auxSession = _RecordingAuxSession(
    state: TermState(
      cwd: '/home/dev/project',
      muxer: 'herdr',
      tabs: const <TerminalTab>[
        TerminalTab(
          id: 'tab-1',
          title: 'Claude Code',
          active: true,
          cwd: '/home/dev/project',
        ),
      ],
      harnesses:
          availableHarnesses ??
          const <TermHarness>[
            TermHarness(id: 'claude', label: 'Claude Code'),
            TermHarness(id: 'codex', label: 'Codex'),
          ],
    ),
    sftpSession: auxSftpSession,
    onOpenSftp: onOpenSftp,
  );
  final terminalRepo = FakeTerminalRepository.callback((host, _, _) {
    if (failTerminalConnect) {
      throw StateError('SSH handshake failed');
    }
    return auxSession;
  });
  final workspace = TerminalWorkspaceController(terminalRepo);
  addTearDown(workspace.dispose);

  final themeController = ThemeController(
    InMemoryThemePreferences(
      const ThemePreferences(
        themeMode: ThemeMode.dark,
        palette: AppPalette.tunn,
      ),
    ),
  );
  addTearDown(themeController.dispose);

  final openedNodes = <String>[];
  BuildContext? hostContext;

  await tester.pumpWidget(
    MaterialApp(
      theme: ThemeData.dark(),
      home: Scaffold(
        body: Builder(
          builder: (context) {
            hostContext = context;
            return const SizedBox.expand();
          },
        ),
      ),
    ),
  );

  final coordinator = ShareToAgentCoordinator(
    shareHandoffService: shareService,
    roomController: roomController,
    workspaceController: workspace,
    sftpRepository: sftpRepository,
    themeController: themeController,
    contextProvider: () => hostContext,
    openTerminalForNode: (node) async {
      openedNodes.add(node.name);
    },
    clock: _fixedClock,
    annotateImage: annotateImage,
  );
  addTearDown(coordinator.dispose);

  return (
    coordinator: coordinator,
    shareService: shareService,
    roomController: roomController,
    workspace: workspace,
    themeController: themeController,
    auxSession: auxSession,
    terminalRepo: terminalRepo,
    openedNodes: openedNodes,
  );
}

void main() {
  group('ShareToAgentCoordinator', () {
    testWidgets(
      'cold-start takePendingShare skips SFTP for text/URL share, opens target node, calls newTab, and cleans up batch',
      (tester) async {
        final sftpRepo = FakeSftpRepository.callback(
          (_) => FakeSftpSession(home: '/home/dev'),
        );
        final harness = await _pumpCoordinatorHost(
          tester,
          pendingShare: BridgeSharePayload(
            batchId: 'batch-cold-1',
            sharedText: 'Please review this PR',
            sharedUrl: 'https://example.com/pr/42',
            attachments: const <BridgeSharedAttachment>[],
          ),
          sftpRepository: sftpRepo,
        );

        harness.coordinator.start();
        await tester.pumpAndSettle();

        expect(harness.shareService.takePendingCalls, 1);
        expect(find.byKey(shareToAgentSheetKey), findsOneWidget);

        // Select codex and submit.
        await tester.tap(find.byKey(shareToAgentHarnessKey('codex')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();

        expect(find.byKey(shareToAgentSheetKey), findsNothing);
        expect(sftpRepo.connectCalls, 0);
        expect(harness.openedNodes, <String>['workstation-a']);
        expect(harness.auxSession.newTabCalls, hasLength(1));
        expect(harness.auxSession.newTabCalls.single.harness, 'codex');
        expect(harness.auxSession.newTabCalls.single.cwd, isNull);
        expect(
          harness.auxSession.newTabCalls.single.prompt,
          'Please review this PR\nhttps://example.com/pr/42',
        );
        expect(harness.shareService.cleanedBatchIds, <String>['batch-cold-1']);
      },
    );

    testWidgets(
      'warm incomingShares uploads attachments via SFTP, composes paths + prompt, calls newTab, and cleans up batch',
      (tester) async {
        final tempDir = Directory.systemTemp.createTempSync('tunn-share-');
        addTearDown(() {
          if (tempDir.existsSync()) {
            tempDir.deleteSync(recursive: true);
          }
        });
        final imageFile = File('${tempDir.path}/capture.png')
          ..writeAsBytesSync(_kOneByOnePng);

        final fakeSftp = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        final sftpRepo = FakeSftpRepository.callback((_) => fakeSftp);
        final harness = await _pumpCoordinatorHost(
          tester,
          sftpRepository: sftpRepo,
        );

        harness.coordinator.start();
        await tester.pumpAndSettle();

        harness.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-warm-2',
            sharedText: 'Fix the alignment bug',
            attachments: <BridgeSharedAttachment>[
              BridgeSharedAttachment(
                id: 'att-img',
                fileName: 'capture.png',
                localPath: imageFile.path,
                sizeBytes: _kOneByOnePng.length,
                mimeType: 'image/png',
                isImage: true,
              ),
            ],
          ),
        );
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );

        expect(find.byKey(shareToAgentSheetKey), findsOneWidget);
        expect(find.byKey(shareToAgentAttachmentKey('att-img')), findsOneWidget);

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isEmpty,
        );

        expect(find.byKey(shareToAgentSheetKey), findsNothing);
        expect(sftpRepo.connectCalls, 1);
        expect(
          fakeSftp.writtenFiles.keys,
          contains('/home/dev/.cache/tunn.sh/uploads/2026-12-13/capture.png'),
        );
        expect(harness.openedNodes, <String>['workstation-a']);
        expect(harness.auxSession.newTabCalls, hasLength(1));
        expect(harness.auxSession.newTabCalls.single.harness, 'claude');
        expect(
          harness.auxSession.newTabCalls.single.prompt,
          'Fix the alignment bug\n~/.cache/tunn.sh/uploads/2026-12-13/capture.png',
        );
        expect(harness.shareService.cleanedBatchIds, <String>['batch-warm-2']);
      },
    );

    testWidgets('dismissing the sheet still calls cleanupShareBatch', (
      tester,
    ) async {
      final sftpRepo = FakeSftpRepository.callback(
        (_) => FakeSftpSession(home: '/home/dev'),
      );
      final harness = await _pumpCoordinatorHost(
        tester,
        sftpRepository: sftpRepo,
      );

      harness.coordinator.start();
      await tester.pumpAndSettle();

      harness.shareService.emitIncoming(
        BridgeSharePayload(
          batchId: 'batch-dismiss-3',
          sharedText: 'Never mind',
          attachments: const <BridgeSharedAttachment>[],
        ),
      );
      await tester.pumpAndSettle();

      expect(find.byKey(shareToAgentSheetKey), findsOneWidget);

      await tester.tap(find.byKey(shareToAgentCloseKey));
      await tester.pumpAndSettle();

      expect(find.byKey(shareToAgentSheetKey), findsNothing);
      expect(harness.openedNodes, isEmpty);
      expect(harness.auxSession.newTabCalls, isEmpty);
      expect(harness.shareService.cleanedBatchIds, <String>['batch-dismiss-3']);
    });

    testWidgets(
      'upload failure shows error banner, keeps sheet open with state intact, and succeeds on retry',
      (tester) async {
        final tempDir = Directory.systemTemp.createTempSync('tunn-share-err-');
        addTearDown(() {
          if (tempDir.existsSync()) {
            tempDir.deleteSync(recursive: true);
          }
        });
        final logFile = File('${tempDir.path}/trace.log')
          ..writeAsStringSync('stack trace line 1\n');

        var shouldFail = true;
        final fakeSftp = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        final sftpRepo = FakeSftpRepository.callback((_) {
          if (shouldFail) {
            throw StateError('SFTP unreachable');
          }
          return fakeSftp;
        });

        final harness = await _pumpCoordinatorHost(
          tester,
          sftpRepository: sftpRepo,
        );

        harness.coordinator.start();
        await tester.pumpAndSettle();

        harness.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-retry-4',
            sharedText: 'Investigate trace',
            attachments: <BridgeSharedAttachment>[
              BridgeSharedAttachment(
                id: 'att-log',
                fileName: 'trace.log',
                localPath: logFile.path,
                sizeBytes: logFile.lengthSync(),
                mimeType: 'text/plain',
                isImage: false,
              ),
            ],
          ),
        );
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );

        // First submit fails SFTP upload -> sheet remains open with error banner.
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentErrorBannerKey).evaluate().isNotEmpty,
        );

        expect(find.byKey(shareToAgentSheetKey), findsOneWidget);
        expect(find.byKey(shareToAgentErrorBannerKey), findsOneWidget);
        expect(find.textContaining('SFTP unreachable'), findsOneWidget);
        expect(find.byKey(shareToAgentAttachmentKey('att-log')), findsOneWidget);
        expect(find.text('Investigate trace'), findsOneWidget);
        expect(harness.auxSession.newTabCalls, isEmpty);
        expect(harness.shareService.cleanedBatchIds, isEmpty);

        // Recover SFTP and retry -> succeeds and cleans up batch.
        shouldFail = false;
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isEmpty,
        );

        expect(find.byKey(shareToAgentSheetKey), findsNothing);
        expect(sftpRepo.connectCalls, 2);
        expect(harness.openedNodes, <String>['workstation-a']);
        expect(harness.auxSession.newTabCalls, hasLength(1));
        expect(
          harness.auxSession.newTabCalls.single.prompt,
          'Investigate trace\n~/.cache/tunn.sh/uploads/2026-12-13/trace.log',
        );
        expect(harness.shareService.cleanedBatchIds, <String>['batch-retry-4']);
      },
    );

    testWidgets(
      'annotating an image attachment uploads flattened PNG bytes with .png extension',
      (tester) async {
        final tempDir = Directory.systemTemp.createTempSync('tunn-share-mk-');
        addTearDown(() {
          if (tempDir.existsSync()) {
            tempDir.deleteSync(recursive: true);
          }
        });
        final photoFile = File('${tempDir.path}/photo.jpg')
          ..writeAsBytesSync(_kOneByOnePng);

        final annotatedBytes = Uint8List.fromList(<int>[
          ..._kOneByOnePng,
          1,
          2,
          3,
        ]);
        final fakeSftp = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        final sftpRepo = FakeSftpRepository.callback((_) => fakeSftp);

        final harness = await _pumpCoordinatorHost(
          tester,
          sftpRepository: sftpRepo,
          annotateImage: ({
            required BuildContext context,
            required Uint8List imageBytes,
            required AppPalette palette,
          }) async {
            return TerminalImageMarkupResult.confirmed(annotatedBytes);
          },
        );

        harness.coordinator.start();
        await tester.pumpAndSettle();

        harness.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-markup-5',
            attachments: <BridgeSharedAttachment>[
              BridgeSharedAttachment(
                id: 'att-photo',
                fileName: 'photo.jpg',
                localPath: photoFile.path,
                sizeBytes: _kOneByOnePng.length,
                mimeType: 'image/jpeg',
                isImage: true,
              ),
            ],
          ),
        );
        await _pumpUntil(
          tester,
          () => find
              .byKey(shareToAgentAttachmentAnnotateKey('att-photo'))
              .evaluate()
              .isNotEmpty,
        );

        await tester.tap(
          find.byKey(shareToAgentAttachmentAnnotateKey('att-photo')),
        );
        await _pumpUntil(
          tester,
          () => find.text('Marked up').evaluate().isNotEmpty,
        );

        expect(find.text('Marked up'), findsOneWidget);
        expect(find.text('photo.png'), findsOneWidget);

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();

        const expectedRemotePath =
            '/home/dev/.cache/tunn.sh/uploads/2026-12-13/photo.png';
        expect(fakeSftp.writtenFiles[expectedRemotePath], annotatedBytes);
        expect(
          harness.auxSession.newTabCalls.single.prompt,
          '~/.cache/tunn.sh/uploads/2026-12-13/photo.png',
        );
        expect(harness.shareService.cleanedBatchIds, <String>['batch-markup-5']);
      },
    );

    testWidgets(
      'cold start with attachments connects terminal once, reuses session.openSftp (0 fallback SFTP connects), and calls newTab',
      (tester) async {
        final tempDir = Directory.systemTemp.createTempSync('tunn-share-cold-');
        addTearDown(() {
          if (tempDir.existsSync()) {
            tempDir.deleteSync(recursive: true);
          }
        });
        final imageFile = File('${tempDir.path}/cold.png')
          ..writeAsBytesSync(_kOneByOnePng);

        final reusedSftp = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        final fallbackSftp = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        final sftpRepo = FakeSftpRepository.callback((_) => fallbackSftp);
        final harness = await _pumpCoordinatorHost(
          tester,
          pendingShare: BridgeSharePayload(
            batchId: 'batch-cold-attach',
            sharedText: 'Inspect this screenshot',
            attachments: <BridgeSharedAttachment>[
              BridgeSharedAttachment(
                id: 'att-cold',
                fileName: 'cold.png',
                localPath: imageFile.path,
                sizeBytes: _kOneByOnePng.length,
                mimeType: 'image/png',
                isImage: true,
              ),
            ],
          ),
          sftpRepository: sftpRepo,
          auxSftpSession: reusedSftp,
        );

        harness.coordinator.start();
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isEmpty,
        );

        expect(harness.terminalRepo.connects, hasLength(1));
        expect(harness.auxSession.openSftpCalls, 1);
        expect(sftpRepo.connectCalls, 0);
        expect(
          reusedSftp.writtenFiles.keys,
          contains('/home/dev/.cache/tunn.sh/uploads/2026-12-13/cold.png'),
        );
        expect(reusedSftp.closeCount, 1);
        expect(fallbackSftp.writtenFiles, isEmpty);
        expect(harness.auxSession.newTabCalls, hasLength(1));
        expect(
          harness.auxSession.newTabCalls.single.prompt,
          'Inspect this screenshot\n~/.cache/tunn.sh/uploads/2026-12-13/cold.png',
        );
        expect(harness.shareService.cleanedBatchIds, <String>[
          'batch-cold-attach',
        ]);
      },
    );

    testWidgets(
      'hot start (already connected & ctrl ready) with attachments performs 0 connects and 0 fallback SFTP connects',
      (tester) async {
        final tempDir = Directory.systemTemp.createTempSync('tunn-share-hot-');
        addTearDown(() {
          if (tempDir.existsSync()) {
            tempDir.deleteSync(recursive: true);
          }
        });
        final imageFile = File('${tempDir.path}/hot.png')
          ..writeAsBytesSync(_kOneByOnePng);

        final reusedSftp = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        final sftpRepo = FakeSftpRepository.callback(
          (_) => FakeSftpSession(home: '/home/dev', listMissingAsEmpty: true),
        );
        final harness = await _pumpCoordinatorHost(
          tester,
          sftpRepository: sftpRepo,
          auxSftpSession: reusedSftp,
        );

        // Pre-connect workstation-a so it is already connected and ctrl-ready.
        final node = harness.roomController.room!.nodes.firstWhere(
          (n) => n.name == 'workstation-a',
        );
        final session = harness.workspace.open(
          harness.roomController.hostFor(node),
          snapshotAgents: node.agents,
        );
        await tester.runAsync(session.connect);
        await _pumpUntil(
          tester,
          () => session.isConnected && session.isSessionAlive && session.hasCtrl,
        );
        final connectsBeforeShare = harness.terminalRepo.connects.length;
        expect(connectsBeforeShare, 1);

        harness.coordinator.start();
        await tester.pumpAndSettle();

        harness.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-hot-attach',
            sharedText: 'Check hot path',
            attachments: <BridgeSharedAttachment>[
              BridgeSharedAttachment(
                id: 'att-hot',
                fileName: 'hot.png',
                localPath: imageFile.path,
                sizeBytes: _kOneByOnePng.length,
                mimeType: 'image/png',
                isImage: true,
              ),
            ],
          ),
        );
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isEmpty,
        );

        expect(harness.terminalRepo.connects.length, connectsBeforeShare);
        expect(harness.auxSession.openSftpCalls, 1);
        expect(sftpRepo.connectCalls, 0);
        expect(
          reusedSftp.writtenFiles.keys,
          contains('/home/dev/.cache/tunn.sh/uploads/2026-12-13/hot.png'),
        );
        expect(reusedSftp.closeCount, 1);
        expect(harness.auxSession.newTabCalls, hasLength(1));
        expect(
          harness.auxSession.newTabCalls.single.prompt,
          'Check hot path\n~/.cache/tunn.sh/uploads/2026-12-13/hot.png',
        );
      },
    );

    testWidgets(
      'connect failure does not attempt upload or call newTab',
      (tester) async {
        final tempDir = Directory.systemTemp.createTempSync('tunn-share-fail-');
        addTearDown(() {
          if (tempDir.existsSync()) {
            tempDir.deleteSync(recursive: true);
          }
        });
        final logFile = File('${tempDir.path}/err.log')
          ..writeAsStringSync('err');

        final sftpRepo = FakeSftpRepository.callback(
          (_) => FakeSftpSession(home: '/home/dev', listMissingAsEmpty: true),
        );
        final harness = await _pumpCoordinatorHost(
          tester,
          sftpRepository: sftpRepo,
          failTerminalConnect: true,
        );

        harness.coordinator.start();
        await tester.pumpAndSettle();

        harness.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-conn-fail',
            sharedText: 'Should fail on connect',
            attachments: <BridgeSharedAttachment>[
              BridgeSharedAttachment(
                id: 'att-err',
                fileName: 'err.log',
                localPath: logFile.path,
                sizeBytes: logFile.lengthSync(),
                mimeType: 'text/plain',
                isImage: false,
              ),
            ],
          ),
        );
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentErrorBannerKey).evaluate().isNotEmpty,
        );

        expect(find.textContaining('Could not connect to workstation-a'), findsOneWidget);
        expect(harness.auxSession.openSftpCalls, 0);
        expect(sftpRepo.connectCalls, 0);
        expect(harness.auxSession.newTabCalls, isEmpty);
      },
    );

    testWidgets(
      'dispose during in-flight upload cancels cleanly without falling back or calling newTab',
      (tester) async {
        final tempDir = Directory.systemTemp.createTempSync('tunn-share-disp-');
        addTearDown(() {
          if (tempDir.existsSync()) {
            tempDir.deleteSync(recursive: true);
          }
        });
        final logFile = File('${tempDir.path}/slow.log')
          ..writeAsStringSync('slow upload');

        final openSftpGate = Completer<SftpSession>();
        final sftpRepo = FakeSftpRepository.callback(
          (_) => FakeSftpSession(home: '/home/dev', listMissingAsEmpty: true),
        );
        final harness = await _pumpCoordinatorHost(
          tester,
          sftpRepository: sftpRepo,
          onOpenSftp: () => openSftpGate.future,
        );

        harness.coordinator.start();
        await tester.pumpAndSettle();

        harness.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-dispose',
            sharedText: 'Slow upload',
            attachments: <BridgeSharedAttachment>[
              BridgeSharedAttachment(
                id: 'att-slow',
                fileName: 'slow.log',
                localPath: logFile.path,
                sizeBytes: logFile.lengthSync(),
                mimeType: 'text/plain',
                isImage: false,
              ),
            ],
          ),
        );
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        for (var i = 0; i < 40 && harness.auxSession.openSftpCalls == 0; i++) {
          await tester.pump(const Duration(milliseconds: 50));
          await tester.runAsync(() => Future<void>.delayed(Duration.zero));
        }
        expect(harness.auxSession.openSftpCalls, 1);

        // Dispose coordinator while openSftp is still pending.
        harness.coordinator.dispose();

        final lateSession = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        openSftpGate.complete(lateSession);
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));
        await tester.pump(const Duration(milliseconds: 100));

        expect(lateSession.closeCount, 1);
        expect(lateSession.writtenFiles, isEmpty);
        expect(sftpRepo.connectCalls, 0);
        expect(harness.auxSession.newTabCalls, isEmpty);
      },
    );

    testWidgets(
      'buildNodeOptions orders online, then sleeping, then offline nodes',
      (tester) async {
        final sftpRepo = FakeSftpRepository.callback(
          (_) => FakeSftpSession(home: '/home/dev'),
        );
        final harness = await _pumpCoordinatorHost(
          tester,
          sftpRepository: sftpRepo,
          nodes: const <RoomNode>[
            RoomNode(name: 'dev-mini', status: NodeStatus.offline),
            RoomNode(name: 'now-sandbox', status: NodeStatus.sleeping),
            RoomNode(name: 'workstation-a', status: NodeStatus.online),
          ],
        );

        final options = harness.coordinator.buildNodeOptions();
        expect(options.map((n) => n.name).toList(), <String>[
          'workstation-a',
          'now-sandbox',
          'dev-mini',
        ]);
        expect(options[0].isOnline, isTrue);
        expect(options[0].isSleeping, isFalse);
        expect(options[1].isOnline, isFalse);
        expect(options[1].isSleeping, isTrue);
        expect(options[1].isSelectable, isTrue);
        expect(options[2].isOnline, isFalse);
        expect(options[2].isSleeping, isFalse);
        expect(options[2].isSelectable, isFalse);
      },
    );

    testWidgets(
      'submitting a share to a sleeping node wakes it, starts a new tab, and opens terminal',
      (tester) async {
        final sftpRepo = FakeSftpRepository.callback(
          (_) => FakeSftpSession(home: '/home/dev'),
        );
        final harness = await _pumpCoordinatorHost(
          tester,
          sftpRepository: sftpRepo,
          nodes: const <RoomNode>[
            RoomNode(name: 'dev-mini', status: NodeStatus.offline),
            RoomNode(name: 'now-sandbox', status: NodeStatus.sleeping),
          ],
          pendingShare: BridgeSharePayload(
            batchId: 'batch-sleeping',
            sharedText: 'Inspect logs on sleeping box',
            attachments: const <BridgeSharedAttachment>[],
          ),
        );

        harness.coordinator.start();
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();

        expect(harness.openedNodes, ['now-sandbox']);
        expect(harness.auxSession.newTabCalls, hasLength(1));
        expect(
          harness.auxSession.newTabCalls.single.prompt,
          'Inspect logs on sleeping box',
        );
        expect(harness.shareService.cleanedBatchIds, ['batch-sleeping']);
      },
    );

    testWidgets(
      'buildNodeOptions does not fall back to default harnesses for a live session with empty availableHarnesses',
      (tester) async {
        final sftpRepo = FakeSftpRepository.callback(
          (_) => FakeSftpSession(home: '/home/dev'),
        );
        final harness = await _pumpCoordinatorHost(
          tester,
          sftpRepository: sftpRepo,
          availableHarnesses: const <TermHarness>[],
          nodes: const <RoomNode>[
            RoomNode(name: 'workstation-a', status: NodeStatus.online),
            RoomNode(name: 'build-box', status: NodeStatus.online),
            RoomNode(name: 'now-sandbox', status: NodeStatus.sleeping),
          ],
        );

        // Pre-connect workstation-a so it has a live session with 0 harnesses.
        final liveNode = harness.roomController.room!.nodes.firstWhere(
          (n) => n.name == 'workstation-a',
        );
        final session = harness.workspace.open(
          harness.roomController.hostFor(liveNode),
          snapshotAgents: liveNode.agents,
        );
        await tester.runAsync(session.connect);
        await _pumpUntil(
          tester,
          () => session.isConnected && session.isSessionAlive && session.hasCtrl,
        );
        expect(session.availableHarnesses, isEmpty);

        final options = harness.coordinator.buildNodeOptions();
        final liveOpt = options.firstWhere((n) => n.name == 'workstation-a');
        final unconnectedOpt = options.firstWhere((n) => n.name == 'build-box');
        final sleepingOpt = options.firstWhere((n) => n.name == 'now-sandbox');

        expect(liveOpt.harnesses, isEmpty);
        expect(liveOpt.codingAgentHarnesses, isEmpty);
        expect(unconnectedOpt.codingAgentHarnesses, isNotEmpty);
        expect(sleepingOpt.codingAgentHarnesses, isNotEmpty);
      },
    );
  });
}
