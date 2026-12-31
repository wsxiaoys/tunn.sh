import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/demo_mode.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/sftp/data/demo_sftp_session.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_floating_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_video_player.dart';
import 'package:video_player_platform_interface/video_player_platform_interface.dart';

import '../../support/sftp_doubles.dart';
import '../../support/terminal_test_harness.dart';

class _FakeVideoPlayerPlatform extends VideoPlayerPlatform {
  int _nextId = 1;
  final eventControllers = <int, StreamController<VideoEvent>>{};
  final positions = <int, Duration>{};
  final volumes = <double>[], playbackSpeeds = <double>[];
  final seeks = <Duration>[];
  final createdIds = <int>[], playedIds = <int>[], pausedIds = <int>[], disposedIds = <int>[];

  Completer<void>? createGate, seekGate;
  Object? createError;
  Duration initialDuration = const Duration(seconds: 20);
  Size initialSize = const Size(1280, 720);

  @override
  Future<void> init() async {}

  @override
  Future<int?> createWithOptions(VideoCreationOptions options) async {
    if (createGate != null) await createGate!.future;
    if (createError != null) throw createError!;
    final id = _nextId++;
    createdIds.add(id);
    positions[id] = Duration.zero;
    (eventControllers[id] = StreamController<VideoEvent>()).add(
      VideoEvent(eventType: VideoEventType.initialized, duration: initialDuration, size: initialSize),
    );
    return id;
  }

  @override
  Stream<VideoEvent> videoEventsFor(int id) => eventControllers[id]?.stream ?? const Stream.empty();
  @override
  Future<void> setLooping(int id, bool looping) async {}
  @override
  Future<void> play(int id) async => playedIds.add(id);
  @override
  Future<void> pause(int id) async => pausedIds.add(id);
  @override
  Future<void> setVolume(int id, double volume) async => volumes.add(volume);
  @override
  Future<void> setPlaybackSpeed(int id, double speed) async => playbackSpeeds.add(speed);

  @override
  Future<void> seekTo(int id, Duration position) async {
    if (seekGate != null) await seekGate!.future;
    positions[id] = position;
    seeks.add(position);
  }

  @override
  Future<Duration> getPosition(int id) async => positions[id] ?? Duration.zero;
  @override
  Widget buildViewWithOptions(VideoViewOptions o) =>
      ColoredBox(key: ValueKey('fake-video-surface-${o.playerId}'), color: Colors.black);

  @override
  Future<void> dispose(int id) async {
    disposedIds.add(id);
    await eventControllers.remove(id)?.close();
  }

  void emitEvent(int id, VideoEvent e) {
    if (eventControllers[id]?.isClosed == false) eventControllers[id]!.add(e);
  }

  void emitError(int id, Object e) {
    if (eventControllers[id]?.isClosed == false) eventControllers[id]!.addError(e);
  }

  Future<void> closeAll() async {
    for (final c in eventControllers.values) {
      if (!c.isClosed) await c.close();
    }
    eventControllers.clear();
  }
}

Widget _fakeVideoPlayer(BuildContext _, String filePath, AppPalette _, Brightness _) =>
    Center(key: const ValueKey('test-video-player'), child: Text('VIDEO:$filePath'));

void _writeDummy(File file, [List<int> bytes = const [0, 1, 2, 3]]) {
  file.parent.createSync(recursive: true);
  file.writeAsBytesSync(Uint8List.fromList(bytes));
}

FakeSftpSession _videoSftp(
  String name,
  int size, {
  Future<int> Function(File file, String localPath, void Function(int, int)? onProgress, Future<void>? cancel)?
  onDownload,
}) {
  final path = '/home/dev/$name';
  return FakeSftpSession(
    home: '/home/dev',
    tree: {'/home/dev': [sftpFile(path, name, size: size)]},
    onReadToFile: (_, localPath, {maxBytes, onProgress, cancel}) async {
      final file = File(localPath);
      if (onDownload != null) return onDownload(file, localPath, onProgress, cancel);
      _writeDummy(file, [0, 0, 0, 1]);
      onProgress?.call(size, size);
      return size;
    },
  );
}

TerminalFloatingItem _floatingVideoItem(
  String path, String? videoPath, {String nodeId = 'node-1', String subtitle = '~', int cachedSize = 0}
) => TerminalFloatingItem(
  id: TerminalFloatingItem.idFor(path), nodeId: nodeId, path: path,
  title: path.split('/').last, subtitle: subtitle,
  cachedVideoPath: videoPath, cachedSize: cachedSize, floatedAt: DateTime.utc(2026),
);

Finder _vKey(String suffix) => find.byKey(ValueKey('terminal-video-player-$suffix'));

Future<void> _unmount(WidgetTester tester) =>
    pumpTerminalApp(tester, const SizedBox.shrink(), scaffold: false);

void main() {
  group('terminalFileKind & icons for video', () {
    test('recognizes mp4, mov, m4v, webm case-insensitively', () {
      for (final name in const [
        'clip.mp4', 'CLIP.MP4', 'demo.mov', 'Demo.MoV',
        'recording.m4v', 'RECORDING.M4V', 'capture.webm', 'Capture.WebM',
      ]) {
        expect(terminalFileKind(name), TerminalFileKind.video, reason: name);
      }
      expect(terminalFileKind('photo.png'), TerminalFileKind.image);
      expect(terminalFileKind('README.md'), TerminalFileKind.markdown);
      expect(terminalFileKind('notes.txt'), TerminalFileKind.text);
      expect(terminalFileKind('mp4'), TerminalFileKind.text);
    });

    test('terminalFloatingItemIcon returns movie_outlined for video items', () {
      expect(
        terminalFloatingItemIcon(_floatingVideoItem('/videos/demo.mp4', null, subtitle: '~/videos')),
        Icons.movie_outlined,
      );
    });
  });

  group('TerminalFileViewer video preview', () {
    const kVideoCancel = ValueKey('terminal-file-viewer-video-cancel');
    const kVideoDownload = ValueKey('terminal-file-viewer-video-download');
    const kTestPlayer = ValueKey('test-video-player');

    Future<void> pumpVideoViewer(
      WidgetTester tester, {
      required SftpSession sftp,
      required String name,
      ValueChanged<TerminalFileViewerSnapshot>? onMinimize,
      String? initialVideoPath,
      int initialSize = 0,
      bool transition = false,
    }) async {
      await pumpTerminalApp(
        tester,
        TerminalFileViewer(
          sftp: sftp,
          file: TerminalFileViewerTarget(path: '/home/dev/$name', name: name, subtitle: '~'),
          palette: AppPalette.catppuccin, brightness: Brightness.dark,
          actions: TerminalFileViewerActions(onBack: () {}, onInsert: (_) {}, onMinimize: onMinimize, videoPlayerBuilder: _fakeVideoPlayer),
          initialSnapshot: initialVideoPath == null && initialSize == 0
              ? null
              : TerminalFileViewerSnapshot(cachedVideoPath: initialVideoPath, cachedSize: initialSize),
        ),
      );
      if (transition) {
        await pumpTransition(tester);
      } else {
        await tester.pump();
        await tester.pump();
      }
    }

    testWidgets(
      'auto-downloads small video (<= 16 MB) with progress UI and plays it, cleaning up temp file on dispose',
      (tester) async {
        const totalSize = 1800000;
        final chunk1Gate = Completer<void>(), chunk2Gate = Completer<void>();
        String? downloadedPath;

        final sftp = _videoSftp(
          'demo.mp4',
          totalSize,
          onDownload: (file, localPath, onProgress, cancel) async {
            var cancelled = false;
            unawaited(cancel?.whenComplete(() => cancelled = true));
            downloadedPath = localPath;
            _writeDummy(file);
            onProgress?.call(1200000, totalSize);
            await chunk1Gate.future;
            if (cancelled) throw const SftpDownloadCancelledException();
            _writeDummy(file, [0, 1, 2, 3, 4, 5, 6, 7]);
            onProgress?.call(totalSize, totalSize);
            await chunk2Gate.future;
            return totalSize;
          },
        );

        await pumpVideoViewer(tester, sftp: sftp, name: 'demo.mp4');
        expect(find.text('Downloading video…'), findsOneWidget);
        expect(find.byType(LinearProgressIndicator), findsOneWidget);
        expect(find.text('1.2 MB / 1.8 MB · 67%'), findsOneWidget);
        expect(find.byKey(kVideoCancel), findsOneWidget);

        chunk1Gate.complete();
        chunk2Gate.complete();
        await pumpTransition(tester);
        expect(find.byKey(kTestPlayer), findsOneWidget);
        expect(downloadedPath, endsWith('.mp4'));
        expect(File(downloadedPath!).existsSync(), isTrue);

        await _unmount(tester);
        expect(File(downloadedPath!).existsSync(), isFalse);
      },
    );

    testWidgets(
      'gates medium video (16 MB < size <= 100 MB) behind confirmation, then downloads and plays on tap',
      (tester) async {
        const mediumSize = 42500000;
        var downloadCalls = 0;
        final downloadGate = Completer<void>();
        String? downloadedPath;

        final sftp = _videoSftp(
          'recording.MOV',
          mediumSize,
          onDownload: (file, localPath, onProgress, _) async {
            downloadCalls++;
            downloadedPath = localPath;
            _writeDummy(file, [1, 2, 3]);
            onProgress?.call(mediumSize ~/ 2, mediumSize);
            await downloadGate.future;
            onProgress?.call(mediumSize, mediumSize);
            return mediumSize;
          },
        );

        await pumpVideoViewer(tester, sftp: sftp, name: 'recording.MOV', transition: true);
        expect(downloadCalls, 0);
        expect(find.byIcon(Icons.movie_outlined), findsOneWidget);
        expect(find.text('43 MB'), findsOneWidget);
        expect(find.text('Video exceeds 16 MB auto-preview limit'), findsOneWidget);

        await tester.tap(find.byKey(kVideoDownload));
        await tester.pump();
        expect(downloadCalls, 1);
        expect(find.text('Downloading video…'), findsOneWidget);

        downloadGate.complete();
        await pumpTransition(tester);
        expect(find.byKey(kTestPlayer), findsOneWidget);
        expect(downloadedPath, endsWith('.mov'));

        await _unmount(tester);
        expect(File(downloadedPath!).existsSync(), isFalse);
      },
    );

    testWidgets(
      'cancel during download cleans up partial file and returns to confirm state for retry',
      (tester) async {
        const smallSize = 4000000;
        var attempt = 0;
        final firstAttemptGate = Completer<void>();
        String? firstPath, secondPath;

        final sftp = _videoSftp(
          'clip.m4v',
          smallSize,
          onDownload: (file, localPath, onProgress, cancel) async {
            var cancelled = false;
            unawaited(cancel?.whenComplete(() => cancelled = true));
            attempt++;
            _writeDummy(file, [9, 8, 7]);
            if (attempt == 1) {
              firstPath = localPath;
              onProgress?.call(1000000, smallSize);
              await firstAttemptGate.future;
              if (cancelled) {
                if (file.existsSync()) file.deleteSync();
                throw const SftpDownloadCancelledException();
              }
              return smallSize;
            }
            secondPath = localPath;
            onProgress?.call(smallSize, smallSize);
            return smallSize;
          },
        );

        await pumpVideoViewer(tester, sftp: sftp, name: 'clip.m4v');
        expect(find.text('Downloading video…'), findsOneWidget);
        expect(File(firstPath!).existsSync(), isTrue);

        await tester.tap(find.byKey(kVideoCancel));
        firstAttemptGate.complete();
        await pumpTransition(tester);
        expect(find.text('Download cancelled'), findsOneWidget);
        expect(find.byKey(kVideoDownload), findsOneWidget);
        expect(File(firstPath!).existsSync(), isFalse);

        await tester.tap(find.byKey(kVideoDownload));
        await pumpTransition(tester);
        expect(attempt, 2);
        expect(find.byKey(kTestPlayer), findsOneWidget);
        expect(File(secondPath!).existsSync(), isTrue);

        await _unmount(tester);
        expect(File(secondPath!).existsSync(), isFalse);
      },
    );

    testWidgets('refuses videos larger than 100 MB without downloading', (tester) async {
      var downloadCalls = 0;
      final sftp = _videoSftp(
        'huge.webm',
        videoManualPreviewMaxBytes + 1,
        onDownload: (_, _, _, _) async => ++downloadCalls * 0,
      );
      await pumpVideoViewer(tester, sftp: sftp, name: 'huge.webm', transition: true);
      expect(downloadCalls, 0);
      expect(find.text('File too large to preview'), findsOneWidget);
    });

    testWidgets(
      'preserves cached temp file on minimize, renders video floating card, and restores without re-downloading',
      (tester) async {
        const path = '/home/dev/walkthrough.mp4';
        var downloadCalls = 0;
        TerminalFileViewerSnapshot? snapshot;

        final sftp = _videoSftp(
          'walkthrough.mp4',
          2048,
          onDownload: (file, _, onProgress, _) async {
            downloadCalls++;
            _writeDummy(file, [0, 0, 0, 1]);
            onProgress?.call(2048, 2048);
            return 2048;
          },
        );

        await pumpVideoViewer(tester, sftp: sftp, name: 'walkthrough.mp4', onMinimize: (s) => snapshot = s, transition: true);
        expect(downloadCalls, 1);
        expect(find.byKey(kTestPlayer), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('terminal-file-viewer-minimize')));
        await tester.pump();
        final cachedPath = snapshot!.cachedVideoPath!;
        expect(File(cachedPath).existsSync(), isTrue);

        await _unmount(tester);
        expect(File(cachedPath).existsSync(), isTrue);

        await pumpTerminalApp(
          tester,
          TerminalFloatingDock(
            items: [_floatingVideoItem(path, cachedPath, cachedSize: 2048)],
            edge: TerminalFloatingDockEdge.right, verticalFraction: 0.4, tucked: false,
            avoidBottomRightButton: false, palette: AppPalette.catppuccin, brightness: Brightness.dark,
            onDockPositionChanged: (_, _) {}, onTuckedChanged: (_) {}, onRestoreItem: (_) {},
            onOpenSwitcher: () {}, onDismissItem: (_) {}, onDismissAll: () {},
          ),
          boxSize: const Size(400, 600),
        );
        expect(find.text('VIDEO'), findsOneWidget);
        expect(find.text('walkthrough.mp4'), findsOneWidget);

        await pumpVideoViewer(tester, sftp: sftp, name: 'walkthrough.mp4', initialVideoPath: cachedPath, initialSize: 2048, transition: true);
        expect(downloadCalls, 1);
        expect(find.text('VIDEO:$cachedPath'), findsOneWidget);

        await _unmount(tester);
        expect(File(cachedPath).existsSync(), isTrue);
        File(cachedPath).deleteSync();
      },
    );
  });

  group('TerminalFloatingController video temp file cleanup', () {
    late Directory tempDir;
    setUp(() => tempDir = Directory.systemTemp.createTempSync('float_video_cleanup_'));
    tearDown(() {
      if (tempDir.existsSync()) tempDir.deleteSync(recursive: true);
    });

    File makeTempVideo(String name) => File('${tempDir.path}/$name')..writeAsBytesSync([0, 1, 2, 3]);
    TerminalFloatingController newCtrl() {
      final ctrl = TerminalFloatingController();
      addTearDown(ctrl.dispose);
      return ctrl;
    }

    test('removeItem deletes evicted cachedVideoPath', () {
      final ctrl = newCtrl();
      final file = makeTempVideo('a.mp4');
      final item = _floatingVideoItem('/a.mp4', file.path);
      ctrl.floatItem(item);
      expect(file.existsSync(), isTrue);
      ctrl.removeItem('node-1', item.id);
      expect(file.existsSync(), isFalse);
    });

    test('clearNode deletes all cachedVideoPath files for that node', () {
      final ctrl = newCtrl();
      final f1 = makeTempVideo('n1.mp4'), f2 = makeTempVideo('n2.mp4');
      ctrl
        ..floatItem(_floatingVideoItem('/n1.mp4', f1.path))
        ..floatItem(_floatingVideoItem('/n2.mp4', f2.path, nodeId: 'node-2'))
        ..clearNode('node-1');
      expect(f1.existsSync(), isFalse);
      expect(f2.existsSync(), isTrue);
    });

    test('maxItemsPerNode eviction deletes the oldest video temp file', () {
      final ctrl = newCtrl();
      final oldest = makeTempVideo('oldest.mp4');
      ctrl.floatItem(_floatingVideoItem('/oldest.mp4', oldest.path));
      for (var i = 0; i < TerminalFloatingController.maxItemsPerNode; i++) {
        ctrl.floatItem(_floatingVideoItem('/other_$i.txt', null));
      }
      expect(oldest.existsSync(), isFalse);
    });

    test(
      'floatItem replacement deletes old video file when path changes, but preserves it when unchanged',
      () {
        final ctrl = newCtrl();
        final v1 = makeTempVideo('v1.mp4'), v2 = makeTempVideo('v2.mp4');
        ctrl
          ..floatItem(_floatingVideoItem('/clip.mp4', v1.path))
          ..floatItem(_floatingVideoItem('/clip.mp4', v1.path));
        expect(v1.existsSync(), isTrue);

        ctrl.floatItem(_floatingVideoItem('/clip.mp4', v2.path));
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

    Future<void> pumpPlayer(
      WidgetTester tester, {
      String filePath = '/tmp/sample.mp4', String? title, Size? boxSize, int extraPumps = 1,
    }) async {
      await pumpTerminalApp(
        tester,
        TerminalVideoPlayer(filePath: filePath, title: title, palette: AppPalette.catppuccin, brightness: Brightness.dark),
        boxSize: boxSize,
      );
      for (var i = 0; i < extraPumps; i++) {
        await tester.pump();
      }
    }

    Future<void> pumpListenablePlayer<T>(
      WidgetTester tester,
      ValueNotifier<T> notifier,
      Widget Function(T value) build,
    ) async {
      addTearDown(notifier.dispose);
      await pumpTerminalApp(
        tester,
        ValueListenableBuilder<T>(valueListenable: notifier, builder: (_, v, _) => build(v)),
      );
      await tester.pump();
    }

    Future<void> tapVKey(WidgetTester tester, String suffix) async {
      await tester.tap(_vKey(suffix));
      await tester.pump();
    }

    Future<void> pickSpeed(WidgetTester tester, String keySuffix, String label) async {
      await tester.tap(_vKey(keySuffix));
      await pumpTransition(tester);
      await tester.tap(find.text(label).last);
      await pumpTransition(tester);
    }

    Future<void> exitFullscreen(WidgetTester tester) async {
      await tester.tap(_vKey('fullscreen-exit'));
      await tester.pumpAndSettle();
    }

    testWidgets('TerminalVideoPlayer lifecycle & transport-controls', (tester) async {
      final gate = Completer<void>();
      fakePlatform
        ..createGate = gate
        ..initialDuration = const Duration(seconds: 20);

      await pumpPlayer(tester, extraPumps: 0);
      expect(find.text('Preparing video…'), findsOneWidget);

      gate.complete();
      await tester.pump();
      await tester.pump();

      expect(find.text('Preparing video…'), findsNothing);
      expect(find.text('0:00 / 0:20'), findsOneWidget);
      expect(_vKey('play-pause'), findsOneWidget);
      expect(_vKey('scrubber'), findsOneWidget);
      expect(_vKey('mute'), findsOneWidget);

      // Mute / unmute (restores volume 1.0)
      expect(find.byIcon(Icons.volume_up_rounded), findsOneWidget);
      await tapVKey(tester, 'mute');
      expect(fakePlatform.volumes, contains(0.0));
      expect(find.byIcon(Icons.volume_off_rounded), findsOneWidget);

      await tapVKey(tester, 'mute');
      expect(fakePlatform.volumes.last, 1.0);
      expect(find.byIcon(Icons.volume_up_rounded), findsOneWidget);

      // Play & speed menu
      await tapVKey(tester, 'play-pause');
      expect(fakePlatform.playedIds, [1]);
      expect(find.byIcon(Icons.pause_rounded), findsOneWidget);

      expect(find.text('1×'), findsOneWidget);
      for (final (label, speed) in const [('1.5×', 1.5), ('2×', 2.0), ('0.5×', 0.5)]) {
        await pickSpeed(tester, 'speed', label);
        expect(fakePlatform.playbackSpeeds.last, speed);
        expect(find.text(label), findsOneWidget);
      }

      // Pause
      final pausedBefore = fakePlatform.pausedIds.length;
      await tapVKey(tester, 'play-pause');
      expect(fakePlatform.pausedIds.length, pausedBefore + 1);
      expect(find.byIcon(Icons.play_arrow_rounded), findsWidgets);

      // Completed -> replay icon & seeks to 0 on tap.
      fakePlatform.positions[1] = const Duration(seconds: 20);
      fakePlatform.emitEvent(1, VideoEvent(eventType: VideoEventType.completed));
      await tester.pump();
      expect(find.byIcon(Icons.replay_rounded), findsWidgets);

      await tapVKey(tester, 'play-pause');
      expect(fakePlatform.seeks, contains(Duration.zero));
      expect(fakePlatform.playedIds.length, 2);
    });

    testWidgets('formats h:mm:ss durations and scrubs interactively via Slider', (tester) async {
      fakePlatform.initialDuration = const Duration(hours: 2);
      await pumpPlayer(tester);
      expect(find.text('0:00 / 2:00:00'), findsOneWidget);

      final seekGate = Completer<void>();
      fakePlatform.seekGate = seekGate;
      expect(tester.widget<Slider>(_vKey('scrubber')).onChanged, isNotNull);

      await tester.drag(_vKey('scrubber'), const Offset(100, 0));
      await tester.pump();
      seekGate.complete();
      await tester.pump();
      expect(fakePlatform.seeks, isNotEmpty);
    });

    testWidgets('disables Slider when duration is zero', (tester) async {
      fakePlatform.initialDuration = Duration.zero;
      await pumpPlayer(tester);
      final slider = tester.widget<Slider>(_vKey('scrubber'));
      expect(slider.onChanged, isNull);
      expect(slider.onChangeStart, isNull);
      expect(slider.onChangeEnd, isNull);
    });

    testWidgets('shows Could not play this video on init error', (tester) async {
      fakePlatform.createError = StateError('unsupported codec');
      await pumpPlayer(tester);
      expect(find.text('Could not play this video'), findsOneWidget);
      expect(find.byIcon(Icons.videocam_off_outlined), findsOneWidget);
    });

    testWidgets('shows Could not play this video on runtime error event', (tester) async {
      await pumpPlayer(tester);
      fakePlatform.emitError(1, PlatformException(code: 'VIDEO_ERROR', message: 'decoder failed'));
      await tester.pump();
      await tester.pump();
      expect(find.text('Could not play this video'), findsOneWidget);
    });

    testWidgets('disposes cleanly while initialize is still in flight without throwing', (
      tester,
    ) async {
      final gate = Completer<void>();
      fakePlatform.createGate = gate;

      await pumpPlayer(tester, extraPumps: 0);
      expect(find.text('Preparing video…'), findsOneWidget);

      await _unmount(tester);
      gate.complete();
      await tester.pump();
      await tester.pump();
      expect(tester.takeException(), isNull);
    });

    testWidgets(
      'opens fullscreen sharing controller, supports ±10s clamped skip, syncs speed & mute, and exits cleanly',
      (tester) async {
        fakePlatform.initialDuration = const Duration(seconds: 25);
        await pumpPlayer(tester, title: 'demo.mp4');
        expect(fakePlatform.createdIds, [1]);

        await tapVKey(tester, 'play-pause');
        await tester.tap(_vKey('fullscreen'));
        await pumpTransition(tester);

        expect(fakePlatform.createdIds, [1]);
        expect(find.text('demo.mp4'), findsOneWidget);
        expect(_vKey('fullscreen-exit'), findsOneWidget);

        for (final (key, expected) in const [
          ('skip-back', Duration.zero),
          ('skip-forward', Duration(seconds: 10)),
          ('skip-forward', Duration(seconds: 20)),
          ('skip-forward', Duration(seconds: 25)),
        ]) {
          await tapVKey(tester, key);
          expect(fakePlatform.seeks.last, expected);
        }

        await pickSpeed(tester, 'fullscreen-speed', '1.5×');
        expect(fakePlatform.playbackSpeeds.last, 1.5);
        await tapVKey(tester, 'fullscreen-mute');
        expect(fakePlatform.volumes.last, 0.0);

        await exitFullscreen(tester);
        expect(_vKey('surface'), findsOneWidget);
        expect(find.text('1.5×'), findsOneWidget);
        expect(find.byIcon(Icons.volume_off_rounded), findsOneWidget);
      },
    );

    testWidgets('renders inline transport bar cleanly at 320px width with zero overflow', (
      tester,
    ) async {
      fakePlatform.initialDuration = const Duration(hours: 1, minutes: 23, seconds: 45);
      await pumpPlayer(tester, filePath: '/tmp/narrow.mp4', title: 'narrow.mp4', boxSize: const Size(320, 480));
      expect(find.text('0:00 / 1:23:45'), findsOneWidget);
      expect(_vKey('speed'), findsOneWidget);
      expect(_vKey('mute'), findsOneWidget);
      expect(_vKey('fullscreen'), findsOneWidget);
      expect(tester.takeException(), isNull);
    });

    testWidgets(
      'unmounting inline player while fullscreen is open defers disposal until fullscreen finishes popping',
      (tester) async {
        final showInline = ValueNotifier<bool>(true);
        await pumpListenablePlayer(
          tester,
          showInline,
          (visible) => visible
              ? const TerminalVideoPlayer(filePath: '/tmp/a.mp4', title: 'a.mp4', palette: AppPalette.catppuccin, brightness: Brightness.dark)
              : const SizedBox.shrink(),
        );

        await tapVKey(tester, 'play-pause');
        await tester.tap(_vKey('fullscreen'));
        await pumpTransition(tester);

        showInline.value = false;
        await tester.pump();
        expect(fakePlatform.disposedIds, isEmpty);

        await tapVKey(tester, 'fullscreen-mute');
        expect(fakePlatform.volumes.last, 0.0);
        await pickSpeed(tester, 'fullscreen-speed', '2×');
        expect(fakePlatform.playbackSpeeds.last, 2.0);

        await exitFullscreen(tester);
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));
        expect(tester.takeException(), isNull);
        expect(fakePlatform.disposedIds, contains(1));
      },
    );

    testWidgets(
      'switching filePath A -> B -> C while fullscreen is open for A disposes B immediately and A after fullscreen pops',
      (tester) async {
        final filePath = ValueNotifier<String>('/tmp/a.mp4');
        await pumpListenablePlayer(
          tester,
          filePath,
          (path) => TerminalVideoPlayer(filePath: path, title: path.split('/').last, palette: AppPalette.catppuccin, brightness: Brightness.dark),
        );
        expect(fakePlatform.createdIds, [1]);

        await tester.tap(_vKey('fullscreen'));
        await pumpTransition(tester);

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
        expect(fakePlatform.disposedIds, [2]);

        await exitFullscreen(tester);
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));
        expect(tester.takeException(), isNull);
        expect(fakePlatform.disposedIds, containsAll([1, 2]));
        expect(fakePlatform.disposedIds, isNot(contains(3)));
      },
    );
  });

  group('SftpSession.readToFile', () {
    test('DemoSftpSession.read enforces maxBytes', () async {
      final session = DemoSftpSession();
      final bytes = await session.read('/README', maxBytes: demoReadme.length);
      expect(bytes.length, demoReadme.length);
      await expectLater(
        session.read('/README', maxBytes: 4),
        throwsA(
          isA<SftpFileTooLargeException>()
              .having((e) => e.bytesRead, 'bytesRead', demoReadme.length)
              .having((e) => e.maxBytes, 'maxBytes', 4),
        ),
      );
    });

    test('DemoSftpSession.readToFile enforces maxBytes and cancellation', () async {
      final session = DemoSftpSession();
      final tempDir = await Directory.systemTemp.createTemp('sftp_read_test_');
      addTearDown(() {
        if (tempDir.existsSync()) tempDir.deleteSync(recursive: true);
      });

      final okPath = '${tempDir.path}/readme.txt';
      expect(await session.readToFile('/README', okPath), demoReadme.length);
      expect(File(okPath).existsSync(), isTrue);

      final tooLargePath = '${tempDir.path}/too_large.txt';
      await expectLater(
        session.readToFile('/README', tooLargePath, maxBytes: 4),
        throwsA(isA<SftpFileTooLargeException>()),
      );
      expect(File(tooLargePath).existsSync(), isFalse);

      final cancelledPath = '${tempDir.path}/cancelled.txt';
      await expectLater(
        session.readToFile('/README', cancelledPath, cancel: Future<void>.value()),
        throwsA(isA<SftpDownloadCancelledException>()),
      );
      expect(File(cancelledPath).existsSync(), isFalse);
    });
  });
}
