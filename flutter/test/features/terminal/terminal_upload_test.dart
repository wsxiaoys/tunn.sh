import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart' show SftpUploadFile;
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_upload_sheet.dart';
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

const _kDatedDir = '/home/u/.cache/tunn.sh/uploads/2026-07-04';
const _kTildeDatedDir = '~/.cache/tunn.sh/uploads/2026-07-04';
const _kMarkupCanvas = ValueKey('markup-canvas');
const _kMarkupConfirm = ValueKey('markup-confirm');
const _kMarkupCancel = ValueKey('markup-cancel');
const _kMarkupPickOther = ValueKey('markup-pick-other');
const _kScreenshotReady = ValueKey('terminal-upload-screenshot-ready');

FakeSftpSession _emptySftp({Object? writeError}) =>
    FakeSftpSession(home: '/home/u', tree: {'/home/u': []}, writeError: writeError);

SftpEntry _entryNamed(String name) =>
    SftpEntry(name: name, path: '/x/$name', kind: SftpEntryKind.file);

SftpUploadFile _file(String name, List<int> bytes) => SftpUploadFile(
  source: () => Stream.value(Uint8List.fromList(bytes)),
  name: name,
  size: bytes.length,
);

Future<Uint8List> _createValidPngBytes() async {
  final recorder = ui.PictureRecorder();
  Canvas(recorder).drawRect(
    const Rect.fromLTWH(0, 0, 16, 16),
    Paint()..color = const Color(0xFF336699),
  );
  final picture = recorder.endRecording();
  final image = await picture.toImage(16, 16);
  try {
    return (await image.toByteData(format: ui.ImageByteFormat.png))!.buffer.asUint8List();
  } finally {
    image.dispose();
    picture.dispose();
  }
}

class _FailOnResolveSftpSession extends FakeSftpSession {
  _FailOnResolveSftpSession() : super(home: '/home/u', tree: {'/home/u': []});
  @override
  Future<String> resolve(String path) async => throw StateError('resolve failed');
}

class _StalledSftpSession extends FakeSftpSession {
  _StalledSftpSession({required this.writeGate, required this.closeGate})
    : super(home: '/home/u', tree: {'/home/u': []});
  final Future<void> writeGate, closeGate;

  @override
  Future<void> write(String p, Stream<Uint8List> d, int l, {void Function(int)? onProgress}) =>
      writeGate;

  @override
  Future<void> close() async {
    closeCount += 1;
    await closeGate;
  }
}

class _FailOnWriteSftpSession extends FakeSftpSession {
  _FailOnWriteSftpSession({required this.failOnWrite})
    : super(home: '/home/u', tree: {'/home/u': []});
  final int failOnWrite;
  int _writes = 0;

  @override
  Future<void> write(String p, Stream<Uint8List> d, int l, {void Function(int)? onProgress}) async {
    if (++_writes >= failOnWrite) throw StateError('disk full');
    return super.write(p, d, l, onProgress: onProgress);
  }
}

typedef _UploadEnv = ({FakeTerminalSession terminalSession, FakeSftpSession sftpSession});

Future<_UploadEnv> _pumpUploadPage(
  WidgetTester tester, {
  SshTerminalSession? session,
  SftpRepository? sftpRepository,
  TerminalUploadFilePicker? uploadFilePicker,
  Stream<void>? screenshotEvents,
  Future<Uint8List?> Function()? captureScreenshotOverride,
  Duration recentScreenshotTtl = const Duration(seconds: 30),
  GlobalKey<NavigatorState>? navigatorKey,
  bool inputLineMode = true,
}) async {
  final terminalSession = FakeTerminalSession();
  final sftpSession = _emptySftp();
  await pumpTerminalPage(
    tester,
    session: session ?? terminalSession,
    host: buildHost('h1'),
    loadTheme: false,
    inputLineMode: inputLineMode ? true : null,
    sftpRepository: sftpRepository ?? FakeSftpRepository(sftpSession),
    deps: TerminalPageDeps(
      uploadFilePicker: uploadFilePicker,
      screenshotEvents: screenshotEvents,
      captureScreenshotOverride: captureScreenshotOverride,
      recentScreenshotTtl: recentScreenshotTtl,
    ),
    connectSynchronously: true,
    settleDuration: Duration.zero,
    wrapApp: navigatorKey != null
        ? (page) => MaterialApp(navigatorKey: navigatorKey, home: page)
        : null,
  );
  return (terminalSession: terminalSession, sftpSession: sftpSession);
}

String _composeText(WidgetTester tester) =>
    tester.widget<TextField>(find.byType(TextField)).controller!.text;

Future<void> _scrollUploadKeyVisible(WidgetTester tester) => tester.scrollUntilVisible(
  find.byIcon(Icons.image_rounded),
  80,
  scrollable: find.descendant(
    of: find.byType(TerminalKeyboardBar),
    matching: find.byType(Scrollable),
  ).first,
);

Future<void> _tapUploadKeycap(WidgetTester tester) async {
  await _scrollUploadKeyVisible(tester);
  await tester.tap(find.byIcon(Icons.image_rounded));
  await pumpTransition(tester);
}

Future<void> _longPressFinder(WidgetTester tester, Finder finder) async {
  final gesture = await tester.startGesture(tester.getCenter(finder));
  await tester.pump(kLongPressTimeout + const Duration(milliseconds: 50));
  await gesture.up();
}

Future<void> _longPressUploadKeycap(WidgetTester tester) async {
  await _scrollUploadKeyVisible(tester);
  await _longPressFinder(tester, find.byIcon(Icons.image_rounded));
  await pumpTransition(tester);
}

Future<void> _emitScreenshot(WidgetTester tester, StreamController<void> events) async {
  events.add(null);
  await tester.pump();
  await tester.pump();
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  installNoopWakelock();

  final fixedNow = DateTime(2026, 7, 4, 14, 35, 2);
  late Uint8List samplePng;

  setUpAll(() async => samplePng = await _createValidPngBytes());

  group('TerminalUploadController', () {
    late FakeSftpSession session;

    TerminalUploadController buildController({
      RoomTarget? host,
      SftpRepository? repository,
      Future<SftpSession> Function()? openSftp,
      Object? writeError,
      List<SftpUploadFile>? files,
    }) {
      session = _emptySftp(writeError: writeError);
      final ctrl = TerminalUploadController(
        host: host ?? buildHost('h1'),
        repository: repository ?? FakeSftpRepository(session),
        openSftp: openSftp,
        now: () => fixedNow,
      );
      if (files != null) ctrl.prepare(files);
      return ctrl;
    }

    test('creates the dated directory chain and uploads with progress', () async {
      final controller = buildController(files: [_file('photo one.jpg', [1, 2, 3, 4])]);
      final progress = <TerminalUploadPhase>[];
      controller.addListener(() => progress.add(controller.phase));
      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.success);
      expect(session.madeDirectories, [
        '/home', '/home/u', '/home/u/.cache',
        '/home/u/.cache/tunn.sh', '/home/u/.cache/tunn.sh/uploads', _kDatedDir,
      ]);
      const path = '$_kDatedDir/photo one.jpg';
      expect(session.writtenFiles[path], [1, 2, 3, 4]);
      expect(controller.uploadedPaths, [path]);
      expect(controller.quotedPathsForInsertion, "$_kTildeDatedDir/'photo one.jpg'");
      expect(session.closeCount, 1);
    });

    test('sanitizes hostile names and resolves collisions', () async {
      final controller = buildController();
      session.tree[_kDatedDir] = [_entryNamed('photo.jpg')];
      controller.prepare([_file('../../photo.jpg', [1]), _file('photo.jpg', [2])]);
      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.success);
      expect(controller.uploadedPaths, [
        '$_kDatedDir/photo-143502.jpg',
        '$_kDatedDir/photo-143502-2.jpg',
      ]);
    });

    test('inserts a plain default batch unquoted and home-relative', () async {
      final controller = buildController(files: [_file('IMG_6340.png', [1, 2, 3])]);
      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.success);
      expect(controller.uploadedPaths, ['$_kDatedDir/IMG_6340.png']);
      expect(controller.quotedPathsForInsertion, '$_kTildeDatedDir/IMG_6340.png');
    });

    test('uploads to a custom per-host directory', () async {
      final controller = buildController(
        host: buildHost('h1').copyWith(uploadDirectory: '~/drop zone'),
        files: [_file('a.txt', [7])],
      );
      await controller.uploadAll();
      expect(controller.uploadedPaths, ['/home/u/drop zone/a.txt']);
      expect(controller.quotedPathsForInsertion, "~/'drop zone'/a.txt");
    });

    test('keeps custom upload directories outside home absolute', () async {
      final controller = buildController(
        host: buildHost('h1').copyWith(uploadDirectory: '/srv/drop zone'),
        files: [_file('a.txt', [7])],
      );
      await controller.uploadAll();
      expect(controller.uploadedPaths, ['/srv/drop zone/a.txt']);
      expect(controller.quotedPathsForInsertion, "'/srv/drop zone/a.txt'");
    });

    test('windowsShellQuotePath quotes spaces, quotes, and PowerShell metacharacters safely', () {
      expect(
        windowsShellQuotePath('/C:/Users/Alice/IMG_6340.png'),
        'C:/Users/Alice/IMG_6340.png',
      );
      expect(windowsShellQuotePath('/C:/'), 'C:/');
      expect(windowsShellQuotePath('/C:'), 'C:/');
      expect(
        windowsShellQuotePath('/C:/Users/Alice/Screenshot 2026-12-31.png'),
        "'C:/Users/Alice/Screenshot 2026-12-31.png'",
      );
      expect(
        windowsShellQuotePath("/C:/Users/Alice/it's/file.txt"),
        "'C:/Users/Alice/it''s/file.txt'",
      );
      expect(
        windowsShellQuotePath(r'/C:/Users/Alice/a,b@c%d$e`f&g;h(1){2}.txt'),
        r"'C:/Users/Alice/a,b@c%d$e`f&g;h(1){2}.txt'",
      );
    });

    test('on Windows hosts emits PowerShell-safe full Windows drive paths and never ~/ quoting', () async {
      final winSftp = FakeSftpSession(
        home: '/C:/Users/Alice',
        tree: {'/C:/Users/Alice': []},
      );
      final controller = TerminalUploadController(
        host: buildHost('win', platform: 'windows/amd64'),
        repository: FakeSftpRepository(winSftp),
        now: () => fixedNow,
      )..prepare([
          _file('Screenshot 2026-12-31.png', [1, 2]),
          _file('IMG_6340.png', [3, 4]),
          _file("it's \$1.png", [5]),
        ]);
      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.success);
      expect(winSftp.madeDirectories, isNot(contains('/C:')));
      expect(
        controller.quotedPathsForInsertion,
        "'C:/Users/Alice/.cache/tunn.sh/uploads/2026-07-04/Screenshot 2026-12-31.png' "
        'C:/Users/Alice/.cache/tunn.sh/uploads/2026-07-04/IMG_6340.png '
        "'C:/Users/Alice/.cache/tunn.sh/uploads/2026-07-04/it''s \$1.png'",
      );
      expect(controller.quotedPathsForInsertion, isNot(contains('~/')));
    });

    test(r'on Windows hosts resolves custom D:\uploads, C:/temp, ~\incoming, and drive root D:\', () async {
      for (final (custom, expectedRemote, expectedInserted) in const [
        (r'D:\uploads', '/D:/uploads/my shot.png', "'D:/uploads/my shot.png'"),
        ('C:/temp', '/C:/temp/my shot.png', "'C:/temp/my shot.png'"),
        (r'~\incoming', '/C:/Users/Alice/incoming/my shot.png', "'C:/Users/Alice/incoming/my shot.png'"),
        (r'D:\', '/D:/my shot.png', "'D:/my shot.png'"),
      ]) {
        final winSftp = FakeSftpSession(
          home: '/C:/Users/Alice',
          tree: {'/C:/Users/Alice': [], '/D:/': []},
        );
        final controller = TerminalUploadController(
          host: buildHost('win', platform: 'windows/amd64').copyWith(
            uploadDirectory: custom,
          ),
          repository: FakeSftpRepository(winSftp),
          now: () => fixedNow,
        )..prepare([_file('my shot.png', [9])]);
        await controller.uploadAll();

        expect(controller.phase, TerminalUploadPhase.success, reason: custom);
        expect(controller.uploadedPaths, [expectedRemote], reason: custom);
        expect(controller.quotedPathsForInsertion, expectedInserted, reason: custom);
      }
    });

    test('reports failure and keeps state recoverable on write errors', () async {
      final controller = buildController(
        writeError: StateError('disk full'),
        files: [_file('a.txt', [1])],
      );
      await controller.uploadAll();
      expect(controller.phase, TerminalUploadPhase.failed);
      expect(controller.error, contains('disk full'));
      expect(controller.uploadedPaths, isEmpty);
      expect(session.closeCount, 1);
    });

    test('fails cleanly when the connection cannot be opened', () async {
      final controller = buildController(
        repository: ThrowingSftpRepository(),
        files: [_file('a.txt', [1])],
      );
      await controller.uploadAll();
      expect(controller.phase, TerminalUploadPhase.failed);
      expect(controller.error, isNotNull);
    });

    test('cancelling between files stops the batch and closes the session', () async {
      final controller = buildController(files: [_file('a.txt', [1]), _file('b.txt', [2])]);
      controller.addListener(() {
        if (controller.items.first.done && controller.phase == TerminalUploadPhase.uploading) {
          unawaited(controller.cancel());
        }
      });
      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.cancelled);
      expect(controller.uploadedPaths, hasLength(1));
      expect(session.writtenFiles.keys, hasLength(1));
      expect(session.closeCount, greaterThanOrEqualTo(1));
    });

    test('cancel flips to cancelled at once while still connecting', () async {
      final connect = Completer<SftpSession>();
      final controller = buildController(
        repository: FakeSftpRepository.pending(connect.future),
        files: [_file('a.txt', [1])],
      );
      final upload = controller.uploadAll();
      expect(controller.phase, TerminalUploadPhase.connecting);

      final phases = <TerminalUploadPhase>[];
      controller.addListener(() => phases.add(controller.phase));
      unawaited(controller.cancel());
      expect(controller.phase, TerminalUploadPhase.cancelled);
      expect(phases, [TerminalUploadPhase.cancelled]);

      final lateSession = _emptySftp();
      connect.complete(lateSession);
      await upload;
      expect(controller.phase, TerminalUploadPhase.cancelled);
      expect(phases.toSet(), {TerminalUploadPhase.cancelled});
      expect(lateSession.closeCount, greaterThanOrEqualTo(1));
      expect(lateSession.writtenFiles, isEmpty);
    });

    test('cancel flips to cancelled before a stalled session close resolves', () async {
      final writeGate = Completer<void>(), closeGate = Completer<void>();
      final stalled = _StalledSftpSession(writeGate: writeGate.future, closeGate: closeGate.future);
      final controller = buildController(
        repository: FakeSftpRepository.pending(Future.value(stalled)),
        files: [_file('a.txt', [1])],
      );
      final upload = controller.uploadAll();
      await pumpEventQueue();
      expect(controller.phase, TerminalUploadPhase.uploading);

      var notified = 0;
      controller.addListener(() => notified += 1);
      final cancel = controller.cancel();

      expect(controller.phase, TerminalUploadPhase.cancelled);
      expect(notified, 1);
      await pumpEventQueue();
      expect(stalled.closeCount, 1);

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
    });

    test('zero-byte files upload successfully', () async {
      final controller = buildController(files: [_file('empty.txt', [])]);
      await controller.uploadAll();
      expect(controller.phase, TerminalUploadPhase.success);
      expect(session.writtenFiles['$_kDatedDir/empty.txt'], isEmpty);
    });

    test('prefers openSftp and never calls repository.connect when openSftp succeeds', () async {
      final reused = _emptySftp(), fallback = _emptySftp();
      final repo = FakeSftpRepository(fallback);
      var openSftpCalls = 0;
      final controller = buildController(
        repository: repo,
        openSftp: () async {
          openSftpCalls += 1;
          return reused;
        },
        files: [_file('reused.txt', [1, 2, 3])],
      );
      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.success);
      expect(openSftpCalls, 1);
      expect(repo.connectCalls, 0);
      expect(reused.writtenFiles['$_kDatedDir/reused.txt'], [1, 2, 3]);
      expect(reused.closeCount, 1);
      expect(fallback.writtenFiles, isEmpty);
    });

    Future<void> verifyOpenSftpFallback(
      String name,
      List<int> bytes,
      Future<SftpSession> Function() openSftp,
    ) async {
      final fallback = _emptySftp();
      final repo = FakeSftpRepository(fallback);
      final controller = buildController(repository: repo, openSftp: openSftp, files: [_file(name, bytes)]);
      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.success);
      expect(repo.connectCalls, 1);
      expect(fallback.writtenFiles['$_kDatedDir/$name'], bytes);
      expect(fallback.closeCount, 1);
    }

    test('falls back to repository.connect when openSftp throws synchronously', () =>
        verifyOpenSftpFallback('sync-fallback.txt', [4, 5], () => throw StateError('not connected')));

    test('falls back to repository.connect when openSftp throws asynchronously', () =>
        verifyOpenSftpFallback('async-fallback.txt', [6, 7], () => Future.error(UnsupportedError('sftp unsupported'))));

    Future<void> verifyPendingOpenSftpAbort({
      required bool disposeInsteadOfCancel,
      required bool resolveSession,
    }) async {
      final openGate = Completer<SftpSession>();
      final repo = FakeSftpRepository(_emptySftp());
      final controller = buildController(
        repository: repo,
        openSftp: () => openGate.future,
        files: [_file('a.txt', [1])],
      );
      final upload = controller.uploadAll();
      expect(controller.phase, TerminalUploadPhase.connecting);

      if (disposeInsteadOfCancel) {
        controller.dispose();
      } else {
        unawaited(controller.cancel());
        expect(controller.phase, TerminalUploadPhase.cancelled);
      }

      FakeSftpSession? lateSession;
      if (resolveSession) {
        openGate.complete(lateSession = _emptySftp());
      } else {
        openGate.completeError(StateError('channel closed'));
      }
      await upload;

      expect(controller.phase, TerminalUploadPhase.cancelled);
      if (!disposeInsteadOfCancel) expect(controller.error, isNull);
      expect(repo.connectCalls, 0);
      if (lateSession != null) {
        expect(lateSession.closeCount, 1);
        expect(lateSession.writtenFiles, isEmpty);
      }
    }

    test('does not fall back when cancelled while openSftp is pending and later resolves', () =>
        verifyPendingOpenSftpAbort(disposeInsteadOfCancel: false, resolveSession: true));

    test('does not fall back when cancelled while openSftp is pending and later rejects', () =>
        verifyPendingOpenSftpAbort(disposeInsteadOfCancel: false, resolveSession: false));

    test('dispose while openSftp is pending closes late-resolved session without writes or fallback', () =>
        verifyPendingOpenSftpAbort(disposeInsteadOfCancel: true, resolveSession: true));

    test('dispose while openSftp is pending skips fallback when openSftp rejects', () =>
        verifyPendingOpenSftpAbort(disposeInsteadOfCancel: true, resolveSession: false));

    test('does not fall back to repository.connect when post-open SFTP write or resolve fails', () async {
      final repo = FakeSftpRepository(_emptySftp());

      for (final (sftp, file, err) in [
        (_emptySftp(writeError: StateError('disk full')), _file('a.txt', [1]), 'disk full'),
        (_FailOnResolveSftpSession(), _file('b.txt', [2]), 'resolve failed'),
      ]) {
        final ctrl = buildController(repository: repo, openSftp: () async => sftp, files: [file]);
        await ctrl.uploadAll();
        expect(ctrl.phase, TerminalUploadPhase.failed);
        expect(ctrl.error, contains(err));
        expect(repo.connectCalls, 0);
        expect(sftp.closeCount, 1);
      }
    });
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

    for (final (name, text, base, extent, token, expectedText, expectedOffset) in cases) {
      test(name, () {
        final result = insertSpacedToken(
          TextEditingValue(text: text, selection: TextSelection(baseOffset: base, extentOffset: extent)),
          token,
        );
        expect(result.text, expectedText);
        if (expectedOffset != null) {
          expect(result.selection, TextSelection.collapsed(offset: expectedOffset));
        }
      });
    }
  });

  group('Terminal upload flow', () {
    Future<void> confirmMarkupUpload(WidgetTester tester, FakeSftpSession sftp, int expected) async {
      await pumpUntilFound(tester, find.byKey(_kMarkupCanvas));
      await tester.tap(find.byKey(_kMarkupConfirm));
      await pumpUntilCondition(tester, () => sftp.writtenFiles.length == expected);
      await pumpTransition(tester);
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

        await _tapUploadKeycap(tester);
        expect(pickedSources, [TerminalUploadSource.image]);

        await pumpUntilFound(tester, find.byKey(_kMarkupCanvas));
        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(env.sftpSession.writtenFiles, isEmpty);

        await tester.tap(find.byKey(_kMarkupConfirm));
        await pumpUntilCondition(tester, () => env.sftpSession.writtenFiles.isNotEmpty);
        await pumpTransition(tester);

        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(env.sftpSession.writtenFiles.keys.single, endsWith('/first shot.png'));
        expect(env.terminalSession.sent, isEmpty);
        expect(_composeText(tester), startsWith('~/.cache/tunn.sh/uploads/'));
        expect(_composeText(tester), endsWith("/'first shot.png' "));

        await tester.enterText(find.byType(TextField), 'check this');
        await tester.pump();

        await _tapUploadKeycap(tester);
        await confirmMarkupUpload(tester, env.sftpSession, 2);
        expect(
          _composeText(tester),
          matches(RegExp(r"^check this ~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/'my shot\.png' $")),
        );

        await _tapUploadKeycap(tester);
        await confirmMarkupUpload(tester, env.sftpSession, 3);
        expect(_composeText(tester), isNot(contains('  ')));
        expect(
          _composeText(tester),
          matches(RegExp(
            r"^check this ~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/'my shot\.png' "
            r'~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/second\.png $',
          )),
        );
        expect(env.terminalSession.sent, isEmpty);
        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'direct mode auto-inserts quoted path with trailing space to terminal and closes sheet',
      (tester) async {
        final env = await _pumpUploadPage(
          tester,
          inputLineMode: false,
          uploadFilePicker: (_) async => [_file('my shot.png', samplePng)],
        );
        expect(find.byType(TextField), findsNothing);

        await _tapUploadKeycap(tester);
        await confirmMarkupUpload(tester, env.sftpSession, 1);

        expect(find.byType(TerminalUploadSheet), findsNothing);
        final sent = env.terminalSession.sent.map(utf8.decode).join();
        expect(
          sent,
          matches(RegExp(r"^~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/'my shot\.png' $")),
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

        await _tapUploadKeycap(tester);
        await pumpUntilCondition(tester, () => env.sftpSession.writtenFiles.length == 3);
        await pumpTransition(tester);

        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(find.byKey(_kMarkupCanvas), findsNothing);
        expect(env.sftpSession.writtenFiles.length, 3);
        expect(
          _composeText(tester),
          matches(RegExp(
            r'^~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/shot-1\.png '
            r'~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/shot-2\.png '
            r'~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/shot-3\.png $',
          )),
        );
        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets('failed uploads keep sheet open and do not auto-insert', (tester) async {
      final env = await _pumpUploadPage(
        tester,
        sftpRepository: ThrowingSftpRepository(),
        uploadFilePicker: (_) async => [_file('a.txt', [1])],
      );
      await _tapUploadKeycap(tester);
      await pumpTransition(tester, duration: const Duration(milliseconds: 100));

      expect(find.byType(TerminalUploadSheet), findsOneWidget);
      expect(find.text('Upload failed'), findsOneWidget);
      expect(find.textContaining('Nothing was inserted'), findsOneWidget);
      expect(env.terminalSession.sent, isEmpty);
      expect(_composeText(tester), isEmpty);

      await tester.tap(find.text('Close'));
      await pumpTransition(tester);
      expect(find.byType(TerminalUploadSheet), findsNothing);
      await tester.pump(const Duration(milliseconds: 300));
    });

    testWidgets(
      'partial upload before failure stays open and lets manual Insert path route to compose box',
      (tester) async {
        final env = await _pumpUploadPage(
          tester,
          sftpRepository: FakeSftpRepository(_FailOnWriteSftpSession(failOnWrite: 2)),
          uploadFilePicker: (_) async => [_file('first.png', [1]), _file('second.png', [2])],
        );
        await tester.enterText(find.byType(TextField), 'look');
        await tester.pump();

        await _tapUploadKeycap(tester);
        await pumpTransition(tester, duration: const Duration(milliseconds: 100));

        expect(find.byType(TerminalUploadSheet), findsOneWidget);
        expect(find.text('Upload failed'), findsOneWidget);
        expect(_composeText(tester), 'look');

        await tester.tap(find.text('Insert path'));
        await pumpTransition(tester);
        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(env.terminalSession.sent, isEmpty);
        expect(
          _composeText(tester),
          matches(RegExp(r'^look ~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/first\.png $')),
        );
        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets('cancelled uploads keep sheet open and do not auto-insert', (tester) async {
      final connect = Completer<SftpSession>();
      final env = await _pumpUploadPage(
        tester,
        sftpRepository: FakeSftpRepository.pending(connect.future),
        uploadFilePicker: (_) async => [_file('a.txt', [1])],
      );
      await _tapUploadKeycap(tester);
      await tester.pump();

      expect(find.text('Connecting…'), findsOneWidget);
      await tester.tap(find.text('Cancel'));
      await tester.pump();

      expect(find.byType(TerminalUploadSheet), findsOneWidget);
      expect(find.text('Upload cancelled'), findsOneWidget);
      expect(env.terminalSession.sent, isEmpty);
      expect(_composeText(tester), isEmpty);

      connect.complete(_emptySftp());
      await tester.pump();
      await tester.tap(find.text('Close'));
      await pumpTransition(tester);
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
            return [_file('report draft.pdf', [10, 20, 30, 40])];
          },
        );

        await _longPressUploadKeycap(tester);
        await pumpUntilCondition(tester, () => env.sftpSession.writtenFiles.isNotEmpty);
        await pumpTransition(tester);

        expect(pickedSources, [TerminalUploadSource.file]);
        expect(find.byKey(_kMarkupCanvas), findsNothing);
        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(env.sftpSession.writtenFiles.keys.single, endsWith('/report draft.pdf'));
        expect(
          _composeText(tester),
          matches(RegExp(r"^~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/'report draft\.pdf' $")),
        );
        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'reuses active terminal session openSftp when connected and avoids sftpRepository.connect',
      (tester) async {
        final reusedSftp = _emptySftp(), fallbackSftp = _emptySftp();
        final fallbackRepo = FakeSftpRepository(fallbackSftp);
        final auxSession = ControllableAuxSession(sftpSession: reusedSftp);

        await _pumpUploadPage(
          tester,
          session: auxSession,
          sftpRepository: fallbackRepo,
          inputLineMode: false,
          uploadFilePicker: (_) async => [_file('reused.txt', [1, 2, 3])],
        );

        await _longPressUploadKeycap(tester);
        await pumpUntilCondition(tester, () => reusedSftp.writtenFiles.isNotEmpty);
        await pumpTransition(tester);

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
        final fallbackSftp = _emptySftp();
        final fallbackRepo = FakeSftpRepository(fallbackSftp);
        final auxSession = ControllableAuxSession();

        await _pumpUploadPage(
          tester,
          session: auxSession,
          sftpRepository: fallbackRepo,
          inputLineMode: false,
          uploadFilePicker: (_) async => [_file('fallback.txt', [4, 5])],
        );

        await _longPressUploadKeycap(tester);
        await pumpUntilCondition(tester, () => fallbackSftp.writtenFiles.isNotEmpty);
        await pumpTransition(tester);

        expect(auxSession.openSftpCalls, 1);
        expect(fallbackRepo.connectCalls, 1);
        expect(fallbackSftp.writtenFiles.keys.single, endsWith('/fallback.txt'));
        await tester.pump(const Duration(milliseconds: 300));
      },
    );
  });

  group('TerminalUploadSheet bottom safe area', () {
    testWidgets('the action row clears the home indicator', (tester) async {
      tester.view.devicePixelRatio = 1.0;
      tester.view.physicalSize = const Size(800, 600);
      tester.view.padding = const FakeViewPadding(bottom: 34);
      addTearDown(tester.view.reset);

      final controller = TerminalUploadController(
        host: buildHost('h1'),
        repository: FakeSftpRepository(_emptySftp()),
        now: () => fixedNow,
      )..prepare([_file('my shot.png', [1, 2])]);
      addTearDown(controller.dispose);

      await pumpTerminalApp(
        tester,
        Builder(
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
      );
      await tester.tap(find.text('open'));
      await pumpTransition(tester);

      expect(find.byType(TerminalUploadSheet), findsOneWidget);
      final upload = tester.getRect(find.widgetWithText(FilledButton, 'Upload'));
      final bottom = tester.view.physicalSize.height / tester.view.devicePixelRatio;
      expect(bottom - upload.bottom, greaterThanOrEqualTo(34 + 16));
    });
  });

  group('Screenshot-aware upload button in TerminalPage', () {
    Future<({_UploadEnv env, StreamController<void> events})> pumpScreenshotPage(
      WidgetTester tester, {
      TerminalUploadFilePicker? uploadFilePicker,
      Future<Uint8List?> Function()? captureScreenshotOverride,
      Duration recentScreenshotTtl = const Duration(seconds: 30),
      GlobalKey<NavigatorState>? navigatorKey,
    }) async {
      final events = StreamController<void>.broadcast();
      addTearDown(events.close);
      final env = await _pumpUploadPage(
        tester,
        navigatorKey: navigatorKey,
        screenshotEvents: events.stream,
        captureScreenshotOverride: captureScreenshotOverride ?? () async => samplePng,
        recentScreenshotTtl: recentScreenshotTtl,
        uploadFilePicker: uploadFilePicker,
      );
      await _scrollUploadKeyVisible(tester);
      return (env: env, events: events);
    }

    testWidgets(
      'screenshot event arms upload keycap, tap opens markup & uploads PNG, and TTL clears it',
      (tester) async {
        final ctx = await pumpScreenshotPage(
          tester,
          recentScreenshotTtl: const Duration(seconds: 2),
        );

        expect(find.byKey(_kScreenshotReady), findsNothing);
        expect(find.byTooltip('Upload photo · Hold for files'), findsOneWidget);

        await _emitScreenshot(tester, ctx.events);
        expect(find.byKey(_kScreenshotReady), findsOneWidget);
        expect(
          find.byTooltip('Markup & upload recent screenshot · Hold for files'),
          findsOneWidget,
        );

        // TTL expiry clears the indicator when untouched.
        await tester.pump(const Duration(seconds: 3));
        expect(find.byKey(_kScreenshotReady), findsNothing);

        // Emit again and tap to mark up & upload.
        await _emitScreenshot(tester, ctx.events);
        await tester.tap(find.byKey(_kScreenshotReady));
        await pumpUntilFound(tester, find.byKey(_kMarkupCanvas));
        expect(find.byKey(_kMarkupPickOther), findsOneWidget);

        await tester.tap(find.byKey(_kMarkupConfirm));
        await pumpUntilFound(tester, find.byType(TerminalKeyboardBar));
        await tester.pump(const Duration(milliseconds: 350));

        expect(ctx.env.sftpSession.writtenFiles.keys.single, endsWith('.png'));
        expect(find.byKey(_kScreenshotReady), findsNothing);
        expect(_composeText(tester), contains('~/.cache/tunn.sh/uploads/'));
        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'long-press on screenshot-ready upload keycap requests local file picker',
      (tester) async {
        final pickedSources = <TerminalUploadSource>[];
        final ctx = await pumpScreenshotPage(
          tester,
          uploadFilePicker: (source) async {
            pickedSources.add(source);
            return [_file('picked.png', samplePng)];
          },
        );
        await _emitScreenshot(tester, ctx.events);

        final keycap = find.byKey(_kScreenshotReady);
        expect(keycap, findsOneWidget);
        await _longPressFinder(tester, keycap);
        await pumpUntilFound(tester, find.byKey(_kMarkupCanvas));

        expect(pickedSources, [TerminalUploadSource.file]);
        expect(find.byType(TerminalUploadSheet), findsNothing);
        expect(find.byKey(_kMarkupCanvas), findsOneWidget);

        await tester.tap(find.byKey(_kMarkupCancel));
        await pumpTransition(tester);
        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'tapping markup-pick-other from screenshot-ready markup requests image picker',
      (tester) async {
        final pickedSources = <TerminalUploadSource>[];
        final ctx = await pumpScreenshotPage(
          tester,
          uploadFilePicker: (source) async {
            pickedSources.add(source);
            return [_file('other.png', samplePng)];
          },
        );
        await _emitScreenshot(tester, ctx.events);

        await tester.tap(find.byKey(_kScreenshotReady));
        await pumpUntilFound(tester, find.byKey(_kMarkupCanvas));
        expect(find.byKey(_kMarkupPickOther), findsOneWidget);

        await tester.tap(find.byKey(_kMarkupPickOther));
        await pumpUntilCondition(tester, () => pickedSources.isNotEmpty);
        expect(pickedSources, [TerminalUploadSource.image]);

        await pumpUntilCondition(
          tester,
          () => find.byType(CircularProgressIndicator).evaluate().isEmpty,
        );
        await tester.pumpAndSettle();
        expect(find.byKey(_kMarkupPickOther), findsNothing);
        expect(find.byKey(_kMarkupCanvas), findsOneWidget);

        await tester.tap(find.byKey(_kMarkupCancel));
        await pumpTransition(tester);
        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'ignores screenshot events while another route occludes TerminalPage',
      (tester) async {
        var captureCalls = 0;
        final navigatorKey = GlobalKey<NavigatorState>();
        final ctx = await pumpScreenshotPage(
          tester,
          navigatorKey: navigatorKey,
          captureScreenshotOverride: () async {
            captureCalls += 1;
            return samplePng;
          },
        );

        unawaited(
          navigatorKey.currentState!.push(
            MaterialPageRoute<void>(builder: (_) => const Scaffold(body: Text('Occluding route'))),
          ),
        );
        await pumpTransition(tester);
        expect(find.text('Occluding route'), findsOneWidget);

        await _emitScreenshot(tester, ctx.events);
        expect(captureCalls, 0);

        navigatorKey.currentState!.pop();
        await pumpTransition(tester);
        expect(find.byKey(_kScreenshotReady), findsNothing);
        await tester.pump(const Duration(milliseconds: 300));
      },
    );
  });
}
