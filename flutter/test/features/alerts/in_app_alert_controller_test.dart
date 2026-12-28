import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/alerts/domain/agent_alert_event.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

RoomInfo _room({
  String id = 'room-a',
  required List<RoomNode> nodes,
}) => RoomInfo(room: id, self: 'dev-user', nodes: nodes);

RoomAgent _agent({
  required String tab,
  required AgentState state,
  AgentBlockedKind? kind,
  String msg = '',
  String title = 'fix-task',
  String app = 'claude',
  String cwd = '',
  String cwdLabel = 'repo',
  String since = '2026-12-06T09:00:00Z',
  String statusSince = '',
}) => RoomAgent(
  tab: tab,
  title: title,
  app: app,
  cwd: cwd,
  cwdLabel: cwdLabel,
  since: since,
  status: AgentStatus(
    state: state,
    kind: kind,
    msg: msg,
    since: statusSince,
  ),
);

void main() {
  group('AgentAlertEvent', () {
    test('fromRoomAgent populates fields and falls back to status.since', () {
      final agent = _agent(
        tab: 'pane-2',
        state: AgentState.blocked,
        kind: AgentBlockedKind.permission,
        msg: 'Run tests?',
        cwd: '~/Projects/tunn.sh',
        since: '',
        statusSince: '2026-12-06T09:05:00Z',
      );
      final event = AgentAlertEvent.fromRoomAgent(
        nodeName: 'workstation-a',
        agent: agent,
      );

      expect(event.nodeName, 'workstation-a');
      expect(event.tab, 'pane-2');
      expect(event.cwd, '~/Projects/tunn.sh');
      expect(event.state, AgentState.blocked);
      expect(event.kind, AgentBlockedKind.permission);
      expect(event.message, 'Run tests?');
      expect(event.since, '2026-12-06T09:05:00Z');
      expect(event.targetKey, 'workstation-a:pane-2');
      expect(
        event.dedupKey,
        'workstation-a:pane-2:blocked:2026-12-06T09:05:00Z',
      );
      expect(
        event,
        AgentAlertEvent.fromRoomAgent(nodeName: 'workstation-a', agent: agent),
      );
      expect(
        event,
        isNot(
          AgentAlertEvent.fromRoomAgent(
            nodeName: 'workstation-a',
            agent: _agent(
              tab: 'pane-2',
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
              msg: 'Run tests?',
              cwd: '~/Projects/other',
              since: '',
              statusSince: '2026-12-06T09:05:00Z',
            ),
          ),
        ),
      );
      expect(event.toString(), contains('cwd: ~/Projects/tunn.sh'));
    });
  });

  group('InAppAlertController', () {
    test('ignores connecting/cached snapshots and seeds baseline silently on first ready snapshot', () {
      final controller = InAppAlertController();
      addTearDown(controller.dispose);

      // Cached snapshot during connecting (agents stripped) must NOT set baseline.
      controller.ingestSnapshot(
        status: RoomStatus.connecting,
        room: _room(
          nodes: const [RoomNode(name: 'workstation-a', status: NodeStatus.online)],
        ),
      );
      expect(controller.isVisible, isFalse);

      // First ready snapshot with an already-blocked agent seeds silently.
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'pane-1',
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
              ],
            ),
          ],
        ),
      );
      expect(controller.isVisible, isFalse);

      // Next live snapshot introducing a newly blocked agent triggers banner.
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'pane-1',
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
                _agent(
                  tab: 'pane-2',
                  state: AgentState.error,
                  msg: 'Build failed',
                  since: '2026-12-06T09:01:00Z',
                ),
              ],
            ),
          ],
        ),
      );
      expect(controller.isVisible, isTrue);
      expect(controller.currentAlert?.tab, 'pane-2');
      expect(controller.currentAlert?.state, AgentState.error);
      expect(controller.overflowCount, 0);
    });

    test('triggers only for online blocked and error agents (never done/working/idle/offline)', () {
      final controller = InAppAlertController();
      addTearDown(controller.dispose);

      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: const [
            RoomNode(name: 'workstation-a', status: NodeStatus.online),
            RoomNode(name: 'build-box', status: NodeStatus.offline),
          ],
        ),
      );

      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(tab: 'p-done', state: AgentState.done),
                _agent(tab: 'p-work', state: AgentState.working),
                _agent(tab: 'p-idle', state: AgentState.idle),
              ],
            ),
            RoomNode(
              name: 'build-box',
              status: NodeStatus.offline,
              agents: [
                _agent(
                  tab: 'p-off',
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.question,
                ),
              ],
            ),
          ],
        ),
      );
      expect(controller.isVisible, isFalse);

      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'p-blk',
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.question,
                  since: '2026-12-06T09:02:00Z',
                ),
              ],
            ),
          ],
        ),
      );
      expect(controller.isVisible, isTrue);
      expect(controller.currentAlert?.tab, 'p-blk');
    });

    test('deduplicates repeated snapshots but alerts again on a newer effectiveSince', () {
      final controller = InAppAlertController();
      addTearDown(controller.dispose);

      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: const [RoomNode(name: 'workstation-a', status: NodeStatus.online)],
        ),
      );

      final snap1 = _room(
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              _agent(
                tab: 'pane-1',
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                since: '2026-12-06T09:01:00Z',
              ),
            ],
          ),
        ],
      );
      controller.ingestSnapshot(status: RoomStatus.ready, room: snap1);
      expect(controller.isVisible, isTrue);

      controller.dismiss();
      expect(controller.isVisible, isFalse);

      // Re-delivering same dedupKey does NOT re-alert.
      controller.ingestSnapshot(status: RoomStatus.ready, room: snap1);
      expect(controller.isVisible, isFalse);

      // Newer effectiveSince for same (node, tab) DOES alert.
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'pane-1',
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  since: '2026-12-06T09:04:00Z',
                ),
              ],
            ),
          ],
        ),
      );
      expect(controller.isVisible, isTrue);
      expect(controller.currentAlert?.since, '2026-12-06T09:04:00Z');
    });

    testWidgets(
      'defaults to 10-second auto-dismiss (stays visible past 5s and at 9s)',
      (tester) async {
        expect(
          InAppAlertController.defaultAutoDismissAfter,
          const Duration(seconds: 10),
        );
        final controller = InAppAlertController();
        addTearDown(controller.dispose);
        expect(
          controller.autoDismissAfter,
          InAppAlertController.defaultAutoDismissAfter,
        );

        controller.ingestSnapshot(
          status: RoomStatus.ready,
          room: _room(
            nodes: const [
              RoomNode(name: 'workstation-a', status: NodeStatus.online),
            ],
          ),
        );
        controller.ingestSnapshot(
          status: RoomStatus.ready,
          room: _room(
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  _agent(
                    tab: 'pane-1',
                    state: AgentState.blocked,
                    since: '2026-12-06T09:01:00Z',
                  ),
                ],
              ),
            ],
          ),
        );
        expect(controller.isVisible, isTrue);

        // Still visible past the previous 5s timeout and at 9s.
        await tester.pump(const Duration(seconds: 5));
        expect(controller.isVisible, isTrue);
        await tester.pump(const Duration(seconds: 4));
        expect(controller.isVisible, isTrue);

        // Auto-dismisses once the full 10s window elapses.
        await tester.pump(const Duration(seconds: 1));
        expect(controller.isVisible, isFalse);
        expect(controller.currentAlert, isNull);
      },
    );

    testWidgets(
      'coalesces alerts by targetKey, updates overflowCount, and resets auto-dismiss timer',
      (tester) async {
        final controller = InAppAlertController();
        addTearDown(controller.dispose);

        controller.ingestSnapshot(
          status: RoomStatus.ready,
          room: _room(
            nodes: const [
              RoomNode(name: 'workstation-a', status: NodeStatus.online),
              RoomNode(name: 'build-box', status: NodeStatus.online),
            ],
          ),
        );

        // Alert 1 arrives at t=0.
        controller.ingestSnapshot(
          status: RoomStatus.ready,
          room: _room(
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  _agent(
                    tab: 'pane-1',
                    state: AgentState.blocked,
                    since: '2026-12-06T09:01:00Z',
                  ),
                ],
              ),
              const RoomNode(name: 'build-box', status: NodeStatus.online),
            ],
          ),
        );
        expect(controller.currentAlert?.targetKey, 'workstation-a:pane-1');
        expect(controller.overflowCount, 0);

        // Advance 6s (still visible under 10s default), then Alert 2 arrives on
        // build-box -> timer resets to a fresh 10s window.
        await tester.pump(const Duration(seconds: 6));
        expect(controller.isVisible, isTrue);
        controller.ingestSnapshot(
          status: RoomStatus.ready,
          room: _room(
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  _agent(
                    tab: 'pane-1',
                    state: AgentState.blocked,
                    since: '2026-12-06T09:01:00Z',
                  ),
                ],
              ),
              RoomNode(
                name: 'build-box',
                status: NodeStatus.online,
                agents: [
                  _agent(
                    tab: 'pane-9',
                    state: AgentState.error,
                    msg: 'Compile failed',
                    since: '2026-12-06T09:01:06Z',
                  ),
                ],
              ),
            ],
          ),
        );
        expect(controller.currentAlert?.targetKey, 'build-box:pane-9');
        expect(controller.overflowCount, 1);

        // Advance 5s (t=11s total; 5s since alert 2): still visible because timer reset.
        await tester.pump(const Duration(seconds: 5));
        expect(controller.isVisible, isTrue);

        // Same targetKey workstation-a:pane-1 transitions again -> replaces older entry,
        // becomes currentAlert, overflowCount stays 1 (not 2), and resets timer to 10s.
        controller.ingestSnapshot(
          status: RoomStatus.ready,
          room: _room(
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  _agent(
                    tab: 'pane-1',
                    state: AgentState.error,
                    msg: 'Permission denied',
                    since: '2026-12-06T09:01:11Z',
                  ),
                ],
              ),
              RoomNode(
                name: 'build-box',
                status: NodeStatus.online,
                agents: [
                  _agent(
                    tab: 'pane-9',
                    state: AgentState.error,
                    msg: 'Compile failed',
                    since: '2026-12-06T09:01:06Z',
                  ),
                ],
              ),
            ],
          ),
        );
        expect(controller.currentAlert?.targetKey, 'workstation-a:pane-1');
        expect(controller.currentAlert?.state, AgentState.error);
        expect(controller.overflowCount, 1);

        // Still visible at 9s into the reset 10s window.
        await tester.pump(const Duration(seconds: 9));
        expect(controller.isVisible, isTrue);

        // Elapse full 10s -> auto-dismisses cleanly.
        await tester.pump(const Duration(seconds: 1));
        expect(controller.isVisible, isFalse);
        expect(controller.currentAlert, isNull);
        expect(controller.overflowCount, 0);
      },
    );

    test('self-heals when active alerts recover or go offline, falling back to remaining alerts', () {
      final controller = InAppAlertController();
      addTearDown(controller.dispose);

      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: const [
            RoomNode(name: 'workstation-a', status: NodeStatus.online),
            RoomNode(name: 'build-box', status: NodeStatus.online),
          ],
        ),
      );

      // Enqueue two alerts: workstation-a:p1 then build-box:p2 (current).
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'p1',
                  state: AgentState.blocked,
                  since: '2026-12-06T09:01:00Z',
                ),
              ],
            ),
            RoomNode(
              name: 'build-box',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'p2',
                  state: AgentState.error,
                  since: '2026-12-06T09:01:05Z',
                ),
              ],
            ),
          ],
        ),
      );
      expect(controller.currentAlert?.targetKey, 'build-box:p2');
      expect(controller.overflowCount, 1);

      // build-box:p2 transitions to working -> pruned; workstation-a:p1 surfaces.
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'p1',
                  state: AgentState.blocked,
                  since: '2026-12-06T09:01:00Z',
                ),
              ],
            ),
            RoomNode(
              name: 'build-box',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'p2',
                  state: AgentState.working,
                  since: '2026-12-06T09:01:10Z',
                ),
              ],
            ),
          ],
        ),
      );
      expect(controller.isVisible, isTrue);
      expect(controller.currentAlert?.targetKey, 'workstation-a:p1');
      expect(controller.overflowCount, 0);

      // workstation-a goes offline -> last alert pruned, banner hides immediately.
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.offline,
              agents: [
                _agent(
                  tab: 'p1',
                  state: AgentState.blocked,
                  since: '2026-12-06T09:01:00Z',
                ),
              ],
            ),
            const RoomNode(name: 'build-box', status: NodeStatus.online),
          ],
        ),
      );
      expect(controller.isVisible, isFalse);
      expect(controller.currentAlert, isNull);
    });

    test('suppressAll and isWatchingTarget suppress banners while still recording dedupKeys', () {
      final controller = InAppAlertController();
      addTearDown(controller.dispose);

      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: const [RoomNode(name: 'workstation-a', status: NodeStatus.online)],
        ),
      );

      final snapA = _room(
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              _agent(
                tab: 'p1',
                state: AgentState.blocked,
                since: '2026-12-06T09:01:00Z',
              ),
            ],
          ),
        ],
      );

      // Suppressed via suppressAll (e.g. on Inbox tab).
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: snapA,
        suppressAll: true,
      );
      expect(controller.isVisible, isFalse);

      // Navigating away (suppressAll: false) does NOT retroactively fire p1.
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: snapA,
      );
      expect(controller.isVisible, isFalse);

      // New alerts on p2 (watched) and p3 (not watched): only p3 alerts.
      final snapB = _room(
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              _agent(
                tab: 'p2',
                state: AgentState.blocked,
                since: '2026-12-06T09:02:00Z',
              ),
              _agent(
                tab: 'p3',
                state: AgentState.error,
                since: '2026-12-06T09:02:01Z',
              ),
            ],
          ),
        ],
      );
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: snapB,
        isWatchingTarget: (node, tab) => node == 'workstation-a' && tab == 'p2',
      );
      expect(controller.isVisible, isTrue);
      expect(controller.currentAlert?.tab, 'p3');
      expect(controller.overflowCount, 0);

      // Leaving p2 does not retroactively fire p2.
      controller.dismiss();
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: snapB,
        isWatchingTarget: (_, _) => false,
      );
      expect(controller.isVisible, isFalse);
    });

    test('suspendForBackground dismisses active banner and silently re-seeds on first fresh snapshot', () {
      final controller = InAppAlertController();
      addTearDown(controller.dispose);

      final baseline = _room(
        nodes: const [RoomNode(name: 'workstation-a', status: NodeStatus.online)],
      );
      controller.ingestSnapshot(status: RoomStatus.ready, room: baseline);

      final preBg = _room(
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              _agent(
                tab: 'p1',
                state: AgentState.blocked,
                since: '2026-12-06T09:01:00Z',
              ),
            ],
          ),
        ],
      );
      controller.ingestSnapshot(status: RoomStatus.ready, room: preBg);
      expect(controller.isVisible, isTrue);

      // App goes to background: banner dismissed immediately.
      controller.suspendForBackground(preBg);
      expect(controller.isVisible, isFalse);

      // Stale notification carrying the exact same preBg RoomInfo is ignored.
      controller.ingestSnapshot(status: RoomStatus.ready, room: preBg);
      expect(controller.isVisible, isFalse);

      // First fresh RoomInfo after resume has a new blocked agent from while
      // backgrounded -> silently re-seeds without showing a banner.
      final resumed = _room(
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              _agent(
                tab: 'p1',
                state: AgentState.blocked,
                since: '2026-12-06T09:01:00Z',
              ),
              _agent(
                tab: 'p2',
                state: AgentState.blocked,
                since: '2026-12-06T09:05:00Z',
              ),
            ],
          ),
        ],
      );
      controller.ingestSnapshot(status: RoomStatus.ready, room: resumed);
      expect(controller.isVisible, isFalse);

      // Next live transition after resume DOES alert.
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'p2',
                  state: AgentState.blocked,
                  since: '2026-12-06T09:05:00Z',
                ),
                _agent(
                  tab: 'p3',
                  state: AgentState.error,
                  since: '2026-12-06T09:06:00Z',
                ),
              ],
            ),
          ],
        ),
      );
      expect(controller.isVisible, isTrue);
      expect(controller.currentAlert?.tab, 'p3');
    });

    test('room switch and needsSetup reset seen keys, baseline, and active banner', () {
      final controller = InAppAlertController();
      addTearDown(controller.dispose);

      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: const [RoomNode(name: 'workstation-a', status: NodeStatus.online)],
        ),
      );
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'p1',
                  state: AgentState.blocked,
                  since: '2026-12-06T09:01:00Z',
                ),
              ],
            ),
          ],
        ),
      );
      expect(controller.isVisible, isTrue);

      // Switching to room-b clears active banner and seeds room-b silently.
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          id: 'room-b',
          nodes: [
            RoomNode(
              name: 'dev-node',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'p9',
                  state: AgentState.error,
                  since: '2026-12-06T09:02:00Z',
                ),
              ],
            ),
          ],
        ),
      );
      expect(controller.isVisible, isFalse);

      // RoomStatus.needsSetup resets everything.
      controller.ingestSnapshot(
        status: RoomStatus.needsSetup,
        room: null,
      );
      controller.ingestSnapshot(
        status: RoomStatus.ready,
        room: _room(
          id: 'room-b',
          nodes: [
            RoomNode(
              name: 'dev-node',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'p9',
                  state: AgentState.error,
                  since: '2026-12-06T09:02:00Z',
                ),
              ],
            ),
          ],
        ),
      );
      expect(controller.isVisible, isFalse);
    });

    test(
      'in-flight snapshot arriving while suspended does not consume resume baseline',
      () {
        final controller = InAppAlertController();
        addTearDown(controller.dispose);

        final r1 = _room(
          nodes: const [RoomNode(name: 'workstation-a', status: NodeStatus.online)],
        );
        controller.ingestSnapshot(status: RoomStatus.ready, room: r1);

        // App backgrounds.
        controller.suspendForBackground(r1);

        // An in-flight pre-background refresh completes while still suspended.
        final r2 = _room(
          nodes: const [RoomNode(name: 'workstation-a', status: NodeStatus.online)],
        );
        controller.ingestSnapshot(
          status: RoomStatus.ready,
          room: r2,
          suspended: true,
        );
        expect(controller.isVisible, isFalse);

        // App resumes; first fresh post-resume snapshot carries an agent that
        // became blocked while backgrounded -> silently re-baselines for Inbox.
        final r3 = _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'p-bg',
                  state: AgentState.blocked,
                  since: '2026-12-06T09:10:00Z',
                ),
              ],
            ),
          ],
        );
        controller.ingestSnapshot(status: RoomStatus.ready, room: r3);
        expect(controller.isVisible, isFalse);

        // Subsequent live alert after resume DOES fire.
        final r4 = _room(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                _agent(
                  tab: 'p-bg',
                  state: AgentState.blocked,
                  since: '2026-12-06T09:10:00Z',
                ),
                _agent(
                  tab: 'p-live',
                  state: AgentState.error,
                  since: '2026-12-06T09:11:00Z',
                ),
              ],
            ),
          ],
        );
        controller.ingestSnapshot(status: RoomStatus.ready, room: r4);
        expect(controller.currentAlert?.targetKey, 'workstation-a:p-live');
      },
    );

    test(
      'RoomStatus.loading resets baseline and empty-since agents re-alert after recovery',
      () {
        final controller = InAppAlertController();
        addTearDown(controller.dispose);

        controller.ingestSnapshot(
          status: RoomStatus.ready,
          room: _room(
            nodes: const [RoomNode(name: 'workstation-a', status: NodeStatus.online)],
          ),
        );

        // Blocked agent with empty `since` alerts once.
        controller.ingestSnapshot(
          status: RoomStatus.ready,
          room: _room(
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  _agent(tab: 'p1', state: AgentState.blocked, since: ''),
                ],
              ),
            ],
          ),
        );
        expect(controller.currentAlert?.targetKey, 'workstation-a:p1');
        controller.dismiss();

        // Transitions to working -> prunes empty-since blocked key.
        controller.ingestSnapshot(
          status: RoomStatus.ready,
          room: _room(
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  _agent(tab: 'p1', state: AgentState.working, since: ''),
                ],
              ),
            ],
          ),
        );

        // Enters blocked again with empty `since` -> re-alerts!
        controller.ingestSnapshot(
          status: RoomStatus.ready,
          room: _room(
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  _agent(tab: 'p1', state: AgentState.blocked, since: ''),
                ],
              ),
            ],
          ),
        );
        expect(controller.currentAlert?.targetKey, 'workstation-a:p1');

        // RoomStatus.loading resets baseline (e.g. RoomController.init()).
        controller.ingestSnapshot(status: RoomStatus.loading, room: null);
        expect(controller.isVisible, isFalse);

        // First ready snapshot after loading re-seeds silently.
        controller.ingestSnapshot(
          status: RoomStatus.ready,
          room: _room(
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  _agent(
                    tab: 'p2',
                    state: AgentState.error,
                    since: '2026-12-06T09:15:00Z',
                  ),
                ],
              ),
            ],
          ),
        );
        expect(controller.isVisible, isFalse);
      },
    );
  });
}
