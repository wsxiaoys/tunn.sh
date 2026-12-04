import 'dart:async';
import 'dart:convert';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/conversation.dart';
import 'package:conduit/features/terminal/domain/network_connectivity.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/roaming_terminal_session.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/domain/terminal_string_sequence_filter.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:conduit/features/terminal/presentation/terminal_files_cache.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_controller.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/foundation.dart';

enum TerminalConnectionStatus {
  idle,
  connecting,
  connected,
  disconnected,
  failed,
}

class TerminalSessionController extends ChangeNotifier {
  TerminalSessionController({
    required this.host,
    required this.repository,
    this.connectivity,
    this.statePollInterval = const Duration(seconds: 3),
    this.conversationPollInterval = const Duration(seconds: 2),
    this.cpuWarmupDelay = const Duration(milliseconds: 1200),
    this.prefetchDebounce = const Duration(milliseconds: 1200),
    this.reconnectInitialDelay = const Duration(seconds: 1),
    this.reconnectMaxDelay = const Duration(seconds: 15),
    this.maxAutoReconnectAttempts = 6,
    this.openingViewTimeout = const Duration(seconds: 2),
    this.defaultView = DefaultView.chat,
    TerminalEnterSequence enterSequence = TerminalEnterSequence.cr,
  }) : keyboard = TerminalKeyboardController(defaultInputHandler),
       terminal = Terminal(maxLines: 10000) {
    _enterSequence = enterSequence;
    _configureTerminal();
  }

  final RoomTarget host;
  final SshTerminalRepository repository;
  final NetworkConnectivity? connectivity;

  /// How often the terminal's state (cwd, node stats, muxer tabs) is refreshed
  /// over `tunn.ctrl:0` while connected — one request carries all three.
  final Duration statePollInterval;

  /// How often the Chat view re-fetches the agent conversation. It polls only
  /// while the view is mounted ([startConversationPolling]).
  final Duration conversationPollInterval;

  /// A second state read this long after connect, because Linux `/proc/stat`
  /// needs two samples to compute a CPU percentage.
  final Duration cpuWarmupDelay;

  /// How long a new folder must hold still before its files are prefetched,
  /// matching the web client's 1200 ms warm timer (`Terminal.tsx`).
  final Duration prefetchDebounce;

  /// Initial backoff before silently reconnecting after an unexpected drop.
  final Duration reconnectInitialDelay;

  /// Upper bound for exponential backoff between automatic reconnect attempts.
  final Duration reconnectMaxDelay;

  /// Maximum consecutive automatic reconnect attempts after an unexpected drop.
  final int maxAutoReconnectAttempts;

  /// How long the opening view may stay undecided **after the session is
  /// connected** while waiting for the first state poll — the loading state the
  /// terminal shows meanwhile. It is armed once the SSH handshake is behind us,
  /// so a slow connect (STUN/relay/`dartssh2` KEX) does not eat the window and
  /// drop a chat-first session into the terminal.
  final Duration openingViewTimeout;

  /// Which view this session opens in, from the Appearance sheet's "Default
  /// view". The workspace keeps it in step with the theme controller; a change
  /// made while the view is still undecided is honoured, because the decision
  /// is taken when the first state arrives.
  DefaultView defaultView;

  /// The session's files cache and prefetch coordinator. Created on first use
  /// so it can bind the (overridable) [openSftp] and [exec] of this instance.
  late final TerminalFilesCache filesCache = TerminalFilesCache(
    openSftp: openSftp,
    exec: exec,
  );

  final TerminalKeyboardController keyboard;
  final Terminal terminal;
  final _outputFilter = TerminalStringSequenceFilter();
  final Stopwatch _inputClock = Stopwatch()..start();

  TerminalConnectionStatus _status = TerminalConnectionStatus.idle;
  SshTerminalSession? _session;
  ValueListenable<TunnelRoute?>? _tunnelRouteListenable;
  TunnelRoute? _tunnelRoute;
  StreamSubscription<String>? _stdoutSubscription;
  StreamSubscription<String>? _stderrSubscription;
  StreamSubscription<void>? _doneSubscription;
  StreamSubscription<void>? _connectivitySubscription;
  int _pixelWidth = 0;
  int _pixelHeight = 0;
  Timer? _resizeTimer;
  int _pendingColumns = 0;
  int _pendingRows = 0;
  bool _disconnecting = false;
  bool _userDisconnected = false;
  bool _silentReconnect = false;
  bool _disposed = false;
  // Latches the one-shot "input had nowhere to go" notice, so a keystroke
  // typed with no live session is reported once instead of spamming the buffer.
  bool _warnedNoLiveSession = false;
  Timer? _reconnectTimer;
  int _reconnectAttempt = 0;
  TerminalEnterSequence _enterSequence = TerminalEnterSequence.cr;
  int _connectionGeneration = 0;
  int? _lastIosEnterOutputMs;

  String? _cwd;
  String? _gitBranch;
  NodeStats? _nodeStats;
  String _muxer = '';
  List<TerminalTab> _tabs = const [];
  List<TermHarness> _harnesses = const [];
  Timer? _stateTimer;
  Timer? _cpuWarmupTimer;
  Timer? _prefetchTimer;
  bool _pollingState = false;
  int _statePollCount = 0;
  // Bumped whenever polling stops, so an in-flight poll that resolves after a
  // disconnect cannot repopulate the cleared status.
  int _statusEpoch = 0;
  // Re-run the state poll once the in-flight one settles: a refused tab action
  // asked for a reconcile while a (stale) poll was already on the wire.
  bool _repollQueued = false;

  // ── Optimistic tab mutations ──
  // Bumped on every optimistic tab mutation (select / close / new), so a state
  // poll that left before it cannot write the pre-mutation tab list back.
  int _tabMutationEpoch = 0;
  // Tab actions sent and not yet answered. While any is outstanding the tab
  // list shown is the local optimistic one: neither a poll nor an earlier
  // action's reply may overwrite it — only the last action's reply does.
  int _inFlightTabActions = 0;
  // Source of the local ids given to optimistic new tabs until the node's
  // reply replaces them.
  int _pendingTabSeq = 0;
  static const _pendingTabIdPrefix = 'tunn-pending-tab:';

  // ── Opening view ──
  /// Whether the opening view is still undecided. The terminal renders the
  /// loading state instead of a blank pane until the first state poll, or
  /// [openingViewTimeout], settles it.
  bool _openingViewPending = true;
  Timer? _openingViewTimer;

  // ── Chat view ──
  bool _chatView = false;
  // The user's explicit view choice for tabs that run an agent, overriding
  // [defaultView] for the rest of the session. Null until the user manually
  // opens or closes Chat; involuntary fallbacks (switching to a plain shell
  // tab, an agent exiting) leave this untouched so returning to an agent tab
  // restores Chat.
  bool? _userPreferChat;
  bool _returnToChatOnUnblock = false;
  String? _returnToChatTabId;
  // The tab the loaded conversation belongs to (or '' when none).
  String _conversationTabId = '';
  ConversationSnapshot? _conversation;
  List<ConversationMessage> _messages = const [];
  bool _conversationFailed = false;
  // Prompts sent from the composer that the transcript does not show yet,
  // rendered after [_messages] as user bubbles until a poll confirms them.
  List<_PendingPrompt> _pending = const [];
  int _pendingSerial = 0;
  // The last conversation seen per tab, so returning
  // to a tab or reopening the Chat view paints at once while the poll catches
  // up. Dropped with the connection.
  final Map<String, _CachedConversation> _conversationCache = {};
  bool _sendingPrompt = false;
  Timer? _conversationTimer;
  bool _fetchingConversation = false;
  // Bumped whenever the loaded conversation is discarded (tab switch, view
  // closed), so an in-flight fetch for the old target is dropped.
  int _conversationEpoch = 0;

  static const _iosDuplicateEnterWindow = Duration(milliseconds: 80);

  TerminalConnectionStatus get status => _status;
  String get title => host.name;

  /// The live tunnel route for the active session, when the embedded dial
  /// bridge reports one; null for ordinary transports and until the first
  /// winner. It updates in place on a background path upgrade.
  TunnelRoute? get tunnelRoute => _tunnelRoute;
  bool get isConnected => _status == TerminalConnectionStatus.connected;

  /// Whether the embedded dial bridge reports the resume link detached and
  /// redialing while the session itself is still up. The SSH socket over the
  /// loopback bridge never errors on a transport drop — the resume engine holds
  /// the session, buffers the app's bytes and replays them on reattach — so
  /// this is a "reconnecting" state, not a disconnect: the shell is intact and
  /// only the engine can recover it. The UI shows a non-destructive notice and
  /// must not tear the session down.
  bool get linkReconnecting =>
      _status == TerminalConnectionStatus.connected &&
      (_tunnelRoute?.linkDown ?? false);

  /// Whether an automatic or foreground-resume reconnect is in flight or
  /// pending. The disconnect overlay uses it to decide between "Reconnecting…"
  /// and offering a manual Retry (once automatic reconnect has given up).
  bool get isReconnecting => _silentReconnect || _reconnectTimer != null;

  TerminalEnterSequence get enterSequence => _enterSequence;

  /// The active shell's working directory, or null when the node does not
  /// report one (an older node, or no interactive shell).
  String? get cwd => _cwd;

  /// The git branch at [cwd], or null outside a repository / without git.
  String? get gitBranch => _gitBranch;

  /// The node's latest cpu/mem/disk sample, or null when unavailable.
  NodeStats? get nodeStats => _nodeStats;

  /// The multiplexer the active shell is attached to (`herdr`, `zellij`), or
  /// empty for a plain shell / an unreachable node.
  String get muxer => _muxer;

  /// The tabs of the attached muxer session, in the muxer's order; empty for a
  /// plain shell.
  List<TerminalTab> get tabs => _tabs;

  /// The coding-agent harnesses installed on this node, in display order;
  /// empty for a plain shell or an older node that omits `harnesses`.
  List<TermHarness> get availableHarnesses => _harnesses;

  /// The focused tab, or null when there are no tabs (or none is active).
  TerminalTab? get activeTab {
    for (final tab in _tabs) {
      if (tab.active) {
        return tab;
      }
    }
    return null;
  }

  /// Whether the tab selector has anything to offer: a muxer with tabs.
  bool get hasTabs => _muxer.isNotEmpty && _tabs.isNotEmpty;

  /// Whether a tab other than the focused one has an agent blocked on the
  /// user — the `[N]` button's alert dot.
  bool get hasBackgroundBlockedTab =>
      hasTabs &&
      tabs.any((tab) => !tab.active && (tab.status?.isBlocked ?? false));

  /// The coding agent in the focused tab: `claude`, `codex`, `opencode`,
  /// `pi`, or empty when there is none.
  /// A non-empty harness offers the Chat view.
  String get activeHarness => activeTab?.harness ?? '';

  /// The tab a conversation request addresses: the focused tab's id, or empty
  /// when there is no tab.
  String get _conversationTarget => hasTabs ? (activeTab?.id ?? '') : '';

  /// Whether the Chat view is showing instead of the terminal.
  bool get isChatView => _chatView;

  /// Whether the controller will automatically return to Chat view once the
  /// blocked agent on the current tab unblocks.
  bool get returnToChatOnUnblock => _returnToChatOnUnblock;

  /// Whether this session's opening view is still undecided, so the terminal
  /// shows the loading state (a spinner and the host) rather than a blank pane.
  bool get isOpeningViewPending => _openingViewPending;

  /// The latest conversation reply (harness, model, status), or null until the
  /// first one lands.
  ConversationSnapshot? get conversation => _conversation;

  /// The conversation's messages, oldest first, followed by any prompt sent
  /// from the composer that the transcript does not show yet.
  List<ConversationMessage> get conversationMessages {
    if (_pending.isEmpty) {
      return _messages;
    }
    return List.unmodifiable([
      ..._messages,
      for (final pending in _pending) pending.message,
    ]);
  }

  /// Whether [message] is a sent prompt the transcript does not show yet.
  static bool isPendingMessage(ConversationMessage message) =>
      message.id.startsWith(_pendingIdPrefix);

  static const _pendingIdPrefix = 'pending:';

  /// The tab the shown conversation belongs to (or '' when none).
  String get conversationTabId => _conversationTabId;

  /// Whether the last conversation fetch failed with nothing loaded yet (an
  /// older node without the op, or an unreachable one).
  bool get conversationFailed => _conversationFailed;

  /// Whether a prompt is on its way to the node.
  bool get sendingPrompt => _sendingPrompt;

  /// The Chat composer's unsent text, kept across view switches.
  String chatDraft = '';

  /// The agent's status for the Chat view: the conversation's own while Chat
  /// is visible (conversation polling is paused in Terminal view), else the
  /// focused tab's from the state poll.
  AgentStatus? get conversationStatus =>
      (_chatView ? _conversation?.status : null) ?? activeTab?.status;

  bool get _wantsChat => _userPreferChat ?? (defaultView == DefaultView.chat);

  /// Shows the Chat view for the focused tab's agent. A no-op without one.
  void openChatView() {
    if (_chatView || activeHarness.isEmpty) {
      return;
    }
    _userPreferChat = true;
    _enterChatView();
  }

  void _enterChatView() {
    cancelReturnToChat();
    _chatView = true;
    _switchConversation();
    _notifyStatus();
  }

  /// Returns to the terminal. The loaded conversation stays in the per-tab
  /// cache, so the next [openChatView] paints it at once and polls on from
  /// its cursor.
  ///
  /// When [returnOnUnblock] is true and the agent is currently blocked, the
  /// controller arms an automatic return to Chat view as soon as the state
  /// poll sees the agent leave the blocked state on this tab.
  void closeChatView({bool returnOnUnblock = false}) {
    if (!_chatView) {
      return;
    }
    if (returnOnUnblock && (conversationStatus?.isBlocked ?? false)) {
      _returnToChatOnUnblock = true;
      _returnToChatTabId = hasTabs ? (activeTab?.id ?? '') : '';
    } else {
      cancelReturnToChat();
    }
    _userPreferChat = false;
    _exitChatView();
  }

  void _exitChatView() {
    _chatView = false;
    _switchConversation();
    _notifyStatus();
  }

  /// Cancels any pending automatic return to Chat view on unblock.
  void cancelReturnToChat() {
    _returnToChatOnUnblock = false;
    _returnToChatTabId = null;
  }

  /// Forces this session into the Terminal view, overriding any default or
  /// prior Chat preference and settling a pending opening view immediately.
  void showTerminalView() {
    cancelReturnToChat();
    _userPreferChat = false;
    _openingViewTimer?.cancel();
    _openingViewTimer = null;
    final wasPending = _openingViewPending;
    _openingViewPending = false;
    if (_chatView) {
      _exitChatView();
    } else if (wasPending) {
      _notifyStatus();
    }
  }

  /// Arms the opening-view timeout, so a node that never answers a state poll
  /// still lands on the terminal rather than holding the loading state.
  void _startOpeningViewTimeout() {
    if (!_openingViewPending) {
      return;
    }
    _openingViewTimer?.cancel();
    _openingViewTimer = Timer(openingViewTimeout, _resolveOpeningView);
  }

  /// Decides, once, which view this session opens in: the Chat view when the
  /// Appearance preference asks for it and the focused tab runs a coding agent,
  /// and the terminal otherwise — a plain shell or a node that reports no
  /// harness always lands on the terminal.
  /// It runs a single time per session, so a switch made by hand afterwards
  /// wins for the rest of the session.
  void _resolveOpeningView() {
    _openingViewTimer?.cancel();
    _openingViewTimer = null;
    if (!_openingViewPending) {
      return;
    }
    _openingViewPending = false;
    if (_wantsChat && activeHarness.isNotEmpty) {
      _enterChatView();
      return;
    }
    _notifyStatus();
  }

  /// Toggles between the terminal and the Chat view.
  void toggleChatView() => _chatView ? closeChatView() : openChatView();

  /// Starts polling the conversation; the Chat view calls it on mount and
  /// [stopConversationPolling] on unmount, so nothing polls while the
  /// terminal is showing.
  void startConversationPolling() {
    _conversationTimer?.cancel();
    unawaited(refreshConversation());
    _conversationTimer = Timer.periodic(
      conversationPollInterval,
      (_) => unawaited(refreshConversation()),
    );
  }

  void stopConversationPolling() {
    _conversationTimer?.cancel();
    _conversationTimer = null;
  }

  /// Whether the Chat view's conversation poll is running.
  bool get isPollingConversation => _conversationTimer != null;

  /// Fetches the conversation increment since the last cursor and folds it in.
  /// An `available: false` reply returns to the terminal.
  Future<void> refreshConversation() async {
    if (_disposed || !_chatView || !isConnected || _fetchingConversation) {
      return;
    }
    final aux = _aux;
    if (aux == null || isPendingTabId(_conversationTabId)) {
      // A placeholder tab has no transcript to read until the node names it.
      return;
    }
    _fetchingConversation = true;
    final epoch = _conversationEpoch;
    final previous = _conversation;
    ConversationSnapshot? reply;
    try {
      reply = await aux.fetchConversation(
        tabId: _conversationTabId,
        cursor: previous?.cursor ?? '',
        sessionId: previous?.sessionId ?? '',
      );
    } catch (_) {
      reply = null;
    } finally {
      _fetchingConversation = false;
    }
    if (_disposed || !_chatView || epoch != _conversationEpoch) {
      return;
    }
    if (reply == null) {
      // A failed poll keeps what is shown; with nothing shown yet, say so.
      if (previous == null && !_conversationFailed) {
        _conversationFailed = true;
        _notifyStatus();
      }
      return;
    }
    if (!reply.available) {
      // The tab no longer binds an agent: forget it rather than repaint a
      // stale transcript next time. This is an involuntary fallback rather
      // than a user choice to leave Chat, so keep [_userPreferChat] intact.
      _conversation = null;
      _messages = const [];
      _pending = const [];
      _conversationCache.remove(_conversationTabId);
      cancelReturnToChat();
      _exitChatView();
      return;
    }
    final messages = reply.mergeInto(_messages);
    final pending = _confirmPending(_pending, messages, reset: reply.reset);
    final changed =
        reply != previous ||
        _conversationFailed ||
        !identical(messages, _messages) ||
        !identical(pending, _pending);
    _conversation = reply;
    _messages = messages;
    _pending = pending;
    _conversationFailed = false;
    if (changed) {
      _notifyStatus();
    }
  }

  /// Drops the sent prompts that [messages] now shows, so a pending bubble is
  /// replaced by the transcript's own message rather than duplicated.
  ///
  /// A prompt is confirmed once the transcript holds more user messages with
  /// its text than when it was sent — or, failing a text match (an agent may
  /// rewrite what it records), more user messages at all. Each prompt's
  /// baseline counts the prompts still in flight before it, so they confirm
  /// oldest first, one transcript message each. A [reset] list (a `/clear`, a
  /// resumed session) cannot be compared with the old counts: a prompt it
  /// shows by text is confirmed and the rest re-based on it. A prompt the
  /// transcript never records (a slash command) expires after
  /// [_pendingMaxPolls] polls.
  static List<_PendingPrompt> _confirmPending(
    List<_PendingPrompt> pending,
    List<ConversationMessage> messages, {
    required bool reset,
  }) {
    if (pending.isEmpty) {
      return pending;
    }
    final users = [
      for (final message in messages)
        if (message.isUser) _normalizePrompt(message.text),
    ];
    final left = <_PendingPrompt>[];
    final confirmedByText = <String, int>{};
    for (final prompt in pending) {
      final text = prompt.normalized;
      final sameText = users.where((user) => user == text).length;
      final bool done;
      if (reset) {
        final taken = confirmedByText[text] ?? 0;
        done = sameText > taken;
        if (done) {
          confirmedByText[text] = taken + 1;
        }
      } else {
        done =
            sameText > prompt.sameTextBefore ||
            users.length > prompt.usersBefore;
      }
      if (done || prompt.polls + 1 >= _pendingMaxPolls) {
        continue;
      }
      left.add(
        prompt.aged(
          usersBefore: reset ? users.length + left.length : null,
          sameTextBefore: reset
              ? sameText + left.where((p) => p.normalized == text).length
              : null,
        ),
      );
    }
    return List.unmodifiable(left);
  }

  /// How many conversation polls a sent prompt may stay pending before it is
  /// dropped (about a minute at the default interval).
  static const _pendingMaxPolls = 30;

  static String _normalizePrompt(String text) =>
      text.trim().replaceAll(RegExp(r'\s+'), ' ');

  /// Sends [text] to the agent in the focused tab as one prompt. Refused
  /// locally while the agent is blocked on the terminal.
  ///
  /// The send is optimistic: [chatDraft] is cleared and the prompt shows as a
  /// pending user bubble at once, before the node answers; a later poll swaps
  /// it for the transcript's own message. A refusal removes the bubble and
  /// puts [text] back in [chatDraft] unless something new was typed since.
  Future<ConversationSendResult> sendPrompt(String text) async {
    final prompt = text.trim();
    if (prompt.isEmpty) {
      return const ConversationSendResult.refused('Nothing to send.');
    }
    if (conversationStatus?.isBlocked ?? false) {
      return const ConversationSendResult.refused(
        'The agent is waiting in the terminal.',
      );
    }
    final aux = _aux;
    if (aux == null || !isConnected) {
      return const ConversationSendResult.refused('Not connected to a node.');
    }
    if (isPendingTabId(_conversationTarget)) {
      return const ConversationSendResult.refused('The tab is still opening.');
    }
    if (_sendingPrompt) {
      return const ConversationSendResult.refused('Already sending.');
    }
    _sendingPrompt = true;
    final pendingId = _addPending(prompt);
    chatDraft = '';
    _notifyStatus();
    ConversationSendResult result;
    try {
      result = await aux.sendConversationPrompt(
        prompt,
        tabId: _conversationTarget,
      );
    } catch (_) {
      result = const ConversationSendResult.refused(
        'The prompt could not be sent.',
      );
    } finally {
      _sendingPrompt = false;
    }
    if (_disposed) {
      return result;
    }
    if (!result.ok) {
      _removePending(pendingId);
      if (chatDraft.isEmpty) {
        chatDraft = text;
      }
    }
    _notifyStatus();
    if (result.ok) {
      unawaited(refreshConversation());
    }
    return result;
  }

  /// Appends [prompt] to the shown conversation as a pending user message and
  /// returns its id.
  String _addPending(String prompt) {
    final normalized = _normalizePrompt(prompt);
    var users = 0;
    var sameText = 0;
    for (final message in _messages) {
      if (message.isUser) {
        users += 1;
        if (_normalizePrompt(message.text) == normalized) {
          sameText += 1;
        }
      }
    }
    // Earlier prompts still in flight count too, so each confirms on its own
    // transcript message.
    for (final pending in _pending) {
      users += 1;
      if (pending.normalized == normalized) {
        sameText += 1;
      }
    }
    _pendingSerial += 1;
    final id = '$_pendingIdPrefix$_pendingSerial';
    _pending = List.unmodifiable([
      ..._pending,
      _PendingPrompt(
        message: ConversationMessage(
          id: id,
          role: ConversationRole.user,
          text: prompt,
        ),
        normalized: normalized,
        usersBefore: users,
        sameTextBefore: sameText,
      ),
    ]);
    return id;
  }

  /// Removes the pending prompt [id] wherever it now lives: the shown
  /// conversation, or a tab's cache after a switch while it was in flight.
  void _removePending(String id) {
    List<_PendingPrompt> without(List<_PendingPrompt> list) =>
        List.unmodifiable(list.where((pending) => pending.message.id != id));
    bool holds(List<_PendingPrompt> list) =>
        list.any((pending) => pending.message.id == id);
    if (holds(_pending)) {
      _pending = without(_pending);
      return;
    }
    for (final MapEntry(:key, :value) in _conversationCache.entries) {
      if (holds(value.pending)) {
        _conversationCache[key] = value.withPending(without(value.pending));
        return;
      }
    }
  }

  /// Parks the shown conversation in the per-tab cache and rebinds to the
  /// focused tab. With the Chat view open, that tab's cached conversation is
  /// restored synchronously, so the view paints it on its first frame while
  /// the next poll revalidates from its cursor.
  void _switchConversation() {
    final shown = _conversation;
    if (shown != null || _pending.isNotEmpty) {
      _conversationCache[_conversationTabId] = _CachedConversation(
        snapshot: shown,
        messages: _messages,
        pending: _pending,
      );
    }
    _conversationEpoch += 1;
    _conversationTabId = _conversationTarget;
    final cached = _chatView ? _conversationCache[_conversationTabId] : null;
    _conversation = cached?.snapshot;
    _messages = cached?.messages ?? const [];
    _pending = cached?.pending ?? const [];
    _conversationFailed = false;
    _fetchingConversation = false;
  }

  /// Drops the shown conversation and every cached one: the connection they
  /// belong to is gone.
  void _clearConversations() {
    _conversationCache.clear();
    _conversationEpoch += 1;
    _conversationTabId = _conversationTarget;
    _conversation = null;
    _messages = const [];
    _pending = const [];
    _conversationFailed = false;
    _fetchingConversation = false;
  }

  /// Whether a conversation is cached for tab [tabId].
  @visibleForTesting
  bool hasCachedConversation(String tabId) =>
      _conversationCache.containsKey(tabId);

  /// Follows a tab switch: show the new tab's Chat view when [_wantsChat] is
  /// true and the tab runs an agent, keep Chat open if it already was, or fall
  /// back to the terminal when the tab runs no agent.
  void _syncConversationTarget() {
    if (_conversationTarget == _conversationTabId) {
      return;
    }
    if (activeHarness.isEmpty) {
      if (_chatView) {
        _chatView = false;
      }
      _switchConversation();
      return;
    }
    if (!_chatView) {
      if (!_wantsChat || _openingViewPending) {
        _conversationTabId = _conversationTarget;
        return;
      }
      _chatView = true;
    }
    _switchConversation();
    if (_conversationTimer != null) {
      unawaited(refreshConversation());
    }
  }

  /// The auxiliary capabilities of the active session, when it exposes any.
  SshSessionAux? get _aux {
    final session = _session;
    return session is SshSessionAux ? session as SshSessionAux : null;
  }

  /// Opens a files session sharing the active terminal's SSH connection.
  Future<SftpSession> openSftp() {
    final aux = _aux;
    if (!isConnected) {
      throw const AppFailure('Not connected to a node.');
    }
    if (aux == null) {
      // Connected, but this session carries no `SshSessionAux`: an older node,
      // or a control channel that never opened. Say that instead of blaming a
      // disconnect the user is not in.
      throw const AppFailure(
        'This node does not expose files over this session.',
      );
    }
    return aux.openSftp();
  }

  /// Runs one non-interactive command on the active terminal's connection.
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) {
    final aux = _aux;
    if (aux == null || !isConnected) {
      throw const AppFailure('Not connected to a node.');
    }
    return aux.exec(command, timeout: timeout);
  }

  set enterSequence(TerminalEnterSequence sequence) {
    if (_enterSequence == sequence) {
      return;
    }
    _enterSequence = sequence;
    notifyListeners();
  }

  bool get shouldConnect =>
      !_disconnecting &&
      (_status == TerminalConnectionStatus.idle ||
          _status == TerminalConnectionStatus.disconnected ||
          _status == TerminalConnectionStatus.failed);

  Future<void> connect() async {
    if (_status == TerminalConnectionStatus.connecting ||
        _status == TerminalConnectionStatus.connected ||
        _disconnecting ||
        _disposed) {
      return;
    }

    if (!_silentReconnect) {
      _userDisconnected = false;
      _cancelAutoReconnect();
    }

    final generation = ++_connectionGeneration;
    _outputFilter.reset();
    _status = TerminalConnectionStatus.connecting;
    // The opening view stays undecided through the connect: the terminal shows
    // its loading state until the session is up and the first state poll says
    // whether the focused tab runs an agent. Its timeout is armed only once the
    // handshake succeeds, so a slow connect cannot settle it early.
    if (!_silentReconnect) {
      terminal.write('Connecting to ${host.endpoint}...\r\n');
    }
    notifyListeners();

    try {
      final session = await repository.connect(
        host,
        columns: terminal.viewWidth,
        rows: terminal.viewHeight,
      );
      if (_disposed || generation != _connectionGeneration || _disconnecting) {
        unawaited(session.close());
        return;
      }
      _session = session;
      _warnedNoLiveSession = false;
      _tunnelRouteListenable?.removeListener(_handleTunnelRouteChanged);
      _tunnelRouteListenable = session.tunnelRoute;
      _tunnelRoute = _tunnelRouteListenable?.value;
      _tunnelRouteListenable?.addListener(_handleTunnelRouteChanged);

      if (!_silentReconnect) {
        terminal.buffer.clear();
        terminal.buffer.setCursor(0, 0);
      }
      if (kDebugMode) {
        debugPrint(
          '[term ${host.name}] connect size -> '
          '${terminal.viewWidth}x${terminal.viewHeight}',
        );
      }
      session.resize(
        terminal.viewWidth,
        terminal.viewHeight,
        _pixelWidth,
        _pixelHeight,
      );

      _stdoutSubscription = session.stdout
          .cast<List<int>>()
          .transform(const Utf8Decoder(allowMalformed: true))
          .listen(
            (chunk) => _writeTerminalOutput(_outputFilter.process(chunk)),
            onError: _handleStreamError,
          );
      _stderrSubscription = session.stderr
          .cast<List<int>>()
          .transform(const Utf8Decoder(allowMalformed: true))
          .listen(_writeTerminalOutput, onError: _handleStreamError);
      _doneSubscription = session.done.asStream().listen((_) {
        if (_status == TerminalConnectionStatus.connected &&
            !_userDisconnected &&
            !_disconnecting) {
          _status = TerminalConnectionStatus.disconnected;
          _stopStatusPolling();
          _clearNodeStatus();
          unawaited(_resetFilesCache());
          notifyListeners();
          _scheduleAutoReconnect();
        }
      }, onError: _handleStreamError);

      if (session is RoamingTerminalSession) {
        _connectivitySubscription = connectivity?.onNetworkChanged.listen(
          (_) => _rehome(),
        );
      }

      _status = TerminalConnectionStatus.connected;
      _cancelAutoReconnect();
      notifyListeners();
      _startStatusPolling();
      if (_aux == null || defaultView == DefaultView.terminal) {
        // Nothing to wait for: without [SshSessionAux] no harness will ever
        // arrive, and the Terminal preference never opens the Chat view, so
        // holding the loading state would only delay the terminal.
        _resolveOpeningView();
      } else {
        // A state source exists and the Chat preference may open the Chat view:
        // wait for the first state poll (or the timeout), armed now that the
        // connect is behind us.
        _startOpeningViewTimeout();
      }
    } on AppFailure catch (failure) {
      if (_disposed || generation != _connectionGeneration) {
        return;
      }
      _fail(failure.toString());
    } catch (error) {
      if (_disposed || generation != _connectionGeneration) {
        return;
      }
      _fail('Connection failed: $error');
    }
  }

  Future<void> disconnect() async {
    _userDisconnected = true;
    _cancelAutoReconnect();
    if (_disconnecting ||
        _status == TerminalConnectionStatus.disconnected ||
        _status == TerminalConnectionStatus.idle) {
      return;
    }
    _disconnecting = true;
    await _closeSession();
    keyboard.clearModifiers();
    _status = TerminalConnectionStatus.disconnected;
    if (!_silentReconnect && !_disposed) {
      terminal.write('\r\nDisconnected.\r\n');
      notifyListeners();
    }
    _disconnecting = false;
  }

  /// Tears down the current transport and connects again. Used by the
  /// disconnect overlay's manual Retry — the only way back in once automatic
  /// reconnect has given up. Cancels any pending automatic attempt first.
  Future<void> reconnect() async {
    if (_disposed) {
      return;
    }
    await disconnect();
    await connect();
  }

  /// Cancels every session subscription and tears down the live session,
  /// leaving the controller ready for a fresh [connect]. Shared by
  /// [disconnect] and the silent foreground-resume reconnect.
  ///
  /// It is exception-safe and reports the teardown first: a slow or throwing
  /// close must neither leave the controller advertising a live session (a
  /// `connected` status with a null `_session` silently swallows input) nor
  /// abort half-way and strand its caller.
  Future<void> _closeSession() async {
    _connectionGeneration += 1;

    // Stop reporting a live session before the awaited work, so no listener can
    // observe "connected" with the session already gone.
    _status = TerminalConnectionStatus.disconnected;
    _notifyStatus();

    _stopStatusPolling();
    _clearNodeStatus();
    try {
      await _resetFilesCache();
    } on Object {
      // The cache is being discarded; failing to release it must not abort the
      // teardown.
    }
    _resizeTimer?.cancel();
    _resizeTimer = null;
    await _cancelQuietly(() => _stdoutSubscription?.cancel());
    await _cancelQuietly(() => _stderrSubscription?.cancel());
    await _cancelQuietly(() => _doneSubscription?.cancel());
    await _cancelQuietly(() => _connectivitySubscription?.cancel());
    _stdoutSubscription = null;
    _stderrSubscription = null;
    _doneSubscription = null;
    _connectivitySubscription = null;

    _tunnelRouteListenable?.removeListener(_handleTunnelRouteChanged);
    _tunnelRouteListenable = null;
    _tunnelRoute = null;

    final session = _session;
    _session = null;
    try {
      await session?.close();
    } on Object {
      // A close failure must not block teardown; the transport is already
      // being discarded.
    }
  }

  /// Awaits one teardown step, swallowing a failure: a subscription that
  /// refuses to cancel must not leave the session half-closed.
  Future<void> _cancelQuietly(Future<void>? Function() cancel) async {
    try {
      await cancel();
    } on Object {
      // Best-effort: the session is being discarded either way.
    }
  }

  /// Called when the app returns to the foreground. On iOS the OS suspends
  /// sockets while backgrounded, so a session that was connected may have
  /// quietly died. If it is still alive, re-assert the pty size; if it
  /// dropped, reconnect silently — keeping the on-screen buffer (the
  /// reconnect does not clear it), showing no "Connecting…"/"Disconnected"
  /// banner, and re-sending nothing the user had already typed.
  Future<void> handleAppResumed() async {
    if (_disposed ||
        _userDisconnected ||
        _status == TerminalConnectionStatus.idle ||
        _status == TerminalConnectionStatus.connecting) {
      return;
    }
    if (_status == TerminalConnectionStatus.connected &&
        (_session?.isAlive ?? false)) {
      forceResize();
      return;
    }
    _cancelAutoReconnect();
    await _reconnectSilently();
    if (!_disposed &&
        !_userDisconnected &&
        _status != TerminalConnectionStatus.connected) {
      _scheduleAutoReconnect();
    }
  }

  void _cancelAutoReconnect() {
    _reconnectTimer?.cancel();
    _reconnectTimer = null;
    _reconnectAttempt = 0;
  }

  void _scheduleAutoReconnect() {
    if (_disposed || _userDisconnected || _reconnectTimer != null) {
      return;
    }
    if (_reconnectAttempt >= maxAutoReconnectAttempts) {
      terminal.write('\r\nConnection closed.\r\n');
      notifyListeners();
      return;
    }
    final shift = _reconnectAttempt.clamp(0, 10);
    final rawDelay = reconnectInitialDelay * (1 << shift);
    final delay = rawDelay > reconnectMaxDelay ? reconnectMaxDelay : rawDelay;
    _reconnectAttempt += 1;
    _reconnectTimer = Timer(delay, () => unawaited(_attemptAutoReconnect()));
  }

  Future<void> _attemptAutoReconnect() async {
    _reconnectTimer = null;
    if (_disposed ||
        _userDisconnected ||
        _status == TerminalConnectionStatus.connected ||
        _status == TerminalConnectionStatus.connecting) {
      return;
    }
    await _reconnectSilently();
    if (!_disposed &&
        !_userDisconnected &&
        _status != TerminalConnectionStatus.connected) {
      _scheduleAutoReconnect();
    }
  }

  Future<void> _reconnectSilently() async {
    if (_disposed) return;
    _silentReconnect = true;
    try {
      _disconnecting = true;
      try {
        await _closeSession();
      } finally {
        // Unconditional: a throw from the teardown must not leave
        // _disconnecting latched. connect() and disconnect() both early-return
        // on it, so a stuck flag wedges the session permanently — the Reconnect
        // button could never clear it and only "end session" would escape.
        _disconnecting = false;
      }
      if (_disposed) {
        return;
      }
      _status = TerminalConnectionStatus.disconnected;
      notifyListeners();
      await connect();
    } finally {
      _silentReconnect = false;
    }
  }

  void sendKey(TerminalKey key, {bool shift = false}) {
    terminal.keyInput(
      key,
      shift: shift,
      ctrl: keyboard.ctrl,
      alt: keyboard.alt,
    );
    keyboard.clearModifiers();
  }

  void sendText(String text) {
    terminal.textInput(text);
    keyboard.clearModifiers();
  }

  void sendControl(TerminalKey key) {
    terminal.keyInput(key, ctrl: true);
    keyboard.clearModifiers();
  }

  /// Sends [char] as a key with the latched Ctrl/Alt applied and consumes those
  /// modifiers — the input line's armed-modifier path (Web mobile's
  /// `onBeforeInput` chord): with Ctrl or Alt toggled, the next typed character
  /// becomes a chord for the shell instead of text. Falls back to plain text
  /// for a character the terminal cannot encode as a chord.
  void sendModifierChord(String char) {
    if (char.isEmpty) {
      return;
    }
    final handled = terminal.charInput(
      char.codeUnitAt(0),
      ctrl: keyboard.ctrl,
      alt: keyboard.alt,
    );
    if (!handled) {
      terminal.textInput(char);
    }
    keyboard.clearModifiers();
  }

  void paste(String text) {
    terminal.paste(text);
    keyboard.clearModifiers();
  }

  void _configureTerminal() {
    terminal.inputHandler = keyboard;
    terminal.onResize = (columns, rows, pixelWidth, pixelHeight) {
      _pixelWidth = pixelWidth;
      _pixelHeight = pixelHeight;
      _pendingColumns = columns;
      _pendingRows = rows;
      _resizeTimer?.cancel();
      _resizeTimer = Timer(const Duration(milliseconds: 250), _flushResize);
    };
    terminal.onOutput = _sendTerminalOutput;
  }

  void _sendTerminalOutput(String data) {
    final normalized = _normalizeEnterOutput(data);
    if (_shouldSuppressDuplicateIosEnter(normalized)) {
      return;
    }

    final session = _session;
    if (session == null) {
      // No live session to carry the keystroke. Say so once instead of dropping
      // it in silence: a terminal that accepts input and does nothing with it is
      // exactly the "frozen" feel this controller must never produce. A session
      // that is merely reconnecting still holds its live SSH socket (the bridge
      // buffers and replays), so input never lands here while the link is down.
      if (!_warnedNoLiveSession) {
        _warnedNoLiveSession = true;
        terminal.write('\r\n[no live session: input was not sent]\r\n');
        _notifyStatus();
      }
      return;
    }

    unawaited(session.send(utf8.encode(normalized)).catchError(_handleStreamError));
  }

  bool _shouldSuppressDuplicateIosEnter(String data) {
    if (defaultTargetPlatform != TargetPlatform.iOS || !_isEnterOutput(data)) {
      if (data.isNotEmpty && !_isEnterOutput(data)) {
        _lastIosEnterOutputMs = null;
      }
      return false;
    }

    final now = _inputClock.elapsedMilliseconds;
    final last = _lastIosEnterOutputMs;
    _lastIosEnterOutputMs = now;

    return last != null &&
        now - last <= _iosDuplicateEnterWindow.inMilliseconds;
  }

  bool _isEnterOutput(String data) {
    return data == '\r' || data == '\n' || data == '\r\n';
  }

  String _normalizeEnterOutput(String data) {
    return _isEnterOutput(data) ? _enterSequence.value : data;
  }

  void _writeTerminalOutput(String data) {
    terminal.write(data);
  }

  void _rehome() {
    final session = _session;
    if (session is! RoamingTerminalSession ||
        _status != TerminalConnectionStatus.connected) {
      return;
    }
    final roaming = session as RoamingTerminalSession;
    unawaited(roaming.rehome().catchError(_handleStreamError));
  }

  void forceResize() {
    if (_session == null || _status != TerminalConnectionStatus.connected) {
      return;
    }
    _pendingColumns = terminal.viewWidth;
    _pendingRows = terminal.viewHeight;
    _resizeTimer?.cancel();
    _flushResize();
  }

  void _flushResize() {
    final session = _session;
    if (session == null) return;
    if (kDebugMode) {
      debugPrint(
        '[term ${host.name}] -> server ${_pendingColumns}x$_pendingRows',
      );
    }
    session.resize(_pendingColumns, _pendingRows, _pixelWidth, _pixelHeight);
  }

  void _handleStreamError(Object error, [StackTrace? stackTrace]) {
    if (_disposed || _status != TerminalConnectionStatus.connected) {
      return;
    }
    _stopStatusPolling();
    _clearNodeStatus();
    unawaited(_resetFilesCache());
    _status = TerminalConnectionStatus.failed;
    if (_userDisconnected) {
      terminal.write('\r\n$error\r\n');
      notifyListeners();
      return;
    }
    notifyListeners();
    _scheduleAutoReconnect();
  }

  /// Begins polling the terminal state for a session that exposes
  /// [SshSessionAux]. A session without those capabilities polls nothing.
  void _startStatusPolling() {
    _stopStatusPolling();
    if (_aux == null) {
      return;
    }
    _statePollCount = 0;
    unawaited(_pollState());
    _cpuWarmupTimer = Timer(cpuWarmupDelay, () {
      if (_nodeStats == null || _nodeStats!.cpu < 0) {
        unawaited(_pollState());
      }
    });
    _stateTimer = Timer.periodic(
      statePollInterval,
      (_) => unawaited(_pollState()),
    );
  }

  void _stopStatusPolling() {
    _statusEpoch += 1;
    _resetTabMutations();
    _repollQueued = false;
    _stateTimer?.cancel();
    _cpuWarmupTimer?.cancel();
    _stateTimer = null;
    _cpuWarmupTimer = null;
    _pollingState = false;
    _statePollCount = 0;
  }

  /// Forgets every outstanding tab action, so a disconnect / reconnect starts
  /// from the node's tab list rather than a stale optimistic one.
  void _resetTabMutations() {
    _tabMutationEpoch += 1;
    _inFlightTabActions = 0;
  }

  void _clearNodeStatus() {
    _resetTabMutations();
    _cwd = null;
    _gitBranch = null;
    _nodeStats = null;
    _muxer = '';
    _tabs = const [];
    _harnesses = const [];
    // A dropped session falls back to the terminal, where the disconnect
    // overlay and reconnect live.
    _chatView = false;
    cancelReturnToChat();
    _clearConversations();
  }

  /// Debounces a files prefetch for a new [cwd], so a shell that walks through
  /// folders warms only the folder it settles on.
  void _schedulePrefetch(String cwd) {
    _prefetchTimer?.cancel();
    _prefetchTimer = Timer(prefetchDebounce, () {
      _prefetchTimer = null;
      if (_disposed || !isConnected) {
        return;
      }
      unawaited(filesCache.prefetch(cwd));
    });
  }

  /// Cancels the pending prefetch and drops the shared SFTP session and every
  /// cached answer; the next connection starts clean.
  Future<void> _resetFilesCache() async {
    _prefetchTimer?.cancel();
    _prefetchTimer = null;
    await filesCache.reset();
  }

  Future<void> _pollState() async {
    if (_disposed || !isConnected || _pollingState) {
      return;
    }
    final aux = _aux;
    if (aux == null) {
      return;
    }
    _pollingState = true;
    final epoch = _statusEpoch;
    final tabEpoch = _tabMutationEpoch;
    try {
      final state = await aux.fetchState();
      if (_disposed || !isConnected || epoch != _statusEpoch || state == null) {
        // A failed poll keeps the last snapshot: status is best-effort.
        return;
      }
      // A snapshot taken before a tab mutation, or while a tab action is still
      // unanswered, would put the old tab list back: keep the optimistic one
      // and take everything else.
      _applyState(
        state,
        applyTabs: _inFlightTabActions == 0 && tabEpoch == _tabMutationEpoch,
      );
      _statePollCount += 1;
      // `git checkout` does not move the folder, so refresh the branch every
      // few polls as well as on a folder change.
      final current = _cwd;
      if (current != null && _statePollCount % 3 == 0) {
        unawaited(_resolveBranch(current));
      }
    } catch (_) {
      // A status probe must never surface an error.
    } finally {
      _pollingState = false;
      // A refused tab action asked for a reconcile while this (stale) poll was
      // on the wire: read the node's tab list again now.
      if (_repollQueued && epoch == _statusEpoch) {
        _repollQueued = false;
        unawaited(_pollState());
      }
    }
  }

  /// Re-reads the node's state to roll a refused optimistic tab mutation back.
  /// A poll already on the wire left before the mutation, so its tab list is
  /// discarded; queue a fresh one behind it instead of dropping the request.
  void _reconcileTabs() {
    if (_pollingState) {
      _repollQueued = true;
      return;
    }
    unawaited(_pollState());
  }

  /// Folds one [TermState] snapshot (a poll, or a tab action's reply) into
  /// the controller and notifies once if anything visible changed.
  ///
  /// With [applyTabs] false the snapshot's tab list is ignored and the current
  /// (optimistic) one kept: a stale poll, or the reply to a tab action that a
  /// later one has already superseded.
  void _applyState(TermState state, {bool applyTabs = true}) {
    var changed = false;
    final cwd = state.cwd;
    if (cwd.isNotEmpty) {
      if (cwd != _cwd) {
        _cwd = cwd;
        _gitBranch = null;
        changed = true;
        unawaited(_resolveBranch(cwd));
        _schedulePrefetch(cwd);
      }
    } else if (_cwd != null) {
      _cwd = null;
      _gitBranch = null;
      changed = true;
    }
    // A snapshot without a stats sample keeps the last one rather than
    // blanking the meta row.
    final stats = state.stats;
    if (stats != null && stats != _nodeStats) {
      _nodeStats = stats;
      changed = true;
    }
    if (state.muxer != _muxer) {
      _muxer = state.muxer;
      changed = true;
    }
    if (applyTabs && !listEquals(state.tabs, _tabs)) {
      _tabs = state.tabs;
      changed = true;
    }
    if (!listEquals(state.harnesses, _harnesses)) {
      _harnesses = state.harnesses;
      changed = true;
    }
    // The first snapshot after a connect also settles the opening view: the
    // harness it carries is what the Chat-first decision reads.
    _resolveOpeningView();
    if (!_chatView && _returnToChatOnUnblock) {
      final currentTabId = hasTabs ? (activeTab?.id ?? '') : '';
      if (currentTabId != _returnToChatTabId) {
        cancelReturnToChat();
      } else if (!(conversationStatus?.isBlocked ?? false)) {
        cancelReturnToChat();
        if (activeHarness.isNotEmpty) {
          openChatView();
          return;
        }
      }
    }
    if (changed) {
      _syncConversationTarget();
      _notifyStatus();
    }
  }

  /// Whether [id] is the local placeholder of a new tab the node has not
  /// confirmed yet. It has no muxer id, so no tab action can address it.
  static bool isPendingTabId(String id) => id.startsWith(_pendingTabIdPrefix);

  /// Whether a tab action can be sent at all; an optimistic mutation without
  /// one would never be reconciled.
  bool get _canRunTabAction => _aux != null && isConnected;

  /// Swaps in an optimistic tab list: shown at once, guarded from stale polls
  /// until the tab action that motivated it is answered.
  void _setOptimisticTabs(List<TerminalTab> tabs) {
    _tabMutationEpoch += 1;
    _tabs = List.unmodifiable(tabs);
    _syncConversationTarget();
    _notifyStatus();
  }

  /// Focuses tab [id] on the attached muxer.
  Future<bool> selectTab(String id) async {
    if (!_canRunTabAction || isPendingTabId(id)) {
      return false;
    }
    cancelReturnToChat();
    // Optimistically move the highlight so a swipe or tap feels instant; the
    // node's reply (or the next poll) is the source of truth.
    if (_tabs.any((tab) => tab.id == id)) {
      _setOptimisticTabs([
        for (final tab in _tabs) tab.copyWith(active: tab.id == id),
      ]);
    }
    return _runTabAction(TerminalTabAction.select, id: id);
  }

  /// Opens a new tab; [workspace] scopes it to a herdr workspace and
  /// [harness] starts a coding agent in it (`claude` / `codex` / `opencode` /
  /// `pi`), empty for a plain shell.
  ///
  /// A focused placeholder tab appears at once (after the last tab of its
  /// workspace) so the `[N]` count and the tab list move on the tap; the
  /// node's reply replaces it with the real tab, a refusal re-polls it away.
  Future<bool> newTab({String? workspace, String? harness}) async {
    if (!_canRunTabAction) {
      return false;
    }
    if (_muxer.isNotEmpty) {
      final space = workspace ?? '';
      final agent = harness ?? '';
      var label = '';
      var insertAt = _tabs.length;
      if (space.isNotEmpty) {
        final last = _tabs.lastIndexWhere((tab) => tab.workspace == space);
        if (last >= 0) {
          insertAt = last + 1;
          label = _tabs[last].workspaceLabel;
        }
      }
      _pendingTabSeq += 1;
      final placeholder = TerminalTab(
        id: '$_pendingTabIdPrefix$_pendingTabSeq',
        title: agent.isEmpty ? 'New tab' : agent,
        workspace: space,
        workspaceLabel: label,
        active: true,
        harness: agent,
      );
      final tabs = [for (final tab in _tabs) tab.copyWith(active: false)]
        ..insert(insertAt, placeholder);
      _setOptimisticTabs(tabs);
    }
    return _runTabAction(
      TerminalTabAction.newTab,
      workspace: workspace,
      harness: harness,
    );
  }

  /// Closes tab [id] on the attached muxer.
  ///
  /// The row leaves the list at once — a swiped-away `Dismissible` must not
  /// survive the next frame — and focus moves to its neighbour when it was the
  /// focused tab; a refusal re-polls the tab back.
  Future<bool> closeTab(String id) async {
    if (!_canRunTabAction || isPendingTabId(id)) {
      return false;
    }
    final index = _tabs.indexWhere((tab) => tab.id == id);
    if (index >= 0) {
      final closed = _tabs[index];
      final remaining = [
        for (final tab in _tabs)
          if (tab.id != id) tab,
      ];
      if (closed.active && remaining.isNotEmpty) {
        final next = index < remaining.length ? index : remaining.length - 1;
        remaining[next] = remaining[next].copyWith(active: true);
      }
      _setOptimisticTabs(remaining);
    }
    return _runTabAction(TerminalTabAction.close, id: id);
  }

  /// Focuses the tab [offset] places from the active one (−1 previous, +1
  /// next), clamped to the ends: a header swipe past the last tab is a no-op.
  Future<bool> selectAdjacentTab(int offset) async {
    if (_tabs.length < 2) {
      return false;
    }
    final current = _tabs.indexWhere((tab) => tab.active);
    final from = current < 0 ? 0 : current;
    final target = (from + offset).clamp(0, _tabs.length - 1);
    if (target == from) {
      return false;
    }
    return selectTab(_tabs[target].id);
  }

  /// Runs one tab action and applies the node's updated state immediately.
  /// Returns whether the node accepted it; a refusal re-polls so an
  /// optimistic highlight snaps back.
  Future<bool> _runTabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? harness,
  }) async {
    final aux = _aux;
    if (aux == null || !isConnected) {
      return false;
    }
    final epoch = _statusEpoch;
    _inFlightTabActions += 1;
    TermState? state;
    try {
      state = await aux.tabAction(
        action,
        id: id,
        workspace: workspace,
        harness: harness,
      );
    } catch (_) {
      state = null;
    }
    if (_disposed || !isConnected || epoch != _statusEpoch) {
      return false;
    }
    _inFlightTabActions -= 1;
    // With more tab actions still unanswered, this reply predates their
    // optimistic mutations: its tab list would flicker them back, so only the
    // last reply to land carries the tabs.
    final last = _inFlightTabActions == 0;
    if (state == null) {
      if (last) {
        _reconcileTabs();
      }
      return false;
    }
    _applyState(state, applyTabs: last);
    return true;
  }

  Future<void> _resolveBranch(String cwd) async {
    final aux = _aux;
    if (aux == null) {
      return;
    }
    final epoch = _statusEpoch;
    String? branch;
    try {
      final result = await aux.exec(gitCmd(cwd, 'rev-parse --abbrev-ref HEAD'));
      if (result.exitCode == 0) {
        final name = result.stdout.trim();
        if (name.isNotEmpty) {
          final head = name.split('\n').first.trim();
          branch = head == 'HEAD' ? await _detachedHead(aux, cwd) : head;
        }
      }
    } catch (_) {
      // git missing or the folder is not a repository: no branch.
      branch = null;
    }
    if (_disposed || !isConnected || epoch != _statusEpoch || cwd != _cwd) {
      return;
    }
    _setGitBranch(branch);
  }

  /// A detached HEAD's short commit id, or the literal `HEAD` when git cannot
  /// resolve one.
  Future<String?> _detachedHead(SshSessionAux aux, String cwd) async {
    try {
      final result = await aux.exec(gitCmd(cwd, 'rev-parse --short HEAD'));
      if (result.exitCode == 0) {
        final sha = result.stdout.trim();
        if (sha.isNotEmpty) {
          return sha.split('\n').first.trim();
        }
      }
    } catch (_) {
      // Fall through to the literal label.
    }
    return 'HEAD';
  }

  void _setGitBranch(String? branch) {
    if (branch == _gitBranch) {
      return;
    }
    _gitBranch = branch;
    _notifyStatus();
  }

  void _notifyStatus() {
    if (_disposed) {
      return;
    }
    notifyListeners();
  }

  /// Repaints the header when the engine's live route changes (a background
  /// upgrade moves the session off the relay without any session event).
  void _handleTunnelRouteChanged() {
    final next = _tunnelRouteListenable?.value;
    if (next == _tunnelRoute) {
      return;
    }
    _tunnelRoute = next;
    notifyListeners();
  }

  void _fail(String message) {
    if (_disposed) {
      return;
    }
    _status = TerminalConnectionStatus.failed;
    if (!_silentReconnect) {
      terminal.write('\r\n$message\r\n');
    }
    // A failed connect has no harness to wait for: land on the terminal, where
    // the disconnect overlay and its Retry live.
    _resolveOpeningView();
    notifyListeners();
  }

  @override
  void dispose() {
    _disposed = true;
    _cancelAutoReconnect();
    _connectionGeneration += 1;
    _stopStatusPolling();
    stopConversationPolling();
    _clearNodeStatus();
    unawaited(_resetFilesCache());
    _tunnelRouteListenable?.removeListener(_handleTunnelRouteChanged);
    _tunnelRouteListenable = null;
    _resizeTimer?.cancel();
    _openingViewTimer?.cancel();
    _openingViewTimer = null;
    unawaited(_stdoutSubscription?.cancel());
    unawaited(_stderrSubscription?.cancel());
    unawaited(_doneSubscription?.cancel());
    unawaited(_connectivitySubscription?.cancel());
    final session = _session;
    _session = null;
    if (session != null) {
      unawaited(session.close());
    }
    keyboard.dispose();
    super.dispose();
  }
}

/// A prompt sent from the Chat composer that the transcript does not show
/// yet, with the transcript's user-message counts when it was sent so a poll
/// can tell when it lands.
@immutable
class _PendingPrompt {
  const _PendingPrompt({
    required this.message,
    required this.normalized,
    required this.usersBefore,
    required this.sameTextBefore,
    this.polls = 0,
  });

  /// The optimistic user message shown in the list.
  final ConversationMessage message;

  /// The prompt with whitespace collapsed, as compared with the transcript.
  final String normalized;

  /// User messages (shown or pending) ahead of this prompt when it was sent.
  final int usersBefore;

  /// Of those, the ones with the same [normalized] text.
  final int sameTextBefore;

  /// Polls that have come back without it.
  final int polls;

  /// This prompt after one more poll without it, optionally re-based.
  _PendingPrompt aged({int? usersBefore, int? sameTextBefore}) =>
      _PendingPrompt(
        message: message,
        normalized: normalized,
        usersBefore: usersBefore ?? this.usersBefore,
        sameTextBefore: sameTextBefore ?? this.sameTextBefore,
        polls: polls + 1,
      );
}

/// One tab's last-seen conversation, restored when the Chat view returns to
/// it.
@immutable
class _CachedConversation {
  const _CachedConversation({
    required this.snapshot,
    required this.messages,
    required this.pending,
  });

  /// Null when only a pending prompt was shown (sent before the first reply).
  final ConversationSnapshot? snapshot;
  final List<ConversationMessage> messages;
  final List<_PendingPrompt> pending;

  _CachedConversation withPending(List<_PendingPrompt> pending) =>
      _CachedConversation(
        snapshot: snapshot,
        messages: messages,
        pending: pending,
      );
}
