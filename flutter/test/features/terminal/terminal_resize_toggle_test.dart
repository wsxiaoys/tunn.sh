import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_scroll_to_bottom_button.dart';
import 'package:vt/vt.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

import '../../support/test_doubles.dart';

class _NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}

class _ResizeTrackableSession extends TrackableTerminalSession
    implements SshSessionAux {
  final List<(int, int, int, int)> resizes = [];
  int focusCount = 0;
  int blurCount = 0;
  int releaseSizeCount = 0;
  TermState? nextState;

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {
    resizes.add((columns, rows, pixelWidth, pixelHeight));
  }

  @override
  Future<TermState?> fetchState() async => nextState;

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async => null;

  @override
  Future<void> focus() async {
    focusCount += 1;
  }

  @override
  Future<void> blur() async {
    blurCount += 1;
  }

  @override
  Future<void> releaseSize() async {
    releaseSizeCount += 1;
  }

  @override
  void resetCtrlBackoff() {}

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(stdout: '', stderr: '', exitCode: 0);

  @override
  Future<SftpSession> openSftp() => throw UnimplementedError();
}

class _RecordingTerminalRepository implements SshTerminalRepository {
  _RecordingTerminalRepository(this.session);

  final _ResizeTrackableSession session;
  final List<({int columns, int rows, bool keepSize})> connectSizes = [];

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize = false,
  }) async {
    connectSizes.add((columns: columns, rows: rows, keepSize: keepSize));
    return session;
  }
}

void main() {
  late WakelockPlusPlatformInterface prevWakelock;

  setUp(() {
    prevWakelock = WakelockPlusPlatformInterface.instance;
    WakelockPlusPlatformInterface.instance = _NoopWakelock();
  });

  tearDown(() {
    WakelockPlusPlatformInterface.instance = prevWakelock;
  });

  group('TerminalSessionController autoResize lock', () {
    test(
      'connects with 120-col pty-req and sends no narrow window-change when autoResize is false',
      () async {
        final wire = _ResizeTrackableSession();
        final repo = _RecordingTerminalRepository(wire);
        final controller = TerminalSessionController(
          host: buildHost('wide-node'),
          repository: repo,
          autoResize: false,
        );
        addTearDown(controller.dispose);

        expect(controller.autoResize, isFalse);
        expect(controller.lockedColumns, defaultLockedTerminalColumns);
        expect(controller.terminal.cols, defaultLockedTerminalColumns);

        await controller.connect();

        expect(repo.connectSizes, hasLength(1));
        expect(repo.connectSizes.single.columns, defaultLockedTerminalColumns);
        expect(repo.connectSizes.single.keepSize, isTrue);
        expect(wire.resizes, isEmpty);
      },
    );

    test(
      'applies remote TermState cols/rows in non-fit mode without SSH resize, sends release_size on Fit ON -> OFF, and re-focuses on OFF -> ON',
      () async {
        final wire = _ResizeTrackableSession()
          ..nextState = const TermState(muxer: 'hc', cols: 180, rows: 48);
        final repo = _RecordingTerminalRepository(wire);
        final controller = TerminalSessionController(
          host: buildHost('wide-node'),
          repository: repo,
          autoResize: false,
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await pumpEventQueue();

        // Remote geometry from TermState aligns local VT + lockedColumns with zero SSH resize.
        expect(repo.connectSizes.single.keepSize, isTrue);
        expect(controller.lockedColumns, 180);
        expect(controller.terminal.cols, 180);
        expect(controller.terminal.rows, 48);
        expect(wire.resizes, isEmpty);

        // Focus the session, record phone viewport, then toggle Fit OFF -> ON.
        controller.notifyFocus();
        await pumpEventQueue();
        final focusBefore = wire.focusCount;
        controller.handleViewportResize(45, 30, 780, 1200);
        controller.autoResize = true;
        await pumpEventQueue();

        expect(wire.resizes, [(45, 30, 780, 1200)]);
        expect(wire.focusCount, greaterThan(focusBefore));

        // Toggle Fit ON -> OFF: sends release_size and no SSH resize.
        wire.resizes.clear();
        controller.autoResize = false;
        await pumpEventQueue();
        expect(wire.releaseSizeCount, 1);
        expect(wire.resizes, isEmpty);
      },
    );

    test(
      'suppresses remote window-change across viewport resize, flush, forceResize, and app resume while autoResize is false',
      () async {
        final wire = _ResizeTrackableSession();
        final repo = _RecordingTerminalRepository(wire);
        final controller = TerminalSessionController(
          host: buildHost('wide-node'),
          repository: repo,
          autoResize: false,
        );
        addTearDown(controller.dispose);

        await controller.connect();
        expect(wire.resizes, isEmpty);

        controller.handleViewportResize(44, 28, 780, 1200);
        await Future<void>.delayed(const Duration(milliseconds: 300));
        expect(wire.resizes, isEmpty);
        expect(controller.terminal.cols, defaultLockedTerminalColumns);

        controller.forceResize();
        expect(wire.resizes, isEmpty);

        await controller.handleAppResumed();
        expect(wire.resizes, isEmpty);
      },
    );

    test(
      'toggling autoResize from false -> true immediately fits and syncs remote PTY to phone viewport',
      () async {
        final wire = _ResizeTrackableSession();
        final repo = _RecordingTerminalRepository(wire);
        final controller = TerminalSessionController(
          host: buildHost('wide-node'),
          repository: repo,
          autoResize: false,
        );
        addTearDown(controller.dispose);

        await controller.connect();
        // Record phone viewport while locked.
        controller.handleViewportResize(45, 30, 780, 1200);
        expect(wire.resizes, isEmpty);
        expect(controller.terminal.cols, defaultLockedTerminalColumns);

        // Toggle back ON: must resize locally and dispatch immediately (no 250ms wait).
        controller.autoResize = true;
        expect(controller.terminal.cols, 45);
        expect(controller.terminal.rows, 30);
        expect(wire.resizes, hasLength(1));
        expect(wire.resizes.single, (45, 30, 780, 1200));
      },
    );
  });

  group('TerminalPage header resize toggle & horizontal pan', () {
    Future<({
      ThemeController themeController,
      TerminalWorkspaceController workspace,
      TerminalSessionController session,
      _ResizeTrackableSession wire,
      _RecordingTerminalRepository repo,
      ScrollController verticalScrollController,
    })> pumpPhoneTerminal(
      WidgetTester tester, {
      bool initialAutoResize = false,
    }) async {
      final themeController = ThemeController(
        InMemoryThemePreferences(
          ThemePreferences(
            themeMode: ThemeMode.dark,
            palette: ThemeController(InMemoryThemePreferences()).palette,
            terminalAutoResize: initialAutoResize,
          ),
        ),
      );
      await themeController.load();
      final wire = _ResizeTrackableSession();
      final repo = _RecordingTerminalRepository(wire);
      final workspace = TerminalWorkspaceController(repo);
      workspace.setAutoResize(initialAutoResize);
      addTearDown(workspace.dispose);
      final session = workspace.open(buildHost('phone-node'));

      await tester.pumpWidget(
        MaterialApp(
          theme: ThemeData(platform: TargetPlatform.iOS),
          home: SizedBox(
            width: 390,
            height: 600,
            child: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));

      final verticalScrollController = tester
          .widget<VtTerminalView>(find.byType(VtTerminalView))
          .scrollController!;
      return (
        themeController: themeController,
        workspace: workspace,
        session: session,
        wire: wire,
        repo: repo,
        verticalScrollController: verticalScrollController,
      );
    }

    testWidgets(
      'defaults to locked width (inactive icon), enables horizontal pan, preserves scroll-to-bottom and input, and toggles Fit width ON (accent active) and back OFF',
      (tester) async {
        final env = await pumpPhoneTerminal(tester);
        final toggleFinder = find.byKey(
          const Key('terminal_header_resize_toggle'),
        );
        final palette = env.themeController.palette;
        final brightness = Theme.of(
          tester.element(toggleFinder),
        ).brightness;

        // Default is OFF (locked 120 cols, non-accent foreground icon,
        // horizontal SingleChildScrollView around VtTerminalView).
        expect(toggleFinder, findsOneWidget);
        expect(env.themeController.terminalAutoResize, isFalse);
        expect(env.session.autoResize, isFalse);
        expect(env.session.terminal.cols, defaultLockedTerminalColumns);
        expect(find.byTooltip('Fit width: OFF (pan)'), findsOneWidget);
        expect(
          tester
              .widget<IconButton>(
                find.descendant(
                  of: toggleFinder,
                  matching: find.byType(IconButton),
                ),
              )
              .color,
          palette.foregroundFor(brightness),
        );
        expect(env.wire.resizes, isEmpty);

        // VtTerminalView is wrapped in a horizontal SingleChildScrollView
        // wider than the 390px phone viewport.
        final horizontalScrollFinder = find.ancestor(
          of: find.byType(VtTerminalView),
          matching: find.byType(SingleChildScrollView),
        );
        expect(horizontalScrollFinder, findsOneWidget);
        final horizontalScrollView = tester.widget<SingleChildScrollView>(
          horizontalScrollFinder,
        );
        expect(horizontalScrollView.scrollDirection, Axis.horizontal);
        final horizontalController = horizontalScrollView.controller!;
        expect(horizontalController.position.maxScrollExtent, greaterThan(0));
        expect(
          tester.getSize(find.byType(VtTerminalView)).width,
          greaterThan(390),
        );

        // Horizontal drag pans smoothly.
        await tester.drag(horizontalScrollFinder, const Offset(-120, 0));
        await tester.pump();
        expect(horizontalController.offset, greaterThan(0));

        // Vertical scroll-to-bottom button still responds when wrapped in the
        // horizontal SingleChildScrollView.
        final buf = StringBuffer();
        for (var i = 0; i < 160; i++) {
          buf.write('wide line $i\r\n');
        }
        env.session.writeTerminal(buf.toString());
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 100));

        expect(
          env.verticalScrollController.position.maxScrollExtent,
          greaterThan(200),
        );
        env.verticalScrollController.jumpTo(0);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 100));
        expect(
          tester
              .widget<TerminalScrollToBottomButton>(
                find.byType(TerminalScrollToBottomButton),
              )
              .visible,
          isTrue,
        );

        // Input remains enabled while autoResize is OFF.
        await tester.enterText(find.byType(TextField), 'echo wide');
        await tester.pump();
        await tester.tap(find.byTooltip('Insert without Enter'));
        await tester.pump();
        expect(env.wire.sent.map(String.fromCharCodes), ['echo wide']);

        // Tap header toggle -> ON (Fit mobile active = accent color):
        // removes horizontal SingleChildScrollView and resizes remote PTY
        // immediately to fit the phone viewport.
        await tester.tap(toggleFinder);
        await tester.pump();

        expect(env.themeController.terminalAutoResize, isTrue);
        expect(env.session.autoResize, isTrue);
        expect(find.byTooltip('Fit width: ON'), findsOneWidget);
        expect(find.byType(SnackBar), findsNothing);
        expect(
          tester
              .widget<IconButton>(
                find.descendant(
                  of: toggleFinder,
                  matching: find.byType(IconButton),
                ),
              )
              .color,
          palette.accentFor(brightness),
        );
        expect(
          find.ancestor(
            of: find.byType(VtTerminalView),
            matching: find.byType(SingleChildScrollView),
          ),
          findsNothing,
        );
        final phoneCols = env.session.terminal.cols;
        expect(phoneCols, lessThan(defaultLockedTerminalColumns));
        expect(env.wire.resizes, isNotEmpty);
        expect(env.wire.resizes.last.$1, phoneCols);

        // Tap header toggle -> back OFF without sending another remote resize.
        env.wire.resizes.clear();
        await tester.tap(toggleFinder);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        expect(env.themeController.terminalAutoResize, isFalse);
        expect(env.session.autoResize, isFalse);
        expect(env.session.terminal.cols, defaultLockedTerminalColumns);
        expect(find.byTooltip('Fit width: OFF (pan)'), findsOneWidget);
        expect(find.byType(SnackBar), findsNothing);
        expect(env.wire.resizes, isEmpty);
      },
    );
  });
}
