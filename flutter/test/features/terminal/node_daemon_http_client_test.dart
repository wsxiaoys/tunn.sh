import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/features/terminal/data/node_daemon_http_client.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

import '../../support/core_doubles.dart';

String _httpJson(int status, Object body) => jsonEncode({
  'status': status,
  'body_b64': base64Encode(utf8.encode(jsonEncode(body))),
  'content_type': 'application/json',
});

String _decodeSelectUnit(String payloadB64) {
  final bytes = base64Decode(payloadB64);
  final len = ByteData.sublistView(bytes).getUint32(0, Endian.big);
  return utf8.decode(bytes.sublist(4, 4 + len));
}

void main() {
  group('collapseTabCwd', () {
    test('collapses POSIX home prefix and leaves unrelated paths intact', () {
      expect(collapseTabCwd('/home/dev', '/home/dev'), '~');
      expect(
        collapseTabCwd('/home/dev/workspace/app', '/home/dev'),
        '~/workspace/app',
      );
      expect(collapseTabCwd('/home/dev2/app', '/home/dev'), '/home/dev2/app');
      expect(collapseTabCwd('/var/log', '/home/dev'), '/var/log');
      expect(collapseTabCwd('~/already', '/home/dev'), '~/already');
    });

    test('collapses Windows drive home prefix case-insensitively', () {
      expect(
        collapseTabCwd(r'C:\Users\Alice\repo', r'C:\Users\Alice'),
        '~/repo',
      );
      expect(collapseTabCwd('c:/users/alice', 'C:/Users/Alice'), '~');
      expect(collapseTabCwd('D:/work/app', 'C:/Users/Alice'), 'D:/work/app');
    });
  });

  group('NodeDaemonHttpClient', () {
    test(
      'fetches GET /v1/status (stats + extensions) + GET /ext/app/v1/muxer/tabs, collapses tab cwds, preserves absolute active cwd and dims',
      () async {
        final ports = <int, ReceivePort>{};
        final events = <TerminalEvent>[];
        final backend = FakeTunnSshBackend(
          onUnixHttp: (sessionId, req, dartPort, dartApi) {
            final port = ports[dartPort]!;
            final path = req['path']! as String;
            scheduleMicrotask(() {
              if (path == '/ext/app/v1/muxer/tabs') {
                port.sendPort.send(
                  _httpJson(200, {
                    'muxer': 'herdr',
                    'home': '/home/dev',
                    'harnesses': [
                      {'id': 'claude', 'label': 'Claude Code'},
                    ],
                    'tabs': [
                      {
                        'id': 'pane-1',
                        'title': 'api',
                        'workspace': 'ws-1',
                        'cwd': '/home/dev/workspace/api',
                        'active': true,
                        'chat': true,
                        'cols': 140,
                        'rows': 42,
                      },
                      {
                        'id': 'pane-2',
                        'title': 'web',
                        'workspace': 'ws-2',
                        'cwd': '/home/dev/workspace/web',
                        'active': false,
                        'cols': 100,
                        'rows': 30,
                      },
                    ],
                  }),
                );
              } else if (path == '/v1/status') {
                port.sendPort.send(
                  _httpJson(200, {
                    'stats': {'cpu': 18, 'mem': 52, 'disk': 40},
                    'extensions': {
                      'app': {'transport': 'yamux'},
                      'chat': {
                        'transport': 'http',
                        'meta': {'port': 7318},
                      },
                    },
                  }),
                );
              }
            });
            return '{"ok":true}';
          },
        );

        final client = NodeDaemonHttpClient(
          backend: backend,
          sessionId: 7,
          dartApi: nullptr,
          initialTabId: 'pane-2',
          eventSink: events.add,
          createReceivePort: () {
            final p = ReceivePort();
            ports[p.sendPort.nativePort] = p;
            return p;
          },
        );
        addTearDown(client.close);

        final state = await client.fetchState();
        expect(state, isNotNull);
        expect(state!.muxer, 'herdr');
        // Client-local initialTabId selects pane-2 as active with full absolute cwd & dims.
        expect(state.cwd, '/home/dev/workspace/web');
        expect(state.cols, 100);
        expect(state.rows, 30);
        expect(state.chatPort, 7318);
        expect(state.stats, const NodeStats(cpu: 18, mem: 52, disk: 40));
        expect(state.harnesses.single.id, 'claude');
        expect(state.tabs.map((t) => (t.id, t.cwd, t.active)).toList(), [
          ('pane-1', '~/workspace/api', false),
          ('pane-2', '~/workspace/web', true),
        ]);
        expect(
          events.any(
            (e) =>
                e.kind == 'ctrl_req' &&
                e.fields['op'] == 'state' &&
                e.fields['ok'] == true,
          ),
          isTrue,
        );
      },
    );

    test(
      'retains previous tabs across 2 transient HTTP 502s and degrades on 3rd 502 or transport error',
      () async {
        final ports = <int, ReceivePort>{};
        final events = <TerminalEvent>[];
        var tabsMode = 'ok';

        final backend = FakeTunnSshBackend(
          onUnixHttp: (sessionId, req, dartPort, dartApi) {
            final port = ports[dartPort]!;
            final path = req['path']! as String;
            scheduleMicrotask(() {
              if (path == '/v1/status') {
                port.sendPort.send(
                  _httpJson(200, {
                    'stats': {'cpu': 5, 'mem': 10, 'disk': 20},
                    'extensions': {
                      'app': {'transport': 'yamux'},
                    },
                  }),
                );
                return;
              }
              if (tabsMode == 'ok') {
                port.sendPort.send(
                  _httpJson(200, {
                    'muxer': 'hc',
                    'home': '/home/dev',
                    'tabs': [
                      {
                        'id': 't1',
                        'title': 'one',
                        'cwd': '/home/dev/a',
                        'active': true,
                      },
                    ],
                  }),
                );
              } else if (tabsMode == '502') {
                port.sendPort.send(_httpJson(502, {'error': 'muxer busy'}));
              } else {
                port.sendPort.send('{"error":"eof","code":"transport_closed"}');
              }
            });
            return '{"ok":true}';
          },
        );

        final client = NodeDaemonHttpClient(
          backend: backend,
          sessionId: 7,
          dartApi: nullptr,
          eventSink: events.add,
          createReceivePort: () {
            final p = ReceivePort();
            ports[p.sendPort.nativePort] = p;
            return p;
          },
        );
        addTearDown(client.close);

        final initial = await client.fetchState();
        expect(initial?.tabs.single.id, 't1');

        // 1st and 2nd consecutive 502 retain cached tabs without degrading.
        tabsMode = '502';
        events.clear();
        final hiccup1 = await client.fetchState();
        expect(hiccup1?.tabs.single.id, 't1');
        expect(events.where((e) => e.kind == 'ctrl_degraded'), isEmpty);

        final hiccup2 = await client.fetchState();
        expect(hiccup2?.tabs.single.id, 't1');
        expect(events.where((e) => e.kind == 'ctrl_degraded'), isEmpty);

        // 3rd consecutive 502 returns null so coordinator marks degraded.
        final hiccup3 = await client.fetchState();
        expect(hiccup3, isNull);

        // Recover resets consecutive 502 counter.
        tabsMode = 'ok';
        expect((await client.fetchState())?.tabs.single.id, 't1');

        // Transport error degrades immediately and next success emits ctrl_recovered.
        tabsMode = 'transport';
        events.clear();
        expect(await client.fetchState(), isNull);
        expect(events.where((e) => e.kind == 'ctrl_degraded'), hasLength(1));

        tabsMode = 'ok';
        events.clear();
        expect((await client.fetchState())?.tabs.single.id, 't1');
        final recovered = events.firstWhere((e) => e.kind == 'ctrl_recovered');
        expect(recovered.fields['attempts'], 1);
      },
    );

    test(
      'dispatches POST /ext/app/v1/muxer/tabs with active workspace + select@tunn.sh, DELETE with last-tab session_closed, and focus/blur/release-size',
      () async {
        final ports = <int, ReceivePort>{};
        final tabs = <Map<String, Object?>>[
          {
            'id': 't1',
            'title': 'shell',
            'workspace': 'ws-active',
            'cwd': '/home/dev/p1',
            'active': true,
          },
        ];
        Map<String, Object?>? lastPostBody;
        var closeTriggersSessionClosedOnFollowUp = false;

        final backend = FakeTunnSshBackend(
          onUnixHttp: (sessionId, req, dartPort, dartApi) {
            final port = ports[dartPort]!;
            final method = req['method']! as String;
            final path = req['path']! as String;
            scheduleMicrotask(() {
              if (method == 'GET' && path == '/v1/status') {
                port.sendPort.send(
                  _httpJson(200, {
                    'extensions': {
                      'app': {'transport': 'yamux'},
                    },
                  }),
                );
              } else if (method == 'GET' && path == '/ext/app/v1/muxer/tabs') {
                if (closeTriggersSessionClosedOnFollowUp) {
                  port.sendPort.send(
                    '{"error":"ssh: session closed","code":"session_closed"}',
                  );
                  return;
                }
                port.sendPort.send(
                  _httpJson(200, {
                    'muxer': 'herdr',
                    'home': '/home/dev',
                    'tabs': tabs,
                  }),
                );
              } else if (method == 'POST' && path == '/ext/app/v1/muxer/tabs') {
                final rawBody = utf8.decode(
                  base64Decode(req['body_b64']! as String),
                );
                lastPostBody = (jsonDecode(rawBody) as Map)
                    .cast<String, Object?>();
                tabs.add({
                  'id': 't2',
                  'title': 'claude',
                  'workspace': lastPostBody!['workspace'] ?? '',
                  'cwd': '/home/dev/p2',
                  'active': false,
                });
                port.sendPort.send(_httpJson(200, {'id': 't2'}));
              } else if (method == 'DELETE' &&
                  path.startsWith('/ext/app/v1/muxer/tabs/')) {
                final id = Uri.decodeComponent(
                  path.substring('/ext/app/v1/muxer/tabs/'.length),
                );
                tabs.removeWhere((t) => t['id'] == id);
                port.sendPort.send(
                  _httpJson(200, {
                    'ok': true,
                    'fallback_id': tabs.isEmpty ? '' : tabs.first['id'],
                  }),
                );
              }
            });
            return '{"ok":true}';
          },
          onPtyRequest: (sessionId, req, dartPort, dartApi) {
            final port = ports[dartPort]!;
            final wantReply = req['want_reply'] == true;
            scheduleMicrotask(() {
              port.sendPort.send(
                wantReply ? '{"ok":true,"accepted":true}' : '{"ok":true}',
              );
            });
            return '{"ok":true}';
          },
        );

        final client = NodeDaemonHttpClient(
          backend: backend,
          sessionId: 9,
          dartApi: nullptr,
          createReceivePort: () {
            final p = ReceivePort();
            ports[p.sendPort.nativePort] = p;
            return p;
          },
        );
        addTearDown(client.close);

        await client.fetchState();

        // POST /ext/app/v1/muxer/tabs inherits active tab workspace and follows up with select@tunn.sh(t2).
        final afterNew = await client.tabAction(
          TerminalTabAction.newTab,
          cwd: '/home/dev/p2',
          harness: 'claude',
        );
        expect(lastPostBody, {
          'cwd': '/home/dev/p2',
          'workspace': 'ws-active',
          'harness': 'claude',
        });
        expect(backend.ptyRequestCalls.last.request['name'], 'select@tunn.sh');
        expect(backend.ptyRequestCalls.last.request['want_reply'], isTrue);
        expect(
          _decodeSelectUnit(
            backend.ptyRequestCalls.last.request['payload_b64']! as String,
          ),
          't2',
        );
        expect(client.activeTabId, 't2');
        expect(afterNew?.tabs.firstWhere((t) => t.active).id, 't2');

        // Explicit select@tunn.sh switches back to t1.
        final afterSelect = await client.tabAction(
          TerminalTabAction.select,
          id: 't1',
        );
        expect(afterSelect?.tabs.firstWhere((t) => t.active).id, 't1');

        // focus, blur, release-size dispatch with want_reply=false.
        await client.focus();
        await client.blur();
        await client.releaseSize();
        expect(
          backend.ptyRequestCalls
              .skip(2)
              .map((c) => (c.request['name'], c.request['want_reply']))
              .toList(),
          [
            ('focus@tunn.sh', false),
            ('blur@tunn.sh', false),
            ('release-size@tunn.sh', false),
          ],
        );

        // DELETE t2 reconciles cleanly to [t1].
        final afterCloseT2 = await client.tabAction(
          TerminalTabAction.close,
          id: 't2',
        );
        expect(afterCloseT2?.tabs.map((t) => t.id).toList(), ['t1']);

        // DELETE last tab t1 treats follow-up session_closed as expected empty tabs.
        closeTriggersSessionClosedOnFollowUp = true;
        final afterCloseLast = await client.tabAction(
          TerminalTabAction.close,
          id: 't1',
        );
        expect(afterCloseLast, isNotNull);
        expect(afterCloseLast!.tabs, isEmpty);
        expect(afterCloseLast.muxer, 'herdr');
      },
    );

    test(
      'parses /ext/app/v1/git/status, /ext/app/v1/git/diff, and /ext/app/v1/git/docs JSON envelopes',
      () async {
        final ports = <int, ReceivePort>{};
        final backend = FakeTunnSshBackend(
          onUnixHttp: (sessionId, req, dartPort, dartApi) {
            final port = ports[dartPort]!;
            final path = req['path']! as String;
            scheduleMicrotask(() {
              if (path.startsWith('/ext/app/v1/git/status')) {
                port.sendPort.send(
                  _httpJson(200, {
                    'is_repo': true,
                    'git_available': true,
                    'repo': 'C:/Users/Alice/repo',
                    'branch': {
                      'name': 'feat',
                      'detached': false,
                      'unborn': true,
                      'upstream': 'origin/feat',
                      'ahead': 2,
                      'behind': 1,
                    },
                    'changes': [
                      {
                        'x': 'R',
                        'y': ' ',
                        'path': 'new.dart',
                        'orig_path': 'old.dart',
                      },
                    ],
                  }),
                );
              } else if (path.startsWith('/ext/app/v1/git/diff')) {
                expect(path, contains('staged=1'));
                port.sendPort.send(
                  _httpJson(200, {
                    'diff': '@@ -1 +1 @@\\n-a\\n+b\\n',
                    'truncated': true,
                  }),
                );
              } else if (path.startsWith('/ext/app/v1/git/docs')) {
                port.sendPort.send(
                  _httpJson(200, {
                    'docs': [
                      {
                        'path': 'C:/Users/Alice/repo/README.md',
                        'name': 'README.md',
                        'dir': 'C:/Users/Alice/repo',
                      },
                    ],
                    'partial': true,
                  }),
                );
              }
            });
            return '{"ok":true}';
          },
        );

        final client = NodeDaemonHttpClient(
          backend: backend,
          sessionId: 3,
          dartApi: nullptr,
          createReceivePort: () {
            final p = ReceivePort();
            ports[p.sendPort.nativePort] = p;
            return p;
          },
        );
        addTearDown(client.close);

        final status = await client.fetchGitStatus('/C:/Users/Alice/repo');
        expect(status, isNotNull);
        expect(status!.isRepo, isTrue);
        expect(status.repo, 'C:/Users/Alice/repo');
        expect(status.branch?.name, 'feat');
        expect(status.branch?.unborn, isTrue);
        expect(status.branch?.ahead, 2);
        expect(status.branch?.behind, 1);
        expect(status.changes.single.from, 'old.dart');

        final diff = await client.fetchGitDiff(
          '/C:/Users/Alice/repo',
          'new.dart',
          staged: true,
        );
        expect(diff?.diff, contains('+b'));
        expect(diff?.truncated, isTrue);

        final docs = await client.fetchGitDocs('/C:/Users/Alice/repo');
        expect(docs?.partial, isTrue);
        expect(docs?.docs.single.path, 'C:/Users/Alice/repo/README.md');
      },
    );

    test(
      'degrades cleanly to bare-shell mode when extensions.app is absent (no /ext/app calls, no ctrl_degraded, keeps stats & chatPort)',
      () async {
        final ports = <int, ReceivePort>{};
        final events = <TerminalEvent>[];
        final requestedPaths = <String>[];

        final backend = FakeTunnSshBackend(
          onUnixHttp: (sessionId, req, dartPort, dartApi) {
            final port = ports[dartPort]!;
            final path = req['path']! as String;
            requestedPaths.add(path);
            scheduleMicrotask(() {
              if (path == '/v1/status') {
                port.sendPort.send(
                  _httpJson(200, {
                    'stats': {'cpu': 31, 'mem': 64, 'disk': 55},
                    'extensions': {
                      'chat': {
                        'transport': 'http',
                        'meta': {'port': 7318},
                      },
                    },
                  }),
                );
              }
            });
            return '{"ok":true}';
          },
        );

        final client = NodeDaemonHttpClient(
          backend: backend,
          sessionId: 11,
          dartApi: nullptr,
          eventSink: events.add,
          createReceivePort: () {
            final p = ReceivePort();
            ports[p.sendPort.nativePort] = p;
            return p;
          },
        );
        addTearDown(client.close);

        final state = await client.fetchState();
        expect(state, isNotNull);
        expect(state!.muxer, isEmpty);
        expect(state.tabs, isEmpty);
        expect(state.harnesses, isEmpty);
        expect(state.stats, const NodeStats(cpu: 31, mem: 64, disk: 55));
        expect(state.chatPort, 7318);
        expect(client.isAppExtensionAvailable, isFalse);
        expect(requestedPaths, ['/v1/status']);
        expect(events.where((e) => e.kind == 'ctrl_error'), isEmpty);
        expect(events.where((e) => e.kind == 'ctrl_degraded'), isEmpty);
        expect(
          events.any(
            (e) =>
                e.kind == 'ctrl_req' &&
                e.fields['op'] == 'state' &&
                e.fields['ok'] == true,
          ),
          isTrue,
        );

        // Git endpoints short-circuit cleanly without hitting /ext/app/*.
        expect(await client.fetchGitStatus('/home/dev/repo'), isNull);
        expect(await client.fetchGitDiff('/home/dev/repo', 'a.dart'), isNull);
        expect(await client.fetchGitDocs('/home/dev/repo'), isNull);
        expect(requestedPaths, ['/v1/status']);
      },
    );

    test(
      'treats 503 ext_unavailable on /ext/app/* as clean bare-shell degradation without ctrl_degraded and recovers when app returns',
      () async {
        final ports = <int, ReceivePort>{};
        final events = <TerminalEvent>[];
        var appOnline = true;
        var tabsReturn503 = false;

        final backend = FakeTunnSshBackend(
          onUnixHttp: (sessionId, req, dartPort, dartApi) {
            final port = ports[dartPort]!;
            final path = req['path']! as String;
            scheduleMicrotask(() {
              if (path == '/v1/status') {
                port.sendPort.send(
                  _httpJson(200, {
                    'stats': {'cpu': 14, 'mem': 44, 'disk': 30},
                    'extensions': appOnline
                        ? {
                            'app': {'transport': 'yamux'},
                          }
                        : <String, Object?>{},
                  }),
                );
              } else if (path == '/ext/app/v1/muxer/tabs') {
                if (tabsReturn503) {
                  port.sendPort.send(
                    _httpJson(503, {
                      'error': 'extension "app" unavailable',
                      'code': 'ext_unavailable',
                    }),
                  );
                } else {
                  port.sendPort.send(
                    _httpJson(200, {
                      'muxer': 'hc',
                      'home': '/home/dev',
                      'tabs': [
                        {
                          'id': 't1',
                          'title': 'shell',
                          'cwd': '/home/dev/app',
                          'active': true,
                        },
                      ],
                    }),
                  );
                }
              } else if (path.startsWith('/ext/app/v1/git/')) {
                port.sendPort.send(
                  _httpJson(503, {
                    'error': 'extension "app" unavailable',
                    'code': 'ext_unavailable',
                  }),
                );
              }
            });
            return '{"ok":true}';
          },
        );

        final client = NodeDaemonHttpClient(
          backend: backend,
          sessionId: 12,
          dartApi: nullptr,
          eventSink: events.add,
          createReceivePort: () {
            final p = ReceivePort();
            ports[p.sendPort.nativePort] = p;
            return p;
          },
        );
        addTearDown(client.close);

        // Initial muxer state succeeds.
        final initial = await client.fetchState();
        expect(initial?.muxer, 'hc');
        expect(initial?.tabs.single.id, 't1');

        // Race: /v1/status saw app, then /ext/app/v1/muxer/tabs returns 503 ext_unavailable.
        tabsReturn503 = true;
        events.clear();
        final degradedToBare = await client.fetchState();
        expect(degradedToBare, isNotNull);
        expect(degradedToBare!.muxer, isEmpty);
        expect(degradedToBare.tabs, isEmpty);
        expect(
          degradedToBare.stats,
          const NodeStats(cpu: 14, mem: 44, disk: 30),
        );
        expect(client.isAppExtensionAvailable, isFalse);
        expect(events.where((e) => e.kind == 'ctrl_error'), isEmpty);
        expect(events.where((e) => e.kind == 'ctrl_degraded'), isEmpty);

        // Recover when app comes back online.
        tabsReturn503 = false;
        appOnline = true;
        final recovered = await client.fetchState();
        expect(recovered?.muxer, 'hc');
        expect(recovered?.tabs.single.id, 't1');
        expect(client.isAppExtensionAvailable, isTrue);

        // Git endpoint returning 503 ext_unavailable also flips availability cleanly.
        expect(await client.fetchGitStatus('/home/dev/app'), isNull);
        expect(client.isAppExtensionAvailable, isFalse);
      },
    );
  });

  group('node_status quoting helpers', () {
    test('shellQuote, psQuote, and windowsShellQuotePath remain intact', () {
      expect(shellQuote('plain/path.txt'), 'plain/path.txt');
      expect(shellQuote("a'b c"), "'a'\\''b c'");
      expect(psQuote("O'Connor"), "'O''Connor'");
      expect(
        windowsShellQuotePath('/C:/Users/Alice/app'),
        'C:/Users/Alice/app',
      );
      expect(
        windowsShellQuotePath('/C:/Users/Alice Smith/app'),
        "'C:/Users/Alice Smith/app'",
      );
    });
  });
}
