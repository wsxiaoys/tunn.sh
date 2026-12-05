import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/sftp/domain/sftp_entry.dart';
import 'package:conduit/features/sftp/domain/sftp_repository.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:conduit/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_upload_sheet.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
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
          "'/home/u/.cache/tunn.sh/uploads/2026-07-04/photo one.jpg'",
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

    test('uploads to a custom per-host directory', () async {
      final controller = buildController(
        host: buildHost('h1').copyWith(uploadDirectory: '~/drop zone'),
      );
      controller.prepare([
        _file('a.txt', [7]),
      ]);

      await controller.uploadAll();

      expect(controller.uploadedPaths, ['/home/u/drop zone/a.txt']);
      expect(controller.quotedPathsForInsertion, "'/home/u/drop zone/a.txt'");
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

  group('Terminal upload flow', () {
    testWidgets('picker → confirm → progress → insert quoted path', (
      tester,
    ) async {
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
      // The Upload keycap sits in the scrolling key bar, beside Paste.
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

      // Confirmation state: filename, size, and explicit Upload action.
      expect(find.byType(TerminalUploadSheet), findsOneWidget);
      expect(find.text('my shot.png'), findsOneWidget);
      expect(find.text('2 B'), findsOneWidget);
      expect(sftpSession.writtenFiles, isEmpty);

      await tester.tap(find.text('Upload'));
      await tester.pump();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

      expect(find.text('Uploaded'), findsOneWidget);
      expect(sftpSession.writtenFiles.keys.single, endsWith('/my shot.png'));

      await tester.tap(find.text('Insert path'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));

      expect(find.byType(TerminalUploadSheet), findsNothing);
      final sent = terminalSession.sent
          .map((bytes) => utf8.decode(bytes))
          .join();
      expect(sent, contains("'"));
      expect(sent, contains('/my shot.png'));
      // Inserted, not executed: no Enter was sent.
      expect(sent, isNot(contains('\r')));

      // Flush the terminal resize debounce timer.
      await tester.pump(const Duration(milliseconds: 300));
    });

    testWidgets('failed uploads surface an error state', (tester) async {
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(TrackableTerminalSession()),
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
      await tester.tap(find.text('Upload'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

      expect(find.text('Upload failed'), findsOneWidget);
      expect(find.textContaining('Nothing was inserted'), findsOneWidget);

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
