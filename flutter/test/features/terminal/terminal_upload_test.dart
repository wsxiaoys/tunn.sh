import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_upload_sheet.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

import '../../support/test_doubles.dart';

class _NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}

SftpEntry _entryNamed(String name) {
  return SftpEntry(name: name, path: '/x/$name', kind: SftpEntryKind.file);
}

SftpUploadFile _file(String name, List<int> bytes) {
  return SftpUploadFile(
    source: () => Stream.value(Uint8List.fromList(bytes)),
    name: name,
    size: bytes.length,
  );
}

/// Connects only once [session] resolves, so a test can hold the
/// upload in its connecting phase.
class _GatedSftpRepository implements SftpRepository {
  _GatedSftpRepository(this.session);

  final Future<SftpSession> session;

  @override
  Future<SftpSession> connect(RoomTarget host) => session;
}

/// An SFTP session whose write and close both wait on test-controlled gates:
/// an in-flight transfer over a socket that is slow to tear down.
class _StalledSftpSession extends FakeSftpSession {
  _StalledSftpSession({required this.writeGate, required this.closeGate})
    : super(home: '/home/u', tree: {'/home/u': []});

  final Future<void> writeGate;
  final Future<void> closeGate;

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) => writeGate;

  @override
  Future<void> close() async {
    closeCount += 1;
    await closeGate;
  }
}

/// An SFTP session that fails on the Nth write (1-indexed), so a test can
/// verify partial-batch failures keep the sheet open and allow manual insert.
class _FailOnWriteSftpSession extends FakeSftpSession {
  _FailOnWriteSftpSession({required this.failOnWrite})
    : super(home: '/home/u', tree: {'/home/u': []});

  final int failOnWrite;
  int _writes = 0;

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) async {
    _writes += 1;
    if (_writes >= failOnWrite) {
      throw StateError('disk full');
    }
    return super.write(path, data, length, onProgress: onProgress);
  }
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  WakelockPlusPlatformInterface.instance = _NoopWakelock();

  final fixedNow = DateTime(2026, 7, 4, 14, 35, 2);

  group('TerminalUploadController', () {
    late FakeSftpSession session;

    TerminalUploadController buildController({
      RoomTarget? host,
      Object? writeError,
    }) {
      session = FakeSftpSession(
        home: '/home/u',
        tree: {'/home/u': []},
        writeError: writeError,
      );
      return TerminalUploadController(
        host: host ?? buildHost('h1'),
        repository: FakeSftpRepository(session),
        now: () => fixedNow,
      );
    }

    test(
      'creates the dated directory chain and uploads with progress',
      () async {
        final controller = buildController();
        final progress = <TerminalUploadPhase>[];
        controller.addListener(() => progress.add(controller.phase));
        controller.prepare([
          _file('photo one.jpg', [1, 2, 3, 4]),
        ]);

        await controller.uploadAll();

        expect(controller.phase, TerminalUploadPhase.success);
        expect(session.madeDirectories, [
          '/home',
          '/home/u',
          '/home/u/.cache',
          '/home/u/.cache/tunn.sh',
          '/home/u/.cache/tunn.sh/uploads',
          '/home/u/.cache/tunn.sh/uploads/2026-07-04',
        ]);
        const path = '/home/u/.cache/tunn.sh/uploads/2026-07-04/photo one.jpg';
        expect(session.writtenFiles[path], [1, 2, 3, 4]);
        expect(controller.uploadedPaths, [path]);
        expect(
          controller.quotedPathsForInsertion,
          "~/.cache/tunn.sh/uploads/2026-07-04/'photo one.jpg'",
        );
        expect(session.closeCount, 1);
      },
    );

    test('sanitizes hostile names and resolves collisions', () async {
      final controller = buildController();
      session.tree['/home/u/.cache/tunn.sh/uploads/2026-07-04'] = [
        _entryNamed('photo.jpg'),
      ];
      // Pre-seeding the tree means makeDirectory must not clobber it.
      controller.prepare([
        _file('../../photo.jpg', [1]),
        _file('photo.jpg', [2]),
      ]);

      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.success);
      expect(controller.uploadedPaths, [
        '/home/u/.cache/tunn.sh/uploads/2026-07-04/photo-143502.jpg',
        '/home/u/.cache/tunn.sh/uploads/2026-07-04/photo-143502-2.jpg',
      ]);
    });

    test('inserts a plain default batch unquoted and home-relative', () async {
      final controller = buildController();
      controller.prepare([
        _file('IMG_6340.png', [1, 2, 3]),
      ]);

      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.success);
      expect(controller.uploadedPaths, [
        '/home/u/.cache/tunn.sh/uploads/2026-07-04/IMG_6340.png',
      ]);
      expect(
        controller.quotedPathsForInsertion,
        '~/.cache/tunn.sh/uploads/2026-07-04/IMG_6340.png',
      );
    });

    test('uploads to a custom per-host directory', () async {
      final controller = buildController(
        host: buildHost('h1').copyWith(uploadDirectory: '~/drop zone'),
      );
      controller.prepare([
        _file('a.txt', [7]),
      ]);

      await controller.uploadAll();

      expect(controller.uploadedPaths, ['/home/u/drop zone/a.txt']);
      expect(controller.quotedPathsForInsertion, "~/'drop zone'/a.txt");
    });

    test('keeps custom upload directories outside home absolute', () async {
      final controller = buildController(
        host: buildHost('h1').copyWith(uploadDirectory: '/srv/drop zone'),
      );
      controller.prepare([
        _file('a.txt', [7]),
      ]);

      await controller.uploadAll();

      expect(controller.uploadedPaths, ['/srv/drop zone/a.txt']);
      expect(controller.quotedPathsForInsertion, "'/srv/drop zone/a.txt'");
    });

    test(
      'reports failure and keeps state recoverable on write errors',
      () async {
        final controller = buildController(writeError: StateError('disk full'));
        controller.prepare([
          _file('a.txt', [1]),
        ]);

        await controller.uploadAll();

        expect(controller.phase, TerminalUploadPhase.failed);
        expect(controller.error, contains('disk full'));
        expect(controller.uploadedPaths, isEmpty);
        expect(session.closeCount, 1);
      },
    );

    test('fails cleanly when the connection cannot be opened', () async {
      final controller = TerminalUploadController(
        host: buildHost('h1'),
        repository: ThrowingSftpRepository(),
        now: () => fixedNow,
      );
      controller.prepare([
        _file('a.txt', [1]),
      ]);

      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.failed);
      expect(controller.error, isNotNull);
    });

    test(
      'cancelling between files stops the batch and closes the session',
      () async {
        final controller = buildController();
        controller.prepare([
          _file('a.txt', [1]),
          _file('b.txt', [2]),
        ]);
        controller.addListener(() {
          if (controller.items.first.done &&
              controller.phase == TerminalUploadPhase.uploading) {
            controller.cancel();
          }
        });

        await controller.uploadAll();

        expect(controller.phase, TerminalUploadPhase.cancelled);
        expect(controller.uploadedPaths, hasLength(1));
        expect(session.writtenFiles.keys, hasLength(1));
        expect(session.closeCount, greaterThanOrEqualTo(1));
      },
    );

    test(
      'cancel flips to cancelled at once while still connecting',
      () async {
        final connect = Completer<SftpSession>();
        final controller = TerminalUploadController(
          host: buildHost('h1'),
          repository: _GatedSftpRepository(connect.future),
          now: () => fixedNow,
        );
        controller.prepare([
          _file('a.txt', [1]),
        ]);
        final upload = controller.uploadAll();
        expect(controller.phase, TerminalUploadPhase.connecting);

        final phases = <TerminalUploadPhase>[];
        controller.addListener(() => phases.add(controller.phase));
        unawaited(controller.cancel());

        // Synchronously, before the connect (or any close) resolves.
        expect(controller.phase, TerminalUploadPhase.cancelled);
        expect(phases, [TerminalUploadPhase.cancelled]);

        // The late connect is torn down and never steps the phase back.
        final lateSession = FakeSftpSession(home: '/home/u', tree: {'/home/u': []});
        connect.complete(lateSession);
        await upload;
        expect(controller.phase, TerminalUploadPhase.cancelled);
        expect(phases.toSet(), {TerminalUploadPhase.cancelled});
        expect(lateSession.closeCount, greaterThanOrEqualTo(1));
        expect(lateSession.writtenFiles, isEmpty);
      },
    );

    test(
      'cancel flips to cancelled before a stalled session close resolves',
      () async {
        final writeGate = Completer<void>();
        final closeGate = Completer<void>();
        final session = _StalledSftpSession(
          writeGate: writeGate.future,
          closeGate: closeGate.future,
        );
        final controller = TerminalUploadController(
          host: buildHost('h1'),
          repository: _GatedSftpRepository(Future.value(session)),
          now: () => fixedNow,
        );
        controller.prepare([
          _file('a.txt', [1]),
        ]);
        final upload = controller.uploadAll();
        await pumpEventQueue();
        expect(controller.phase, TerminalUploadPhase.uploading);

        var notified = 0;
        controller.addListener(() => notified += 1);
        final cancel = controller.cancel();

        expect(controller.phase, TerminalUploadPhase.cancelled);
        expect(notified, 1);
        await pumpEventQueue();
        expect(session.closeCount, 1);

        // The close is still stuck; the sheet is already showing cancelled.
        var cancelDone = false;
        unawaited(cancel.then((_) => cancelDone = true));
        await pumpEventQueue();
        expect(cancelDone, isFalse);
        expect(controller.phase, TerminalUploadPhase.cancelled);

        closeGate.complete();
        writeGate.completeError(StateError('channel closed'));
        await upload;
        expect(cancelDone, isTrue);
        expect(controller.phase, TerminalUploadPhase.cancelled);
        expect(controller.error, isNull);
      },
    );

    test('zero-byte files upload successfully', () async {
      final controller = buildController();
      controller.prepare([_file('empty.txt', [])]);

      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.success);
      expect(
        session
            .writtenFiles['/home/u/.cache/tunn.sh/uploads/2026-07-04/empty.txt'],
        isEmpty,
      );
    });
  });

  group('insertSpacedToken', () {
    test('returns current unchanged when token is empty or whitespace', () {
      const value = TextEditingValue(
        text: 'hello',
        selection: TextSelection.collapsed(offset: 5),
      );
      expect(insertSpacedToken(value, ''), value);
      expect(insertSpacedToken(value, '   '), value);
    });

    test('adds trailing space when inserting into an empty field', () {
      final result = insertSpacedToken(
        TextEditingValue.empty,
        "'/a/my shot.png'",
      );
      expect(result.text, "'/a/my shot.png' ");
      expect(
        result.selection,
        const TextSelection.collapsed(offset: "'/a/my shot.png' ".length),
      );
    });

    test('adds leading and trailing space after existing non-space text', () {
      const current = TextEditingValue(
        text: 'check this',
        selection: TextSelection.collapsed(offset: 10),
      );
      final result = insertSpacedToken(current, "'/a/shot.png'");
      expect(result.text, "check this '/a/shot.png' ");
      expect(
        result.selection,
        TextSelection.collapsed(offset: result.text.length),
      );
    });

    test('does not double-space when existing text ends with whitespace', () {
      const current = TextEditingValue(
        text: 'check this ',
        selection: TextSelection.collapsed(offset: 11),
      );
      final result = insertSpacedToken(current, "'/a/shot.png'");
      expect(result.text, "check this '/a/shot.png' ");
      expect(
        result.selection,
        TextSelection.collapsed(offset: result.text.length),
      );
    });

    test('pads both sides when cursor is in the middle of non-space text', () {
      const current = TextEditingValue(
        text: 'foobar',
        selection: TextSelection.collapsed(offset: 3),
      );
      final result = insertSpacedToken(current, "'/a.png'");
      expect(result.text, "foo '/a.png' bar");
      expect(
        result.selection,
        const TextSelection.collapsed(offset: "foo '/a.png' ".length),
      );
    });

    test('avoids extra spaces when cursor is adjacent to existing spaces', () {
      const afterSpace = TextEditingValue(
        text: 'foo bar',
        selection: TextSelection.collapsed(offset: 4),
      );
      expect(
        insertSpacedToken(afterSpace, "'/a.png'").text,
        "foo '/a.png' bar",
      );

      const beforeSpace = TextEditingValue(
        text: 'foo bar',
        selection: TextSelection.collapsed(offset: 3),
      );
      final beforeRes = insertSpacedToken(beforeSpace, "'/a.png'");
      expect(beforeRes.text, "foo '/a.png' bar");
      expect(
        beforeRes.selection,
        const TextSelection.collapsed(offset: "foo '/a.png'".length),
      );

      const betweenSpaces = TextEditingValue(
        text: 'foo  bar',
        selection: TextSelection.collapsed(offset: 4),
      );
      final betweenRes = insertSpacedToken(betweenSpaces, "'/a.png'");
      expect(betweenRes.text, "foo '/a.png' bar");
      expect(
        betweenRes.selection,
        const TextSelection.collapsed(offset: "foo '/a.png'".length),
      );
    });

    test('replaces active selection cleanly', () {
      const surrounded = TextEditingValue(
        text: 'check OLD now',
        selection: TextSelection(baseOffset: 6, extentOffset: 9),
      );
      final res = insertSpacedToken(surrounded, "'/a.png'");
      expect(res.text, "check '/a.png' now");
      expect(
        res.selection,
        const TextSelection.collapsed(offset: "check '/a.png'".length),
      );

      const tight = TextEditingValue(
        text: 'fooBARbaz',
        selection: TextSelection(baseOffset: 6, extentOffset: 3),
      );
      expect(insertSpacedToken(tight, "'/a.png'").text, "foo '/a.png' baz");
    });

    test('appends at end when selection is invalid', () {
      const invalid = TextEditingValue(text: 'check this');
      final result = insertSpacedToken(invalid, "'/a.png'");
      expect(result.text, "check this '/a.png' ");
      expect(
        result.selection,
        TextSelection.collapsed(offset: result.text.length),
      );
    });

    test('handles multi-path tokens with clean outer spacing', () {
      const current = TextEditingValue(
        text: 'compare',
        selection: TextSelection.collapsed(offset: 7),
      );
      final result = insertSpacedToken(current, " '/a/1.png' '/a/2.png' ");
      expect(result.text, "compare '/a/1.png' '/a/2.png' ");
      expect(
        result.selection,
        TextSelection.collapsed(offset: result.text.length),
      );
    });
  });

  group('Terminal upload flow', () {
    Future<void> tapUploadKeycap(WidgetTester tester) async {
      await tester.scrollUntilVisible(
        find.byIcon(Icons.upload_file_rounded),
        80,
        scrollable: find
            .descendant(
              of: find.byType(TerminalKeyboardBar),
              matching: find.byType(Scrollable),
            )
            .first,
      );
      await tester.tap(find.byIcon(Icons.upload_file_rounded));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));
    }

    testWidgets(
      'compose mode auto-inserts quoted path into compose box and closes sheet',
      (tester) async {
        final terminalSession = TrackableTerminalSession();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(terminalSession),
        );
        final themeController = ThemeController(InMemoryThemePreferences());
        final sftpSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final controller = workspace.open(buildHost('h1'));
        await tester.runAsync(controller.connect);
        addTearDown(workspace.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: FakeSftpRepository(sftpSession),
              uploadFilePicker: () async => [
                _file('my shot.png', [9, 9]),
              ],
            ),
          ),
        );
        await tester.pump();

        await tapUploadKeycap(tester);

        // Confirmation state: filename, size, and explicit Upload action.
        expect(find.byType(TerminalUploadSheet), findsOneWidget);
        expect(find.text('my shot.png'), findsOneWidget);
        expect(find.text('2 B'), findsOneWidget);
        expect(sftpSession.writtenFiles, isEmpty);

        await tester.tap(find.text('Upload'));
        await tester.pump();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 350));

        // Sheet auto-dismissed without tapping "Insert path".
        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(sftpSession.writtenFiles.keys.single, endsWith('/my shot.png'));

        // Nothing sent to the PTY yet; the quoted path + trailing space is in
        // the compose box.
        expect(terminalSession.sent, isEmpty);
        final field = tester.widget<TextField>(find.byType(TextField));
        final text = field.controller!.text;
        expect(text, startsWith('~/.cache/tunn.sh/uploads/'));
        expect(text, endsWith("/'my shot.png' "));

        // Flush the terminal resize debounce timer.
        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'compose mode smart-spaces after existing draft and across consecutive uploads',
      (tester) async {
        final terminalSession = TrackableTerminalSession();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(terminalSession),
        );
        final themeController = ThemeController(InMemoryThemePreferences());
        final sftpSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final controller = workspace.open(buildHost('h1'));
        await tester.runAsync(controller.connect);
        addTearDown(workspace.dispose);

        var pickCount = 0;
        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: FakeSftpRepository(sftpSession),
              uploadFilePicker: () async {
                pickCount += 1;
                return [
                  _file(pickCount == 1 ? 'my shot.png' : 'second.png', [1, 2]),
                ];
              },
            ),
          ),
        );
        await tester.pump();

        await tester.enterText(find.byType(TextField), 'check this');
        await tester.pump();

        await tapUploadKeycap(tester);
        await tester.tap(find.text('Upload'));
        await tester.pump();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 350));

        final field = tester.widget<TextField>(find.byType(TextField));
        final afterFirst = field.controller!.text;
        expect(
          afterFirst,
          matches(
            RegExp(
              r"^check this ~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/'my shot\.png' $",
            ),
          ),
        );

        // Second upload appends cleanly with a single space between paths.
        await tapUploadKeycap(tester);
        await tester.tap(find.text('Upload'));
        await tester.pump();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 350));

        final afterSecond = field.controller!.text;
        expect(afterSecond, isNot(contains('  ')));
        expect(
          afterSecond,
          matches(
            RegExp(
              r"^check this ~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/'my shot\.png' ~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/second\.png $",
            ),
          ),
        );
        expect(terminalSession.sent, isEmpty);

        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'direct mode auto-inserts quoted path with trailing space to terminal and closes sheet',
      (tester) async {
        final terminalSession = TrackableTerminalSession();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(terminalSession),
        );
        final themeController = ThemeController(InMemoryThemePreferences());
        final sftpSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final controller = workspace.open(buildHost('h1'));
        await tester.runAsync(controller.connect);
        addTearDown(workspace.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: FakeSftpRepository(sftpSession),
              uploadFilePicker: () async => [
                _file('my shot.png', [9, 9]),
              ],
            ),
          ),
        );
        await tester.pump();

        // Hide the Input line to enter direct keyboard mode.
        await tester.tap(find.byTooltip('Hide input line'));
        await tester.pump();
        expect(find.byType(TextField), findsNothing);

        await tapUploadKeycap(tester);
        await tester.tap(find.text('Upload'));
        await tester.pump();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 350));

        expect(find.byType(TerminalUploadSheet), findsNothing);
        final sent = terminalSession.sent
            .map((bytes) => utf8.decode(bytes))
            .join();
        expect(
          sent,
          matches(
            RegExp(
              r"^~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/'my shot\.png' $",
            ),
          ),
        );
        expect(sent, isNot(contains('\r')));

        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets('failed uploads keep sheet open and do not auto-insert', (
      tester,
    ) async {
      final terminalSession = TrackableTerminalSession();
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(terminalSession),
      );
      final themeController = ThemeController(InMemoryThemePreferences());
      final controller = workspace.open(buildHost('h1'));
      await tester.runAsync(controller.connect);
      addTearDown(workspace.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: ThrowingSftpRepository(),
            uploadFilePicker: () async => [
              _file('a.txt', [1]),
            ],
          ),
        ),
      );
      await tester.pump();
      await tapUploadKeycap(tester);
      await tester.tap(find.text('Upload'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

      expect(find.byType(TerminalUploadSheet), findsOneWidget);
      expect(find.text('Upload failed'), findsOneWidget);
      expect(find.textContaining('Nothing was inserted'), findsOneWidget);
      expect(terminalSession.sent, isEmpty);
      expect(
        tester.widget<TextField>(find.byType(TextField)).controller!.text,
        isEmpty,
      );

      await tester.tap(find.text('Close'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));
      expect(find.byType(TerminalUploadSheet), findsNothing);

      await tester.pump(const Duration(milliseconds: 300));
    });

    testWidgets(
      'partial upload before failure stays open and lets manual Insert path route to compose box',
      (tester) async {
        final terminalSession = TrackableTerminalSession();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(terminalSession),
        );
        final themeController = ThemeController(InMemoryThemePreferences());
        final sftpSession = _FailOnWriteSftpSession(failOnWrite: 2);
        final controller = workspace.open(buildHost('h1'));
        await tester.runAsync(controller.connect);
        addTearDown(workspace.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: FakeSftpRepository(sftpSession),
              uploadFilePicker: () async => [
                _file('first.png', [1]),
                _file('second.png', [2]),
              ],
            ),
          ),
        );
        await tester.pump();
        await tester.enterText(find.byType(TextField), 'look');
        await tester.pump();

        await tapUploadKeycap(tester);
        await tester.tap(find.text('Upload'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 100));

        // Stays open on failed; did NOT auto-insert.
        expect(find.byType(TerminalUploadSheet), findsOneWidget);
        expect(find.text('Upload failed'), findsOneWidget);
        final field = tester.widget<TextField>(find.byType(TextField));
        expect(field.controller!.text, 'look');

        // Manual Insert path is offered for the first file and routes to the
        // compose box with smart spacing.
        expect(find.text('Insert path'), findsOneWidget);
        await tester.tap(find.text('Insert path'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 350));

        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(terminalSession.sent, isEmpty);
        expect(
          field.controller!.text,
          matches(
            RegExp(
              r'^look ~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/first\.png $',
            ),
          ),
        );

        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets('cancelled uploads keep sheet open and do not auto-insert', (
      tester,
    ) async {
      final connect = Completer<SftpSession>();
      final terminalSession = TrackableTerminalSession();
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(terminalSession),
      );
      final themeController = ThemeController(InMemoryThemePreferences());
      final controller = workspace.open(buildHost('h1'));
      await tester.runAsync(controller.connect);
      addTearDown(workspace.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: _GatedSftpRepository(connect.future),
            uploadFilePicker: () async => [
              _file('a.txt', [1]),
            ],
          ),
        ),
      );
      await tester.pump();
      await tapUploadKeycap(tester);
      await tester.tap(find.text('Upload'));
      await tester.pump();

      expect(find.text('Connecting…'), findsOneWidget);
      await tester.tap(find.text('Cancel'));
      await tester.pump();

      expect(find.byType(TerminalUploadSheet), findsOneWidget);
      expect(find.text('Upload cancelled'), findsOneWidget);
      expect(terminalSession.sent, isEmpty);
      expect(
        tester.widget<TextField>(find.byType(TextField)).controller!.text,
        isEmpty,
      );

      final lateSession = FakeSftpSession(home: '/home/u', tree: {'/home/u': []});
      connect.complete(lateSession);
      await tester.pump();

      await tester.tap(find.text('Close'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));
      expect(find.byType(TerminalUploadSheet), findsNothing);

      await tester.pump(const Duration(milliseconds: 300));
    });
  });

  group('TerminalUploadSheet bottom safe area', () {
    testWidgets('the action row clears the home indicator', (tester) async {
      // A Face ID iPhone reserves a 34pt bottom inset; at a 1:1 ratio the
      // physical padding is the logical 34 the sheet sees.
      tester.view.devicePixelRatio = 1.0;
      tester.view.physicalSize = const Size(800, 600);
      tester.view.padding = const FakeViewPadding(bottom: 34);
      addTearDown(tester.view.reset);

      final controller = TerminalUploadController(
        host: buildHost('h1'),
        repository: FakeSftpRepository(
          FakeSftpSession(home: '/home/u', tree: {'/home/u': []}),
        ),
        now: () => fixedNow,
      );
      addTearDown(controller.dispose);
      controller.prepare([_file('my shot.png', [1, 2])]);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: Builder(
              builder: (context) => Center(
                child: TextButton(
                  onPressed: () => showTerminalUploadSheet(
                    context: context,
                    controller: controller,
                    onInsert: (_) {},
                  ),
                  child: const Text('open'),
                ),
              ),
            ),
          ),
        ),
      );
      await tester.tap(find.text('open'));
      await tester.pumpAndSettle();

      expect(find.byType(TerminalUploadSheet), findsOneWidget);
      final upload = tester.getRect(
        find.widgetWithText(FilledButton, 'Upload'),
      );
      final bottom =
          tester.view.physicalSize.height / tester.view.devicePixelRatio;
      // The 34pt strip plus the sheet's own 16pt padding.
      expect(bottom - upload.bottom, greaterThanOrEqualTo(34 + 16));
    });
  });
}
