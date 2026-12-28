import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_float_route.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_scroll_to_bottom_button.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

class _AuxTerminalSession extends ControllableAuxSession {
  _AuxTerminalSession({
    required SftpSession sftp,
    required String cwd,
    super.execResults,
  }) : super(
         sftpSession: sftp,
         state: TermState(cwd: cwd),
         updateStateOnSelect: false,
       );

  Completer<ExecOutput>? execGate;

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
    return super.exec(command, timeout: timeout);
  }
}

SftpEntry _file(String path, String name, {int size = 100}) =>
    SftpEntry(name: name, path: path, kind: SftpEntryKind.file, size: size);

TerminalFloatingItem _floatingItem(
  String path, {
  String nodeId = 'node-a',
  String? title,
  String subtitle = '~/repo',
  String? cachedText,
  DateTime? floatedAt,
  TerminalFloatingItemKind kind = TerminalFloatingItemKind.file,
  String? diffRepo,
  bool diffStaged = false,
}) => TerminalFloatingItem(
  id: kind == TerminalFloatingItemKind.diff
      ? TerminalFloatingItem.idForDiff(path, staged: diffStaged)
      : TerminalFloatingItem.idFor(path),
  nodeId: nodeId,
  path: path,
  title: title ?? path.split('/').last,
  subtitle: subtitle,
  kind: kind,
  diffRepo: diffRepo,
  diffStaged: diffStaged,
  cachedText: cachedText,
  floatedAt: floatedAt ?? DateTime(2026),
);

String _longMarkdown(String marker) {
  final buf = StringBuffer('# Heading $marker\n\n');
  for (var i = 0; i < 60; i++) {
    buf.writeln('Line $i for $marker in markdown document.');
  }
  return buf.toString();
}

void main() {
  setUp(() {
    addTearDown(installNoopWakelock());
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
    final harness = await pumpTerminalPage(
      tester,
      repository: FakeTerminalRepository.mapped(
        sessions,
        fallback: (_) => FakeTerminalSession(),
      ),
      host: buildHost(initialHostId),
      viewportSize: size,
      wrapApp: (page) => MediaQuery(
        data: MediaQueryData(
          size: size,
          viewInsets: EdgeInsets.only(bottom: bottomInset),
        ),
        child: MaterialApp(home: page),
      ),
    );
    return (
      workspace: harness.workspace,
      themeController: harness.themeController,
    );
  }

  testWidgets(
    'minimizes Markdown viewer with scrollOffset & showSource, restores from cache, and refreshes in background',
    (tester) async {
      final sftp = FakeSftpSession(
        listMissingAsEmpty: true,
        throwOnMissingFile: true,
        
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
        matching: find.byType(Scrollable),
      );
      final verticalScroll = tester
          .stateList<ScrollableState>(scrollFinder)
          .firstWhere((s) => s.widget.axisDirection == AxisDirection.down)
          .position;
      verticalScroll.jumpTo(180);
      await tester.pump();
      expect(verticalScroll.pixels, closeTo(180, 1));

      // Tap minimize ("Float window").
      await tester.tap(
        find.byKey(const ValueKey('terminal-file-viewer-minimize')),
      );
      await tester.pumpAndSettle();

      // Viewer and Files panel both closed, landing directly on the terminal
      // where the floating window starts tucked into the slim edge handle.
      expect(find.byType(TerminalFileViewer), findsNothing);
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
      expect(find.textContaining('v1-cached'), findsWidgets);
      final restoredScroll = tester
          .stateList<ScrollableState>(
            find.descendant(
              of: find.byType(TerminalFileViewer),
              matching: find.byType(Scrollable),
            ),
          )
          .firstWhere((s) => s.widget.axisDirection == AxisDirection.down)
          .position;
      expect(restoredScroll.pixels, closeTo(180, 1));

      // Now complete background refresh with updated file contents.
      refreshGate.complete(
        Uint8List.fromList(utf8.encode(_longMarkdown('v2-fresh'))),
      );
      await tester.pumpAndSettle();
      expect(find.textContaining('v2-fresh'), findsWidgets);
    },
  );

  testWidgets(
    'multiple floated items render side-by-side with 1-tap restore, per-card close, and switcher via long-press',
    (tester) async {
      final sftp = FakeSftpSession(
        listMissingAsEmpty: true,
        throwOnMissingFile: true,
        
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

      final itemA = _floatingItem('/home/u/repo/a.md', cachedText: '# Alpha');
      final itemB = _floatingItem('/home/u/repo/b.md', cachedText: '# Beta');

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
        _floatingItem('/home/u/repo/c.md', cachedText: '# Gamma'),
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
    '1-tap X close button on PiP card removes item and hides dock when last card closes',
    (tester) async {
      final env = await pumpPage(
        tester,
        sessions: {'node-a': FakeTerminalSession()},
      );

      for (final name in ['first.md', 'second.md']) {
        env.workspace.floatingWindows.floatItem(
          _floatingItem('/repo/$name', cachedText: '# Content of $name'),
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
        sessions: {'node-a': FakeTerminalSession()},
      );

      env.workspace.floatingWindows.floatItem(
        _floatingItem(
          '/repo/plan.md',
          cachedText: '# Architecture Plan\nLine 2',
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
    final sftpA = FakeSftpSession(
      listMissingAsEmpty: true,
      throwOnMissingFile: true,
      home: '/home/a',
      tree: {'/home/a': const []},
    );
    final sftpB = FakeSftpSession(
      listMissingAsEmpty: true,
      throwOnMissingFile: true,
      home: '/home/b',
      tree: {'/home/b': const []},
    );
    final env = await pumpPage(
      tester,
      sessions: {
        'node-a': _AuxTerminalSession(sftp: sftpA, cwd: '/home/a'),
        'node-b': _AuxTerminalSession(sftp: sftpB, cwd: '/home/b'),
      },
    );

    env.workspace.floatingWindows.floatItem(
      _floatingItem('/home/a/notes.md', subtitle: '~', cachedText: 'hello'),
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
      sessions: {'node-a': FakeTerminalSession()},
    );

    env.workspace.floatingWindows.floatItem(
      _floatingItem('/a.txt', subtitle: '/'),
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
      sessions: {'node-a': FakeTerminalSession()},
    );

    env.workspace.floatingWindows.floatItem(
      _floatingItem('/a.txt', subtitle: '/'),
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
        sessions: {'node-a': FakeTerminalSession()},
      );
      await env.themeController.setTerminalInputLineMode(true);
      await tester.pumpAndSettle();
      final session = env.workspace.activeSession!;

      // Park bubble at the very bottom-right (verticalFraction = 1.0).
      env.workspace.floatingWindows.setDockPosition(
        edge: TerminalFloatingDockEdge.right,
        verticalFraction: 1.0,
      );
      env.workspace.floatingWindows.floatItem(
        _floatingItem('/a.txt', subtitle: '/'),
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
      await pumpTerminalPage(
        tester,
        workspace: env.workspace,
        themeController: env.themeController,
        settleDuration: Duration.zero,
        wrapApp: (page) => MediaQuery(
          data: const MediaQueryData(
            size: Size(390, 720),
            viewInsets: EdgeInsets.only(bottom: 280),
          ),
          child: MaterialApp(
            home: SizedBox(width: 390, height: 720, child: page),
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
    'right-docked floating window stays stationary during scroll when clear of scroll-to-bottom button',
    (tester) async {
      final env = await pumpPage(
        tester,
        sessions: {'node-a': FakeTerminalSession()},
      );
      final session = env.workspace.activeSession!;

      env.workspace.floatingWindows.floatItem(
        _floatingItem('/a.txt', subtitle: '/'),
      );
      await tester.pumpAndSettle();

      // Write scrollback so the terminal can scroll away from the bottom.
      final buf = StringBuffer();
      for (var i = 0; i < 120; i++) {
        buf.write('line $i\r\n');
      }
      session.writeTerminal(buf.toString());
      await tester.pumpAndSettle();

      final scrollController = tester
          .widget<VtTerminalView>(find.byType(VtTerminalView))
          .scrollController!;

      // Default right-docked tucked handle (verticalFraction = 0.38).
      final initialTop = tester
          .getRect(find.byKey(TerminalFloatingDock.bubbleKey))
          .top;

      // Scroll up -> scroll-to-bottom button appears; handle must not shift.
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
      expect(
        tester.getRect(find.byKey(TerminalFloatingDock.bubbleKey)).top,
        closeTo(initialTop, 0.01),
      );

      // Drag handle while scrolled up, release, then scroll back to bottom ->
      // position must not drift when the scroll-to-bottom button hides.
      await tester.drag(
        find.byKey(TerminalFloatingDock.bubbleKey),
        const Offset(0, -60),
      );
      await tester.pumpAndSettle();
      final draggedTop = tester
          .getRect(find.byKey(TerminalFloatingDock.bubbleKey))
          .top;

      scrollController.jumpTo(scrollController.position.maxScrollExtent);
      await tester.pumpAndSettle();
      expect(
        tester
            .widget<TerminalScrollToBottomButton>(
              find.byType(TerminalScrollToBottomButton),
            )
            .visible,
        isFalse,
      );
      expect(
        tester.getRect(find.byKey(TerminalFloatingDock.bubbleKey)).top,
        closeTo(draggedTop, 0.01),
      );

      // Expand to PiP card and verify scrolling still does not move it.
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      final expandedTop = tester
          .getRect(find.byKey(TerminalFloatingDock.bubbleKey))
          .top;

      scrollController.jumpTo(0);
      await tester.pumpAndSettle();
      expect(
        tester.getRect(find.byKey(TerminalFloatingDock.bubbleKey)).top,
        closeTo(expandedTop, 0.01),
      );
    },
  );

  testWidgets(
    'cancelled pan over dismiss zone does not dismiss floated items',
    (tester) async {
      final env = await pumpPage(
        tester,
        sessions: {'node-a': FakeTerminalSession()},
      );
      env.workspace.floatingWindows.floatItem(
        _floatingItem('/a.txt', subtitle: '/'),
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
      final sftp = FakeSftpSession(
        listMissingAsEmpty: true,
        throwOnMissingFile: true,
        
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
              file: const TerminalFileViewerTarget(
                path: '/home/dev/notes.md',
                name: 'notes.md',
                subtitle: '~',
              ),
              palette: themeController.palette,
              brightness: Brightness.dark,
              initialSnapshot: const TerminalFileViewerSnapshot(
                cachedText: '# Stale cached markdown',
              ),
              actions: TerminalFileViewerActions(
                onBack: () {},
                onInsert: (_) {},
                onMinimize: (_) {},
              ),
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
      final sftp = FakeSftpSession(
        listMissingAsEmpty: true,
        throwOnMissingFile: true,
        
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
                file: const TerminalFileViewerTarget(
                  path: '/home/dev/very_long_architecture_plan_name.md',
                  name: 'very_long_architecture_plan_name.md',
                  subtitle: '~/projects/long/nested/directory',
                ),
                palette: themeController.palette,
                brightness: Brightness.dark,
                actions: TerminalFileViewerActions(
                  onBack: () {},
                  onInsert: (_) {},
                  onMinimize: (_) {},
                ),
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
        sessions: {'node-a': FakeTerminalSession()},
      );

      // (a) Single floated item starts tucked (edge handle visible, card hidden).
      env.workspace.floatingWindows.floatItem(
        _floatingItem('/a.md', subtitle: '/'),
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
      expect(find.byType(TerminalComposeInputBar), findsNothing);

      await tester.tap(find.byTooltip('Input line'));
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
      expect(
        find.byType(TerminalComposeInputBar),
        findsOneWidget,
        reason: 'Outside tap must still reach the header button unblocked',
      );

      // (d) Multi-card strip also starts tucked and auto-tucks on outside tap.
      env.workspace.floatingWindows.floatItem(
        _floatingItem('/b.md', subtitle: '/', floatedAt: DateTime(2026, 1, 2)),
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
        sessions: {'node-a': FakeTerminalSession()},
      );
      for (var i = 1; i <= 5; i++) {
        env.workspace.floatingWindows.floatItem(
          _floatingItem(
            '/doc_$i.md',
            subtitle: '/',
            cachedText: '# Document $i\nLine 2',
            floatedAt: DateTime(2026, 1, i),
          ),
        );
      }
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isTrue);
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isFalse);

      expect(tester.takeException(), isNull);
      final dockRect = tester.getRect(
        find.byKey(TerminalFloatingDock.bubbleKey),
      );
      expect(dockRect.left, greaterThanOrEqualTo(0));
      expect(dockRect.right, lessThanOrEqualTo(390));
      expect(
        find.byKey(
          TerminalFloatingDock.cardKeyFor(
            TerminalFloatingItem.idFor('/doc_5.md'),
          ),
        ),
        findsOneWidget,
      );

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

      final sftp = FakeSftpSession(
        listMissingAsEmpty: true,
        throwOnMissingFile: true,
        home: '/home/u', tree: {repo: []}, files: {});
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
          .stateList<ScrollableState>(
            find.descendant(
              of: find.byType(TerminalDiffView),
              matching: find.byType(Scrollable),
            ),
          )
          .firstWhere((s) => s.widget.axisDirection == AxisDirection.down)
          .position;
      diffScroll.jumpTo(140);
      await tester.pump();
      expect(diffScroll.pixels, closeTo(140, 1));

      // Tap Float window -> closes both diff viewer and Files panel, landing
      // directly on the terminal with the floating diff tucked into the edge
      // handle; tap handle to expand PiP card showing DIFF badge and lines.
      await tester.tap(
        find.byKey(const ValueKey('terminal-diff-viewer-minimize')),
      );
      await tester.pumpAndSettle();
      expect(find.byType(TerminalDiffView), findsNothing);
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
      expect(find.textContaining('line v1'), findsWidgets);
      final restoredDiffScroll = tester
          .stateList<ScrollableState>(
            find.descendant(
              of: find.byType(TerminalDiffView),
              matching: find.byType(Scrollable),
            ),
          )
          .firstWhere((s) => s.widget.axisDirection == AxisDirection.down)
          .position;
      expect(restoredDiffScroll.pixels, closeTo(140, 1));

      // Complete background refresh with updated diff text.
      refreshGate.complete(
        ExecOutput(stdout: longDiffV2, stderr: '', exitCode: 0),
      );
      await tester.pumpAndSettle();
      expect(find.textContaining('line v2'), findsWidgets);
    },
  );

  testWidgets(
    'restoring a floated file and pressing Back keeps it in the floating dock',
    (tester) async {
      final sftp = FakeSftpSession(
        listMissingAsEmpty: true,
        throwOnMissingFile: true,
        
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

      final item = _floatingItem(
        '/home/u/repo/README.md',
        cachedText: '# Hello\n\nBody text',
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
      final sftp = FakeSftpSession(
        listMissingAsEmpty: true,
        throwOnMissingFile: true,
        home: '/home/u', tree: {repo: []}, files: {});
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

      final item = _floatingItem(
        '$repo/lib/app.dart',
        subtitle: 'Diff · ~/repo/lib',
        kind: TerminalFloatingItemKind.diff,
        diffRepo: repo,
        cachedText: '@@ -1 +1 @@\n-old\n+new\n',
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

  testWidgets(
    'floating a file from phone Files bottom sheet dismisses panel immediately mid-shrink',
    (tester) async {
      final sftp = FakeSftpSession(
        listMissingAsEmpty: true,
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {
          '/home/u/repo': [_file('/home/u/repo/README.md', 'README.md')],
        },
        files: {
          '/home/u/repo/README.md': Uint8List.fromList(
            utf8.encode('# Readme\n\nBody text\n'),
          ),
        },
      );
      final aux = _AuxTerminalSession(sftp: sftp, cwd: '/home/u/repo');
      await pumpPage(tester, sessions: {'node-a': aux});

      await tester.tap(find.byTooltip('Files'));
      await tester.pumpAndSettle();
      expect(find.byType(TerminalFilesPanel), findsOneWidget);

      await tester.tap(find.text('README.md'));
      await tester.pumpAndSettle();
      expect(find.byType(TerminalFileViewer), findsOneWidget);

      await tester.tap(
        find.byKey(const ValueKey('terminal-file-viewer-minimize')),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 120));

      // Mid-shrink animation: Files panel is already dismissed so the viewer
      // shrinks directly onto the terminal.
      expect(
        find.byKey(TerminalFloatablePageRoute.shrinkTransitionKey),
        findsOneWidget,
      );
      expect(find.byType(TerminalFilesPanel), findsNothing);

      await tester.pumpAndSettle();
      expect(find.byType(TerminalFileViewer), findsNothing);
      expect(find.byType(TerminalFilesPanel), findsNothing);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
    },
  );

  testWidgets(
    'floating a diff from Files Changes tab dismisses panel immediately mid-shrink',
    (tester) async {
      const repo = '/home/u/repo';
      const change = GitChange(x: ' ', y: 'M', path: 'lib/app.dart');
      final sftp = FakeSftpSession(
        listMissingAsEmpty: true,
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {repo: []},
        files: {},
      );
      final aux = _AuxTerminalSession(
        sftp: sftp,
        cwd: repo,
        execResults: {
          statusCmd(repo): const ExecOutput(
            stdout: '$repo\u0000## main\u0000 M lib/app.dart\u0000',
            stderr: '',
            exitCode: 0,
          ),
          diffCmd(repo, change, staged: false): const ExecOutput(
            stdout: '@@ -1 +1 @@\n-old\n+new\n',
            stderr: '',
            exitCode: 0,
          ),
        },
      );
      await pumpPage(tester, sessions: {'node-a': aux});

      await tester.tap(find.byTooltip('Files'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Changes'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('app.dart'));
      await tester.pumpAndSettle();
      expect(find.byType(TerminalDiffView), findsOneWidget);

      await tester.tap(
        find.byKey(const ValueKey('terminal-diff-viewer-minimize')),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 120));

      expect(
        find.byKey(TerminalFloatablePageRoute.shrinkTransitionKey),
        findsOneWidget,
      );
      expect(find.byType(TerminalFilesPanel), findsNothing);

      await tester.pumpAndSettle();
      expect(find.byType(TerminalDiffView), findsNothing);
      expect(find.byType(TerminalFilesPanel), findsNothing);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
    },
  );

  testWidgets(
    'floating a file from wide-screen Files drawer dismisses the drawer immediately',
    (tester) async {
      final sftp = FakeSftpSession(
        listMissingAsEmpty: true,
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {
          '/home/u/repo': [_file('/home/u/repo/README.md', 'README.md')],
        },
        files: {
          '/home/u/repo/README.md': Uint8List.fromList(
            utf8.encode('# Wide Screen Readme\n'),
          ),
        },
      );
      final aux = _AuxTerminalSession(sftp: sftp, cwd: '/home/u/repo');
      await pumpPage(
        tester,
        sessions: {'node-a': aux},
        size: const Size(900, 720),
      );

      await tester.tap(find.byTooltip('Files'));
      await tester.pumpAndSettle();
      expect(find.byType(TerminalFilesPanel), findsOneWidget);

      await tester.tap(find.text('README.md'));
      await tester.pumpAndSettle();
      expect(find.byType(TerminalFileViewer), findsOneWidget);

      await tester.tap(
        find.byKey(const ValueKey('terminal-file-viewer-minimize')),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 120));

      expect(
        find.byKey(TerminalFloatablePageRoute.shrinkTransitionKey),
        findsOneWidget,
      );
      expect(find.byType(TerminalFilesPanel), findsNothing);

      await tester.pumpAndSettle();
      expect(find.byType(TerminalFileViewer), findsNothing);
      expect(find.byType(TerminalFilesPanel), findsNothing);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);
    },
  );

  testWidgets(
    'normal Back button from a file viewer opened from Files panel still returns to Files panel',
    (tester) async {
      final sftp = FakeSftpSession(
        listMissingAsEmpty: true,
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {
          '/home/u/repo': [_file('/home/u/repo/README.md', 'README.md')],
        },
        files: {
          '/home/u/repo/README.md': Uint8List.fromList(
            utf8.encode('# Readme\n'),
          ),
        },
      );
      final aux = _AuxTerminalSession(sftp: sftp, cwd: '/home/u/repo');
      await pumpPage(tester, sessions: {'node-a': aux});

      await tester.tap(find.byTooltip('Files'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('README.md'));
      await tester.pumpAndSettle();
      expect(find.byType(TerminalFileViewer), findsOneWidget);

      await tester.tap(find.byTooltip('Back'));
      await tester.pumpAndSettle();

      expect(find.byType(TerminalFileViewer), findsNothing);
      expect(find.byType(TerminalFilesPanel), findsOneWidget);
      expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsNothing);
    },
  );

  testWidgets(
    'tapping a floated file card expands to full screen from the dock',
    (tester) async {
      final sftp = FakeSftpSession(
        listMissingAsEmpty: true,
        throwOnMissingFile: true,
        home: '/home/u',
        tree: {
          '/home/u/repo': [_file('/home/u/repo/README.md', 'README.md')],
        },
        files: {
          '/home/u/repo/README.md': Uint8List.fromList(
            utf8.encode('# Expand From Float\n'),
          ),
        },
      );
      final aux = _AuxTerminalSession(sftp: sftp, cwd: '/home/u/repo');
      await pumpPage(tester, sessions: {'node-a': aux});

      // Open file normally from Files panel, then minimize to floating dock.
      await tester.tap(find.byTooltip('Files'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('README.md'));
      await tester.pumpAndSettle();
      await tester.tap(
        find.byKey(const ValueKey('terminal-file-viewer-minimize')),
      );
      await tester.pumpAndSettle();

      // Reveal the floating card from the edge handle, then tap the card.
      await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
      await tester.pumpAndSettle();
      expect(find.byKey(TerminalFloatingDock.cardKey), findsOneWidget);

      await tester.tap(find.byKey(TerminalFloatingDock.cardKey));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

      expect(
        find.byKey(TerminalFloatablePageRoute.expandTransitionKey),
        findsOneWidget,
      );

      await tester.pumpAndSettle();
      expect(
        find.byKey(TerminalFloatablePageRoute.expandTransitionKey),
        findsNothing,
      );
      expect(find.byType(TerminalFileViewer), findsOneWidget);
    },
  );

  testWidgets(
    'TerminalFloatingDock renders TerminalFloatingItemKind.browser with globe icon or captured snapshot',
    (tester) async {
      final now = DateTime.utc(2026, 12, 24);
      final browserNoSnapshot = TerminalFloatingItem(
        id: TerminalFloatingItem.idForBrowser('tab-1'),
        nodeId: 'node-a',
        path: 'https://docs.flutter.dev',
        previewUrl: 'https://docs.flutter.dev',
        browserTabId: 'tab-1',
        title: 'Flutter Docs',
        subtitle: 'docs.flutter.dev',
        kind: TerminalFloatingItemKind.browser,
        floatedAt: now,
      );
      final browserWithSnapshot = browserNoSnapshot.copyWith(
        id: TerminalFloatingItem.idForBrowser('tab-2'),
        browserTabId: 'tab-2',
        title: 'GitHub PR',
        cachedImageBytes: base64Decode(
          'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==',
        ),
      );

      expect(
        terminalFloatingItemIcon(browserNoSnapshot),
        Icons.language_rounded,
      );

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: SizedBox(
              width: 390,
              height: 600,
              child: TerminalFloatingDock(
                items: [browserNoSnapshot, browserWithSnapshot],
                edge: TerminalFloatingDockEdge.right,
                verticalFraction: 0.4,
                tucked: false,
                avoidBottomRightButton: false,
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                onDockPositionChanged: (_, _) {},
                onTuckedChanged: (_) {},
                onRestoreItem: (_) {},
                onOpenSwitcher: () {},
                onDismissItem: (_) {},
                onDismissAll: () {},
              ),
            ),
          ),
        ),
      );
      await tester.pump();

      expect(
        find.descendant(
          of: find.byKey(TerminalFloatingDock.cardKeyFor(browserNoSnapshot.id)),
          matching: find.byIcon(Icons.language_rounded),
        ),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: find.byKey(
            TerminalFloatingDock.cardKeyFor(browserWithSnapshot.id),
          ),
          matching: find.byType(Image),
        ),
        findsOneWidget,
      );
    },
  );
}
