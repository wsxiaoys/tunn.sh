import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/data/demo_terminal_session.dart';

void main() {
  /// Opens a demo session and collects everything it writes to stdout.
  Future<(DemoTerminalSession, StringBuffer)> openSession() async {
    final session = DemoTerminalSession();
    final output = StringBuffer();
    session.stdout.listen((data) => output.write(utf8.decode(data)));
    await pumpEventQueue();
    return (session, output);
  }

  test('prints a local-demo banner before anything is typed', () async {
    final (session, output) = await openSession();

    final banner = output.toString();
    expect(banner, contains('tunn.sh demo client'));
    expect(banner, contains('demo@tunn.sh'));
    expect(banner, contains('no network'));
    expect(banner, contains(demoTerminalPrompt));

    await session.close();
  });

  test('answers the help and ssh tunn.sh info commands', () async {
    final (session, output) = await openSession();

    await session.send(utf8.encode('help\n'));
    await pumpEventQueue();
    expect(output.toString(), contains('the local demo terminal'));
    // The help text names the commands the table implements.
    expect(output.toString(), contains('ssh tunn.sh info'));

    await session.send(utf8.encode('ssh tunn.sh info\n'));
    await pumpEventQueue();
    expect(output.toString(), contains('demo-node'));

    // Every line is echoed before it is answered.
    await session.send(utf8.encode('whoami\n'));
    await pumpEventQueue();
    expect(output.toString(), contains('whoami'));
    expect(output.toString(), contains('demo'));

    await session.close();
  });

  test('answers the rest of the table and rejects anything else', () async {
    final (session, output) = await openSession();

    for (final command in const ['ls', 'pwd', 'hostname', 'uname -a']) {
      await session.send(utf8.encode('$command\n'));
      await pumpEventQueue();
    }
    final answered = output.toString();
    expect(answered, contains('README'));
    expect(answered, contains('tunn-demo'));
    expect(answered, contains('GNU/Linux'));

    await session.send(utf8.encode('cat README\n'));
    await pumpEventQueue();
    expect(output.toString(), contains('Welcome to the tunn.sh demo.'));

    await session.send(utf8.encode('rm -rf /\n'));
    await pumpEventQueue();
    expect(output.toString(), contains(demoTerminalUnsupported));

    await session.close();
  });

  test('clear clears the screen; exit completes done', () async {
    final (session, output) = await openSession();

    await session.send(utf8.encode('clear\n'));
    await pumpEventQueue();
    expect(output.toString(), contains('\x1b[2J'));

    expect(session.isAlive, isTrue);
    await session.send(utf8.encode('exit\n'));
    await session.done;
    await pumpEventQueue();
    expect(output.toString(), contains('logout'));
    expect(session.isAlive, isFalse);
  });
}
