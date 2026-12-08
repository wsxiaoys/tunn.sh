// Headless cross-stack QA test suite for the real Flutter terminal stack:
//   NativeTunnDial -> DartSshTerminalRepository -> TunnCtrlClient ->
//   TerminalSessionController -> conduit_vt Terminal.
//
// Driven by `e2e/qaharness` via `make qa` (sets TUNN_QA_ENV=<out>/env.json,
// TUNN_DIAL_LIB=<repo>/bin/libtunn.so, and optionally QA_SCENARIOS=<csv>).
// Plain `test()` — no testWidgets, no FakeAsync.
import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:math';

import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_repository.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/data/dart_ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

const _allScenarios = <String>[
  'attach',
  'new-tab',
  'switch-tab-replay',
  'close-active-tab',
  'ctrl-recover',
  'direct-roam-under-load',
  'direct-silent-roam-ctrl-probe',
  'direct-to-relay-failover',
  'relay-blackhole-to-direct',
  'relay-to-direct-upgrade',
  'relay-first-punch-carryover',
  'multi-session-relay-pool',
  'node-relay-fault',
  'node-daemon-restart',
  'path-switch-under-load',
  'peer-relay-failover',
  'linkdown-ctrl-guard-and-reconnect',
  'throttle-backpressure-ctrl-liveness',
  'inflight-tab-op-during-roam',
  'mid-handshake-connect-fault',
  'dual-client-same-muxer',
  'relay-server-restart',
  'tcp-rst-vs-fin-recovery',
  'chaos',
];

bool _includeKnownBugs() =>
    Platform.environment['QA_INCLUDE_KNOWN_BUGS']?.trim() == '1';

const _validTunnelRouteKinds = <String>{
  TunnelRouteKind.direct,
  TunnelRouteKind.directWan,
  TunnelRouteKind.peerRelay,
  TunnelRouteKind.relay,
};

class _QaEnv {
  const _QaEnv({
    required this.proxyHost,
    required this.proxyPort,
    required this.callerKeyPath,
    required this.nodeName,
    required this.muxer,
    required this.netProfile,
    required this.faultCtrlUrl,
    required this.outDir,
  });

  final String proxyHost;
  final int proxyPort;
  final String callerKeyPath;
  final String nodeName;
  final String muxer;
  final String netProfile;
  final String faultCtrlUrl;
  final String outDir;

  /// Expected RTT for deadline math (`3s + 4*RTT`).
  Duration get expectedRtt => netProfile == 'slow'
      ? const Duration(milliseconds: 250)
      : Duration.zero;

  Duration get responseBudget =>
      const Duration(seconds: 3) + expectedRtt * 4;

  static _QaEnv? loadFromEnvironment() {
    final path = Platform.environment['TUNN_QA_ENV'];
    if (path == null || path.isEmpty) {
      return null;
    }
    final raw =
        jsonDecode(File(path).readAsStringSync()) as Map<String, dynamic>;
    final proxyAddr = raw['proxy_addr'] as String;
    final colon = proxyAddr.lastIndexOf(':');
    return _QaEnv(
      proxyHost: proxyAddr.substring(0, colon),
      proxyPort: int.parse(proxyAddr.substring(colon + 1)),
      callerKeyPath: raw['caller_key_path'] as String,
      nodeName: raw['node_name'] as String,
      muxer: raw['muxer'] as String,
      netProfile: raw['net_profile'] as String,
      faultCtrlUrl: (raw['fault_ctrl_url'] as String?) ?? '',
      outDir: raw['out_dir'] as String,
    );
  }
}

List<String> _selectedScenarios() {
  final raw = Platform.environment['QA_SCENARIOS']?.trim() ?? '';
  if (raw.isEmpty) {
    return _allScenarios;
  }
  final parsed = raw
      .split(',')
      .map((entry) => entry.trim())
      .where((entry) => entry.isNotEmpty)
      .toList();
  return parsed.isEmpty ? _allScenarios : parsed;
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
  }) async =>
      throw UnsupportedError('QA harness connects directly to the node');
}

class _EventLogger {
  _EventLogger(String outDir)
    : _file = File('$outDir/client_events.jsonl'),
      _outDir = outDir;

  final File _file;
  final String _outDir;
  final List<TerminalEvent> events = <TerminalEvent>[];

  void log(
    String event,
    String detail, {
    Map<String, Object?> extra = const {},
  }) {
    final entry = <String, Object?>{
      'ts': DateTime.now().toUtc().toIso8601String(),
      'event': event,
      'detail': detail,
      ...extra,
    };
    _file.writeAsStringSync('${jsonEncode(entry)}\n', mode: FileMode.append);
  }

  void recordTerminalEvent(TerminalEvent event) {
    events.add(event);
    _file.writeAsStringSync(
      '${jsonEncode(event.toJson())}\n',
      mode: FileMode.append,
    );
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

/// Shell command that PRINTS [marker] while the ECHOED command line never
/// contains the contiguous marker (bash concatenates the adjacent quoted
/// halves). This keeps a substring VT check from being satisfied by the
/// command echo rather than the shell's output.
String _echoMarker(String marker) {
  final mid = marker.length ~/ 2;
  return 'echo "${marker.substring(0, mid)}""${marker.substring(mid)}"\n';
}

/// Checks whether [marker] appears anywhere in the visible VT [screen].
///
/// Uses a substring check instead of exact line equality because muxer chrome
/// (e.g. tuios dock/rail, herdr sidebar) can share the same VT row as shell
/// output. Markers are sent via [_echoMarker] so the echoed command line never
/// contains the contiguous marker.
bool _vtHasMarker(String screen, String marker) => screen.contains(marker);

void _assertTerminalBufferSane(Terminal terminal, {required String context}) {
  final buffer = terminal.buffer;
  expect(
    buffer.viewHeight,
    greaterThan(0),
    reason: '$context: viewHeight must be positive',
  );
  expect(
    buffer.scrollBack,
    greaterThanOrEqualTo(0),
    reason: '$context: scrollBack must be non-negative',
  );
  expect(
    buffer.lines.length,
    greaterThan(0),
    reason: '$context: buffer.lines must be non-empty',
  );
  expect(
    buffer.scrollBack,
    lessThan(buffer.lines.length),
    reason: '$context: scrollBack must stay within buffer.lines',
  );
  expect(
    buffer.cursorY,
    inInclusiveRange(0, buffer.viewHeight - 1),
    reason: '$context: cursorY must stay within viewport height',
  );
  expect(
    buffer.cursorX,
    greaterThanOrEqualTo(0),
    reason: '$context: cursorX must be non-negative',
  );
  // Ensure active screen reads cleanly without index errors.
  activeScreenText(terminal);
}

Future<void> _waitUntilDeadline(
  bool Function() predicate, {
  required DateTime deadline,
  required String description,
  Duration poll = const Duration(milliseconds: 50),
}) async {
  while (DateTime.now().isBefore(deadline)) {
    if (predicate()) {
      return;
    }
    await Future<void>.delayed(poll);
  }
  if (!predicate()) {
    throw TimeoutException(
      'Timed out at ${DateTime.now().toUtc().toIso8601String()} waiting for: $description',
    );
  }
}

Future<void> _waitUntil(
  bool Function() predicate, {
  required Duration timeout,
  required String description,
  Duration poll = const Duration(milliseconds: 50),
}) => _waitUntilDeadline(
  predicate,
  deadline: DateTime.now().add(timeout),
  description: description,
  poll: poll,
);

Future<Map<String, dynamic>> _postFaultJson(
  String baseUrl,
  String path, [
  Map<String, Object?>? body,
]) async {
  final client = HttpClient();
  try {
    final normalizedBase = baseUrl.endsWith('/')
        ? baseUrl.substring(0, baseUrl.length - 1)
        : baseUrl;
    final uri = Uri.parse('$normalizedBase$path');
    final request = await client.postUrl(uri);
    request.headers.contentType = ContentType.json;
    if (body != null) {
      request.write(jsonEncode(body));
    }
    final response = await request.close();
    final responseBody = await response.transform(utf8.decoder).join();
    if (response.statusCode < 200 || response.statusCode >= 300) {
      throw HttpException(
        'POST $uri returned ${response.statusCode}: $responseBody',
        uri: uri,
      );
    }
    if (responseBody.trim().isEmpty) {
      return const <String, dynamic>{};
    }
    final decoded = jsonDecode(responseBody);
    return decoded is Map<String, dynamic>
        ? decoded
        : const <String, dynamic>{};
  } finally {
    client.close(force: true);
  }
}

Future<Map<String, dynamic>> _getFaultJson(
  String baseUrl,
  String path,
) async {
  final client = HttpClient();
  try {
    final normalizedBase = baseUrl.endsWith('/')
        ? baseUrl.substring(0, baseUrl.length - 1)
        : baseUrl;
    final uri = Uri.parse('$normalizedBase$path');
    final request = await client.getUrl(uri);
    final response = await request.close();
    final responseBody = await response.transform(utf8.decoder).join();
    if (response.statusCode < 200 || response.statusCode >= 300) {
      throw HttpException(
        'GET $uri returned ${response.statusCode}: $responseBody',
        uri: uri,
      );
    }
    return jsonDecode(responseBody) as Map<String, dynamic>;
  } finally {
    client.close(force: true);
  }
}

int _udpDroppedTotal(Map<String, dynamic> status) =>
    ((status['dropped_c2s'] as num?)?.toInt() ?? 0) +
    ((status['dropped_s2c'] as num?)?.toInt() ?? 0);

int _udpTotalFlows(Map<String, dynamic> status) =>
    (status['total_flows'] as num?)?.toInt() ?? 0;

String _baseNetProfile(String netProfile) =>
    (netProfile == 'clean' || netProfile == 'slow') ? netProfile : 'clean';

Future<void> _bestEffortResetFaults(
  String faultCtrlUrl, {
  String? tcpProfile,
  bool restoreSlowUdp = false,
}) async {
  if (faultCtrlUrl.isEmpty) {
    return;
  }
  try {
    await _postFaultJson(faultCtrlUrl, '/udp/clean');
  } catch (_) {}
  if (restoreSlowUdp) {
    try {
      await _postFaultJson(
        faultCtrlUrl,
        '/udp/impair',
        <String, Object?>{'delay_ms': 60, 'jitter_ms': 20, 'loss_pct': 0},
      );
    } catch (_) {}
  }
  if (tcpProfile != null) {
    try {
      await _postFaultJson(
        faultCtrlUrl,
        '/profile',
        <String, Object?>{'profile': tcpProfile},
      );
    } catch (_) {}
  }
}

class _QaSessionHarness {
  _QaSessionHarness._({
    required this.log,
    required this.roomController,
    required this.session,
    required this.scenario,
  }) : _lastStatus = session.status {
    session.addListener(_onControllerChange);
  }

  final _EventLogger log;
  final RoomController roomController;
  final TerminalSessionController session;
  final String scenario;

  TerminalConnectionStatus _lastStatus;
  bool _connectedOnce = false;
  bool _observedTabs = false;
  int disconnectCount = 0;
  int minTabCountAfterAttach = 999;

  void _onControllerChange() {
    final st = session.status;
    if (st != _lastStatus) {
      log.log(
        'status',
        '[$scenario] ${_lastStatus.name} -> ${st.name}',
        extra: {
          'scenario': scenario,
          'from': _lastStatus.name,
          'to': st.name,
        },
      );
      if (_connectedOnce && st != TerminalConnectionStatus.connected) {
        disconnectCount += 1;
      }
      if (st == TerminalConnectionStatus.connected) {
        _connectedOnce = true;
      }
      _lastStatus = st;
    }
    if (session.isConnected && session.muxer.isNotEmpty) {
      final count = session.tabs.length;
      if (count > 0) {
        _observedTabs = true;
      }
      if (_observedTabs && count < minTabCountAfterAttach) {
        minTabCountAfterAttach = count;
      }
    }
  }

  static Future<_QaSessionHarness> open(
    _QaEnv env, {
    required String scenario,
    String? nodeName,
    int maxAutoReconnectAttempts = 0,
    Duration statePollInterval = const Duration(milliseconds: 500),
  }) async {
    final targetNodeName = nodeName ?? env.nodeName;
    final log = _EventLogger(env.outDir);

    // Ensure libtunn.so is loaded via TUNN_DIAL_LIB.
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
      RoomNode(name: targetNodeName, online: true),
    );

    RoomTarget? resolve(String id) {
      if (roomController.isRelayHost(id)) {
        return roomController.relayHost;
      }
      return null;
    }

    final repository = DartSshTerminalRepository(
      resolveBastionHost: resolve,
      eventSink: log.recordTerminalEvent,
    );
    final session = TerminalSessionController(
      host: nodeHost,
      repository: repository,
      statePollInterval: statePollInterval,
      // Disable silent auto-reconnect masking disconnects so any session drop
      // is observed immediately and cleanly.
      maxAutoReconnectAttempts: maxAutoReconnectAttempts,
      eventSink: log.recordTerminalEvent,
    );

    final harness = _QaSessionHarness._(
      log: log,
      roomController: roomController,
      session: session,
      scenario: scenario,
    );

    try {
      log.log(
        'step',
        '[$scenario] connect muxer=${env.muxer} net=${env.netProfile} proxy=${env.proxyHost}:${env.proxyPort}',
        extra: {'scenario': scenario},
      );
      await session.connect();
      if (session.status == TerminalConnectionStatus.failed) {
        log.dumpVt('0_${scenario}_connect_failed', session.terminal);
        fail(
          '[$scenario] Initial connect failed:\n'
          '${activeScreenText(session.terminal).trim()}',
        );
      }
      await _waitUntil(
        () =>
            session.status == TerminalConnectionStatus.failed ||
            (session.isConnected &&
                session.muxer.isNotEmpty &&
                session.tabs.isNotEmpty),
        timeout: const Duration(seconds: 20),
        description: '[$scenario] connected with live muxer state and initial tab',
      );
      if (session.status == TerminalConnectionStatus.failed) {
        log.dumpVt('0_${scenario}_connect_failed', session.terminal);
        fail(
          '[$scenario] Connect transitioned to failed:\n'
          '${activeScreenText(session.terminal).trim()}',
        );
      }

      // Explicitly assert NativeTunnDial was actually selected and used (not a
      // silent fallback to bastion/ssh transport). NativeTunnDial receives the
      // bridge's winning route as a pushed event over its Dart_Port; allow up
      // to 5s for the first ready status before asserting.
      final routeDeadline = DateTime.now().add(const Duration(seconds: 5));
      while (session.tunnelRoute == null &&
          DateTime.now().isBefore(routeDeadline)) {
        await Future<void>.delayed(const Duration(milliseconds: 50));
      }
      expect(
        session.tunnelRoute,
        isNotNull,
        reason:
            '[$scenario] NativeTunnDial must be used (tunnelRoute was null; '
            'session may have fallen back to bastion/ssh transport)',
      );
      expect(
        _validTunnelRouteKinds.contains(session.tunnelRoute!.kind),
        isTrue,
        reason:
            '[$scenario] tunnelRoute.kind must be a valid TunnelRouteKind '
            '(got "${session.tunnelRoute!.kind}")',
      );
      final linkEvents = log.events.where((e) => e.kind == 'link').toList();
      expect(
        linkEvents.any((e) {
          final route = e.fields['route'];
          return route is String && _validTunnelRouteKinds.contains(route);
        }),
        isTrue,
        reason:
            '[$scenario] TerminalEventSink must observe a structured `link` '
            'event with a valid TunnelRouteKind route',
      );

      // Wait for the attached muxer/shell to paint its initial viewport before
      // sending commands (with pushed route status, open() otherwise returns
      // ~50ms after connect before slower muxers like tuios attach stdin).
      await _waitUntil(
        () => activeScreenText(session.terminal).trim().isNotEmpty,
        timeout: const Duration(seconds: 5),
        description: '[$scenario] initial terminal output on attach',
      );
      await Future<void>.delayed(const Duration(milliseconds: 300));

      final initialTabId = (session.activeTab ?? session.tabs.first).id;
      log.log(
        'step',
        '[$scenario] attached tab=$initialTabId muxer=${session.muxer} '
            'tabs=${session.tabs.length} route=${session.tunnelRoute!.kind}',
        extra: {
          'scenario': scenario,
          'tab': initialTabId,
          'muxer': session.muxer,
          'tab_count': session.tabs.length,
          'route': session.tunnelRoute!.kind,
        },
      );
      return harness;
    } catch (_) {
      await harness.close();
      rethrow;
    }
  }

  Future<void> cleanupTabIfPresent(String? tabId) async {
    if (tabId == null || !session.isConnected) {
      return;
    }
    if (!session.tabs.any((t) => t.id == tabId)) {
      return;
    }
    try {
      await session.closeTab(tabId);
      await _waitUntil(
        () => !session.isConnected || session.tabs.every((t) => t.id != tabId),
        timeout: const Duration(seconds: 5),
        description: '[$scenario] cleanup closeTab($tabId)',
      );
    } catch (_) {
      // Best-effort cleanup so a prior scenario leaves the shared muxer tidy.
    }
  }

  Future<void> close() async {
    session.removeListener(_onControllerChange);
    await session.disconnect();
    session.dispose();
    roomController.dispose();
  }
}

void main() {
  final env = _QaEnv.loadFromEnvironment();
  if (env == null) {
    test(
      'terminal_qa_test (skipped: TUNN_QA_ENV not set)',
      () {},
      skip: 'TUNN_QA_ENV not set',
    );
    return;
  }

  final selected = _selectedScenarios();
  final unknown = selected
      .where((name) => !_allScenarios.contains(name))
      .toList();
  if (unknown.isNotEmpty) {
    test('qa-scenarios-validation', () {
      fail(
        'Unknown QA_SCENARIOS: ${unknown.join(', ')} '
        '(supported: ${_allScenarios.join(', ')})',
      );
    });
  }

  // Scenario 1: attach
  if (selected.contains('attach')) {
    test('attach', () async {
      final harness = await _QaSessionHarness.open(env, scenario: 'attach');
      final session = harness.session;
      final log = harness.log;
      try {
        final budget = env.responseBudget;
        final t0 = DateTime.now();
        final deadline = t0.add(budget);
        session.sendText(_echoMarker('ATTACH_OK'));
        await _waitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              _vtHasMarker(activeScreenText(session.terminal), 'ATTACH_OK'),
          deadline: deadline,
          description: 'ATTACH_OK in conduit_vt within $budget',
        );
        log.dumpVt('1_attach_ok', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[attach] disconnectCount=${harness.disconnectCount} '
              'has_attach_ok=${_vtHasMarker(screen, 'ATTACH_OK')}',
          extra: {
            'scenario': 'attach',
            'disconnect_count': harness.disconnectCount,
            'has_attach_ok': _vtHasMarker(screen, 'ATTACH_OK'),
          },
        );

        expect(
          harness.disconnectCount,
          0,
          reason: 'expected zero disconnects during attach',
        );
        expect(
          session.status,
          TerminalConnectionStatus.connected,
          reason: 'session must remain connected',
        );
        expect(
          _vtHasMarker(screen, 'ATTACH_OK'),
          isTrue,
          reason: 'ATTACH_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_attach', session.terminal);
        log.log('assert_fail', '[attach] $err', extra: {'scenario': 'attach'});
        rethrow;
      } finally {
        await harness.close();
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 2: new-tab
  if (selected.contains('new-tab')) {
    test('new-tab', () async {
      final harness = await _QaSessionHarness.open(env, scenario: 'new-tab');
      final session = harness.session;
      final log = harness.log;
      String? tabBId;
      try {
        final tabAId = (session.activeTab ?? session.tabs.first).id;
        final initialCount = session.tabs.length;

        log.log('tab_action', '[new-tab] newTab()', extra: {'scenario': 'new-tab'});
        final created = await session.newTab();
        expect(created, isTrue, reason: 'newTab() must succeed');
        await _waitUntil(
          () =>
              session.tabs.length == 2 &&
              session.activeTab != null &&
              session.activeTab!.id != tabAId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'controller auto-switched to settled Tab B (2 tabs total)',
        );
        tabBId = session.activeTab!.id;

        await Future<void>.delayed(const Duration(milliseconds: 300));
        session.sendText(_echoMarker('NEW_TAB_B_MARK'));
        await _waitUntil(
          () => _vtHasMarker(
            activeScreenText(session.terminal),
            'NEW_TAB_B_MARK',
          ),
          timeout: const Duration(seconds: 15),
          description: 'NEW_TAB_B_MARK in conduit_vt screen',
        );
        log.dumpVt('2_new_tab_b', session.terminal);

        // Verify the latest muxer state_applied event agrees on tab count == 2.
        final ctrlStateEvents = log.events
            .where(
              (e) =>
                  e.kind == 'state_applied' &&
                  e.fields['source'] == 'ctrl',
            )
            .toList();
        expect(
          ctrlStateEvents,
          isNotEmpty,
          reason: 'expected live ctrl state_applied events',
        );
        final latestCtrlTabCount = ctrlStateEvents.last.fields['tab_count'];

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[new-tab] initial=$initialCount tabs=${session.tabs.length} '
              'active=$tabBId ctrlTabCount=$latestCtrlTabCount',
          extra: {
            'scenario': 'new-tab',
            'initial_tab_count': initialCount,
            'tab_count': session.tabs.length,
            'tab_b': tabBId,
            'ctrl_tab_count': latestCtrlTabCount,
          },
        );

        expect(harness.disconnectCount, 0);
        expect(session.tabs.length, 2, reason: '[N] tab count must be 2');
        expect(
          latestCtrlTabCount,
          session.tabs.length,
          reason: 'tab count must match muxer ground truth',
        );
        expect(
          session.activeTab?.id,
          tabBId,
          reason: 'controller must be focused on Tab B',
        );
        expect(
          TerminalSessionController.isPendingTabId(tabBId),
          isFalse,
          reason: 'Tab B id must be settled (not pending)',
        );
        expect(
          _vtHasMarker(screen, 'NEW_TAB_B_MARK'),
          isTrue,
          reason: 'NEW_TAB_B_MARK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_new-tab', session.terminal);
        log.log('assert_fail', '[new-tab] $err', extra: {'scenario': 'new-tab'});
        rethrow;
      } finally {
        await harness.cleanupTabIfPresent(tabBId);
        await harness.close();
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 3: switch-tab-replay
  if (selected.contains('switch-tab-replay')) {
    test('switch-tab-replay', () async {
      final harness = await _QaSessionHarness.open(
        env,
        scenario: 'switch-tab-replay',
      );
      final session = harness.session;
      final log = harness.log;
      String? tabBId;
      try {
        final tabAId = (session.activeTab ?? session.tabs.first).id;

        // Mark Tab A.
        session.sendText(_echoMarker('A_MARK'));
        await _waitUntil(
          () => _vtHasMarker(activeScreenText(session.terminal), 'A_MARK'),
          timeout: const Duration(seconds: 15),
          description: 'A_MARK on Tab A',
        );
        log.dumpVt('3_tab_a', session.terminal);
        _assertTerminalBufferSane(session.terminal, context: 'initial Tab A');

        // Create and mark Tab B.
        final created = await session.newTab();
        expect(created, isTrue, reason: 'newTab() must succeed');
        await _waitUntil(
          () =>
              session.tabs.length == 2 &&
              session.activeTab != null &&
              session.activeTab!.id != tabAId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'focus switched to Tab B',
        );
        tabBId = session.activeTab!.id;

        await Future<void>.delayed(const Duration(milliseconds: 300));
        session.sendText(_echoMarker('B_MARK'));
        await _waitUntil(
          () => _vtHasMarker(activeScreenText(session.terminal), 'B_MARK'),
          timeout: const Duration(seconds: 15),
          description: 'B_MARK on Tab B',
        );
        log.dumpVt('3_tab_b', session.terminal);
        _assertTerminalBufferSane(session.terminal, context: 'initial Tab B');

        // Switch B -> A.
        log.log(
          'tab_action',
          '[switch-tab-replay] selectTab($tabAId) (B -> A)',
          extra: {'scenario': 'switch-tab-replay', 'target': tabAId},
        );
        final switchedToA = await session.selectTab(tabAId);
        expect(switchedToA, isTrue, reason: 'selectTab(tabA) must succeed');
        await _waitUntil(
          () {
            final screen = activeScreenText(session.terminal);
            return session.activeTab?.id == tabAId &&
                _vtHasMarker(screen, 'A_MARK') &&
                !screen.contains('B_MARK');
          },
          timeout: const Duration(seconds: 15),
          description: 'B -> A replay shows A_MARK and hides B_MARK',
        );
        log.dumpVt('3_switch_b_to_a', session.terminal);
        _assertTerminalBufferSane(session.terminal, context: 'after B -> A');
        final screenA = activeScreenText(session.terminal);
        expect(_vtHasMarker(screenA, 'A_MARK'), isTrue);
        expect(screenA.contains('B_MARK'), isFalse);

        // Switch A -> B.
        log.log(
          'tab_action',
          '[switch-tab-replay] selectTab($tabBId) (A -> B)',
          extra: {'scenario': 'switch-tab-replay', 'target': tabBId},
        );
        final switchedToB = await session.selectTab(tabBId);
        expect(switchedToB, isTrue, reason: 'selectTab(tabB) must succeed');
        await _waitUntil(
          () {
            final screen = activeScreenText(session.terminal);
            return session.activeTab?.id == tabBId &&
                _vtHasMarker(screen, 'B_MARK') &&
                !screen.contains('A_MARK');
          },
          timeout: const Duration(seconds: 15),
          description: 'A -> B replay shows B_MARK and hides A_MARK',
        );
        log.dumpVt('3_switch_a_to_b', session.terminal);
        _assertTerminalBufferSane(session.terminal, context: 'after A -> B');
        final screenB = activeScreenText(session.terminal);
        expect(_vtHasMarker(screenB, 'B_MARK'), isTrue);
        expect(screenB.contains('A_MARK'), isFalse);

        log.log(
          'summary',
          '[switch-tab-replay] B->A->B verified disconnectCount=${harness.disconnectCount}',
          extra: {
            'scenario': 'switch-tab-replay',
            'tab_a': tabAId,
            'tab_b': tabBId,
            'disconnect_count': harness.disconnectCount,
          },
        );
        expect(harness.disconnectCount, 0);
        expect(session.status, TerminalConnectionStatus.connected);
      } on Object catch (err) {
        log.dumpVt('FAIL_switch-tab-replay', session.terminal);
        log.log(
          'assert_fail',
          '[switch-tab-replay] $err',
          extra: {'scenario': 'switch-tab-replay'},
        );
        rethrow;
      } finally {
        await harness.cleanupTabIfPresent(tabBId);
        await harness.close();
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 4: close-active-tab
  if (selected.contains('close-active-tab')) {
    test('close-active-tab', () async {
      final harness = await _QaSessionHarness.open(
        env,
        scenario: 'close-active-tab',
      );
      final session = harness.session;
      final log = harness.log;
      String? tabBId;
      try {
        final tabAId = (session.activeTab ?? session.tabs.first).id;

        // Step 1: send `echo TAB_A_MARK\n` and wait for TAB_A_MARK on screen.
        session.sendText(_echoMarker('TAB_A_MARK'));
        await _waitUntil(
          () => _vtHasMarker(activeScreenText(session.terminal), 'TAB_A_MARK'),
          timeout: const Duration(seconds: 15),
          description: 'TAB_A_MARK in conduit_vt screen',
        );
        log.dumpVt('4_01_tab_a', session.terminal);
        log.log(
          'step',
          '[close-active-tab] TAB_A_MARK observed on tabA=$tabAId',
          extra: {'scenario': 'close-active-tab'},
        );

        // Step 2: call newTab(), confirm focus switched to Tab B, send TAB_B_MARK.
        log.log(
          'tab_action',
          '[close-active-tab] newTab()',
          extra: {'scenario': 'close-active-tab'},
        );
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
        tabBId = session.activeTab!.id;
        log.log(
          'tab_action',
          '[close-active-tab] newTab() settled: tabB=$tabBId tabs=${session.tabs.length}',
          extra: {
            'scenario': 'close-active-tab',
            'tab_b': tabBId,
            'tab_count': session.tabs.length,
          },
        );

        // Give the newly attached shell a brief moment to initialize before sending.
        await Future<void>.delayed(const Duration(milliseconds: 300));
        session.sendText(_echoMarker('TAB_B_MARK'));
        await _waitUntil(
          () => _vtHasMarker(activeScreenText(session.terminal), 'TAB_B_MARK'),
          timeout: const Duration(seconds: 15),
          description: 'TAB_B_MARK in conduit_vt screen',
        );
        log.dumpVt('4_02_tab_b', session.terminal);
        log.log(
          'step',
          '[close-active-tab] TAB_B_MARK observed on tabB=$tabBId',
          extra: {'scenario': 'close-active-tab'},
        );

        // Step 3: closeTab(B) — closing the ACTIVE tab while Tab A survives.
        log.log(
          'tab_action',
          '[close-active-tab] closeTab($tabBId)',
          extra: {'scenario': 'close-active-tab'},
        );
        final closed = await session.closeTab(tabBId);
        log.log(
          'tab_action',
          '[close-active-tab] closeTab($tabBId) returned=$closed '
              'status=${session.status.name} tabs=${session.tabs.length} '
              'active=${session.activeTab?.id}',
          extra: {
            'scenario': 'close-active-tab',
            'returned': closed,
            'status': session.status.name,
            'tab_count': session.tabs.length,
            'active_tab': session.activeTab?.id,
          },
        );

        // Wait for retarget to Tab A (or early abort if session disconnected).
        final retargetBudget = env.responseBudget;
        await _waitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tabs.length == 1 && session.activeTab?.id == tabAId),
          timeout: retargetBudget,
          description: 'retarget to Tab A after closeTab($tabBId)',
        );
        log.dumpVt('4_03_after_close_tab_b', session.terminal);

        if (harness.disconnectCount > 0 || !session.isConnected) {
          log.log(
            'assert_fail',
            '[close-active-tab] session disconnected after closeTab($tabBId): '
                'status=${session.status.name} disconnectCount=${harness.disconnectCount}',
            extra: {'scenario': 'close-active-tab'},
          );
          fail(
            'Session disconnected after closeTab($tabBId): '
            'status=${session.status.name}, disconnectCount=${harness.disconnectCount}',
          );
        }

        // Step 4: send `echo AFTER_CLOSE_OK\n` and measure the `3s + 4*RTT`
        // budget strictly from the instant `sendText` is called.
        final afterCloseBudget = env.responseBudget;
        final t0 = DateTime.now();
        final afterCloseDeadline = t0.add(afterCloseBudget);
        session.sendText(_echoMarker('AFTER_CLOSE_OK'));

        await _waitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              _vtHasMarker(
                activeScreenText(session.terminal),
                'AFTER_CLOSE_OK',
              ),
          deadline: afterCloseDeadline,
          description: 'AFTER_CLOSE_OK in conduit_vt within $afterCloseBudget',
        );
        log.dumpVt('4_04_after_close_ok', session.terminal);

        final finalScreen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[close-active-tab] disconnectCount=${harness.disconnectCount} '
              'active=${session.activeTab?.id} tabs=${session.tabs.length} '
              'minTabs=${harness.minTabCountAfterAttach}',
          extra: {
            'scenario': 'close-active-tab',
            'disconnect_count': harness.disconnectCount,
            'active_tab': session.activeTab?.id,
            'tab_a': tabAId,
            'tab_count': session.tabs.length,
            'min_tab_count': harness.minTabCountAfterAttach,
            'has_after_close_ok': _vtHasMarker(finalScreen, 'AFTER_CLOSE_OK'),
            'has_tab_b_mark': finalScreen.contains('TAB_B_MARK'),
          },
        );

        expect(
          harness.disconnectCount,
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
          harness.minTabCountAfterAttach,
          greaterThanOrEqualTo(1),
          reason: 'tab count must never drop to 0',
        );
        expect(
          _vtHasMarker(finalScreen, 'AFTER_CLOSE_OK'),
          isTrue,
          reason: 'AFTER_CLOSE_OK must appear in active conduit_vt screen',
        );
        expect(
          finalScreen.contains('TAB_B_MARK'),
          isFalse,
          reason: 'TAB_B_MARK must be absent from the active screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_close-active-tab', session.terminal);
        log.log(
          'assert_fail',
          '[close-active-tab] $err',
          extra: {'scenario': 'close-active-tab'},
        );
        rethrow;
      } finally {
        await harness.cleanupTabIfPresent(tabBId);
        await harness.close();
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 5: ctrl-recover
  if (selected.contains('ctrl-recover')) {
    test('ctrl-recover', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason: 'env.json must provide fault_ctrl_url for ctrl-recover',
      );
      // Preserve the configured base profile (`clean` or `slow`); only fall
      // back to `clean` if the harness was started with `drop`/`blackhole`
      // (which would reject the initial connection before mid-session fault
      // injection).
      final baseProfile = _baseNetProfile(env.netProfile);
      await _bestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
      // Keep maxAutoReconnectAttempts: 0 so recovery must come from the
      // embedded dial resume engine + TunnCtrlChannel's own backoff/re-open,
      // not a silent SSH session teardown/reconnect.
      final harness = await _QaSessionHarness.open(
        env,
        scenario: 'ctrl-recover',
      );
      final session = harness.session;
      final log = harness.log;
      try {
        session.sendText(_echoMarker('PRE_FAULT_OK'));
        await _waitUntil(
          () =>
              _vtHasMarker(activeScreenText(session.terminal), 'PRE_FAULT_OK'),
          timeout: const Duration(seconds: 15),
          description: 'PRE_FAULT_OK before fault injection',
        );
        log.dumpVt('5_01_pre_fault', session.terminal);

        final routeBefore = session.tunnelRoute?.kind;
        final udpBefore = await _getFaultJson(env.faultCtrlUrl, '/udp/status');
        final droppedBefore = _udpDroppedTotal(udpBefore);

        final faultEventIndex = log.events.length;
        log.log(
          'step',
          '[ctrl-recover] injecting 8s TCP+UDP blackhole + TCP drop via '
              '${env.faultCtrlUrl} (route=$routeBefore)',
          extra: {'scenario': 'ctrl-recover', 'route': routeBefore},
        );
        await _postFaultJson(env.faultCtrlUrl, '/profile', <String, Object?>{
          'profile': 'blackhole',
          'duration_ms': 8000,
        });
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all', 'duration_ms': 8000},
        );
        await _postFaultJson(env.faultCtrlUrl, '/drop');

        // Wait for the 8s blackhole window to elapse so recovery checks cannot
        // match pre-blackhole state.
        await Future<void>.delayed(const Duration(milliseconds: 8500));
        final udpAfter = await _getFaultJson(env.faultCtrlUrl, '/udp/status');
        final droppedAfter = _udpDroppedTotal(udpAfter);
        if (routeBefore == TunnelRouteKind.direct) {
          expect(
            droppedAfter,
            greaterThan(droppedBefore),
            reason:
                '8s UDP all-blackhole must drop live direct datagrams '
                '(before=$droppedBefore, after=$droppedAfter, udp=$udpAfter)',
          );
        }
        final postBlackholeIndex = log.events.length;
        session.refreshState();

        bool hasCtrlRecovered() => log.events
            .skip(faultEventIndex)
            .any((e) => e.kind == 'ctrl_recovered');

        bool hasPostBlackholeCtrlSuccess() => log.events
            .skip(postBlackholeIndex)
            .any(
              (e) =>
                  (e.kind == 'ctrl_req' &&
                      (e.fields['op'] == 'state' || e.fields['op'] == 'tab') &&
                      e.fields['ok'] == true) ||
                  (e.kind == 'state_applied' && e.fields['source'] == 'ctrl'),
            );

        await _waitUntil(
          () =>
              session.status == TerminalConnectionStatus.disconnected ||
              session.status == TerminalConnectionStatus.failed ||
              (session.isConnected &&
                  !session.isCtrlDegraded &&
                  (hasCtrlRecovered() || hasPostBlackholeCtrlSuccess())),
          timeout: const Duration(seconds: 30),
          description: 'control channel recovery after 8s blackhole + drop',
        );

        expect(
          session.isConnected,
          isTrue,
          reason:
              'session must remain connected (status=${session.status.name}, '
              'disconnectCount=${harness.disconnectCount})',
        );
        expect(
          session.isCtrlDegraded,
          isFalse,
          reason: 'isCtrlDegraded must not remain stuck true after recovery',
        );
        expect(
          hasCtrlRecovered() || hasPostBlackholeCtrlSuccess(),
          isTrue,
          reason:
              'expected ctrl_recovered event or successful post-blackhole '
              'ctrl state/tab operation',
        );

        session.sendText(_echoMarker('RECOVERED_OK'));
        await _waitUntil(
          () =>
              _vtHasMarker(activeScreenText(session.terminal), 'RECOVERED_OK'),
          timeout: const Duration(seconds: 15),
          description: 'RECOVERED_OK in conduit_vt after ctrl recovery',
        );
        log.dumpVt('5_02_ctrl_recovered', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[ctrl-recover] ctrlRecovered=${hasCtrlRecovered()} '
              'postBlackholeCtrlOk=${hasPostBlackholeCtrlSuccess()} '
              'isCtrlDegraded=${session.isCtrlDegraded} '
              'hasRecoveredOk=${_vtHasMarker(screen, 'RECOVERED_OK')}',
          extra: {
            'scenario': 'ctrl-recover',
            'ctrl_recovered': hasCtrlRecovered(),
            'post_blackhole_ctrl_ok': hasPostBlackholeCtrlSuccess(),
            'is_ctrl_degraded': session.isCtrlDegraded,
            'has_recovered_ok': _vtHasMarker(screen, 'RECOVERED_OK'),
            'disconnect_count': harness.disconnectCount,
          },
        );
        expect(
          _vtHasMarker(screen, 'RECOVERED_OK'),
          isTrue,
          reason: 'RECOVERED_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_ctrl-recover', session.terminal);
        log.log(
          'assert_fail',
          '[ctrl-recover] $err',
          extra: {'scenario': 'ctrl-recover'},
        );
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.close();
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 6: direct-roam-under-load
  if (selected.contains('direct-roam-under-load')) {
    test('direct-roam-under-load', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for direct-roam-under-load',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      await _bestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
      final harness = await _QaSessionHarness.open(
        env,
        scenario: 'direct-roam-under-load',
      );
      final session = harness.session;
      final log = harness.log;
      String? loadTabId;
      try {
        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason: 'direct-roam-under-load must start on a direct QUIC route',
        );

        // Run the ~76 KiB streaming load in a dedicated temporary tab so we do
        // not bloat the shared initial tab's muxer scrollback for subsequent
        // scenarios.
        final baseTabId = (session.activeTab ?? session.tabs.first).id;
        expect(
          await session.newTab(),
          isTrue,
          reason: 'newTab() for load burst must succeed',
        );
        await _waitUntil(
          () =>
              session.tabs.length >= 2 &&
              session.activeTab != null &&
              session.activeTab!.id != baseTabId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'dedicated load tab settled',
        );
        loadTabId = session.activeTab!.id;
        await Future<void>.delayed(const Duration(milliseconds: 300));

        final udpBefore = await _getFaultJson(env.faultCtrlUrl, '/udp/status');
        final flowsBefore = _udpTotalFlows(udpBefore);
        final droppedBefore = _udpDroppedTotal(udpBefore);

        log.log(
          'step',
          '[direct-roam-under-load] starting PTY stream before UDP roam '
              '(flowsBefore=$flowsBefore droppedBefore=$droppedBefore)',
          extra: {
            'scenario': 'direct-roam-under-load',
            'flows_before': flowsBefore,
            'dropped_before': droppedBefore,
          },
        );

        // Stream ~76 KiB over ~1.0-1.5s so the node is actively pushing PTY
        // frames into the blackholed QUIC link while returning to a clean
        // prompt shortly after reattach.
        session.sendText(
          r'i=0; while [ $i -lt 50 ]; do j=0; while [ $j -lt 20 ]; do '
          r"printf 'LOAD-%04d-%02d-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n' $i $j; "
          r'j=$((j+1)); done; sleep 0.02; i=$((i+1)); done'
          '\n',
        );
        await Future<void>.delayed(const Duration(milliseconds: 100));

        final roamDeadline = DateTime.now().add(const Duration(seconds: 15));
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'existing_flows'},
        );
        session.probeLink();

        Map<String, dynamic> udpAfter = udpBefore;
        while (DateTime.now().isBefore(roamDeadline)) {
          if (harness.disconnectCount > 0 || !session.isConnected) {
            break;
          }
          udpAfter = await _getFaultJson(env.faultCtrlUrl, '/udp/status');
          if (_udpTotalFlows(udpAfter) > flowsBefore &&
              _udpDroppedTotal(udpAfter) > droppedBefore &&
              session.isConnected &&
              !session.isCtrlDegraded) {
            break;
          }
          await Future<void>.delayed(const Duration(milliseconds: 100));
        }

        session.sendText(_echoMarker('ROAM_LOAD_OK'));
        await _waitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              _vtHasMarker(activeScreenText(session.terminal), 'ROAM_LOAD_OK'),
          deadline: roamDeadline,
          description: 'ROAM_LOAD_OK in conduit_vt within 15s after roam',
        );
        log.dumpVt('6_direct_roam_under_load', session.terminal);

        udpAfter = await _getFaultJson(env.faultCtrlUrl, '/udp/status');
        final flowsAfter = _udpTotalFlows(udpAfter);
        final droppedAfter = _udpDroppedTotal(udpAfter);
        final screen = activeScreenText(session.terminal);

        log.log(
          'summary',
          '[direct-roam-under-load] route=${session.tunnelRoute?.kind} '
              'flows=$flowsBefore->$flowsAfter dropped=$droppedBefore->$droppedAfter '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'direct-roam-under-load',
            'route': session.tunnelRoute?.kind,
            'flows_before': flowsBefore,
            'flows_after': flowsAfter,
            'dropped_before': droppedBefore,
            'dropped_after': droppedAfter,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
            'has_roam_load_ok': _vtHasMarker(screen, 'ROAM_LOAD_OK'),
          },
        );

        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          flowsAfter,
          greaterThan(flowsBefore),
          reason:
              'rebindUDP must establish a new UDP flow (before=$flowsBefore, '
              'after=$flowsAfter, udp=$udpAfter)',
        );
        expect(
          droppedAfter,
          greaterThan(droppedBefore),
          reason:
              'existing_flows blackhole must drop packets on the old flow '
              '(before=$droppedBefore, after=$droppedAfter, udp=$udpAfter)',
        );
        expect(
          _vtHasMarker(screen, 'ROAM_LOAD_OK'),
          isTrue,
          reason: 'ROAM_LOAD_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_direct-roam-under-load', session.terminal);
        log.log(
          'assert_fail',
          '[direct-roam-under-load] $err',
          extra: {'scenario': 'direct-roam-under-load'},
        );
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.cleanupTabIfPresent(loadTabId);
        await harness.close();
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 7: direct-silent-roam-ctrl-probe
  if (selected.contains('direct-silent-roam-ctrl-probe')) {
    test('direct-silent-roam-ctrl-probe', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for '
            'direct-silent-roam-ctrl-probe',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      await _bestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
      final harness = await _QaSessionHarness.open(
        env,
        scenario: 'direct-silent-roam-ctrl-probe',
        statePollInterval: const Duration(seconds: 2),
      );
      final session = harness.session;
      final log = harness.log;
      try {
        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason:
              'direct-silent-roam-ctrl-probe must start on a direct QUIC route',
        );

        final udpBefore = await _getFaultJson(env.faultCtrlUrl, '/udp/status');
        final flowsBefore = _udpTotalFlows(udpBefore);
        final droppedBefore = _udpDroppedTotal(udpBefore);

        log.log(
          'step',
          '[direct-silent-roam-ctrl-probe] blackholing existing UDP flows '
              'WITHOUT probeLink() (flowsBefore=$flowsBefore '
              'droppedBefore=$droppedBefore)',
          extra: {
            'scenario': 'direct-silent-roam-ctrl-probe',
            'flows_before': flowsBefore,
            'dropped_before': droppedBefore,
          },
        );

        // Intentionally do NOT call session.probeLink() — recovery must be
        // driven by onCtrlDegraded -> probeLink() + redial()'s unconditional
        // rebindUDP(), far faster than the 60s QUIC idle timeout.
        final recoverDeadline = DateTime.now().add(const Duration(seconds: 30));
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'existing_flows'},
        );

        Map<String, dynamic> udpAfter = udpBefore;
        while (DateTime.now().isBefore(recoverDeadline)) {
          if (harness.disconnectCount > 0 || !session.isConnected) {
            break;
          }
          udpAfter = await _getFaultJson(env.faultCtrlUrl, '/udp/status');
          if (_udpTotalFlows(udpAfter) > flowsBefore &&
              _udpDroppedTotal(udpAfter) > droppedBefore &&
              session.isConnected &&
              !session.isCtrlDegraded) {
            break;
          }
          await Future<void>.delayed(const Duration(milliseconds: 150));
        }

        session.sendText(_echoMarker('SILENT_ROAM_OK'));
        await _waitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              _vtHasMarker(
                activeScreenText(session.terminal),
                'SILENT_ROAM_OK',
              ),
          timeout: const Duration(seconds: 15),
          description: 'SILENT_ROAM_OK in conduit_vt after silent roam',
        );
        log.dumpVt('7_direct_silent_roam', session.terminal);

        udpAfter = await _getFaultJson(env.faultCtrlUrl, '/udp/status');
        final flowsAfter = _udpTotalFlows(udpAfter);
        final droppedAfter = _udpDroppedTotal(udpAfter);
        final screen = activeScreenText(session.terminal);

        log.log(
          'summary',
          '[direct-silent-roam-ctrl-probe] route=${session.tunnelRoute?.kind} '
              'flows=$flowsBefore->$flowsAfter dropped=$droppedBefore->$droppedAfter '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'direct-silent-roam-ctrl-probe',
            'route': session.tunnelRoute?.kind,
            'flows_before': flowsBefore,
            'flows_after': flowsAfter,
            'dropped_before': droppedBefore,
            'dropped_after': droppedAfter,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
            'has_silent_roam_ok': _vtHasMarker(screen, 'SILENT_ROAM_OK'),
          },
        );

        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          flowsAfter,
          greaterThan(flowsBefore),
          reason:
              'silent roam recovery must establish a new UDP flow via '
              'rebindUDP (before=$flowsBefore, after=$flowsAfter, '
              'udp=$udpAfter)',
        );
        expect(
          droppedAfter,
          greaterThan(droppedBefore),
          reason:
              'existing_flows blackhole must drop packets on the old flow '
              '(before=$droppedBefore, after=$droppedAfter, udp=$udpAfter)',
        );
        expect(
          _vtHasMarker(screen, 'SILENT_ROAM_OK'),
          isTrue,
          reason: 'SILENT_ROAM_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_direct-silent-roam-ctrl-probe', session.terminal);
        log.log(
          'assert_fail',
          '[direct-silent-roam-ctrl-probe] $err',
          extra: {'scenario': 'direct-silent-roam-ctrl-probe'},
        );
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.close();
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 8: direct-to-relay-failover
  if (selected.contains('direct-to-relay-failover')) {
    test('direct-to-relay-failover', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for direct-to-relay-failover',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      await _bestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
      final harness = await _QaSessionHarness.open(
        env,
        scenario: 'direct-to-relay-failover',
      );
      final session = harness.session;
      final log = harness.log;
      try {
        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason:
              'direct-to-relay-failover must start on a direct QUIC route',
        );

        final udpBefore = await _getFaultJson(env.faultCtrlUrl, '/udp/status');
        final droppedBefore = _udpDroppedTotal(udpBefore);

        log.log(
          'step',
          '[direct-to-relay-failover] injecting UDP all-blackhole + TCP /drop '
              '+ probeLink() (droppedBefore=$droppedBefore)',
          extra: {
            'scenario': 'direct-to-relay-failover',
            'dropped_before': droppedBefore,
          },
        );

        final failoverDeadline = DateTime.now().add(
          const Duration(seconds: 20),
        );
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );
        // Drop any idle pooled relay TCP connection so retireStale + fresh
        // relay dial is exercised alongside UDP failover.
        await _postFaultJson(env.faultCtrlUrl, '/drop');
        session.probeLink();

        await _waitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.relay &&
                  session.isConnected &&
                  !session.isCtrlDegraded),
          deadline: failoverDeadline,
          description: 'failover to TunnelRouteKind.relay within 20s',
        );

        session.sendText(_echoMarker('FAILOVER_RELAY_OK'));
        await _waitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              _vtHasMarker(
                activeScreenText(session.terminal),
                'FAILOVER_RELAY_OK',
              ),
          deadline: failoverDeadline,
          description: 'FAILOVER_RELAY_OK in conduit_vt within 20s',
        );
        log.dumpVt('8_direct_to_relay_failover', session.terminal);

        final udpAfter = await _getFaultJson(env.faultCtrlUrl, '/udp/status');
        final droppedAfter = _udpDroppedTotal(udpAfter);
        final screen = activeScreenText(session.terminal);

        log.log(
          'summary',
          '[direct-to-relay-failover] route=${session.tunnelRoute?.kind} '
              'dropped=$droppedBefore->$droppedAfter '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'direct-to-relay-failover',
            'route': session.tunnelRoute?.kind,
            'dropped_before': droppedBefore,
            'dropped_after': droppedAfter,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
            'has_failover_relay_ok': _vtHasMarker(screen, 'FAILOVER_RELAY_OK'),
          },
        );

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.relay,
          reason: 'session must fail over to relay when all UDP is blackholed',
        );
        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          droppedAfter,
          greaterThan(droppedBefore),
          reason:
              'all-blackhole must drop UDP datagrams (before=$droppedBefore, '
              'after=$droppedAfter, udp=$udpAfter)',
        );
        expect(
          _vtHasMarker(screen, 'FAILOVER_RELAY_OK'),
          isTrue,
          reason: 'FAILOVER_RELAY_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_direct-to-relay-failover', session.terminal);
        log.log(
          'assert_fail',
          '[direct-to-relay-failover] $err',
          extra: {'scenario': 'direct-to-relay-failover'},
        );
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.close();
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 9: relay-to-direct-upgrade (P0-2)
  if (selected.contains('relay-to-direct-upgrade')) {
    test(
      'relay-to-direct-upgrade',
      () async {
        expect(
          env.faultCtrlUrl,
          isNotEmpty,
          reason:
              'env.json must provide fault_ctrl_url for relay-to-direct-upgrade',
        );
        final baseProfile = _baseNetProfile(env.netProfile);
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
        );
      // Force initial connection onto Relay by blackholing all UDP.
      await _postFaultJson(
        env.faultCtrlUrl,
        '/udp/blackhole',
        <String, Object?>{'mode': 'all'},
      );
      final harness = await _QaSessionHarness.open(
        env,
        scenario: 'relay-to-direct-upgrade',
      );
      final session = harness.session;
      final log = harness.log;
      try {
        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.relay,
          reason:
              'relay-to-direct-upgrade must initially connect on relay when UDP is blackholed',
        );

        session.sendText(_echoMarker('RELAY_BEFORE_UPGRADE_OK'));
        await _waitUntil(
          () => _vtHasMarker(
            activeScreenText(session.terminal),
            'RELAY_BEFORE_UPGRADE_OK',
          ),
          timeout: const Duration(seconds: 15),
          description: 'RELAY_BEFORE_UPGRADE_OK on initial relay link',
        );

        final udpBefore = await _getFaultJson(env.faultCtrlUrl, '/udp/status');
        final flowsBefore = _udpTotalFlows(udpBefore);

        log.log(
          'step',
          '[relay-to-direct-upgrade] clearing UDP blackhole to trigger background upgradeLoop '
              '(flowsBefore=$flowsBefore)',
          extra: {
            'scenario': 'relay-to-direct-upgrade',
            'flows_before': flowsBefore,
          },
        );
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        final upgradeDeadline = DateTime.now().add(const Duration(seconds: 25));
        await _waitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.direct &&
                  session.isConnected &&
                  !session.isCtrlDegraded),
          deadline: upgradeDeadline,
          description: 'background upgradeLoop transition relay -> direct within 25s',
        );

        session.sendText(_echoMarker('DIRECT_AFTER_UPGRADE_OK'));
        await _waitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              _vtHasMarker(
                activeScreenText(session.terminal),
                'DIRECT_AFTER_UPGRADE_OK',
              ),
          timeout: const Duration(seconds: 15),
          description: 'DIRECT_AFTER_UPGRADE_OK after upgrade to direct',
        );
        log.dumpVt('9_relay_to_direct_upgrade', session.terminal);

        final udpAfter = await _getFaultJson(env.faultCtrlUrl, '/udp/status');
        final flowsAfter = _udpTotalFlows(udpAfter);
        final screen = activeScreenText(session.terminal);

        log.log(
          'summary',
          '[relay-to-direct-upgrade] route=${session.tunnelRoute?.kind} '
              'flows=$flowsBefore->$flowsAfter disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'relay-to-direct-upgrade',
            'route': session.tunnelRoute?.kind,
            'flows_before': flowsBefore,
            'flows_after': flowsAfter,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
            'has_direct_after_upgrade_ok': _vtHasMarker(
              screen,
              'DIRECT_AFTER_UPGRADE_OK',
            ),
          },
        );

        expect(session.tunnelRoute?.kind, TunnelRouteKind.direct);
        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(flowsAfter, greaterThan(flowsBefore));
        expect(_vtHasMarker(screen, 'DIRECT_AFTER_UPGRADE_OK'), isTrue);
      } on Object catch (err) {
        log.dumpVt('FAIL_relay-to-direct-upgrade', session.terminal);
        log.log(
          'assert_fail',
          '[relay-to-direct-upgrade] $err',
          extra: {'scenario': 'relay-to-direct-upgrade'},
        );
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.close();
      }
    },
      timeout: const Timeout(Duration(minutes: 2)),
      skip: _includeKnownBugs()
          ? null
          : 'known bug #1: upgradeLoop fails to upgrade relay -> direct after '
                'a prior direct session on the same RelayPool/cache '
                '(repro: QA_INCLUDE_KNOWN_BUGS=1 QA_SCENARIOS=direct-to-relay-failover,relay-to-direct-upgrade)',
    );
  }

  // Scenario 10: relay-first-punch-carryover (P0-3)
  if (selected.contains('relay-first-punch-carryover')) {
    test('relay-first-punch-carryover', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for relay-first-punch-carryover',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      await _bestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );

      final wanInfo = await _postFaultJson(env.faultCtrlUrl, '/wan_node/start');
      final wanNodeName = wanInfo['node_name'] as String;
      // Block WAN UDP briefly (600ms) while keeping its post-expiry RTT low
      // (~36ms on clean, ~120ms on slow): Relay TCP deterministically wins the
      // initial Relay-First race on both clean and slow profiles, then Track B
      // settles well inside DefaultCarryoverTimeout (2s) with an RTT that
      // passes acceptUpgrade and completes carryoverSwap -> direct-wan.
      await _postFaultJson(env.faultCtrlUrl, '/wan_udp/clean');
      await _postFaultJson(
        env.faultCtrlUrl,
        '/wan_udp/impair',
        <String, Object?>{
          'delay_ms': baseProfile == 'slow' ? 60 : 18,
          'jitter_ms': 0,
          'loss_pct': 0,
        },
      );
      await _postFaultJson(
        env.faultCtrlUrl,
        '/wan_udp/blackhole',
        <String, Object?>{
          'mode': 'all',
          'duration_ms': baseProfile == 'slow' ? 3500 : 600,
        },
      );

      final udpBefore = await _getFaultJson(env.faultCtrlUrl, '/wan_udp/status');
      final flowsBefore = _udpTotalFlows(udpBefore);

      final harness = await _QaSessionHarness.open(
        env,
        scenario: 'relay-first-punch-carryover',
        nodeName: wanNodeName,
      );
      final session = harness.session;
      final log = harness.log;
      try {
        final linkRoutes = log.events
            .where((e) => e.kind == 'link' && e.fields['route'] is String)
            .map((e) => e.fields['route'] as String)
            .toList();
        expect(
          linkRoutes.isNotEmpty && linkRoutes.first == TunnelRouteKind.relay,
          isTrue,
          reason:
              'Relay-First race must land on relay first before WAN punch carryover '
              '(observed link routes: $linkRoutes)',
        );

        session.sendText(_echoMarker('RELAY_FIRST_OK'));
        await _waitUntil(
          () => _vtHasMarker(activeScreenText(session.terminal), 'RELAY_FIRST_OK'),
          timeout: const Duration(seconds: 15),
          description: 'RELAY_FIRST_OK on initial relay-first session',
        );

        final swapDeadline = DateTime.now().add(const Duration(seconds: 15));
        await _waitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.directWan &&
                  session.isConnected &&
                  !session.isCtrlDegraded),
          deadline: swapDeadline,
          description: 'carryover swap relay -> direct-wan within 15s',
        );

        session.sendText(_echoMarker('CARRYOVER_WAN_OK'));
        await _waitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              _vtHasMarker(
                activeScreenText(session.terminal),
                'CARRYOVER_WAN_OK',
              ),
          timeout: const Duration(seconds: 15),
          description: 'CARRYOVER_WAN_OK after carryover swap to direct-wan',
        );
        log.dumpVt('10_relay_first_punch_carryover', session.terminal);

        final udpAfter = await _getFaultJson(env.faultCtrlUrl, '/wan_udp/status');
        final flowsAfter = _udpTotalFlows(udpAfter);
        final screen = activeScreenText(session.terminal);

        log.log(
          'summary',
          '[relay-first-punch-carryover] initial=${linkRoutes.first} '
              'final=${session.tunnelRoute?.kind} wanFlows=$flowsBefore->$flowsAfter '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'relay-first-punch-carryover',
            'initial_route': linkRoutes.first,
            'final_route': session.tunnelRoute?.kind,
            'wan_flows_before': flowsBefore,
            'wan_flows_after': flowsAfter,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
            'has_carryover_wan_ok': _vtHasMarker(screen, 'CARRYOVER_WAN_OK'),
          },
        );

        expect(session.tunnelRoute?.kind, TunnelRouteKind.directWan);
        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(flowsAfter, greaterThan(flowsBefore));
        expect(_vtHasMarker(screen, 'CARRYOVER_WAN_OK'), isTrue);
      } on Object catch (err) {
        log.dumpVt('FAIL_relay-first-punch-carryover', session.terminal);
        log.log(
          'assert_fail',
          '[relay-first-punch-carryover] $err',
          extra: {'scenario': 'relay-first-punch-carryover'},
        );
        rethrow;
      } finally {
        try {
          await _postFaultJson(env.faultCtrlUrl, '/wan_udp/clean');
        } catch (_) {}
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.close();
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 11: multi-session-relay-pool (P0-4)
  if (selected.contains('multi-session-relay-pool')) {
    test('multi-session-relay-pool', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason: 'env.json must provide fault_ctrl_url for multi-session-relay-pool',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      await _bestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
      );
      await _postFaultJson(
        env.faultCtrlUrl,
        '/node/profile',
        <String, Object?>{'profile': 'clean'},
      );
      final wanInfo = await _postFaultJson(env.faultCtrlUrl, '/wan_node/start');
      final wanNodeName = wanInfo['node_name'] as String;

      // Force BOTH sessions onto the shared RelayPool TCP connection so we
      // directly exercise multi-session pool sharing, concurrent TCP drop
      // recovery, and single-target isolation when one node goes offline.
      await _postFaultJson(
        env.faultCtrlUrl,
        '/udp/blackhole',
        <String, Object?>{'mode': 'all'},
      );
      await _postFaultJson(
        env.faultCtrlUrl,
        '/wan_udp/blackhole',
        <String, Object?>{'mode': 'all'},
      );

      final harnessA = await _QaSessionHarness.open(
        env,
        scenario: 'multi-session-relay-pool-A',
      );
      _QaSessionHarness? harnessB;
      try {
        harnessB = await _QaSessionHarness.open(
          env,
          scenario: 'multi-session-relay-pool-B',
          nodeName: wanNodeName,
        );
        final sessionA = harnessA.session;
        final sessionB = harnessB.session;
        final log = harnessA.log;

        expect(sessionA.tunnelRoute?.kind, TunnelRouteKind.relay);
        expect(sessionB.tunnelRoute?.kind, TunnelRouteKind.relay);

        // 1. Both sessions carry live PTY traffic concurrently over shared RelayPool.
        sessionA.sendText(_echoMarker('POOL_A_1'));
        sessionB.sendText(_echoMarker('POOL_B_1'));
        await _waitUntil(
          () =>
              _vtHasMarker(activeScreenText(sessionA.terminal), 'POOL_A_1') &&
              _vtHasMarker(activeScreenText(sessionB.terminal), 'POOL_B_1'),
          timeout: const Duration(seconds: 15),
          description: 'POOL_A_1 and POOL_B_1 on concurrent pooled relay sessions',
        );

        // 2. Drop the shared client->relay TCP connection; both sessions must
        // recover cleanly via resume redial without deadlocking each other.
        log.log(
          'step',
          '[multi-session-relay-pool] dropping shared client->relay TCP conn',
          extra: {'scenario': 'multi-session-relay-pool'},
        );
        await _postFaultJson(env.faultCtrlUrl, '/drop');

        await _waitUntil(
          () =>
              harnessA.disconnectCount > 0 ||
              harnessB!.disconnectCount > 0 ||
              (sessionA.isConnected &&
                  !sessionA.isCtrlDegraded &&
                  sessionB.isConnected &&
                  !sessionB.isCtrlDegraded),
          timeout: const Duration(seconds: 25),
          description: 'both pooled sessions healthy after shared TCP drop',
        );
        sessionA.sendText(_echoMarker('POOL_A_AFTER_DROP'));
        sessionB.sendText(_echoMarker('POOL_B_AFTER_DROP'));
        await _waitUntil(
          () =>
              _vtHasMarker(
                activeScreenText(sessionA.terminal),
                'POOL_A_AFTER_DROP',
              ) &&
              _vtHasMarker(
                activeScreenText(sessionB.terminal),
                'POOL_B_AFTER_DROP',
              ),
          timeout: const Duration(seconds: 20),
          description: 'both sessions responsive after shared TCP drop',
        );

        // 3. Sever ONLY qa-node's node->relay link so sessionA enters backoff
        // redial against an offline node; sessionB (on qa-node-wan via the
        // same RelayPool) must stay completely unaffected.
        log.log(
          'step',
          '[multi-session-relay-pool] severing primary node->relay link while sessionB stays active',
          extra: {'scenario': 'multi-session-relay-pool'},
        );
        await _postFaultJson(
          env.faultCtrlUrl,
          '/node/profile',
          <String, Object?>{'profile': 'drop'},
        );
        sessionA.probeLink();
        await Future<void>.delayed(const Duration(seconds: 2));

        sessionB.sendText(_echoMarker('POOL_B_ISOLATED_OK'));
        await _waitUntil(
          () => _vtHasMarker(
            activeScreenText(sessionB.terminal),
            'POOL_B_ISOLATED_OK',
          ),
          timeout: const Duration(seconds: 15),
          description: 'sessionB stays responsive while sessionA target node is offline',
        );
        expect(harnessB.disconnectCount, 0);
        expect(sessionB.isConnected, isTrue);

        // 4. Restore qa-node's relay link and verify sessionA recovers cleanly.
        await _postFaultJson(
          env.faultCtrlUrl,
          '/node/profile',
          <String, Object?>{'profile': 'clean'},
        );
        await _waitUntil(
          () =>
              harnessA.disconnectCount > 0 ||
              !sessionA.isConnected ||
              (sessionA.isConnected && !sessionA.isCtrlDegraded),
          timeout: const Duration(seconds: 30),
          description: 'sessionA recovers after primary node->relay restored',
        );
        sessionA.sendText(_echoMarker('POOL_A_RECOVERED_OK'));
        await _waitUntil(
          () => _vtHasMarker(
            activeScreenText(sessionA.terminal),
            'POOL_A_RECOVERED_OK',
          ),
          timeout: const Duration(seconds: 20),
          description: 'POOL_A_RECOVERED_OK after primary node restored',
        );

        log.log(
          'summary',
          '[multi-session-relay-pool] PASS disconnectsA=${harnessA.disconnectCount} '
              'disconnectsB=${harnessB.disconnectCount}',
          extra: {
            'scenario': 'multi-session-relay-pool',
            'disconnects_a': harnessA.disconnectCount,
            'disconnects_b': harnessB.disconnectCount,
          },
        );
        expect(harnessA.disconnectCount, 0);
        expect(harnessB.disconnectCount, 0);
        expect(sessionA.isConnected, isTrue);
        expect(sessionB.isConnected, isTrue);
      } on Object catch (err) {
        harnessA.log.dumpVt('FAIL_multi-session-A', harnessA.session.terminal);
        if (harnessB != null) {
          harnessB.log.dumpVt('FAIL_multi-session-B', harnessB.session.terminal);
        }
        harnessA.log.log(
          'assert_fail',
          '[multi-session-relay-pool] $err',
          extra: {'scenario': 'multi-session-relay-pool'},
        );
        rethrow;
      } finally {
        try {
          await _postFaultJson(
            env.faultCtrlUrl,
            '/node/profile',
            <String, Object?>{'profile': 'clean'},
          );
        } catch (_) {}
        try {
          await _postFaultJson(env.faultCtrlUrl, '/wan_udp/clean');
        } catch (_) {}
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harnessB?.close();
        await harnessA.close();
      }
    }, timeout: const Timeout(Duration(minutes: 3)));
  }

  // Scenario 13a: node-relay-fault (P1-6a)
  if (selected.contains('node-relay-fault')) {
    test('node-relay-fault', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason: 'env.json must provide fault_ctrl_url for node-relay-fault',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      await _bestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
      );
      await _postFaultJson(
        env.faultCtrlUrl,
        '/node/profile',
        <String, Object?>{'profile': 'clean'},
      );
      // Blackhole UDP so the session rides the node->relay TCP hop, then inject
      // a 3s blackhole + drop on the node->relay side and verify transparent
      // resume recovery (maxAutoReconnectAttempts: 0).
      await _postFaultJson(
        env.faultCtrlUrl,
        '/udp/blackhole',
        <String, Object?>{'mode': 'all'},
      );
      final harnessA = await _QaSessionHarness.open(
        env,
        scenario: 'node-relay-fault',
      );
      try {
        expect(harnessA.session.tunnelRoute?.kind, TunnelRouteKind.relay);
        harnessA.session.sendText(_echoMarker('NODE_FAULT_PRE_OK'));
        await _waitUntil(
          () => _vtHasMarker(
            activeScreenText(harnessA.session.terminal),
            'NODE_FAULT_PRE_OK',
          ),
          timeout: const Duration(seconds: 15),
          description: 'NODE_FAULT_PRE_OK before node->relay fault',
        );

        await _postFaultJson(
          env.faultCtrlUrl,
          '/node/profile',
          <String, Object?>{'profile': 'blackhole', 'duration_ms': 3000},
        );
        await _postFaultJson(env.faultCtrlUrl, '/node/drop');
        await Future<void>.delayed(const Duration(milliseconds: 3500));
        await _postFaultJson(
          env.faultCtrlUrl,
          '/node/profile',
          <String, Object?>{'profile': 'clean'},
        );

        await _waitUntil(
          () =>
              harnessA.disconnectCount > 0 ||
              !harnessA.session.isConnected ||
              (harnessA.session.isConnected && !harnessA.session.isCtrlDegraded),
          timeout: const Duration(seconds: 30),
          description: 'recovery after 3s node->relay blackhole + drop',
        );
        harnessA.session.sendText(_echoMarker('NODE_FAULT_RECOVERED_OK'));
        await _waitUntil(
          () => _vtHasMarker(
            activeScreenText(harnessA.session.terminal),
            'NODE_FAULT_RECOVERED_OK',
          ),
          timeout: const Duration(seconds: 20),
          description: 'NODE_FAULT_RECOVERED_OK after node->relay recovery',
        );
        expect(harnessA.disconnectCount, 0);
        expect(harnessA.session.isConnected, isTrue);
      } on Object catch (err) {
        harnessA.log.dumpVt('FAIL_node-relay-fault', harnessA.session.terminal);
        harnessA.log.log(
          'assert_fail',
          '[node-relay-fault] $err',
          extra: {'scenario': 'node-relay-fault'},
        );
        rethrow;
      } finally {
        try {
          await _postFaultJson(
            env.faultCtrlUrl,
            '/node/profile',
            <String, Object?>{'profile': 'clean'},
          );
        } catch (_) {}
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harnessA.close();
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 13b: node-daemon-restart (P1-6b)
  if (selected.contains('node-daemon-restart')) {
    test(
      'node-daemon-restart',
      () async {
        expect(
          env.faultCtrlUrl,
          isNotEmpty,
          reason:
              'env.json must provide fault_ctrl_url for node-daemon-restart',
        );
        final baseProfile = _baseNetProfile(env.netProfile);
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        final harnessB = await _QaSessionHarness.open(
          env,
          scenario: 'node-daemon-restart',
          maxAutoReconnectAttempts: 5,
        );
        try {
          harnessB.session.sendText(_echoMarker('NODE_RESTART_PRE_OK'));
          await _waitUntil(
            () => _vtHasMarker(
              activeScreenText(harnessB.session.terminal),
              'NODE_RESTART_PRE_OK',
            ),
            timeout: const Duration(seconds: 15),
            description: 'NODE_RESTART_PRE_OK before node restart',
          );

          await _postFaultJson(env.faultCtrlUrl, '/node/restart');
          await _waitUntil(
            () =>
                harnessB.session.status == TerminalConnectionStatus.failed ||
                (harnessB.session.isConnected &&
                    !harnessB.session.isCtrlDegraded &&
                    harnessB.session.tabs.isNotEmpty),
            timeout: const Duration(seconds: 35),
            description: 'auto-reconnect after node daemon restart',
          );
          expect(harnessB.session.isConnected, isTrue);

          harnessB.session.sendText(_echoMarker('NODE_RESTART_POST_OK'));
          await _waitUntil(
            () => _vtHasMarker(
              activeScreenText(harnessB.session.terminal),
              'NODE_RESTART_POST_OK',
            ),
            timeout: const Duration(seconds: 20),
            description: 'NODE_RESTART_POST_OK after node daemon restart',
          );
        } on Object catch (err) {
          harnessB.log.dumpVt('FAIL_node-restart', harnessB.session.terminal);
          harnessB.log.log(
            'assert_fail',
            '[node-daemon-restart] $err',
            extra: {'scenario': 'node-daemon-restart'},
          );
          rethrow;
        } finally {
          await _bestEffortResetFaults(
            env.faultCtrlUrl,
            tcpProfile: baseProfile,
            restoreSlowUdp: baseProfile == 'slow',
          );
          await harnessB.close();
        }
      },
      timeout: const Timeout(Duration(minutes: 2)),
      skip: _includeKnownBugs()
          ? null
          : 'known bug #2: after node daemon restarts (old resume session '
                'gone), client loops indefinitely on link down=true instead of '
                'closing the dead resume session so auto-reconnect can recover '
                '(repro: QA_INCLUDE_KNOWN_BUGS=1 QA_SCENARIOS=node-daemon-restart)',
    );
  }

  // Scenario 14: path-switch-under-load (P1-7)
  if (selected.contains('path-switch-under-load')) {
    test('path-switch-under-load', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason: 'env.json must provide fault_ctrl_url for path-switch-under-load',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      await _bestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
      final harness = await _QaSessionHarness.open(
        env,
        scenario: 'path-switch-under-load',
      );
      final session = harness.session;
      final log = harness.log;
      String? loadTabId;
      try {
        expect(session.tunnelRoute?.kind, TunnelRouteKind.direct);
        final baseTabId = (session.activeTab ?? session.tabs.first).id;
        expect(await session.newTab(), isTrue);
        await _waitUntil(
          () =>
              session.tabs.length >= 2 &&
              session.activeTab != null &&
              session.activeTab!.id != baseTabId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'dedicated load tab settled',
        );
        loadTabId = session.activeTab!.id;
        await Future<void>.delayed(const Duration(milliseconds: 300));

        // Stream ~100 KiB continuously over ~2s, then switch Direct -> Relay
        // mid-stream and verify the terminal receives the trailing sentinel
        // intact with zero disconnects.
        session.sendText(
          r'i=0; while [ $i -lt 80 ]; do j=0; while [ $j -lt 15 ]; do '
          r"printf 'SW-%04d-%02d-yyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy\n' $i $j; "
          r'j=$((j+1)); done; sleep 0.025; i=$((i+1)); done; '
          '${_echoMarker('LOAD_SWITCH_END_OK')}',
        );
        await Future<void>.delayed(const Duration(milliseconds: 250));

        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );
        session.probeLink();

        await _waitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.relay &&
                  !session.isCtrlDegraded &&
                  _vtHasMarker(
                    activeScreenText(session.terminal),
                    'LOAD_SWITCH_END_OK',
                  )),
          timeout: const Duration(seconds: 30),
          description: 'Direct -> Relay failover + LOAD_SWITCH_END_OK under load',
        );
        _assertTerminalBufferSane(
          session.terminal,
          context: 'path-switch-under-load',
        );
        expect(session.tunnelRoute?.kind, TunnelRouteKind.relay);
        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          _vtHasMarker(activeScreenText(session.terminal), 'LOAD_SWITCH_END_OK'),
          isTrue,
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_path-switch-under-load', session.terminal);
        log.log(
          'assert_fail',
          '[path-switch-under-load] $err',
          extra: {'scenario': 'path-switch-under-load'},
        );
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.cleanupTabIfPresent(loadTabId);
        await harness.close();
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 15: peer-relay-failover (P2-8)
  if (selected.contains('peer-relay-failover')) {
    test(
      'peer-relay-failover',
      () async {
        expect(
          env.faultCtrlUrl,
          isNotEmpty,
          reason:
              'env.json must provide fault_ctrl_url for peer-relay-failover',
        );
        final baseProfile = _baseNetProfile(env.netProfile);
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
        );
      await _postFaultJson(env.faultCtrlUrl, '/peer_relay/start');
      final wanInfo = await _postFaultJson(env.faultCtrlUrl, '/wan_node/start');
      final wanNodeName = wanInfo['node_name'] as String;
      // Blackhole direct UDP to qa-node-wan so the caller must route through
      // the in-room peer relay (qa-peer-relay, both advertising loopback srflx).
      await _postFaultJson(
        env.faultCtrlUrl,
        '/wan_udp/blackhole',
        <String, Object?>{'mode': 'all'},
      );
      final harness = await _QaSessionHarness.open(
        env,
        scenario: 'peer-relay-failover',
        nodeName: wanNodeName,
      );
      final session = harness.session;
      final log = harness.log;
      try {
        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.peerRelay,
          reason:
              'peer-relay-failover must land on peer-relay when direct UDP is blackholed',
        );
        session.sendText(_echoMarker('PEER_RELAY_OK'));
        await _waitUntil(
          () => _vtHasMarker(activeScreenText(session.terminal), 'PEER_RELAY_OK'),
          timeout: const Duration(seconds: 15),
          description: 'PEER_RELAY_OK over in-room peer relay',
        );

        // Kill the in-room peer relay mid-session; the session must fail over
        // seamlessly to the central relay with zero disconnects.
        await _postFaultJson(env.faultCtrlUrl, '/peer_relay/stop');
        session.probeLink();

        await _waitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.relay &&
                  session.isConnected &&
                  !session.isCtrlDegraded),
          timeout: const Duration(seconds: 25),
          description: 'peer-relay -> central relay failover within 25s',
        );
        session.sendText(_echoMarker('PEER_RELAY_FAILOVER_OK'));
        await _waitUntil(
          () => _vtHasMarker(
            activeScreenText(session.terminal),
            'PEER_RELAY_FAILOVER_OK',
          ),
          timeout: const Duration(seconds: 15),
          description: 'PEER_RELAY_FAILOVER_OK after peer relay died',
        );
        expect(session.tunnelRoute?.kind, TunnelRouteKind.relay);
        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
      } on Object catch (err) {
        log.dumpVt('FAIL_peer-relay-failover', session.terminal);
        log.log(
          'assert_fail',
          '[peer-relay-failover] $err',
          extra: {'scenario': 'peer-relay-failover'},
        );
        rethrow;
      } finally {
        try {
          await _postFaultJson(env.faultCtrlUrl, '/peer_relay/stop');
        } catch (_) {}
        try {
          await _postFaultJson(env.faultCtrlUrl, '/wan_udp/clean');
        } catch (_) {}
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.close();
      }
    },
      timeout: const Timeout(Duration(minutes: 2)),
      skip: _includeKnownBugs()
          ? null
          : 'known bug #3: libtunn Relay-First dial falls back to central '
                'relay after 600ms peer-relay window without dialing qa-peer-relay '
                '(repro: QA_INCLUDE_KNOWN_BUGS=1 QA_SCENARIOS=peer-relay-failover)',
    );
  }

  // Scenario 16: linkdown-ctrl-guard-and-reconnect (P2-9)
  if (selected.contains('linkdown-ctrl-guard-and-reconnect')) {
    test('linkdown-ctrl-guard-and-reconnect', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for linkdown-ctrl-guard-and-reconnect',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      await _bestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
      final harness = await _QaSessionHarness.open(
        env,
        scenario: 'linkdown-ctrl-guard-and-reconnect',
        maxAutoReconnectAttempts: 3,
      );
      final session = harness.session;
      final log = harness.log;
      try {
        session.sendText(_echoMarker('LINKDOWN_PRE_OK'));
        await _waitUntil(
          () => _vtHasMarker(activeScreenText(session.terminal), 'LINKDOWN_PRE_OK'),
          timeout: const Duration(seconds: 15),
          description: 'LINKDOWN_PRE_OK before full blackout',
        );

        final faultIdx = log.events.length;
        await _postFaultJson(
          env.faultCtrlUrl,
          '/profile',
          <String, Object?>{'profile': 'blackhole', 'duration_ms': 6000},
        );
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all', 'duration_ms': 6000},
        );
        await _postFaultJson(env.faultCtrlUrl, '/drop');
        session.probeLink();

        // Confirm linkDown (`down: true`) is surfaced while the session stays
        // attached in transparent resume mode.
        await _waitUntil(
          () => log.events
              .skip(faultIdx)
              .any((e) => e.kind == 'link' && e.fields['down'] == true),
          timeout: const Duration(seconds: 10),
          description: 'link down=true event during 6s total blackout',
        );
        expect(session.isConnected, isTrue);

        await Future<void>.delayed(const Duration(milliseconds: 6500));
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        await _waitUntil(
          () =>
              session.isConnected &&
              !(session.tunnelRoute?.linkDown ?? true) &&
              !session.isCtrlDegraded,
          timeout: const Duration(seconds: 25),
          description: 'link and ctrl recovered after 6s total blackout',
        );
        session.sendText(_echoMarker('LINKDOWN_RECOVERED_OK'));
        await _waitUntil(
          () => _vtHasMarker(
            activeScreenText(session.terminal),
            'LINKDOWN_RECOVERED_OK',
          ),
          timeout: const Duration(seconds: 15),
          description: 'LINKDOWN_RECOVERED_OK after blackout',
        );
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);
      } on Object catch (err) {
        log.dumpVt('FAIL_linkdown-ctrl-guard', session.terminal);
        log.log(
          'assert_fail',
          '[linkdown-ctrl-guard-and-reconnect] $err',
          extra: {'scenario': 'linkdown-ctrl-guard-and-reconnect'},
        );
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.close();
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 9: relay-blackhole-to-direct
  if (selected.contains('relay-blackhole-to-direct')) {
    test('relay-blackhole-to-direct', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for relay-blackhole-to-direct',
      );
      _QaSessionHarness? harness;
      try {
        await _bestEffortResetFaults(env.faultCtrlUrl, tcpProfile: 'clean');
        // Block UDP before connecting so the session starts on relay.
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );

        harness = await _QaSessionHarness.open(
          env,
          scenario: 'relay-blackhole-to-direct',
        );
        final session = harness.session;
        final log = harness.log;

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.relay,
          reason:
              'relay-blackhole-to-direct must start on relay when UDP is blackholed',
        );
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);

        final tcpStatusBefore = await _getFaultJson(
          env.faultCtrlUrl,
          '/status',
        );
        final faultStart = DateTime.now();
        final deadline = faultStart.add(const Duration(seconds: 15));

        // Simulate VPN-off: blackhole existing relay TCP sockets for 25s
        // without sending FIN/RST while unblocking Direct QUIC and allowing
        // new TCP dials.
        final bhResp = await _postFaultJson(
          env.faultCtrlUrl,
          '/tcp/blackhole',
          <String, Object?>{'mode': 'existing_conns', 'duration_ms': 25000},
        );
        await _postFaultJson(env.faultCtrlUrl, '/udp/clean');

        final blackholedConns =
            (bhResp['blackholed_conns'] as num?)?.toInt() ?? 0;
        log.log(
          'step',
          '[relay-blackhole-to-direct] injected TCP existing_conns blackhole '
              '(25s, blackholed_conns=$blackholedConns) + UDP clean '
              '(tcpBefore=$tcpStatusBefore)',
          extra: {
            'scenario': 'relay-blackhole-to-direct',
            'blackholed_conns': blackholedConns,
            'tcp_before': tcpStatusBefore,
          },
        );
        expect(
          blackholedConns,
          greaterThanOrEqualTo(1),
          reason:
              'POST /tcp/blackhole must blackhole at least one live relay TCP '
              'connection (resp=$bhResp)',
        );

        // Give background upgradeLoop up to 6s to upgrade relay -> direct on
        // its own; if still on relay (e.g. slow initial connect), nudge once
        // via probeLink().
        final autoUpgradeDeadline = faultStart.add(const Duration(seconds: 6));
        while (DateTime.now().isBefore(autoUpgradeDeadline)) {
          if (harness.disconnectCount > 0 ||
              !session.isConnected ||
              session.tunnelRoute?.kind == TunnelRouteKind.direct) {
            break;
          }
          await Future<void>.delayed(const Duration(milliseconds: 100));
        }
        var probedManually = false;
        if (session.isConnected &&
            harness.disconnectCount == 0 &&
            session.tunnelRoute?.kind != TunnelRouteKind.direct) {
          probedManually = true;
          log.log(
            'step',
            '[relay-blackhole-to-direct] still on ${session.tunnelRoute?.kind} '
                'after 6s; calling probeLink()',
            extra: {'scenario': 'relay-blackhole-to-direct'},
          );
          session.probeLink();
        }

        // Strict 15s deadline from fault injection (well under 25s TCP
        // blackhole, so the old channelPipe deadlock would always time out).
        await _waitUntilDeadline(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.direct &&
                  session.isConnected &&
                  !session.isCtrlDegraded),
          deadline: deadline,
          description:
              'upgrade from blackholed relay to TunnelRouteKind.direct within 15s',
        );

        final postUpgradeEventIndex = log.events.length;
        bool hasPostUpgradeCtrlStateOk() => log.events
            .skip(postUpgradeEventIndex)
            .any(
              (e) =>
                  e.kind == 'ctrl_req' &&
                  e.fields['op'] == 'state' &&
                  e.fields['ok'] == true,
            );

        session.refreshState();
        session.sendText(_echoMarker('RELAY_BLACKHOLE_DIRECT_OK'));
        await _waitUntilDeadline(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (_vtHasMarker(
                    activeScreenText(session.terminal),
                    'RELAY_BLACKHOLE_DIRECT_OK',
                  ) &&
                  hasPostUpgradeCtrlStateOk()),
          deadline: deadline,
          description:
              'RELAY_BLACKHOLE_DIRECT_OK in conduit_vt and post-upgrade '
              'ctrl_req(state, ok=true) within 15s',
        );

        final elapsedMs = DateTime.now().difference(faultStart).inMilliseconds;
        log.dumpVt('9_relay_blackhole_to_direct', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[relay-blackhole-to-direct] route=${session.tunnelRoute?.kind} '
              'elapsed_ms=$elapsedMs probed_manually=$probedManually '
              'blackholed_conns=$blackholedConns '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded} '
              'ctrlStateOk=${hasPostUpgradeCtrlStateOk()}',
          extra: {
            'scenario': 'relay-blackhole-to-direct',
            'route': session.tunnelRoute?.kind,
            'elapsed_ms': elapsedMs,
            'probed_manually': probedManually,
            'blackholed_conns': blackholedConns,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
            'ctrl_state_ok': hasPostUpgradeCtrlStateOk(),
            'has_relay_blackhole_direct_ok': _vtHasMarker(
              screen,
              'RELAY_BLACKHOLE_DIRECT_OK',
            ),
          },
        );
        // ignore: avoid_print
        print(
          '[relay-blackhole-to-direct] route=${session.tunnelRoute?.kind} '
          'elapsed=${elapsedMs}ms probed_manually=$probedManually '
          'blackholed_conns=$blackholedConns',
        );

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason:
              'session must upgrade from blackholed relay to direct within 15s',
        );
        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          _vtHasMarker(screen, 'RELAY_BLACKHOLE_DIRECT_OK'),
          isTrue,
          reason:
              'RELAY_BLACKHOLE_DIRECT_OK must appear in active conduit_vt screen',
        );
        expect(
          hasPostUpgradeCtrlStateOk(),
          isTrue,
          reason:
              'post-upgrade ctrl_req (op=state, ok=true) must succeed after '
              'relay -> direct upgrade',
        );
      } on Object catch (err) {
        if (harness != null) {
          harness.log.dumpVt(
            'FAIL_relay-blackhole-to-direct',
            harness.session.terminal,
          );
          harness.log.log(
            'assert_fail',
            '[relay-blackhole-to-direct] $err',
            extra: {'scenario': 'relay-blackhole-to-direct'},
          );
        }
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: (env.netProfile == 'clean' || env.netProfile == 'slow')
              ? env.netProfile
              : null,
        );
        if (harness != null) {
          await harness.close();
        }
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario W2-1: throttle-backpressure-ctrl-liveness
  if (selected.contains('throttle-backpressure-ctrl-liveness')) {
    test('throttle-backpressure-ctrl-liveness', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for throttle-backpressure-ctrl-liveness',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      _QaSessionHarness? harness;
      String? tabBId;
      String? tabCId;
      try {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        // Force relay mode by blackholing UDP before connect.
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );

        harness = await _QaSessionHarness.open(
          env,
          scenario: 'throttle-backpressure-ctrl-liveness',
        );
        final session = harness.session;
        final log = harness.log;

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.relay,
          reason:
              'throttle-backpressure-ctrl-liveness must start on relay when UDP is blackholed',
        );
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);

        final tabAId = (session.activeTab ?? session.tabs.first).id;

        // Open a temp tab (tabB) to absorb the ~64 KiB stream.
        expect(
          await session.newTab(),
          isTrue,
          reason: 'initial temp tabB creation must succeed',
        );
        await _waitUntil(
          () =>
              session.tabs.length == 2 &&
              session.activeTab != null &&
              session.activeTab!.id != tabAId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'temp tabB settled before throttle',
        );
        tabBId = session.activeTab!.id;
        await Future<void>.delayed(const Duration(milliseconds: 250));

        // Apply 32 KiB/s per-direction TCP throttle.
        final impairResp = await _postFaultJson(
          env.faultCtrlUrl,
          '/impair',
          <String, Object?>{'rate_bps': 32768},
        );
        log.log(
          'step',
          '[throttle-backpressure-ctrl-liveness] enabled rate_bps=32768 resp=$impairResp',
          extra: {
            'scenario': 'throttle-backpressure-ctrl-liveness',
            'impair': impairResp,
          },
        );

        // Stream ~64 KiB of PTY output (1024 lines * 64 bytes = 65536 bytes).
        final preStreamEventIdx = log.events.length;
        session.sendText(
          'seq 1 1024 | awk \'{printf "%063d\\n", \$1}\' && '
          '${_echoMarker('THROTTLE_STREAM_DONE')}',
        );
        await Future<void>.delayed(const Duration(milliseconds: 150));

        // Concurrently issue refreshState() and newTab() while the 64 KiB
        // PTY burst is saturating the 32 KiB/s throttled relay link.
        session.refreshState();
        final createdC = await session.newTab();
        expect(
          createdC,
          isTrue,
          reason: 'newTab() during 32 KiB/s backpressure must succeed',
        );

        await _waitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tabs.length == 3 &&
                  session.activeTab != null &&
                  session.activeTab!.id != tabAId &&
                  session.activeTab!.id != tabBId &&
                  !TerminalSessionController.isPendingTabId(
                    session.activeTab!.id,
                  )),
          timeout: const Duration(seconds: 25),
          description: 'tabC settled under 32 KiB/s backpressure',
        );
        tabCId = session.activeTab!.id;

        // Verify at least one ctrl_req(op=state, ok=true) succeeded during throttle.
        await _waitUntil(
          () => log.events.skip(preStreamEventIdx).any(
                (e) =>
                    e.kind == 'ctrl_req' &&
                    e.fields['op'] == 'state' &&
                    e.fields['ok'] == true,
              ),
          timeout: const Duration(seconds: 15),
          description: 'ctrl_req(state, ok=true) during 32 KiB/s throttle',
        );

        // Switch back to tabA and verify interactive echo is intact.
        expect(
          await session.selectTab(tabAId),
          isTrue,
          reason: 'selectTab(tabA) under throttle must succeed',
        );
        await _waitUntil(
          () => session.activeTab?.id == tabAId,
          timeout: const Duration(seconds: 15),
          description: 'switched back to tabA under throttle',
        );
        await Future<void>.delayed(const Duration(milliseconds: 200));

        session.sendText(_echoMarker('THROTTLE_END_OK'));
        await _waitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              _vtHasMarker(activeScreenText(session.terminal), 'THROTTLE_END_OK'),
          timeout: const Duration(seconds: 25),
          description: 'THROTTLE_END_OK on tabA after backpressure',
        );
        log.dumpVt('w2_throttle_end', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[throttle-backpressure-ctrl-liveness] tabs=${session.tabs.length} '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'throttle-backpressure-ctrl-liveness',
            'tab_count': session.tabs.length,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
          },
        );

        expect(harness.disconnectCount, 0);
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          _vtHasMarker(screen, 'THROTTLE_END_OK'),
          isTrue,
          reason: 'THROTTLE_END_OK must appear intact on tabA',
        );
      } on Object catch (err) {
        if (harness != null) {
          harness.log.dumpVt(
            'FAIL_throttle-backpressure-ctrl-liveness',
            harness.session.terminal,
          );
          harness.log.log(
            'assert_fail',
            '[throttle-backpressure-ctrl-liveness] $err',
            extra: {'scenario': 'throttle-backpressure-ctrl-liveness'},
          );
        }
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        if (harness != null) {
          await harness.cleanupTabIfPresent(tabCId);
          await harness.cleanupTabIfPresent(tabBId);
          await harness.close();
        }
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario W2-2: inflight-tab-op-during-roam
  if (selected.contains('inflight-tab-op-during-roam')) {
    test('inflight-tab-op-during-roam', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for inflight-tab-op-during-roam',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      _QaSessionHarness? harness;
      String? tabBId;
      try {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        harness = await _QaSessionHarness.open(
          env,
          scenario: 'inflight-tab-op-during-roam',
        );
        final session = harness.session;
        final log = harness.log;

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason: 'inflight-tab-op-during-roam must start on direct',
        );
        final tabAId = (session.activeTab ?? session.tabs.first).id;

        // Phase 1: Fire newTab() and immediately inject UDP existing_flows
        // blackhole + probeLink() while the RPC is in flight.
        log.log(
          'step',
          '[inflight-tab-op-during-roam] firing newTab() + UDP existing_flows blackhole + probeLink()',
          extra: {'scenario': 'inflight-tab-op-during-roam'},
        );
        final newTabFuture = session.newTab();
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'existing_flows', 'duration_ms': 15000},
        );
        session.probeLink();
        final created = await newTabFuture;
        log.log(
          'step',
          '[inflight-tab-op-during-roam] newTab() returned $created tabs=${session.tabs.length} route=${session.tunnelRoute?.kind}',
          extra: {
            'scenario': 'inflight-tab-op-during-roam',
            'created': created,
            'tab_count': session.tabs.length,
            'route': session.tunnelRoute?.kind,
          },
        );

        await _waitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tabs.length == 2 &&
                  session.activeTab != null &&
                  session.tabs.every(
                    (t) => !TerminalSessionController.isPendingTabId(t.id),
                  )),
          timeout: const Duration(seconds: 20),
          description: 'settled 2 non-pending tabs after in-flight newTab during UDP roam',
        );
        tabBId = session.tabs.firstWhere((t) => t.id != tabAId).id;
        expect(harness.disconnectCount, 0);
        expect(session.isConnected, isTrue);
        expect(session.tabs.length, 2);

        // Phase 2: Fire selectTab(tabA) and immediately inject UDP all
        // blackhole + probeLink() to force failover to relay mid-RPC.
        log.log(
          'step',
          '[inflight-tab-op-during-roam] firing selectTab($tabAId) + UDP all blackhole + probeLink()',
          extra: {'scenario': 'inflight-tab-op-during-roam', 'tab_a': tabAId},
        );
        final selectFuture = session.selectTab(tabAId);
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );
        session.probeLink();
        await selectFuture;

        await _waitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.relay &&
                  session.activeTab?.id == tabAId &&
                  !session.isCtrlDegraded &&
                  session.tabs.every(
                    (t) => !TerminalSessionController.isPendingTabId(t.id),
                  )),
          timeout: const Duration(seconds: 25),
          description: 'failover to relay with settled active tabA',
        );
        await Future<void>.delayed(const Duration(milliseconds: 250));

        session.sendText(_echoMarker('INFLIGHT_TAB_OK'));
        await _waitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              _vtHasMarker(activeScreenText(session.terminal), 'INFLIGHT_TAB_OK'),
          timeout: const Duration(seconds: 15),
          description: 'INFLIGHT_TAB_OK on tabA after relay failover',
        );
        log.dumpVt('w2_inflight_tab_ok', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[inflight-tab-op-during-roam] route=${session.tunnelRoute?.kind} '
              'active=${session.activeTab?.id} tabs=${session.tabs.length} '
              'disconnectCount=${harness.disconnectCount}',
          extra: {
            'scenario': 'inflight-tab-op-during-roam',
            'route': session.tunnelRoute?.kind,
            'active_tab': session.activeTab?.id,
            'tab_count': session.tabs.length,
            'disconnect_count': harness.disconnectCount,
          },
        );

        expect(harness.disconnectCount, 0);
        expect(session.isConnected, isTrue);
        expect(session.tunnelRoute?.kind, TunnelRouteKind.relay);
        expect(session.activeTab?.id, tabAId);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          _vtHasMarker(screen, 'INFLIGHT_TAB_OK'),
          isTrue,
          reason: 'INFLIGHT_TAB_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        if (harness != null) {
          harness.log.dumpVt(
            'FAIL_inflight-tab-op-during-roam',
            harness.session.terminal,
          );
          harness.log.log(
            'assert_fail',
            '[inflight-tab-op-during-roam] $err',
            extra: {'scenario': 'inflight-tab-op-during-roam'},
          );
        }
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        if (harness != null) {
          await harness.cleanupTabIfPresent(tabBId);
          await harness.close();
        }
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario W2-3: mid-handshake-connect-fault
  if (selected.contains('mid-handshake-connect-fault')) {
    test('mid-handshake-connect-fault', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for mid-handshake-connect-fault',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      _QaSessionHarness? harness;
      try {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        // Inject a 1.5s TCP + UDP blackout BEFORE calling open().
        await _postFaultJson(
          env.faultCtrlUrl,
          '/profile',
          <String, Object?>{'profile': 'blackhole', 'duration_ms': 1500},
        );
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all', 'duration_ms': 1500},
        );

        harness = await _QaSessionHarness.open(
          env,
          scenario: 'mid-handshake-connect-fault',
          maxAutoReconnectAttempts: 3,
        );
        final session = harness.session;
        final log = harness.log;

        // Ensure base slow impairment is restored if running under slow net.
        if (baseProfile == 'slow') {
          await _bestEffortResetFaults(
            env.faultCtrlUrl,
            tcpProfile: baseProfile,
            restoreSlowUdp: true,
          );
        }

        session.sendText(_echoMarker('MID_HANDSHAKE_OK'));
        await _waitUntil(
          () =>
              !session.isConnected ||
              _vtHasMarker(activeScreenText(session.terminal), 'MID_HANDSHAKE_OK'),
          timeout: const Duration(seconds: 15),
          description: 'MID_HANDSHAKE_OK after mid-handshake connect fault',
        );
        log.dumpVt('w2_mid_handshake_ok', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[mid-handshake-connect-fault] route=${session.tunnelRoute?.kind} '
              'isConnected=${session.isConnected} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'mid-handshake-connect-fault',
            'route': session.tunnelRoute?.kind,
            'is_connected': session.isConnected,
            'is_ctrl_degraded': session.isCtrlDegraded,
          },
        );

        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          _vtHasMarker(screen, 'MID_HANDSHAKE_OK'),
          isTrue,
          reason: 'MID_HANDSHAKE_OK must appear in conduit_vt after recovery',
        );
      } on Object catch (err) {
        if (harness != null) {
          harness.log.dumpVt(
            'FAIL_mid-handshake-connect-fault',
            harness.session.terminal,
          );
          harness.log.log(
            'assert_fail',
            '[mid-handshake-connect-fault] $err',
            extra: {'scenario': 'mid-handshake-connect-fault'},
          );
        }
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        if (harness != null) {
          await harness.close();
        }
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario W2-4: dual-client-same-muxer
  if (selected.contains('dual-client-same-muxer')) {
    test('dual-client-same-muxer', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for dual-client-same-muxer',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      _QaSessionHarness? harnessA;
      _QaSessionHarness? harnessB;
      String? tabBId;
      try {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        // Open TWO TerminalSessionController instances concurrently to the SAME
        // qa-node and SAME muxer, assigning each handle as soon as it resolves
        // so finally always closes both even if the other fails.
        final openA = _QaSessionHarness.open(
          env,
          scenario: 'dual-client-same-muxer-A',
        ).then((h) => harnessA = h);
        final openB = _QaSessionHarness.open(
          env,
          scenario: 'dual-client-same-muxer-B',
        ).then((h) => harnessB = h);
        final results = await Future.wait<_QaSessionHarness>([openA, openB]);
        final hA = results[0];
        final hB = results[1];
        final sessionA = hA.session;
        final sessionB = hB.session;
        final log = hA.log;

        final tabAId = (sessionA.activeTab ?? sessionA.tabs.first).id;
        final initialTabCount = sessionA.tabs.length;

        // harnessA creates a new tab and echoes a marker.
        expect(
          await sessionA.newTab(),
          isTrue,
          reason: 'harnessA.newTab() must succeed',
        );
        await _waitUntil(
          () =>
              sessionA.tabs.length == initialTabCount + 1 &&
              sessionA.activeTab != null &&
              sessionA.activeTab!.id != tabAId &&
              !TerminalSessionController.isPendingTabId(sessionA.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'harnessA tabB settled',
        );
        tabBId = sessionA.activeTab!.id;
        await Future<void>.delayed(const Duration(milliseconds: 250));

        sessionA.sendText(_echoMarker('DUAL_A_TAB2_OK'));
        await _waitUntil(
          () => _vtHasMarker(activeScreenText(sessionA.terminal), 'DUAL_A_TAB2_OK'),
          timeout: const Duration(seconds: 15),
          description: 'DUAL_A_TAB2_OK on harnessA',
        );

        // harnessB must converge to the new tab count and observe tabBId.
        await _waitUntil(
          () =>
              sessionB.tabs.length == initialTabCount + 1 &&
              sessionB.tabs.any((t) => t.id == tabBId),
          timeout: const Duration(seconds: 15),
          description: 'harnessB converged to new tab count',
        );

        // Inject a UDP roam on qa-node and verify BOTH clients stay connected
        // and interactive.
        log.log(
          'step',
          '[dual-client-same-muxer] injecting UDP existing_flows roam',
          extra: {'scenario': 'dual-client-same-muxer'},
        );
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'existing_flows', 'duration_ms': 15000},
        );
        sessionA.probeLink();
        sessionB.probeLink();

        await _waitUntil(
          () =>
              harnessA!.disconnectCount > 0 ||
              harnessB!.disconnectCount > 0 ||
              (sessionA.isConnected &&
                  sessionB.isConnected &&
                  !(sessionA.tunnelRoute?.linkDown ?? false) &&
                  !(sessionB.tunnelRoute?.linkDown ?? false) &&
                  !sessionA.isCtrlDegraded &&
                  !sessionB.isCtrlDegraded),
          timeout: const Duration(seconds: 20),
          description: 'both dual clients recovered after UDP roam',
        );

        sessionA.sendText(_echoMarker('DUAL_A_ROAM_OK'));
        await _waitUntil(
          () =>
              harnessA!.disconnectCount > 0 ||
              !sessionA.isConnected ||
              _vtHasMarker(activeScreenText(sessionA.terminal), 'DUAL_A_ROAM_OK'),
          timeout: const Duration(seconds: 15),
          description: 'DUAL_A_ROAM_OK on harnessA',
        );

        sessionB.sendText(_echoMarker('DUAL_B_ROAM_OK'));
        await _waitUntil(
          () =>
              harnessB!.disconnectCount > 0 ||
              !sessionB.isConnected ||
              _vtHasMarker(activeScreenText(sessionB.terminal), 'DUAL_B_ROAM_OK'),
          timeout: const Duration(seconds: 15),
          description: 'DUAL_B_ROAM_OK on harnessB',
        );

        log.log(
          'summary',
          '[dual-client-same-muxer] A(route=${sessionA.tunnelRoute?.kind}, '
              'disconnects=${hA.disconnectCount}, tabs=${sessionA.tabs.length}) '
              'B(route=${sessionB.tunnelRoute?.kind}, '
              'disconnects=${hB.disconnectCount}, tabs=${sessionB.tabs.length})',
          extra: {
            'scenario': 'dual-client-same-muxer',
            'a_route': sessionA.tunnelRoute?.kind,
            'b_route': sessionB.tunnelRoute?.kind,
            'a_disconnects': hA.disconnectCount,
            'b_disconnects': hB.disconnectCount,
          },
        );

        expect(hA.disconnectCount, 0);
        expect(hB.disconnectCount, 0);
        expect(sessionA.isConnected, isTrue);
        expect(sessionB.isConnected, isTrue);
        expect(sessionA.isCtrlDegraded, isFalse);
        expect(sessionB.isCtrlDegraded, isFalse);
        expect(
          _vtHasMarker(activeScreenText(sessionA.terminal), 'DUAL_A_ROAM_OK'),
          isTrue,
        );
        expect(
          _vtHasMarker(activeScreenText(sessionB.terminal), 'DUAL_B_ROAM_OK'),
          isTrue,
        );
      } on Object catch (err) {
        final failedA = harnessA;
        if (failedA != null) {
          failedA.log.dumpVt(
            'FAIL_dual-client-same-muxer_A',
            failedA.session.terminal,
          );
          failedA.log.log(
            'assert_fail',
            '[dual-client-same-muxer] $err',
            extra: {'scenario': 'dual-client-same-muxer'},
          );
        }
        final failedB = harnessB;
        if (failedB != null) {
          failedB.log.dumpVt(
            'FAIL_dual-client-same-muxer_B',
            failedB.session.terminal,
          );
        }
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        final closeA = harnessA;
        if (closeA != null) {
          await closeA.cleanupTabIfPresent(tabBId);
          await closeA.close();
        }
        final closeB = harnessB;
        if (closeB != null) {
          await closeB.close();
        }
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario W2-5: relay-server-restart
  if (selected.contains('relay-server-restart')) {
    test('relay-server-restart', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for relay-server-restart',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      _QaSessionHarness? harnessDirect;
      _QaSessionHarness? harnessRelay;
      try {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        // Phase A (Direct): open on direct, restart relay, verify live Direct
        // session is completely unaffected.
        harnessDirect = await _QaSessionHarness.open(
          env,
          scenario: 'relay-server-restart-direct',
        );
        final directSession = harnessDirect.session;
        final directLog = harnessDirect.log;

        expect(
          directSession.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason: 'relay-server-restart Phase A must start on direct',
        );

        directLog.log(
          'step',
          '[relay-server-restart] Phase A: POST /relay/restart while on direct',
          extra: {'scenario': 'relay-server-restart', 'phase': 'direct'},
        );
        final restartRespA = await _postFaultJson(
          env.faultCtrlUrl,
          '/relay/restart',
        );
        expect(restartRespA['restarted'], isTrue);

        directSession.sendText(_echoMarker('RELAY_RESTART_DIRECT_OK'));
        await _waitUntil(
          () =>
              harnessDirect!.disconnectCount > 0 ||
              !directSession.isConnected ||
              _vtHasMarker(
                activeScreenText(directSession.terminal),
                'RELAY_RESTART_DIRECT_OK',
              ),
          timeout: const Duration(seconds: 15),
          description: 'RELAY_RESTART_DIRECT_OK after relay restart',
        );
        directLog.dumpVt('w2_relay_restart_direct', directSession.terminal);

        expect(harnessDirect.disconnectCount, 0);
        expect(directSession.isConnected, isTrue);
        expect(directSession.tunnelRoute?.kind, TunnelRouteKind.direct);
        expect(
          _vtHasMarker(
            activeScreenText(directSession.terminal),
            'RELAY_RESTART_DIRECT_OK',
          ),
          isTrue,
        );

        await harnessDirect.close();
        harnessDirect = null;

        // Phase B (Relay): blackhole UDP so session rides relay, restart relay,
        // verify Relay session recovers cleanly.
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );
        harnessRelay = await _QaSessionHarness.open(
          env,
          scenario: 'relay-server-restart-relay',
        );
        final relaySession = harnessRelay.session;
        final relayLog = harnessRelay.log;

        expect(
          relaySession.tunnelRoute?.kind,
          TunnelRouteKind.relay,
          reason: 'relay-server-restart Phase B must start on relay',
        );

        relayLog.log(
          'step',
          '[relay-server-restart] Phase B: POST /relay/restart while on relay',
          extra: {'scenario': 'relay-server-restart', 'phase': 'relay'},
        );
        final restartRespB = await _postFaultJson(
          env.faultCtrlUrl,
          '/relay/restart',
        );
        expect(restartRespB['restarted'], isTrue);

        await _waitUntil(
          () =>
              harnessRelay!.disconnectCount > 0 ||
              !relaySession.isConnected ||
              (relaySession.isConnected &&
                  !(relaySession.tunnelRoute?.linkDown ?? false) &&
                  !relaySession.isCtrlDegraded),
          timeout: const Duration(seconds: 25),
          description: 'relay session recovered after POST /relay/restart',
        );

        final postRestartIdx = relayLog.events.length;
        relaySession.refreshState();
        relaySession.sendText(_echoMarker('RELAY_RESTART_RELAY_OK'));
        await _waitUntil(
          () =>
              harnessRelay!.disconnectCount > 0 ||
              !relaySession.isConnected ||
              (_vtHasMarker(
                    activeScreenText(relaySession.terminal),
                    'RELAY_RESTART_RELAY_OK',
                  ) &&
                  !relaySession.isCtrlDegraded &&
                  relayLog.events.skip(postRestartIdx).any(
                        (e) =>
                            e.kind == 'ctrl_req' &&
                            e.fields['op'] == 'state' &&
                            e.fields['ok'] == true,
                      )),
          timeout: const Duration(seconds: 20),
          description:
              'RELAY_RESTART_RELAY_OK and post-restart ctrl_req(state, ok=true) after relay restart',
        );
        relayLog.dumpVt('w2_relay_restart_relay', relaySession.terminal);

        relayLog.log(
          'summary',
          '[relay-server-restart] Phase B recovered route=${relaySession.tunnelRoute?.kind} '
              'disconnectCount=${harnessRelay.disconnectCount} '
              'isCtrlDegraded=${relaySession.isCtrlDegraded}',
          extra: {
            'scenario': 'relay-server-restart',
            'route': relaySession.tunnelRoute?.kind,
            'disconnect_count': harnessRelay.disconnectCount,
            'is_ctrl_degraded': relaySession.isCtrlDegraded,
          },
        );

        expect(harnessRelay.disconnectCount, 0);
        expect(relaySession.isConnected, isTrue);
        expect(relaySession.isCtrlDegraded, isFalse);
        expect(
          _vtHasMarker(
            activeScreenText(relaySession.terminal),
            'RELAY_RESTART_RELAY_OK',
          ),
          isTrue,
        );
      } on Object catch (err) {
        if (harnessDirect != null) {
          harnessDirect.log.dumpVt(
            'FAIL_relay-server-restart_direct',
            harnessDirect.session.terminal,
          );
          harnessDirect.log.log(
            'assert_fail',
            '[relay-server-restart] $err',
            extra: {'scenario': 'relay-server-restart', 'phase': 'direct'},
          );
        }
        if (harnessRelay != null) {
          harnessRelay.log.dumpVt(
            'FAIL_relay-server-restart_relay',
            harnessRelay.session.terminal,
          );
          harnessRelay.log.log(
            'assert_fail',
            '[relay-server-restart] $err',
            extra: {'scenario': 'relay-server-restart', 'phase': 'relay'},
          );
        }
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        if (harnessDirect != null) {
          await harnessDirect.close();
        }
        if (harnessRelay != null) {
          await harnessRelay.close();
        }
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario W2-6: tcp-rst-vs-fin-recovery
  if (selected.contains('tcp-rst-vs-fin-recovery')) {
    test('tcp-rst-vs-fin-recovery', () async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for tcp-rst-vs-fin-recovery',
      );
      final baseProfile = _baseNetProfile(env.netProfile);
      _QaSessionHarness? harness;
      try {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        // Force session onto relay.
        await _postFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );

        harness = await _QaSessionHarness.open(
          env,
          scenario: 'tcp-rst-vs-fin-recovery',
        );
        final session = harness.session;
        final log = harness.log;

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.relay,
          reason: 'tcp-rst-vs-fin-recovery must start on relay',
        );
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);

        // Inject an immediate TCP RST via POST /drop {"rst": true}.
        final dropResp = await _postFaultJson(
          env.faultCtrlUrl,
          '/drop',
          <String, Object?>{'rst': true},
        );
        log.log(
          'step',
          '[tcp-rst-vs-fin-recovery] injected TCP RST drop resp=$dropResp',
          extra: {
            'scenario': 'tcp-rst-vs-fin-recovery',
            'drop_resp': dropResp,
          },
        );
        expect(
          (dropResp['dropped'] as num?)?.toInt() ?? 0,
          greaterThanOrEqualTo(1),
          reason: 'POST /drop {"rst": true} must drop at least 1 live TCP conn',
        );
        expect(dropResp['rst'], isTrue);

        // Give transparent resume + RelayPool time to retire the reset socket
        // and recover cleanly.
        await _waitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (session.isConnected &&
                  !(session.tunnelRoute?.linkDown ?? false) &&
                  !session.isCtrlDegraded),
          timeout: const Duration(seconds: 20),
          description: 'session recovered after TCP RST',
        );

        final postRstIdx = log.events.length;
        session.refreshState();
        session.sendText(_echoMarker('TCP_RST_RECOVERED_OK'));
        await _waitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (_vtHasMarker(
                    activeScreenText(session.terminal),
                    'TCP_RST_RECOVERED_OK',
                  ) &&
                  !session.isCtrlDegraded &&
                  log.events.skip(postRstIdx).any(
                        (e) =>
                            e.kind == 'ctrl_req' &&
                            e.fields['op'] == 'state' &&
                            e.fields['ok'] == true,
                      )),
          timeout: const Duration(seconds: 20),
          description: 'TCP_RST_RECOVERED_OK and ctrl_req(state, ok=true) after TCP RST',
        );
        log.dumpVt('w2_tcp_rst_recovered', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[tcp-rst-vs-fin-recovery] route=${session.tunnelRoute?.kind} '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'tcp-rst-vs-fin-recovery',
            'route': session.tunnelRoute?.kind,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
          },
        );

        expect(harness.disconnectCount, 0);
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          _vtHasMarker(screen, 'TCP_RST_RECOVERED_OK'),
          isTrue,
          reason: 'TCP_RST_RECOVERED_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        if (harness != null) {
          harness.log.dumpVt(
            'FAIL_tcp-rst-vs-fin-recovery',
            harness.session.terminal,
          );
          harness.log.log(
            'assert_fail',
            '[tcp-rst-vs-fin-recovery] $err',
            extra: {'scenario': 'tcp-rst-vs-fin-recovery'},
          );
        }
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        if (harness != null) {
          await harness.close();
        }
      }
    }, timeout: const Timeout(Duration(minutes: 2)));
  }

  // Scenario 6: chaos (long-lived single-session churn + interleaved faults)
  if (selected.contains('chaos')) {
    test('chaos', () async {
      final seedEnv = Platform.environment['QA_SEED']?.trim() ?? '';
      final seed = int.tryParse(seedEnv) ??
          (DateTime.now().millisecondsSinceEpoch & 0x7fffffff);
      final stepsEnv = Platform.environment['QA_CHAOS_STEPS']?.trim() ?? '';
      final steps = (int.tryParse(stepsEnv) ?? 16).clamp(4, 100);
      final rng = Random(seed);

      // Reset netfault to env.netProfile (or clean if drop/blackhole) and UDP
      // to clean so the long-lived session can connect cleanly before
      // mid-flight faults run.
      final baseNetProfile = _baseNetProfile(env.netProfile);
      await _bestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseNetProfile,
        restoreSlowUdp: baseNetProfile == 'slow',
      );

      final harness = await _QaSessionHarness.open(env, scenario: 'chaos');
      final session = harness.session;
      final log = harness.log;
      final opCounts = <String, int>{};
      void bumpOp(String name) => opCounts[name] = (opCounts[name] ?? 0) + 1;

      Future<void> waitSettled({Duration timeout = const Duration(seconds: 15)}) {
        return _waitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tabs.isNotEmpty &&
                  session.activeTab != null &&
                  session.tabs.every(
                    (t) => !TerminalSessionController.isPendingTabId(t.id),
                  )),
          timeout: timeout,
          description: '[chaos seed=$seed] tabs settled',
        );
      }

      Future<void> verifyEcho(String marker, {required String context}) async {
        final deadline = DateTime.now().add(
          env.responseBudget + const Duration(seconds: 5),
        );
        session.sendText(_echoMarker(marker));
        await _waitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              _vtHasMarker(activeScreenText(session.terminal), marker),
          deadline: deadline,
          description: '[chaos seed=$seed] $marker ($context)',
        );
        expect(
          harness.disconnectCount,
          0,
          reason: '[chaos seed=$seed] disconnected during $context',
        );
        expect(
          session.isConnected,
          isTrue,
          reason: '[chaos seed=$seed] not connected during $context',
        );
        expect(
          _vtHasMarker(activeScreenText(session.terminal), marker),
          isTrue,
          reason: '[chaos seed=$seed] $marker missing ($context)',
        );
        _assertTerminalBufferSane(
          session.terminal,
          context: 'chaos seed=$seed $context',
        );
      }

      try {
        log.log(
          'step',
          '[chaos] start seed=$seed steps=$steps muxer=${env.muxer} net=$baseNetProfile',
          extra: {
            'scenario': 'chaos',
            'seed': seed,
            'steps': steps,
          },
        );
        // ignore: avoid_print
        print('[chaos] seed=$seed steps=$steps muxer=${env.muxer} net=$baseNetProfile');

        // -----------------------------------------------------------------
        // Phase 1: Deterministic multi-op churn inside ONE long-lived session.
        // Exercises select -> new -> close(active) and rapid double-switch
        // back-to-back without reopening the SSH session.
        // -----------------------------------------------------------------
        final tabAId = (session.activeTab ?? session.tabs.first).id;
        await verifyEcho('CHAOS_A0', context: 'phase1 initial tabA');

        expect(await session.newTab(), isTrue, reason: 'phase1 newTab(B)');
        await _waitUntil(
          () =>
              session.tabs.length >= 2 &&
              session.activeTab != null &&
              session.activeTab!.id != tabAId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: '[chaos seed=$seed] phase1 Tab B settled',
        );
        final tabBId = session.activeTab!.id;
        await Future<void>.delayed(const Duration(milliseconds: 250));
        await verifyEcho('CHAOS_B0', context: 'phase1 tabB');

        // select(A) -> newTab(C) -> closeTab(C): verifies retargeting on new &
        // close after a prior select in the same session.
        expect(await session.selectTab(tabAId), isTrue);
        await _waitUntil(
          () => session.activeTab?.id == tabAId,
          timeout: const Duration(seconds: 15),
          description: '[chaos seed=$seed] phase1 select(A)',
        );
        expect(await session.newTab(), isTrue, reason: 'phase1 newTab(C)');
        await _waitUntil(
          () =>
              session.tabs.length >= 3 &&
              session.activeTab != null &&
              session.activeTab!.id != tabAId &&
              session.activeTab!.id != tabBId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: '[chaos seed=$seed] phase1 Tab C settled',
        );
        final tabCId = session.activeTab!.id;
        expect(await session.closeTab(tabCId), isTrue);
        await _waitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              session.tabs.every((t) => t.id != tabCId),
          timeout: const Duration(seconds: 15),
          description: '[chaos seed=$seed] phase1 closeTab(C) settled',
        );
        expect(harness.disconnectCount, 0);
        expect(session.isConnected, isTrue);

        // Rapid double-switch: select(B) immediately followed by select(A)
        // without waiting for B's replay to settle.
        final sw1 = session.selectTab(tabBId);
        await Future<void>.delayed(const Duration(milliseconds: 30));
        final sw2 = session.selectTab(tabAId);
        await Future.wait(<Future<bool>>[sw1, sw2]);
        await _waitUntil(
          () => session.activeTab?.id == tabAId,
          timeout: const Duration(seconds: 15),
          description: '[chaos seed=$seed] phase1 rapid double-switch -> A',
        );
        await Future<void>.delayed(const Duration(milliseconds: 200));
        await verifyEcho('CHAOS_RAPID_OK', context: 'phase1 after rapid double-switch');

        // -----------------------------------------------------------------
        // Phase 2: Seeded random interleaved operations.
        // -----------------------------------------------------------------
        var faultInjected = false;
        final faultStep = env.faultCtrlUrl.isNotEmpty
            ? (steps ~/ 2).clamp(2, steps - 2)
            : -1;

        for (var step = 0; step < steps; step++) {
          expect(
            harness.disconnectCount,
            0,
            reason: '[chaos seed=$seed] unexpected disconnect before step $step',
          );
          expect(
            session.isConnected,
            isTrue,
            reason: '[chaos seed=$seed] session not connected before step $step',
          );

          // Inject one mid-flight blackhole + drop overlapping a ctrl refresh.
          if (step == faultStep && !faultInjected) {
            faultInjected = true;
            bumpOp('mid_flight_fault');
            log.log(
              'step',
              '[chaos] step=$step mid_flight_fault (2.5s blackhole + drop)',
              extra: {'scenario': 'chaos', 'seed': seed, 'step': step},
            );
            session.refreshState();
            await _postFaultJson(
              env.faultCtrlUrl,
              '/profile',
              <String, Object?>{'profile': 'blackhole', 'duration_ms': 2500},
            );
            await _postFaultJson(env.faultCtrlUrl, '/drop');
            await Future<void>.delayed(const Duration(milliseconds: 2800));
            await _postFaultJson(
              env.faultCtrlUrl,
              '/profile',
              <String, Object?>{'profile': baseNetProfile},
            );
            session.refreshState();
            await _waitUntil(
              () =>
                  session.status == TerminalConnectionStatus.disconnected ||
                  session.status == TerminalConnectionStatus.failed ||
                  (session.isConnected && !session.isCtrlDegraded),
              timeout: const Duration(seconds: 25),
              description: '[chaos seed=$seed] recovery after mid-flight fault',
            );
            await verifyEcho(
              'CHAOS_FAULT_OK_$step',
              context: 'step $step after mid-flight fault',
            );
            continue;
          }

          await waitSettled();
          final tabs = session.tabs;
          final activeId = session.activeTab?.id ?? tabs.first.id;
          final roll = rng.nextInt(100);

          if (roll < 20 && tabs.length < 4) {
            // Create a new tab.
            bumpOp('new_tab');
            final prevCount = tabs.length;
            log.log(
              'tab_action',
              '[chaos] step=$step newTab (prev=$prevCount)',
              extra: {'scenario': 'chaos', 'seed': seed, 'step': step},
            );
            final ok = await session.newTab();
            expect(ok, isTrue, reason: '[chaos seed=$seed] step $step newTab');
            await _waitUntil(
              () =>
                  session.tabs.length > prevCount &&
                  session.tabs.every(
                    (t) => !TerminalSessionController.isPendingTabId(t.id),
                  ),
              timeout: const Duration(seconds: 15),
              description: '[chaos seed=$seed] step $step newTab settled',
            );
          } else if (roll < 48 && tabs.length >= 2) {
            // Single or rapid 2-hop tab switch.
            final others = tabs.where((t) => t.id != activeId).toList();
            final target1 = others[rng.nextInt(others.length)].id;
            final doRapidDouble = rng.nextBool() && tabs.length >= 2;
            if (doRapidDouble) {
              bumpOp('rapid_double_switch');
              final target2 = tabs[rng.nextInt(tabs.length)].id;
              log.log(
                'tab_action',
                '[chaos] step=$step rapid_switch $target1 -> $target2',
                extra: {'scenario': 'chaos', 'seed': seed, 'step': step},
              );
              final f1 = session.selectTab(target1);
              await Future<void>.delayed(
                Duration(milliseconds: rng.nextInt(60)),
              );
              final f2 = session.selectTab(target2);
              await Future.wait(<Future<bool>>[f1, f2]);
              await _waitUntil(
                () => session.activeTab?.id == target2,
                timeout: const Duration(seconds: 15),
                description:
                    '[chaos seed=$seed] step $step rapid_switch -> $target2',
              );
            } else {
              bumpOp('select_tab');
              log.log(
                'tab_action',
                '[chaos] step=$step selectTab($target1)',
                extra: {'scenario': 'chaos', 'seed': seed, 'step': step},
              );
              expect(await session.selectTab(target1), isTrue);
              await _waitUntil(
                () => session.activeTab?.id == target1,
                timeout: const Duration(seconds: 15),
                description: '[chaos seed=$seed] step $step select($target1)',
              );
            }
          } else if (roll < 62 && tabs.length >= 2) {
            // Close a NON-active tab and verify active tab is preserved.
            bumpOp('close_non_active');
            final others = tabs.where((t) => t.id != activeId).toList();
            final victim = others[rng.nextInt(others.length)].id;
            log.log(
              'tab_action',
              '[chaos] step=$step closeNonActive($victim) active=$activeId',
              extra: {'scenario': 'chaos', 'seed': seed, 'step': step},
            );
            expect(await session.closeTab(victim), isTrue);
            await _waitUntil(
              () => session.tabs.every((t) => t.id != victim),
              timeout: const Duration(seconds: 15),
              description:
                  '[chaos seed=$seed] step $step closeNonActive($victim)',
            );
            expect(
              session.activeTab?.id,
              activeId,
              reason:
                  '[chaos seed=$seed] step $step closing non-active tab '
                  '$victim must preserve active tab $activeId',
            );
          } else if (roll < 74 && tabs.length >= 2) {
            // Close the ACTIVE tab and verify session survives & retargets.
            bumpOp('close_active');
            log.log(
              'tab_action',
              '[chaos] step=$step closeActive($activeId)',
              extra: {'scenario': 'chaos', 'seed': seed, 'step': step},
            );
            expect(await session.closeTab(activeId), isTrue);
            await _waitUntil(
              () =>
                  harness.disconnectCount > 0 ||
                  !session.isConnected ||
                  (session.tabs.every((t) => t.id != activeId) &&
                      session.activeTab != null &&
                      session.activeTab!.id != activeId),
              timeout: const Duration(seconds: 15),
              description:
                  '[chaos seed=$seed] step $step closeActive($activeId)',
            );
          } else if (roll < 86) {
            // Heavy burst output + long wrapped URL to exercise VT/transport.
            bumpOp('heavy_burst');
            final mark = 'CHAOS_BURST_${step}_OK';
            session.sendText(
              'seq 1 120 | sed "s/^/line-/" && '
              'echo "https://example.com/very/long/path/segment/'
              '0123456789abcdef0123456789abcdef/step-$step?q=chaos" && '
              '${_echoMarker(mark)}',
            );
            await _waitUntil(
              () =>
                  harness.disconnectCount > 0 ||
                  !session.isConnected ||
                  _vtHasMarker(activeScreenText(session.terminal), mark),
              timeout: const Duration(seconds: 15),
              description: '[chaos seed=$seed] step $step heavy_burst $mark',
            );
            _assertTerminalBufferSane(
              session.terminal,
              context: 'chaos seed=$seed step=$step heavy_burst',
            );
          } else {
            // Echo liveness check on current active tab.
            bumpOp('echo_verify');
            await verifyEcho('CHAOS_S${step}_OK', context: 'step $step echo');
          }
        }

        // -----------------------------------------------------------------
        // Phase 3: Global convergence & liveness oracle.
        // -----------------------------------------------------------------
        session.refreshState();
        await _waitUntil(
          () =>
              session.isConnected &&
              !session.isCtrlDegraded &&
              session.tabs.isNotEmpty &&
              session.activeTab != null &&
              session.tabs.every(
                (t) => !TerminalSessionController.isPendingTabId(t.id),
              ),
          timeout: const Duration(seconds: 15),
          description: '[chaos seed=$seed] final convergence',
        );

        final finalMark = 'CHAOS_FINAL_OK_$seed';
        await verifyEcho(finalMark, context: 'phase3 final liveness');
        log.dumpVt('6_chaos_final', session.terminal);

        final ctrlStateEvents = log.events
            .where(
              (e) =>
                  e.kind == 'state_applied' &&
                  e.fields['source'] == 'ctrl',
            )
            .toList();
        expect(
          ctrlStateEvents,
          isNotEmpty,
          reason: '[chaos seed=$seed] expected ctrl state_applied events',
        );
        final latestCtrlTabCount = ctrlStateEvents.last.fields['tab_count'];
        expect(
          latestCtrlTabCount,
          session.tabs.length,
          reason:
              '[chaos seed=$seed] final tab count must match ctrl ground truth',
        );
        expect(
          harness.disconnectCount,
          0,
          reason: '[chaos seed=$seed] expected zero disconnects during chaos',
        );
        expect(
          harness.minTabCountAfterAttach,
          greaterThanOrEqualTo(1),
          reason: '[chaos seed=$seed] tab count must never drop to 0',
        );

        log.log(
          'summary',
          '[chaos] PASS seed=$seed steps=$steps tabs=${session.tabs.length} '
              'disconnects=${harness.disconnectCount} ops=$opCounts',
          extra: {
            'scenario': 'chaos',
            'seed': seed,
            'steps': steps,
            'tab_count': session.tabs.length,
            'disconnect_count': harness.disconnectCount,
            'ops': opCounts,
          },
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_chaos', session.terminal);
        log.log(
          'assert_fail',
          '[chaos seed=$seed] $err',
          extra: {'scenario': 'chaos', 'seed': seed, 'ops': opCounts},
        );
        // ignore: avoid_print
        print('[chaos] FAILED — repro with QA_SCENARIOS=chaos QA_SEED=$seed');
        rethrow;
      } finally {
        await _bestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseNetProfile,
          restoreSlowUdp: baseNetProfile == 'slow',
        );
        // Tidy up extra tabs so subsequent runs start from a single tab.
        if (session.isConnected && session.tabs.length > 1) {
          final keepId = session.tabs.first.id;
          final extras = session.tabs
              .where((t) => t.id != keepId)
              .map((t) => t.id)
              .toList();
          for (final id in extras) {
            await harness.cleanupTabIfPresent(id);
          }
        }
        await harness.close();
      }
    }, timeout: const Timeout(Duration(minutes: 4)));
  }
}
