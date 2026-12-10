import 'dart:async';
import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';

import '../../support/test_doubles.dart';

class _AuxTerminalSession extends TrackableTerminalSession
    implements SshSessionAux {
  _AuxTerminalSession(this._sftp, {this.initialCwd});

  final SftpSession _sftp;
  final String? initialCwd;

  @override
  Future<TermState?> fetchState() async {
    final cwd = initialCwd;
    if (cwd == null) {
      return null;
    }
    return TermState(
      cwd: cwd,
      muxer: 'herdr',
      tabs: [TerminalTab(id: '1', title: 'shell', cwd: cwd, active: true)],
    );
  }

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async => null;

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
  }) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1);

  @override
  Future<SftpSession> openSftp() async => _sftp;
}

class _HangingTerminalRepository implements SshTerminalRepository {
  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
  }) => Completer<SshTerminalSession>().future;
}

SftpEntry _dir(String path, String name) =>
    SftpEntry(name: name, path: path, kind: SftpEntryKind.directory);

SftpEntry _file(String path, String name, {int size = 16}) =>
    SftpEntry(name: name, path: path, kind: SftpEntryKind.file, size: size);

void main() {
  String osc8(String uri, String label) =>
      '\x1b]8;;$uri\x1b\\$label\x1b]8;;\x1b\\';

  const enableMouseReporting = '\x1b[?1000h\x1b[?1006h';

  Future<({
    TerminalWorkspaceController workspace,
    TerminalSessionController controller,
    _AuxTerminalSession wire,
  })> pumpPage(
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
    final wire = _AuxTerminalSession(sftp, initialCwd: cwd);
    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();
    final workspace = TerminalWorkspaceController(
      ImmediateTerminalRepository(wire),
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
    await tester.pump(const Duration(milliseconds: 300));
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
    final padding = tester.widget<VtTerminalView>(viewFinder).padding ?? EdgeInsets.zero;
    final local = Offset(
      padding.left + cell.x * cellSize.width + cellSize.width / 2,
      padding.top + cell.y * cellSize.height + cellSize.height / 2,
    );
    await tester.tapAt(viewBox.localToGlobal(local));
    // Wait for VtTerminalView's double-tap disambiguation timer to fire onTapUp.
    await tester.pump(const Duration(milliseconds: 350));
    if (settle) {
      await tester.pumpAndSettle();
    } else {
      await tester.pump();
    }
  }

  testWidgets('OSC 8 file:// opens sheet immediately while stat is pending, then enables Open', (
    tester,
  ) async {
    final statCompleter = Completer<SftpEntry?>();
    final sftp = FakeSftpSession(
      home: '/home/dev',
      tree: {
        '/home/dev': [_dir('/home/dev/docs', 'docs')],
        '/home/dev/docs': [
          _file('/home/dev/docs/guide.md', 'guide.md'),
          _file('/home/dev/docs/notes.txt', 'notes.txt'),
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

    statCompleter.complete(_file('/home/dev/docs/guide.md', 'guide.md'));
    await tester.pumpAndSettle();
    await tester.pump(const Duration(seconds: 1));

    expect(find.text('Checking…'), findsNothing);
    expect(find.text('Copy'), findsOneWidget);
    expect(find.text('Folder'), findsOneWidget);
    expect(find.text('Open'), findsOneWidget);

    await tester.tap(find.text('Open'));
    await tester.pumpAndSettle();

    expect(find.byType(TerminalFilesPanel), findsOneWidget);
    expect(find.byType(TerminalFileViewer), findsOneWidget);
    expect(find.text('Hello Guide'), findsOneWidget);
  });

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
        '/home/dev/docs': [_file('/home/dev/docs/notes.txt', 'notes.txt')],
      },
    );
    await pumpPage(tester, sftp: sftp, output: 'see ~/docs/notes.txt\r\n');

    await tapCell(tester, const VtCellOffset(8, 0));
    expect(find.text('~/docs/notes.txt'), findsOneWidget);

    await tester.tap(find.text('Copy'));
    await tester.pumpAndSettle();

    expect(copiedText, '/home/dev/docs/notes.txt');
    expect(find.text('Path copied'), findsOneWidget);
  });

  testWidgets('Folder action on a file opens Files panel in its parent directory', (
    tester,
  ) async {
    final sftp = FakeSftpSession(
      home: '/home/dev',
      tree: {
        '/home/dev/project': [_dir('/home/dev/project/src', 'src')],
        '/home/dev/project/src': [
          _file('/home/dev/project/src/app.dart', 'app.dart'),
          _file('/home/dev/project/src/util.dart', 'util.dart'),
        ],
      },
    );
    await pumpPage(
      tester,
      sftp: sftp,
      output: 'edit src/app.dart:42\r\n',
    );

    await tapCell(tester, const VtCellOffset(8, 0));
    expect(find.text('app.dart'), findsOneWidget);
    expect(find.text('Folder'), findsOneWidget);

    await tester.tap(find.text('Folder'));
    await tester.pumpAndSettle();

    expect(find.byType(TerminalFilesPanel), findsOneWidget);
    expect(find.byType(TerminalFileViewer), findsNothing);
    expect(find.text('/home/dev/project/src'), findsOneWidget);
    expect(find.text('util.dart'), findsOneWidget);
  });

  testWidgets('tapping an existing directory offers Copy and Open folder', (
    tester,
  ) async {
    final sftp = FakeSftpSession(
      home: '/home/dev',
      tree: {
        '/home/dev/project': [_dir('/home/dev/project/docs', 'docs')],
        '/home/dev/project/docs': [
          _file('/home/dev/project/docs/spec.md', 'spec.md'),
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
    await tester.pumpAndSettle();

    expect(find.byType(TerminalFilesPanel), findsOneWidget);
    expect(find.text('/home/dev/project/docs'), findsOneWidget);
    expect(find.text('spec.md'), findsOneWidget);
  });

  testWidgets(
    'missing OSC 8 file shows inline File not found on node while plain-text miss is silent',
    (tester) async {
      final sftp = FakeSftpSession(home: '/home/dev', tree: {'/home/dev': []});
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

  testWidgets('stat error on OSC 8 file shows inline Could not inspect file', (
    tester,
  ) async {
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
  });

  testWidgets('disconnected tap on OSC 8 toasts Not connected while plain text is silent', (
    tester,
  ) async {
    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();
    final workspace = TerminalWorkspaceController(
      _HangingTerminalRepository(),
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
  });

  testWidgets('stale in-flight stat is discarded when user taps elsewhere', (
    tester,
  ) async {
    final statCompleter = Completer<SftpEntry?>();
    final sftp = FakeSftpSession(
      home: '/home/dev',
      tree: {'/tmp': [_file('/tmp/slow.txt', 'slow.txt')]},
      onStat: (_) => statCompleter.future,
    );
    await pumpPage(
      tester,
      sftp: sftp,
      output: '/tmp/slow.txt plain\r\n',
    );

    // Tap the path (starts slow stat).
    await tapCell(tester, const VtCellOffset(4, 0), settle: false);
    // Tap plain text before stat finishes -> increments tap generation.
    await tapCell(tester, const VtCellOffset(16, 0), settle: false);

    statCompleter.complete(_file('/tmp/slow.txt', 'slow.txt'));
    await tester.pumpAndSettle();
    await tester.pump(const Duration(seconds: 1));

    expect(find.text('slow.txt'), findsNothing);
    expect(find.text('Open'), findsNothing);
  });

  testWidgets('delayed stat does not stack confirmation sheet over an open Files panel', (
    tester,
  ) async {
    final statCompleter = Completer<SftpEntry?>();
    final sftp = FakeSftpSession(
      home: '/home/dev',
      tree: {
        '/home/dev': [_dir('/home/dev/project', 'project')],
        '/home/dev/project': [_file('/home/dev/project/README.md', 'README.md')],
        '/tmp': [_file('/tmp/slow.txt', 'slow.txt')],
      },
      onStat: (_) => statCompleter.future,
    );
    await pumpPage(
      tester,
      sftp: sftp,
      output: '/tmp/slow.txt\r\n',
    );

    // Start slow plain-text stat.
    await tapCell(tester, const VtCellOffset(4, 0), settle: false);

    // Open the Files panel before stat completes.
    await tester.tap(find.byTooltip('Files'));
    await tester.pumpAndSettle();
    expect(find.byType(TerminalFilesPanel), findsOneWidget);

    // Complete the stale stat while the Files panel is open.
    statCompleter.complete(_file('/tmp/slow.txt', 'slow.txt'));
    await tester.pumpAndSettle();
    await tester.pump(const Duration(seconds: 1));

    // Confirmation sheet must NOT stack on top of the Files panel.
    expect(find.text('slow.txt'), findsNothing);
    expect(find.byType(TerminalFilesPanel), findsOneWidget);
  });

  testWidgets(
    'with mouse reporting enabled, OSC 8 file:// is reserved while plain-text slash tokens still forward clicks',
    (tester) async {
      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {'/tmp': [_file('/tmp/a.txt', 'a.txt')]},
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
      await tester.pumpAndSettle();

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
      const uploadTildePath = '~/.cache/tunn.sh/uploads/2026-12-10/IMG_6340.png';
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
            _file(uploadAbsPath, 'IMG_6340.png', size: pngBytes.length),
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
      final escapedReports =
          mouseReports.map((data) => data.replaceAll('\x1b', r'\x1b')).toList();
      expect(
        find.text('IMG_6340.png'),
        findsOneWidget,
        reason:
            'Expected file sheet to open; forwarded mouse reports: $escapedReports',
      );
      expect(mouseReports, isEmpty);
      expect(find.text('Open'), findsOneWidget);

      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();

      expect(find.byType(TerminalFilesPanel), findsOneWidget);
      expect(find.byType(TerminalFileViewer), findsOneWidget);
      expect(find.byType(InteractiveViewer), findsOneWidget);
      expect(find.byType(Image), findsOneWidget);
      expect(find.text('Could not decode the image'), findsNothing);
    },
  );

  testWidgets('file confirmation sheet fits Copy, Folder, and Open on one line at 360dp', (
    tester,
  ) async {
    final sftp = FakeSftpSession(
      home: '/home/dev',
      tree: {
        '/home/dev/docs': [
          _file(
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
  });

  testWidgets(
    'with mouse reporting enabled, stale plain-text stat does not forward phantom mouse click or open sheet',
    (tester) async {
      final statCompleter = Completer<SftpEntry?>();
      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          '/home/dev': [_dir('/home/dev/project', 'project')],
          '/home/dev/project': [
            _file('/home/dev/project/README.md', 'README.md'),
          ],
          '/tmp': [_file('/tmp/slow.txt', 'slow.txt')],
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
      await tester.pumpAndSettle();
      expect(find.byType(TerminalFilesPanel), findsOneWidget);
      final reportsBeforeComplete = mouseReports().length;

      // Complete the stale stat with a real file.
      statCompleter.complete(_file('/tmp/slow.txt', 'slow.txt'));
      await tester.pumpAndSettle();
      await tester.pump(const Duration(seconds: 1));

      expect(mouseReports().length, reportsBeforeComplete);
      expect(find.text('slow.txt'), findsNothing);
      expect(find.byType(TerminalFilesPanel), findsOneWidget);
    },
  );

  testWidgets(
    'with mouse reporting enabled, later blank-cell tap supersedes pending plain-text stat returning null without phantom click',
    (tester) async {
      final statCompleter = Completer<SftpEntry?>();
      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          '/home/dev': [_dir('/home/dev/project', 'project')],
          '/home/dev/project': [
            _file('/home/dev/project/README.md', 'README.md'),
          ],
          '/tmp': [_file('/tmp/slow.txt', 'slow.txt')],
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

      // Complete cell A's held stat with null; no phantom click or sheet.
      statCompleter.complete(null);
      await tester.pumpAndSettle();
      await tester.pump(const Duration(seconds: 1));

      expect(mouseReports().length, afterB);
      expect(find.text('slow.txt'), findsNothing);
    },
  );

  testWidgets(
    'with mouse reporting enabled, later blank-cell tap supersedes pending plain-text stat returning a file without stale sheet',
    (tester) async {
      final statCompleter = Completer<SftpEntry?>();
      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          '/home/dev': [_dir('/home/dev/project', 'project')],
          '/home/dev/project': [
            _file('/home/dev/project/README.md', 'README.md'),
          ],
          '/tmp': [_file('/tmp/slow.txt', 'slow.txt')],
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

      // Complete cell A's held stat with a real file; no stale sheet or extra click.
      statCompleter.complete(_file('/tmp/slow.txt', 'slow.txt'));
      await tester.pumpAndSettle();
      await tester.pump(const Duration(seconds: 1));

      expect(find.text('slow.txt'), findsNothing);
      expect(mouseReports().length, afterB);
    },
  );

  testWidgets(
    'TerminalSurface invokes onTapTerminal once and forwards one mouse click for a non-file plain-text path',
    (tester) async {
      final wireSession = TrackableTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('surface-race-2'),
        repository: ImmediateTerminalRepository(wireSession),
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

      controller.writeTerminal('$enableMouseReporting/tmp/not-a-file.txt\r\n');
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
      await tester.pumpAndSettle();
      expect(taps, 2);
      expect(mouseReports().length, 2);
    },
  );
}
