import 'dart:async';
import 'dart:convert';

import 'package:conduit/features/sftp/data/demo_sftp_session.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/conversation.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:flutter/foundation.dart';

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
  demo-node   online   tunn.sh+demo-node''',
};

/// One line, printed for any input the demo does not implement.
const String demoTerminalUnsupported =
    'demo: unknown command.\r\n'
    'This local demo only supports the commands listed by `help`.';

/// The coding agent the demo shell pretends to run, so the Chat view has
/// something to show.
const String demoHarness = 'claude';

/// The model the demo conversation reports.
const String demoModel = 'claude-opus-4-6';

/// The demo conversation's session id.
const String demoConversationSessionId = 'demo-session';

/// The canned conversation the demo's Chat view opens on.
const List<ConversationMessage> demoConversation = [
  ConversationMessage(
    id: 'demo-1',
    role: ConversationRole.user,
    text: 'The `parseDuration` test fails on "90s". Can you fix it?',
    ts: 1733100000,
  ),
  ConversationMessage(
    id: 'demo-2',
    role: ConversationRole.assistant,
    thinking:
        'The test feeds "90s" and expects 1m30s. Start with the parser and '
        'the failing test.',
    text: 'Let me look at `parseDuration` and the failing test.',
    toolCalls: 2,
    ts: 1733100004,
  ),
  ConversationMessage(
    id: 'demo-2b',
    role: ConversationRole.assistant,
    thinking:
        'parseDuration splits on the unit suffix but only handles "m" and '
        '"h", so "s" falls through to the error branch.',
    text:
        'Found it: `parseDuration` only knew minutes and hours, so a seconds '
        'suffix fell through to the error branch.\n\n'
        'I added the `s` case in `duration.go`:\n\n'
        '```go\n'
        'case \'s\':\n'
        '    unit = time.Second\n'
        '```\n\n'
        '`go test ./...` passes now.',
    toolCalls: 2,
    ts: 1733100012,
  ),
  ConversationMessage(
    id: 'demo-3',
    role: ConversationRole.user,
    text: 'Great. Add a test for "1h30m" too.',
    ts: 1733100040,
  ),
  ConversationMessage(
    id: 'demo-4',
    role: ConversationRole.assistant,
    thinking: 'A compound value needs the parser to loop over unit groups.',
    text:
        'Added `TestParseDurationCompound` with "1h30m" and "2m5s". Both pass '
        'after making the parser loop over each number-unit group.',
    toolCalls: 3,
    ts: 1733100071,
  ),
];

/// The reply the demo agent gives to any prompt.
const String demoConversationReply =
    'This is the local demo, so no agent is running. On a real node this '
    'prompt is typed into the coding agent in your terminal.';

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
/// canned `exec`, and the bundled [DemoSftpSession] so the file browser opens.
class DemoTerminalSession implements SshTerminalSession, SshSessionAux {
  DemoTerminalSession() {
    _write(demoTerminalBanner);
    _writePrompt();
  }

  final StreamController<List<int>> _stdout =
      StreamController<List<int>>();
  final StreamController<List<int>> _stderr =
      StreamController<List<int>>();
  final Completer<void> _done = Completer<void>();
  final StringBuffer _line = StringBuffer();
  bool _closed = false;
  bool _pendingCarriageReturn = false;
  final List<ConversationMessage> _conversation = List.of(demoConversation);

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
      // an empty row of dashes. Nothing is measured here, and the demo attaches
      // herdr: its focused tab runs a coding agent, so the Chat view can be
      // tried (the agent layer is muxer-only, so a plain shell would show none).
      const TermState(
        cwd: '/',
        stats: NodeStats(cpu: 7, mem: 42, disk: 61),
        muxer: 'herdr',
        tabs: [
          TerminalTab(
            id: 'w1:t1',
            title: 'agents',
            active: true,
            harness: demoHarness,
          ),
        ],
      );

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? harness,
  }) async => null;

  @override
  Future<ConversationSnapshot?> fetchConversation({
    String? tabId,
    String? cursor,
    String? sessionId,
  }) async {
    if (_closed) {
      return null;
    }
    // The cursor is the number of messages the client already holds; an empty
    // or foreign cursor (or another session) starts over.
    final from = int.tryParse(cursor ?? '');
    final reset =
        from == null ||
        from > _conversation.length ||
        sessionId != demoConversationSessionId;
    return ConversationSnapshot(
      available: true,
      tabId: tabId ?? '',
      harness: demoHarness,
      sessionId: demoConversationSessionId,
      model: demoModel,
      status: const AgentStatus(state: AgentState.idle),
      cursor: '${_conversation.length}',
      reset: reset,
      messages: List.unmodifiable(
        reset ? _conversation : _conversation.sublist(from),
      ),
    );
  }

  @override
  Future<ConversationSendResult> sendConversationPrompt(
    String text, {
    String? tabId,
  }) async {
    final prompt = text.trim();
    if (_closed) {
      return const ConversationSendResult.refused('The demo session ended.');
    }
    if (prompt.isEmpty) {
      return const ConversationSendResult.refused('Nothing to send.');
    }
    final n = _conversation.length;
    _conversation
      ..add(
        ConversationMessage(
          id: 'demo-${n + 1}',
          role: ConversationRole.user,
          text: prompt,
        ),
      )
      ..add(
        ConversationMessage(
          id: 'demo-${n + 2}',
          role: ConversationRole.assistant,
          text: demoConversationReply,
        ),
      );
    return const ConversationSendResult.ok();
  }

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
  Future<SftpSession> openSftp() async => DemoSftpSession();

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
