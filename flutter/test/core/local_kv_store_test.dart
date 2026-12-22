import 'dart:convert';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';

void main() {
  group('FileKvStore', () {
    late Directory dir;
    late String path;

    setUp(() {
      dir = Directory.systemTemp.createTempSync('tunn_kv_test');
      path = '${dir.path}/nested/prefs.json';
    });

    tearDown(() {
      if (dir.existsSync()) {
        dir.deleteSync(recursive: true);
      }
    });

    test('returns null for missing keys and a missing file', () async {
      final store = FileKvStore(path: path);

      expect(await store.read('missing'), isNull);
    });

    test('writes, reads, and deletes keys', () async {
      final store = FileKvStore(path: path);

      await store.write('a', '1');
      await store.write('b', '2');
      expect(await store.read('a'), '1');
      expect(await store.read('b'), '2');

      await store.delete('a');
      expect(await store.read('a'), isNull);
      expect(await store.read('b'), '2');
    });

    test('persists values across a fresh instance', () async {
      await FileKvStore(path: path).write('theme', 'dark');

      final reopened = FileKvStore(path: path);
      expect(await reopened.read('theme'), 'dark');
    });

    test('creates parent directories on write', () async {
      final store = FileKvStore(path: path);

      await store.write('a', '1');

      expect(File(path).existsSync(), isTrue);
    });

    test('writes atomically and leaves no temp file', () async {
      final store = FileKvStore(path: path);

      await store.write('a', '1');

      expect(File('$path.tmp').existsSync(), isFalse);
      expect(jsonDecode(File(path).readAsStringSync()), {'a': '1'});
    });

    test('serializes concurrent writes without corrupting the file', () async {
      final store = FileKvStore(path: path);

      await Future.wait([
        for (var i = 0; i < 25; i++) store.write('key$i', '$i'),
      ]);

      expect(File('$path.tmp').existsSync(), isFalse);
      final reopened = FileKvStore(path: path);
      for (var i = 0; i < 25; i++) {
        expect(await reopened.read('key$i'), '$i');
      }
    });

    test('treats a corrupted file as empty and recovers on write', () async {
      final file = File(path);
      file.parent.createSync(recursive: true);
      file.writeAsStringSync('not-json{{{');
      final store = FileKvStore(path: path);

      expect(await store.read('a'), isNull);

      await store.write('a', '1');
      expect(await FileKvStore(path: path).read('a'), '1');
    });

    test('ignores non-string JSON values', () async {
      final file = File(path);
      file.parent.createSync(recursive: true);
      file.writeAsStringSync('{"a":"1","b":2}');
      final store = FileKvStore(path: path);

      expect(await store.read('a'), '1');
      expect(await store.read('b'), isNull);
    });

    test('inDirectory stores prefs.json under <dir>/tunn.sh and persists across instances', () async {
      final appSupportDir = Directory('${dir.path}/app_support');
      final store = FileKvStore.inDirectory(appSupportDir);

      expect(store.path, '${appSupportDir.path}/tunn.sh/prefs.json');

      await store.write('room_paired', 'true');
      expect(File(store.path).existsSync(), isTrue);

      final reopened = FileKvStore.inDirectory(appSupportDir);
      expect(await reopened.read('room_paired'), 'true');
    });

    test('exposes explicit custom path via path getter', () {
      final store = FileKvStore(path: path);
      expect(store.path, path);
    });
  });

  group('MemoryKvStore', () {
    test('writes, reads, and deletes keys', () async {
      final store = MemoryKvStore();

      await store.write('a', '1');
      expect(await store.read('a'), '1');

      await store.delete('a');
      expect(await store.read('a'), isNull);
    });
  });
}
