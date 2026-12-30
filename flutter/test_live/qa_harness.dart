// Headless cross-stack QA test suite for the real Flutter terminal stack:
//   TunnSshLibrary -> NativeSshTerminalRepository -> TunnCtrlClient ->
//   TerminalSessionController -> vt VtTerminal.
//
// Driven by `e2e/tools/qaharness` via `make qa` (sets TUNN_QA_ENV=<out>/env.json,
// TUNN_DIAL_LIB=<repo>/bin/libtunn.so, and optionally QA_SCENARIOS=<csv>).
// Plain `test()` — no testWidgets, no FakeAsync.
import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:isolate';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/native/tunn_native_library.dart';
import 'package:tunn_app/core/ssh/tunn_ssh_protocol.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/domain/room_repository.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/data/native_ssh_sftp_repository.dart';
import 'package:tunn_app/features/terminal/data/native_ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:vt/vt.dart';

const qaAllScenarios = <String>[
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
  'path-switch-under-load',
  'peer-relay-failover',
  'linkdown-ctrl-guard-and-reconnect',
  'throttle-backpressure-ctrl-liveness',
  'inflight-tab-op-during-roam',
  'mid-handshake-connect-fault',
  'dual-client-same-muxer',
  'relay-server-restart',
  'tcp-rst-vs-fin-recovery',
  'l2-rehydrate-active-tab',
  'l2-rehydrate-missed-output',
  'l2-rehydrate-cold-start',
  'l2-rehydrate-grace-expired',
  'chaos',
];

const _validTunnelRouteKinds = <String>{
  TunnelRouteKind.direct,
  TunnelRouteKind.directWan,
  TunnelRouteKind.peerRelay,
  TunnelRouteKind.relay,
};

class QaEnv {
  const QaEnv({
    required this.proxyHost,
    required this.proxyPort,
    required this.callerKeyPath,
    required this.nodeName,
    required this.muxer,
    required this.netProfile,
    required this.faultCtrlUrl,
    required this.outDir,
    this.relayHostKey = '',
    this.nodeHostKey = '',
  });

  final String proxyHost;
  final int proxyPort;
  final String callerKeyPath;
  final String nodeName;
  final String muxer;
  final String netProfile;
  final String faultCtrlUrl;
  final String outDir;
  final String relayHostKey;
  final String nodeHostKey;

  /// Expected RTT for deadline math (`3s + 4*RTT`).
  Duration get expectedRtt =>
      netProfile == 'slow' ? const Duration(milliseconds: 250) : Duration.zero;

  Duration get responseBudget => const Duration(seconds: 3) + expectedRtt * 4;

  static QaEnv? loadFromEnvironment() {
    final path = Platform.environment['TUNN_QA_ENV'];
    if (path == null || path.isEmpty) {
      return null;
    }
    final raw =
        jsonDecode(File(path).readAsStringSync()) as Map<String, dynamic>;
    final proxyAddr = raw['proxy_addr'] as String;
    final colon = proxyAddr.lastIndexOf(':');
    return QaEnv(
      proxyHost: proxyAddr.substring(0, colon),
      proxyPort: int.parse(proxyAddr.substring(colon + 1)),
      callerKeyPath: raw['caller_key_path'] as String,
      nodeName: raw['node_name'] as String,
      muxer: raw['muxer'] as String,
      netProfile: raw['net_profile'] as String,
      faultCtrlUrl: (raw['fault_ctrl_url'] as String?) ?? '',
      outDir: raw['out_dir'] as String,
      relayHostKey: (raw['relay_host_key'] as String?) ?? '',
      nodeHostKey: (raw['node_host_key'] as String?) ?? '',
    );
  }
}

List<String> qaSelectedScenarios() {
  final raw = Platform.environment['QA_SCENARIOS']?.trim() ?? '';
  if (raw.isEmpty) {
    return qaAllScenarios;
  }
  final parsed = raw
      .split(',')
      .map((entry) => entry.trim())
      .where((entry) => entry.isNotEmpty)
      .toList();
  return parsed.isEmpty ? qaAllScenarios : parsed;
}

class QaRoomRepository implements RoomRepository {
  QaRoomRepository(this.identity, this.relay);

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

  @override
  Future<ActiveInvite?> loadActiveInvite() async => null;

  @override
  Future<void> saveActiveInvite(ActiveInvite? invite) async {}
}

class _UnusedRoomClient implements RoomClient {
  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async =>
      throw UnsupportedError('QA harness connects directly to the node');
}

class QaEventLogger {
  QaEventLogger(String outDir, {this.onEvent})
    : _file = File('$outDir/client_events.jsonl'),
      _outDir = outDir;

  final File _file;
  final String _outDir;
  final void Function(TerminalEvent event)? onEvent;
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
    onEvent?.call(event);
  }

  void dumpVt(String step, VtTerminal terminal) {
    final screen = activeScreenText(terminal);
    File('$_outDir/vt_dump_$step.txt').writeAsStringSync(screen);
  }
}

/// Returns the visible viewport rows of [terminal] (excluding scrollback).
String activeScreenText(VtTerminal terminal) {
  final viewport = VtViewport(terminal: terminal);
  try {
    final frame = viewport.update();
    final out = StringBuffer();
    for (final row in frame.viewportRows) {
      out.writeln(row.text.trimRight());
    }
    return out.toString();
  } finally {
    viewport.dispose();
  }
}

/// Shell command that PRINTS [marker] while the ECHOED command line never
/// contains the contiguous marker (bash concatenates the adjacent quoted
/// halves). This keeps a substring VT check from being satisfied by the
/// command echo rather than the shell's output.
String qaEchoMarker(String marker) {
  final mid = marker.length ~/ 2;
  return 'echo "${marker.substring(0, mid)}""${marker.substring(mid)}"\n';
}

/// Checks whether [marker] appears anywhere in the visible VT [screen].
///
/// Uses a substring check instead of exact line equality because muxer chrome
/// (e.g. tuios dock/rail, herdr sidebar) can share the same VT row as shell
/// output. Markers are sent via [qaEchoMarker] so the echoed command line never
/// contains the contiguous marker.
bool qaVtHasMarker(String screen, String marker) => screen.contains(marker);

void qaAssertTerminalBufferSane(
  VtTerminal terminal, {
  required String context,
}) {
  expect(
    terminal.rows,
    greaterThan(0),
    reason: '$context: rows must be positive',
  );
  expect(
    terminal.scrollbackRows,
    greaterThanOrEqualTo(0),
    reason: '$context: scrollbackRows must be non-negative',
  );
  expect(
    terminal.totalRows,
    greaterThan(0),
    reason: '$context: totalRows must be non-empty',
  );
  expect(
    terminal.scrollbackRows,
    lessThan(terminal.totalRows),
    reason: '$context: scrollbackRows must stay within totalRows',
  );
  expect(
    terminal.cursorY,
    inInclusiveRange(0, terminal.rows - 1),
    reason: '$context: cursorY must stay within viewport height',
  );
  expect(
    terminal.cursorX,
    greaterThanOrEqualTo(0),
    reason: '$context: cursorX must be non-negative',
  );
  // Ensure active screen reads cleanly without index errors.
  activeScreenText(terminal);
}

Future<void> qaWaitUntilDeadline(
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

Future<void> qaWaitUntil(
  bool Function() predicate, {
  required Duration timeout,
  required String description,
  Duration poll = const Duration(milliseconds: 50),
}) => qaWaitUntilDeadline(
  predicate,
  deadline: DateTime.now().add(timeout),
  description: description,
  poll: poll,
);

Future<Map<String, dynamic>> qaPostFaultJson(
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

Future<Map<String, dynamic>> qaGetFaultJson(String baseUrl, String path) async {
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

int qaUdpDroppedTotal(Map<String, dynamic> status) =>
    ((status['dropped_c2s'] as num?)?.toInt() ?? 0) +
    ((status['dropped_s2c'] as num?)?.toInt() ?? 0);

int qaUdpTotalFlows(Map<String, dynamic> status) =>
    (status['total_flows'] as num?)?.toInt() ?? 0;

String qaBaseNetProfile(String netProfile) =>
    (netProfile == 'clean' || netProfile == 'slow') ? netProfile : 'clean';

Future<void> qaBestEffortResetFaults(
  String faultCtrlUrl, {
  String? tcpProfile,
  bool restoreSlowUdp = false,
}) async {
  if (faultCtrlUrl.isEmpty) {
    return;
  }
  try {
    await qaPostFaultJson(faultCtrlUrl, '/udp/clean');
  } catch (_) {}
  if (restoreSlowUdp) {
    try {
      await qaPostFaultJson(faultCtrlUrl, '/udp/impair', <String, Object?>{
        'delay_ms': 60,
        'jitter_ms': 20,
        'loss_pct': 0,
      });
    } catch (_) {}
  }
  if (tcpProfile != null) {
    try {
      await qaPostFaultJson(faultCtrlUrl, '/profile', <String, Object?>{
        'profile': tcpProfile,
      });
    } catch (_) {}
  }
}

class QaSessionHarness {
  QaSessionHarness._({
    required this.log,
    required this.roomController,
    required this.session,
    required this.scenario,
  }) : _lastStatus = session.status {
    session.addListener(_onControllerChange);
  }

  final QaEventLogger log;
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
        extra: {'scenario': scenario, 'from': _lastStatus.name, 'to': st.name},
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

  static Future<QaSessionHarness> open(
    QaEnv env, {
    required String scenario,
    String? nodeName,
    String? nodeHostKey,
    int maxAutoReconnectAttempts = 0,
    Duration statePollInterval = const Duration(milliseconds: 500),
    void Function(TerminalEvent event)? onEvent,
    void Function(TunnelRoute route)? onTransportRoute,
  }) async {
    final targetNodeName = nodeName ?? env.nodeName;
    var resolvedNodeHostKey = nodeHostKey?.trim() ?? '';
    if (resolvedNodeHostKey.isEmpty && targetNodeName == env.nodeName) {
      resolvedNodeHostKey = env.nodeHostKey.trim();
    }
    if (resolvedNodeHostKey.isEmpty && env.faultCtrlUrl.isNotEmpty) {
      final hostKeys = await qaGetFaultJson(
        env.faultCtrlUrl,
        '/nodes/host_keys',
      );
      resolvedNodeHostKey = (hostKeys[targetNodeName] as String?)?.trim() ?? '';
    }
    final log = QaEventLogger(env.outDir, onEvent: onEvent);

    // Ensure libtunn.so is loaded via TUNN_DIAL_LIB.
    final nativeLib = TunnNativeLibrary.tryLoad();
    expect(
      nativeLib?.ssh,
      isNotNull,
      reason: 'TUNN_DIAL_LIB must load libtunn.so with tunn_ssh_* symbols',
    );

    final keyPem = File(env.callerKeyPath).readAsStringSync();
    final identity = RoomIdentity(
      privateKeyPem: keyPem,
      publicKeyOpenSsh: 'qa-caller',
      fingerprintSha256: '',
    );
    final relay = RelayConfig(
      host: env.proxyHost,
      port: env.proxyPort,
      hostKey: env.relayHostKey,
    );

    final roomController = RoomController(
      QaRoomRepository(identity, relay),
      _UnusedRoomClient(),
    );
    await roomController.init();
    final nodeHost = roomController.hostFor(
      RoomNode(
        name: targetNodeName,
        status: NodeStatus.online,
        hostKey: resolvedNodeHostKey,
      ),
    );

    RoomTarget? resolve(String id) {
      if (roomController.isRelayHost(id)) {
        return roomController.relayHost;
      }
      return null;
    }

    final sftpRepository = NativeSshSftpRepository(
      nativeLib!.ssh,
      resolveRelayHost: resolve,
    );
    final repository = NativeSshTerminalRepository(
      nativeLib.ssh,
      resolveRelayHost: resolve,
      openSharedSftp: sftpRepository.openShared,
      eventSink: log.recordTerminalEvent,
      // Observe real-time transport status events pushed by libtunn during
      // connect() before TerminalTunnelRouteTracker attaches on shell ready.
      // ignore: invalid_use_of_visible_for_testing_member
      createReceivePort: onTransportRoute == null
          ? null
          : () => _QaRouteSniffingReceivePort(ReceivePort(), onTransportRoute),
    );
    final session = TerminalSessionController(
      host: nodeHost,
      repository: repository,
      pollingPolicy: TerminalCtrlPollingPolicy.fixed(statePollInterval),
      // Disable silent auto-reconnect masking disconnects so any session drop
      // is observed immediately and cleanly.
      maxAutoReconnectAttempts: maxAutoReconnectAttempts,
      eventSink: log.recordTerminalEvent,
    );

    final harness = QaSessionHarness._(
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
      await qaWaitUntil(
        () =>
            session.status == TerminalConnectionStatus.failed ||
            (session.isConnected &&
                session.muxer.isNotEmpty &&
                session.tabs.isNotEmpty),
        timeout: const Duration(seconds: 20),
        description:
            '[$scenario] connected with live muxer state and initial tab',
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
      await qaWaitUntil(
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

  final List<String> _cleanupTabIds = <String>[];

  void registerCleanupTab(String tabId) {
    _cleanupTabIds.add(tabId);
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
      await qaWaitUntil(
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

/// Sends [marker] via [qaEchoMarker] and waits until [marker] appears in the
/// active VT screen (or [guard] returns true, when provided).
///
/// Exactly one of [timeout] or [deadline] must be supplied.
Future<void> qaEchoAndWait(
  QaSessionHarness harness,
  String marker, {
  Duration? timeout,
  DateTime? deadline,
  bool Function()? guard,
  String? description,
}) async {
  if ((timeout == null) == (deadline == null)) {
    throw ArgumentError(
      'qaEchoAndWait requires exactly one of timeout or deadline',
    );
  }
  harness.session.sendText(qaEchoMarker(marker));
  bool predicate() =>
      (guard != null && guard()) ||
      qaVtHasMarker(activeScreenText(harness.session.terminal), marker);
  final desc = description ?? '$marker in vt';
  if (deadline != null) {
    await qaWaitUntilDeadline(predicate, deadline: deadline, description: desc);
  } else {
    await qaWaitUntil(predicate, timeout: timeout!, description: desc);
  }
}

/// Runs a single-harness live QA scenario with standard fault-reset,
/// failure-dump, tab-cleanup, and teardown scaffolding.
///
/// If [beforeOpen] returns a non-null node name, it is passed as `nodeName` to
/// [QaSessionHarness.open]. Tabs registered via
/// [QaSessionHarness.registerCleanupTab] are cleaned up in reverse order in
/// `finally`, followed by [afterCleanup], fault reset (when
/// [requiresFaultCtrl] is true), and [QaSessionHarness.close].
Future<void> qaRunScenario(
  QaEnv env, {
  required String scenario,
  bool requiresFaultCtrl = false,
  int maxAutoReconnectAttempts = 0,
  Duration statePollInterval = const Duration(milliseconds: 500),
  Future<String?> Function()? beforeOpen,
  Future<void> Function()? afterCleanup,
  void Function(TerminalEvent event)? onEvent,
  void Function(TunnelRoute route)? onTransportRoute,
  required Future<void> Function(QaSessionHarness harness) body,
}) async {
  final baseProfile = qaBaseNetProfile(env.netProfile);
  if (requiresFaultCtrl) {
    expect(
      env.faultCtrlUrl,
      isNotEmpty,
      reason: 'env.json must provide fault_ctrl_url for $scenario',
    );
  }
  QaSessionHarness? harness;
  try {
    if (requiresFaultCtrl) {
      await qaBestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
    }
    final nodeName = beforeOpen != null ? await beforeOpen() : null;
    harness = await QaSessionHarness.open(
      env,
      scenario: scenario,
      nodeName: nodeName,
      maxAutoReconnectAttempts: maxAutoReconnectAttempts,
      statePollInterval: statePollInterval,
      onEvent: onEvent,
      onTransportRoute: onTransportRoute,
    );
    await body(harness);
  } on Object catch (err) {
    if (harness != null) {
      harness.log.dumpVt('FAIL_$scenario', harness.session.terminal);
      harness.log.log(
        'assert_fail',
        '[$scenario] $err',
        extra: {'scenario': scenario},
      );
    }
    rethrow;
  } finally {
    if (harness != null) {
      for (final tabId in harness._cleanupTabIds.reversed) {
        await harness.cleanupTabIfPresent(tabId);
      }
    }
    if (afterCleanup != null) {
      try {
        await afterCleanup();
      } catch (_) {}
    }
    if (requiresFaultCtrl) {
      await qaBestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
    }
    if (harness != null) {
      await harness.close();
    }
  }
}

void qaMain(
  Map<String, Future<void> Function(QaEnv env)> scenarios, {
  Map<String, Timeout> timeouts = const {},
}) {
  final env = QaEnv.loadFromEnvironment();
  if (env == null) {
    test(
      'qa (skipped: TUNN_QA_ENV not set)',
      () {},
      skip: 'TUNN_QA_ENV not set',
    );
    return;
  }

  final selected = qaSelectedScenarios();
  final unknown = selected
      .where((name) => !qaAllScenarios.contains(name))
      .toList();
  if (unknown.isNotEmpty) {
    test('qa-scenarios-validation', () {
      fail(
        'Unknown QA_SCENARIOS: ${unknown.join(', ')} '
        '(supported: ${qaAllScenarios.join(', ')})',
      );
    });
  }

  for (final name in qaAllScenarios) {
    final body = scenarios[name];
    if (body == null || !selected.contains(name)) {
      continue;
    }
    test(
      name,
      () => body(env),
      timeout: timeouts[name] ?? const Timeout(Duration(minutes: 2)),
    );
  }
}

class _QaRouteSniffingReceivePort extends StreamView<dynamic>
    implements ReceivePort {
  _QaRouteSniffingReceivePort(this._inner, this._onTransportRoute)
    : super(_inner);

  final ReceivePort _inner;
  final void Function(TunnelRoute route) _onTransportRoute;

  @override
  SendPort get sendPort => _inner.sendPort;

  @override
  void close() => _inner.close();

  @override
  StreamSubscription<dynamic> listen(
    void Function(dynamic message)? onData, {
    Function? onError,
    void Function()? onDone,
    bool? cancelOnError,
  }) {
    return _inner.listen(
      (message) {
        if (message is String) {
          final event = parseTunnSshEvent(message);
          if (event is TunnSshStatusEvent && event.route != null) {
            _onTransportRoute(event.route!);
          }
        }
        onData?.call(message);
      },
      onError: onError,
      onDone: onDone,
      cancelOnError: cancelOnError,
    );
  }
}
