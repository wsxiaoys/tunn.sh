import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/core/theme/theme_preferences_repository.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/sftp/domain/sftp_entry.dart';
import 'package:conduit/features/sftp/domain/sftp_repository.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:conduit/features/sftp/domain/upload_manifest.dart';
import 'package:conduit/features/terminal/domain/conversation.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_conversation_view.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_header.dart';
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

/// A trackable terminal session with Chat/Aux capabilities so upload tests can
/// verify Chat view uploads insert into the chat composer rather than the PTY.
class _ChatUploadSession extends TrackableTerminalSession
    implements SshSessionAux {
  final List<(String, String)> sentPrompts = [];
  List<ConversationMessage> messages = const [
    ConversationMessage(
      id: 'm1',
      role: ConversationRole.assistant,
      text: 'Ready.',
    ),
  ];

  @override
  Future<TermState?> fetchState() async => const TermState(
    cwd: '/repo',
    stats: NodeStats(cpu: 3, mem: 40, disk: 50),
    muxer: 'herdr',
    tabs: [
      TerminalTab(
        id: 'w1:t1',
        title: 'agents',
        active: true,
        harness: 'claude',
      ),
    ],
  );

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? harness,
  }) async => fetchState();

  @override
  Future<ConversationSnapshot?> fetchConversation({
    String? tabId,
    String? cursor,
    String? sessionId,
  }) async => ConversationSnapshot(
    available: true,
    tabId: tabId ?? '',
    harness: 'claude',
    sessionId: 'sess-1',
    model: 'claude-opus-4-6',
    status: const AgentStatus(state: AgentState.idle),
    cursor: '${messages.length}',
    reset: true,
    messages: messages,
  );

  @override
  Future<ConversationSendResult> sendConversationPrompt(
    String text, {
    String? tabId,
  }) async {
    sentPrompts.add((text, tabId ?? ''));
    messages = [
      ...messages,
      ConversationMessage(
        id: 'u${sentPrompts.length}',
        role: ConversationRole.user,
        text: text,
      ),
    ];
    return const ConversationSendResult.ok();
  }

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1);

  @override
  Future<SftpSession> openSftp() async => throw UnimplementedError();
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  WakelockPlusPlatformInterface.instance = _NoopWakelock();

  final fixedNow = DateTime(2026, 7, 4, 14, 35, 2);

  group('TerminalUploadController', () {
    late FakeSftpSession session;
    late InMemoryUploadManifest manifest;

    TerminalUploadController buildController({
      RoomTarget? host,
      Object? writeError,
    }) {
      session = FakeSftpSession(
        home: '/home/u',
        tree: {'/home/u': []},
        writeError: writeError,
      );
      manifest = InMemoryUploadManifest();
      return TerminalUploadController(
        host: host ?? buildHost('h1'),
        repository: FakeSftpRepository(session),
        manifest: manifest,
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
          '/home/u/.local',
          '/home/u/.local/share',
          '/home/u/.local/share/tunn.sh',
          '/home/u/.local/share/tunn.sh/uploads',
          '/home/u/.local/share/tunn.sh/uploads/2026-07-04',
        ]);
        const path = '/home/u/.local/share/tunn.sh/uploads/2026-07-04/photo one.jpg';
        expect(session.writtenFiles[path], [1, 2, 3, 4]);
        expect(controller.uploadedPaths, [path]);
        expect(
          controller.quotedPathsForInsertion,
          "'/home/u/.local/share/tunn.sh/uploads/2026-07-04/photo one.jpg'",
        );
        expect(manifest.entries['h1'], hasLength(1));
        expect(session.closeCount, 1);
      },
    );

    test('sanitizes hostile names and resolves collisions', () async {
      final controller = buildController();
      session.tree['/home/u/.local/share/tunn.sh/uploads/2026-07-04'] = [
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
        '/home/u/.local/share/tunn.sh/uploads/2026-07-04/photo-143502.jpg',
        '/home/u/.local/share/tunn.sh/uploads/2026-07-04/photo-143502-2.jpg',
      ]);
    });

    test('uses the node-advertised uploads root when the host carries one',
        () async {
      final controller = buildController(
        host: buildHost(
          'h2',
        ).copyWith(nodeUploadDirectory: '/srv/data/tunn.sh/uploads'),
      );
      controller.prepare([
        _file('a.png', [1]),
      ]);

      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.success);
      expect(controller.destination, '/srv/data/tunn.sh/uploads/2026-07-04');
      expect(session.madeDirectories, [
        '/srv',
        '/srv/data',
        '/srv/data/tunn.sh',
        '/srv/data/tunn.sh/uploads',
        '/srv/data/tunn.sh/uploads/2026-07-04',
      ]);
      expect(
        controller.uploadedPaths.single,
        startsWith('/srv/data/tunn.sh/uploads/2026-07-04/'),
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
        expect(manifest.entries, isEmpty);
        expect(session.closeCount, 1);
      },
    );

    test('records already-uploaded files in the manifest when a later file '
        'fails', () async {
      session = FakeSftpSession(
        home: '/home/u',
        tree: {'/home/u': []},
        failWriteAtIndex: 1,
      );
      manifest = InMemoryUploadManifest();
      final controller = TerminalUploadController(
        host: buildHost('h1'),
        repository: FakeSftpRepository(session),
        manifest: manifest,
        now: () => fixedNow,
      );
      controller.prepare([
        _file('first.txt', [1]),
        _file('second.txt', [2]),
      ]);

      await controller.uploadAll();

      expect(controller.phase, TerminalUploadPhase.failed);
      // The first file reached the server, so cleanup must know about it.
      expect(manifest.entries['h1']!.map((e) => e.path), [
        '/home/u/.local/share/tunn.sh/uploads/2026-07-04/first.txt',
      ]);
      // A failed batch never deletes anything.
      expect(session.deletedPaths, isEmpty);
    });

    test('a cancelled batch records uploads but never deletes', () async {
      final controller = buildController(
        host: buildHost('h1').copyWith(uploadCleanupDays: 7),
      );
      manifest.entries['h1'] = [
        UploadManifestEntry(
          path: '/old/expired.png',
          uploadedAt: DateTime.utc(2020),
        ),
      ];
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
      expect(session.deletedPaths, isEmpty);
      expect(
        manifest.entries['h1']!.map((e) => e.path),
        containsAll([
          '/old/expired.png',
          '/home/u/.local/share/tunn.sh/uploads/2026-07-04/a.txt',
        ]),
      );
    });

    test('fails cleanly when the connection cannot be opened', () async {
      final controller = TerminalUploadController(
        host: buildHost('h1'),
        repository: ThrowingSftpRepository(),
        manifest: InMemoryUploadManifest(),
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
          manifest: InMemoryUploadManifest(),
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
          manifest: InMemoryUploadManifest(),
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
            .writtenFiles['/home/u/.local/share/tunn.sh/uploads/2026-07-04/empty.txt'],
        isEmpty,
      );
    });

    test(
      'cleanup deletes only manifest-listed files past the cutoff',
      () async {
        final controller = buildController(
          host: buildHost('h1').copyWith(uploadCleanupDays: 7),
        );
        manifest.entries['h1'] = [
          UploadManifestEntry(
            path: '/home/u/.local/share/tunn.sh/uploads/2026-06-01/old.png',
            uploadedAt: DateTime.utc(2026, 6),
          ),
          UploadManifestEntry(
            path: '/home/u/.local/share/tunn.sh/uploads/2026-07-03/fresh.png',
            uploadedAt: DateTime.utc(2026, 7, 3),
          ),
        ];
        controller.prepare([
          _file('new.txt', [1]),
        ]);

        await controller.uploadAll();

        expect(session.deletedPaths, [
          '/home/u/.local/share/tunn.sh/uploads/2026-06-01/old.png',
        ]);
        final kept = manifest.entries['h1']!.map((e) => e.path).toList();
        expect(
          kept,
          isNot(contains('/home/u/.local/share/tunn.sh/uploads/2026-06-01/old.png')),
        );
        expect(
          kept,
          contains('/home/u/.local/share/tunn.sh/uploads/2026-07-03/fresh.png'),
        );
        expect(
          kept,
          contains('/home/u/.local/share/tunn.sh/uploads/2026-07-04/new.txt'),
        );
      },
    );

    test('never deletes when cleanup is disabled', () async {
      final controller = buildController();
      manifest.entries['h1'] = [
        UploadManifestEntry(
          path: '/somewhere/ancient.png',
          uploadedAt: DateTime.utc(2020),
        ),
      ];
      controller.prepare([
        _file('new.txt', [1]),
      ]);

      await controller.uploadAll();

      expect(session.deletedPaths, isEmpty);
      expect(
        manifest.entries['h1']!.map((e) => e.path),
        contains('/somewhere/ancient.png'),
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
            uploadManifestRepository: InMemoryUploadManifest(),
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
            uploadManifestRepository: InMemoryUploadManifest(),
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

    testWidgets(
      'Chat view upload inserts quoted path into composer and sends as chat prompt',
      (tester) async {
        final terminalSession = _ChatUploadSession();
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(terminalSession),
        );
        final themeController = ThemeController(
          InMemoryThemePreferences(
            const ThemePreferences(
              themeMode: ThemeMode.system,
              palette: AppPalette.catppuccin,
              defaultView: DefaultView.terminal,
            ),
          ),
        );
        await themeController.load();
        final sftpSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        workspace.open(buildHost('h1'));

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: FakeSftpRepository(sftpSession),
              uploadManifestRepository: InMemoryUploadManifest(),
              uploadFilePicker: () async => [
                _file('chat shot.png', [4, 2]),
              ],
            ),
          ),
        );
        // Connect and land the first state poll so the Chat toggle appears.
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));
        await tester.pump(const Duration(milliseconds: 50));

        // Open Chat view.
        await tester.tap(find.byKey(terminalChatToggleKey));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));
        await tester.pump(const Duration(milliseconds: 250));
        expect(find.byKey(terminalConversationViewKey), findsOneWidget);

        // Tap the upload button inside the Chat composer.
        await tester.tap(find.byKey(conversationUploadKey));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 350));

        expect(find.byType(TerminalUploadSheet), findsOneWidget);
        expect(find.text('chat shot.png'), findsOneWidget);

        await tester.tap(find.text('Upload'));
        await tester.pump();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 100));
        expect(find.text('Uploaded'), findsOneWidget);

        await tester.tap(find.text('Insert path'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 350));

        expect(find.byType(TerminalUploadSheet), findsNothing);
        // The quoted path is inserted into the chat composer, NOT sent to PTY.
        expect(terminalSession.sent, isEmpty);
        final fieldText = tester
            .widget<TextField>(find.byKey(conversationComposerFieldKey))
            .controller!
            .text;
        expect(fieldText, startsWith("'"));
        expect(fieldText, endsWith("/chat shot.png'"));

        // Tapping Send delivers it as a chat prompt.
        await tester.tap(find.byKey(conversationSendKey));
        await tester.pump();
        await tester.pump();
        expect(terminalSession.sentPrompts, [(fieldText, 'w1:t1')]);
        expect(terminalSession.sent, isEmpty);

        // Unmount before disposing workspace so poll timers stop cleanly.
        await tester.pumpWidget(const SizedBox());
        workspace.dispose();
        await tester.pump();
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
        manifest: InMemoryUploadManifest(),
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
