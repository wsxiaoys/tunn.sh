import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  test('workspace opens, focuses, and closes machine tabs', () async {
    final workspace = TerminalWorkspaceController(
      CompletingTerminalRepository(),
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
}
