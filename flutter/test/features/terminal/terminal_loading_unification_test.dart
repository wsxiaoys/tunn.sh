import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_folder_browser_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_upload_sheet.dart';
import '../../app/app_shell_test_support.dart';
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

const _kLinkWaitText = 'Waiting for link to reconnect…';

Finder _spinner() => find.byType(CircularProgressIndicator);
Finder _in(Finder of, Finder matching) => find.descendant(of: of, matching: matching);

ValueNotifier<TunnelRoute?> _downRoute({int rttMs = 368}) {
  final route = ValueNotifier<TunnelRoute?>(
    TunnelRoute(kind: TunnelRouteKind.relay, rtt: Duration(milliseconds: rttMs), link: TunnelLink.down),
  );
  addTearDown(route.dispose);
  return route;
}

RoomAgent _agent(String tab, String title, [AgentState state = AgentState.working]) =>
    RoomAgent(tab: tab, title: title, status: AgentStatus(state: state));

SftpUploadFile _emptyUpload(String name, int size) =>
    SftpUploadFile(name: name, size: size, source: () => const Stream.empty());

TerminalUploadController _startUpload(SftpRepository repo, List<SftpUploadFile> files) {
  final ctrl = TerminalUploadController(host: buildHost('workstation-a'), repository: repo)
    ..prepare(files);
  addTearDown(ctrl.dispose);
  unawaited(ctrl.uploadAll());
  return ctrl;
}

void _expectLinkSurfaceOverlay() {
  expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
  expect(_spinner(), findsOneWidget);
  expect(find.text(_kLinkWaitText), findsOneWidget);
}

Future<void> _pump2(WidgetTester tester) async {
  await tester.pump();
  await tester.pump();
}

Future<void> _pumpFolderBrowser(
  WidgetTester tester, {
  required FakeSftpSession sftp,
  ValueNotifier<TunnelRoute?>? route,
  Duration? pumpDuration,
}) async {
  final ctrl = await connectTerminalController(
    session: ControllableAuxSession(
      route: route,
      sftpSession: sftp,
      state: const TermState(cwd: '/home/dev', muxer: 'herdr'),
    ),
    pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
      Duration(hours: 1),
      cpuWarmupDelay: Duration(hours: 1),
    ),
    waitInitialPoll: false,
  );
  await pumpTerminalApp(
    tester,
    SizedBox(
      height: 500,
      child: TerminalFolderBrowserView(
        session: ctrl,
        palette: AppPalette.tunn,
        brightness: Brightness.dark,
        onBack: () {},
        onSelect: (_) {},
      ),
    ),
    pumpDuration: pumpDuration,
  );
}

void main() {
  setUp(() => addTearDown(installNoopWakelock()));

  group('Terminal loading unification', () {
    testWidgets(
      'merges linkReconnecting and isSwitchingTab into one spinner and dims route chip',
      (tester) async {
        final ctrl = (await pumpTerminalPage(
          tester,
          session: ControllableAuxSession(
            route: _downRoute(),
            holdTabActions: true,
            state: const TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [
                TerminalTab(id: 't1', title: 'api-server', active: true),
                TerminalTab(id: 't2', title: 'dev@workstation-a: ~'),
              ],
            ),
          ),
          settleDuration: const Duration(milliseconds: 1600),
        )).controller;

        // Before switching: route chip shows Resuming (not stale Relay · 368ms).
        expect(resolveTerminalOverlayState(ctrl), isA<TerminalOverlayLive>());
        expect(_in(find.byType(TunnelRouteChip), find.text('Resuming')), findsOneWidget);
        expect(_in(find.byType(TunnelRouteChip), _spinner()), findsNothing);
        expect(find.textContaining('368ms'), findsNothing);

        // Tab switch while link is down -> switching overlay with linkReconnecting copy.
        unawaited(ctrl.selectTab('t2'));
        await tester.pump();

        expect(
          resolveTerminalOverlayState(ctrl),
          isA<TerminalOverlaySwitching>().having(
            (s) => s.blocker,
            'blocker',
            TerminalSwitchBlocker.linkReconnecting,
          ),
        );
        expect(find.byType(TerminalSwitchingOverlay), findsOneWidget);
        expect(_in(find.byType(TerminalSwitchingOverlay), _spinner()), findsOneWidget);
        expect(find.text('Reconnecting…'), findsOneWidget);
        expect(find.text('Will switch to dev@workstation-a: ~ once the link returns.'), findsOneWidget);
      },
    );

    testWidgets(
      'keeps TerminalDisconnectedOverlay mounted across silent auto-reconnect dial',
      (tester) async {
        var attempts = 0;
        late FakeTerminalSession first;
        final hangSecond = Completer<SshTerminalSession>();
        final ctrl = (await pumpTerminalPage(
          tester,
          repository: FakeTerminalRepository.callback((_, _, _) {
            attempts += 1;
            return attempts == 1 ? Future.value(first = FakeTerminalSession()) : hangSecond.future;
          }),
          settleDuration: const Duration(milliseconds: 50),
        )).controller;

        first.triggerStreamError('connection reset');
        await _pump2(tester);
        expect(find.byType(TerminalDisconnectedOverlay), findsOneWidget);

        // Advance past 1s initial backoff and flush _closeSession() microtasks.
        await tester.pump(const Duration(milliseconds: 1100));
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));
        for (var i = 0; i < 10; i++) {
          await tester.pump();
        }
        expect(attempts, 2);
        expect(ctrl.status, TerminalConnectionStatus.connecting);
        expect(ctrl.isReconnecting, isTrue);
        expect(
          resolveTerminalOverlayState(ctrl),
          isA<TerminalOverlayDisconnected>().having((s) => s.isReconnecting, 'isReconnecting', isTrue),
        );
        expect(find.byType(TerminalDisconnectedOverlay), findsOneWidget);
        expect(_spinner(), findsOneWidget);
      },
    );

    testWidgets('Files sheet explains the link blocker when link is down', (tester) async {
      await pumpTerminalPage(
        tester,
        session: ControllableAuxSession(
          route: _downRoute(),
          hangSftp: true,
          state: const TermState(cwd: '/home/dev', muxer: 'herdr'),
        ),
        settleDuration: const Duration(milliseconds: 1600),
      );
      await tester.tap(find.byTooltip('Files'));
      await pumpTransition(tester, duration: const Duration(milliseconds: 300));
      expect(find.text(_kLinkWaitText), findsOneWidget);
    });

    testWidgets(
      'cold connect tab switch shows Connecting copy, clears on failure, and does not drop overlay early',
      (tester) async {
        final connectGate = Completer<SshTerminalSession>();
        final ctrl = (await pumpTerminalPage(
          tester,
          repository: FakeTerminalRepository.callback((_, _, _) => connectGate.future),
          beforePump: (w) => w.activeSession!.beginTabSwitch('t2', title: 'deploy-job'),
          settleDuration: const Duration(milliseconds: 50),
        )).controller;

        expect(find.text('Connecting to deploy-job…'), findsOneWidget);
        expect(_spinner(), findsOneWidget);

        connectGate.completeError(Exception('unreachable'));
        await _pump2(tester);
        expect(ctrl.status, TerminalConnectionStatus.failed);
        expect(ctrl.isSwitchingTab, isFalse);
      },
    );

    testWidgets(
      'AppShell does not prematurely expire tab-jump overlay while still connecting',
      (tester) async {
        setTestViewport(tester, const Size(800, 1400));
        final connectGate = Completer<SshTerminalSession>();
        final repo = FakeTerminalRepository.callback((_, _, _) => connectGate.future);
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: RoomInfo(
              room: 'ab12',
              self: 'dev',
              nodes: [
                RoomNode(name: 'workstation-a', status: NodeStatus.online, agents: [_agent('t2', 'deploy-job')]),
              ],
            ),
          ),
        );

        await mountAppShell(
          tester,
          roomController: roomController,
          terminalRepository: repo,
          workspaceController: workspace,
          frames: 10,
        );
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await _pump2(tester);
        await tester.tap(find.byKey(const ValueKey('room-agent-row:workstation-a:t2')));
        await pumpTransition(tester, duration: const Duration(milliseconds: 100));

        await tester.pump(const Duration(seconds: 16));
        expect(find.text('Connecting to deploy-job…'), findsOneWidget);
        expect(find.byType(TerminalSwitchingOverlay), findsOneWidget);
      },
    );

    testWidgets(
      'TerminalTabSelectorSheet renders actionError banner without a degraded notice or Reconnect button',
      (tester) async {
        final ctrl = await connectTerminalController(
          session: ControllableAuxSession(
            failFetchState: true,
            refuseTabActions: true,
            state: const TermState(muxer: 'herdr'),
          ),
          snapshotAgents: [_agent('t1', 'api-server'), _agent('t2', 'deploy-job', AgentState.idle)],
          waitInitialPoll: false,
        );
        await ctrl.selectTab('t2');

        await pumpTerminalApp(
          tester,
          TerminalTabSelectorSheet(session: ctrl, palette: AppPalette.tunn, brightness: Brightness.dark),
        );
        expect(find.byKey(terminalTabActionErrorKey), findsOneWidget);
        expect(find.text('Reconnect'), findsNothing);
      },
    );

    testWidgets(
      'TerminalUploadSheet shows progress during connecting and only on the active file during serial upload',
      (tester) async {
        final connectingCtrl = _startUpload(FakeSftpRepository.pending(), [_emptyUpload('a.png', 1000)]);
        await pumpTerminalApp(tester, TerminalUploadSheet(controller: connectingCtrl, onInsert: (_) {}));
        expect(find.byKey(const ValueKey('terminal-upload-connecting-progress')), findsOneWidget);
        expect(find.byType(LinearProgressIndicator), findsOneWidget);

        final uploadingCtrl = _startUpload(
          FakeSftpRepository.callback(
            (_) => FakeSftpSession(
              home: '/home/dev',
              hangWrite: true,
              hangWriteProgressFraction: 0.5,
              listMissingAsEmpty: true,
            ),
          ),
          [_emptyUpload('first.png', 1000), _emptyUpload('second.png', 2000), _emptyUpload('zero.txt', 0)],
        );
        await pumpTerminalApp(
          tester,
          TerminalUploadSheet(controller: uploadingCtrl, onInsert: (_) {}),
          pumpDuration: const Duration(milliseconds: 50),
        );
        expect(find.byType(LinearProgressIndicator), findsOneWidget);
        expect(find.text('Queued'), findsNWidgets(2));
      },
    );

    testWidgets(
      'TerminalFolderBrowserView disables New folder during initial load and steps cleanly into created folder',
      (tester) async {
        final listGate = Completer<List<SftpEntry>>();
        final fakeSftp = FakeSftpSession(home: '/home/dev', listGate: listGate, listMissingAsEmpty: true);
        await _pumpFolderBrowser(tester, sftp: fakeSftp);

        expect(tester.widget<IconButton>(find.byKey(terminalFolderBrowserMkdirKey)).onPressed, isNull);
        expect(_spinner(), findsOneWidget);

        listGate.complete(const []);
        await _pump2(tester);
        expect(_spinner(), findsNothing);

        await tester.tap(find.byKey(terminalFolderBrowserMkdirKey));
        await tester.pump();
        await tester.enterText(find.byKey(terminalFolderBrowserMkdirFieldKey), 'workspace-new');
        await tester.tap(find.byKey(terminalFolderBrowserMkdirConfirmKey));
        await _pump2(tester);

        expect(fakeSftp.madeDirectories, ['/home/dev/workspace-new']);
        expect(_spinner(), findsNothing);
        expect(find.textContaining('workspace-new'), findsWidgets);
      },
    );

    testWidgets(
      'TerminalFolderBrowserView surfaces Waiting for link to reconnect via TunnSurfaceOverlay',
      (tester) async {
        final route = _downRoute(rttMs: 300);
        await _pumpFolderBrowser(
          tester,
          route: route,
          sftp: FakeSftpSession(
            home: '/home/dev',
            listGate: Completer<List<SftpEntry>>(),
            listMissingAsEmpty: true,
          ),
          pumpDuration: const Duration(milliseconds: 1600),
        );
        _expectLinkSurfaceOverlay();

        route.value = const TunnelRoute(
          kind: TunnelRouteKind.relay,
          rtt: Duration(milliseconds: 300),
          link: TunnelLink.up,
        );
        await tester.pump();
        expect(find.text(_kLinkWaitText), findsNothing);
        expect(_spinner(), findsOneWidget);
      },
    );

    testWidgets(
      'TerminalFileViewer and TerminalDiffView use TunnSurfaceOverlay with linkReconnecting copy',
      (tester) async {
        await pumpTerminalApp(
          tester,
          TerminalFileViewer(
            sftp: FakeSftpSession(
              home: '/home/dev',
              listGate: Completer<List<SftpEntry>>(),
              hangRead: true,
              listMissingAsEmpty: true,
            ),
            file: const TerminalFileViewerTarget(path: '/home/dev/README.md', name: 'README.md', subtitle: '~'),
            palette: AppPalette.tunn,
            brightness: Brightness.dark,
            actions: TerminalFileViewerActions(onBack: () {}, onInsert: (_) {}),
            linkReconnecting: true,
          ),
        );
        _expectLinkSurfaceOverlay();

        await pumpTerminalApp(
          tester,
          TerminalDiffView(
            path: '/home/dev/main.dart',
            name: 'main.dart',
            subtitle: '~',
            text: null,
            palette: AppPalette.tunn,
            brightness: Brightness.dark,
            onBack: () {},
            onInsert: (_) {},
            linkReconnecting: true,
          ),
        );
        expect(find.byKey(const ValueKey('terminal-diff-loading')), findsOneWidget);
        _expectLinkSurfaceOverlay();
      },
    );
  });
}
