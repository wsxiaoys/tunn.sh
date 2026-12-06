// Headless cross-stack QA test for the real Flutter terminal stack:
//   NativeTunnDial -> DartSshTerminalRepository -> TunnCtrlClient ->
//   TerminalSessionController -> conduit_vt Terminal.
//
// Driven by `e2e/qaharness` via `make qa` (sets TUNN_QA_ENV=<out>/env.json and
// TUNN_DIAL_LIB=<repo>/bin/libtunn.so). Plain `test()` — no testWidgets, no
// FakeAsync.
import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:conduit/features/room/domain/room_client.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/domain/room_repository.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/data/dart_ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/data/tunn_dial_library.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter_test/flutter_test.dart';

class _QaEnv {
  const _QaEnv({
    required this.proxyHost,
    required this.proxyPort,
    required this.callerKeyPath,
    required this.nodeName,
    required this.muxer,
    required this.netProfile,
    required this.outDir,
  });

  final String proxyHost;
  final int proxyPort;
  final String callerKeyPath;
  final String nodeName;
  final String muxer;
  final String netProfile;
  final String outDir;

  /// Expected RTT for deadline math (`3s + 4*RTT`).
  Duration get expectedRtt => netProfile == 'slow'
      ? const Duration(milliseconds: 250)
      : Duration.zero;

  static _QaEnv? loadFromEnvironment() {
    final path = Platform.environment['TUNN_QA_ENV'];
    if (path == null || path.isEmpty) {
      return null;
    }
    final raw = jsonDecode(File(path).readAsStringSync()) as Map<String, dynamic>;
    final proxyAddr = raw['proxy_addr'] as String;
    final colon = proxyAddr.lastIndexOf(':');
    return _QaEnv(
      proxyHost: proxyAddr.substring(0, colon),
      proxyPort: int.parse(proxyAddr.substring(colon + 1)),
      callerKeyPath: raw['caller_key_path'] as String,
      nodeName: raw['node_name'] as String,
      muxer: raw['muxer'] as String,
      netProfile: raw['net_profile'] as String,
      outDir: raw['out_dir'] as String,
    );
  }
}

class _QaRoomRepository implements RoomRepository {
  _QaRoomRepository(this.identity, this.relay);

  final RoomIdentity identity;
  final RelayConfig relay;

  @override
  Future<RoomIdentity?> loadIdentity() async => identity;

  @override
  Future<RoomIdentity> createIdentity() async => identity;

  @override
  Future<void> clearIdentity() async {}

  @override
  Future<RelayConfig> loadRelay() async => relay;

  @override
  Future<void> saveRelay(RelayConfig config) async {}

  @override
  Future<bool?> loadPaired() async => null;

  @override
  Future<void> savePaired(bool paired) async {}

  @override
  Future<RoomInfo?> loadCachedRoom() async => null;

  @override
  Future<void> saveCachedRoom(RoomInfo? room) async {}
}

class _UnusedRoomClient implements RoomClient {
  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async => throw UnsupportedError('QA harness connects directly to the node');
}

class _EventLogger {
  _EventLogger(String outDir)
    : _file = File('$outDir/client_events.jsonl'),
      _outDir = outDir;

  final File _file;
  final String _outDir;

  void log(String event, String detail, {Map<String, Object?> extra = const {}}) {
    final entry = <String, Object?>{
      'ts': DateTime.now().toUtc().toIso8601String(),
      'event': event,
      'detail': detail,
      ...extra,
    };
    _file.writeAsStringSync('${jsonEncode(entry)}\n', mode: FileMode.append);
  }

  void dumpVt(String step, Terminal terminal) {
    final screen = activeScreenText(terminal);
    File('$_outDir/vt_dump_$step.txt').writeAsStringSync(screen);
  }
}

/// Returns the visible viewport rows of [terminal] (excluding scrollback).
String activeScreenText(Terminal terminal) {
  final buffer = terminal.buffer;
  final start = buffer.scrollBack;
  final out = StringBuffer();
  for (var i = 0; i < buffer.viewHeight; i++) {
    final idx = start + i;
    if (idx >= 0 && idx < buffer.lines.length) {
      out.writeln(buffer.lines[idx].getText().trimRight());
    }
  }
  return out.toString();
}

bool _hasOutputLine(String screen, String expected) {
  for (final line in screen.split('\n')) {
    if (line.trim() == expected) {
      return true;
    }
  }
  return false;
}

Future<void> _waitUntil(
  bool Function() predicate, {
  required Duration timeout,
  required String description,
  Duration poll = const Duration(milliseconds: 50),
}) async {
  final deadline = DateTime.now().add(timeout);
  while (DateTime.now().isBefore(deadline)) {
    if (predicate()) {
      return;
    }
    await Future<void>.delayed(poll);
  }
  if (!predicate()) {
    throw TimeoutException('Timed out after $timeout waiting for: $description');
  }
}

void main() {
  final env = _QaEnv.loadFromEnvironment();
  if (env == null) {
    test(
      'close-active-tab (skipped: TUNN_QA_ENV not set)',
      () {},
      skip: 'TUNN_QA_ENV not set',
    );
    return;
  }

  test('close-active-tab', () async {
    final log = _EventLogger(env.outDir);

    // Ensure libtunn.so is actually loaded via TUNN_DIAL_LIB so we exercise
    // NativeTunnDial rather than falling back silently.
    final dialLib = TunnDialLibrary.tryLoad();
    expect(
      dialLib,
      isNotNull,
      reason: 'TUNN_DIAL_LIB must load libtunn.so for NativeTunnDial',
    );

    final keyPem = File(env.callerKeyPath).readAsStringSync();
    final identity = RoomIdentity(
      privateKeyPem: keyPem,
      publicKeyOpenSsh: 'qa-caller',
      fingerprintSha256: '',
    );
    final relay = RelayConfig(host: env.proxyHost, port: env.proxyPort);

    final roomController = RoomController(
      _QaRoomRepository(identity, relay),
      _UnusedRoomClient(),
    );
    await roomController.init();
    final nodeHost = roomController.hostFor(
      RoomNode(name: env.nodeName, online: true),
    );

    RoomTarget? resolve(String id) {
      if (roomController.isRelayHost(id)) {
        return roomController.relayHost;
      }
      return null;
    }

    final repository = DartSshTerminalRepository(
      resolveBastionHost: resolve,
    );
    final session = TerminalSessionController(
      host: nodeHost,
      repository: repository,
      statePollInterval: const Duration(milliseconds: 500),
      // Disable silent auto-reconnect masking disconnects so any session drop
      // is observed immediately and cleanly.
      maxAutoReconnectAttempts: 0,
    );

    var lastStatus = session.status;
    var connectedOnce = false;
    var disconnectCount = 0;
    var observedTabs = false;
    var minTabCountAfterAttach = 999;

    void onControllerChange() {
      final st = session.status;
      if (st != lastStatus) {
        log.log(
          'status',
          '${lastStatus.name} -> ${st.name}',
          extra: {'from': lastStatus.name, 'to': st.name},
        );
        if (connectedOnce && st != TerminalConnectionStatus.connected) {
          disconnectCount += 1;
        }
        if (st == TerminalConnectionStatus.connected) {
          connectedOnce = true;
        }
        lastStatus = st;
      }
      if (session.isConnected && session.muxer.isNotEmpty) {
        final count = session.tabs.length;
        if (count > 0) {
          observedTabs = true;
        }
        if (observedTabs && count < minTabCountAfterAttach) {
          minTabCountAfterAttach = count;
        }
      }
    }

    session.addListener(onControllerChange);

    try {
      log.log(
        'step',
        'connect muxer=${env.muxer} net=${env.netProfile} proxy=${env.proxyHost}:${env.proxyPort}',
      );
      await session.connect();
      if (session.status == TerminalConnectionStatus.failed) {
        log.dumpVt('00_connect_failed', session.terminal);
        fail(
          'Initial connect failed:\n${activeScreenText(session.terminal).trim()}',
        );
      }
      await _waitUntil(
        () =>
            session.status == TerminalConnectionStatus.failed ||
            (session.isConnected &&
                session.muxer.isNotEmpty &&
                session.tabs.isNotEmpty),
        timeout: const Duration(seconds: 20),
        description: 'connected with live muxer state and Tab A',
      );
      if (session.status == TerminalConnectionStatus.failed) {
        log.dumpVt('00_connect_failed', session.terminal);
        fail(
          'Connect transitioned to failed:\n${activeScreenText(session.terminal).trim()}',
        );
      }

      final tabAId = (session.activeTab ?? session.tabs.first).id;
      log.log(
        'step',
        'attached tabA=$tabAId muxer=${session.muxer} tabs=${session.tabs.length}',
        extra: {
          'tab_a': tabAId,
          'muxer': session.muxer,
          'tab_count': session.tabs.length,
        },
      );

      // Step 1: send `echo TAB_A_MARK\n` and wait for TAB_A_MARK on screen.
      session.sendText('echo TAB_A_MARK\n');
      await _waitUntil(
        () => _hasOutputLine(activeScreenText(session.terminal), 'TAB_A_MARK'),
        timeout: const Duration(seconds: 15),
        description: 'TAB_A_MARK in conduit_vt screen',
      );
      log.dumpVt('01_tab_a', session.terminal);
      log.log('step', 'TAB_A_MARK observed on tabA=$tabAId');

      // Step 2: call newTab(), confirm focus switched to Tab B, send TAB_B_MARK.
      log.log('tab_action', 'newTab()');
      final created = await session.newTab();
      expect(created, isTrue, reason: 'newTab() must succeed');
      await _waitUntil(
        () =>
            session.tabs.length == 2 &&
            session.activeTab != null &&
            session.activeTab!.id != tabAId &&
            !TerminalSessionController.isPendingTabId(session.activeTab!.id),
        timeout: const Duration(seconds: 15),
        description: 'focus switched to Tab B (2 tabs total)',
      );
      final tabBId = session.activeTab!.id;
      log.log(
        'tab_action',
        'newTab() settled: tabB=$tabBId tabs=${session.tabs.length}',
        extra: {'tab_b': tabBId, 'tab_count': session.tabs.length},
      );

      // Give the newly attached shell a brief moment to initialize before sending.
      await Future<void>.delayed(const Duration(milliseconds: 300));
      session.sendText('echo TAB_B_MARK\n');
      await _waitUntil(
        () => _hasOutputLine(activeScreenText(session.terminal), 'TAB_B_MARK'),
        timeout: const Duration(seconds: 15),
        description: 'TAB_B_MARK in conduit_vt screen',
      );
      log.dumpVt('02_tab_b', session.terminal);
      log.log('step', 'TAB_B_MARK observed on tabB=$tabBId');

      // Step 3: closeTab(B) — closing the ACTIVE tab while Tab A survives.
      log.log('tab_action', 'closeTab($tabBId)');
      final closed = await session.closeTab(tabBId);
      log.log(
        'tab_action',
        'closeTab($tabBId) returned=$closed status=${session.status.name} tabs=${session.tabs.length} active=${session.activeTab?.id}',
        extra: {
          'returned': closed,
          'status': session.status.name,
          'tab_count': session.tabs.length,
          'active_tab': session.activeTab?.id,
        },
      );

      // Wait briefly for any async shell EOF / retarget to settle, then check
      // whether the session survived.
      final afterCloseDeadline =
          const Duration(seconds: 3) + env.expectedRtt * 4;
      final closeStart = DateTime.now();

      // Wait for retarget to Tab A (or early abort if session disconnected).
      await _waitUntil(
        () =>
            disconnectCount > 0 ||
            !session.isConnected ||
            (session.tabs.length == 1 && session.activeTab?.id == tabAId),
        timeout: afterCloseDeadline,
        description: 'retarget to Tab A after closeTab($tabBId)',
      );
      log.dumpVt('03_after_close_tab_b', session.terminal);

      if (disconnectCount > 0 || !session.isConnected) {
        log.log(
          'assert_fail',
          'session disconnected after closeTab($tabBId): status=${session.status.name} disconnectCount=$disconnectCount',
        );
        fail(
          'Session disconnected after closeTab($tabBId): '
          'status=${session.status.name}, disconnectCount=$disconnectCount',
        );
      }

      // Step 4: send `echo AFTER_CLOSE_OK\n` and assert within 3s + 4*RTT.
      // Give the retargeted PTY a short beat if the redraw is still streaming,
      // while staying inside the overall `3s + 4*RTT` budget.
      session.sendText('echo AFTER_CLOSE_OK\n');
      final remainingBudget =
          afterCloseDeadline - DateTime.now().difference(closeStart);
      final waitBudget = remainingBudget > const Duration(milliseconds: 500)
          ? remainingBudget
          : afterCloseDeadline;

      await _waitUntil(
        () =>
            disconnectCount > 0 ||
            !session.isConnected ||
            _hasOutputLine(
              activeScreenText(session.terminal),
              'AFTER_CLOSE_OK',
            ),
        timeout: waitBudget,
        description: 'AFTER_CLOSE_OK in conduit_vt within $afterCloseDeadline',
      );
      log.dumpVt('04_after_close_ok', session.terminal);

      final finalScreen = activeScreenText(session.terminal);
      log.log(
        'summary',
        'disconnectCount=$disconnectCount active=${session.activeTab?.id} tabs=${session.tabs.length} minTabs=$minTabCountAfterAttach',
        extra: {
          'disconnect_count': disconnectCount,
          'active_tab': session.activeTab?.id,
          'tab_a': tabAId,
          'tab_count': session.tabs.length,
          'min_tab_count': minTabCountAfterAttach,
          'has_after_close_ok': _hasOutputLine(finalScreen, 'AFTER_CLOSE_OK'),
          'has_tab_b_mark': finalScreen.contains('TAB_B_MARK'),
        },
      );

      expect(
        disconnectCount,
        0,
        reason: 'expected zero disconnects after initial connect',
      );
      expect(
        session.status,
        TerminalConnectionStatus.connected,
        reason: 'session must remain connected',
      );
      expect(
        session.activeTab?.id,
        tabAId,
        reason: 'active tab must converge back to Tab A ($tabAId)',
      );
      expect(
        session.tabs.length,
        1,
        reason: 'tab count must be 1 after closing Tab B',
      );
      expect(
        minTabCountAfterAttach,
        greaterThanOrEqualTo(1),
        reason: 'tab count must never drop to 0',
      );
      expect(
        _hasOutputLine(finalScreen, 'AFTER_CLOSE_OK'),
        isTrue,
        reason: 'AFTER_CLOSE_OK must appear in active conduit_vt screen',
      );
      expect(
        finalScreen.contains('TAB_B_MARK'),
        isFalse,
        reason: 'TAB_B_MARK must be absent from the active screen',
      );
    } on Object catch (err) {
      log.log('assert_fail', err.toString());
      rethrow;
    } finally {
      session.removeListener(onControllerChange);
      await session.disconnect();
      session.dispose();
      roomController.dispose();
    }
  }, timeout: const Timeout(Duration(minutes: 2)));
}
