import 'dart:async';
import 'dart:io';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/share_to_agent_coordinator.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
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

Future<void> _pumpUntil(WidgetTester tester, bool Function() predicate) =>
    pumpUntilCondition(
      tester,
      predicate,
      timeout: const Duration(seconds: 2),
      pumpDuration: const Duration(milliseconds: 50),
      pollInterval: Duration.zero,
      settle: true,
      checkFirst: true,
    );

BridgeSharedAttachment _tempAttachment({
  required String id,
  required String fileName,
  List<int>? bytes,
  String? text,
  String mimeType = 'image/png',
  bool isImage = true,
}) {
  final dir = Directory.systemTemp.createTempSync('tunn-share-');
  addTearDown(() {
    if (dir.existsSync()) dir.deleteSync(recursive: true);
  });
  final file = File('${dir.path}/$fileName');
  if (bytes != null) {
    file.writeAsBytesSync(bytes);
  } else {
    file.writeAsStringSync(text ?? 'data');
  }
  return BridgeSharedAttachment(
    id: id,
    fileName: fileName,
    localPath: file.path,
    sizeBytes: file.lengthSync(),
    mimeType: mimeType,
    isImage: isImage,
  );
}

class _FakeShareHandoffService implements ShareHandoffService {
  _FakeShareHandoffService({this.pendingShare});

  BridgeSharePayload? pendingShare;
  final StreamController<BridgeSharePayload> _incoming =
      StreamController<BridgeSharePayload>.broadcast();
  final List<String> cleanedBatchIds = <String>[];
  int takePendingCalls = 0;

  void emitIncoming(BridgeSharePayload payload) => _incoming.add(payload);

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

class _RecordingAuxSession extends ControllableAuxSession {
  _RecordingAuxSession({super.state, super.sftpSession, super.onOpenSftp});

  final List<({String? cwd, String? harness, String? prompt})> newTabCalls = [];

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
      newTabCalls.add((cwd: cwd, harness: harness, prompt: prompt));
    }
    final savedHarnesses = state?.harnesses ?? const <TermHarness>[];
    final next = await super.tabAction(
      action,
      id: id,
      cwd: cwd,
      harness: harness,
      prompt: prompt,
      workspace: workspace,
    );
    if (next != null && next.harnesses.isEmpty && savedHarnesses.isNotEmpty) {
      state = TermState(
        cwd: next.cwd,
        stats: next.stats,
        muxer: next.muxer,
        tabs: next.tabs,
        harnesses: savedHarnesses,
      );
      return state;
    }
    return next;
  }
}

Future<
  ({
    ShareToAgentCoordinator coordinator,
    _FakeShareHandoffService shareService,
    RoomController roomController,
    FakeRoomClient roomClient,
    TerminalWorkspaceController workspace,
    _RecordingAuxSession auxSession,
    FakeTerminalRepository terminalRepo,
    SftpRepository sftpRepository,
    ThemeController themeController,
    List<String> openedNodes,
  })
>
_pumpCoordinatorHost(
  WidgetTester tester, {
  BridgeSharePayload? pendingShare,
  SftpRepository? sftpRepository,
  ShareToAgentImageAnnotator? annotateImage,
  SftpSession? auxSftpSession,
  Future<SftpSession> Function()? onOpenSftp,
  bool failTerminalConnect = false,
  List<RoomNode>? nodes,
  List<TermHarness>? availableHarnesses,
  RoomInfo? cachedRoom,
  bool initRoom = true,
  Completer<void>? initialRoomGate,
  Duration roomLoadTimeout = const Duration(seconds: 5),
}) async {
  final shareService = _FakeShareHandoffService(pendingShare: pendingShare);
  addTearDown(shareService.dispose);

  final roomClient = FakeRoomClient(
    info: RoomInfo(
      room: 'test-room',
      self: 'phone',
      nodes:
          nodes ??
          const [
            RoomNode(name: 'dev-mini', status: NodeStatus.offline),
            RoomNode(name: 'workstation-a', status: NodeStatus.online),
            RoomNode(name: 'build-box', status: NodeStatus.online),
          ],
    ),
  )..gate = initialRoomGate;
  final roomController = RoomController(
    InMemoryRoomRepository(paired: true, cachedRoom: cachedRoom),
    roomClient,
  );
  addTearDown(roomController.dispose);
  if (initRoom) {
    await roomController.init();
  }

  final auxSession = _RecordingAuxSession(
    state: TermState(
      cwd: '/home/dev/project',
      muxer: 'herdr',
      tabs: const [
        TerminalTab(
          id: 'tab-1',
          title: 'Claude Code',
          active: true,
          cwd: '/home/dev/project',
        ),
      ],
      harnesses:
          availableHarnesses ??
          const [
            TermHarness(id: 'claude', label: 'Claude Code'),
            TermHarness(id: 'codex', label: 'Codex'),
          ],
    ),
    sftpSession: auxSftpSession,
    onOpenSftp: onOpenSftp,
  );
  final terminalRepo = FakeTerminalRepository.callback((_, _, _) {
    if (failTerminalConnect) throw StateError('SSH handshake failed');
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

  final resolvedSftpRepository =
      sftpRepository ??
      FakeSftpRepository.callback((_) => FakeSftpSession(home: '/home/dev'));
  final coordinator = ShareToAgentCoordinator(
    shareHandoffService: shareService,
    roomController: roomController,
    workspaceController: workspace,
    sftpRepository: resolvedSftpRepository,
    themeController: themeController,
    contextProvider: () => hostContext,
    openTerminalForNode: (node) async => openedNodes.add(node.name),
    clock: _fixedClock,
    roomLoadTimeout: roomLoadTimeout,
    annotateImage: annotateImage,
  );
  addTearDown(coordinator.dispose);

  return (
    coordinator: coordinator,
    shareService: shareService,
    roomController: roomController,
    roomClient: roomClient,
    workspace: workspace,
    auxSession: auxSession,
    terminalRepo: terminalRepo,
    sftpRepository: resolvedSftpRepository,
    themeController: themeController,
    openedNodes: openedNodes,
  );
}

void main() {
  group('ShareToAgentCoordinator', () {
    testWidgets(
      'cold-start text/URL share skips SFTP, calls newTab with harness/prompt, and dismiss cleans up batch',
      (tester) async {
        final sftpRepo = FakeSftpRepository.callback(
          (_) => FakeSftpSession(home: '/home/dev'),
        );
        final h = await _pumpCoordinatorHost(
          tester,
          pendingShare: BridgeSharePayload(
            batchId: 'batch-cold-1',
            sharedText: 'Please review this PR',
            sharedUrl: 'https://example.com/pr/42',
            attachments: const [],
          ),
          sftpRepository: sftpRepo,
        );

        h.coordinator.start();
        await tester.pumpAndSettle();
        expect(h.shareService.takePendingCalls, 1);

        await tester.tap(find.byKey(shareToAgentHarnessKey('codex')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();

        expect(sftpRepo.connectCalls, 0);
        expect(h.openedNodes, ['workstation-a']);
        expect(h.auxSession.newTabCalls.single.harness, 'codex');
        expect(
          h.auxSession.newTabCalls.single.prompt,
          'Please review this PR\nhttps://example.com/pr/42',
        );
        expect(h.shareService.cleanedBatchIds, ['batch-cold-1']);

        // Dismissing a warm share still cleans up its batch.
        h.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-dismiss',
            sharedText: 'Never mind',
            attachments: const [],
          ),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(shareToAgentCloseKey));
        await tester.pumpAndSettle();
        expect(h.shareService.cleanedBatchIds, ['batch-cold-1', 'batch-dismiss']);
      },
    );

    testWidgets(
      'warm share uploads attachment via fallback SFTP, recovers from upload failure on retry, and annotates image to PNG',
      (tester) async {
        final logAtt = _tempAttachment(
          id: 'att-log',
          fileName: 'trace.log',
          text: 'stack trace\n',
          mimeType: 'text/plain',
          isImage: false,
        );
        final photoAtt = _tempAttachment(
          id: 'att-photo',
          fileName: 'photo.jpg',
          bytes: _kOneByOnePng,
          mimeType: 'image/jpeg',
        );
        final annotatedBytes = Uint8List.fromList([..._kOneByOnePng, 1, 2, 3]);

        var shouldFail = true;
        final fakeSftp = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        final sftpRepo = FakeSftpRepository.callback((_) {
          if (shouldFail) throw StateError('SFTP unreachable');
          return fakeSftp;
        });

        final h = await _pumpCoordinatorHost(
          tester,
          sftpRepository: sftpRepo,
          annotateImage: ({
            required BuildContext context,
            required Uint8List imageBytes,
            required AppPalette palette,
          }) async => TerminalImageMarkupResult.confirmed(annotatedBytes),
        );
        h.coordinator.start();
        await tester.pumpAndSettle();

        // 1. Failed upload keeps sheet open with error banner; retry succeeds.
        h.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-retry',
            sharedText: 'Investigate trace',
            attachments: [logAtt],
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
        expect(find.textContaining('SFTP unreachable'), findsOneWidget);
        expect(h.shareService.cleanedBatchIds, isEmpty);

        shouldFail = false;
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isEmpty,
        );
        expect(sftpRepo.connectCalls, 2);
        expect(
          h.auxSession.newTabCalls.single.prompt,
          'Investigate trace\n~/.cache/tunn.sh/uploads/2026-12-13/trace.log',
        );
        expect(h.shareService.cleanedBatchIds, ['batch-retry']);

        await tester.pumpAndSettle();
        // 2. Annotating image attachment uploads flattened PNG with .png extension.
        h.shareService.emitIncoming(
          BridgeSharePayload(batchId: 'batch-markup', attachments: [photoAtt]),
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
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await _pumpUntil(tester, () => find.byKey(shareToAgentSheetKey).evaluate().isEmpty);

        const remotePng = '/home/dev/.cache/tunn.sh/uploads/2026-12-13/photo.png';
        expect(fakeSftp.writtenFiles[remotePng], annotatedBytes);
        expect(h.shareService.cleanedBatchIds, ['batch-retry', 'batch-markup']);
      },
    );

    testWidgets(
      'cold and hot attachment shares reuse session.openSftp with 0 fallback SFTP connects',
      (tester) async {
        final coldAtt = _tempAttachment(
          id: 'att-cold',
          fileName: 'cold.png',
          bytes: _kOneByOnePng,
        );
        final hotAtt = _tempAttachment(
          id: 'att-hot',
          fileName: 'hot.png',
          bytes: _kOneByOnePng,
        );
        final openedSftpSessions = <FakeSftpSession>[];
        final sftpRepo = FakeSftpRepository.callback(
          (_) => FakeSftpSession(home: '/home/dev', listMissingAsEmpty: true),
        );
        final h = await _pumpCoordinatorHost(
          tester,
          pendingShare: BridgeSharePayload(
            batchId: 'batch-cold',
            sharedText: 'Cold',
            attachments: [coldAtt],
          ),
          sftpRepository: sftpRepo,
          onOpenSftp: () async {
            final s = FakeSftpSession(home: '/home/dev', listMissingAsEmpty: true);
            openedSftpSessions.add(s);
            return s;
          },
        );

        // Cold share: 1 SSH connect, 1 openSftp, 0 fallback SFTP connects.
        h.coordinator.start();
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isEmpty,
        );
        expect(h.terminalRepo.connects, hasLength(1));
        expect(h.auxSession.openSftpCalls, 1);
        expect(sftpRepo.connectCalls, 0);
        expect(openedSftpSessions.single.closeCount, 1);

        await tester.pumpAndSettle();
        final sftpBeforeHot = h.auxSession.openSftpCalls;
        // Hot share on already-connected session: 0 additional SSH connects, 1 upload SFTP reuse.
        h.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-hot',
            sharedText: 'Hot',
            attachments: [hotAtt],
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
        expect(h.terminalRepo.connects, hasLength(1));
        expect(h.auxSession.openSftpCalls, greaterThan(sftpBeforeHot));
        expect(sftpRepo.connectCalls, 0);
        final coldSftp = openedSftpSessions.singleWhere(
          (s) => s.writtenFiles.containsKey('/home/dev/.cache/tunn.sh/uploads/2026-12-13/cold.png'),
        );
        final hotSftp = openedSftpSessions.singleWhere(
          (s) => s.writtenFiles.containsKey('/home/dev/.cache/tunn.sh/uploads/2026-12-13/hot.png'),
        );
        expect(coldSftp.closeCount, 1);
        expect(hotSftp.closeCount, 1);
      },
    );

    testWidgets(
      'connect failure skips upload/newTab, and dispose mid-upload cancels cleanly',
      (tester) async {
        final att = _tempAttachment(
          id: 'att-err',
          fileName: 'err.log',
          text: 'err',
          mimeType: 'text/plain',
          isImage: false,
        );
        final sftpRepo = FakeSftpRepository.callback(
          (_) => FakeSftpSession(home: '/home/dev', listMissingAsEmpty: true),
        );
        final failH = await _pumpCoordinatorHost(
          tester,
          sftpRepository: sftpRepo,
          failTerminalConnect: true,
        );
        failH.coordinator.start();
        await tester.pumpAndSettle();
        failH.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-fail',
            sharedText: 'Fail',
            attachments: [att],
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
        expect(failH.auxSession.openSftpCalls, 0);
        expect(sftpRepo.connectCalls, 0);
        expect(failH.auxSession.newTabCalls, isEmpty);

        failH.coordinator.dispose();
        await tester.pumpWidget(const SizedBox.shrink());
        await tester.pump();
        // Dispose during in-flight openSftp closes late session without writing.
        final openSftpGate = Completer<SftpSession>();
        final dispH = await _pumpCoordinatorHost(
          tester,
          sftpRepository: sftpRepo,
          onOpenSftp: () => openSftpGate.future,
        );
        dispH.coordinator.start();
        await tester.pumpAndSettle();
        dispH.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-disp',
            sharedText: 'Slow',
            attachments: [att],
          ),
        );
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        for (var i = 0; i < 40 && dispH.auxSession.openSftpCalls == 0; i++) {
          await tester.pump(const Duration(milliseconds: 50));
          await tester.runAsync(() => Future<void>.delayed(Duration.zero));
        }
        expect(dispH.auxSession.openSftpCalls, 1);
        dispH.coordinator.dispose();

        final lateSession = FakeSftpSession(
          home: '/home/dev',
          listMissingAsEmpty: true,
        );
        openSftpGate.complete(lateSession);
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));
        await tester.pump(const Duration(milliseconds: 50));
        expect(lateSession.closeCount, 1);
        expect(lateSession.writtenFiles, isEmpty);
        expect(dispH.auxSession.newTabCalls, isEmpty);
      },
    );

    testWidgets(
      'buildNodeOptions orders online/sleeping/offline, preserves empty live harnesses, and sleeping share wakes node',
      (tester) async {
        final h = await _pumpCoordinatorHost(
          tester,
          availableHarnesses: const [],
          nodes: const [
            RoomNode(name: 'dev-mini', status: NodeStatus.offline),
            RoomNode(name: 'now-sandbox', status: NodeStatus.sleeping),
            RoomNode(name: 'workstation-a', status: NodeStatus.online),
            RoomNode(name: 'build-box', status: NodeStatus.online),
          ],
        );

        // Pre-connect workstation-a with 0 harnesses.
        final liveNode = h.roomController.room!.nodes.firstWhere(
          (n) => n.name == 'workstation-a',
        );
        final session = h.workspace.open(h.roomController.hostFor(liveNode));
        await tester.runAsync(session.connect);
        await _pumpUntil(
          tester,
          () => session.isConnected && session.hasCtrl,
        );

        final options = h.coordinator.buildNodeOptions();
        expect(options.map((n) => n.name).toList(), [
          'workstation-a',
          'build-box',
          'now-sandbox',
          'dev-mini',
        ]);
        expect(options[0].codingAgentHarnesses, isEmpty);
        expect(options[1].codingAgentHarnesses, isNotEmpty);
        expect(options[2].isSleeping, isTrue);
        expect(options[2].isSelectable, isTrue);
        expect(options[2].codingAgentHarnesses, isNotEmpty);
        expect(options[3].isSelectable, isFalse);

        // Submitting share to a sleeping-only room wakes it and opens terminal.
        final sleepH = await _pumpCoordinatorHost(
          tester,
          nodes: const [
            RoomNode(name: 'dev-mini', status: NodeStatus.offline),
            RoomNode(name: 'now-sandbox', status: NodeStatus.sleeping),
          ],
          pendingShare: BridgeSharePayload(
            batchId: 'batch-sleep',
            sharedText: 'Inspect logs',
            attachments: const [],
          ),
        );
        sleepH.coordinator.start();
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );
        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await tester.pumpAndSettle();
        expect(sleepH.openedNodes, ['now-sandbox']);
        expect(sleepH.auxSession.newTabCalls.single.prompt, 'Inspect logs');
        expect(sleepH.shareService.cleanedBatchIds, ['batch-sleep']);
      },
    );

    testWidgets(
      'buildNodeOptions collects normalized Windows recentDirs from native C:\\, ~\\, and agent cwds',
      (tester) async {
        final winSftp = FakeSftpSession(
          home: '/C:/Users/Alice',
          listMissingAsEmpty: true,
        );
        final h = await _pumpCoordinatorHost(
          tester,
          auxSftpSession: winSftp,
          nodes: const [
            RoomNode(
              name: 'win-box',
              status: NodeStatus.online,
              platform: 'windows/amd64',
              agents: [
                RoomAgent(
                  app: 'claude',
                  tab: 't-1',
                  status: AgentStatus(state: AgentState.idle),
                  cwd: r'~\agent-repo',
                ),
                RoomAgent(
                  app: 'codex',
                  tab: 't-2',
                  status: AgentStatus(state: AgentState.idle),
                  cwd: r'D:\work\api',
                ),
              ],
            ),
          ],
        );
        h.auxSession.state = const TermState(
          cwd: r'C:\Users\Alice\my-repo',
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 't-1',
              title: 'Claude',
              active: true,
              cwd: r'~\tab-repo',
            ),
          ],
          harnesses: [TermHarness(id: 'claude', label: 'Claude Code')],
        );

        final node = h.roomController.room!.nodes.single;
        final session = h.workspace.open(h.roomController.hostFor(node));
        await tester.runAsync(session.connect);
        await _pumpUntil(
          tester,
          () => session.isConnected && session.hasCtrl && session.cwd != null,
        );
        await tester.runAsync(session.filesCache.resolveHome);

        final options = h.coordinator.buildNodeOptions();
        expect(options.single.recentDirs, [
          '/C:/Users/Alice/my-repo',
          '/C:/Users/Alice/tab-repo',
          '/C:/Users/Alice/agent-repo',
          '/D:/work/api',
          '/C:/Users/Alice',
        ]);
      },
    );

    testWidgets(
      'warm resume opens immediately with stale offline node and updates live as RoomController refreshes without deleting staged batch',
      (tester) async {
        final att = _tempAttachment(
          id: 'att-warm',
          fileName: 'shot.png',
          bytes: _kOneByOnePng,
        );
        final h = await _pumpCoordinatorHost(
          tester,
          nodes: const [
            RoomNode(name: 'workstation-a', status: NodeStatus.offline),
          ],
          onOpenSftp: () async =>
              FakeSftpSession(home: '/home/dev', listMissingAsEmpty: true),
        );
        h.coordinator.start();
        await tester.pumpAndSettle();

        // Simulate warm resume silent refresh still in flight.
        final refreshGate = Completer<void>();
        h.roomClient.gate = refreshGate;
        h.roomClient.info = const RoomInfo(
          room: 'test-room',
          self: 'phone',
          nodes: [
            RoomNode(name: 'workstation-a', status: NodeStatus.online),
          ],
        );
        final refreshFuture = h.roomController.refreshSilently();

        // Incoming share opens immediately with stale offline node.
        h.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-warm-live',
            sharedText: 'Inspect screenshot',
            attachments: [att],
          ),
        );
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );
        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsOneWidget);
        expect(
          tester.widget<FilledButton>(find.byKey(shareToAgentSubmitKey)).onPressed,
          isNull,
        );
        expect(h.shareService.cleanedBatchIds, isEmpty);

        // Silent refresh completes bringing workstation-a online -> sheet updates live.
        refreshGate.complete();
        await tester.runAsync(() => refreshFuture);
        await tester.pump();

        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsNothing);
        expect(find.text('Upload & Start Claude Code'), findsOneWidget);
        expect(
          tester.widget<FilledButton>(find.byKey(shareToAgentSubmitKey)).onPressed,
          isNotNull,
        );
        expect(h.shareService.cleanedBatchIds, isEmpty);

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isEmpty,
        );
        expect(h.openedNodes, ['workstation-a']);
        expect(h.auxSession.newTabCalls.single.harness, 'claude');
        expect(
          h.auxSession.newTabCalls.single.prompt,
          'Inspect screenshot\n~/.cache/tunn.sh/uploads/2026-12-13/shot.png',
        );
        expect(h.shareService.cleanedBatchIds, ['batch-warm-live']);
      },
    );

    testWidgets(
      'cold start waits while RoomController is connecting with null room, then presents online nodes cleanly',
      (tester) async {
        final coldGate = Completer<void>();
        final h = await _pumpCoordinatorHost(
          tester,
          initRoom: false,
          initialRoomGate: coldGate,
          nodes: const [
            RoomNode(name: 'workstation-a', status: NodeStatus.online),
          ],
          pendingShare: BridgeSharePayload(
            batchId: 'batch-cold-wait',
            sharedText: 'Cold start prompt',
            attachments: const [],
          ),
        );

        // Start RoomController.init() so it moves from loading -> connecting with room == null.
        final initFuture = h.roomController.init();
        await _pumpUntil(
          tester,
          () => h.roomController.status == RoomStatus.connecting,
        );
        expect(h.roomController.room, isNull);

        h.coordinator.start();
        await tester.pump(const Duration(milliseconds: 100));
        await tester.pump(const Duration(milliseconds: 100));

        // Sheet does not flash "No online nodes available" while initial room fetch is in flight.
        expect(find.byKey(shareToAgentSheetKey), findsNothing);

        coldGate.complete();
        await tester.runAsync(() => initFuture);
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );

        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsNothing);
        expect(find.text('Start Claude Code'), findsOneWidget);
        expect(
          tester.widget<FilledButton>(find.byKey(shareToAgentSubmitKey)).onPressed,
          isNotNull,
        );

        await tester.tap(find.byKey(shareToAgentSubmitKey));
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isEmpty,
        );
        expect(h.openedNodes, ['workstation-a']);
        expect(h.shareService.cleanedBatchIds, ['batch-cold-wait']);
      },
    );

    testWidgets(
      'cold start room wait is bounded by roomLoadTimeout and still updates live when room finishes later',
      (tester) async {
        final coldGate = Completer<void>();
        final h = await _pumpCoordinatorHost(
          tester,
          initRoom: false,
          initialRoomGate: coldGate,
          roomLoadTimeout: const Duration(milliseconds: 80),
          nodes: const [
            RoomNode(name: 'workstation-a', status: NodeStatus.online),
          ],
          pendingShare: BridgeSharePayload(
            batchId: 'batch-cold-timeout',
            sharedText: 'Timed out cold wait',
            attachments: const [],
          ),
        );

        final initFuture = h.roomController.init();
        await _pumpUntil(
          tester,
          () => h.roomController.status == RoomStatus.connecting,
        );
        expect(h.roomController.room, isNull);

        h.coordinator.start();
        await tester.pump(const Duration(milliseconds: 120));
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );
        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsOneWidget);

        // Late room completion updates the already-open sheet live.
        coldGate.complete();
        await tester.runAsync(() => initFuture);
        await tester.pump();

        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsNothing);
        expect(find.text('Start Claude Code'), findsOneWidget);
      },
    );

    testWidgets(
      'coordinator.update rebinds live listeners while sheet is open and dispose guards nodesBuilder safely',
      (tester) async {
        final h = await _pumpCoordinatorHost(
          tester,
          nodes: const [
            RoomNode(name: 'workstation-a', status: NodeStatus.offline),
          ],
        );
        h.coordinator.start();
        await tester.pumpAndSettle();

        h.shareService.emitIncoming(
          BridgeSharePayload(
            batchId: 'batch-update-dispose',
            sharedText: 'Rebind controllers',
            attachments: const [],
          ),
        );
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );
        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsOneWidget);

        // Replace RoomController via update() while sheet is open.
        final replacementClient = FakeRoomClient(
          info: const RoomInfo(
            room: 'test-room',
            self: 'phone',
            nodes: [RoomNode(name: 'build-box', status: NodeStatus.online)],
          ),
        );
        final replacementRoom = RoomController(
          InMemoryRoomRepository(paired: true),
          replacementClient,
        );
        addTearDown(replacementRoom.dispose);
        await replacementRoom.init();

        h.coordinator.update(
          shareHandoffService: h.shareService,
          roomController: replacementRoom,
          workspaceController: h.workspace,
          sftpRepository: h.sftpRepository,
          themeController: h.themeController,
          clock: _fixedClock,
        );
        await tester.pump();

        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsNothing);
        expect(find.byKey(shareToAgentNodeKey('build-box')), findsOneWidget);

        // Disposing coordinator while modal sheet is open guards nodesBuilder even
        // if the modal rebuilds afterwards (e.g. viewInsets/MediaQuery change).
        h.coordinator.dispose();
        tester.view.viewInsets = const FakeViewPadding(bottom: 120);
        addTearDown(tester.view.resetViewInsets);
        await tester.pump();
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'stale-while-revalidate cold start opens immediately when cached room exists and updates live when fetch completes',
      (tester) async {
        final coldGate = Completer<void>();
        final h = await _pumpCoordinatorHost(
          tester,
          initRoom: false,
          initialRoomGate: coldGate,
          cachedRoom: const RoomInfo(
            room: 'test-room',
            self: 'phone',
            nodes: [
              RoomNode(name: 'workstation-a', status: NodeStatus.offline),
            ],
          ),
          nodes: const [
            RoomNode(name: 'workstation-a', status: NodeStatus.online),
          ],
          pendingShare: BridgeSharePayload(
            batchId: 'batch-swr',
            sharedText: 'Cached cold start',
            attachments: const [],
          ),
        );

        final initFuture = h.roomController.init();
        await _pumpUntil(
          tester,
          () =>
              h.roomController.status == RoomStatus.connecting &&
              h.roomController.room != null,
        );

        // Must open immediately without waiting for coldGate or roomLoadTimeout.
        h.coordinator.start();
        await _pumpUntil(
          tester,
          () => find.byKey(shareToAgentSheetKey).evaluate().isNotEmpty,
        );
        expect(coldGate.isCompleted, isFalse);
        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsOneWidget);

        // Live refresh brings workstation-a online.
        coldGate.complete();
        await tester.runAsync(() => initFuture);
        await tester.pump();

        expect(find.byKey(shareToAgentNoOnlineNodesKey), findsNothing);
        expect(find.text('Start Claude Code'), findsOneWidget);
      },
    );
  });
}
