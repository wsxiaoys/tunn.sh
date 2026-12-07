import 'dart:async';
import 'dart:convert';

import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/sftp/domain/sftp_entry.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';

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
    controller.terminal.write(output);
    await tester.pump();
    return (workspace: workspace, controller: controller, wire: wire);
  }

  Future<void> tapCell(
    WidgetTester tester,
    CellOffset cell, {
    bool settle = true,
  }) async {
    final render = tester
        .state<TerminalViewState>(find.byType(TerminalView))
        .renderTerminal;
    final local =
        render.getOffset(cell) +
        Offset(render.cellSize.width / 2, render.cellSize.height / 2);
    await tester.tapAt(render.localToGlobal(local));
    if (settle) {
      await tester.pumpAndSettle();
      await tester.pump(const Duration(seconds: 1));
    } else {
      await tester.pump();
    }
  }

  testWidgets('tapping an OSC 8 file:// link opens confirmation sheet and views file', (
    tester,
  ) async {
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
    );
    await pumpPage(
      tester,
      sftp: sftp,
      output:
          '${osc8('file://workstation-a/home/dev/docs/guide.md#L12-L20', 'guide.md')}\r\n',
    );

    await tapCell(tester, const CellOffset(2, 0));

    expect(find.text('guide.md'), findsOneWidget);
    expect(find.text('/home/dev/docs/guide.md:12'), findsOneWidget);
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

    await tapCell(tester, const CellOffset(8, 0));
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

    await tapCell(tester, const CellOffset(8, 0));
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

    await tapCell(tester, const CellOffset(10, 0));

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

  testWidgets('missing OSC 8 file toasts File not found while missing plain text is silent', (
    tester,
  ) async {
    final sftp = FakeSftpSession(home: '/home/dev', tree: {'/home/dev': []});
    await pumpPage(
      tester,
      sftp: sftp,
      output:
          '${osc8('file:///tmp/missing.txt', 'missing')}\r\n'
          'plain /tmp/also-missing.txt\r\n',
    );

    // Plain-text miss: silent.
    await tapCell(tester, const CellOffset(10, 1));
    expect(find.text('File not found'), findsNothing);
    expect(find.text('Open'), findsNothing);

    // OSC 8 miss: shows toast.
    await tapCell(tester, const CellOffset(2, 0));
    expect(find.text('File not found'), findsOneWidget);
    expect(find.text('Open'), findsNothing);
  });

  testWidgets('stat error on OSC 8 file toasts Could not inspect file', (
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

    await tapCell(tester, const CellOffset(1, 0));
    expect(find.text('Could not inspect file'), findsOneWidget);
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
    await tapCell(tester, const CellOffset(4, 0), settle: false);
    // Tap plain text before stat finishes -> increments tap generation.
    await tapCell(tester, const CellOffset(16, 0), settle: false);

    statCompleter.complete(_file('/tmp/slow.txt', 'slow.txt'));
    await tester.pumpAndSettle();
    await tester.pump(const Duration(seconds: 1));

    expect(find.text('slow.txt'), findsNothing);
    expect(find.text('Open'), findsNothing);
  });

  testWidgets('with mouse reporting enabled, tapping a file link writes no mouse report', (
    tester,
  ) async {
    final sftp = FakeSftpSession(
      home: '/home/dev',
      tree: {'/tmp': [_file('/tmp/a.txt', 'a.txt')]},
    );
    final result = await pumpPage(
      tester,
      sftp: sftp,
      output:
          '$enableMouseReporting${osc8('file:///tmp/a.txt', 'file')} /tmp/a.txt plain\r\n',
    );

    List<String> mouseReports() => result.wire.sent
        .map(utf8.decode)
        .where((data) => data.contains('\x1b[<'))
        .toList();

    // Tap OSC 8 file link: reserved.
    await tapCell(tester, const CellOffset(1, 0));
    expect(mouseReports(), isEmpty);
    expect(find.text('a.txt'), findsOneWidget);

    // Dismiss sheet.
    await tester.tapAt(const Offset(10, 10));
    await tester.pumpAndSettle();

    // Tap plain-text file path: reserved.
    await tapCell(tester, const CellOffset(8, 0));
    expect(mouseReports(), isEmpty);
    expect(find.text('a.txt'), findsOneWidget);

    // Dismiss sheet.
    await tester.tapAt(const Offset(10, 10));
    await tester.pumpAndSettle();

    // Tap plain non-path word: forwarded as SGR mouse click.
    await tapCell(tester, const CellOffset(18, 0));
    expect(mouseReports(), isNotEmpty);
  });

  testWidgets('file confirmation sheet fits Copy, Folder, and Open on one line at 360dp', (
    tester,
  ) async {
    final sftp = FakeSftpSession(
      home: '/home/dev',
      tree: {
        '/home/dev/docs': [
          _file('/home/dev/docs/very_long_file_name_for_mobile.md', 'very_long_file_name_for_mobile.md'),
        ],
      },
    );
    await pumpPage(
      tester,
      sftp: sftp,
      surfaceSize: const Size(360, 740),
      output: '~/docs/very_long_file_name_for_mobile.md\r\n',
    );

    await tapCell(tester, const CellOffset(5, 0));

    final copyRect = tester.getRect(find.text('Copy'));
    final folderRect = tester.getRect(find.text('Folder'));
    final openRect = tester.getRect(find.text('Open'));
    expect((copyRect.center.dy - folderRect.center.dy).abs(), lessThan(4));
    expect((folderRect.center.dy - openRect.center.dy).abs(), lessThan(4));
    expect(tester.takeException(), isNull);
  });
}
