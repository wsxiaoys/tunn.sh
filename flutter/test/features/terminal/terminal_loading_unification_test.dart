import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_folder_browser_view.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_reconnecting_notice.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_upload_sheet.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

import '../../support/test_doubles.dart';

class _NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}

class _ControllableAuxSession implements SshTerminalSession, SshSessionAux {
  _ControllableAuxSession({
    required this.state,
    this.route,
    this.holdTabActions = false,
    this.refuseTabActions = false,
    this.failFetchState = false,
    this.sftpSession,
    this.hangSftp = false,
  });

  TermState state;
  final ValueNotifier<TunnelRoute?>? route;
  bool holdTabActions;
  bool refuseTabActions;
  bool failFetchState;
  final SftpSession? sftpSession;
  bool hangSftp;

  final _stdout = StreamController<Uint8List>.broadcast();
  final _stderr = StreamController<Uint8List>.broadcast();
  final _done = Completer<void>();

  void triggerDrop() {
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  Stream<Uint8List> get stdout => _stdout.stream;

  @override
  Stream<Uint8List> get stderr => _stderr.stream;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => !_done.isCompleted;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => route;

  @override
  Future<void> send(List<int> data) async {}

  @override
  void resize(int columns, int rows, [int pixelWidth = 0, int pixelHeight = 0]) {}

  @override
  Future<void> close() async {
    if (!_done.isCompleted) _done.complete();
    await _stdout.close();
    await _stderr.close();
  }

  @override
  Future<TermState?> fetchState() async => failFetchState ? null : state;

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) {
    if (holdTabActions) {
      return Completer<TermState?>().future;
    }
    if (refuseTabActions) {
      return Future<TermState?>.value();
    }
    return Future<TermState?>.value(state);
  }

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  void resetCtrlBackoff() {}

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(exitCode: 0, stdout: '', stderr: '');

  @override
  Future<SftpSession> openSftp() {
    if (hangSftp) {
      return Completer<SftpSession>().future;
    }
    if (sftpSession != null) {
      return Future.value(sftpSession!);
    }
    return Future.value(_FakeSftpSession());
  }
}

class _FakeSftpSession implements SftpSession {
  _FakeSftpSession({this.listGate});

  final Completer<List<SftpEntry>>? listGate;
  final List<String> createdDirs = [];
  int listCalls = 0;

  @override
  Future<void> close() async {}

  @override
  Future<void> delete(SftpEntry entry) async {}

  @override
  Future<List<SftpEntry>> list(String path) {
    listCalls += 1;
    final gate = listGate;
    if (gate != null && !gate.isCompleted) {
      return gate.future;
    }
    return Future.value(const <SftpEntry>[]);
  }

  @override
  Future<void> makeDirectory(String path) async {
    createdDirs.add(path);
  }

  @override
  Future<Uint8List> read(
    String path, {
    void Function(int bytesRead, int? total)? onProgress,
  }) async => Uint8List(0);

  @override
  Future<void> rename(String from, String to) async {}

  @override
  Future<SftpEntry?> stat(String path) async => null;

  @override
  Future<String> resolve(String path) async => '/home/dev';

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) => Completer<void>().future;
}

class _FnTerminalRepo implements SshTerminalRepository {
  _FnTerminalRepo(this._fn);
  final Future<SshTerminalSession> Function(RoomTarget host) _fn;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
  }) => _fn(host);
}

class _HangingConnectSftpRepo implements SftpRepository {
  @override
  Future<SftpSession> connect(RoomTarget host) =>
      Completer<SftpSession>().future;
}

class _SlowWriteSftpSession extends _FakeSftpSession {
  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) {
    onProgress?.call((length * 0.5).round());
    return Completer<void>().future;
  }
}

class _SlowWriteSftpRepo implements SftpRepository {
  @override
  Future<SftpSession> connect(RoomTarget host) async => _SlowWriteSftpSession();
}

void main() {
  setUp(() {
    final prev = WakelockPlusPlatformInterface.instance;
    WakelockPlusPlatformInterface.instance = _NoopWakelock();
    addTearDown(() => WakelockPlusPlatformInterface.instance = prev);
  });

  group('Terminal loading unification', () {
    testWidgets(
      'merges linkReconnecting and isSwitchingTab into one spinner and dims route chip',
      (tester) async {
        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();

        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.relay,
            rtt: Duration(milliseconds: 368),
            link: TunnelLink.down,
          ),
        );
        addTearDown(route.dispose);
        final session = _ControllableAuxSession(
          route: route,
          holdTabActions: true,
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 't1', title: 'api-server', active: true),
              TerminalTab(id: 't2', title: 'dev@workstation-a: ~'),
            ],
          ),
        );
        final workspace = TerminalWorkspaceController(
          _FnTerminalRepo((_) async => session),
        );
        addTearDown(workspace.dispose);
        final ctrl = workspace.open(buildHost('workstation-a'));

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: theme,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 1600));

        // Before switching, only the reconnecting banner is shown and route
        // chip shows Reconnecting (not stale Relay · 368ms).
        expect(
          resolveTerminalOverlayState(ctrl),
          isA<TerminalOverlayReconnectingBanner>(),
        );
        expect(find.byType(TerminalReconnectingNotice), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
        expect(
          find.descendant(
            of: find.byType(TunnelRouteChip),
            matching: find.text('Reconnecting'),
          ),
          findsOneWidget,
        );
        expect(find.textContaining('368ms'), findsNothing);

        // Start a tab switch while link is down: banner yields to the merged
        // switching overlay so strictly 1 spinner is shown.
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
        expect(find.byType(TerminalReconnectingNotice), findsNothing);
        expect(find.byType(TerminalSwitchingOverlay), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
        expect(find.text('Reconnecting…'), findsOneWidget);
        expect(
          find.text('Will switch to dev@workstation-a: ~ once the link returns.'),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'keeps TerminalDisconnectedOverlay mounted across silent auto-reconnect dial',
      (tester) async {
        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();

        var attempts = 0;
        late TrackableTerminalSession first;
        final hangSecond = Completer<SshTerminalSession>();
        final workspace = TerminalWorkspaceController(
          _FnTerminalRepo((_) {
            attempts += 1;
            if (attempts == 1) {
              first = TrackableTerminalSession();
              return Future.value(first);
            }
            return hangSecond.future;
          }),
        );
        addTearDown(workspace.dispose);
        final ctrl = workspace.open(buildHost('workstation-a'));

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: theme,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        // Drop the live session via close() (completing session.done).
        unawaited(first.close());
        await tester.pump();
        await tester.pump();
        expect(find.byType(TerminalDisconnectedOverlay), findsOneWidget);

        // Advance past the 1s initial backoff and flush _closeSession()
        // microtasks so _reconnectSilently enters status == connecting while
        // dialing.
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
          isA<TerminalOverlayDisconnected>().having(
            (s) => s.isReconnecting,
            'isReconnecting',
            isTrue,
          ),
        );
        expect(find.byType(TerminalDisconnectedOverlay), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
      },
    );

    testWidgets(
      'suppresses background TerminalReconnectingNotice when Files sheet is open',
      (tester) async {
        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();

        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.relay,
            rtt: Duration(milliseconds: 368),
            link: TunnelLink.down,
          ),
        );
        addTearDown(route.dispose);
        final session = _ControllableAuxSession(
          route: route,
          hangSftp: true,
          state: const TermState(cwd: '/home/dev', muxer: 'herdr'),
        );
        final workspace = TerminalWorkspaceController(
          _FnTerminalRepo((_) async => session),
        );
        addTearDown(workspace.dispose);
        workspace.open(buildHost('workstation-a'));

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: theme,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 1600));

        expect(find.byType(TerminalReconnectingNotice), findsOneWidget);

        await tester.tap(find.byTooltip('Files'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        // Background banner yields to the modal sheet; only 1 spinner remains
        // and the sheet explains the link blocker.
        expect(find.byType(TerminalReconnectingNotice), findsNothing);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
        expect(find.text('Waiting for link to reconnect…'), findsOneWidget);
      },
    );

    testWidgets(
      'cold connect tab switch shows Connecting copy, clears on failure, and does not drop overlay early',
      (tester) async {
        final theme = ThemeController(InMemoryThemePreferences());
        await theme.load();

        final connectGate = Completer<SshTerminalSession>();
        final repo = _FnTerminalRepo((_) => connectGate.future);
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);
        final ctrl = workspace.open(buildHost('workstation-a'));
        ctrl.beginTabSwitch('t2', title: 'deploy-job');

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: theme,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        expect(find.text('Connecting to deploy-job…'), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);

        // Failing the connect clears _switchingTabId instead of leaving it latched.
        connectGate.completeError(Exception('unreachable'));
        await tester.pump();
        await tester.pump();
        expect(ctrl.status, TerminalConnectionStatus.failed);
        expect(ctrl.isSwitchingTab, isFalse);
      },
    );

    testWidgets(
      'AppShell does not prematurely expire tab-jump overlay while still connecting',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final connectGate = Completer<SshTerminalSession>();
        final repo = _FnTerminalRepo((_) => connectGate.future);
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'ab12',
              self: 'dev',
              nodes: [
                RoomNode(
                  name: 'workstation-a',
                  online: true,
                  agents: [
                    RoomAgent(
                      tab: 't2',
                      title: 'deploy-job',
                      status: AgentStatus(state: AgentState.working),
                    ),
                  ],
                ),
              ],
            ),
          ),
        );

        await tester.pumpWidget(
          MaterialApp(
            home: AppShell(
              roomController: roomController,
              terminalRepository: repo,
              workspaceController: workspace,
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
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await tester.pump();
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-a:t2')),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 100));

        // Even after >15s while initial SSH connect is still in flight, the
        // connecting overlay stays up instead of dropping onto raw text.
        await tester.pump(const Duration(seconds: 16));
        expect(find.text('Connecting to deploy-job…'), findsOneWidget);
        expect(find.byType(TerminalSwitchingOverlay), findsOneWidget);
      },
    );

    testWidgets(
      'TerminalTabSelectorSheet renders only one banner when degraded and actionError coexist',
      (tester) async {
        final session = _ControllableAuxSession(
          failFetchState: true,
          refuseTabActions: true,
          state: const TermState(muxer: 'herdr'),
        );
        final workspace = TerminalWorkspaceController(
          _FnTerminalRepo((_) async => session),
        );
        addTearDown(workspace.dispose);
        final ctrl = workspace.open(
          buildHost('workstation-a'),
          snapshotAgents: const [
            RoomAgent(
              tab: 't1',
              title: 'api-server',
              status: AgentStatus(state: AgentState.working),
            ),
            RoomAgent(
              tab: 't2',
              title: 'deploy-job',
              status: AgentStatus(state: AgentState.idle),
            ),
          ],
        );
        await ctrl.connect();
        await ctrl.selectTab('t2');

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalTabSelectorSheet(
                session: ctrl,
                palette: AppPalette.tunn,
                brightness: Brightness.dark,
              ),
            ),
          ),
        );
        await tester.pump();

        expect(find.byKey(terminalTabActionErrorKey), findsOneWidget);
        expect(find.byKey(terminalTabDegradedNoticeKey), findsNothing);
      },
    );

    testWidgets(
      'TerminalUploadSheet shows progress during connecting and only on the active file during serial upload',
      (tester) async {
        final connectingCtrl = TerminalUploadController(
          host: buildHost('workstation-a'),
          repository: _HangingConnectSftpRepo(),
        );
        addTearDown(connectingCtrl.dispose);
        connectingCtrl.prepare([
          SftpUploadFile(
            name: 'a.png',
            size: 1000,
            source: () => const Stream.empty(),
          ),
        ]);
        unawaited(connectingCtrl.uploadAll());

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalUploadSheet(
                controller: connectingCtrl,
                onInsert: (_) {},
              ),
            ),
          ),
        );
        await tester.pump();
        expect(
          find.byKey(const ValueKey('terminal-upload-connecting-progress')),
          findsOneWidget,
        );
        expect(find.byType(LinearProgressIndicator), findsOneWidget);

        // Multi-file serial upload: strictly 1 LinearProgressIndicator for the
        // active file; subsequent files show Queued.
        final uploadingCtrl = TerminalUploadController(
          host: buildHost('workstation-a'),
          repository: _SlowWriteSftpRepo(),
        );
        addTearDown(uploadingCtrl.dispose);
        uploadingCtrl.prepare([
          SftpUploadFile(
            name: 'first.png',
            size: 1000,
            source: () => const Stream.empty(),
          ),
          SftpUploadFile(
            name: 'second.png',
            size: 2000,
            source: () => const Stream.empty(),
          ),
          SftpUploadFile(
            name: 'zero.txt',
            size: 0,
            source: () => const Stream.empty(),
          ),
        ]);
        unawaited(uploadingCtrl.uploadAll());

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalUploadSheet(
                controller: uploadingCtrl,
                onInsert: (_) {},
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        expect(find.byType(LinearProgressIndicator), findsOneWidget);
        expect(find.text('Queued'), findsNWidgets(2));
      },
    );

    testWidgets(
      'TerminalFolderBrowserView disables New folder during initial load and steps cleanly into created folder',
      (tester) async {
        final listGate = Completer<List<SftpEntry>>();
        final fakeSftp = _FakeSftpSession(listGate: listGate);
        final session = _ControllableAuxSession(
          sftpSession: fakeSftp,
          state: const TermState(cwd: '/home/dev', muxer: 'herdr'),
        );
        final ctrl = TerminalSessionController(
          host: buildHost('workstation-a'),
          repository: _FnTerminalRepo((_) async => session),
          statePollInterval: const Duration(hours: 1),
          cpuWarmupDelay: const Duration(hours: 1),
        );
        addTearDown(ctrl.dispose);
        await ctrl.connect();

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: SizedBox(
                height: 500,
                child: TerminalFolderBrowserView(
                  session: ctrl,
                  palette: AppPalette.tunn,
                  brightness: Brightness.dark,
                  onBack: () {},
                  onSelect: (_) {},
                ),
              ),
            ),
          ),
        );
        await tester.pump();

        // While initial listing is in flight, New folder is disabled so two
        // spinners cannot overlap.
        final mkdirButton = tester.widget<IconButton>(
          find.byKey(terminalFolderBrowserMkdirKey),
        );
        expect(mkdirButton.onPressed, isNull);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);

        // Finish initial listing -> New folder becomes enabled; creating a
        // folder steps directly into the new empty folder without a second spinner.
        listGate.complete(const []);
        await tester.pump();
        await tester.pump();
        expect(find.byType(CircularProgressIndicator), findsNothing);

        await tester.tap(find.byKey(terminalFolderBrowserMkdirKey));
        await tester.pump();
        await tester.enterText(
          find.byKey(terminalFolderBrowserMkdirFieldKey),
          'workspace-new',
        );
        await tester.tap(find.byKey(terminalFolderBrowserMkdirConfirmKey));
        await tester.pump();
        await tester.pump();

        expect(fakeSftp.createdDirs, ['/home/dev/workspace-new']);
        expect(find.byType(CircularProgressIndicator), findsNothing);
        expect(find.textContaining('workspace-new'), findsWidgets);
      },
    );

    testWidgets(
      'TerminalFolderBrowserView surfaces Waiting for link to reconnect via TunnSurfaceOverlay',
      (tester) async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.relay,
            rtt: Duration(milliseconds: 300),
            link: TunnelLink.down,
          ),
        );
        addTearDown(route.dispose);
        final listGate = Completer<List<SftpEntry>>();
        final session = _ControllableAuxSession(
          route: route,
          sftpSession: _FakeSftpSession(listGate: listGate),
          state: const TermState(cwd: '/home/dev', muxer: 'herdr'),
        );
        final ctrl = TerminalSessionController(
          host: buildHost('workstation-a'),
          repository: _FnTerminalRepo((_) async => session),
          statePollInterval: const Duration(hours: 1),
          cpuWarmupDelay: const Duration(hours: 1),
        );
        addTearDown(ctrl.dispose);
        await ctrl.connect();

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: SizedBox(
                height: 500,
                child: TerminalFolderBrowserView(
                  session: ctrl,
                  palette: AppPalette.tunn,
                  brightness: Brightness.dark,
                  onBack: () {},
                  onSelect: (_) {},
                ),
              ),
            ),
          ),
        );
        await tester.pump(const Duration(milliseconds: 1600));

        expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
        expect(find.text('Waiting for link to reconnect…'), findsOneWidget);

        // Link recovers while still listing: causal label clears cleanly.
        route.value = const TunnelRoute(
          kind: TunnelRouteKind.relay,
          rtt: Duration(milliseconds: 300),
          link: TunnelLink.up,
        );
        await tester.pump();
        expect(find.text('Waiting for link to reconnect…'), findsNothing);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
      },
    );

    testWidgets(
      'TerminalFileViewer and TerminalDiffView use TunnSurfaceOverlay with linkReconnecting copy',
      (tester) async {
        final hangingSftp = _FakeSftpSession(
          listGate: Completer<List<SftpEntry>>(),
        );
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalFileViewer(
                sftp: _HangingReadSftpSession(hangingSftp),
                path: '/home/dev/README.md',
                name: 'README.md',
                subtitle: '~',
                palette: AppPalette.tunn,
                brightness: Brightness.dark,
                onBack: () {},
                onInsert: (_) {},
                linkReconnecting: true,
              ),
            ),
          ),
        );
        await tester.pump();

        expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
        expect(find.text('Waiting for link to reconnect…'), findsOneWidget);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalDiffView(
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
            ),
          ),
        );
        await tester.pump();

        expect(find.byKey(const ValueKey('terminal-diff-loading')), findsOneWidget);
        expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
        expect(find.text('Waiting for link to reconnect…'), findsOneWidget);
      },
    );
  });
}

class _HangingReadSftpSession extends _FakeSftpSession {
  _HangingReadSftpSession(this._inner);
  final _FakeSftpSession _inner;

  @override
  Future<List<SftpEntry>> list(String path) => _inner.list(path);

  @override
  Future<Uint8List> read(
    String path, {
    void Function(int bytesRead, int? total)? onProgress,
  }) => Completer<Uint8List>().future;
}
