import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_float_route.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_scroll_to_bottom_button.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_viewer_page.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

const _kRepo = '/home/u/repo';
const _kFileMinimize = ValueKey('terminal-file-viewer-minimize');
const _kDiffMinimize = ValueKey('terminal-diff-viewer-minimize');
const _kPopDuration = Duration(milliseconds: 550);

Finder _edgeHandle() => find.byKey(TerminalFloatingDock.edgeHandleKey);
Finder _dockCard([String? id]) => find.byKey(
  id == null
      ? TerminalFloatingDock.cardKey
      : TerminalFloatingDock.cardKeyFor(id),
);
Finder _dockBubble() => find.byKey(TerminalFloatingDock.bubbleKey);
Finder _shrinkKey() =>
    find.byKey(TerminalFloatablePageRoute.shrinkTransitionKey);
Finder _expandKey() =>
    find.byKey(TerminalFloatablePageRoute.expandTransitionKey);

class _AuxTerminalSession extends ControllableAuxSession {
  _AuxTerminalSession({
    required SftpSession sftp,
    required String cwd,
    super.gitStatuses,
    super.gitDiffs,
  }) : super(
         sftpSession: sftp,
         state: TermState(cwd: cwd),
         updateStateOnSelect: false,
       );

  Completer<NodeGitDiff?>? diffGate;

  @override
  Future<NodeGitDiff?> fetchGitDiff(
    String repo,
    String path, {
    bool staged = false,
  }) async {
    final gate = diffGate;
    if (gate != null) {
      diffGate = null;
      return gate.future;
    }
    return super.fetchGitDiff(repo, path, staged: staged);
  }
}

FakeSftpSession _repoSftp({
  Map<String, String> textFiles = const {},
  Map<String, Uint8List> rawFiles = const {},
  String home = '/home/u',
  String dir = _kRepo,
}) => FakeSftpSession(
  listMissingAsEmpty: true,
  throwOnMissingFile: true,
  home: home,
  tree: {
    dir: [
      for (final name in textFiles.keys) sftpFile('$dir/$name', name),
      for (final name in rawFiles.keys) sftpFile('$dir/$name', name),
    ],
  },
  files: {
    for (final e in textFiles.entries)
      '$dir/${e.key}': Uint8List.fromList(utf8.encode(e.value)),
    for (final e in rawFiles.entries) '$dir/${e.key}': e.value,
  },
);

_AuxTerminalSession _readmeAux([String text = '# Readme\n']) =>
    _AuxTerminalSession(
      sftp: _repoSftp(textFiles: {'README.md': text}),
      cwd: _kRepo,
    );

_AuxTerminalSession _diffAux({
  String diffText = '@@ -1 +1 @@\n-old\n+new\n',
  bool includeStatus = true,
}) {
  const change = GitChange(x: ' ', y: 'M', path: 'lib/app.dart');
  return _AuxTerminalSession(
    sftp: _repoSftp(),
    cwd: _kRepo,
    gitStatuses: {
      if (includeStatus)
        _kRepo: const NodeGitStatus(
          isRepo: true,
          gitAvailable: true,
          repo: _kRepo,
          branch: GitBranch(name: 'main'),
          changes: [change],
        ),
    },
    gitDiffs: {(_kRepo, 'lib/app.dart', false): NodeGitDiff(diff: diffText)},
  );
}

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

String _longMarkdown(String marker) => [
  '# Heading $marker\n',
  for (var i = 0; i < 60; i++) 'Line $i for $marker in markdown document.',
].join('\n');

TerminalSessionController _buildSessionController() {
  final aux = ControllableAuxSession(
    sftpSession: _repoSftp(
      textFiles: {'README.md': '# Hello\n\nFloating route test.\n'},
    ),
    state: const TermState(cwd: _kRepo),
  );
  return TerminalSessionController(
    host: buildHost('node-a'),
    repository: FakeTerminalRepository.mapped({'node-a': aux}),
  );
}

ScrollPosition _verticalScroll(WidgetTester tester, Type viewerType) => tester
    .stateList<ScrollableState>(
      find.descendant(
        of: find.byType(viewerType),
        matching: find.byType(Scrollable),
      ),
    )
    .firstWhere((s) => s.widget.axisDirection == AxisDirection.down)
    .position;

Future<void> _tapTransition(WidgetTester tester, Finder finder) async {
  await tester.tap(finder);
  await pumpTransition(tester);
}

Future<void> _openFromFiles(
  WidgetTester tester,
  String itemName, {
  bool changesTab = false,
}) async {
  await _tapTransition(tester, find.byTooltip('Files'));
  if (changesTab) await _tapTransition(tester, find.text('Changes'));
  await _tapTransition(tester, find.text(itemName));
}

Future<void> _expandHandle(WidgetTester tester) =>
    _tapTransition(tester, _edgeHandle());

Future<void> _dragSettle(
  WidgetTester tester,
  Finder finder,
  Offset offset,
) async {
  await tester.drag(finder, offset);
  await tester.pumpAndSettle();
}

Future<ScrollController> _writeScrollback(
  WidgetTester tester,
  TerminalSessionController session,
) async {
  final buf = StringBuffer();
  for (var i = 0; i < 120; i++) {
    buf.write('line $i\r\n');
  }
  session.writeTerminal(buf.toString());
  await pumpTransition(tester);
  return tester
      .widget<VtTerminalView>(find.byType(VtTerminalView))
      .scrollController!;
}

Future<void> _pumpRouteHost(
  WidgetTester tester, {
  required void Function(BuildContext context) onOpen,
  String buttonLabel = 'Open',
  bool disableAnimations = false,
  TargetPlatform? platform,
}) => tester.pumpWidget(
  MaterialApp(
    theme: platform != null ? ThemeData(platform: platform) : null,
    builder: disableAnimations
        ? (context, child) => MediaQuery(
            data: MediaQuery.of(context).copyWith(disableAnimations: true),
            child: child!,
          )
        : null,
    home: Builder(
      builder: (context) => Scaffold(
        body: TextButton(
          onPressed: () => onOpen(context),
          child: Text(buttonLabel),
        ),
      ),
    ),
  ),
);

void _expectFloatTransform(
  WidgetTester tester,
  Finder finder,
  Alignment alignment,
) {
  expect(finder, findsOneWidget);
  final transform = tester.widget<Transform>(finder);
  expect(transform.alignment, alignment);
  final scaleX = transform.transform.storage[0];
  final scaleY = transform.transform.storage[5];
  expect(scaleX, lessThan(1.0));
  expect(scaleX, greaterThan(0.14));
  expect(scaleY, closeTo(scaleX, 1e-6));
  final clip = tester.widget<ClipRRect>(
    find.descendant(of: finder, matching: find.byType(ClipRRect)),
  );
  expect(
    clip.borderRadius.resolve(TextDirection.ltr).topLeft.x,
    greaterThan(0.0),
  );
}

void main() {
  setUp(() => addTearDown(installNoopWakelock()));

  Future<
    ({TerminalWorkspaceController workspace, ThemeController themeController})
  >
  pumpPage(
    WidgetTester tester, {
    Map<String, SshTerminalSession>? sessions,
    SshTerminalSession? session,
    String initialHostId = 'node-a',
    Size size = const Size(390, 720),
    double bottomInset = 0,
  }) async {
    final harness = await pumpTerminalPage(
      tester,
      repository: FakeTerminalRepository.mapped(
        sessions ?? {'node-a': session ?? FakeTerminalSession()},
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
      final sftp = _repoSftp(
        textFiles: {'README.md': _longMarkdown('v1-cached')},
      );
      await pumpPage(
        tester,
        session: _AuxTerminalSession(sftp: sftp, cwd: _kRepo),
      );

      await _openFromFiles(tester, 'README.md');
      await _tapTransition(tester, find.byTooltip('Source'));
      expect(find.byTooltip('Preview'), findsOneWidget);

      final verticalScroll = _verticalScroll(tester, TerminalFileViewer);
      verticalScroll.jumpTo(180);
      await tester.pump();
      expect(verticalScroll.pixels, closeTo(180, 1));

      await _tapTransition(tester, find.byKey(_kFileMinimize));

      expect(find.byType(TerminalFileViewer), findsNothing);
      expect(find.byType(TerminalFilesPanel), findsNothing);
      expect(_edgeHandle(), findsOneWidget);
      expect(_dockCard(), findsNothing);
      expect(_dockBubble(), findsOneWidget);

      await _expandHandle(tester);
      expect(_dockCard(), findsOneWidget);
      expect(
        find.descendant(
          of: _dockCard(),
          matching: find.textContaining('# Heading v1-cached'),
        ),
        findsOneWidget,
      );

      final refreshGate = Completer<Uint8List>();
      sftp.readGate = refreshGate;

      await _tapTransition(tester, _dockCard());
      expect(find.byType(TerminalFilesPanel), findsNothing);
      expect(find.byType(TerminalFileViewer), findsOneWidget);
      expect(find.byTooltip('Preview'), findsOneWidget);
      expect(find.textContaining('v1-cached'), findsWidgets);
      expect(
        _verticalScroll(tester, TerminalFileViewer).pixels,
        closeTo(180, 1),
      );

      refreshGate.complete(
        Uint8List.fromList(utf8.encode(_longMarkdown('v2-fresh'))),
      );
      await pumpTransition(tester);
      expect(find.textContaining('v2-fresh'), findsWidgets);
    },
  );

  testWidgets(
    'multiple floated items render side-by-side with 1-tap restore, per-card close, and switcher via long-press',
    (tester) async {
      final sftp = _repoSftp(
        textFiles: {'a.md': '# Alpha', 'b.md': '# Beta', 'c.md': '# Gamma'},
      );
      final env = await pumpPage(
        tester,
        session: _AuxTerminalSession(sftp: sftp, cwd: _kRepo),
      );

      final itemA = _floatingItem('$_kRepo/a.md', cachedText: '# Alpha');
      final itemB = _floatingItem('$_kRepo/b.md', cachedText: '# Beta');
      env.workspace.floatingWindows
        ..floatItem(itemA)
        ..floatItem(itemB);
      await pumpTransition(tester);

      expect(_edgeHandle(), findsOneWidget);
      await _expandHandle(tester);

      final cardA = _dockCard(itemA.id), cardB = _dockCard(itemB.id);
      expect(cardA, findsOneWidget);
      expect(cardB, findsOneWidget);
      expect(find.text('a.md'), findsOneWidget);
      expect(find.text('b.md'), findsOneWidget);

      final rectA = tester.getRect(cardA), rectB = tester.getRect(cardB);
      expect(rectA.right <= rectB.left || rectB.right <= rectA.left, isTrue);

      // 1-tap on b.md directly restores b.md while keeping it floated.
      await _tapTransition(tester, cardB);
      expect(find.byType(TerminalFileViewer), findsOneWidget);
      expect(find.text('b.md'), findsOneWidget);
      expect(env.workspace.floatingWindows.itemsForNode('node-a').length, 2);
      expect(env.workspace.floatingWindows.tucked, isTrue);

      // Re-minimize b.md -> starts tucked; expand to see both side-by-side.
      await _tapTransition(tester, find.byKey(_kFileMinimize));
      expect(_edgeHandle(), findsOneWidget);
      await _expandHandle(tester);
      expect(cardA, findsOneWidget);
      expect(cardB, findsOneWidget);

      // 1-tap X on a.md dismisses a.md while leaving b.md visible.
      await _tapTransition(
        tester,
        find.byKey(TerminalFloatingDock.cardCloseKeyFor(itemA.id)),
      );
      expect(cardA, findsNothing);
      expect(cardB, findsOneWidget);
      expect(env.workspace.floatingWindows.itemsForNode('node-a').length, 1);

      // Float c.md and long-press handle to open switcher (remove + Clear all).
      env.workspace.floatingWindows.floatItem(
        _floatingItem('$_kRepo/c.md', cachedText: '# Gamma'),
      );
      await pumpTransition(tester);
      expect(_edgeHandle(), findsOneWidget);

      await tester.longPress(_edgeHandle());
      await pumpTransition(tester);
      expect(find.text('Floating windows'), findsOneWidget);
      expect(find.text('c.md'), findsOneWidget);
      expect(find.text('b.md'), findsOneWidget);

      await _tapTransition(tester, find.byTooltip('Remove').first);
      expect(env.workspace.floatingWindows.itemsForNode('node-a').length, 1);

      await _tapTransition(tester, find.text('Clear all'));
      expect(env.workspace.floatingWindows.hasItemsForNode('node-a'), isFalse);
      expect(_dockCard(), findsNothing);
      expect(_dockBubble(), findsNothing);
    },
  );

  testWidgets(
    '1-tap X close button on PiP card removes item and hides dock when last card closes',
    (tester) async {
      final env = await pumpPage(tester);
      for (final name in ['first.md', 'second.md']) {
        env.workspace.floatingWindows.floatItem(
          _floatingItem('/repo/$name', cachedText: '# Content of $name'),
        );
      }
      await pumpTransition(tester);
      await _expandHandle(tester);

      expect(find.text('second.md'), findsOneWidget);
      expect(find.text('first.md'), findsOneWidget);

      await _tapTransition(
        tester,
        find.byKey(TerminalFloatingDock.cardCloseKey),
      );
      expect(find.byType(TerminalFileViewer), findsNothing);
      expect(env.workspace.floatingWindows.itemsForNode('node-a').length, 1);
      expect(find.text('second.md'), findsNothing);
      expect(find.text('first.md'), findsOneWidget);

      await _tapTransition(
        tester,
        find.byKey(TerminalFloatingDock.cardCloseKey),
      );
      expect(env.workspace.floatingWindows.hasItemsForNode('node-a'), isFalse);
      expect(_dockCard(), findsNothing);
    },
  );

  testWidgets(
    'dragging card outward tucks into slim edge handle and tapping handle untucks back to PiP card',
    (tester) async {
      final env = await pumpPage(tester);
      env.workspace.floatingWindows.floatItem(
        _floatingItem(
          '/repo/plan.md',
          cachedText: '# Architecture Plan\nLine 2',
        ),
      );
      await pumpTransition(tester);

      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(_edgeHandle(), findsOneWidget);
      expect(_dockCard(), findsNothing);

      await _expandHandle(tester);
      expect(env.workspace.floatingWindows.tucked, isFalse);
      expect(_dockCard(), findsOneWidget);
      expect(_edgeHandle(), findsNothing);

      // Drag outward past right edge threshold to tuck.
      await _dragSettle(tester, _dockCard(), const Offset(70, 0));
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(
        env.workspace.floatingWindows.edge,
        TerminalFloatingDockEdge.right,
      );
      expect(_dockCard(), findsNothing);
      final handleRect = tester.getRect(_edgeHandle());
      expect(handleRect.width, closeTo(TerminalFloatingDock.handleWidth, 1));
      expect(handleRect.height, closeTo(TerminalFloatingDock.handleHeight, 1));
      expect(handleRect.right, closeTo(390, 1));

      await _expandHandle(tester);
      expect(env.workspace.floatingWindows.tucked, isFalse);
      expect(_dockCard(), findsOneWidget);

      // Tuck again, then drag inward past 36px to untuck.
      await _dragSettle(tester, _dockCard(), const Offset(70, 0));
      expect(env.workspace.floatingWindows.tucked, isTrue);

      await _dragSettle(tester, _edgeHandle(), const Offset(-70, 0));
      expect(env.workspace.floatingWindows.tucked, isFalse);
      expect(_dockCard(), findsOneWidget);
    },
  );

  testWidgets('floating windows are strictly scoped per node', (tester) async {
    final env = await pumpPage(
      tester,
      sessions: {
        'node-a': _AuxTerminalSession(
          sftp: _repoSftp(home: '/home/a', dir: '/home/a'),
          cwd: '/home/a',
        ),
        'node-b': _AuxTerminalSession(
          sftp: _repoSftp(home: '/home/b', dir: '/home/b'),
          cwd: '/home/b',
        ),
      },
    );

    env.workspace.floatingWindows.floatItem(
      _floatingItem('/home/a/notes.md', subtitle: '~', cachedText: 'hello'),
    );
    await pumpTransition(tester);
    expect(_dockBubble(), findsOneWidget);

    final sessionA = env.workspace.activeSession!;
    env.workspace.open(buildHost('node-b'));
    await pumpTransition(tester, duration: const Duration(milliseconds: 300));
    expect(_dockBubble(), findsNothing);

    env.workspace.activate(sessionA);
    await pumpTransition(tester);
    expect(_dockBubble(), findsOneWidget);
  });

  testWidgets('dragging snaps to left/right edge and dismiss zone clears all', (
    tester,
  ) async {
    final env = await pumpPage(tester);
    env.workspace.floatingWindows.floatItem(
      _floatingItem('/a.txt', subtitle: '/'),
    );
    await pumpTransition(tester);
    await _expandHandle(tester);

    expect(env.workspace.floatingWindows.edge, TerminalFloatingDockEdge.right);
    expect(
      tester.getRect(_dockCard()).right,
      closeTo(390 - TerminalFloatingDock.cardEdgeInset, 1),
    );

    await _dragSettle(tester, _dockCard(), const Offset(-220, 0));
    expect(env.workspace.floatingWindows.edge, TerminalFloatingDockEdge.left);
    expect(env.workspace.floatingWindows.tucked, isFalse);
    expect(
      tester.getRect(_dockCard()).left,
      closeTo(TerminalFloatingDock.cardEdgeInset, 1),
    );

    await _dragSettle(tester, _dockCard(), const Offset(220, 0));
    expect(env.workspace.floatingWindows.edge, TerminalFloatingDockEdge.right);
    expect(env.workspace.floatingWindows.tucked, isFalse);

    final dockRect = tester.getRect(find.byType(TerminalFloatingDock));
    await _dragSettle(
      tester,
      _dockCard(),
      Offset(dockRect.center.dx, dockRect.bottom - 36) -
          tester.getCenter(_dockCard()),
    );
    expect(env.workspace.floatingWindows.hasItemsForNode('node-a'), isFalse);
    expect(_dockCard(), findsNothing);
  });

  testWidgets('dismiss zone renders a neutral trash-bin icon without red', (
    tester,
  ) async {
    final env = await pumpPage(tester);
    env.workspace.floatingWindows.floatItem(
      _floatingItem('/a.txt', subtitle: '/'),
    );
    await pumpTransition(tester);
    await _expandHandle(tester);

    final gesture = await tester.startGesture(tester.getCenter(_dockCard()));
    await gesture.moveBy(const Offset(-24, 16));
    await tester.pump();
    await gesture.moveBy(const Offset(-16, 16));
    await pumpTransition(tester, duration: const Duration(milliseconds: 200));

    final dismiss = find.byKey(TerminalFloatingDock.dismissZoneKey);
    expect(dismiss, findsOneWidget);
    expect(
      find.descendant(of: dismiss, matching: find.text('Dismiss')),
      findsNothing,
    );
    final brightness = Theme.of(tester.element(dismiss)).brightness;
    final palette = env.themeController.palette;

    final idleIcon = tester.widget<Icon>(
      find.descendant(
        of: dismiss,
        matching: find.byIcon(Icons.delete_outline_rounded),
      ),
    );
    expect(idleIcon.color, palette.mutedForegroundFor(brightness));
    expect(idleIcon.color, isNot(palette.dangerFor(brightness)));

    final dockRect = tester.getRect(find.byType(TerminalFloatingDock));
    await gesture.moveTo(Offset(dockRect.center.dx, dockRect.bottom - 36));
    await tester.pump();
    final activeIcon = tester.widget<Icon>(
      find.descendant(of: dismiss, matching: find.byIcon(Icons.delete_rounded)),
    );
    expect(activeIcon.color, palette.foregroundFor(brightness));
    expect(activeIcon.color, isNot(palette.dangerFor(brightness)));

    await gesture.cancel();
    await pumpTransition(tester);
  });

  testWidgets(
    'repositions cleanly on keyboard inset and avoids overlapping scroll-to-bottom button',
    (tester) async {
      final env = await pumpPage(tester);
      await env.themeController.setTerminalInputLineMode(true);
      await pumpTransition(tester);

      env.workspace.floatingWindows
        ..setDockPosition(
          edge: TerminalFloatingDockEdge.right,
          verticalFraction: 1.0,
        )
        ..floatItem(_floatingItem('/a.txt', subtitle: '/'));
      await pumpTransition(tester);

      final scrollController = await _writeScrollback(
        tester,
        env.workspace.activeSession!,
      );
      scrollController.jumpTo(0);
      await pumpTransition(tester);

      expect(
        tester
            .widget<TerminalScrollToBottomButton>(
              find.byType(TerminalScrollToBottomButton),
            )
            .visible,
        isTrue,
      );
      expect(
        tester.getRect(_dockBubble()).bottom,
        lessThanOrEqualTo(
          tester
              .getRect(find.byKey(TerminalScrollToBottomButton.buttonKey))
              .top,
        ),
      );

      // Simulate soft keyboard opening (bottom viewInset = 280).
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
      await pumpTransition(tester);

      final shrunkRect = tester.getRect(_dockBubble());
      expect(
        shrunkRect.top,
        greaterThanOrEqualTo(
          tester.getRect(find.byType(TerminalFloatingDock)).top,
        ),
      );
      expect(
        shrunkRect.bottom,
        lessThanOrEqualTo(
          tester.getRect(find.byType(TerminalComposeInputBar)).top,
        ),
      );
    },
  );

  testWidgets(
    'right-docked floating window stays stationary during scroll when clear of scroll-to-bottom button',
    (tester) async {
      final env = await pumpPage(tester);
      env.workspace.floatingWindows.floatItem(
        _floatingItem('/a.txt', subtitle: '/'),
      );
      await pumpTransition(tester);

      final scrollController = await _writeScrollback(
        tester,
        env.workspace.activeSession!,
      );
      final initialTop = tester.getRect(_dockBubble()).top;

      scrollController.jumpTo(0);
      await pumpTransition(tester);
      expect(
        tester
            .widget<TerminalScrollToBottomButton>(
              find.byType(TerminalScrollToBottomButton),
            )
            .visible,
        isTrue,
      );
      expect(tester.getRect(_dockBubble()).top, closeTo(initialTop, 0.01));

      await _dragSettle(tester, _dockBubble(), const Offset(0, -60));
      final draggedTop = tester.getRect(_dockBubble()).top;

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
      expect(tester.getRect(_dockBubble()).top, closeTo(draggedTop, 0.01));

      await tester.tap(_edgeHandle());
      await tester.pumpAndSettle();
      final expandedTop = tester.getRect(_dockBubble()).top;

      scrollController.jumpTo(0);
      await pumpTransition(tester);
      expect(tester.getRect(_dockBubble()).top, closeTo(expandedTop, 0.01));
    },
  );

  testWidgets(
    'cancelled pan over dismiss zone does not dismiss floated items',
    (tester) async {
      final env = await pumpPage(tester);
      env.workspace.floatingWindows.floatItem(
        _floatingItem('/a.txt', subtitle: '/'),
      );
      await pumpTransition(tester);
      await _expandHandle(tester);

      final dockRect = tester.getRect(find.byType(TerminalFloatingDock));
      final gesture = await tester.startGesture(
        tester.getCenter(_dockBubble()),
      );
      await gesture.moveTo(Offset(dockRect.center.dx, dockRect.bottom - 36));
      await tester.pump();
      await gesture.cancel();
      await pumpTransition(tester);

      expect(env.workspace.floatingWindows.hasItemsForNode('node-a'), isTrue);
      expect(_dockBubble(), findsOneWidget);
    },
  );

  testWidgets(
    'silent refresh transitioning to binary clears stale cached text and hides text actions',
    (tester) async {
      final sftp = _repoSftp(
        home: '/home/dev',
        dir: '/home/dev',
        rawFiles: {
          'notes.md': Uint8List.fromList([0x00, 0x01, 0x02, 0x03]),
        },
      );
      await pumpTerminalApp(
        tester,
        TerminalFileViewer(
          sftp: sftp,
          file: const TerminalFileViewerTarget(
            path: '/home/dev/notes.md',
            name: 'notes.md',
            subtitle: '~',
          ),
          palette: AppPalette.tunn,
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
      );
      await pumpTransition(tester);

      expect(find.text('Binary file'), findsOneWidget);
      expect(find.byTooltip('Copy contents'), findsNothing);
      expect(find.byTooltip('Source'), findsNothing);
      expect(find.byTooltip('Preview'), findsNothing);
    },
  );

  testWidgets(
    'TerminalFileViewer header with Float button fits cleanly at 320px width',
    (tester) async {
      const fileName = 'very_long_architecture_plan_name.md';
      await pumpTerminalApp(
        tester,
        TerminalFileViewer(
          sftp: _repoSftp(
            home: '/home/dev',
            dir: '/home/dev',
            textFiles: {fileName: '# Heading\n\nBody text'},
          ),
          file: const TerminalFileViewerTarget(
            path: '/home/dev/$fileName',
            name: fileName,
            subtitle: '~/projects/long/nested/directory',
          ),
          palette: AppPalette.tunn,
          brightness: Brightness.dark,
          actions: TerminalFileViewerActions(
            onBack: () {},
            onInsert: (_) {},
            onMinimize: (_) {},
          ),
        ),
        boxSize: const Size(320, 600),
      );
      await pumpTransition(tester);

      for (final tip in const [
        'Back',
        'Source',
        'Copy contents',
        'Float window',
        'Insert path',
      ]) {
        expect(find.byTooltip(tip), findsOneWidget);
      }
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'floated items start tucked and tapping anywhere outside auto-tucks single and multi-card strips',
    (tester) async {
      final env = await pumpPage(tester);

      // (a) Single floated item starts tucked.
      env.workspace.floatingWindows.floatItem(
        _floatingItem('/a.md', subtitle: '/'),
      );
      await pumpTransition(tester);
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(_edgeHandle(), findsOneWidget);
      expect(_dockCard(), findsNothing);

      // (b) Expanding and tapping terminal background auto-tucks it.
      await _expandHandle(tester);
      expect(env.workspace.floatingWindows.tucked, isFalse);
      expect(_dockCard(), findsOneWidget);

      final terminalRect = tester.getRect(find.byType(VtTerminalView));
      await tester.tapAt(Offset(terminalRect.left + 24, terminalRect.top + 24));
      await tester.pump(const Duration(milliseconds: 350));
      await pumpTransition(tester);
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(_edgeHandle(), findsOneWidget);
      expect(_dockCard(), findsNothing);

      // (c) Tapping header button auto-tucks without blocking the tap.
      await _expandHandle(tester);
      expect(find.byType(TerminalComposeInputBar), findsNothing);

      await _tapTransition(tester, find.byTooltip('Input line'));
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(_edgeHandle(), findsOneWidget);
      expect(
        find.byType(TerminalComposeInputBar),
        findsOneWidget,
        reason: 'Outside tap must still reach the header button unblocked',
      );

      // (d) Multi-card strip starts tucked and auto-tucks on outside tap.
      env.workspace.floatingWindows.floatItem(
        _floatingItem('/b.md', subtitle: '/', floatedAt: DateTime(2026, 1, 2)),
      );
      await pumpTransition(tester);
      expect(env.workspace.floatingWindows.tucked, isTrue);
      await _expandHandle(tester);
      expect(env.workspace.floatingWindows.tucked, isFalse);

      await tester.tapAt(Offset(terminalRect.left + 24, terminalRect.top + 24));
      await tester.pump(const Duration(milliseconds: 350));
      await pumpTransition(tester);
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(_edgeHandle(), findsOneWidget);
    },
  );

  testWidgets(
    'overscrolling a 5-card scrollable strip outward toward the docked edge tucks it',
    (tester) async {
      final env = await pumpPage(tester);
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
      await pumpTransition(tester);
      expect(env.workspace.floatingWindows.tucked, isTrue);
      await _expandHandle(tester);
      expect(env.workspace.floatingWindows.tucked, isFalse);

      expect(tester.takeException(), isNull);
      final dockRect = tester.getRect(_dockBubble());
      expect(dockRect.left, greaterThanOrEqualTo(0));
      expect(dockRect.right, lessThanOrEqualTo(390));
      expect(
        _dockCard(TerminalFloatingItem.idFor('/doc_5.md')),
        findsOneWidget,
      );

      await tester.dragFrom(dockRect.center, const Offset(120, 0));
      await tester.pumpAndSettle();
      expect(env.workspace.floatingWindows.tucked, isTrue);
      expect(_edgeHandle(), findsOneWidget);
    },
  );

  testWidgets(
    'floats a git diff with scrollOffset, renders DIFF badge & preview card, and restores directly',
    (tester) async {
      String makeDiff(String tag) => [
        '@@ -1,40 +1,40 @@',
        for (var i = 0; i < 40; i++) '-old line $tag $i',
        for (var i = 0; i < 40; i++) '+new line $tag $i',
      ].join('\n');

      final aux = _diffAux(diffText: makeDiff('v1'));
      await pumpPage(tester, session: aux);

      await _openFromFiles(tester, 'app.dart', changesTab: true);
      expect(find.byType(TerminalDiffView), findsOneWidget);
      expect(find.textContaining('Diff · ~/repo/lib'), findsOneWidget);

      final diffScroll = _verticalScroll(tester, TerminalDiffView);
      diffScroll.jumpTo(140);
      await tester.pump();
      expect(diffScroll.pixels, closeTo(140, 1));

      await _tapTransition(tester, find.byKey(_kDiffMinimize));
      expect(find.byType(TerminalDiffView), findsNothing);
      expect(find.byType(TerminalFilesPanel), findsNothing);
      expect(_edgeHandle(), findsOneWidget);

      await _expandHandle(tester);
      expect(_dockCard(), findsOneWidget);
      expect(
        find.descendant(of: _dockCard(), matching: find.text('DIFF')),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: _dockCard(),
          matching: find.textContaining('-old line v1 0'),
        ),
        findsOneWidget,
      );

      await tester.longPress(_dockBubble());
      await pumpTransition(tester);
      expect(find.text('Floating windows'), findsOneWidget);
      expect(find.byIcon(Icons.difference_rounded), findsOneWidget);

      final refreshGate = Completer<NodeGitDiff?>();
      aux.diffGate = refreshGate;

      await _tapTransition(
        tester,
        find.descendant(
          of: find.byType(ListTile),
          matching: find.text('app.dart'),
        ),
      );
      expect(find.byType(TerminalFilesPanel), findsNothing);
      expect(find.byType(TerminalDiffView), findsOneWidget);
      expect(find.textContaining('line v1'), findsWidgets);
      expect(_verticalScroll(tester, TerminalDiffView).pixels, closeTo(140, 1));

      refreshGate.complete(NodeGitDiff(diff: makeDiff('v2')));
      await pumpTransition(tester);
      expect(find.textContaining('line v2'), findsWidgets);
    },
  );

  Future<void> verifyRestoreAndBackKeepsFloated(
    WidgetTester tester, {
    required SshTerminalSession session,
    required TerminalFloatingItem item,
    required Type viewerType,
  }) async {
    final env = await pumpPage(tester, session: session);
    env.workspace.floatingWindows.floatItem(item);
    await pumpTransition(tester);

    await _expandHandle(tester);
    await _tapTransition(tester, _dockCard(item.id));
    expect(find.byType(viewerType), findsOneWidget);

    await tester.tap(find.byTooltip('Back'));
    await pumpTransition(tester, duration: _kPopDuration);
    expect(find.byType(viewerType), findsNothing);
    expect(
      env.workspace.floatingWindows.itemsForNode('node-a').single.id,
      item.id,
    );
    expect(env.workspace.floatingWindows.tucked, isTrue);
    expect(_edgeHandle(), findsOneWidget);
  }

  testWidgets(
    'restoring a floated file and pressing Back keeps it in the floating dock',
    (tester) => verifyRestoreAndBackKeepsFloated(
      tester,
      session: _readmeAux('# Hello\n\nBody text'),
      item: _floatingItem(
        '$_kRepo/README.md',
        cachedText: '# Hello\n\nBody text',
      ),
      viewerType: TerminalFileViewer,
    ),
  );

  testWidgets(
    'restoring a floated diff and pressing Back keeps it in the floating dock',
    (tester) => verifyRestoreAndBackKeepsFloated(
      tester,
      session: _diffAux(includeStatus: false),
      item: _floatingItem(
        '$_kRepo/lib/app.dart',
        subtitle: 'Diff · ~/repo/lib',
        kind: TerminalFloatingItemKind.diff,
        diffRepo: _kRepo,
        cachedText: '@@ -1 +1 @@\n-old\n+new\n',
      ),
      viewerType: TerminalDiffView,
    ),
  );

  Future<void> verifyFloatDismissesPanelMidShrink(
    WidgetTester tester, {
    required SshTerminalSession session,
    required String itemName,
    required Type viewerType,
    required Key minimizeKey,
    bool changesTab = false,
    Size size = const Size(390, 720),
  }) async {
    await pumpPage(tester, session: session, size: size);
    await _openFromFiles(tester, itemName, changesTab: changesTab);
    expect(find.byType(viewerType), findsOneWidget);

    await tester.tap(find.byKey(minimizeKey));
    await pumpTransition(tester, duration: const Duration(milliseconds: 120));
    expect(_shrinkKey(), findsOneWidget);
    expect(find.byType(TerminalFilesPanel), findsNothing);

    await pumpTransition(tester);
    expect(find.byType(viewerType), findsNothing);
    expect(find.byType(TerminalFilesPanel), findsNothing);
    expect(_edgeHandle(), findsOneWidget);
  }

  testWidgets(
    'floating a file from phone Files bottom sheet dismisses panel immediately mid-shrink',
    (tester) => verifyFloatDismissesPanelMidShrink(
      tester,
      session: _readmeAux('# Readme\n\nBody text\n'),
      itemName: 'README.md',
      viewerType: TerminalFileViewer,
      minimizeKey: _kFileMinimize,
    ),
  );

  testWidgets(
    'floating a diff from Files Changes tab dismisses panel immediately mid-shrink',
    (tester) => verifyFloatDismissesPanelMidShrink(
      tester,
      session: _diffAux(),
      itemName: 'app.dart',
      viewerType: TerminalDiffView,
      minimizeKey: _kDiffMinimize,
      changesTab: true,
    ),
  );

  testWidgets(
    'floating a file from wide-screen Files drawer dismisses the drawer immediately',
    (tester) => verifyFloatDismissesPanelMidShrink(
      tester,
      session: _readmeAux('# Wide Screen Readme\n'),
      itemName: 'README.md',
      viewerType: TerminalFileViewer,
      minimizeKey: _kFileMinimize,
      size: const Size(900, 720),
    ),
  );

  testWidgets(
    'normal Back button from a file viewer opened from Files panel still returns to Files panel',
    (tester) async {
      await pumpPage(tester, session: _readmeAux());
      await _openFromFiles(tester, 'README.md');
      expect(find.byType(TerminalFileViewer), findsOneWidget);

      await tester.tap(find.byTooltip('Back'));
      await pumpTransition(tester, duration: _kPopDuration);
      expect(find.byType(TerminalFileViewer), findsNothing);
      expect(find.byType(TerminalFilesPanel), findsOneWidget);
      expect(_edgeHandle(), findsNothing);
    },
  );

  testWidgets(
    'tapping a floated file card expands to full screen from the dock',
    (tester) async {
      await pumpPage(tester, session: _readmeAux('# Expand From Float\n'));
      await _openFromFiles(tester, 'README.md');
      await _tapTransition(tester, find.byKey(_kFileMinimize));

      await _expandHandle(tester);
      expect(_dockCard(), findsOneWidget);

      await tester.tap(_dockCard());
      await pumpTransition(tester, duration: const Duration(milliseconds: 100));
      expect(_expandKey(), findsOneWidget);

      await pumpTransition(tester);
      expect(_expandKey(), findsNothing);
      expect(find.byType(TerminalFileViewer), findsOneWidget);
    },
  );

  testWidgets(
    'TerminalFloatingDock renders TerminalFloatingItemKind.browser with globe icon or captured snapshot',
    (tester) async {
      final browserNoSnapshot = TerminalFloatingItem(
        id: TerminalFloatingItem.idForBrowser('tab-1'),
        nodeId: 'node-a',
        path: 'https://docs.flutter.dev',
        previewUrl: 'https://docs.flutter.dev',
        browserTabId: 'tab-1',
        title: 'Flutter Docs',
        subtitle: 'docs.flutter.dev',
        kind: TerminalFloatingItemKind.browser,
        floatedAt: DateTime.utc(2026, 12, 24),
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

      await pumpTerminalApp(
        tester,
        TerminalFloatingDock(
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
        boxSize: const Size(390, 600),
      );

      expect(
        find.descendant(
          of: _dockCard(browserNoSnapshot.id),
          matching: find.byIcon(Icons.language_rounded),
        ),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: _dockCard(browserWithSnapshot.id),
          matching: find.byType(Image),
        ),
        findsOneWidget,
      );
    },
  );

  group('terminalFloatingTargetAlignment', () {
    test('maps left and right edges with clamped vertical fractions', () {
      for (final (edge, fraction, expected) in const [
        (TerminalFloatingDockEdge.left, 0.0, Alignment(-0.96, -0.72)),
        (TerminalFloatingDockEdge.right, 1.0, Alignment(0.96, 0.72)),
        (TerminalFloatingDockEdge.right, 0.5, Alignment(0.96, 0.0)),
        (TerminalFloatingDockEdge.left, -0.4, Alignment(-0.96, -0.72)),
        (TerminalFloatingDockEdge.right, 1.8, Alignment(0.96, 0.72)),
      ]) {
        expect(terminalFloatingTargetAlignment(edge, fraction), expected);
      }
    });
  });

  group('TerminalFloatablePageRoute', () {
    testWidgets('uses shrink-toward-dock transition on popAsFloat', (
      tester,
    ) async {
      final expectedAlignment = terminalFloatingTargetAlignment(
        TerminalFloatingDockEdge.left,
        0.25,
      );
      late TerminalFloatablePageRoute<String> pushedRoute;
      String? popResult;

      await _pumpRouteHost(
        tester,
        onOpen: (context) {
          pushedRoute = TerminalFloatablePageRoute<String>(
            floatTargetAlignment: () => expectedAlignment,
            builder: (ctx) => Scaffold(
              body: TextButton(
                onPressed: () => TerminalFloatablePageRoute.popAsFloat<String>(
                  ctx,
                  result: 'floated',
                ),
                child: const Text('Float now'),
              ),
            ),
          );
          unawaited(
            Navigator.of(
              context,
            ).push<String>(pushedRoute).then((v) => popResult = v),
          );
        },
      );

      await tester.tap(find.text('Open'));
      await pumpTransition(tester, duration: const Duration(milliseconds: 120));
      expect(pushedRoute.isPoppingAsFloat, isFalse);
      expect(_shrinkKey(), findsNothing);

      await pumpTransition(tester);
      await tester.tap(find.text('Float now'));
      await pumpTransition(tester, duration: const Duration(milliseconds: 120));

      expect(pushedRoute.isPoppingAsFloat, isTrue);
      _expectFloatTransform(tester, _shrinkKey(), expectedAlignment);

      await pumpTransition(tester);
      expect(popResult, 'floated');
      expect(find.text('Open'), findsOneWidget);
    });

    testWidgets('keeps default transition on normal Navigator.pop', (
      tester,
    ) async {
      late TerminalFloatablePageRoute<String> pushedRoute;
      String? popResult;

      await _pumpRouteHost(
        tester,
        onOpen: (context) {
          pushedRoute = TerminalFloatablePageRoute<String>(
            builder: (ctx) => Scaffold(
              body: TextButton(
                onPressed: () => Navigator.of(ctx).pop('backed'),
                child: const Text('Back now'),
              ),
            ),
          );
          unawaited(
            Navigator.of(
              context,
            ).push<String>(pushedRoute).then((v) => popResult = v),
          );
        },
      );

      await _tapTransition(tester, find.text('Open'));
      await tester.tap(find.text('Back now'));
      await pumpTransition(tester, duration: const Duration(milliseconds: 120));

      expect(pushedRoute.isPoppingAsFloat, isFalse);
      expect(_shrinkKey(), findsNothing);
      await pumpTransition(tester);
      expect(popResult, 'backed');
    });

    testWidgets('skips shrink transform when disableAnimations is true', (
      tester,
    ) async {
      late TerminalFloatablePageRoute<bool> pushedRoute;
      await _pumpRouteHost(
        tester,
        disableAnimations: true,
        onOpen: (context) {
          pushedRoute = TerminalFloatablePageRoute<bool>(
            builder: (ctx) => Scaffold(
              body: TextButton(
                onPressed: () => TerminalFloatablePageRoute.popAsFloat<bool>(
                  ctx,
                  result: false,
                ),
                child: const Text('Float reduced motion'),
              ),
            ),
          );
          unawaited(Navigator.of(context).push<bool>(pushedRoute));
        },
      );

      await _tapTransition(tester, find.text('Open'));
      await tester.tap(find.text('Float reduced motion'));
      await pumpTransition(tester, duration: const Duration(milliseconds: 120));
      expect(pushedRoute.isPoppingAsFloat, isTrue);
      expect(_shrinkKey(), findsNothing);
      await pumpTransition(tester);
      expect(find.text('Open'), findsOneWidget);
    });

    testWidgets(
      'canTransitionFrom returns false so underlying iOS route does not shift',
      (tester) async {
        final previousRoute = MaterialPageRoute<void>(
          builder: (_) => const SizedBox.shrink(),
        );
        final floatRoute = TerminalFloatablePageRoute<void>(
          builder: (_) => const SizedBox.shrink(),
        );
        expect(floatRoute.canTransitionFrom(previousRoute), isFalse);
      },
    );

    testWidgets('popAsFloat resets flag when maybePop is vetoed by PopScope', (
      tester,
    ) async {
      late TerminalFloatablePageRoute<void> pushedRoute;
      await _pumpRouteHost(
        tester,
        onOpen: (context) {
          pushedRoute = TerminalFloatablePageRoute<void>(
            builder: (ctx) => PopScope(
              canPop: false,
              child: TextButton(
                onPressed: () =>
                    TerminalFloatablePageRoute.popAsFloat<void>(ctx),
                child: const Text('Float blocked'),
              ),
            ),
          );
          unawaited(Navigator.of(context).push(pushedRoute));
        },
      );

      await _tapTransition(tester, find.text('Open'));
      await _tapTransition(tester, find.text('Float blocked'));
      expect(pushedRoute.isPoppingAsFloat, isFalse);
      expect(find.text('Float blocked'), findsOneWidget);
    });

    testWidgets('popAsFloat ignores rapid second call on the same route', (
      tester,
    ) async {
      final results = <bool>[];
      await _pumpRouteHost(
        tester,
        onOpen: (context) => unawaited(
          Navigator.of(context).push(
            TerminalFloatablePageRoute<void>(
              builder: (ctx) => TextButton(
                onPressed: () {
                  results.add(TerminalFloatablePageRoute.popAsFloat<void>(ctx));
                  results.add(TerminalFloatablePageRoute.popAsFloat<void>(ctx));
                },
                child: const Text('Float twice'),
              ),
            ),
          ),
        ),
      );

      await _tapTransition(tester, find.text('Open'));
      await _tapTransition(tester, find.text('Float twice'));
      expect(results, [true, false]);
      expect(find.text('Open'), findsOneWidget);
    });
  });

  group('Floatable viewers integration', () {
    Future<void> verifyViewerFloatAndBack(
      WidgetTester tester, {
      required String openLabel,
      required Alignment targetAlignment,
      required void Function(BuildContext context) onOpen,
      required Finder floatButton,
      required Finder backButton,
      VoidCallback? afterFloatMidTransition,
    }) async {
      await _pumpRouteHost(tester, buttonLabel: openLabel, onOpen: onOpen);

      await _tapTransition(tester, find.text(openLabel));
      await tester.tap(floatButton);
      await pumpTransition(tester, duration: const Duration(milliseconds: 120));

      afterFloatMidTransition?.call();
      expect(_shrinkKey(), findsOneWidget);
      final transform = tester.widget<Transform>(_shrinkKey());
      expect(transform.alignment, targetAlignment);
      expect(transform.transform.storage[0], lessThan(1.0));
      expect(transform.transform.storage[5], lessThan(1.0));

      await pumpTransition(tester);
      expect(find.text(openLabel), findsOneWidget);

      await _tapTransition(tester, find.text(openLabel));
      await tester.tap(backButton);
      await pumpTransition(tester, duration: const Duration(milliseconds: 120));
      expect(_shrinkKey(), findsNothing);
      await pumpTransition(tester);
      expect(find.text(openLabel), findsOneWidget);
    }

    testWidgets(
      'TerminalFileViewerPage float button shrinks while back button does not',
      (tester) async {
        final session = _buildSessionController();
        addTearDown(session.dispose);
        final targetAlignment = terminalFloatingTargetAlignment(
          TerminalFloatingDockEdge.right,
          0.6,
        );
        final floatedItems = <TerminalFloatingItem>[];

        await verifyViewerFloatAndBack(
          tester,
          openLabel: 'Open File',
          targetAlignment: targetAlignment,
          floatButton: find.byKey(_kFileMinimize),
          backButton: find.byTooltip('Back'),
          afterFloatMidTransition: () => expect(floatedItems, hasLength(1)),
          onOpen: (context) => unawaited(
            showTerminalFileViewer(
              context: context,
              session: session,
              palette: AppPalette.values.first,
              brightness: Brightness.dark,
              path: '$_kRepo/README.md',
              initialFloatingItem: _floatingItem(
                '$_kRepo/README.md',
                cachedText: '# Hello\n\nCached text.\n',
              ),
              onFloatItem: floatedItems.add,
              floatTargetAlignment: () => targetAlignment,
            ),
          ),
        );
      },
    );

    testWidgets(
      'TerminalDiffViewerPage float button shrinks while back button does not',
      (tester) async {
        final session = _buildSessionController();
        addTearDown(session.dispose);
        final targetAlignment = terminalFloatingTargetAlignment(
          TerminalFloatingDockEdge.left,
          0.3,
        );
        final floatedItems = <TerminalFloatingItem>[];

        await verifyViewerFloatAndBack(
          tester,
          openLabel: 'Open Diff',
          targetAlignment: targetAlignment,
          floatButton: find.byKey(_kDiffMinimize),
          backButton: find.byTooltip('Back'),
          afterFloatMidTransition: () => expect(floatedItems, hasLength(1)),
          onOpen: (context) => unawaited(
            showTerminalDiffViewer(
              context: context,
              session: session,
              palette: AppPalette.values.first,
              brightness: Brightness.dark,
              path: '$_kRepo/lib/app.dart',
              repo: _kRepo,
              initialFloatingItem: _floatingItem(
                '$_kRepo/lib/app.dart',
                subtitle: 'Diff · ~/repo/lib',
                kind: TerminalFloatingItemKind.diff,
                diffRepo: _kRepo,
                cachedText: '@@ -1 +1 @@\n-old\n+new\n',
              ),
              onFloatItem: floatedItems.add,
              floatTargetAlignment: () => targetAlignment,
            ),
          ),
        );
      },
    );

    testWidgets(
      'expandFromFloat zooms from dock anchor with matching float speed',
      (tester) async {
        final expectedAlignment = terminalFloatingTargetAlignment(
          TerminalFloatingDockEdge.right,
          0.3,
        );
        late TerminalFloatablePageRoute<String> pushedRoute;

        await _pumpRouteHost(
          tester,
          buttonLabel: 'Restore card',
          onOpen: (context) {
            pushedRoute = TerminalFloatablePageRoute<String>(
              floatTargetAlignment: () => expectedAlignment,
              expandFromFloat: true,
              builder: (ctx) => Scaffold(
                body: TextButton(
                  onPressed: () =>
                      TerminalFloatablePageRoute.popAsFloat<String>(
                        ctx,
                        result: 'floated',
                      ),
                  child: const Text('Float again'),
                ),
              ),
            );
            unawaited(Navigator.of(context).push<String>(pushedRoute));
          },
        );

        await tester.tap(find.text('Restore card'));
        await pumpTransition(
          tester,
          duration: const Duration(milliseconds: 100),
        );

        expect(
          pushedRoute.transitionDuration,
          TerminalFloatablePageRoute.floatTransitionDuration,
        );
        expect(
          pushedRoute.transitionDuration,
          lessThan(const Duration(milliseconds: 300)),
        );
        _expectFloatTransform(tester, _expandKey(), expectedAlignment);

        await tester.pump(const Duration(milliseconds: 120));
        expect(_expandKey(), findsNothing);
        expect(find.text('Float again'), findsOneWidget);

        await tester.tap(find.text('Float again'));
        await tester.pump();
        expect(
          pushedRoute.reverseTransitionDuration,
          TerminalFloatablePageRoute.floatTransitionDuration,
        );
        await tester.pump(const Duration(milliseconds: 100));
        expect(_shrinkKey(), findsOneWidget);
        await tester.pump(const Duration(milliseconds: 120));
        expect(_shrinkKey(), findsNothing);
        expect(find.text('Restore card'), findsOneWidget);
      },
    );

    testWidgets(
      'expandFromFloat skips scale transform when disableAnimations is true',
      (tester) async {
        await _pumpRouteHost(
          tester,
          buttonLabel: 'Restore reduced',
          disableAnimations: true,
          onOpen: (context) => unawaited(
            Navigator.of(context).push<void>(
              TerminalFloatablePageRoute<void>(
                expandFromFloat: true,
                builder: (_) =>
                    const Scaffold(body: Text('Reduced motion restored')),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Restore reduced'));
        await pumpTransition(
          tester,
          duration: const Duration(milliseconds: 100),
        );
        expect(_expandKey(), findsNothing);
        await pumpTransition(tester);
        expect(find.text('Reduced motion restored'), findsOneWidget);
      },
    );

    testWidgets(
      'expandFromFloat keeps standard back duration and transition on normal pop',
      (tester) async {
        late TerminalFloatablePageRoute<String> pushedRoute;
        await _pumpRouteHost(
          tester,
          buttonLabel: 'Restore',
          onOpen: (context) {
            pushedRoute = TerminalFloatablePageRoute<String>(
              expandFromFloat: true,
              builder: (ctx) => Scaffold(
                body: TextButton(
                  onPressed: () => Navigator.of(ctx).pop('backed'),
                  child: const Text('Back'),
                ),
              ),
            );
            unawaited(Navigator.of(context).push<String>(pushedRoute));
          },
        );

        await _tapTransition(tester, find.text('Restore'));
        expect(
          pushedRoute.reverseTransitionDuration,
          greaterThan(TerminalFloatablePageRoute.floatTransitionDuration),
        );

        await tester.tap(find.text('Back'));
        await pumpTransition(
          tester,
          duration: const Duration(milliseconds: 100),
        );
        expect(_shrinkKey(), findsNothing);
        expect(_expandKey(), findsNothing);
        await pumpTransition(tester);
        expect(find.text('Restore'), findsOneWidget);
      },
    );

    testWidgets(
      'expandFromFloat supports iOS edge swipe-back completion without freezing',
      (tester) async {
        late TerminalFloatablePageRoute<String> pushedRoute;
        late NavigatorState navigator;
        String? popResult = 'unset';

        await _pumpRouteHost(
          tester,
          buttonLabel: 'Restore',
          platform: TargetPlatform.iOS,
          onOpen: (context) {
            navigator = Navigator.of(context);
            pushedRoute = TerminalFloatablePageRoute<String>(
              expandFromFloat: true,
              builder: (_) => const Scaffold(
                body: Center(child: Text('Restored floating page')),
              ),
            );
            unawaited(
              navigator.push<String>(pushedRoute).then((v) => popResult = v),
            );
          },
        );

        await _tapTransition(tester, find.text('Restore'));
        expect(find.text('Restored floating page'), findsOneWidget);

        final gesture = await tester.startGesture(const Offset(5, 300));
        await gesture.moveBy(const Offset(24, 0));
        await tester.pump();
        expect(pushedRoute.popGestureInProgress, isTrue);
        expect(_expandKey(), findsNothing);
        expect(_shrinkKey(), findsNothing);

        await gesture.moveBy(const Offset(450, 0));
        await tester.pump();
        await gesture.up();
        await tester.pumpAndSettle();

        expect(popResult, isNull);
        expect(find.text('Restored floating page'), findsNothing);
        expect(find.text('Restore'), findsOneWidget);
        expect(navigator.userGestureInProgress, isFalse);
      },
    );

    testWidgets(
      'expandFromFloat supports iOS edge swipe-back cancel and stays interactive',
      (tester) async {
        late TerminalFloatablePageRoute<String> pushedRoute;
        var tapCount = 0;

        await _pumpRouteHost(
          tester,
          buttonLabel: 'Restore',
          platform: TargetPlatform.iOS,
          onOpen: (context) {
            pushedRoute = TerminalFloatablePageRoute<String>(
              expandFromFloat: true,
              builder: (ctx) => Scaffold(
                body: Center(
                  child: Column(
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      TextButton(
                        onPressed: () => tapCount++,
                        child: const Text('Tap me'),
                      ),
                      TextButton(
                        onPressed: () =>
                            TerminalFloatablePageRoute.popAsFloat<String>(
                              ctx,
                              result: 'floated',
                            ),
                        child: const Text('Float again'),
                      ),
                    ],
                  ),
                ),
              ),
            );
            unawaited(Navigator.of(context).push<String>(pushedRoute));
          },
        );

        await _tapTransition(tester, find.text('Restore'));

        final gesture = await tester.startGesture(const Offset(5, 300));
        await gesture.moveBy(const Offset(40, 0));
        await tester.pump();
        expect(pushedRoute.popGestureInProgress, isTrue);
        expect(_expandKey(), findsNothing);

        await gesture.up();
        await pumpTransition(
          tester,
          duration: const Duration(milliseconds: 50),
        );
        expect(_expandKey(), findsNothing);

        await pumpTransition(tester);
        expect(pushedRoute.popGestureInProgress, isFalse);

        await tester.tap(find.text('Tap me'));
        await tester.pump();
        expect(tapCount, 1);

        await tester.tap(find.text('Float again'));
        await pumpTransition(
          tester,
          duration: const Duration(milliseconds: 100),
        );
        expect(_shrinkKey(), findsOneWidget);
        await pumpTransition(tester);
        expect(find.text('Restore'), findsOneWidget);
      },
    );
  });
}
