import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/sftp/data/demo_sftp_session.dart';

void main() {
  test('lists the bundled tree from the root', () async {
    final session = DemoSftpSession();

    final root = await session.list('/');
    expect(
      root.map((entry) => entry.name),
      containsAll(<String>['README', 'notes', 'demo.bin']),
    );
    // Folders sort before files.
    expect(root.first.name, 'notes');
    expect(root.first.isDirectory, isTrue);

    final notes = await session.list('/notes');
    expect(notes.map((entry) => entry.name), <String>['todo.md']);

    expect(await session.resolve('.'), '/');
    expect(await session.resolve('notes/../notes'), '/notes');
  });

  test('reads text and a binary file it cannot render as text', () async {
    final session = DemoSftpSession();

    final readme = await session.read('/README');
    expect(utf8.decode(readme), contains('Welcome to the tunn.sh demo.'));

    final binary = await session.read('/demo.bin');
    expect(binary, hasLength(16));
    expect(utf8.decode(binary, allowMalformed: true), isNot(contains('demo')));

    await expectLater(session.read('/notes'), throwsA(isA<AppFailure>()));
  });

  test('writes mutate only the in-memory tree', () async {
    final session = DemoSftpSession();

    await session.write(
      '/notes/new.md',
      Stream<Uint8List>.value(Uint8List.fromList(utf8.encode('hello'))),
      5,
    );
    expect(
      (await session.list('/notes')).map((entry) => entry.name),
      containsAll(<String>['todo.md', 'new.md']),
    );
    expect(utf8.decode(await session.read('/notes/new.md')), 'hello');

    await session.makeDirectory('/scratch');
    await session.rename('/notes/new.md', '/scratch/renamed.md');
    expect(
      (await session.list('/scratch')).map((entry) => entry.name),
      <String>['renamed.md'],
    );

    final renamed = (await session.list('/scratch')).single;
    await session.delete(renamed);
    expect(await session.list('/scratch'), isEmpty);

    // A reject here must not have touched the bundled entries.
    await expectLater(
      session.write(
        '/missing/new.md',
        Stream<Uint8List>.value(Uint8List.fromList(const <int>[1])),
        1,
      ),
      throwsA(isA<AppFailure>()),
    );
    expect((await session.list('/')).map((entry) => entry.name), contains('README'));
  });

  test('stat inspects root, files, directories, and returns null for missing paths', () async {
    final session = DemoSftpSession();

    final root = await session.stat('/');
    expect(root, isNotNull);
    expect(root!.name, '/');
    expect(root.path, '/');
    expect(root.isDirectory, isTrue);

    final file = await session.stat('/README');
    expect(file, isNotNull);
    expect(file!.name, 'README');
    expect(file.path, '/README');
    expect(file.isDirectory, isFalse);
    expect(file.size, greaterThan(0));

    final dir = await session.stat('/notes');
    expect(dir, isNotNull);
    expect(dir!.name, 'notes');
    expect(dir.path, '/notes');
    expect(dir.isDirectory, isTrue);

    expect(await session.stat('/does-not-exist'), isNull);
  });
}
