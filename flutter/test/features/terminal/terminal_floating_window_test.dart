import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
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

class _MutableSftp implements SftpSession {
  _MutableSftp({required this.home, required this.tree, required this.files});

  final String home;
  final Map<String, List<SftpEntry>> tree;
  final Map<String, Uint8List> files;
  Completer<Uint8List>? readGate;

  @override
  Future<String> resolve(String path) async => path == '.' ? home : path;

  @override
  Future<List<SftpEntry>> list(String path) async =>
      tree[path] ?? const <SftpEntry>[];

  @override
  Future<Uint8List> read(
    String path, {
    void Function(int bytesRead, int? total)? onProgress,
  }) async {
    final gate = readGate;
    if (gate != null) {
      readGate = null;
      return gate.future;
    }
    final bytes = files[path];
    if (bytes == null) {
      throw StateError('Missing file: $path');
    }
    return bytes;
  }

  @override
  Future<SftpEntry?> stat(String path) async => null;

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) async {}

  @override
  Future<void> makeDirectory(String path) async {}

  @override
  Future<void> delete(SftpEntry entry) async {}

  @override
  Future<void> rename(String from, String to) async {}

  @override
  Future<void> close() async {}
}

class _AuxTerminalSession extends TrackableTerminalSession
    implements SshSessionAux {
  _AuxTerminalSession({
    required this.sftp,
    required this.cwd,
    this.execResults = const {},
  });

  final SftpSession sftp;
  final String cwd;
  final Map<String, ExecOutput> execResults;
  Completer<ExecOutput>? execGate;

  @override
  Future<TermState?> fetchState() async => TermState(cwd: cwd);

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async => TermState(cwd: this.cwd);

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
  }) async {
    final gate = execGate;
    if (gate != null && command.contains('diff')) {
      execGate = null;
      return gate.future;
    }
    return execResults[command] ??
        const ExecOutput(stdout: '', stderr: '', exitCode: 0);
  }

  @override
  Future<SftpSession> openSftp() async => sftp;
}

class _MapTerminalRepository implements SshTerminalRepository {
  _MapTerminalRepository(this._sessionsByHostId);

  final Map<String, SshTerminalSession> _sessionsByHostId;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
  }) async {
    return _sessionsByHostId[host.id] ?? TrackableTerminalSession();
  }
}

SftpEntry _file(String path, String name, {int size = 100}) =>
    SftpEntry(name: name, path: path, kind: SftpEntryKind.file, size: size);

String _longMarkdown(String marker) {
  final buf = StringBuffer('# Heading $marker\n\n');
  for (var i = 0; i < 60; i++) {
    buf.writeln('Line $i for $marker in markdown document.');
  }
  return buf.toString();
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

  Future<
    ({TerminalWorkspaceController workspace, ThemeController themeController})
  >
  pumpPage(
    WidgetTester tester, {
    required Map<String, SshTerminalSession> sessions,
    String initialHostId = 'node-a',
    Size size = const Size(390, 720),
    double bottomInset = 0,
  }) async {
    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();
    final workspace = TerminalWorkspaceController(
      _MapTerminalRepository(sessions),
    );
    addTearDown(workspace.dispose);
    workspace.open(buildHost(initialHostId));

    tester.view.physicalSize = size;
    tester.view.devicePixelRatio = 1.0;
    addTearDown(() {
      tester.view.resetPhysicalSize();
      tester.view.resetDevicePixelRatio();
    });

    await tester.pumpWidget(
      MediaQuery(
        data: MediaQueryData(
          size: size,
          viewInsets: EdgeInsets.only(bottom: bottomInset),
        ),
        child: MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
          ),
        ),
      ),
    );
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 300));
    return (workspace: workspace, themeController: themeController);
  }

  testWidgets(
    'minimizes Markdown viewer with scrollOffset & showSource, restores from cache, and refreshes in background',
    (tester) async {
      final sftp = _MutableSftp(
        home: '/home/u',
        tree: {
          '/home/u/repo': [_file('/home/u/repo/README.md', 'README.md')],
        },
        files: {
          '/home/u/repo/README.md': Uint8List.fromList(
            utf8.encode(_longMarkdown('v1-cached')),
          ),
        },
      );
      final aux = _AuxTerminalSession(sftp: sftp, cwd: '/home/u/repo');
      await pumpPage(tester, sessions: {'node-a': aux});

      // Open Files panel and tap README.md.
      await tester.tap(find.byTooltip('Files'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('README.md'));
      await tester.pumpAndSettle();

      // Switch Markdown to source mode and scroll down.
      await tester.tap(find.byTooltip('Source'));
      await tester.pumpAndSettle();
      expect(find.byTooltip('Preview'), findsOneWidget);

      final scrollFinder = find.descendant(
        of: find.byType(TerminalFileViewer),
        matching: find.byType(SingleChildScrollView),
      );
      final verticalScroll = tester
          .widgetList<SingleChildScrollView>(scrollFinder)
          .firstWhere((s) => s.scrollDirection == Axis.vertical);
      verticalScroll.controller!.jumpTo(180);
      await tester.pump();
      expect(verticalScroll.controller!.offset, closeTo(180, 1));

      // Tap minimize ("Float window").
      await tester.tap(
        find.byKey(const ValueKey('terminal-file-viewer-minimize')),
      );
      await tester.pumpAndSettle();

      // Viewer closed and returned to Files panel; dismiss the panel to return
      // to the terminal where the floating window starts tucked into the slim
      // edge handle.
      expect(find.byType(TerminalFileViewer), findsNothing);
      expect(find.byType(TerminalFilesPanel), findsOneWidget);
      await tester.tap(
        find.descendant(
          of: find.byType(TerminalFilesPanel),
          matching: find.byTooltip('Close'),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.byType(TerminalFilesPanel), findsNothing);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
      expect(find.byKey(TerminalFloatingDock.cardKey), findsNothing);
      expect(find.byKey(TerminalFloatingDock.bubbleKey), findsOneWidget);

      // Tap edge handle to expand PiP mini-preview card with miniature text.
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      expect(find.byKey(TerminalFloatingDock.cardKey), findsOneWidget);
      expect(
        find.descendant(
          of: find.byKey(TerminalFloatingDock.cardKey),
          matching: find.textContaining('# Heading v1-cached'),
        ),
        findsOneWidget,
      );

      // Hold the background refresh so we can verify instant cache restore first.
      final refreshGate = Completer<Uint8List>();
      sftp.readGate = refreshGate;

      // 1-tap PiP card restores viewer directly (bypassing Files panel) from
      // cache with saved state.
      await tester.tap(find.byKey(TerminalFloatingDock.cardKey));
      await tester.pumpAndSettle();

      expect(find.byType(TerminalFilesPanel), findsNothing);
      expect(find.byType(TerminalFileViewer), findsOneWidget);
      expect(find.byTooltip('Preview'), findsOneWidget);
      expect(find.textContaining('v1-cached'), findsOneWidget);
      final restoredScroll = tester
          .widgetList<SingleChildScrollView>(
            find.descendant(
              of: find.byType(TerminalFileViewer),
              matching: find.byType(SingleChildScrollView),
            ),
          )
          .firstWhere((s) => s.scrollDirection == Axis.vertical);
      expect(restoredScroll.controller!.offset, closeTo(180, 1));

      // Now complete background refresh with updated file contents.
      refreshGate.complete(
        Uint8List.fromList(utf8.encode(_longMarkdown('v2-fresh'))),
      );
      await tester.pumpAndSettle();
      expect(find.textContaining('v2-fresh'), findsOneWidget);
    },
  );

  testWidgets(
    'multiple floated items render side-by-side with 1-tap restore, per-card close, and switcher via long-press',
    (tester) async {
      final sftp = _MutableSftp(
        home: '/home/u',
        tree: {
          '/home/u/repo': [
            _file('/home/u/repo/a.md', 'a.md'),
            _file('/home/u/repo/b.md', 'b.md'),
            _file('/home/u/repo/c.md', 'c.md'),
          ],
        },
        files: {
          '/home/u/repo/a.md': Uint8List.fromList(utf8.encode('# Alpha')),
          '/home/u/repo/b.md': Uint8List.fromList(utf8.encode('# Beta')),
          '/home/u/repo/c.md': Uint8List.fromList(utf8.encode('# Gamma')),
        },
      );
      final aux = _AuxTerminalSession(sftp: sftp, cwd: '/home/u/repo');
      final env = await pumpPage(tester, sessions: {'node-a': aux});

      final itemA = TerminalFloatingItem(
        id: TerminalFloatingItem.idFor('/home/u/repo/a.md'),
        nodeId: 'node-a',
        path: '/home/u/repo/a.md',
        title: 'a.md',
        subtitle: '~/repo',
        cachedText: '# Alpha',
        floatedAt: DateTime(2026),
      );
      final itemB = TerminalFloatingItem(
        id: TerminalFloatingItem.idFor('/home/u/repo/b.md'),
        nodeId: 'node-a',
        path: '/home/u/repo/b.md',
        title: 'b.md',
        subtitle: '~/repo',
        cachedText: '# Beta',
        floatedAt: DateTime(2026),
      );

      env.workspace.floatingWindows.floatItem(itemA);
      env.workspace.floatingWindows.floatItem(itemB);
      await tester.pumpAndSettle();

      // Multi-card float starts tucked; tap the edge handle to expand.
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();

      // Both cards render side-by-side simultaneously with no overlap.
      final cardAFinder = find.byKey(TerminalFloatingDock.cardKeyFor(itemA.id));
      final cardBFinder = find.byKey(TerminalFloatingDock.cardKeyFor(itemB.id));
      expect(cardAFinder, findsOneWidget);
      expect(cardBFinder, findsOneWidget);
      expect(find.text('a.md'), findsOneWidget);
      expect(find.text('b.md'), findsOneWidget);

      final rectA = tester.getRect(cardAFinder);
      final rectB = tester.getRect(cardBFinder);
      expect(rectA.right <= rectB.left || rectB.right <= rectA.left, isTrue);

      // 1-tap on b.md card directly restores b.md while keeping it floated.
      await tester.tap(cardBFinder);
      await tester.pumpAndSettle();
      expect(find.byType(TerminalFileViewer), findsOneWidget);
      expect(find.text('b.md'), findsOneWidget);
      expect(env.workspace.floatingWindows.itemsForNode('node-a').length, 2);
      expect(env.workspace.floatingWindows.tucked, isTrue);

      // Re-minimize b.md -> starts tucked; expand to see both side-by-side.
      await tester.tap(
        find.byKey(const ValueKey('terminal-file-viewer-minimize')),
      );
      await tester.pumpAndSettle();
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      expect(cardAFinder, findsOneWidget);
      expect(cardBFinder, findsOneWidget);

      // 1-tap X on a.md directly dismisses a.md while leaving b.md visible.
      await tester.tap(
        find.byKey(TerminalFloatingDock.cardCloseKeyFor(itemA.id)),
      );
      await tester.pumpAndSettle();
      expect(cardAFinder, findsNothing);
      expect(cardBFinder, findsOneWidget);
      expect(env.workspace.floatingWindows.itemsForNode('node-a').length, 1);

      // Float c.md as well (auto-tucks into the edge handle), and long-press
      // the handle to open the switcher sheet (per-item remove + Clear all).
      env.workspace.floatingWindows.floatItem(
        TerminalFloatingItem(
          id: TerminalFloatingItem.idFor('/home/u/repo/c.md'),
          nodeId: 'node-a',
          path: '/home/u/repo/c.md',
          title: 'c.md',
          subtitle: '~/repo',
          cachedText: '# Gamma',
          floatedAt: DateTime(2026),
        ),
      );
      await tester.pumpAndSettle();
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);

      await tester.longPress(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      expect(find.text('Floating windows'), findsOneWidget);
      expect(find.text('c.md'), findsOneWidget);
      expect(find.text('b.md'), findsOneWidget);

      // Remove one item via trailing X button in switcher.
      await tester.tap(find.byTooltip('Remove').first);
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.itemsForNode('node-a').length, 1);

      // Clear all empties the dock completely.
      await tester.tap(find.text('Clear all'));
      await tester.pumpAndSettle();

      expect(env.workspace.floatingWindows.hasItemsForNode('node-a'), isFalse);
      expect(find.byKey(TerminalFloatingDock.cardKey), findsNothing);
      expect(find.byKey(TerminalFloatingDock.bubbleKey), findsNothing);
    },
  );

  testWidgets(
    'floating 5 items on a 390px phone renders horizontally scrollable strip without overflow',
    (tester) async {
      final env = await pumpPage(
        tester,
        sessions: {'node-a': TrackableTerminalSession()},
      );

      for (var i = 1; i <= 5; i++) {
        env.workspace.floatingWindows.floatItem(
          TerminalFloatingItem(
            id: TerminalFloatingItem.idFor('/repo/doc_$i.md'),
            nodeId: 'node-a',
            path: '/repo/doc_$i.md',
            title: 'doc_$i.md',
            subtitle: '~/repo',
            cachedText: '# Document $i\nLine 2',
            floatedAt: DateTime(2026),
          ),
        );
      }
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();

      expect(tester.takeException(), isNull);
      final dockRect = tester.getRect(
        find.byKey(TerminalFloatingDock.bubbleKey),
      );
      expect(dockRect.left, greaterThanOrEqualTo(0));
      expect(dockRect.right, lessThanOrEqualTo(390));
      expect(
        find.byKey(
          TerminalFloatingDock.cardKeyFor(
            TerminalFloatingItem.idFor('/repo/doc_5.md'),
          ),
        ),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    '1-tap X close button on PiP card removes item and hides dock when last card closes',
    (tester) async {
      final env = await pumpPage(
        tester,
        sessions: {'node-a': TrackableTerminalSession()},
      );

      for (final name in ['first.md', 'second.md']) {
        env.workspace.floatingWindows.floatItem(
          TerminalFloatingItem(
            id: TerminalFloatingItem.idFor('/repo/$name'),
            nodeId: 'node-a',
            path: '/repo/$name',
            title: name,
            subtitle: '~/repo',
            cachedText: '# Content of $name',
            floatedAt: DateTime(2026),
          ),
        );
      }
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();

      // Both cards are visible side-by-side (second.md is primary).
      expect(find.text('second.md'), findsOneWidget);
      expect(find.text('first.md'), findsOneWidget);

      // 1-tap X on primary card removes second.md; first.md remains.
      await tester.tap(find.byKey(TerminalFloatingDock.cardCloseKey));
      await tester.pumpAndSettle();
      expect(find.byType(TerminalFileViewer), findsNothing);
      expect(env.workspace.floatingWindows.itemsForNode('node-a').length, 1);
      expect(find.text('second.md'), findsNothing);
      expect(find.text('first.md'), findsOneWidget);

      // 1-tap X again removes the last item and hides the dock completely.
      await tester.tap(find.byKey(TerminalFloatingDock.cardCloseKey));
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.hasItemsForNode('node-a'), isFalse);
      expect(find.byKey(TerminalFloatingDock.cardKey), findsNothing);
    },
  );

  testWidgets(
    'dragging card outward tucks into slim edge handle and tapping handle untucks back to PiP card',
    (tester) async {
      final env = await pumpPage(
        tester,
        sessions: {'node-a': TrackableTerminalSession()},
      );

      env.workspace.floatingWindows.floatItem(
        TerminalFloatingItem(
          id: TerminalFloatingItem.idFor('/repo/plan.md'),
          nodeId: 'node-a',
          path: '/repo/plan.md',
          title: 'plan.md',
          subtitle: '~/repo',
          cachedText: '# Architecture Plan\nLine 2',
          floatedAt: DateTime(2026),
        ),
      );
      await tester.pumpAndSettle();

      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
      expect(find.byKey(TerminalFloatingDock.cardKey), findsNothing);

      // Tap slim edge handle -> expands smoothly into PiP card.
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();

      expect(env.workspace.floatingWindows.tucked, isFalse);
      expect(find.byKey(TerminalFloatingDock.cardKey), findsOneWidget);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsNothing);

      // Drag outward past the right edge threshold to tuck.
      await tester.drag(
        find.byKey(TerminalFloatingDock.cardKey),
        const Offset(70, 0),
      );
      await tester.pumpAndSettle();

      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(
        env.workspace.floatingWindows.edge,
        TerminalFloatingDockEdge.right,
      );
      expect(find.byKey(TerminalFloatingDock.cardKey), findsNothing);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);

      final handleRect = tester.getRect(
        find.byKey(TerminalFloatingDock.edgeHandleKey),
      );
      expect(handleRect.width, closeTo(TerminalFloatingDock.handleWidth, 1));
      expect(handleRect.height, closeTo(TerminalFloatingDock.handleHeight, 1));
      expect(handleRect.right, closeTo(390, 1));

      // Tap slim edge handle -> expands smoothly back into PiP card.
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();

      expect(env.workspace.floatingWindows.tucked, isFalse);
      expect(find.byKey(TerminalFloatingDock.cardKey), findsOneWidget);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsNothing);

      // Tuck again, then drag inward past 36px to untuck.
      await tester.drag(
        find.byKey(TerminalFloatingDock.cardKey),
        const Offset(70, 0),
      );
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isTrue);

      await tester.drag(
        find.byKey(TerminalFloatingDock.edgeHandleKey),
        const Offset(-70, 0),
      );
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isFalse);
      expect(find.byKey(TerminalFloatingDock.cardKey), findsOneWidget);
    },
  );

  testWidgets('floating windows are strictly scoped per node', (tester) async {
    final sftpA = _MutableSftp(
      home: '/home/a',
      tree: {'/home/a': const []},
      files: const {},
    );
    final sftpB = _MutableSftp(
      home: '/home/b',
      tree: {'/home/b': const []},
      files: const {},
    );
    final env = await pumpPage(
      tester,
      sessions: {
        'node-a': _AuxTerminalSession(sftp: sftpA, cwd: '/home/a'),
        'node-b': _AuxTerminalSession(sftp: sftpB, cwd: '/home/b'),
      },
    );

    env.workspace.floatingWindows.floatItem(
      TerminalFloatingItem(
        id: TerminalFloatingItem.idFor('/home/a/notes.md'),
        nodeId: 'node-a',
        path: '/home/a/notes.md',
        title: 'notes.md',
        subtitle: '~',
        cachedText: 'hello',
        floatedAt: DateTime(2026),
      ),
    );
    await tester.pumpAndSettle();
    expect(find.byKey(TerminalFloatingDock.bubbleKey), findsOneWidget);

    // Switch to node-b -> bubble disappears.
    final sessionA = env.workspace.activeSession!;
    env.workspace.open(buildHost('node-b'));
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 300));
    expect(find.byKey(TerminalFloatingDock.bubbleKey), findsNothing);

    // Switch back to node-a -> bubble reappears.
    env.workspace.activate(sessionA);
    await tester.pumpAndSettle();
    expect(find.byKey(TerminalFloatingDock.bubbleKey), findsOneWidget);
  });

  testWidgets('dragging snaps to left/right edge and dismiss zone clears all', (
    tester,
  ) async {
    final env = await pumpPage(
      tester,
      sessions: {'node-a': TrackableTerminalSession()},
    );

    env.workspace.floatingWindows.floatItem(
      TerminalFloatingItem(
        id: TerminalFloatingItem.idFor('/a.txt'),
        nodeId: 'node-a',
        path: '/a.txt',
        title: 'a.txt',
        subtitle: '/',
        floatedAt: DateTime(2026),
      ),
    );
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
    await tester.pumpAndSettle();

    expect(env.workspace.floatingWindows.edge, TerminalFloatingDockEdge.right);
    final rightRect = tester.getRect(find.byKey(TerminalFloatingDock.cardKey));
    expect(
      rightRect.right,
      closeTo(390 - TerminalFloatingDock.cardEdgeInset, 1),
    );

    // Drag across horizontal midpoint to the left edge without pushing off-screen.
    await tester.drag(
      find.byKey(TerminalFloatingDock.cardKey),
      const Offset(-220, 0),
    );
    await tester.pumpAndSettle();

    expect(env.workspace.floatingWindows.edge, TerminalFloatingDockEdge.left);
    expect(env.workspace.floatingWindows.tucked, isFalse);
    final leftRect = tester.getRect(find.byKey(TerminalFloatingDock.cardKey));
    expect(leftRect.left, closeTo(TerminalFloatingDock.cardEdgeInset, 1));

    // Drag back across midpoint to the right edge.
    await tester.drag(
      find.byKey(TerminalFloatingDock.cardKey),
      const Offset(220, 0),
    );
    await tester.pumpAndSettle();
    expect(env.workspace.floatingWindows.edge, TerminalFloatingDockEdge.right);
    expect(env.workspace.floatingWindows.tucked, isFalse);

    // Drag into bottom-center dismiss zone -> dismisses all items.
    final dockRect = tester.getRect(find.byType(TerminalFloatingDock));
    final cardCenter = tester.getCenter(
      find.byKey(TerminalFloatingDock.cardKey),
    );
    final dismissTarget = Offset(dockRect.center.dx, dockRect.bottom - 36);
    await tester.drag(
      find.byKey(TerminalFloatingDock.cardKey),
      dismissTarget - cardCenter,
    );
    await tester.pumpAndSettle();

    expect(env.workspace.floatingWindows.hasItemsForNode('node-a'), isFalse);
    expect(find.byKey(TerminalFloatingDock.cardKey), findsNothing);
  });

  testWidgets('dismiss zone renders a neutral trash-bin icon without red', (
    tester,
  ) async {
    final env = await pumpPage(
      tester,
      sessions: {'node-a': TrackableTerminalSession()},
    );

    env.workspace.floatingWindows.floatItem(
      TerminalFloatingItem(
        id: TerminalFloatingItem.idFor('/a.txt'),
        nodeId: 'node-a',
        path: '/a.txt',
        title: 'a.txt',
        subtitle: '/',
        floatedAt: DateTime(2026),
      ),
    );
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
    await tester.pumpAndSettle();

    final cardCenter = tester.getCenter(
      find.byKey(TerminalFloatingDock.cardKey),
    );
    final gesture = await tester.startGesture(cardCenter);
    await gesture.moveBy(const Offset(-24, 16));
    await tester.pump();
    await gesture.moveBy(const Offset(-16, 16));
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 200));

    final dismissFinder = find.byKey(TerminalFloatingDock.dismissZoneKey);
    expect(dismissFinder, findsOneWidget);
    expect(
      find.descendant(of: dismissFinder, matching: find.text('Dismiss')),
      findsNothing,
    );
    final idleIcon = tester.widget<Icon>(
      find.descendant(
        of: dismissFinder,
        matching: find.byIcon(Icons.delete_outline_rounded),
      ),
    );
    final brightness = Theme.of(tester.element(dismissFinder)).brightness;
    expect(
      idleIcon.color,
      env.themeController.palette.mutedForegroundFor(brightness),
    );
    expect(
      idleIcon.color,
      isNot(env.themeController.palette.dangerFor(brightness)),
    );

    // Drag over the dismiss zone -> switches to filled trash icon, still neutral.
    final dockRect = tester.getRect(find.byType(TerminalFloatingDock));
    await gesture.moveTo(Offset(dockRect.center.dx, dockRect.bottom - 36));
    await tester.pump();
    final activeIcon = tester.widget<Icon>(
      find.descendant(
        of: dismissFinder,
        matching: find.byIcon(Icons.delete_rounded),
      ),
    );
    expect(
      activeIcon.color,
      env.themeController.palette.foregroundFor(brightness),
    );
    expect(
      activeIcon.color,
      isNot(env.themeController.palette.dangerFor(brightness)),
    );

    await gesture.cancel();
    await tester.pumpAndSettle();
  });

  testWidgets(
    'repositions cleanly on keyboard inset and avoids overlapping scroll-to-bottom button',
    (tester) async {
      final env = await pumpPage(
        tester,
        sessions: {'node-a': TrackableTerminalSession()},
      );
      final session = env.workspace.activeSession!;

      // Park bubble at the very bottom-right (verticalFraction = 1.0).
      env.workspace.floatingWindows.setDockPosition(
        edge: TerminalFloatingDockEdge.right,
        verticalFraction: 1.0,
      );
      env.workspace.floatingWindows.floatItem(
        TerminalFloatingItem(
          id: TerminalFloatingItem.idFor('/a.txt'),
          nodeId: 'node-a',
          path: '/a.txt',
          title: 'a.txt',
          subtitle: '/',
          floatedAt: DateTime(2026),
        ),
      );
      await tester.pumpAndSettle();

      // Write scrollback and scroll up so TerminalScrollToBottomButton appears.
      final buf = StringBuffer();
      for (var i = 0; i < 120; i++) {
        buf.write('line $i\r\n');
      }
      session.writeTerminal(buf.toString());
      await tester.pump();
      final scrollController = tester
          .widget<VtTerminalView>(find.byType(VtTerminalView))
          .scrollController!;
      scrollController.jumpTo(0);
      await tester.pumpAndSettle();

      expect(
        tester
            .widget<TerminalScrollToBottomButton>(
              find.byType(TerminalScrollToBottomButton),
            )
            .visible,
        isTrue,
      );

      final bubbleRect = tester.getRect(
        find.byKey(TerminalFloatingDock.bubbleKey),
      );
      final scrollBtnRect = tester.getRect(
        find.byKey(TerminalScrollToBottomButton.buttonKey),
      );
      // Bubble stays strictly above the scroll-to-bottom button (zero overlap).
      expect(bubbleRect.bottom, lessThanOrEqualTo(scrollBtnRect.top));

      // Now simulate soft keyboard opening (bottom viewInset = 280).
      await tester.pumpWidget(
        MediaQuery(
          data: const MediaQueryData(
            size: Size(390, 720),
            viewInsets: EdgeInsets.only(bottom: 280),
          ),
          child: MaterialApp(
            home: SizedBox(
              width: 390,
              height: 720,
              child: TerminalPage(
                workspace: env.workspace,
                themeController: env.themeController,
                sftpRepository: NoNetworkSftpRepository(),
              ),
            ),
          ),
        ),
      );
      await tester.pumpAndSettle();

      final shrunkBubbleRect = tester.getRect(
        find.byKey(TerminalFloatingDock.bubbleKey),
      );
      final composeRect = tester.getRect(find.byType(TerminalComposeInputBar));
      final dockRect = tester.getRect(find.byType(TerminalFloatingDock));
      expect(shrunkBubbleRect.top, greaterThanOrEqualTo(dockRect.top));
      expect(shrunkBubbleRect.bottom, lessThanOrEqualTo(composeRect.top));
    },
  );

  testWidgets(
    'cancelled pan over dismiss zone does not dismiss floated items',
    (tester) async {
      final env = await pumpPage(
        tester,
        sessions: {'node-a': TrackableTerminalSession()},
      );
      env.workspace.floatingWindows.floatItem(
        TerminalFloatingItem(
          id: TerminalFloatingItem.idFor('/a.txt'),
          nodeId: 'node-a',
          path: '/a.txt',
          title: 'a.txt',
          subtitle: '/',
          floatedAt: DateTime(2026),
        ),
      );
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();

      final dockRect = tester.getRect(find.byType(TerminalFloatingDock));
      final bubbleCenter = tester.getCenter(
        find.byKey(TerminalFloatingDock.bubbleKey),
      );
      final dismissTarget = Offset(dockRect.center.dx, dockRect.bottom - 36);

      final gesture = await tester.startGesture(bubbleCenter);
      await gesture.moveTo(dismissTarget);
      await tester.pump();
      await gesture.cancel();
      await tester.pumpAndSettle();

      expect(env.workspace.floatingWindows.hasItemsForNode('node-a'), isTrue);
      expect(find.byKey(TerminalFloatingDock.bubbleKey), findsOneWidget);
    },
  );

  testWidgets(
    'silent refresh transitioning to binary clears stale cached text and hides text actions',
    (tester) async {
      final sftp = _MutableSftp(
        home: '/home/dev',
        tree: const {},
        files: {
          '/home/dev/notes.md': Uint8List.fromList([0x00, 0x01, 0x02, 0x03]),
        },
      );
      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalFileViewer(
              sftp: sftp,
              path: '/home/dev/notes.md',
              name: 'notes.md',
              subtitle: '~',
              palette: themeController.palette,
              brightness: Brightness.dark,
              initialText: '# Stale cached markdown',
              onBack: () {},
              onInsert: (_) {},
              onMinimize: (_) {},
            ),
          ),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.text('Binary file'), findsOneWidget);
      expect(find.byTooltip('Copy contents'), findsNothing);
      expect(find.byTooltip('Source'), findsNothing);
      expect(find.byTooltip('Preview'), findsNothing);
    },
  );

  testWidgets(
    'TerminalFileViewer header with Float button fits cleanly at 320px width',
    (tester) async {
      final sftp = _MutableSftp(
        home: '/home/dev',
        tree: const {},
        files: {
          '/home/dev/very_long_architecture_plan_name.md': Uint8List.fromList(
            '# Heading\n\nBody text'.codeUnits,
          ),
        },
      );
      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      await tester.pumpWidget(
        MaterialApp(
          home: SizedBox(
            width: 320,
            height: 600,
            child: Scaffold(
              body: TerminalFileViewer(
                sftp: sftp,
                path: '/home/dev/very_long_architecture_plan_name.md',
                name: 'very_long_architecture_plan_name.md',
                subtitle: '~/projects/long/nested/directory',
                palette: themeController.palette,
                brightness: Brightness.dark,
                onBack: () {},
                onInsert: (_) {},
                onMinimize: (_) {},
              ),
            ),
          ),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.byTooltip('Back'), findsOneWidget);
      expect(find.byTooltip('Source'), findsOneWidget);
      expect(find.byTooltip('Copy contents'), findsOneWidget);
      expect(find.byTooltip('Float window'), findsOneWidget);
      expect(find.byTooltip('Insert path'), findsOneWidget);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'floated items start tucked and tapping anywhere outside auto-tucks single and multi-card strips',
    (tester) async {
      final env = await pumpPage(
        tester,
        sessions: {'node-a': TrackableTerminalSession()},
      );

      // (a) Single floated item starts tucked (edge handle visible, card hidden).
      env.workspace.floatingWindows.floatItem(
        TerminalFloatingItem(
          id: TerminalFloatingItem.idFor('/a.md'),
          nodeId: 'node-a',
          path: '/a.md',
          title: 'a.md',
          subtitle: '/',
          floatedAt: DateTime(2026),
        ),
      );
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
      expect(find.byKey(TerminalFloatingDock.cardKey), findsNothing);

      // (b) Expanding the single item and tapping the terminal background auto-tucks it.
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isFalse);
      expect(find.byKey(TerminalFloatingDock.cardKey), findsOneWidget);

      final terminalRect = tester.getRect(find.byType(VtTerminalView));
      await tester.tapAt(Offset(terminalRect.left + 24, terminalRect.top + 24));
      await tester.pump(const Duration(milliseconds: 350));
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
      expect(find.byKey(TerminalFloatingDock.cardKey), findsNothing);

      // (c) Expanding the single item and tapping another TUI region (terminal
      // header button) also auto-tucks it without blocking the tap.
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isFalse);
      expect(find.byType(TerminalComposeInputBar), findsOneWidget);

      await tester.tap(find.byTooltip('Hide input line'));
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
      expect(
        find.byType(TerminalComposeInputBar),
        findsNothing,
        reason: 'Outside tap must still reach the header button unblocked',
      );

      // (d) Multi-card strip also starts tucked and auto-tucks on outside tap.
      env.workspace.floatingWindows.floatItem(
        TerminalFloatingItem(
          id: TerminalFloatingItem.idFor('/b.md'),
          nodeId: 'node-a',
          path: '/b.md',
          title: 'b.md',
          subtitle: '/',
          floatedAt: DateTime(2026, 1, 2),
        ),
      );
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);

      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isFalse);

      await tester.tapAt(Offset(terminalRect.left + 24, terminalRect.top + 24));
      await tester.pump(const Duration(milliseconds: 350));
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
    },
  );

  testWidgets(
    'overscrolling a 5-card scrollable strip outward toward the docked edge tucks it',
    (tester) async {
      final env = await pumpPage(
        tester,
        sessions: {'node-a': TrackableTerminalSession()},
      );
      for (var i = 1; i <= 5; i++) {
        env.workspace.floatingWindows.floatItem(
          TerminalFloatingItem(
            id: TerminalFloatingItem.idFor('/doc_$i.md'),
            nodeId: 'node-a',
            path: '/doc_$i.md',
            title: 'doc_$i.md',
            subtitle: '/',
            floatedAt: DateTime(2026, 1, i),
          ),
        );
      }
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isTrue);
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isFalse);

      // Docked right at minScrollExtent: dragging rightward overscrolls outward.
      final stripCenter = tester.getCenter(
        find.byKey(TerminalFloatingDock.bubbleKey),
      );
      await tester.dragFrom(stripCenter, const Offset(120, 0));
      await tester.pumpAndSettle();

      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
    },
  );

  testWidgets(
    'floats a git diff with scrollOffset, renders DIFF badge & preview card, and restores directly',
    (tester) async {
      const repo = '/home/u/repo';
      const change = GitChange(x: ' ', y: 'M', path: 'lib/app.dart');
      final longDiffV1 = [
        '@@ -1,40 +1,40 @@',
        for (var i = 0; i < 40; i++) '-old line v1 $i',
        for (var i = 0; i < 40; i++) '+new line v1 $i',
      ].join('\n');
      final longDiffV2 = [
        '@@ -1,40 +1,40 @@',
        for (var i = 0; i < 40; i++) '-old line v2 $i',
        for (var i = 0; i < 40; i++) '+new line v2 $i',
      ].join('\n');

      final sftp = _MutableSftp(home: '/home/u', tree: {repo: []}, files: {});
      final aux = _AuxTerminalSession(
        sftp: sftp,
        cwd: repo,
        execResults: {
          statusCmd(repo): const ExecOutput(
            stdout: '$repo\u0000## main\u0000 M lib/app.dart\u0000',
            stderr: '',
            exitCode: 0,
          ),
          diffCmd(repo, change, staged: false): ExecOutput(
            stdout: longDiffV1,
            stderr: '',
            exitCode: 0,
          ),
        },
      );
      await pumpPage(tester, sessions: {'node-a': aux});

      // Open Files panel -> Changes tab -> tap app.dart.
      await tester.tap(find.byTooltip('Files'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Changes'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('app.dart'));
      await tester.pumpAndSettle();

      expect(find.byType(TerminalDiffView), findsOneWidget);
      expect(find.textContaining('Diff · ~/repo/lib'), findsOneWidget);

      // Scroll down inside the diff view.
      final diffScroll = tester
          .widgetList<SingleChildScrollView>(
            find.descendant(
              of: find.byType(TerminalDiffView),
              matching: find.byType(SingleChildScrollView),
            ),
          )
          .firstWhere((s) => s.scrollDirection == Axis.vertical);
      diffScroll.controller!.jumpTo(140);
      await tester.pump();
      expect(diffScroll.controller!.offset, closeTo(140, 1));

      // Tap Float window -> returns to Files panel.
      await tester.tap(
        find.byKey(const ValueKey('terminal-diff-viewer-minimize')),
      );
      await tester.pumpAndSettle();
      expect(find.byType(TerminalDiffView), findsNothing);
      expect(find.byType(TerminalFilesPanel), findsOneWidget);

      // Dismiss Files panel -> floating diff starts tucked into edge handle;
      // tap handle to expand PiP card showing DIFF badge and diff lines.
      await tester.tap(
        find.descendant(
          of: find.byType(TerminalFilesPanel),
          matching: find.byTooltip('Close'),
        ),
      );
      await tester.pumpAndSettle();
      expect(find.byType(TerminalFilesPanel), findsNothing);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      expect(find.byKey(TerminalFloatingDock.cardKey), findsOneWidget);
      expect(
        find.descendant(
          of: find.byKey(TerminalFloatingDock.cardKey),
          matching: find.text('DIFF'),
        ),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: find.byKey(TerminalFloatingDock.cardKey),
          matching: find.textContaining('-old line v1 0'),
        ),
        findsOneWidget,
      );

      // Long-press opens switcher showing Icons.difference_rounded.
      await tester.longPress(find.byKey(TerminalFloatingDock.bubbleKey));
      await tester.pumpAndSettle();
      expect(find.text('Floating windows'), findsOneWidget);
      expect(find.byIcon(Icons.difference_rounded), findsOneWidget);

      // Hold background diff refresh to verify instant cached restore + scroll.
      final refreshGate = Completer<ExecOutput>();
      aux.execGate = refreshGate;

      // Tap row in switcher -> restores standalone TerminalDiffView directly.
      await tester.tap(
        find.descendant(
          of: find.byType(ListTile),
          matching: find.text('app.dart'),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.byType(TerminalFilesPanel), findsNothing);
      expect(find.byType(TerminalDiffView), findsOneWidget);
      expect(find.textContaining('-old line v1 0'), findsOneWidget);
      final restoredDiffScroll = tester
          .widgetList<SingleChildScrollView>(
            find.descendant(
              of: find.byType(TerminalDiffView),
              matching: find.byType(SingleChildScrollView),
            ),
          )
          .firstWhere((s) => s.scrollDirection == Axis.vertical);
      expect(restoredDiffScroll.controller!.offset, closeTo(140, 1));

      // Complete background refresh with updated diff text.
      refreshGate.complete(
        ExecOutput(stdout: longDiffV2, stderr: '', exitCode: 0),
      );
      await tester.pumpAndSettle();
      expect(find.textContaining('-old line v2 0'), findsOneWidget);
    },
  );

  testWidgets(
    'restoring a floated file and pressing Back keeps it in the floating dock',
    (tester) async {
      final sftp = _MutableSftp(
        home: '/home/u',
        tree: {
          '/home/u/repo': [_file('/home/u/repo/README.md', 'README.md')],
        },
        files: {
          '/home/u/repo/README.md': Uint8List.fromList(
            utf8.encode('# Hello\n\nBody text'),
          ),
        },
      );
      final aux = _AuxTerminalSession(sftp: sftp, cwd: '/home/u/repo');
      final env = await pumpPage(tester, sessions: {'node-a': aux});

      final item = TerminalFloatingItem(
        id: TerminalFloatingItem.idFor('/home/u/repo/README.md'),
        nodeId: 'node-a',
        path: '/home/u/repo/README.md',
        title: 'README.md',
        subtitle: '~/repo',
        cachedText: '# Hello\n\nBody text',
        floatedAt: DateTime(2026),
      );
      env.workspace.floatingWindows.floatItem(item);
      await tester.pumpAndSettle();

      // Expand edge handle and tap PiP card to restore file viewer.
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(TerminalFloatingDock.cardKeyFor(item.id)));
      await tester.pumpAndSettle();
      expect(find.byType(TerminalFileViewer), findsOneWidget);

      // Press Back -> viewer closes, item stays floated in the tucked dock.
      await tester.tap(find.byTooltip('Back'));
      await tester.pumpAndSettle();

      expect(find.byType(TerminalFileViewer), findsNothing);
      expect(
        env.workspace.floatingWindows.itemsForNode('node-a'),
        hasLength(1),
      );
      expect(
        env.workspace.floatingWindows.itemsForNode('node-a').single.id,
        item.id,
      );
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
    },
  );

  testWidgets(
    'restoring a floated diff and pressing Back keeps it in the floating dock',
    (tester) async {
      const repo = '/home/u/repo';
      const change = GitChange(x: ' ', y: 'M', path: 'lib/app.dart');
      final sftp = _MutableSftp(home: '/home/u', tree: {repo: []}, files: {});
      final aux = _AuxTerminalSession(
        sftp: sftp,
        cwd: repo,
        execResults: {
          diffCmd(repo, change, staged: false): const ExecOutput(
            stdout: '@@ -1 +1 @@\n-old\n+new\n',
            stderr: '',
            exitCode: 0,
          ),
        },
      );
      final env = await pumpPage(tester, sessions: {'node-a': aux});

      final item = TerminalFloatingItem(
        id: TerminalFloatingItem.idForDiff('$repo/lib/app.dart', staged: false),
        nodeId: 'node-a',
        path: '$repo/lib/app.dart',
        title: 'app.dart',
        subtitle: 'Diff · ~/repo/lib',
        kind: TerminalFloatingItemKind.diff,
        diffRepo: repo,
        cachedText: '@@ -1 +1 @@\n-old\n+new\n',
        floatedAt: DateTime(2026),
      );
      env.workspace.floatingWindows.floatItem(item);
      await tester.pumpAndSettle();

      // Expand edge handle and tap PiP card to restore diff viewer.
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(TerminalFloatingDock.cardKeyFor(item.id)));
      await tester.pumpAndSettle();
      expect(find.byType(TerminalDiffView), findsOneWidget);

      // Press Back -> diff closes, item stays floated in the tucked dock.
      await tester.tap(find.byTooltip('Back'));
      await tester.pumpAndSettle();

      expect(find.byType(TerminalDiffView), findsNothing);
      expect(
        env.workspace.floatingWindows.itemsForNode('node-a'),
        hasLength(1),
      );
      expect(
        env.workspace.floatingWindows.itemsForNode('node-a').single.id,
        item.id,
      );
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
    },
  );
}
