import 'dart:async';
import 'dart:io';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/sftp/data/demo_sftp_session.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';

import '../../support/test_doubles.dart';

SftpEntry _videoEntry(String path, String name, {int? size}) => SftpEntry(
  name: name,
  path: path,
  kind: SftpEntryKind.file,
  size: size,
);

Widget _fakeVideoPlayer(
  BuildContext context,
  String filePath,
  AppPalette palette,
  Brightness brightness,
) {
  return Center(
    key: const ValueKey('test-video-player'),
    child: Text('VIDEO:$filePath'),
  );
}

void main() {
  group('terminalFileKind & icons for video', () {
    test('recognizes mp4, mov, m4v, webm case-insensitively', () {
      for (final name in const [
        'clip.mp4',
        'CLIP.MP4',
        'demo.mov',
        'Demo.MoV',
        'recording.m4v',
        'RECORDING.M4V',
        'capture.webm',
        'Capture.WebM',
      ]) {
        expect(
          terminalFileKind(name),
          TerminalFileKind.video,
          reason: '$name should be recognized as video',
        );
      }

      expect(terminalFileKind('photo.png'), TerminalFileKind.image);
      expect(terminalFileKind('README.md'), TerminalFileKind.markdown);
      expect(terminalFileKind('notes.txt'), TerminalFileKind.text);
      expect(terminalFileKind('mp4'), TerminalFileKind.text);
    });

    test('terminalFloatingItemIcon returns movie_outlined for video items', () {
      final item = TerminalFloatingItem(
        id: TerminalFloatingItem.idFor('/videos/demo.mp4'),
        nodeId: 'node-1',
        path: '/videos/demo.mp4',
        title: 'demo.mp4',
        subtitle: '~/videos',
        floatedAt: DateTime.utc(2026),
      );
      expect(terminalFloatingItemIcon(item), Icons.movie_outlined);
    });
  });

  group('TerminalFileViewer video preview', () {
    testWidgets(
      'auto-downloads small video (<= 16 MB) with progress UI and plays it, cleaning up temp file on dispose',
      (tester) async {
        const path = '/home/dev/demo.mp4';
        const totalSize = 1800000; // 1.8 MB
        final chunk1Gate = Completer<void>();
        final chunk2Gate = Completer<void>();
        String? downloadedPath;

        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev': [_videoEntry(path, 'demo.mp4', size: totalSize)],
          },
          onReadToFile:
              (
                filePath,
                localPath, {
                maxBytes,
                onProgress,
                isCancelled,
              }) async {
                downloadedPath = localPath;
                final file = File(localPath);
                file.parent.createSync(recursive: true);
                file.writeAsBytesSync(Uint8List.fromList([0, 1, 2, 3]));
                onProgress?.call(1200000, totalSize);
                await chunk1Gate.future;
                if (isCancelled?.call() == true) {
                  throw const SftpDownloadCancelledException();
                }
                file.writeAsBytesSync(
                  Uint8List.fromList([0, 1, 2, 3, 4, 5, 6, 7]),
                );
                onProgress?.call(totalSize, totalSize);
                await chunk2Gate.future;
                return totalSize;
              },
        );

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalFileViewer(
                sftp: sftp,
                path: path,
                name: 'demo.mp4',
                subtitle: '~',
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                onBack: () {},
                onInsert: (_) {},
                videoPlayerBuilder: _fakeVideoPlayer,
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump();

        expect(find.text('Downloading video…'), findsOneWidget);
        expect(find.byType(LinearProgressIndicator), findsOneWidget);
        expect(find.text('1.2 MB / 1.8 MB · 67%'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('terminal-file-viewer-video-cancel')),
          findsOneWidget,
        );

        chunk1Gate.complete();
        chunk2Gate.complete();
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('test-video-player')),
          findsOneWidget,
        );
        expect(downloadedPath, isNotNull);
        expect(downloadedPath!.endsWith('.mp4'), isTrue);
        expect(File(downloadedPath!).existsSync(), isTrue);

        // Disposing without minimizing deletes the temp video file.
        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        await tester.pump();
        expect(File(downloadedPath!).existsSync(), isFalse);
      },
    );

    testWidgets(
      'gates medium video (16 MB < size <= 100 MB) behind confirmation, then downloads and plays on tap',
      (tester) async {
        const path = '/home/dev/recording.MOV';
        const mediumSize = 42500000; // ~42.5 MB
        var downloadCalls = 0;
        final downloadGate = Completer<void>();
        String? downloadedPath;

        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev': [
              _videoEntry(path, 'recording.MOV', size: mediumSize),
            ],
          },
          onReadToFile:
              (
                filePath,
                localPath, {
                maxBytes,
                onProgress,
                isCancelled,
              }) async {
                downloadCalls++;
                downloadedPath = localPath;
                final file = File(localPath);
                file.parent.createSync(recursive: true);
                file.writeAsBytesSync(Uint8List.fromList([1, 2, 3]));
                onProgress?.call(mediumSize ~/ 2, mediumSize);
                await downloadGate.future;
                onProgress?.call(mediumSize, mediumSize);
                return mediumSize;
              },
        );

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalFileViewer(
                sftp: sftp,
                path: path,
                name: 'recording.MOV',
                subtitle: '~',
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                onBack: () {},
                onInsert: (_) {},
                videoPlayerBuilder: _fakeVideoPlayer,
              ),
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(downloadCalls, 0);
        expect(find.byIcon(Icons.movie_outlined), findsOneWidget);
        expect(find.text('43 MB'), findsOneWidget);
        expect(
          find.text('Video exceeds 16 MB auto-preview limit'),
          findsOneWidget,
        );
        final downloadButton = find.byKey(
          const ValueKey('terminal-file-viewer-video-download'),
        );
        expect(downloadButton, findsOneWidget);

        await tester.tap(downloadButton);
        await tester.pump();

        expect(downloadCalls, 1);
        expect(find.text('Downloading video…'), findsOneWidget);

        downloadGate.complete();
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('test-video-player')),
          findsOneWidget,
        );
        expect(downloadedPath!.endsWith('.mov'), isTrue);

        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        expect(File(downloadedPath!).existsSync(), isFalse);
      },
    );

    testWidgets(
      'cancel during download cleans up partial file and returns to confirm state for retry',
      (tester) async {
        const path = '/home/dev/clip.m4v';
        const smallSize = 4000000; // 4 MB
        var attempt = 0;
        final firstAttemptGate = Completer<void>();
        String? firstPath;
        String? secondPath;

        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev': [_videoEntry(path, 'clip.m4v', size: smallSize)],
          },
          onReadToFile:
              (
                filePath,
                localPath, {
                maxBytes,
                onProgress,
                isCancelled,
              }) async {
                attempt++;
                final file = File(localPath);
                file.parent.createSync(recursive: true);
                file.writeAsBytesSync(Uint8List.fromList([9, 8, 7]));
                if (attempt == 1) {
                  firstPath = localPath;
                  onProgress?.call(1000000, smallSize);
                  await firstAttemptGate.future;
                  if (isCancelled?.call() == true) {
                    if (file.existsSync()) {
                      file.deleteSync();
                    }
                    throw const SftpDownloadCancelledException();
                  }
                  return smallSize;
                }
                secondPath = localPath;
                onProgress?.call(smallSize, smallSize);
                return smallSize;
              },
        );

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalFileViewer(
                sftp: sftp,
                path: path,
                name: 'clip.m4v',
                subtitle: '~',
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                onBack: () {},
                onInsert: (_) {},
                videoPlayerBuilder: _fakeVideoPlayer,
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump();

        expect(find.text('Downloading video…'), findsOneWidget);
        expect(firstPath, isNotNull);
        expect(File(firstPath!).existsSync(), isTrue);

        await tester.tap(
          find.byKey(const ValueKey('terminal-file-viewer-video-cancel')),
        );
        firstAttemptGate.complete();
        await tester.pumpAndSettle();

        expect(find.text('Download cancelled'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('terminal-file-viewer-video-download')),
          findsOneWidget,
        );
        expect(File(firstPath!).existsSync(), isFalse);

        // Retry succeeds cleanly.
        await tester.tap(
          find.byKey(const ValueKey('terminal-file-viewer-video-download')),
        );
        await tester.pumpAndSettle();

        expect(attempt, 2);
        expect(
          find.byKey(const ValueKey('test-video-player')),
          findsOneWidget,
        );
        expect(secondPath, isNotNull);
        expect(File(secondPath!).existsSync(), isTrue);

        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        expect(File(secondPath!).existsSync(), isFalse);
      },
    );

    testWidgets('refuses videos larger than 100 MB without downloading', (
      tester,
    ) async {
      const path = '/home/dev/huge.webm';
      const hugeSize = videoManualPreviewMaxBytes + 1;
      var downloadCalls = 0;

      final sftp = FakeSftpSession(
        home: '/home/dev',
        tree: {
          '/home/dev': [_videoEntry(path, 'huge.webm', size: hugeSize)],
        },
        onReadToFile:
            (filePath, localPath, {maxBytes, onProgress, isCancelled}) async {
              downloadCalls++;
              return 0;
            },
      );

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalFileViewer(
              sftp: sftp,
              path: path,
              name: 'huge.webm',
              subtitle: '~',
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              onBack: () {},
              onInsert: (_) {},
              videoPlayerBuilder: _fakeVideoPlayer,
            ),
          ),
        ),
      );
      await tester.pumpAndSettle();

      expect(downloadCalls, 0);
      expect(find.text('File too large to preview'), findsOneWidget);
    });

    testWidgets(
      'preserves cached temp file on minimize, renders video floating card, and restores without re-downloading',
      (tester) async {
        const path = '/home/dev/walkthrough.mp4';
        var downloadCalls = 0;
        TerminalFileViewerSnapshot? snapshot;

        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev': [_videoEntry(path, 'walkthrough.mp4', size: 2048)],
          },
          onReadToFile:
              (
                filePath,
                localPath, {
                maxBytes,
                onProgress,
                isCancelled,
              }) async {
                downloadCalls++;
                final file = File(localPath);
                file.parent.createSync(recursive: true);
                file.writeAsBytesSync(Uint8List.fromList([0, 0, 0, 1]));
                onProgress?.call(2048, 2048);
                return 2048;
              },
        );

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalFileViewer(
                sftp: sftp,
                path: path,
                name: 'walkthrough.mp4',
                subtitle: '~',
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                onBack: () {},
                onInsert: (_) {},
                onMinimize: (s) => snapshot = s,
                videoPlayerBuilder: _fakeVideoPlayer,
              ),
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(downloadCalls, 1);
        expect(find.byKey(const ValueKey('test-video-player')), findsOneWidget);

        // Minimize to floating window.
        await tester.tap(
          find.byKey(const ValueKey('terminal-file-viewer-minimize')),
        );
        await tester.pump();

        expect(snapshot, isNotNull);
        final cachedPath = snapshot!.cachedVideoPath;
        expect(cachedPath, isNotNull);
        expect(File(cachedPath!).existsSync(), isTrue);

        // Unmount the first viewer; because it was minimized, temp file stays.
        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        await tester.pump();
        expect(File(cachedPath).existsSync(), isTrue);

        // Verify floating dock renders a video preview card.
        final floatingItem = TerminalFloatingItem(
          id: TerminalFloatingItem.idFor(path),
          nodeId: 'node-1',
          path: path,
          title: 'walkthrough.mp4',
          subtitle: '~',
          cachedVideoPath: cachedPath,
          cachedSize: 2048,
          floatedAt: DateTime.utc(2026),
        );
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: SizedBox(
                width: 400,
                height: 600,
                child: TerminalFloatingDock(
                  items: [floatingItem],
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
        expect(find.text('VIDEO'), findsOneWidget);
        expect(find.text('walkthrough.mp4'), findsOneWidget);

        // Restore with initialVideoPath: jumps straight to playback without
        // calling readToFile again.
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalFileViewer(
                sftp: sftp,
                path: path,
                name: 'walkthrough.mp4',
                subtitle: '~',
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                onBack: () {},
                onInsert: (_) {},
                initialVideoPath: cachedPath,
                initialSize: 2048,
                videoPlayerBuilder: _fakeVideoPlayer,
              ),
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(downloadCalls, 1);
        expect(
          find.text('VIDEO:$cachedPath'),
          findsOneWidget,
        );

        // Disposing the restored viewer without minimizing cleans up the file.
        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        await tester.pump();
        expect(File(cachedPath).existsSync(), isFalse);
      },
    );
  });

  group('SftpSession.readToFile', () {
    test('DemoSftpSession.readToFile enforces maxBytes and cancellation', () async {
      final session = DemoSftpSession();
      final tempDir = await Directory.systemTemp.createTemp('sftp_read_test_');
      addTearDown(() {
        if (tempDir.existsSync()) {
          tempDir.deleteSync(recursive: true);
        }
      });

      final okPath = '${tempDir.path}/readme.txt';
      final written = await session.readToFile('/README', okPath);
      expect(written, demoReadme.length);
      expect(File(okPath).existsSync(), isTrue);

      final tooLargePath = '${tempDir.path}/too_large.txt';
      await expectLater(
        session.readToFile('/README', tooLargePath, maxBytes: 4),
        throwsA(isA<SftpFileTooLargeException>()),
      );
      expect(File(tooLargePath).existsSync(), isFalse);

      final cancelledPath = '${tempDir.path}/cancelled.txt';
      await expectLater(
        session.readToFile('/README', cancelledPath, isCancelled: () => true),
        throwsA(isA<SftpDownloadCancelledException>()),
      );
      expect(File(cancelledPath).existsSync(), isFalse);
    });
  });
}
