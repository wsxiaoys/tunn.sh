import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

void main() {
  test('workspace opens, focuses, and closes machine tabs', () async {
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.completing(),
    );
    const firstHost = RoomTarget(
      id: 'first',
      name: 'First',
      host: '192.168.1.10',
      port: 22,
      username: 'user',
      privateKey: 'key',
    );
    const secondHost = RoomTarget(
      id: 'second',
      name: 'Second',
      host: '192.168.1.11',
      port: 22,
      username: 'user',
      privateKey: 'key',
    );

    final firstSession = workspace.open(firstHost);
    final duplicateFirstSession = workspace.open(firstHost);
    final secondSession = workspace.open(secondHost);

    expect(workspace.sessions, hasLength(2));
    expect(duplicateFirstSession, same(firstSession));
    expect(workspace.activeSession, same(secondSession));
    expect(workspace.liveSessionCount, 0);

    await firstSession.connect();
    expect(workspace.liveSessionCount, 1);
    await secondSession.connect();
    expect(workspace.liveSessionCount, 2);

    workspace.activate(firstSession);
    expect(workspace.activeSession, same(firstSession));

    await workspace.close(firstSession);
    expect(workspace.sessions, hasLength(1));
    expect(workspace.activeSession, same(secondSession));
    expect(workspace.liveSessionCount, 1);

    await workspace.closeAll();
    expect(workspace.sessions, isEmpty);
    expect(workspace.liveSessionCount, 0);
  });

  test('closeAll tears every session down in parallel', () async {
    final gates = [Completer<void>(), Completer<void>()];
    final transports = [
      for (final gate in gates)
        FakeTerminalSession(closeGate: gate.future),
    ];
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.counting((count) => transports[count]),
    );
    addTearDown(workspace.dispose);
    final first = workspace.open(buildHost('first'));
    final second = workspace.open(buildHost('second'));
    await first.connect();
    await second.connect();
    expect(workspace.liveSessionCount, 2);

    var finished = false;
    unawaited(workspace.closeAll().then((_) => finished = true));
    await pumpEventQueue();

    // The workspace empties at once, and BOTH transports are already closing
    // while the first close is still stalled: a sequential teardown would
    // never have reached the second one.
    expect(workspace.sessions, isEmpty);
    expect(transports[0].closeCount, 1);
    expect(transports[1].closeCount, 1);
    expect(finished, isFalse);

    gates[1].complete();
    await pumpEventQueue();
    expect(finished, isFalse);

    gates[0].complete();
    await pumpEventQueue();
    expect(finished, isTrue);
  });
}
