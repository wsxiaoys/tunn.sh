import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/platform/external_url_bridge.g.dart';
import 'package:tunn_app/core/platform/external_url_opener.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';

/// Taps on OSC 8 hyperlinks driven through the real gesture path
/// (`TerminalView` → `TerminalGestureHandler`), with the app's default
/// `terminalMouseInput: true` so a tap is eligible to be forwarded to the pane.
void main() {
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
    debugExternalUrlHostApiOverride = _TestExternalUrlHostApi((url) async {
      external.add(url);
      return true;
    });
    addTearDown(() => debugExternalUrlHostApiOverride = null);
    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();
    expect(themeController.terminalMouseInput, isTrue);
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.immediate(session),
    );
    addTearDown(workspace.dispose);
    final controller = workspace.open(buildHost('box').copyWith(name: 'box'));

    await tester.pumpWidget(
      MaterialApp(
        home: TerminalPage(
          workspace: workspace,
          themeController: themeController,
          sftpRepository: NoNetworkSftpRepository(),
          deps: TerminalPageDeps(onOpenBrowserUrl: opened.add),
        ),
      ),
    );
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 300));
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
    final padding = tester.widget<VtTerminalView>(viewFinder).padding ?? EdgeInsets.zero;
    final local = Offset(
      padding.left + cell.x * cellSize.width + cellSize.width / 2,
      padding.top + cell.y * cellSize.height + cellSize.height / 2,
    );
    await tester.tapAt(viewBox.localToGlobal(local));
    // Wait for VtTerminalView's double-tap disambiguation timer before settling
    // the sheet animation.
    await tester.pump(const Duration(milliseconds: 350));
    await tester.pumpAndSettle();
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
      find.ancestor(of: find.text('Open'), matching: find.byType(FilledButton)),
      findsOneWidget,
    );
    expect(find.text('Copy'), findsOneWidget);
    expect(find.text('External'), findsNothing);
    await tester.tap(find.text('Open'));
    await tester.pumpAndSettle();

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
      find.ancestor(of: find.text('Open'), matching: find.byType(FilledButton)),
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
    await tester.pumpAndSettle();

    expect(external, [pr]);
    expect(opened, isEmpty);
  });

  testWidgets('a public OSC 8 target opens in the in-app Browser by default', (
    tester,
  ) async {
    await pumpTerminal(tester, '${osc8(pr, '#376')}\r\n');

    await tapCell(tester, const VtCellOffset(0, 0));

    expect(find.text(pr), findsOneWidget);
    expect(find.text('Open'), findsOneWidget);
    expect(
      find.ancestor(of: find.text('Open'), matching: find.byType(FilledButton)),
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
    await tester.pumpAndSettle();

    expect(opened, [pr]);
    expect(external, isEmpty);
  });

  testWidgets('a refused external open says so', (tester) async {
    await pumpTerminal(tester, '${osc8(pr, '#376')}\r\n');
    debugExternalUrlHostApiOverride = _TestExternalUrlHostApi((_) async => false);

    await tapCell(tester, const VtCellOffset(0, 0));
    await tester.tap(find.text('External'));
    await tester.pumpAndSettle();

    expect(find.text('Could not open link'), findsOneWidget);
    expect(opened, isEmpty);
  });
}

class _TestExternalUrlHostApi implements TunnExternalUrlHostApi {
  _TestExternalUrlHostApi(this._onOpen);

  final Future<bool> Function(String url) _onOpen;

  @override
  BinaryMessenger? get pigeonVar_binaryMessenger => null;

  @override
  String get pigeonVar_messageChannelSuffix => '';

  @override
  Future<bool> open(String url) => _onOpen(url);
}
