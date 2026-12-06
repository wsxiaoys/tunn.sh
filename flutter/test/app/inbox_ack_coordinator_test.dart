import 'dart:async';

import 'package:conduit/app/inbox_ack_coordinator.dart';
import 'package:conduit/core/domain/room_target.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/features/room/data/inbox_ack_repository.dart';
import 'package:conduit/features/room/domain/inbox.dart';
import 'package:conduit/features/room/domain/inbox_ack_repository.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter_test/flutter_test.dart';

import '../support/test_doubles.dart';

class _AuxTerminalSession extends FakeTerminalSession implements SshSessionAux {
  _AuxTerminalSession(this.state);

  TermState state;

  @override
  Future<TermState?> fetchState() async => state;

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async => state;

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  void resetCtrlBackoff() {}

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(exitCode: 0, stdout: '', stderr: '');

  @override
  Future<SftpSession> openSftp() async => throw UnimplementedError();
}

class _SingleSessionRepo implements SshTerminalRepository {
  _SingleSessionRepo(this.session);

  final SshTerminalSession session;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
  }) async => session;
}

class _DelayedAckRepository implements InboxAckRepository {
  _DelayedAckRepository(this.loadCompleter);

  final Completer<Map<String, String>> loadCompleter;
  final List<Map<String, String>> saved = <Map<String, String>>[];

  @override
  Future<Map<String, String>> load(String roomId) => loadCompleter.future;

  @override
  Future<void> save(String roomId, Map<String, String> ackedSince) async {
    saved.add(Map<String, String>.from(ackedSince));
  }
}

void main() {
  test(
    'loads persisted acks, prunes stale entries, and persists manual ack',
    () async {
      final kv = MemoryKvStore();
      final repo = KvInboxAckRepository(kv);
      await repo.save('room-1', {
        'mac:tab-done': '2026-01-01T00:00:00Z',
        'mac:stale-tab': '2026-01-01T00:00:00Z',
      });

      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'room-1',
            self: 'phone',
            nodes: [
              RoomNode(
                name: 'mac',
                online: true,
                agents: [
                  RoomAgent(
                    tab: 'tab-done',
                    title: 'Done task',
                    since: '2026-01-01T00:00:00Z',
                    status: AgentStatus(
                      state: AgentState.done,
                      since: '2026-01-01T00:00:00Z',
                    ),
                  ),
                  RoomAgent(
                    tab: 'tab-done-2',
                    title: 'Second done',
                    since: '2026-01-01T00:05:00Z',
                    status: AgentStatus(
                      state: AgentState.done,
                      since: '2026-01-01T00:05:00Z',
                    ),
                  ),
                ],
              ),
            ],
          ),
        ),
      );
      addTearDown(roomController.dispose);
      await roomController.init();

      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final coordinator = InboxAckCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: repo,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      await Future<void>.delayed(Duration.zero);

      // Stale entry pruned; live done ack retained.
      expect(coordinator.ackedSince, {'mac:tab-done': '2026-01-01T00:00:00Z'});
      expect(await repo.load('room-1'), {
        'mac:tab-done': '2026-01-01T00:00:00Z',
      });

      // Manual ack updates state and persists.
      const secondNode = RoomNode(name: 'mac', online: true);
      const secondAgent = RoomAgent(
        tab: 'tab-done-2',
        title: 'Second done',
        since: '2026-01-01T00:05:00Z',
        status: AgentStatus(
          state: AgentState.done,
          since: '2026-01-01T00:05:00Z',
        ),
      );
      coordinator.ack(const InboxItem(node: secondNode, agent: secondAgent));
      await Future<void>.delayed(Duration.zero);

      expect(coordinator.ackedSince['mac:tab-done-2'], '2026-01-01T00:05:00Z');
      expect(
        (await repo.load('room-1'))['mac:tab-done-2'],
        '2026-01-01T00:05:00Z',
      );

      // Disconnect clears in-memory acks.
      await roomController.disconnect();
      coordinator.sync();
      expect(coordinator.ackedSince, isEmpty);
    },
  );

  test(
    'auto-acks actively viewed done tab but never blocked/error tabs',
    () async {
      const node = RoomNode(
        name: 'mac',
        online: true,
        agents: [
          RoomAgent(
            tab: 'tab-done',
            title: 'Finished',
            since: '2026-01-01T00:00:00Z',
            status: AgentStatus(
              state: AgentState.done,
              since: '2026-01-01T00:00:00Z',
            ),
          ),
          RoomAgent(
            tab: 'tab-blocked',
            title: 'Needs input',
            since: '2026-01-01T00:01:00Z',
            status: AgentStatus(
              state: AgentState.blocked,
              since: '2026-01-01T00:01:00Z',
            ),
          ),
        ],
      );
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(room: 'room-1', self: 'phone', nodes: [node]),
        ),
      );
      addTearDown(roomController.dispose);
      await roomController.init();

      final aux = _AuxTerminalSession(
        const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 'tab-blocked', title: 'Needs input', active: true),
            TerminalTab(id: 'tab-done', title: 'Finished'),
          ],
        ),
      );
      final workspace = TerminalWorkspaceController(_SingleSessionRepo(aux));
      addTearDown(workspace.dispose);
      final session = workspace.open(
        roomController.hostFor(node),
        snapshotAgents: node.agents,
      );
      await session.connect();
      await Future<void>.delayed(const Duration(milliseconds: 20));

      final coordinator = InboxAckCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => true,
      );
      addTearDown(coordinator.dispose);

      // Viewing blocked tab -> never auto-acked.
      coordinator.sync();
      expect(coordinator.ackedSince, isEmpty);

      // Switch to done tab -> auto-acked.
      aux.state = const TermState(
        muxer: 'herdr',
        tabs: [
          TerminalTab(id: 'tab-blocked', title: 'Needs input'),
          TerminalTab(id: 'tab-done', title: 'Finished', active: true),
        ],
      );
      session.refreshState();
      await Future<void>.delayed(const Duration(milliseconds: 20));
      coordinator.maybeAutoAckViewedDoneTab();
      expect(coordinator.ackedSince, {'mac:tab-done': '2026-01-01T00:00:00Z'});
    },
  );

  test(
    'manual ack racing with in-flight repo.load preserves and persists both acks',
    () async {
      const node = RoomNode(
        name: 'mac',
        online: true,
        agents: [
          RoomAgent(
            tab: 'tab-1',
            title: 'First',
            since: '2026-01-01T00:00:00Z',
            status: AgentStatus(
              state: AgentState.done,
              since: '2026-01-01T00:00:00Z',
            ),
          ),
          RoomAgent(
            tab: 'tab-2',
            title: 'Second',
            since: '2026-01-01T00:01:00Z',
            status: AgentStatus(
              state: AgentState.done,
              since: '2026-01-01T00:01:00Z',
            ),
          ),
        ],
      );
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(
          info: const RoomInfo(room: 'room-1', self: 'phone', nodes: [node]),
        ),
      );
      addTearDown(roomController.dispose);
      await roomController.init();

      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);

      final loadCompleter = Completer<Map<String, String>>();
      final repo = _DelayedAckRepository(loadCompleter);
      final coordinator = InboxAckCoordinator(
        roomController: roomController,
        workspaceController: workspace,
        isTerminalActivelyViewed: () => false,
        repository: repo,
      );
      addTearDown(coordinator.dispose);

      // Start async load (in flight).
      coordinator.sync();
      // User manually acks tab-2 before load completes.
      coordinator.ack(
        InboxItem(node: node, agent: node.agents[1]),
      );
      expect(coordinator.ackedSince, {'mac:tab-2': '2026-01-01T00:01:00Z'});

      // Now persisted load returns tab-1; both tab-1 and tab-2 must be kept and saved.
      loadCompleter.complete({'mac:tab-1': '2026-01-01T00:00:00Z'});
      await Future<void>.delayed(Duration.zero);

      expect(coordinator.ackedSince, {
        'mac:tab-1': '2026-01-01T00:00:00Z',
        'mac:tab-2': '2026-01-01T00:01:00Z',
      });
      expect(repo.saved.last, {
        'mac:tab-1': '2026-01-01T00:00:00Z',
        'mac:tab-2': '2026-01-01T00:01:00Z',
      });
    },
  );
}
