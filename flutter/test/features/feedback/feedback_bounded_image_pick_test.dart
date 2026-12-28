import 'dart:io';
import 'dart:typed_data';

import 'package:cross_file/cross_file.dart';
import 'package:file_picker/file_picker.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/feedback/presentation/feedback_sheet.dart';

final class _FakePlatformFile extends PlatformFile {
  _FakePlatformFile({
    required this.name,
    required this.uri,
    this.syncLength,
    this.asyncLength,
    this.chunks = const <Uint8List>[],
    this.onChunkYielded,
    this.onReadAsBytesCalled,
  });

  @override
  final String name;

  @override
  final Uri uri;

  final int? syncLength;
  final int? asyncLength;
  final List<Uint8List> chunks;
  final void Function(int index)? onChunkYielded;
  final void Function()? onReadAsBytesCalled;

  @override
  XFile get xFile => throw UnimplementedError();

  @override
  int? lengthSync() => syncLength;

  @override
  Future<int?> length() async => asyncLength;

  @override
  Future<Uint8List> readAsBytes() async {
    onReadAsBytesCalled?.call();
    return Uint8List(0);
  }

  @override
  Stream<Uint8List> readAsByteStream() async* {
    for (var i = 0; i < chunks.length; i += 1) {
      onChunkYielded?.call(i);
      yield chunks[i];
    }
  }
}

void main() {
  group('readBoundedFeedbackImages', () {
    test('skips oversized file using lengthSync without reading stream or disk', () async {
      var streamChunksRead = 0;
      var readAsBytesCalls = 0;
      final oversized = _FakePlatformFile(
        name: 'huge.png',
        uri: Uri.parse('content://media/huge.png'),
        syncLength: 1024,
        chunks: [Uint8List(512), Uint8List(512)],
        onChunkYielded: (_) => streamChunksRead += 1,
        onReadAsBytesCalled: () => readAsBytesCalls += 1,
      );

      final result = await readBoundedFeedbackImages(
        [oversized],
        maxBytes: 100,
      );

      expect(result.images, isEmpty);
      expect(result.skippedTooLarge, isTrue);
      expect(result.skippedUnreadable, isFalse);
      expect(streamChunksRead, 0);
      expect(readAsBytesCalls, 0);
    });

    test('skips oversized file using async length() when lengthSync is null', () async {
      var streamChunksRead = 0;
      final oversized = _FakePlatformFile(
        name: 'huge-async.png',
        uri: Uri.parse('content://media/huge-async.png'),
        asyncLength: 1024,
        chunks: [Uint8List(512), Uint8List(512)],
        onChunkYielded: (_) => streamChunksRead += 1,
      );

      final result = await readBoundedFeedbackImages(
        [oversized],
        maxBytes: 100,
      );

      expect(result.images, isEmpty);
      expect(result.skippedTooLarge, isTrue);
      expect(result.skippedUnreadable, isFalse);
      expect(streamChunksRead, 0);
    });

    test('skips oversized file on disk via File(path).length() when lengthSync/length are null', () async {
      final tempDir = await Directory.systemTemp.createTemp('feedback_pick_');
      addTearDown(() => tempDir.delete(recursive: true));
      final bigFile = File('${tempDir.path}/big.png');
      await bigFile.writeAsBytes(Uint8List(256));
      final smallFile = File('${tempDir.path}/small.png');
      await smallFile.writeAsBytes(Uint8List.fromList([1, 2, 3, 4]));

      final result = await readBoundedFeedbackImages(
        [
          _FakePlatformFile(name: 'big.png', uri: bigFile.uri),
          _FakePlatformFile(name: 'small.png', uri: smallFile.uri),
        ],
        maxBytes: 100,
      );

      expect(result.skippedTooLarge, isTrue);
      expect(result.skippedUnreadable, isFalse);
      expect(result.images, hasLength(1));
      expect(result.images.single, Uint8List.fromList([1, 2, 3, 4]));
    });

    test('aborts readAsByteStream early as soon as accumulated bytes exceed maxBytes', () async {
      final yieldedIndices = <int>[];
      final streamingOversized = _FakePlatformFile(
        name: 'stream.png',
        uri: Uri.parse('content://media/stream.png'),
        chunks: [
          Uint8List(40),
          Uint8List(40),
          Uint8List(40), // exceeds maxBytes=100 -> must abort before chunk 3
          Uint8List(40),
          Uint8List(40),
        ],
        onChunkYielded: yieldedIndices.add,
      );

      final result = await readBoundedFeedbackImages(
        [streamingOversized],
        maxBytes: 100,
      );

      expect(result.images, isEmpty);
      expect(result.skippedTooLarge, isTrue);
      expect(result.skippedUnreadable, isFalse);
      expect(yieldedIndices, [0, 1, 2]);
    });
  });
}
