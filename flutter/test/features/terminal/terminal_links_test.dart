import 'dart:async';
import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/tunn_ssh_exception.dart';
import 'package:tunn_app/core/platform/external_url_opener.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_file_path_resolver.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tap_action_handler.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_url_sheet.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

/// Taps on OSC 8 hyperlinks driven through the real gesture path
/// (`TerminalView` → `TerminalGestureHandler`), with the app's default
/// `terminalMouseInput: true` so a tap is eligible to be forwarded to the pane.

void main() {
  group('file link tap', () {
    String osc8(String uri, String label) =>
        '\x1b]8;;$uri\x1b\\$label\x1b]8;;\x1b\\';

    const enableMouseReporting = '\x1b[?1000h\x1b[?1006h';

    Future<
      ({
        TerminalWorkspaceController workspace,
        TerminalSessionController controller,
        ControllableAuxSession wire,
      })
    >
    pumpPage(
      WidgetTester tester, {
      required FakeSftpSession sftp,
      required String output,
      String? cwd = '/home/dev/project',
      Size? surfaceSize,
    }) async {
      if (surfaceSize != null) {
        tester.view.physicalSize = surfaceSize;
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.resetPhysicalSize);
        addTearDown(tester.view.resetDevicePixelRatio);
      }
      final wire = ControllableAuxSession(
        sftpSession: sftp,
        state: cwd == null
            ? null
            : TermState(
                cwd: cwd,
                muxer: 'herdr',
                tabs: [
                  TerminalTab(id: '1', title: 'shell', cwd: cwd, active: true),
                ],
              ),
        refuseTabActions: true,
      );
      final (:workspace, :controller, themeController: _) =
          await pumpTerminalPage(tester, session: wire);
      controller.writeTerminal(output);
      await tester.pump();
      return (workspace: workspace, controller: controller, wire: wire);
    }

    Future<void> tapCell(
      WidgetTester tester,
      VtCellOffset cell, {
      bool settle = true,
    }) async {
      final viewFinder = find.byType(VtTerminalView);
      final viewState = tester.state<VtTerminalViewState>(viewFinder);
      final cellSize = viewState.cellSize;
      final viewBox = tester.renderObject<RenderBox>(viewFinder);
      final padding =
          tester.widget<VtTerminalView>(viewFinder).padding ?? EdgeInsets.zero;
      final local = Offset(
        padding.left + cell.x * cellSize.width + cellSize.width / 2,
        padding.top + cell.y * cellSize.height + cellSize.height / 2,
      );
      await tester.tapAt(viewBox.localToGlobal(local));
      // Wait for VtTerminalView's double-tap disambiguation timer to fire onTapUp.
      await tester.pump(const Duration(milliseconds: 350));
      if (settle) {
        await pumpTransition(tester);
      } else {
        await tester.pump();
      }
    }

    testWidgets(
      'OSC 8 file:// opens sheet immediately while stat is pending, then enables Open',
      (tester) async {
        final statCompleter = Completer<SftpEntry?>();
        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev': [sftpDir('/home/dev/docs', 'docs')],
            '/home/dev/docs': [
              sftpFile('/home/dev/docs/guide.md', 'guide.md'),
              sftpFile('/home/dev/docs/notes.txt', 'notes.txt'),
            ],
          },
          files: {
            '/home/dev/docs/guide.md': Uint8List.fromList(
              utf8.encode('# Hello Guide\n\nBody text'),
            ),
          },
          onStat: (path) => statCompleter.future,
        );
        await pumpPage(
          tester,
          sftp: sftp,
          output:
              '${osc8('file://workstation-a/home/dev/docs/guide.md#L12-L20', 'guide.md')}\r\n',
        );

        await tapCell(tester, const VtCellOffset(2, 0), settle: false);
        // Let the bottom-sheet transition finish while stat is still pending.
        await tester.pump(const Duration(milliseconds: 350));

        expect(find.text('guide.md'), findsOneWidget);
        expect(find.text('/home/dev/docs/guide.md:12'), findsOneWidget);
        expect(find.text('Copy'), findsOneWidget);
        expect(find.text('Checking…'), findsOneWidget);
        expect(find.text('Open'), findsNothing);

        statCompleter.complete(sftpFile('/home/dev/docs/guide.md', 'guide.md'));
        await pumpTransition(tester);
        await tester.pump(const Duration(seconds: 1));

        expect(find.text('Checking…'), findsNothing);
        expect(find.text('Copy'), findsOneWidget);
        expect(find.text('Folder'), findsOneWidget);
        expect(find.text('Open'), findsOneWidget);

        await tester.tap(find.text('Open'));
        await pumpTransition(tester);

        expect(find.byType(TerminalFilesPanel), findsNothing);
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.text('Hello Guide'), findsOneWidget);
      },
    );

    testWidgets('Copy copies the absolute path and toasts Path copied', (
      tester,
    ) async {
      String? copiedText;
      tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
        SystemChannels.platform,
        (call) async {
          if (call.method == 'Clipboard.setData') {
            copiedText = (call.arguments as Map)['text'] as String?;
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

      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          '/home/dev/docs': [sftpFile('/home/dev/docs/notes.txt', 'notes.txt')],
        },
      );
      await pumpPage(tester, sftp: sftp, output: 'see ~/docs/notes.txt\r\n');

      await tapCell(tester, const VtCellOffset(8, 0));
      expect(find.text('~/docs/notes.txt'), findsOneWidget);

      await tester.tap(find.text('Copy'));
      await pumpTransition(tester);

      expect(copiedText, '/home/dev/docs/notes.txt');
      expect(find.text('Path copied'), findsOneWidget);
    });

    testWidgets(
      'tapping Windows absolute and relative backslash file links opens file viewer against native Windows cwd',
      (tester) async {
        final sftp = FakeSftpSession(
          home: '/C:/Users/Alice',
          tree: {
            '/C:/dir': [sftpFile('/C:/dir/file.go', 'file.go')],
            '/C:/Users/Alice/proj/src': [
              sftpFile('/C:/Users/Alice/proj/src/main.go', 'main.go'),
            ],
          },
          files: {
            '/C:/dir/file.go': Uint8List.fromList(utf8.encode('package dir\n')),
            '/C:/Users/Alice/proj/src/main.go': Uint8List.fromList(
              utf8.encode('package main\n'),
            ),
          },
        );
        await pumpPage(
          tester,
          sftp: sftp,
          cwd: r'C:\Users\Alice\proj',
          output: 'err C:\\dir\\file.go:12:4\r\nrel src\\main.go:5\r\n',
        );

        await tapCell(tester, const VtCellOffset(8, 0));
        expect(find.text('file.go'), findsOneWidget);
        expect(find.text('Open'), findsOneWidget);
        await tester.tap(find.text('Open'));
        await pumpTransition(tester);
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('package dir'), findsOneWidget);

        await tester.tap(find.byTooltip('Back'));
        await pumpTransition(tester);

        await tapCell(tester, const VtCellOffset(8, 1));
        expect(find.text('main.go'), findsOneWidget);
        expect(find.text('Open'), findsOneWidget);
      },
    );

    testWidgets(
      'Folder action on a file opens Files panel in its parent directory',
      (tester) async {
        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev/project': [sftpDir('/home/dev/project/src', 'src')],
            '/home/dev/project/src': [
              sftpFile('/home/dev/project/src/app.dart', 'app.dart'),
              sftpFile('/home/dev/project/src/util.dart', 'util.dart'),
            ],
          },
        );
        await pumpPage(tester, sftp: sftp, output: 'edit src/app.dart:42\r\n');

        await tapCell(tester, const VtCellOffset(8, 0));
        expect(find.text('app.dart'), findsOneWidget);
        expect(find.text('Folder'), findsOneWidget);

        await tester.tap(find.text('Folder'));
        await pumpTransition(tester);

        expect(find.byType(TerminalFilesPanel), findsOneWidget);
        expect(find.byType(TerminalFileViewer), findsNothing);
        expect(find.text('/home/dev/project/src'), findsOneWidget);
        expect(find.text('util.dart'), findsOneWidget);
      },
    );

    testWidgets('tapping an existing directory offers Copy and Open folder', (
      tester,
    ) async {
      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          '/home/dev/project': [sftpDir('/home/dev/project/docs', 'docs')],
          '/home/dev/project/docs': [
            sftpFile('/home/dev/project/docs/spec.md', 'spec.md'),
          ],
        },
      );
      await pumpPage(
        tester,
        sftp: sftp,
        output: 'dir /home/dev/project/docs\r\n',
      );

      await tapCell(tester, const VtCellOffset(10, 0));

      expect(find.text('docs'), findsOneWidget);
      expect(find.text('Copy'), findsOneWidget);
      expect(find.text('Open folder'), findsOneWidget);
      expect(find.text('Folder'), findsNothing);
      expect(find.text('Open'), findsNothing);

      await tester.tap(find.text('Open folder'));
      await pumpTransition(tester);

      expect(find.byType(TerminalFilesPanel), findsOneWidget);
      expect(find.text('/home/dev/project/docs'), findsOneWidget);
      expect(find.text('spec.md'), findsOneWidget);
    });

    testWidgets(
      'missing OSC 8 file shows inline File not found on node while plain-text miss is silent',
      (tester) async {
        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {'/home/dev': []},
        );
        await pumpPage(
          tester,
          sftp: sftp,
          output:
              '${osc8('file:///tmp/missing.txt', 'missing')}\r\n'
              'plain /tmp/also-missing.txt\r\n',
        );

        // Plain-text miss: silent.
        await tapCell(tester, const VtCellOffset(10, 1));
        expect(find.text('File not found on node'), findsNothing);
        expect(find.text('Open'), findsNothing);

        // OSC 8 miss: sheet opens with inline status and enabled Copy.
        await tapCell(tester, const VtCellOffset(2, 0));
        expect(find.text('missing.txt'), findsOneWidget);
        expect(find.text('File not found on node'), findsOneWidget);
        expect(find.text('Copy'), findsOneWidget);
        expect(find.text('Unavailable'), findsOneWidget);
        expect(find.text('Open'), findsNothing);
      },
    );

    testWidgets(
      'stat error on OSC 8 file shows inline Could not inspect file',
      (tester) async {
        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {},
          onStat: (_) async => throw StateError('transport closed'),
        );
        await pumpPage(
          tester,
          sftp: sftp,
          output: '${osc8('file:///tmp/a.txt', 'a.txt')}\r\n',
        );

        await tapCell(tester, const VtCellOffset(1, 0));
        expect(find.text('Could not inspect file'), findsOneWidget);
        expect(find.text('Copy'), findsOneWidget);
        expect(find.text('Unavailable'), findsOneWidget);
      },
    );

    testWidgets(
      'dead shared SFTP after SSH resume self-heals on OSC 8 file:// tap and resolves TerminalFileSheet to Open',
      (tester) async {
        const targetPath = '/home/dev/fct/tasks/582-demo/brief.md';
        var sftp1Dead = false;
        final sftp1 = FakeSftpSession(
          home: '/home/dev',
          tree: const {'/home/dev': []},
          onStat: (path) async {
            if (sftp1Dead) {
              throw const TunnSshException(
                code: 'session_closed',
                message: 'sftp channel aborted after 30s detach',
              );
            }
            return null;
          },
        );
        final sftp2 = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev/fct/tasks/582-demo': [sftpFile(targetPath, 'brief.md')],
          },
          files: {
            targetPath: Uint8List.fromList(
              utf8.encode('# Healed Brief\n\nRecovered cleanly.'),
            ),
          },
        );

        var openCount = 0;
        final wire = ControllableAuxSession(
          onOpenSftp: () async {
            openCount += 1;
            return openCount == 1 ? sftp1 : sftp2;
          },
          state: const TermState(
            cwd: '/home/dev/project',
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: '1',
                title: 'shell',
                cwd: '/home/dev/project',
                active: true,
              ),
            ],
          ),
          refuseTabActions: true,
        );
        final (:workspace, :controller, themeController: _) =
            await pumpTerminalPage(tester, session: wire);

        // Warm filesCache so peekHome == '/home/dev' and _sftp caches sftp1.
        expect(await controller.filesCache.resolveHome(), '/home/dev');
        expect(controller.filesCache.peekHome, '/home/dev');
        expect(openCount, 1);

        // Simulate >30s backgrounding: SSH stays connected, SFTP channel dies.
        sftp1Dead = true;
        controller.writeTerminal(
          '${osc8('file://$targetPath', 'brief.md')}\r\n',
        );
        await tester.pump();

        await tapCell(tester, const VtCellOffset(2, 0));

        // Sheet heals SFTP transparently and shows Open (not Could not inspect file).
        expect(find.text('Could not inspect file'), findsNothing);
        expect(find.text('Unavailable'), findsNothing);
        expect(find.text('brief.md'), findsOneWidget);
        expect(find.text('~/fct/tasks/582-demo/brief.md'), findsOneWidget);
        expect(find.text('Open'), findsOneWidget);
        expect(openCount, 2);
        expect(sftp1.closeCount, 1);

        // Tapping Open loads the file via the healed shared SFTP session.
        await tester.tap(find.text('Open'));
        await pumpTransition(tester);
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.text('Healed Brief'), findsOneWidget);
        expect(workspace.sessions, isNotEmpty);
      },
    );

    testWidgets(
      'TerminalFileSheet handles an unwrapped rejecting resolution future cleanly',
      (tester) async {
        final completer = Completer<TerminalFileResolutionOutcome>();
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalFileSheet(
                initialTarget: const TerminalFilePathTarget(
                  rawPath: '/tmp/fail.txt',
                  fromOsc8: true,
                ),
                initialPath: '/tmp/fail.txt',
                initialDisplayPath: '/tmp/fail.txt',
                resolution: completer.future,
              ),
            ),
          ),
        );
        expect(find.text('Checking…'), findsOneWidget);

        completer.completeError(
          const TunnSshException(code: 'timeout', message: 'timed out'),
        );
        await tester.pump();

        expect(find.text('Could not inspect file'), findsOneWidget);
        expect(find.text('Unavailable'), findsOneWidget);
        expect(find.text('Copy'), findsOneWidget);
      },
    );

    testWidgets(
      'disconnected tap on OSC 8 toasts Not connected while plain text is silent',
      (tester) async {
        final themeController = ThemeController(InMemoryThemePreferences());
        await themeController.load();
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.pending(),
        );
        addTearDown(workspace.dispose);
        final controller = workspace.open(
          buildHost('workstation-a').copyWith(name: 'workstation-a'),
        );

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        final oscRow = controller.terminal.cursorY;
        controller.writeTerminal(
          '${osc8('file:///tmp/a.txt', 'osc')}\r\n'
          '/tmp/a.txt\r\n',
        );
        await tester.pump();
        expect(controller.isConnected, isFalse);

        final toastFinder = find.descendant(
          of: find.byType(SnackBar),
          matching: find.text('Not connected'),
        );

        // Plain-text tap while not connected: silent (no toast, no sheet).
        await tapCell(tester, VtCellOffset(2, oscRow + 1));
        expect(toastFinder, findsNothing);
        expect(find.text('Open'), findsNothing);

        // OSC 8 tap while not connected: toasts Not connected.
        await tapCell(tester, VtCellOffset(1, oscRow));
        expect(toastFinder, findsOneWidget);
        expect(find.text('Open'), findsNothing);
      },
    );

    testWidgets('stale in-flight stat is discarded when user taps elsewhere', (
      tester,
    ) async {
      final statCompleter = Completer<SftpEntry?>();
      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          '/tmp': [sftpFile('/tmp/slow.txt', 'slow.txt')],
        },
        onStat: (_) => statCompleter.future,
      );
      await pumpPage(tester, sftp: sftp, output: '/tmp/slow.txt plain\r\n');

      // Tap the path (starts slow stat).
      await tapCell(tester, const VtCellOffset(4, 0), settle: false);
      // Tap plain text before stat finishes -> increments tap generation.
      await tapCell(tester, const VtCellOffset(16, 0), settle: false);

      statCompleter.complete(sftpFile('/tmp/slow.txt', 'slow.txt'));
      await pumpTransition(tester);
      await tester.pump(const Duration(seconds: 1));

      expect(find.text('slow.txt'), findsNothing);
      expect(find.text('Open'), findsNothing);
    });

    testWidgets(
      'delayed stat does not stack confirmation sheet over an open Files panel',
      (tester) async {
        final statCompleter = Completer<SftpEntry?>();
        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev': [sftpDir('/home/dev/project', 'project')],
            '/home/dev/project': [
              sftpFile('/home/dev/project/README.md', 'README.md'),
            ],
            '/tmp': [sftpFile('/tmp/slow.txt', 'slow.txt')],
          },
          onStat: (_) => statCompleter.future,
        );
        await pumpPage(tester, sftp: sftp, output: '/tmp/slow.txt\r\n');

        // Start slow plain-text stat.
        await tapCell(tester, const VtCellOffset(4, 0), settle: false);

        // Open the Files panel before stat completes.
        await tester.tap(find.byTooltip('Files'));
        await pumpTransition(tester);
        expect(find.byType(TerminalFilesPanel), findsOneWidget);

        // Complete the stale stat while the Files panel is open.
        statCompleter.complete(sftpFile('/tmp/slow.txt', 'slow.txt'));
        await pumpTransition(tester);
        await tester.pump(const Duration(seconds: 1));

        // Confirmation sheet must NOT stack on top of the Files panel.
        expect(find.text('slow.txt'), findsNothing);
        expect(find.byType(TerminalFilesPanel), findsOneWidget);
      },
    );

    testWidgets(
      'with mouse reporting enabled, OSC 8 file:// is reserved while plain-text slash tokens still forward clicks',
      (tester) async {
        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/tmp': [sftpFile('/tmp/a.txt', 'a.txt')],
          },
        );
        final result = await pumpPage(
          tester,
          sftp: sftp,
          output:
              '$enableMouseReporting${osc8('file:///tmp/a.txt', 'file')} /help y/n\r\n',
        );

        List<String> mouseReports() => result.wire.sent
            .map(utf8.decode)
            .where((data) => data.contains('\x1b[<'))
            .toList();

        // Tap OSC 8 file link: reserved (no mouse click forwarded).
        await tapCell(tester, const VtCellOffset(1, 0));
        expect(mouseReports(), isEmpty);
        expect(find.text('a.txt'), findsOneWidget);

        // Dismiss sheet.
        await tester.tapAt(const Offset(10, 10));
        await pumpTransition(tester);

        // Tap plain-text slash command `/help`: NOT reserved (mouse click forwarded).
        await tapCell(tester, const VtCellOffset(6, 0));
        expect(mouseReports(), isNotEmpty);

        // Tap plain-text `y/n`: NOT reserved (mouse click forwarded).
        final countAfterHelp = mouseReports().length;
        await tapCell(tester, const VtCellOffset(12, 0));
        expect(mouseReports().length, greaterThan(countAfterHelp));
      },
    );

    testWidgets(
      'with mouse reporting enabled, tapping a plain-text uploaded image path opens the file sheet and image viewer',
      (tester) async {
        const uploadDir = '/home/dev/.cache/tunn.sh/uploads/2026-12-10';
        const uploadAbsPath = '$uploadDir/IMG_6340.png';
        const uploadTildePath =
            '~/.cache/tunn.sh/uploads/2026-12-10/IMG_6340.png';
        // Valid 1x1 transparent PNG so Image.memory decodes cleanly in the viewer.
        final pngBytes = Uint8List.fromList(
          base64Decode(
            'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==',
          ),
        );
        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            uploadDir: [
              sftpFile(uploadAbsPath, 'IMG_6340.png', size: pngBytes.length),
            ],
          },
          files: {uploadAbsPath: pngBytes},
        );
        final result = await pumpPage(
          tester,
          sftp: sftp,
          output: '$enableMouseReporting$uploadTildePath\r\n',
        );

        await tapCell(tester, const VtCellOffset(10, 0));

        final mouseReports = result.wire.sent
            .map(utf8.decode)
            .where((data) => data.contains('\x1b[<'))
            .toList();
        final escapedReports = mouseReports
            .map((data) => data.replaceAll('\x1b', r'\x1b'))
            .toList();
        expect(
          find.text('IMG_6340.png'),
          findsOneWidget,
          reason:
              'Expected file sheet to open; forwarded mouse reports: $escapedReports',
        );
        expect(mouseReports, isEmpty);
        expect(find.text('Open'), findsOneWidget);

        await tester.tap(find.text('Open'));
        await pumpTransition(tester);

        expect(find.byType(TerminalFilesPanel), findsNothing);
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.byType(InteractiveViewer), findsOneWidget);
        expect(find.byType(Image), findsOneWidget);
        expect(find.text('Could not decode the image'), findsNothing);
      },
    );

    testWidgets(
      'file confirmation sheet fits Copy, Folder, and Open on one line at 360dp',
      (tester) async {
        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev/docs': [
              sftpFile(
                '/home/dev/docs/very_long_file_name_for_mobile.md',
                'very_long_file_name_for_mobile.md',
              ),
            ],
          },
        );
        await pumpPage(
          tester,
          sftp: sftp,
          surfaceSize: const Size(360, 740),
          output: '~/docs/very_long_file_name_for_mobile.md\r\n',
        );

        await tapCell(tester, const VtCellOffset(5, 0));

        final copyRect = tester.getRect(find.text('Copy'));
        final folderRect = tester.getRect(find.text('Folder'));
        final openRect = tester.getRect(find.text('Open'));
        expect((copyRect.center.dy - folderRect.center.dy).abs(), lessThan(4));
        expect((folderRect.center.dy - openRect.center.dy).abs(), lessThan(4));
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'with mouse reporting enabled, stale plain-text stat does not forward phantom mouse click or open sheet',
      (tester) async {
        final statCompleter = Completer<SftpEntry?>();
        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev': [sftpDir('/home/dev/project', 'project')],
            '/home/dev/project': [
              sftpFile('/home/dev/project/README.md', 'README.md'),
            ],
            '/tmp': [sftpFile('/tmp/slow.txt', 'slow.txt')],
          },
          onStat: (_) => statCompleter.future,
        );
        final result = await pumpPage(
          tester,
          sftp: sftp,
          output: '$enableMouseReporting/tmp/slow.txt\r\n',
        );

        List<String> mouseReports() => result.wire.sent
            .map(utf8.decode)
            .where((data) => data.contains('\x1b[<'))
            .toList();

        // Tap the path-shaped plain-text token; stat stays pending.
        await tapCell(tester, const VtCellOffset(4, 0), settle: false);
        expect(mouseReports(), isEmpty);

        // Make the in-flight tap stale by opening the Files panel.
        await tester.tap(find.byTooltip('Files'));
        await pumpTransition(tester);
        expect(find.byType(TerminalFilesPanel), findsOneWidget);
        final reportsBeforeComplete = mouseReports().length;

        // Complete the stale stat with a real file.
        statCompleter.complete(sftpFile('/tmp/slow.txt', 'slow.txt'));
        await pumpTransition(tester);
        await tester.pump(const Duration(seconds: 1));

        expect(mouseReports().length, reportsBeforeComplete);
        expect(find.text('slow.txt'), findsNothing);
        expect(find.byType(TerminalFilesPanel), findsOneWidget);
      },
    );

    for (final (label, statResult) in <(String, SftpEntry?)>[
      ('returning null without phantom click', null),
      (
        'returning a file without stale sheet',
        sftpFile('/tmp/slow.txt', 'slow.txt'),
      ),
    ]) {
      testWidgets(
        'with mouse reporting enabled, later blank-cell tap supersedes pending plain-text stat $label',
        (tester) async {
          final statCompleter = Completer<SftpEntry?>();
          final sftp = FakeSftpSession(
            home: '/home/dev',
            tree: {
              '/home/dev': [sftpDir('/home/dev/project', 'project')],
              '/home/dev/project': [
                sftpFile('/home/dev/project/README.md', 'README.md'),
              ],
              '/tmp': [sftpFile('/tmp/slow.txt', 'slow.txt')],
            },
            onStat: (_) => statCompleter.future,
          );
          final result = await pumpPage(
            tester,
            sftp: sftp,
            output: '$enableMouseReporting/tmp/slow.txt\r\n',
          );

          List<String> mouseReports() => result.wire.sent
              .map(utf8.decode)
              .where((data) => data.contains('\x1b[<'))
              .toList();

          // Tap cell A (path-shaped plain-text token); stat stays pending.
          await tapCell(tester, const VtCellOffset(4, 0), settle: false);
          expect(mouseReports(), isEmpty);

          // Tap later blank cell B on the same row; its mouse click forwards.
          await tapCell(tester, const VtCellOffset(20, 0));
          final afterB = mouseReports().length;
          expect(afterB, greaterThan(0));

          // Complete cell A's held stat; no phantom click or stale sheet.
          statCompleter.complete(statResult);
          await pumpTransition(tester);
          await tester.pump(const Duration(seconds: 1));

          expect(mouseReports().length, afterB);
          expect(find.text('slow.txt'), findsNothing);
        },
      );
    }

    testWidgets(
      'TerminalSurface invokes onTapTerminal once and forwards one mouse click for a non-file plain-text path',
      (tester) async {
        final wireSession = FakeTerminalSession();
        final controller = TerminalSessionController(
          host: buildHost('surface-race-2'),
          repository: FakeTerminalRepository.immediate(wireSession),
        );
        addTearDown(controller.dispose);
        var taps = 0;
        Completer<PlainTextFilePathClaim>? pendingClaim;

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalSurface(
                session: controller,
                palette: AppPalette.tunn,
                brightness: Brightness.dark,
                fontFamily: 'monospace',
                fontSize: 13,
                onFontSizeChanged: (_) {},
                terminalMouseInput: true,
                focusNode: null,
                readOnly: true,
                onTapTerminal: () => taps++,
                onClaimPlainTextFilePath: (_) {
                  final completer = pendingClaim;
                  if (completer != null) {
                    return completer.future;
                  }
                  return Future.value(PlainTextFilePathClaim.notAFile);
                },
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        controller.writeTerminal(
          '$enableMouseReporting/tmp/not-a-file.txt\r\n',
        );
        await tester.pump();

        List<String> mouseReports() => wireSession.sent
            .map(utf8.decode)
            .where((data) => data.contains('\x1b[<'))
            .toList();

        // Case 1: non-file claim with mouse reporting active -> onTapTerminal
        // runs once and the mouse click (press + release) is forwarded once.
        await tapCell(tester, const VtCellOffset(4, 0));
        expect(taps, 1);
        expect(mouseReports().length, 2);

        // Case 2: mouse reporting turns off while claim is in flight -> still
        // only one onTapTerminal call (never invoked a second time on completion).
        pendingClaim = Completer<PlainTextFilePathClaim>();
        await tapCell(tester, const VtCellOffset(4, 0), settle: false);
        expect(taps, 2);
        controller.writeTerminal('\x1b[?1000l');
        await tester.pump();
        pendingClaim.complete(PlainTextFilePathClaim.notAFile);
        await pumpTransition(tester);
        expect(taps, 2);
        expect(mouseReports().length, 2);
      },
    );
  });

  group('OSC 8 link tap', () {
    const pr = 'https://github.com/wsxiaoys/tunn.sh/pull/376';
    String osc8(String uri, String label) =>
        '\x1b]8;;$uri\x1b\\$label\x1b]8;;\x1b\\';

    /// SGR mouse reporting on, as herdr / a mouse-aware TUI enables it.
    const enableMouseReporting = '\x1b[?1000h\x1b[?1006h';

    late FakeTerminalSession session;
    late List<String> opened;
    late List<String> external;

    setUp(() {
      session = FakeTerminalSession();
      opened = <String>[];
      external = <String>[];
    });

    Future<TerminalSessionController> pumpTerminal(
      WidgetTester tester,
      String output,
    ) async {
      debugExternalUrlHostApiOverride = FakeExternalUrlHostApi((url) async {
        external.add(url);
        return true;
      });
      addTearDown(() => debugExternalUrlHostApiOverride = null);
      final (
        :controller,
        :themeController,
        workspace: _,
      ) = await pumpTerminalPage(
        tester,
        session: session,
        hostName: 'box',
        deps: TerminalPageDeps(
          onOpenBrowserUrl: (url, {initialCommentMode = false}) =>
              opened.add(url),
        ),
      );
      expect(themeController.terminalMouseInput, isTrue);
      controller.writeTerminal(output);
      await tester.pump();
      return controller;
    }

    /// A real touch tap at the centre of [cell].
    Future<void> tapCell(WidgetTester tester, VtCellOffset cell) async {
      final viewFinder = find.byType(VtTerminalView);
      final viewState = tester.state<VtTerminalViewState>(viewFinder);
      final cellSize = viewState.cellSize;
      final viewBox = tester.renderObject<RenderBox>(viewFinder);
      final padding =
          tester.widget<VtTerminalView>(viewFinder).padding ?? EdgeInsets.zero;
      final local = Offset(
        padding.left + cell.x * cellSize.width + cellSize.width / 2,
        padding.top + cell.y * cellSize.height + cellSize.height / 2,
      );
      await tester.tapAt(viewBox.localToGlobal(local));
      // Wait for VtTerminalView's double-tap disambiguation timer before settling
      // the sheet animation.
      await tester.pump(const Duration(milliseconds: 350));
      await pumpTransition(tester);
    }

    /// The SGR mouse reports (`ESC [ < … M|m`) the session was sent.
    List<String> mouseReports() => session.sent
        .map(utf8.decode)
        .where((data) => data.contains('\x1b[<'))
        .toList();

    testWidgets('a tap on an OSC 8 link cell writes no mouse report', (
      tester,
    ) async {
      await pumpTerminal(
        tester,
        '$enableMouseReporting${osc8(pr, '#376')} plain text\r\n',
      );

      await tapCell(tester, const VtCellOffset(1, 0));

      expect(mouseReports(), isEmpty);
      // The app took the tap instead: the link sheet is up.
      expect(find.text(pr), findsOneWidget);
    });

    testWidgets('with mouse reporting on, a tap on a non-link cell still '
        'writes a mouse report', (tester) async {
      await pumpTerminal(
        tester,
        '$enableMouseReporting${osc8(pr, '#376')} plain text\r\n',
      );

      await tapCell(tester, const VtCellOffset(8, 0));

      final reports = mouseReports().join();
      // Press and release, both at column 9 / row 1 (1-based).
      expect(reports, contains('\x1b[<0;9;1M'));
      expect(reports, contains('\x1b[<0;9;1m'));
      expect(find.text(pr), findsNothing);
    });

    testWidgets('a tap on a plain-text URL is not forwarded either', (
      tester,
    ) async {
      await pumpTerminal(
        tester,
        '${enableMouseReporting}go https://example.com/x\r\n',
      );

      await tapCell(tester, const VtCellOffset(6, 0));

      expect(mouseReports(), isEmpty);
      expect(find.text('https://example.com/x'), findsOneWidget);
    });

    testWidgets('a loopback OSC 8 target opens the in-app Browser at the '
        'node name', (tester) async {
      await pumpTerminal(
        tester,
        '${osc8('http://localhost:5173/app?a=1', 'dev server')}\r\n',
      );

      await tapCell(tester, const VtCellOffset(2, 0));

      expect(find.text('http://box.tunn:5173/app?a=1'), findsOneWidget);
      expect(find.text('Open'), findsOneWidget);
      expect(
        find.ancestor(
          of: find.text('Open'),
          matching: find.byType(FilledButton),
        ),
        findsOneWidget,
      );
      expect(find.text('Copy'), findsOneWidget);
      expect(find.text('External'), findsNothing);
      await tester.tap(find.text('Open'));
      await pumpTransition(tester);

      expect(opened, ['http://box.tunn:5173/app?a=1']);
      expect(external, isEmpty);
    });

    testWidgets('a public OSC 8 target goes to the external opener channel', (
      tester,
    ) async {
      await pumpTerminal(tester, '${osc8(pr, '#376')}\r\n');

      await tapCell(tester, const VtCellOffset(0, 0));

      expect(find.text(pr), findsOneWidget);
      expect(find.text('Open'), findsOneWidget);
      expect(
        find.ancestor(
          of: find.text('Open'),
          matching: find.byType(FilledButton),
        ),
        findsOneWidget,
      );
      expect(find.text('External'), findsOneWidget);
      expect(
        find.ancestor(
          of: find.text('External'),
          matching: find.byType(OutlinedButton),
        ),
        findsOneWidget,
      );
      expect(find.text('Copy'), findsOneWidget);
      await tester.tap(find.text('External'));
      await pumpTransition(tester);

      expect(external, [pr]);
      expect(opened, isEmpty);
    });

    testWidgets(
      'a public OSC 8 target opens in the in-app Browser by default',
      (tester) async {
        await pumpTerminal(tester, '${osc8(pr, '#376')}\r\n');

        await tapCell(tester, const VtCellOffset(0, 0));

        expect(find.text(pr), findsOneWidget);
        expect(find.text('Open'), findsOneWidget);
        expect(
          find.ancestor(
            of: find.text('Open'),
            matching: find.byType(FilledButton),
          ),
          findsOneWidget,
        );
        expect(find.text('External'), findsOneWidget);
        expect(
          find.ancestor(
            of: find.text('External'),
            matching: find.byType(OutlinedButton),
          ),
          findsOneWidget,
        );
        expect(find.text('Copy'), findsOneWidget);
        await tester.tap(find.text('Open'));
        await pumpTransition(tester);

        expect(opened, [pr]);
        expect(external, isEmpty);
      },
    );

    testWidgets('a refused external open says so', (tester) async {
      await pumpTerminal(tester, '${osc8(pr, '#376')}\r\n');
      debugExternalUrlHostApiOverride = FakeExternalUrlHostApi(
        (_) async => false,
      );

      await tapCell(tester, const VtCellOffset(0, 0));
      await tester.tap(find.text('External'));
      await pumpTransition(tester);

      expect(find.text('Could not open link'), findsOneWidget);
      expect(opened, isEmpty);
    });
  });

  group('URL confirmation sheet', () {
    Future<TerminalUrlAction?> showSheetAndTap(
      WidgetTester tester, {
      required TerminalUrlSheet sheet,
      required void Function() verifyButtons,
      required String tapLabel,
    }) async {
      TerminalUrlAction? result;
      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: Builder(
              builder: (context) => TextButton(
                onPressed: () async {
                  result = await showModalBottomSheet<TerminalUrlAction>(
                    context: context,
                    builder: (_) => sheet,
                  );
                },
                child: const Text('Show'),
              ),
            ),
          ),
        ),
      );
      await tester.tap(find.text('Show'));
      await pumpTransition(tester);

      verifyButtons();

      await tester.tap(find.text(tapLabel));
      await pumpTransition(tester);
      return result;
    }

    Finder outlinedButtonLabeled(String label) => find.ancestor(
      of: find.text(label),
      matching: find.byType(OutlinedButton),
    );

    Finder filledButtonLabeled(String label) => find.ancestor(
      of: find.text(label),
      matching: find.byType(FilledButton),
    );

    group('TerminalUrlSheet', () {
      testWidgets(
        'external link with in-app browser makes Open primary and External/Copy secondary',
        (tester) async {
          const sheet = TerminalUrlSheet(
            url: 'https://example.com/guide',
            external: true,
          );

          void verifyButtons() {
            expect(outlinedButtonLabeled('Copy'), findsOneWidget);
            expect(outlinedButtonLabeled('External'), findsOneWidget);
            expect(filledButtonLabeled('Open'), findsOneWidget);
            expect(find.text('Browser'), findsNothing);
          }

          expect(
            await showSheetAndTap(
              tester,
              sheet: sheet,
              verifyButtons: verifyButtons,
              tapLabel: 'Copy',
            ),
            TerminalUrlAction.copy,
          );
          expect(
            await showSheetAndTap(
              tester,
              sheet: sheet,
              verifyButtons: verifyButtons,
              tapLabel: 'External',
            ),
            TerminalUrlAction.openExternal,
          );
          expect(
            await showSheetAndTap(
              tester,
              sheet: sheet,
              verifyButtons: verifyButtons,
              tapLabel: 'Open',
            ),
            TerminalUrlAction.openInApp,
          );
        },
      );

      testWidgets(
        'external link without in-app browser falls back to External as primary',
        (tester) async {
          const sheet = TerminalUrlSheet(
            url: 'https://example.com/guide',
            external: true,
            canOpenInApp: false,
          );

          void verifyButtons() {
            expect(outlinedButtonLabeled('Copy'), findsOneWidget);
            expect(filledButtonLabeled('External'), findsOneWidget);
            expect(find.text('Open'), findsNothing);
          }

          expect(
            await showSheetAndTap(
              tester,
              sheet: sheet,
              verifyButtons: verifyButtons,
              tapLabel: 'Copy',
            ),
            TerminalUrlAction.copy,
          );
          expect(
            await showSheetAndTap(
              tester,
              sheet: sheet,
              verifyButtons: verifyButtons,
              tapLabel: 'External',
            ),
            TerminalUrlAction.openExternal,
          );
        },
      );

      testWidgets(
        'loopback link without dev preview shows Copy secondary and Open primary',
        (tester) async {
          const sheet = TerminalUrlSheet(
            url: 'http://box.tunn:5173',
            rewrittenFrom: 'http://localhost:5173',
          );

          void verifyButtons() {
            expect(outlinedButtonLabeled('Copy'), findsOneWidget);
            expect(filledButtonLabeled('Open'), findsOneWidget);
            expect(find.text('External'), findsNothing);
            expect(find.text('Open in Browser'), findsNothing);
          }

          expect(
            await showSheetAndTap(
              tester,
              sheet: sheet,
              verifyButtons: verifyButtons,
              tapLabel: 'Copy',
            ),
            TerminalUrlAction.copy,
          );
          expect(
            await showSheetAndTap(
              tester,
              sheet: sheet,
              verifyButtons: verifyButtons,
              tapLabel: 'Open',
            ),
            TerminalUrlAction.openInApp,
          );
        },
      );

      testWidgets(
        'rewritten loopback link hides External and uses unified Open primary label',
        (tester) async {
          const sheet = TerminalUrlSheet(
            url: 'http://box.tunn:5173',
            rewrittenFrom: 'http://localhost:5173',
          );

          void verifyButtons() {
            expect(outlinedButtonLabeled('Copy'), findsOneWidget);
            expect(filledButtonLabeled('Open'), findsOneWidget);
            expect(find.text('External'), findsNothing);
            expect(find.text('Preview'), findsNothing);
            expect(
              find.text('Rewritten from http://localhost:5173'),
              findsOneWidget,
            );
          }

          expect(
            await showSheetAndTap(
              tester,
              sheet: sheet,
              verifyButtons: verifyButtons,
              tapLabel: 'Copy',
            ),
            TerminalUrlAction.copy,
          );
          expect(
            await showSheetAndTap(
              tester,
              sheet: sheet,
              verifyButtons: verifyButtons,
              tapLabel: 'Open',
            ),
            TerminalUrlAction.openInApp,
          );
        },
      );

      testWidgets(
        'handleTerminalUrlTap ignores concurrent duplicate calls until dismissed',
        (tester) async {
          final opened = <String>[];
          late BuildContext hostContext;
          await tester.pumpWidget(
            MaterialApp(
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

          unawaited(
            handleTerminalUrlTap(
              context: hostContext,
              rawUrl: 'https://example.com/first',
              nodeName: 'box',
              onOpenBrowserUrl: (url, {bool initialCommentMode = false}) =>
                  opened.add(url),
            ),
          );
          unawaited(
            handleTerminalUrlTap(
              context: hostContext,
              rawUrl: 'https://example.com/second',
              nodeName: 'box',
              onOpenBrowserUrl: (url, {bool initialCommentMode = false}) =>
                  opened.add(url),
            ),
          );
          await pumpTransition(tester);

          expect(find.byType(TerminalUrlSheet), findsOneWidget);
          expect(find.text('https://example.com/first'), findsOneWidget);
          expect(find.text('https://example.com/second'), findsNothing);

          Navigator.of(hostContext).pop();
          await pumpTransition(tester);
          expect(find.byType(TerminalUrlSheet), findsNothing);

          // After dismissal, subsequent taps work normally.
          unawaited(
            handleTerminalUrlTap(
              context: hostContext,
              rawUrl: 'https://example.com/third',
              nodeName: 'box',
              onOpenBrowserUrl: (url, {bool initialCommentMode = false}) =>
                  opened.add(url),
            ),
          );
          await pumpTransition(tester);

          expect(find.byType(TerminalUrlSheet), findsOneWidget);
          expect(find.text('https://example.com/third'), findsOneWidget);
          await tester.tap(find.text('Open'));
          await pumpTransition(tester);

          expect(opened, ['https://example.com/third']);
          expect(find.byType(TerminalUrlSheet), findsNothing);
        },
      );

      testWidgets(
        'handleTerminalUrlTap still opens and deduplicates when called from a background route context',
        (tester) async {
          final opened = <String>[];
          late BuildContext hostContext;
          await tester.pumpWidget(
            MaterialApp(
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

          // Push a viewer route above hostContext (mirroring TerminalFileViewer
          // calling TerminalPage._handleTerminalUrlTap).
          unawaited(
            Navigator.of(hostContext).push<void>(
              MaterialPageRoute<void>(
                builder: (_) => const Scaffold(body: Text('Viewer route')),
              ),
            ),
          );
          await pumpTransition(tester);
          expect(find.text('Viewer route'), findsOneWidget);

          unawaited(
            handleTerminalUrlTap(
              context: hostContext,
              rawUrl: 'https://example.com/from-viewer',
              nodeName: 'box',
              onOpenBrowserUrl: (url, {bool initialCommentMode = false}) =>
                  opened.add(url),
            ),
          );
          unawaited(
            handleTerminalUrlTap(
              context: hostContext,
              rawUrl: 'https://example.com/from-viewer-dup',
              nodeName: 'box',
              onOpenBrowserUrl: (url, {bool initialCommentMode = false}) =>
                  opened.add(url),
            ),
          );
          await pumpTransition(tester);

          expect(
            find.byType(TerminalUrlSheet, skipOffstage: false),
            findsOneWidget,
          );
          expect(find.text('https://example.com/from-viewer'), findsOneWidget);

          await tester.tap(find.text('Open'));
          await pumpTransition(tester);
          expect(opened, ['https://example.com/from-viewer']);
          expect(
            find.byType(TerminalUrlSheet, skipOffstage: false),
            findsNothing,
          );
        },
      );

      testWidgets(
        'TUI URL tap ignores duplicate onTapUrl while TerminalUrlSheet is already open',
        (tester) async {
          final opened = <String>[];
          final wire = ControllableAuxSession(
            sftpSession: FakeSftpSession(home: '/home/dev'),
            state: const TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [
                TerminalTab(
                  id: '1',
                  title: 'shell',
                  cwd: '/home/dev',
                  active: true,
                ),
              ],
            ),
            refuseTabActions: true,
          );
          final (
            :workspace,
            :controller,
            themeController: _,
          ) = await pumpTerminalPage(
            tester,
            session: wire,
            deps: TerminalPageDeps(
              onOpenBrowserUrl: (url, {bool initialCommentMode = false}) =>
                  opened.add(url),
            ),
          );
          controller.writeTerminal(
            'https://github.com/example/project/pull/1950\r\n',
          );
          await tester.pump();

          final viewFinder = find.byType(VtTerminalView);
          final viewState = tester.state<VtTerminalViewState>(viewFinder);
          final cellSize = viewState.cellSize;
          final viewBox = tester.renderObject<RenderBox>(viewFinder);
          final padding =
              tester.widget<VtTerminalView>(viewFinder).padding ??
              EdgeInsets.zero;

          final pos = viewBox.localToGlobal(
            Offset(
              padding.left + 2 * cellSize.width + cellSize.width / 2,
              padding.top + cellSize.height / 2,
            ),
          );

          // Tap 1 through the real VtTerminalView -> TerminalSurface -> TerminalPage path.
          await tester.tapAt(pos);
          await tester.pump(const Duration(milliseconds: 350));
          await pumpTransition(tester);

          expect(
            find.byType(TerminalUrlSheet, skipOffstage: false),
            findsOneWidget,
          );
          expect(
            find.text('https://github.com/example/project/pull/1950'),
            findsOneWidget,
          );

          // A delayed duplicate onTapUrl callback must not stack a second sheet.
          final surface = tester.widget<TerminalSurface>(
            find.byType(TerminalSurface),
          );
          surface.onTapUrl?.call(
            'https://github.com/example/project/pull/1950',
          );
          await pumpTransition(tester);

          expect(
            find.byType(TerminalUrlSheet, skipOffstage: false),
            findsOneWidget,
          );

          // Dismissing the single sheet must not reveal a second sheet underneath.
          Navigator.of(tester.element(find.byType(TerminalUrlSheet))).pop();
          await pumpTransition(tester);
          expect(
            find.byType(TerminalUrlSheet, skipOffstage: false),
            findsNothing,
          );
          expect(opened, isEmpty);
          expect(workspace.activeSession, isNotNull);
        },
      );

      testWidgets(
        'TUI URL tap is ignored while another modal sheet is already above TerminalPage',
        (tester) async {
          final wire = ControllableAuxSession(
            sftpSession: FakeSftpSession(home: '/home/dev'),
            state: const TermState(
              cwd: '/home/dev',
              muxer: 'herdr',
              tabs: [
                TerminalTab(
                  id: '1',
                  title: 'shell',
                  cwd: '/home/dev',
                  active: true,
                ),
              ],
            ),
            refuseTabActions: true,
          );
          final (
            :workspace,
            :controller,
            themeController: _,
          ) = await pumpTerminalPage(
            tester,
            session: wire,
            deps: TerminalPageDeps(
              onOpenBrowserUrl: (url, {bool initialCommentMode = false}) {},
            ),
          );
          controller.writeTerminal(
            'https://github.com/example/project/pull/1950\r\n',
          );
          await tester.pump();

          // Open a non-URL modal sheet above TerminalPage.
          final pageContext = tester.element(find.byType(TerminalPage));
          unawaited(
            showModalBottomSheet<void>(
              context: pageContext,
              builder: (_) => const SizedBox(
                height: 120,
                child: Center(child: Text('Other sheet')),
              ),
            ),
          );
          await pumpTransition(tester);
          expect(find.text('Other sheet'), findsOneWidget);

          // Simulate a delayed TerminalSurface onTapUrl callback arriving while
          // TerminalPage is no longer the top route.
          final surface = tester.widget<TerminalSurface>(
            find.byType(TerminalSurface),
          );
          surface.onTapUrl?.call(
            'https://github.com/example/project/pull/1950',
          );
          await pumpTransition(tester);

          expect(find.byType(TerminalUrlSheet), findsNothing);
          expect(find.text('Other sheet'), findsOneWidget);
          expect(workspace.activeSession, isNotNull);
        },
      );
    });
  });

  group('file path resolver', () {
    group('resolveTerminalFilePath', () {
      test(
        'expands tilde paths via home, normalizes .., and formats displayPath',
        () async {
          final sftp = FakeSftpSession(
            home: '/home/dev',
            tree: {
              '/home/dev': [sftpDir('/home/dev/docs', 'docs')],
              '/home/dev/docs': [
                sftpFile('/home/dev/docs/notes.md', 'notes.md'),
              ],
            },
          );
          final cache = TerminalFilesCache(
            openSftp: () async => sftp,
            fetchGitStatus: (_) async =>
                const NodeGitStatus(isRepo: false, gitAvailable: true),
            fetchGitDiff: (_, _, {bool staged = false}) async => null,
            fetchGitDocs: (_) async => const NodeGitDocs(),
          );

          final resolved = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: '~/other/../docs/./notes.md',
              fromOsc8: false,
              line: 14,
              column: 3,
            ),
            filesCache: cache,
          );

          expect(resolved, isNotNull);
          expect(resolved!.entry.path, '/home/dev/docs/notes.md');
          expect(resolved.displayPath, '~/docs/notes.md');
          expect(resolved.line, 14);
          expect(resolved.column, 3);
          expect(sftp.statCalls, ['/home/dev/docs/notes.md']);
        },
      );

      test(
        'normalizes absolute paths directly without resolving home first',
        () async {
          final sftp = FakeSftpSession(
            home: '/home/dev',
            tree: {
              '/etc': [sftpFile('/etc/hosts', 'hosts')],
            },
          );
          final cache = TerminalFilesCache(
            openSftp: () async => sftp,
            fetchGitStatus: (_) async =>
                const NodeGitStatus(isRepo: false, gitAvailable: true),
            fetchGitDiff: (_, _, {bool staged = false}) async => null,
            fetchGitDocs: (_) async => const NodeGitDocs(),
          );

          final resolved = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: '/etc/sub/../hosts',
              fromOsc8: true,
            ),
            filesCache: cache,
          );

          expect(resolved, isNotNull);
          expect(resolved!.entry.path, '/etc/hosts');
          expect(resolved.displayPath, '/etc/hosts');
        },
      );

      test(
        'resolves relative paths from cwd and falls back to cached git repo root',
        () async {
          final sftp = FakeSftpSession(
            home: '/home/dev',
            tree: {
              '/home/dev/repo': [sftpDir('/home/dev/repo/flutter', 'flutter')],
              '/home/dev/repo/flutter': [
                sftpFile('/home/dev/repo/flutter/pubspec.yaml', 'pubspec.yaml'),
              ],
              '/home/dev/repo/docs': [
                sftpFile('/home/dev/repo/docs/guide.md', 'guide.md'),
              ],
            },
          );
          final cache = TerminalFilesCache(
            openSftp: () async => sftp,
            fetchGitStatus: (_) async => const NodeGitStatus(
              isRepo: true,
              gitAvailable: true,
              repo: '/home/dev/repo',
              branch: GitBranch(name: 'main'),
            ),
            fetchGitDiff: (_, _, {bool staged = false}) async => null,
            fetchGitDocs: (_) async => const NodeGitDocs(),
          );
          // Warm home and git status for the subdirectory cwd.
          await cache.resolveHome();
          await cache.loadGitStatus('/home/dev/repo/flutter');

          // 1) Found directly under cwd.
          final inCwd = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: './pubspec.yaml',
              fromOsc8: false,
            ),
            filesCache: cache,
            cwd: '/home/dev/repo/flutter',
          );
          expect(inCwd?.entry.path, '/home/dev/repo/flutter/pubspec.yaml');
          expect(inCwd?.displayPath, '~/repo/flutter/pubspec.yaml');

          // 2) Missed under cwd, found via cached repo root.
          sftp.statCalls.clear();
          final inRepo = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: 'docs/guide.md',
              fromOsc8: false,
            ),
            filesCache: cache,
            cwd: '/home/dev/repo/flutter',
          );
          expect(inRepo?.entry.path, '/home/dev/repo/docs/guide.md');
          expect(inRepo?.displayPath, '~/repo/docs/guide.md');
          expect(sftp.statCalls, [
            '/home/dev/repo/flutter/docs/guide.md',
            '/home/dev/repo/docs/guide.md',
          ]);
        },
      );

      test(
        'falls back to home for relative paths when cwd is unavailable',
        () async {
          final sftp = FakeSftpSession(
            home: '/home/dev',
            tree: {
              '/home/dev/notes': [
                sftpFile('/home/dev/notes/todo.md', 'todo.md'),
              ],
            },
          );
          final cache = TerminalFilesCache(
            openSftp: () async => sftp,
            fetchGitStatus: (_) async =>
                const NodeGitStatus(isRepo: false, gitAvailable: true),
            fetchGitDiff: (_, _, {bool staged = false}) async => null,
            fetchGitDocs: (_) async => const NodeGitDocs(),
          );

          final resolved = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: 'notes/todo.md',
              fromOsc8: false,
            ),
            filesCache: cache,
          );

          expect(resolved?.entry.path, '/home/dev/notes/todo.md');
          expect(resolved?.displayPath, '~/notes/todo.md');
        },
      );

      test(
        'never caches negative stat hits so newly created files are found',
        () async {
          final tree = <String, List<SftpEntry>>{'/tmp': []};
          final sftp = FakeSftpSession(home: '/home/dev', tree: tree);
          final cache = TerminalFilesCache(
            openSftp: () async => sftp,
            fetchGitStatus: (_) async =>
                const NodeGitStatus(isRepo: false, gitAvailable: true),
            fetchGitDiff: (_, _, {bool staged = false}) async => null,
            fetchGitDocs: (_) async => const NodeGitDocs(),
          );

          final first = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: '/tmp/fresh.png',
              fromOsc8: false,
            ),
            filesCache: cache,
          );
          expect(first, isNull);

          tree['/tmp']!.add(sftpFile('/tmp/fresh.png', 'fresh.png'));
          final second = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: '/tmp/fresh.png',
              fromOsc8: false,
            ),
            filesCache: cache,
          );
          expect(second?.entry.path, '/tmp/fresh.png');
        },
      );

      test(
        'rejects special files (SftpEntryKind.other) and unresolved symlinks',
        () async {
          final sftp = FakeSftpSession(
            home: '/home/dev',
            tree: {
              '/dev': [
                const SftpEntry(
                  name: 'null',
                  path: '/dev/null',
                  kind: SftpEntryKind.other,
                ),
                const SftpEntry(
                  name: 'dangling',
                  path: '/dev/dangling',
                  kind: SftpEntryKind.symlink,
                ),
              ],
            },
          );
          final cache = TerminalFilesCache(
            openSftp: () async => sftp,
            fetchGitStatus: (_) async =>
                const NodeGitStatus(isRepo: false, gitAvailable: true),
            fetchGitDiff: (_, _, {bool staged = false}) async => null,
            fetchGitDocs: (_) async => const NodeGitDocs(),
          );
          await cache.loadEntries('/dev');

          expect(
            peekResolvedTerminalFilePath(
              target: const TerminalFilePathTarget(
                rawPath: '/dev/null',
                fromOsc8: false,
              ),
              filesCache: cache,
            ),
            isNull,
          );
          expect(
            await resolveTerminalFilePath(
              target: const TerminalFilePathTarget(
                rawPath: '/dev/null',
                fromOsc8: false,
              ),
              filesCache: cache,
            ),
            isNull,
          );
          expect(
            await resolveTerminalFilePath(
              target: const TerminalFilePathTarget(
                rawPath: '/dev/dangling',
                fromOsc8: false,
              ),
              filesCache: cache,
            ),
            isNull,
          );
        },
      );

      test(
        'uses 0-RTT positive browse cache hit with zero stat calls and still stats misses',
        () async {
          final tree = <String, List<SftpEntry>>{
            '/home/dev/docs': [sftpFile('/home/dev/docs/guide.md', 'guide.md')],
          };
          final sftp = FakeSftpSession(home: '/home/dev', tree: tree);
          final cache = TerminalFilesCache(
            openSftp: () async => sftp,
            fetchGitStatus: (_) async =>
                const NodeGitStatus(isRepo: false, gitAvailable: true),
            fetchGitDiff: (_, _, {bool staged = false}) async => null,
            fetchGitDocs: (_) async => const NodeGitDocs(),
          );
          await cache.resolveHome();
          await cache.loadEntries('/home/dev/docs');
          sftp.statCalls.clear();

          // Positive cache hit -> 0 stat calls!
          final peeked = peekResolvedTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: '~/docs/guide.md',
              fromOsc8: false,
            ),
            filesCache: cache,
          );
          expect(peeked?.entry.path, '/home/dev/docs/guide.md');
          expect(peeked?.displayPath, '~/docs/guide.md');

          final resolved = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: '~/docs/guide.md',
              fromOsc8: false,
            ),
            filesCache: cache,
          );
          expect(resolved?.entry.path, '/home/dev/docs/guide.md');
          expect(sftp.statCalls, isEmpty);

          // Negative cache miss (file created after directory was cached) still
          // falls through to stat and finds the new file.
          tree['/home/dev/docs']!.add(
            sftpFile('/home/dev/docs/new.md', 'new.md'),
          );
          final created = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: '~/docs/new.md',
              fromOsc8: false,
            ),
            filesCache: cache,
          );
          expect(created?.entry.path, '/home/dev/docs/new.md');
          expect(sftp.statCalls, ['/home/dev/docs/new.md']);
        },
      );

      test(
        'dispatches cwd and repo candidate stat calls in parallel and prefers cwd',
        () async {
          final cwdCompleter = Completer<SftpEntry?>();
          final repoCompleter = Completer<SftpEntry?>();
          final sftp = FakeSftpSession(
            home: '/home/dev',
            tree: const {},
            onStat: (path) {
              if (path == '/home/dev/repo/flutter/docs/guide.md') {
                return cwdCompleter.future;
              }
              if (path == '/home/dev/repo/docs/guide.md') {
                return repoCompleter.future;
              }
              return Future.value();
            },
          );
          final cache = TerminalFilesCache(
            openSftp: () async => sftp,
            fetchGitStatus: (_) async => const NodeGitStatus(
              isRepo: true,
              gitAvailable: true,
              repo: '/home/dev/repo',
              branch: GitBranch(name: 'main'),
            ),
            fetchGitDiff: (_, _, {bool staged = false}) async => null,
            fetchGitDocs: (_) async => const NodeGitDocs(),
          );
          await cache.resolveHome();
          await cache.loadGitStatus('/home/dev/repo/flutter');
          sftp.statCalls.clear();

          final future = resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: 'docs/guide.md',
              fromOsc8: false,
            ),
            filesCache: cache,
            cwd: '/home/dev/repo/flutter',
          );
          // Wait a microtask so sharedSftp() resolves and stat() calls launch.
          await Future<void>.delayed(Duration.zero);

          // Both candidates must already be in flight concurrently!
          expect(sftp.statCalls, [
            '/home/dev/repo/flutter/docs/guide.md',
            '/home/dev/repo/docs/guide.md',
          ]);

          // Even if repo completes first, cwd still wins because it has higher priority.
          repoCompleter.complete(
            sftpFile('/home/dev/repo/docs/guide.md', 'guide.md'),
          );
          cwdCompleter.complete(
            sftpFile('/home/dev/repo/flutter/docs/guide.md', 'guide.md'),
          );
          final resolved = await future;
          expect(resolved?.entry.path, '/home/dev/repo/flutter/docs/guide.md');
        },
      );

      test('cached repo hit does not shadow uncached cwd file', () async {
        final tree = <String, List<SftpEntry>>{
          '/home/dev/repo/docs': [
            sftpFile('/home/dev/repo/docs/guide.md', 'guide.md'),
          ],
          '/home/dev/repo/flutter/docs': [
            sftpFile('/home/dev/repo/flutter/docs/guide.md', 'guide.md'),
          ],
        };
        final sftp = FakeSftpSession(home: '/home/dev', tree: tree);
        final cache = TerminalFilesCache(
          openSftp: () async => sftp,
          fetchGitStatus: (_) async => const NodeGitStatus(
            isRepo: true,
            gitAvailable: true,
            repo: '/home/dev/repo',
            branch: GitBranch(name: 'main'),
          ),
          fetchGitDiff: (_, _, {bool staged = false}) async => null,
          fetchGitDocs: (_) async => const NodeGitDocs(),
        );
        await cache.resolveHome();
        await cache.loadGitStatus('/home/dev/repo/flutter');
        // Only cache the repo-root docs folder; leave cwd's docs folder uncached.
        await cache.loadEntries('/home/dev/repo/docs');
        sftp.statCalls.clear();

        // Synchronous peek must NOT return the lower-priority cached repo hit.
        expect(
          peekResolvedTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: 'docs/guide.md',
              fromOsc8: false,
            ),
            filesCache: cache,
            cwd: '/home/dev/repo/flutter',
          ),
          isNull,
        );

        // Async resolution stats cwd (reusing cached repo without re-stating it)
        // and returns cwd's file.
        final resolved = await resolveTerminalFilePath(
          target: const TerminalFilePathTarget(
            rawPath: 'docs/guide.md',
            fromOsc8: false,
          ),
          filesCache: cache,
          cwd: '/home/dev/repo/flutter',
        );
        expect(resolved?.entry.path, '/home/dev/repo/flutter/docs/guide.md');
        expect(sftp.statCalls, ['/home/dev/repo/flutter/docs/guide.md']);

        // When cwd's file does not exist, it falls back to the cached repo hit
        // without issuing a second stat for the cached repo path.
        tree.remove('/home/dev/repo/flutter/docs');
        sftp.statCalls.clear();
        final fallback = await resolveTerminalFilePath(
          target: const TerminalFilePathTarget(
            rawPath: 'docs/guide.md',
            fromOsc8: false,
          ),
          filesCache: cache,
          cwd: '/home/dev/repo/flutter',
        );
        expect(fallback?.entry.path, '/home/dev/repo/docs/guide.md');
        expect(sftp.statCalls, ['/home/dev/repo/flutter/docs/guide.md']);
      });

      test(
        'round-trips an extracted tilde-relative upload token to the absolute file',
        () async {
          const uploadDir = '/home/dev/.cache/tunn.sh/uploads/2026-12-10';
          const uploadAbsPath = '$uploadDir/IMG_6340.png';
          const inserted = '~/.cache/tunn.sh/uploads/2026-12-10/IMG_6340.png';
          final target = extractPlainTextFilePathAt('see $inserted now', 14);
          expect(
            target,
            const TerminalFilePathTarget(rawPath: inserted, fromOsc8: false),
          );

          final sftp = FakeSftpSession(
            home: '/home/dev',
            tree: {
              uploadDir: [sftpFile(uploadAbsPath, 'IMG_6340.png')],
            },
          );
          final cache = TerminalFilesCache(
            openSftp: () async => sftp,
            fetchGitStatus: (_) async =>
                const NodeGitStatus(isRepo: false, gitAvailable: true),
            fetchGitDiff: (_, _, {bool staged = false}) async => null,
            fetchGitDocs: (_) async => const NodeGitDocs(),
          );

          final resolved = await resolveTerminalFilePath(
            target: target!,
            filesCache: cache,
          );

          expect(resolved, isNotNull);
          expect(resolved!.entry.path, uploadAbsPath);
          expect(resolved.displayPath, inserted);
        },
      );

      test(
        'resolves Windows drive, relative backslash, and tilde paths against native Windows cwd and rejects UNC/device',
        () async {
          final sftp = FakeSftpSession(
            home: '/C:/Users/Alice',
            tree: {
              '/C:/dir': [sftpFile('/C:/dir/file.go', 'file.go')],
              '/C:/Users/Alice/proj/src': [
                sftpFile('/C:/Users/Alice/proj/src/main.go', 'main.go'),
              ],
              '/C:/Users/Alice/docs': [
                sftpFile('/C:/Users/Alice/docs/notes.md', 'notes.md'),
              ],
              '/C:/': [sftpFile('/C:/top.txt', 'top.txt')],
            },
          );
          final cache = TerminalFilesCache(
            openSftp: () async => sftp,
            fetchGitStatus: (_) async =>
                const NodeGitStatus(isRepo: false, gitAvailable: true),
            fetchGitDiff: (_, _, {bool staged = false}) async => null,
            fetchGitDocs: (_) async => const NodeGitDocs(),
            nodePlatform: 'windows/amd64',
          );
          await cache.resolveHome();

          // 1) Absolute backslash drive path with line:col
          final absBackslash = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: r'C:\dir\file.go',
              fromOsc8: false,
              line: 12,
              column: 4,
            ),
            filesCache: cache,
            cwd: r'C:\Users\Alice\proj',
          );
          expect(absBackslash?.entry.path, '/C:/dir/file.go');
          expect(absBackslash?.line, 12);
          expect(absBackslash?.column, 4);

          // 2) Absolute forward-slash drive path
          final absForward = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: 'C:/dir/file.go',
              fromOsc8: false,
              line: 12,
            ),
            filesCache: cache,
            cwd: r'C:\Users\Alice\proj',
          );
          expect(absForward?.entry.path, '/C:/dir/file.go');
          expect(absForward?.line, 12);

          // 3) Explicit relative backslash path against native Windows cwd
          final dotRel = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: r'.\src\main.go',
              fromOsc8: false,
            ),
            filesCache: cache,
            cwd: r'C:\Users\Alice\proj',
          );
          expect(dotRel?.entry.path, '/C:/Users/Alice/proj/src/main.go');

          // 4) Bare multi-segment backslash path against native Windows cwd
          final bareRel = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: r'src\main.go',
              fromOsc8: false,
            ),
            filesCache: cache,
            cwd: r'C:\Users\Alice\proj',
          );
          expect(bareRel?.entry.path, '/C:/Users/Alice/proj/src/main.go');

          // 5) Excess .. clamps at /C:/ and never drops the drive letter
          final clamped = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: r'..\..\..\..\top.txt',
              fromOsc8: false,
            ),
            filesCache: cache,
            cwd: r'C:\Users\Alice\proj',
          );
          expect(clamped?.entry.path, '/C:/top.txt');

          // 6) Tilde backslash path
          final tilde = await resolveTerminalFilePath(
            target: const TerminalFilePathTarget(
              rawPath: r'~\docs\notes.md',
              fromOsc8: false,
            ),
            filesCache: cache,
          );
          expect(tilde?.entry.path, '/C:/Users/Alice/docs/notes.md');

          // 7) UNC and Win32 device paths are rejected without issuing any SFTP stat
          sftp.statCalls.clear();
          expect(
            await resolveTerminalFilePath(
              target: const TerminalFilePathTarget(
                rawPath: r'\\server\share\file.go',
                fromOsc8: true,
              ),
              filesCache: cache,
              cwd: r'C:\Users\Alice\proj',
            ),
            isNull,
          );
          expect(
            await resolveTerminalFilePath(
              target: const TerminalFilePathTarget(
                rawPath: r'\\?\C:\dir\file.go',
                fromOsc8: true,
              ),
              filesCache: cache,
              cwd: r'C:\Users\Alice\proj',
            ),
            isNull,
          );
          expect(sftp.statCalls, isEmpty);

          // 8) bestEffortInitialTerminalPath normalizes Windows drive, relative, and tilde paths
          expect(
            bestEffortInitialTerminalPath(
              r'C:\dir\file.go',
              cwd: r'C:\Users\Alice\proj',
              home: '/C:/Users/Alice',
            ),
            '/C:/dir/file.go',
          );
          expect(
            bestEffortInitialTerminalPath(
              r'.\src\main.go',
              cwd: r'C:\Users\Alice\proj',
              home: '/C:/Users/Alice',
            ),
            '/C:/Users/Alice/proj/src/main.go',
          );
          expect(
            bestEffortInitialTerminalPath(
              r'~\docs\notes.md',
              cwd: r'C:\Users\Alice\proj',
              home: '/C:/Users/Alice',
            ),
            '/C:/Users/Alice/docs/notes.md',
          );
        },
      );
    });
  });
}
