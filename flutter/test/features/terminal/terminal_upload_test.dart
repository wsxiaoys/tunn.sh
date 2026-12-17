import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/gestures.dart';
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
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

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

Future<Uint8List> _createValidPngBytes() async {
  final recorder = ui.PictureRecorder();
  final canvas = Canvas(recorder);
  canvas.drawRect(
    const Rect.fromLTWH(0, 0, 16, 16),
    Paint()..color = const Color(0xFF336699),
  );
  final picture = recorder.endRecording();
  final image = await picture.toImage(16, 16);
  try {
    final data = await image.toByteData(format: ui.ImageByteFormat.png);
    return data!.buffer.asUint8List();
  } finally {
    image.dispose();
    picture.dispose();
  }
}

/// Connects only once [session] resolves, so a test can hold the
/// upload in its connecting phase.
class _GatedSftpRepository implements SftpRepository {
  _GatedSftpRepository(this.session);

  final Future<SftpSession> session;
  int connectCalls = 0;

  @override
  Future<SftpSession> connect(RoomTarget host) {
    connectCalls += 1;
    return session;
  }
}

class _CountingSftpRepository implements SftpRepository {
  _CountingSftpRepository(this.session);

  final SftpSession session;
  int connectCalls = 0;

  @override
  Future<SftpSession> connect(RoomTarget host) async {
    connectCalls += 1;
    return session;
  }
}

class _FailOnResolveSftpSession extends FakeSftpSession {
  _FailOnResolveSftpSession() : super(home: '/home/u', tree: {'/home/u': []});

  @override
  Future<String> resolve(String path) async {
    throw StateError('resolve failed');
  }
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

Future<
  ({FakeTerminalSession terminalSession, FakeSftpSession sftpSession})
>
_pumpUploadPage(
  WidgetTester tester, {
  SftpRepository? sftpRepository,
  TerminalUploadFilePicker? uploadFilePicker,
  Stream<void>? screenshotEvents,
  Future<Uint8List?> Function()? captureScreenshotOverride,
  Duration recentScreenshotTtl = const Duration(seconds: 30),
  GlobalKey<NavigatorState>? navigatorKey,
}) async {
  final terminalSession = FakeTerminalSession();
  final workspace = TerminalWorkspaceController(
    FakeTerminalRepository.immediate(terminalSession),
  );
  final themeController = ThemeController(InMemoryThemePreferences());
  final sftpSession = FakeSftpSession(home: '/home/u', tree: {'/home/u': []});
  final controller = workspace.open(buildHost('h1'));
  await tester.runAsync(controller.connect);
  addTearDown(workspace.dispose);

  await tester.pumpWidget(
    MaterialApp(
      navigatorKey: navigatorKey,
      home: TerminalPage(
        workspace: workspace,
        themeController: themeController,
        sftpRepository: sftpRepository ?? FakeSftpRepository(sftpSession),
        deps: TerminalPageDeps(
          uploadFilePicker: uploadFilePicker,
          screenshotEvents: screenshotEvents,
          captureScreenshotOverride: captureScreenshotOverride,
          recentScreenshotTtl: recentScreenshotTtl,
        ),
      ),
    ),
  );
  await tester.pump();
  return (terminalSession: terminalSession, sftpSession: sftpSession);
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  installNoopWakelock();

  final fixedNow = DateTime(2026, 7, 4, 14, 35, 2);
  late Uint8List samplePng;

  setUpAll(() async {
    samplePng = await _createValidPngBytes();
  });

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
            unawaited(controller.cancel());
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

    test(
      'prefers openSftp and never calls repository.connect when openSftp succeeds',
      () async {
        final reusedSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final fallbackSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final repo = _CountingSftpRepository(fallbackSession);
        var openSftpCalls = 0;
        final controller = TerminalUploadController(
          host: buildHost('h1'),
          repository: repo,
          openSftp: () async {
            openSftpCalls += 1;
            return reusedSession;
          },
          now: () => fixedNow,
        );
        controller.prepare([
          _file('reused.txt', [1, 2, 3]),
        ]);

        await controller.uploadAll();

        expect(controller.phase, TerminalUploadPhase.success);
        expect(openSftpCalls, 1);
        expect(repo.connectCalls, 0);
        expect(
          reusedSession.writtenFiles[
              '/home/u/.cache/tunn.sh/uploads/2026-07-04/reused.txt'],
          [1, 2, 3],
        );
        expect(reusedSession.closeCount, 1);
        expect(fallbackSession.writtenFiles, isEmpty);
      },
    );

    test(
      'falls back to repository.connect when openSftp throws synchronously',
      () async {
        final fallbackSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final repo = _CountingSftpRepository(fallbackSession);
        final controller = TerminalUploadController(
          host: buildHost('h1'),
          repository: repo,
          openSftp: () => throw StateError('not connected'),
          now: () => fixedNow,
        );
        controller.prepare([
          _file('sync-fallback.txt', [4, 5]),
        ]);

        await controller.uploadAll();

        expect(controller.phase, TerminalUploadPhase.success);
        expect(repo.connectCalls, 1);
        expect(
          fallbackSession.writtenFiles[
              '/home/u/.cache/tunn.sh/uploads/2026-07-04/sync-fallback.txt'],
          [4, 5],
        );
        expect(fallbackSession.closeCount, 1);
      },
    );

    test(
      'falls back to repository.connect when openSftp throws asynchronously',
      () async {
        final fallbackSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final repo = _CountingSftpRepository(fallbackSession);
        final controller = TerminalUploadController(
          host: buildHost('h1'),
          repository: repo,
          openSftp: () => Future.error(UnsupportedError('sftp unsupported')),
          now: () => fixedNow,
        );
        controller.prepare([
          _file('async-fallback.txt', [6, 7]),
        ]);

        await controller.uploadAll();

        expect(controller.phase, TerminalUploadPhase.success);
        expect(repo.connectCalls, 1);
        expect(
          fallbackSession.writtenFiles[
              '/home/u/.cache/tunn.sh/uploads/2026-07-04/async-fallback.txt'],
          [6, 7],
        );
        expect(fallbackSession.closeCount, 1);
      },
    );

    test(
      'does not fall back when cancelled while openSftp is pending and later resolves',
      () async {
        final openGate = Completer<SftpSession>();
        final fallbackSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final repo = _CountingSftpRepository(fallbackSession);
        final controller = TerminalUploadController(
          host: buildHost('h1'),
          repository: repo,
          openSftp: () => openGate.future,
          now: () => fixedNow,
        );
        controller.prepare([
          _file('a.txt', [1]),
        ]);

        final upload = controller.uploadAll();
        expect(controller.phase, TerminalUploadPhase.connecting);

        unawaited(controller.cancel());
        expect(controller.phase, TerminalUploadPhase.cancelled);

        final lateSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        openGate.complete(lateSession);
        await upload;

        expect(controller.phase, TerminalUploadPhase.cancelled);
        expect(controller.error, isNull);
        expect(repo.connectCalls, 0);
        expect(lateSession.closeCount, 1);
        expect(lateSession.writtenFiles, isEmpty);
      },
    );

    test(
      'does not fall back when cancelled while openSftp is pending and later rejects',
      () async {
        final openGate = Completer<SftpSession>();
        final fallbackSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final repo = _CountingSftpRepository(fallbackSession);
        final controller = TerminalUploadController(
          host: buildHost('h1'),
          repository: repo,
          openSftp: () => openGate.future,
          now: () => fixedNow,
        );
        controller.prepare([
          _file('a.txt', [1]),
        ]);

        final upload = controller.uploadAll();
        expect(controller.phase, TerminalUploadPhase.connecting);

        unawaited(controller.cancel());
        expect(controller.phase, TerminalUploadPhase.cancelled);

        openGate.completeError(StateError('channel closed'));
        await upload;

        expect(controller.phase, TerminalUploadPhase.cancelled);
        expect(controller.error, isNull);
        expect(repo.connectCalls, 0);
      },
    );

    test(
      'dispose while openSftp is pending closes late-resolved session without writes or fallback',
      () async {
        final openGate = Completer<SftpSession>();
        final fallbackSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final repo = _CountingSftpRepository(fallbackSession);
        final controller = TerminalUploadController(
          host: buildHost('h1'),
          repository: repo,
          openSftp: () => openGate.future,
          now: () => fixedNow,
        );
        controller.prepare([
          _file('a.txt', [1]),
        ]);

        final upload = controller.uploadAll();
        expect(controller.phase, TerminalUploadPhase.connecting);

        controller.dispose();

        final lateSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        openGate.complete(lateSession);
        await upload;

        expect(controller.phase, TerminalUploadPhase.cancelled);
        expect(repo.connectCalls, 0);
        expect(lateSession.closeCount, 1);
        expect(lateSession.writtenFiles, isEmpty);
      },
    );

    test(
      'dispose while openSftp is pending skips fallback when openSftp rejects',
      () async {
        final openGate = Completer<SftpSession>();
        final fallbackSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final repo = _CountingSftpRepository(fallbackSession);
        final controller = TerminalUploadController(
          host: buildHost('h1'),
          repository: repo,
          openSftp: () => openGate.future,
          now: () => fixedNow,
        );
        controller.prepare([
          _file('a.txt', [1]),
        ]);

        final upload = controller.uploadAll();
        expect(controller.phase, TerminalUploadPhase.connecting);

        controller.dispose();

        openGate.completeError(StateError('channel closed'));
        await upload;

        expect(controller.phase, TerminalUploadPhase.cancelled);
        expect(repo.connectCalls, 0);
      },
    );

    test(
      'does not fall back to repository.connect when post-open SFTP write or resolve fails',
      () async {
        final fallbackSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final repo = _CountingSftpRepository(fallbackSession);

        final writeFailSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
          writeError: StateError('disk full'),
        );
        final writeController = TerminalUploadController(
          host: buildHost('h1'),
          repository: repo,
          openSftp: () async => writeFailSession,
          now: () => fixedNow,
        );
        writeController.prepare([
          _file('a.txt', [1]),
        ]);
        await writeController.uploadAll();

        expect(writeController.phase, TerminalUploadPhase.failed);
        expect(writeController.error, contains('disk full'));
        expect(repo.connectCalls, 0);
        expect(writeFailSession.closeCount, 1);

        final resolveFailSession = _FailOnResolveSftpSession();
        final resolveController = TerminalUploadController(
          host: buildHost('h1'),
          repository: repo,
          openSftp: () async => resolveFailSession,
          now: () => fixedNow,
        );
        resolveController.prepare([
          _file('b.txt', [2]),
        ]);
        await resolveController.uploadAll();

        expect(resolveController.phase, TerminalUploadPhase.failed);
        expect(resolveController.error, contains('resolve failed'));
        expect(repo.connectCalls, 0);
        expect(resolveFailSession.closeCount, 1);
      },
    );

  });

  group('insertSpacedToken', () {
    const cases = <(String, String, int, int, String, String, int?)>[
      ('returns current unchanged when token is empty or whitespace (empty)', 'hello', 5, 5, '', 'hello', 5),
      ('returns current unchanged when token is empty or whitespace (whitespace)', 'hello', 5, 5, '   ', 'hello', 5),
      ('adds trailing space when inserting into an empty field', '', -1, -1, "'/a/my shot.png'", "'/a/my shot.png' ", 17),
      ('adds leading and trailing space after existing non-space text', 'check this', 10, 10, "'/a/shot.png'", "check this '/a/shot.png' ", 25),
      ('does not double-space when existing text ends with whitespace', 'check this ', 11, 11, "'/a/shot.png'", "check this '/a/shot.png' ", 25),
      ('pads both sides when cursor is in the middle of non-space text', 'foobar', 3, 3, "'/a.png'", "foo '/a.png' bar", 13),
      ('avoids extra spaces when cursor is adjacent to existing spaces (after space)', 'foo bar', 4, 4, "'/a.png'", "foo '/a.png' bar", null),
      ('avoids extra spaces when cursor is adjacent to existing spaces (before space)', 'foo bar', 3, 3, "'/a.png'", "foo '/a.png' bar", 12),
      ('avoids extra spaces when cursor is adjacent to existing spaces (between spaces)', 'foo  bar', 4, 4, "'/a.png'", "foo '/a.png' bar", 12),
      ('replaces active selection cleanly (surrounded)', 'check OLD now', 6, 9, "'/a.png'", "check '/a.png' now", 14),
      ('replaces active selection cleanly (tight)', 'fooBARbaz', 6, 3, "'/a.png'", "foo '/a.png' baz", null),
      ('appends at end when selection is invalid', 'check this', -1, -1, "'/a.png'", "check this '/a.png' ", 20),
      ('handles multi-path tokens with clean outer spacing', 'compare', 7, 7, " '/a/1.png' '/a/2.png' ", "compare '/a/1.png' '/a/2.png' ", 30),
    ];

    for (final (name, text, base, extent, token, expectedText, expectedOffset)
        in cases) {
      test(name, () {
        final value = TextEditingValue(
          text: text,
          selection: TextSelection(baseOffset: base, extentOffset: extent),
        );
        final result = insertSpacedToken(value, token);
        expect(result.text, expectedText);
        if (expectedOffset != null) {
          expect(
            result.selection,
            TextSelection.collapsed(offset: expectedOffset),
          );
        }
      });
    }
  });

  group('Terminal upload flow', () {
    Future<void> tapUploadKeycap(WidgetTester tester) async {
      await tester.scrollUntilVisible(
        find.byIcon(Icons.image_rounded),
        80,
        scrollable: find
            .descendant(
              of: find.byType(TerminalKeyboardBar),
              matching: find.byType(Scrollable),
            )
            .first,
      );
      await tester.tap(find.byIcon(Icons.image_rounded));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));
    }

    Future<void> longPressUploadKeycap(WidgetTester tester) async {
      final uploadIcon = find.byIcon(Icons.image_rounded);
      await tester.scrollUntilVisible(
        uploadIcon,
        80,
        scrollable: find
            .descendant(
              of: find.byType(TerminalKeyboardBar),
              matching: find.byType(Scrollable),
            )
            .first,
      );
      final gesture = await tester.startGesture(tester.getCenter(uploadIcon));
      await tester.pump(kLongPressTimeout + const Duration(milliseconds: 50));
      await gesture.up();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));
    }

    testWidgets(
      'compose mode auto-inserts quoted path, closes sheet, and smart-spaces after draft and across consecutive uploads',
      (tester) async {
        const names = ['first shot.png', 'my shot.png', 'second.png'];
        var pickCount = 0;
        final pickedSources = <TerminalUploadSource>[];
        final env = await _pumpUploadPage(
          tester,
          uploadFilePicker: (source) async {
            pickedSources.add(source);
            return [_file(names[pickCount++], samplePng)];
          },
        );

        await tapUploadKeycap(tester);
        expect(pickedSources, [TerminalUploadSource.image]);

        // Single image skips the pending sheet and opens markup directly.
        await pumpUntilFound(tester, find.byKey(const ValueKey('markup-canvas')));
        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(env.sftpSession.writtenFiles, isEmpty);

        await tester.tap(find.byKey(const ValueKey('markup-confirm')));
        await pumpUntilCondition(
          tester,
          () => env.sftpSession.writtenFiles.isNotEmpty,
        );
        await tester.pumpAndSettle();

        // Sheet auto-dismissed without tapping "Insert path".
        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(
          env.sftpSession.writtenFiles.keys.single,
          endsWith('/first shot.png'),
        );

        // Nothing sent to the PTY yet; the quoted path + trailing space is in
        // the compose box.
        expect(env.terminalSession.sent, isEmpty);
        final field = tester.widget<TextField>(find.byType(TextField));
        final emptyBoxText = field.controller!.text;
        expect(emptyBoxText, startsWith('~/.cache/tunn.sh/uploads/'));
        expect(emptyBoxText, endsWith("/'first shot.png' "));

        // Now seed an existing draft and verify smart-spacing across two
        // consecutive uploads.
        await tester.enterText(find.byType(TextField), 'check this');
        await tester.pump();

        await tapUploadKeycap(tester);
        await pumpUntilFound(tester, find.byKey(const ValueKey('markup-canvas')));
        await tester.tap(find.byKey(const ValueKey('markup-confirm')));
        await pumpUntilCondition(
          tester,
          () => env.sftpSession.writtenFiles.length == 2,
        );
        await tester.pumpAndSettle();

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
        await pumpUntilFound(tester, find.byKey(const ValueKey('markup-canvas')));
        await tester.tap(find.byKey(const ValueKey('markup-confirm')));
        await pumpUntilCondition(
          tester,
          () => env.sftpSession.writtenFiles.length == 3,
        );
        await tester.pumpAndSettle();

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
        expect(env.terminalSession.sent, isEmpty);

        // Flush the terminal resize debounce timer.
        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'direct mode auto-inserts quoted path with trailing space to terminal and closes sheet',
      (tester) async {
        final env = await _pumpUploadPage(
          tester,
          uploadFilePicker: (_) async => [_file('my shot.png', samplePng)],
        );

        // Hide the Input line to enter direct keyboard mode.
        await tester.tap(find.byTooltip('Hide input line'));
        await tester.pump();
        expect(find.byType(TextField), findsNothing);

        await tapUploadKeycap(tester);
        await pumpUntilFound(tester, find.byKey(const ValueKey('markup-canvas')));
        await tester.tap(find.byKey(const ValueKey('markup-confirm')));
        await pumpUntilCondition(
          tester,
          () => env.sftpSession.writtenFiles.isNotEmpty,
        );
        await tester.pumpAndSettle();

        expect(find.byType(TerminalUploadSheet), findsNothing);
        final sent = env.terminalSession.sent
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

    testWidgets(
      'multi-photo pick skips pending confirmation and uploads all photos immediately',
      (tester) async {
        final env = await _pumpUploadPage(
          tester,
          uploadFilePicker: (_) async => [
            _file('shot-1.png', samplePng),
            _file('shot-2.png', samplePng),
            _file('shot-3.png', samplePng),
          ],
        );

        await tapUploadKeycap(tester);
        await pumpUntilCondition(
          tester,
          () => env.sftpSession.writtenFiles.length == 3,
        );
        await tester.pumpAndSettle();

        // No pending confirmation sheet or single-image markup page blocked it.
        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(find.byKey(const ValueKey('markup-canvas')), findsNothing);
        expect(env.sftpSession.writtenFiles.length, 3);

        final field = tester.widget<TextField>(find.byType(TextField));
        expect(
          field.controller!.text,
          matches(
            RegExp(
              r'^~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/shot-1\.png '
              r'~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/shot-2\.png '
              r'~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/shot-3\.png $',
            ),
          ),
        );

        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets('failed uploads keep sheet open and do not auto-insert', (
      tester,
    ) async {
      final env = await _pumpUploadPage(
        tester,
        sftpRepository: ThrowingSftpRepository(),
        uploadFilePicker: (_) async => [
          _file('a.txt', [1]),
        ],
      );
      await tapUploadKeycap(tester);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

      expect(find.byType(TerminalUploadSheet), findsOneWidget);
      expect(find.text('Upload failed'), findsOneWidget);
      expect(find.textContaining('Nothing was inserted'), findsOneWidget);
      expect(env.terminalSession.sent, isEmpty);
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
        final sftpSession = _FailOnWriteSftpSession(failOnWrite: 2);
        final env = await _pumpUploadPage(
          tester,
          sftpRepository: FakeSftpRepository(sftpSession),
          uploadFilePicker: (_) async => [
            _file('first.png', [1]),
            _file('second.png', [2]),
          ],
        );
        await tester.enterText(find.byType(TextField), 'look');
        await tester.pump();

        await tapUploadKeycap(tester);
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
        expect(env.terminalSession.sent, isEmpty);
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
      final env = await _pumpUploadPage(
        tester,
        sftpRepository: _GatedSftpRepository(connect.future),
        uploadFilePicker: (_) async => [
          _file('a.txt', [1]),
        ],
      );
      await tapUploadKeycap(tester);
      await tester.pump();

      expect(find.text('Connecting…'), findsOneWidget);
      await tester.tap(find.text('Cancel'));
      await tester.pump();

      expect(find.byType(TerminalUploadSheet), findsOneWidget);
      expect(find.text('Upload cancelled'), findsOneWidget);
      expect(env.terminalSession.sent, isEmpty);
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

    testWidgets(
      'long-press on normal upload keycap requests local file picker, uploads non-image directly, and inserts quoted path',
      (tester) async {
        final pickedSources = <TerminalUploadSource>[];
        final env = await _pumpUploadPage(
          tester,
          uploadFilePicker: (source) async {
            pickedSources.add(source);
            return [
              _file('report draft.pdf', [10, 20, 30, 40]),
            ];
          },
        );

        await longPressUploadKeycap(tester);
        await pumpUntilCondition(
          tester,
          () => env.sftpSession.writtenFiles.isNotEmpty,
        );
        await tester.pumpAndSettle();

        expect(pickedSources, [TerminalUploadSource.file]);
        expect(find.byKey(const ValueKey('markup-canvas')), findsNothing);
        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(
          env.sftpSession.writtenFiles.keys.single,
          endsWith('/report draft.pdf'),
        );
        final field = tester.widget<TextField>(find.byType(TextField));
        expect(
          field.controller!.text,
          matches(
            RegExp(
              r"^~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/'report draft\.pdf' $",
            ),
          ),
        );

        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'reuses active terminal session openSftp when connected and avoids sftpRepository.connect',
      (tester) async {
        final reusedSftp = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final fallbackSftp = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final fallbackRepo = _CountingSftpRepository(fallbackSftp);
        final auxSession = ControllableAuxSession(sftpSession: reusedSftp);
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(auxSession),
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
              sftpRepository: fallbackRepo,
              deps: TerminalPageDeps(
                uploadFilePicker: (_) async => [
                  _file('reused.txt', [1, 2, 3]),
                ],
              ),
            ),
          ),
        );
        await tester.pump();

        await longPressUploadKeycap(tester);
        await pumpUntilCondition(
          tester,
          () => reusedSftp.writtenFiles.isNotEmpty,
        );
        await tester.pumpAndSettle();

        expect(auxSession.openSftpCalls, 1);
        expect(fallbackRepo.connectCalls, 0);
        expect(reusedSftp.writtenFiles.keys.single, endsWith('/reused.txt'));
        expect(reusedSftp.closeCount, 1);
        expect(fallbackSftp.writtenFiles, isEmpty);

        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'falls back to sftpRepository.connect when terminal session openSftp is unavailable or disconnected',
      (tester) async {
        final fallbackSftp = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final fallbackRepo = _CountingSftpRepository(fallbackSftp);
        final auxSession = ControllableAuxSession();
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(auxSession),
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
              sftpRepository: fallbackRepo,
              deps: TerminalPageDeps(
                uploadFilePicker: (_) async => [
                  _file('fallback.txt', [4, 5]),
                ],
              ),
            ),
          ),
        );
        await tester.pump();

        await longPressUploadKeycap(tester);
        await pumpUntilCondition(
          tester,
          () => fallbackSftp.writtenFiles.isNotEmpty,
        );
        await tester.pumpAndSettle();

        expect(auxSession.openSftpCalls, 1);
        expect(fallbackRepo.connectCalls, 1);
        expect(fallbackSftp.writtenFiles.keys.single, endsWith('/fallback.txt'));

        await tester.pump(const Duration(milliseconds: 300));
      },
    );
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

  group('Screenshot-aware upload button in TerminalPage', () {
    Future<void> scrollUploadKeyVisible(WidgetTester tester) async {
      await tester.scrollUntilVisible(
        find.byIcon(Icons.image_rounded),
        80,
        scrollable: find
            .descendant(
              of: find.byType(TerminalKeyboardBar),
              matching: find.byType(Scrollable),
            )
            .first,
      );
    }

    testWidgets(
      'screenshot event arms upload keycap, tap opens markup & uploads PNG, and TTL clears it',
      (tester) async {
        final screenshotEvents = StreamController<void>.broadcast();
        addTearDown(screenshotEvents.close);

        final env = await _pumpUploadPage(
          tester,
          screenshotEvents: screenshotEvents.stream,
          captureScreenshotOverride: () async => samplePng,
          recentScreenshotTtl: const Duration(seconds: 2),
        );
        await scrollUploadKeyVisible(tester);

        // Before screenshot: normal keycap, no screenshot-ready key.
        expect(
          find.byKey(const ValueKey('terminal-upload-screenshot-ready')),
          findsNothing,
        );
        expect(
          find.byTooltip('Upload photo · Hold for files'),
          findsOneWidget,
        );

        // Emit screenshot -> keycap becomes screenshot-aware.
        screenshotEvents.add(null);
        await tester.pump();
        await tester.pump();

        expect(
          find.byKey(const ValueKey('terminal-upload-screenshot-ready')),
          findsOneWidget,
        );
        expect(
          find.byTooltip(
            'Markup & upload recent screenshot · Hold for files',
          ),
          findsOneWidget,
        );

        // TTL expiry clears the indicator when untouched.
        await tester.pump(const Duration(seconds: 3));
        expect(
          find.byKey(const ValueKey('terminal-upload-screenshot-ready')),
          findsNothing,
        );

        // Emit again and tap to mark up & upload.
        screenshotEvents.add(null);
        await tester.pump();
        await tester.pump();
        expect(
          find.byKey(const ValueKey('terminal-upload-screenshot-ready')),
          findsOneWidget,
        );

        await tester.tap(
          find.byKey(const ValueKey('terminal-upload-screenshot-ready')),
        );
        await pumpUntilFound(
          tester,
          find.byKey(const ValueKey('markup-canvas')),
        );
        expect(find.byKey(const ValueKey('markup-pick-other')), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('markup-confirm')));
        await pumpUntilFound(tester, find.byType(TerminalKeyboardBar));
        await tester.pump(const Duration(milliseconds: 350));

        expect(env.sftpSession.writtenFiles.keys, hasLength(1));
        expect(env.sftpSession.writtenFiles.keys.single, endsWith('.png'));
        expect(
          find.byKey(const ValueKey('terminal-upload-screenshot-ready')),
          findsNothing,
        );

        final field = tester.widget<TextField>(find.byType(TextField));
        expect(
          field.controller!.text,
          contains('~/.cache/tunn.sh/uploads/'),
        );

        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'long-press on screenshot-ready upload keycap requests local file picker',
      (tester) async {
        final screenshotEvents = StreamController<void>.broadcast();
        addTearDown(screenshotEvents.close);

        final pickedSources = <TerminalUploadSource>[];
        await _pumpUploadPage(
          tester,
          screenshotEvents: screenshotEvents.stream,
          captureScreenshotOverride: () async => samplePng,
          uploadFilePicker: (source) async {
            pickedSources.add(source);
            return [_file('picked.png', samplePng)];
          },
        );
        await scrollUploadKeyVisible(tester);

        screenshotEvents.add(null);
        await tester.pump();
        await tester.pump();

        final keycap = find.byKey(
          const ValueKey('terminal-upload-screenshot-ready'),
        );
        expect(keycap, findsOneWidget);

        // Long-press past kLongPressTimeout requests the local file picker,
        // and a single picked image goes straight into the markup editor.
        final gesture = await tester.startGesture(tester.getCenter(keycap));
        await tester.pump(kLongPressTimeout + const Duration(milliseconds: 50));
        await gesture.up();
        await pumpUntilFound(tester, find.byKey(const ValueKey('markup-canvas')));

        expect(pickedSources, [TerminalUploadSource.file]);
        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(find.byKey(const ValueKey('markup-canvas')), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('markup-cancel')));
        await tester.pumpAndSettle();
        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'tapping markup-pick-other from screenshot-ready markup requests image picker',
      (tester) async {
        final screenshotEvents = StreamController<void>.broadcast();
        addTearDown(screenshotEvents.close);

        final pickedSources = <TerminalUploadSource>[];
        await _pumpUploadPage(
          tester,
          screenshotEvents: screenshotEvents.stream,
          captureScreenshotOverride: () async => samplePng,
          uploadFilePicker: (source) async {
            pickedSources.add(source);
            return [_file('other.png', samplePng)];
          },
        );
        await scrollUploadKeyVisible(tester);

        screenshotEvents.add(null);
        await tester.pump();
        await tester.pump();

        await tester.tap(
          find.byKey(const ValueKey('terminal-upload-screenshot-ready')),
        );
        await pumpUntilFound(
          tester,
          find.byKey(const ValueKey('markup-canvas')),
        );
        expect(find.byKey(const ValueKey('markup-pick-other')), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('markup-pick-other')));
        await pumpUntilCondition(tester, () => pickedSources.isNotEmpty);
        expect(pickedSources, [TerminalUploadSource.image]);

        await pumpUntilCondition(
          tester,
          () => find.byType(CircularProgressIndicator).evaluate().isEmpty,
        );
        await tester.pumpAndSettle();
        expect(find.byKey(const ValueKey('markup-pick-other')), findsNothing);
        expect(find.byKey(const ValueKey('markup-canvas')), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('markup-cancel')));
        await tester.pumpAndSettle();
        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'ignores screenshot events while another route occludes TerminalPage',
      (tester) async {
        final screenshotEvents = StreamController<void>.broadcast();
        addTearDown(screenshotEvents.close);

        var captureCalls = 0;
        final navigatorKey = GlobalKey<NavigatorState>();
        await _pumpUploadPage(
          tester,
          navigatorKey: navigatorKey,
          screenshotEvents: screenshotEvents.stream,
          captureScreenshotOverride: () async {
            captureCalls += 1;
            return samplePng;
          },
        );
        await scrollUploadKeyVisible(tester);

        // Push another route on top of TerminalPage (e.g. Browser or Markup).
        unawaited(
          navigatorKey.currentState!.push(
            MaterialPageRoute<void>(
              builder: (_) => const Scaffold(body: Text('Occluding route')),
            ),
          ),
        );
        await tester.pumpAndSettle();
        expect(find.text('Occluding route'), findsOneWidget);

        // Screenshot event while occluded must be ignored.
        screenshotEvents.add(null);
        await tester.pump();
        await tester.pump();
        expect(captureCalls, 0);

        // Returning to TerminalPage must still show the unarmed upload keycap.
        navigatorKey.currentState!.pop();
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('terminal-upload-screenshot-ready')),
          findsNothing,
        );

        await tester.pump(const Duration(milliseconds: 300));
      },
    );
  });
}
