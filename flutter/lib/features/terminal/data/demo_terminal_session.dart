import 'dart:async';
import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/demo_mode.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

/// The shell prompt the demo prints after the banner and after each command.
const String demoTerminalPrompt = r'demo@tunn.sh:/$ ';

/// The command table the demo terminal answers. Each key is matched against the
/// trimmed input line; every other line gets [demoTerminalUnsupported].
///
/// The listing is kept narrow enough to fit a phone-width terminal (about 47
/// columns) without wrapping.
const Map<String, String> demoTerminalCommands = <String, String>{
  'help': '''
demo: the local demo terminal. Commands:
  help              this list
  ls                list files
  cat README        the bundled README
  pwd               working directory
  whoami            current user
  hostname          this host name
  uname -a          kernel information
  ssh tunn.sh info  a canned node list
  clear             clear the screen
  exit              end the session''',
  'ls': 'README  demo.bin  notes',
  'cat README': demoReadme,
  'pwd': '/',
  'whoami': 'demo',
  'hostname': 'tunn-demo',
  'uname -a':
      'Linux tunn-demo 6.12.0-demo #1 SMP PREEMPT_DYNAMIC x86_64 GNU/Linux',
  'ssh tunn.sh info': '''
room: demo
  demo-node   online   demo-node.tunn''',
};

/// One line, printed for any input the demo does not implement.
const String demoTerminalUnsupported =
    'demo: unknown command.\r\n'
    'This local demo only supports the commands listed by `help`.';

/// The banner the demo prints when the session opens.
const String demoTerminalBanner =
    'tunn.sh demo client\r\n'
    'demo@tunn.sh - a local demo session.\r\n'
    'no network, no servers; everything is local.\r\n'
    'Type `help` for the demo commands.\r\n';

/// A scripted [SshTerminalSession] for the in-app demo.
///
/// Backed by [demoTerminalCommands] — no sockets, no key, no room. It prints a
/// banner, echoes what the user types, answers the command table, and completes
/// [done] on `exit` so the client's ordinary close path runs. It also exposes
/// the demo's auxiliary capabilities ([SshSessionAux]): a working directory, a
/// canned `exec`, and an optional [openSftp] callback so the file browser opens.
class DemoTerminalSession implements SshTerminalSession, SshSessionAux {
  DemoTerminalSession({Future<SftpSession> Function()? openSftp})
    : _openSftp = openSftp {
    _write(demoTerminalBanner);
    _writePrompt();
  }

  final Future<SftpSession> Function()? _openSftp;

  final StreamController<List<int>> _stdout =
      StreamController<List<int>>();
  final StreamController<List<int>> _stderr =
      StreamController<List<int>>();
  final Completer<void> _done = Completer<void>();
  final StringBuffer _line = StringBuffer();
  bool _closed = false;
  bool _pendingCarriageReturn = false;

  @override
  Stream<List<int>> get stdout => _stdout.stream;

  @override
  Stream<List<int>> get stderr => _stderr.stream;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => !_closed;

  /// The demo is entirely local, so it reports no tunnel route.
  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> send(List<int> data) async {
    if (_closed) {
      return;
    }
    for (final rune in utf8.decode(data, allowMalformed: true).runes) {
      final char = String.fromCharCode(rune);
      if (char == '\r') {
        _newline();
        _pendingCarriageReturn = true;
      } else if (char == '\n') {
        // A CRLF pair is one Enter, not two.
        if (_pendingCarriageReturn) {
          _pendingCarriageReturn = false;
        } else {
          _newline();
        }
      } else if (char == '\x7f' || char == '\b') {
        _pendingCarriageReturn = false;
        _backspace();
      } else if (rune >= 0x20) {
        _pendingCarriageReturn = false;
        _line.write(char);
        _write(char);
      }
    }
  }

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> close() async {
    if (_closed) {
      return;
    }
    _closed = true;
    if (!_done.isCompleted) {
      _done.complete();
    }
    // Not awaited: a single-subscription controller's close future only
    // completes once its last listener drains, and the client may already have
    // torn its subscriptions down. The buffered events are still delivered.
    unawaited(_stdout.close());
    unawaited(_stderr.close());
  }

  // ── SshSessionAux: the demo's auxiliary capabilities ───────────────────────

  @override
  Future<TermState?> fetchState() async =>
      // Canned, like every other demo answer, so the demo's status bar is not
      // an empty row of dashes. Nothing is measured here.
      const TermState(
        cwd: '/',
        stats: NodeStats(cpu: 7, mem: 42, disk: 61),
        muxer: 'herdr',
        tabs: [
          TerminalTab(
            id: 'w1:t1',
            title: 'agents',
            active: true,
          ),
        ],
      );

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  }) async => null;

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  Future<void> releaseSize() async {}

  @override
  void resetCtrlBackoff() {}

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async {
    // Any one-shot command (the panel's `git` probes) is unavailable here; a
    // non-zero exit is how the client's calm "not a repository" state is
    // reached, so the demo never has to special-case it.
    return const ExecOutput(
      stdout: '',
      stderr: 'demo: one-shot commands are not part of the local demo',
      exitCode: 1,
    );
  }

  @override
  Future<SftpSession> openSftp() {
    final open = _openSftp;
    if (open == null) {
      return Future<SftpSession>.error(
        const AppFailure('Files are not available in this demo session.'),
      );
    }
    return open();
  }

  // ── The scripted shell ─────────────────────────────────────────────────────

  void _newline() {
    _write('\r\n');
    _handleLine(_line.toString().trim());
    _line.clear();
  }

  void _backspace() {
    final current = _line.toString();
    if (current.isEmpty) {
      return;
    }
    _line.clear();
    _line.write(current.substring(0, current.length - 1));
    _write('\b \b');
  }

  void _handleLine(String line) {
    if (line.isEmpty) {
      _writePrompt();
      return;
    }
    if (line == 'clear') {
      _write('\x1b[2J\x1b[H');
      _writePrompt();
      return;
    }
    if (line == 'exit') {
      _write('logout\r\n');
      unawaited(close());
      return;
    }
    final answer = demoTerminalCommands[line];
    if (answer != null) {
      _write('$answer\r\n');
    } else {
      _write('$demoTerminalUnsupported\r\n');
    }
    _writePrompt();
  }

  void _writePrompt() {
    if (!_closed) {
      _write(demoTerminalPrompt);
    }
  }

  void _write(String text) {
    if (_closed) {
      return;
    }
    _stdout.add(utf8.encode(text));
  }
}
