import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/sftp/data/demo_sftp_session.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_floating_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_video_player.dart';
import 'package:video_player_platform_interface/video_player_platform_interface.dart';

import '../../support/test_doubles.dart';

class _FakeVideoPlayerPlatform extends VideoPlayerPlatform {
  int _nextId = 1;
  final Map<int, StreamController<VideoEvent>> eventControllers = {};
  final Map<int, Duration> positions = {};
  final List<double> volumes = [];
  final List<double> playbackSpeeds = [];
  final List<Duration> seeks = [];
  final List<int> createdIds = [];
  final List<int> playedIds = [];
  final List<int> pausedIds = [];
  final List<int> disposedIds = [];

  Completer<void>? createGate;
  Completer<void>? seekGate;
  Object? createError;
  Duration initialDuration = const Duration(seconds: 20);
  Size initialSize = const Size(1280, 720);
  bool emitInitializedOnCreate = true;

  @override
  Future<void> init() async {}

  @override
  Future<int?> createWithOptions(VideoCreationOptions options) async {
    if (createGate != null) {
      await createGate!.future;
    }
    if (createError != null) {
      throw createError!;
    }
    final id = _nextId++;
    createdIds.add(id);
    final controller = StreamController<VideoEvent>();
    eventControllers[id] = controller;
    positions[id] = Duration.zero;
    if (emitInitializedOnCreate) {
      controller.add(
        VideoEvent(
          eventType: VideoEventType.initialized,
          duration: initialDuration,
          size: initialSize,
        ),
      );
    }
    return id;
  }

  @override
  Stream<VideoEvent> videoEventsFor(int playerId) {
    return eventControllers[playerId]?.stream ?? const Stream<VideoEvent>.empty();
  }

  @override
  Future<void> setLooping(int playerId, bool looping) async {}

  @override
  Future<void> play(int playerId) async {
    playedIds.add(playerId);
  }

  @override
  Future<void> pause(int playerId) async {
    pausedIds.add(playerId);
  }

  @override
  Future<void> setVolume(int playerId, double volume) async {
    volumes.add(volume);
  }

  @override
  Future<void> setPlaybackSpeed(int playerId, double speed) async {
    playbackSpeeds.add(speed);
  }

  @override
  Future<void> seekTo(int playerId, Duration position) async {
    if (seekGate != null) {
      await seekGate!.future;
    }
    positions[playerId] = position;
    seeks.add(position);
  }

  @override
  Future<Duration> getPosition(int playerId) async {
    return positions[playerId] ?? Duration.zero;
  }

  @override
  Widget buildViewWithOptions(VideoViewOptions options) {
    return ColoredBox(
      key: ValueKey('fake-video-surface-${options.playerId}'),
      color: Colors.black,
    );
  }

  @override
  Future<void> dispose(int playerId) async {
    disposedIds.add(playerId);
    final controller = eventControllers.remove(playerId);
    await controller?.close();
  }

  void emitEvent(int playerId, VideoEvent event) {
    final controller = eventControllers[playerId];
    if (controller != null && !controller.isClosed) {
      controller.add(event);
    }
  }

  void emitError(int playerId, Object error) {
    final controller = eventControllers[playerId];
    if (controller != null && !controller.isClosed) {
      controller.addError(error);
    }
  }

  Future<void> closeAll() async {
    for (final controller in eventControllers.values) {
      if (!controller.isClosed) {
        await controller.close();
      }
    }
    eventControllers.clear();
  }
}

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

        // Disposing the restored viewer (e.g. pressing Back) does NOT delete
        // the floated item's cached video file because the restored viewer
        // does not own it.
        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        await tester.pump();
        expect(File(cachedPath).existsSync(), isTrue);

        // Clean up the test temp file.
        File(cachedPath).deleteSync();
      },
    );
  });

  group('TerminalFloatingController video temp file cleanup', () {
    late Directory tempDir;

    setUp(() {
      tempDir = Directory.systemTemp.createTempSync('float_video_cleanup_');
    });

    tearDown(() {
      if (tempDir.existsSync()) {
        tempDir.deleteSync(recursive: true);
      }
    });

    File makeTempVideo(String name) {
      final file = File('${tempDir.path}/$name');
      file.writeAsBytesSync([0, 1, 2, 3]);
      return file;
    }

    TerminalFloatingItem videoItem({
      required String path,
      required String title,
      required String? videoPath,
      String nodeId = 'node-1',
    }) {
      return TerminalFloatingItem(
        id: TerminalFloatingItem.idFor(path),
        nodeId: nodeId,
        path: path,
        title: title,
        subtitle: '~',
        cachedVideoPath: videoPath,
        floatedAt: DateTime.utc(2026),
      );
    }

    test('removeItem deletes evicted cachedVideoPath', () {
      final ctrl = TerminalFloatingController();
      addTearDown(ctrl.dispose);

      final file = makeTempVideo('a.mp4');
      final item = videoItem(
        path: '/a.mp4',
        title: 'a.mp4',
        videoPath: file.path,
      );
      ctrl.floatItem(item);
      expect(file.existsSync(), isTrue);

      ctrl.removeItem('node-1', item.id);
      expect(file.existsSync(), isFalse);
    });

    test('clearNode deletes all cachedVideoPath files for that node', () {
      final ctrl = TerminalFloatingController();
      addTearDown(ctrl.dispose);

      final f1 = makeTempVideo('n1.mp4');
      final f2 = makeTempVideo('n2.mp4');
      ctrl.floatItem(
        videoItem(path: '/n1.mp4', title: 'n1.mp4', videoPath: f1.path),
      );
      ctrl.floatItem(
        videoItem(
          path: '/n2.mp4',
          title: 'n2.mp4',
          videoPath: f2.path,
          nodeId: 'node-2',
        ),
      );

      ctrl.clearNode('node-1');
      expect(f1.existsSync(), isFalse);
      expect(f2.existsSync(), isTrue);
    });

    test('maxItemsPerNode eviction deletes the oldest video temp file', () {
      final ctrl = TerminalFloatingController();
      addTearDown(ctrl.dispose);

      final oldest = makeTempVideo('oldest.mp4');
      ctrl.floatItem(
        videoItem(
          path: '/oldest.mp4',
          title: 'oldest.mp4',
          videoPath: oldest.path,
        ),
      );
      for (var i = 0; i < TerminalFloatingController.maxItemsPerNode; i++) {
        ctrl.floatItem(
          videoItem(
            path: '/other_$i.txt',
            title: 'other_$i.txt',
            videoPath: null,
          ),
        );
      }

      expect(oldest.existsSync(), isFalse);
    });

    test(
      'floatItem replacement deletes old video file when path changes, but preserves it when unchanged',
      () {
        final ctrl = TerminalFloatingController();
        addTearDown(ctrl.dispose);

        final v1 = makeTempVideo('v1.mp4');
        final v2 = makeTempVideo('v2.mp4');

        ctrl.floatItem(
          videoItem(path: '/clip.mp4', title: 'clip.mp4', videoPath: v1.path),
        );
        // Re-floating with the exact same cachedVideoPath preserves v1.
        ctrl.floatItem(
          videoItem(path: '/clip.mp4', title: 'clip.mp4', videoPath: v1.path),
        );
        expect(v1.existsSync(), isTrue);

        // Replacing with a new cachedVideoPath deletes v1 and keeps v2.
        ctrl.floatItem(
          videoItem(path: '/clip.mp4', title: 'clip.mp4', videoPath: v2.path),
        );
        expect(v1.existsSync(), isFalse);
        expect(v2.existsSync(), isTrue);
      },
    );
  });

  group('TerminalVideoPlayer', () {
    late VideoPlayerPlatform originalPlatform;
    late _FakeVideoPlayerPlatform fakePlatform;

    setUp(() {
      originalPlatform = VideoPlayerPlatform.instance;
      fakePlatform = _FakeVideoPlayerPlatform();
      VideoPlayerPlatform.instance = fakePlatform;
    });

    tearDown(() async {
      await fakePlatform.closeAll();
      VideoPlayerPlatform.instance = originalPlatform;
    });

    Widget buildPlayer({String filePath = '/tmp/sample.mp4', String? title}) {
      return MaterialApp(
        home: Scaffold(
          body: TerminalVideoPlayer(
            filePath: filePath,
            title: title,
            palette: AppPalette.catppuccin,
            brightness: Brightness.dark,
          ),
        ),
      );
    }

    testWidgets(
      'shows Preparing video… while initialize is pending and transitions to playback controls',
      (tester) async {
        final gate = Completer<void>();
        fakePlatform.createGate = gate;
        fakePlatform.initialDuration = const Duration(seconds: 20);

        await tester.pumpWidget(buildPlayer());
        await tester.pump();

        expect(find.text('Preparing video…'), findsOneWidget);

        gate.complete();
        await tester.pump();
        await tester.pump();

        expect(find.text('Preparing video…'), findsNothing);
        expect(find.text('0:00 / 0:20'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('terminal-video-player-play-pause')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('terminal-video-player-scrubber')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('terminal-video-player-mute')),
          findsOneWidget,
        );
      },
    );

    testWidgets('supports play, pause, and replay transitions', (tester) async {
      fakePlatform.initialDuration = const Duration(seconds: 20);
      await tester.pumpWidget(buildPlayer());
      await tester.pump();
      await tester.pump();

      final playPauseFinder = find.byKey(
        const ValueKey('terminal-video-player-play-pause'),
      );

      // Play
      await tester.tap(playPauseFinder);
      await tester.pump();
      expect(fakePlatform.playedIds, [1]);
      expect(find.byIcon(Icons.pause_rounded), findsOneWidget);

      // Pause
      final pausedBefore = fakePlatform.pausedIds.length;
      await tester.tap(playPauseFinder);
      await tester.pump();
      expect(fakePlatform.pausedIds.length, pausedBefore + 1);
      expect(find.byIcon(Icons.play_arrow_rounded), findsWidgets);

      // Simulate reaching end of video -> shows replay icon and seeks to 0 on tap.
      fakePlatform.positions[1] = const Duration(seconds: 20);
      fakePlatform.emitEvent(
        1,
        VideoEvent(eventType: VideoEventType.completed),
      );
      await tester.pump();
      expect(find.byIcon(Icons.replay_rounded), findsWidgets);

      await tester.tap(playPauseFinder);
      await tester.pump();
      expect(fakePlatform.seeks, contains(Duration.zero));
      expect(fakePlatform.playedIds.length, 2);
    });

    testWidgets('toggles mute and unmute volume', (tester) async {
      await tester.pumpWidget(buildPlayer());
      await tester.pump();
      await tester.pump();

      final muteFinder = find.byKey(
        const ValueKey('terminal-video-player-mute'),
      );
      expect(find.byIcon(Icons.volume_up_rounded), findsOneWidget);

      await tester.tap(muteFinder);
      await tester.pump();
      expect(fakePlatform.volumes, contains(0.0));
      expect(find.byIcon(Icons.volume_off_rounded), findsOneWidget);

      await tester.tap(muteFinder);
      await tester.pump();
      expect(fakePlatform.volumes.last, 1.0);
      expect(find.byIcon(Icons.volume_up_rounded), findsOneWidget);
    });

    testWidgets(
      'formats h:mm:ss durations and scrubs interactively via Slider',
      (tester) async {
        fakePlatform.initialDuration = const Duration(hours: 2);
        await tester.pumpWidget(buildPlayer());
        await tester.pump();
        await tester.pump();

        expect(find.text('0:00 / 2:00:00'), findsOneWidget);

        final seekGate = Completer<void>();
        fakePlatform.seekGate = seekGate;

        final sliderFinder = find.byKey(
          const ValueKey('terminal-video-player-scrubber'),
        );
        final slider = tester.widget<Slider>(sliderFinder);
        expect(slider.onChanged, isNotNull);

        // Drag slider to middle (~1:00:00).
        await tester.drag(sliderFinder, const Offset(100, 0));
        await tester.pump();

        seekGate.complete();
        await tester.pump();
        expect(fakePlatform.seeks, isNotEmpty);
      },
    );

    testWidgets('disables Slider when duration is zero', (tester) async {
      fakePlatform.initialDuration = Duration.zero;
      await tester.pumpWidget(buildPlayer());
      await tester.pump();
      await tester.pump();

      final slider = tester.widget<Slider>(
        find.byKey(const ValueKey('terminal-video-player-scrubber')),
      );
      expect(slider.onChanged, isNull);
      expect(slider.onChangeStart, isNull);
      expect(slider.onChangeEnd, isNull);
    });

    testWidgets('shows Could not play this video on init error', (
      tester,
    ) async {
      fakePlatform.createError = StateError('unsupported codec');
      await tester.pumpWidget(buildPlayer());
      await tester.pump();
      await tester.pump();

      expect(find.text('Could not play this video'), findsOneWidget);
      expect(find.byIcon(Icons.videocam_off_outlined), findsOneWidget);
    });

    testWidgets('shows Could not play this video on runtime error event', (
      tester,
    ) async {
      await tester.pumpWidget(buildPlayer());
      await tester.pump();
      await tester.pump();

      fakePlatform.emitError(
        1,
        PlatformException(code: 'VIDEO_ERROR', message: 'decoder failed'),
      );
      await tester.pump();
      await tester.pump();

      expect(find.text('Could not play this video'), findsOneWidget);
    });

    testWidgets(
      'disposes cleanly while initialize is still in flight without throwing',
      (tester) async {
        final gate = Completer<void>();
        fakePlatform.createGate = gate;

        await tester.pumpWidget(buildPlayer());
        await tester.pump();
        expect(find.text('Preparing video…'), findsOneWidget);

        // Unmount before create completes.
        await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
        await tester.pump();

        gate.complete();
        await tester.pump();
        await tester.pump();

        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'changes playback speed via speed menu and calls setPlaybackSpeed',
      (tester) async {
        await tester.pumpWidget(buildPlayer());
        await tester.pump();
        await tester.pump();

        // Start playing so VideoPlayerController forwards setPlaybackSpeed
        // immediately to the platform (when paused, video_player defers it
        // until play()).
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-play-pause')),
        );
        await tester.pump();

        final speedButton = find.byKey(
          const ValueKey('terminal-video-player-speed'),
        );
        expect(speedButton, findsOneWidget);
        expect(find.text('1×'), findsOneWidget);

        // Select 1.5×
        await tester.tap(speedButton);
        await tester.pumpAndSettle();
        await tester.tap(find.text('1.5×').last);
        await tester.pumpAndSettle();
        expect(fakePlatform.playbackSpeeds.last, 1.5);
        expect(find.text('1.5×'), findsOneWidget);

        // Select 2×
        await tester.tap(speedButton);
        await tester.pumpAndSettle();
        await tester.tap(find.text('2×').last);
        await tester.pumpAndSettle();
        expect(fakePlatform.playbackSpeeds.last, 2.0);
        expect(find.text('2×'), findsOneWidget);

        // Select 0.5×
        await tester.tap(speedButton);
        await tester.pumpAndSettle();
        await tester.tap(find.text('0.5×').last);
        await tester.pumpAndSettle();
        expect(fakePlatform.playbackSpeeds.last, 0.5);
        expect(find.text('0.5×'), findsOneWidget);
      },
    );

    testWidgets(
      'opens fullscreen sharing controller, supports ±10s clamped skip, syncs speed & mute, and exits cleanly',
      (tester) async {
        fakePlatform.initialDuration = const Duration(seconds: 25);
        await tester.pumpWidget(buildPlayer(title: 'demo.mp4'));
        await tester.pump();
        await tester.pump();

        expect(fakePlatform.createdIds, [1]);

        // Start playing so VideoPlayerController forwards setPlaybackSpeed
        // immediately to the platform.
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-play-pause')),
        );
        await tester.pump();

        // Enter fullscreen.
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-fullscreen')),
        );
        await tester.pumpAndSettle();

        // Still only 1 controller created (shared seamlessly).
        expect(fakePlatform.createdIds, [1]);
        expect(find.text('demo.mp4'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('terminal-video-player-fullscreen-exit')),
          findsOneWidget,
        );

        // Skip back from 0s clamps to 0s.
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-skip-back')),
        );
        await tester.pump();
        expect(fakePlatform.seeks.last, Duration.zero);

        // Skip forward +10s from 0s -> 10s, then +10s -> 20s, then +10s -> clamps to 25s.
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-skip-forward')),
        );
        await tester.pump();
        expect(fakePlatform.seeks.last, const Duration(seconds: 10));

        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-skip-forward')),
        );
        await tester.pump();
        expect(fakePlatform.seeks.last, const Duration(seconds: 20));

        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-skip-forward')),
        );
        await tester.pump();
        expect(fakePlatform.seeks.last, const Duration(seconds: 25));

        // Change speed to 1.5× and mute in fullscreen.
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-fullscreen-speed')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('1.5×').last);
        await tester.pumpAndSettle();
        expect(fakePlatform.playbackSpeeds.last, 1.5);

        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-fullscreen-mute')),
        );
        await tester.pump();
        expect(fakePlatform.volumes.last, 0.0);

        // Exit fullscreen -> inline player reflects synced speed & mute.
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-fullscreen-exit')),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('terminal-video-player-surface')),
          findsOneWidget,
        );
        expect(find.text('1.5×'), findsOneWidget);
        expect(find.byIcon(Icons.volume_off_rounded), findsOneWidget);
      },
    );

    testWidgets(
      'renders inline transport bar cleanly at 320px width with zero overflow',
      (tester) async {
        fakePlatform.initialDuration = const Duration(
          hours: 1,
          minutes: 23,
          seconds: 45,
        );
        await tester.pumpWidget(
          const MaterialApp(
            home: Scaffold(
              body: SizedBox(
                width: 320,
                height: 480,
                child: TerminalVideoPlayer(
                  filePath: '/tmp/narrow.mp4',
                  title: 'narrow.mp4',
                  palette: AppPalette.catppuccin,
                  brightness: Brightness.dark,
                ),
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump();

        expect(find.text('0:00 / 1:23:45'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('terminal-video-player-speed')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('terminal-video-player-mute')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('terminal-video-player-fullscreen')),
          findsOneWidget,
        );
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'unmounting inline player while fullscreen is open defers disposal until fullscreen finishes popping',
      (tester) async {
        final showInline = ValueNotifier<bool>(true);
        addTearDown(showInline.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: ValueListenableBuilder<bool>(
                valueListenable: showInline,
                builder: (_, visible, _) => visible
                    ? const TerminalVideoPlayer(
                        filePath: '/tmp/a.mp4',
                        title: 'a.mp4',
                        palette: AppPalette.catppuccin,
                        brightness: Brightness.dark,
                      )
                    : const SizedBox.shrink(),
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump();

        // Start playing and open fullscreen.
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-play-pause')),
        );
        await tester.pump();
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-fullscreen')),
        );
        await tester.pumpAndSettle();

        // Unmount the inline player underneath while fullscreen is open.
        showInline.value = false;
        await tester.pump();
        expect(fakePlatform.disposedIds, isEmpty);

        // Mute & speed still control the fullscreen controller directly.
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-fullscreen-mute')),
        );
        await tester.pump();
        expect(fakePlatform.volumes.last, 0.0);

        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-fullscreen-speed')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('2×').last);
        await tester.pumpAndSettle();
        expect(fakePlatform.playbackSpeeds.last, 2.0);

        // Pop fullscreen and settle the transition: no exceptions, controller
        // is disposed once fullscreen finishes unmounting.
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-fullscreen-exit')),
        );
        await tester.pumpAndSettle();
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));

        expect(tester.takeException(), isNull);
        expect(fakePlatform.disposedIds, contains(1));
      },
    );

    testWidgets(
      'switching filePath A -> B -> C while fullscreen is open for A disposes B immediately and A after fullscreen pops',
      (tester) async {
        final filePath = ValueNotifier<String>('/tmp/a.mp4');
        addTearDown(filePath.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: ValueListenableBuilder<String>(
                valueListenable: filePath,
                builder: (_, path, _) => TerminalVideoPlayer(
                  filePath: path,
                  title: path.split('/').last,
                  palette: AppPalette.catppuccin,
                  brightness: Brightness.dark,
                ),
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump();
        expect(fakePlatform.createdIds, [1]);

        // Open fullscreen for A (id 1).
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-fullscreen')),
        );
        await tester.pumpAndSettle();

        // Switch inline filePath A -> B -> C while fullscreen is open.
        filePath.value = '/tmp/b.mp4';
        await tester.pump();
        await tester.pump();
        expect(fakePlatform.createdIds, [1, 2]);
        expect(fakePlatform.disposedIds, isEmpty);

        filePath.value = '/tmp/c.mp4';
        await tester.pump();
        await tester.pump();
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));
        expect(fakePlatform.createdIds, [1, 2, 3]);
        // B (id 2) is disposed immediately; A (id 1) stays alive for fullscreen.
        expect(fakePlatform.disposedIds, [2]);

        // Pop fullscreen for A and settle -> A (id 1) is now disposed, C (id 3)
        // remains active.
        await tester.tap(
          find.byKey(const ValueKey('terminal-video-player-fullscreen-exit')),
        );
        await tester.pumpAndSettle();
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));

        expect(tester.takeException(), isNull);
        expect(fakePlatform.disposedIds, containsAll([1, 2]));
        expect(fakePlatform.disposedIds, isNot(contains(3)));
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
