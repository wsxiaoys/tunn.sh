import 'dart:math' as math;

import 'package:conduit/core/presentation/markdown/tunn_markdown.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/terminal/domain/conversation.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// The Chat view's root.
const terminalConversationViewKey = Key('terminalConversationView');

/// The "agent is working" indicator in the composer's note row.
const conversationWorkingKey = Key('conversationWorking');

/// The sticky banner shown while the agent is blocked on the terminal.
const conversationBlockedBannerKey = Key('conversationBlockedBanner');

/// The blocked banner's Open Terminal button.
const conversationOpenTerminalKey = Key('conversationOpenTerminal');

/// The composer's text field.
const conversationComposerFieldKey = Key('conversationComposerField');

/// The composer's image upload button.
const conversationUploadKey = Key('conversationUpload');

/// The composer's send button.
const conversationSendKey = Key('conversationSend');

/// The composer's inline note (blocked) or error (a refused send).
const conversationComposerNoteKey = Key('conversationComposerNote');

/// The whole composer bar: the status line and the capsule under it.
const conversationComposerKey = Key('conversationComposer');

/// The composer's capsule: the message field, optional upload button, and send.
const conversationComposerCapsuleKey = Key('conversationComposerCapsule');

/// One message's bubble.
Key conversationMessageKey(String id) => Key('conversationMessage:$id');

/// One assistant message's `Thinking` disclosure toggle.
Key conversationThinkingToggleKey(String id) =>
    Key('conversationThinkingToggle:$id');

/// One assistant message's tool row (`Read ×2 · Bash ×1`).
Key conversationToolRowKey(String id) => Key('conversationToolRow:$id');

/// One assistant message's expanded thinking text.
Key conversationThinkingBodyKey(String id) =>
    Key('conversationThinkingBody:$id');

/// How close to the bottom (logical px) the list must be for a new message to
/// scroll it down; further up, the reader keeps their place.
const double _stickToBottomSlop = 96;

/// The composer capsule's height for a one-line draft. The field and the send
/// button share it, so the input reads as one pill; only the reader's own
/// multi-line draft grows it. The `[N]` button beside the capsule is its own
/// control and holds this height too, on the same centre line.
const double _composerRowHeight = 48;

/// The gap between the independent `[N]` button and the input capsule, so the
/// tab control reads as a button of its own rather than part of the field.
const double _composerTabGap = 8;

/// Height of the inline error line shown above the capsule on a refused send.
const double _composerNoteHeight = 26;

/// How long a `Thinking` disclosure takes to open or shut. The body's height
/// and the list's scroll share this one clock, so the label the reader tapped
/// holds its place while the text unfolds below it.
const Duration _thinkingReveal = Duration(milliseconds: 180);

/// A quarter turn: what a right-pointing chevron needs to point down at the end
/// of a reveal.
const double _thinkingChevronTurn = math.pi / 2;

/// A phone-first reading view of the coding agent in the focused tab: plain
/// `user` / `assistant` prose, collapsed thinking, the model, a blocked banner
/// that jumps back to the terminal, and a composer that sends a prompt.
///
/// It polls the conversation only while mounted.
class TerminalConversationView extends StatefulWidget {
  const TerminalConversationView({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.onOpenTerminal,
    this.onOpenTabs,
    this.codeFontFamily,
    this.onOpenLink,
    this.onUploadImage,
    super.key,
  });

  final TerminalSessionController session;
  final AppPalette palette;
  final Brightness brightness;

  /// Switches back to the live terminal (approvals, questions, `/model`).
  final VoidCallback onOpenTerminal;

  /// Opens the tab selector. Shows the `[N]` button beside the composer while
  /// the muxer reports tabs; null renders nothing.
  final VoidCallback? onOpenTabs;

  /// The monospace family for code spans and blocks; the terminal's font.
  final String? codeFontFamily;

  /// Opens a link tapped in a message (the same sheet a terminal URL tap
  /// shows); null leaves links inert.
  final ValueChanged<String>? onOpenLink;

  /// Starts the image upload flow and invokes `onInsert` with the uploaded
  /// remote path(s) to insert into the chat draft. When non-null, shows the
  /// upload image button inside the composer capsule beside Send.
  final void Function(ValueChanged<String> onInsert)? onUploadImage;

  @override
  State<TerminalConversationView> createState() =>
      _TerminalConversationViewState();
}

/// One `Thinking` disclosure mid-reveal: the message it belongs to, the body
/// fractions it moves between, and the fraction drawn last.
class _Reveal {
  _Reveal({required this.id, required this.from, required this.to})
    : shown = from;

  final String id;
  final double from;
  final double to;
  double shown;
}

class _TerminalConversationViewState extends State<TerminalConversationView>
    with SingleTickerProviderStateMixin {
  final _scroll = ScrollController();
  late final TextEditingController _draft = TextEditingController(
    text: widget.session.chatDraft,
  );
  final _composerFocus = FocusNode();
  final Set<String> _expandedThinking = <String>{};
  // One key per shown message, so a scrolled-up reader's place can be read
  // before a change and restored after it.
  final Map<String, GlobalKey> _rowKeys = {};
  // One key per message's reasoning body, so its full height can be read while
  // the disclosure is still clipped shut.
  final Map<String, GlobalKey> _bodyKeys = {};
  // Drives the one disclosure opening or shutting right now, if any.
  late final AnimationController _revealCtrl = AnimationController(
    vsync: this,
    duration: _thinkingReveal,
  )..addListener(_handleRevealTick);
  _Reveal? _reveal;
  int _seenMessages = 0;
  String? _sendError;

  @override
  void initState() {
    super.initState();
    _draft.addListener(_handleDraftChanged);
    widget.session.addListener(_handleSessionChanged);
    widget.session.startConversationPolling();
  }

  @override
  void didUpdateWidget(covariant TerminalConversationView oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.session != widget.session) {
      oldWidget.session.removeListener(_handleSessionChanged);
      oldWidget.session.stopConversationPolling();
      widget.session.addListener(_handleSessionChanged);
      widget.session.startConversationPolling();
      _seenMessages = 0;
    }
  }

  @override
  void dispose() {
    widget.session.removeListener(_handleSessionChanged);
    widget.session.stopConversationPolling();
    _draft.removeListener(_handleDraftChanged);
    _draft.dispose();
    _composerFocus.dispose();
    _scroll.dispose();
    _revealCtrl.dispose();
    super.dispose();
  }

  void _handleDraftChanged() {
    widget.session.chatDraft = _draft.text;
    if (_sendError != null) {
      setState(() => _sendError = null);
    }
  }

  /// Inserts uploaded remote [paths] into the composer draft at the current
  /// selection (or at the end when there is no valid selection), padding with
  /// spaces when adjacent to non-whitespace text.
  void _insertUploadedPaths(String paths) {
    if (!mounted || paths.trim().isEmpty) {
      return;
    }
    final current = _draft.text;
    final selection = _draft.selection;
    final start = selection.isValid
        ? selection.start.clamp(0, current.length)
        : current.length;
    final end = selection.isValid
        ? selection.end.clamp(start, current.length)
        : current.length;
    final before = current.substring(0, start);
    final after = current.substring(end);
    final needsLeadingSpace =
        before.isNotEmpty && !RegExp(r'\s$').hasMatch(before);
    final needsTrailingSpace =
        after.isNotEmpty && !RegExp(r'^\s').hasMatch(after);
    final inserted =
        '${needsLeadingSpace ? ' ' : ''}$paths${needsTrailingSpace ? ' ' : ''}';
    final nextText = '$before$inserted$after';
    final cursor = before.length + inserted.length;
    _draft.value = TextEditingValue(
      text: nextText,
      selection: TextSelection.collapsed(offset: cursor),
    );
  }

  void _handleSessionChanged() {
    if (!mounted) {
      return;
    }
    final count = widget.session.conversationMessages.length;
    // The list is reversed, so offset 0 is the bottom: a reader there stays
    // pinned to the newest message as rows are added or grow. A reader
    // scrolled up is a different matter — a row added (or a reply growing) at
    // the bottom pushes everything above it up — so remember where an older
    // row sits now and put it back after the frame.
    final anchor = _seenMessages > 0 && !_isNearBottom()
        ? _historyAnchor()
        : null;
    if (anchor != null) {
      WidgetsBinding.instance.addPostFrameCallback((_) => _restore(anchor));
    }
    if (count == _seenMessages) {
      setState(() {});
      return;
    }
    // Decide before the new rows lay out: only a reader already at the bottom
    // (or the first load) follows new messages down.
    final follow =
        _seenMessages == 0 || count < _seenMessages || anchor == null;
    _seenMessages = count;
    if (count == 0) {
      _expandedThinking.clear();
      _settleReveal();
    }
    setState(() {});
    if (follow) {
      WidgetsBinding.instance.addPostFrameCallback((_) => _jumpToBottom());
    }
  }

  /// The topmost row on screen and its y, or null when none is laid out. It
  /// is history, so a change at the bottom does not touch its content.
  (GlobalKey, double)? _historyAnchor() {
    final view = context.findRenderObject();
    final top = view is RenderBox && view.hasSize
        ? view.localToGlobal(Offset.zero).dy
        : double.negativeInfinity;
    (GlobalKey, double)? best;
    for (final key in _rowKeys.values) {
      final box = key.currentContext?.findRenderObject();
      if (box is! RenderBox || !box.attached || !box.hasSize) {
        continue;
      }
      final y = box.localToGlobal(Offset.zero).dy;
      // Rows cached above the viewport may be dropped once the list shifts;
      // anchor on one the reader can see.
      if (y + box.size.height <= top) {
        continue;
      }
      if (best == null || y < best.$2) {
        best = (key, y);
      }
    }
    return best;
  }

  /// Scrolls so [anchor]'s row is back where it was before the frame.
  void _restore((GlobalKey, double) anchor) {
    final box = anchor.$1.currentContext?.findRenderObject();
    if (!mounted ||
        !_scroll.hasClients ||
        box is! RenderBox ||
        !box.attached ||
        !box.hasSize) {
      return;
    }
    final drift = anchor.$2 - box.localToGlobal(Offset.zero).dy;
    if (drift.abs() < 0.5) {
      return;
    }
    _shiftContent(drift);
  }

  /// Moves the content down the screen by [delta] logical px. The list is
  /// reversed, so a larger offset moves the content down.
  void _shiftContent(double delta) {
    if (delta == 0 || !_scroll.hasClients) {
      return;
    }
    final position = _scroll.position;
    _scroll.jumpTo(
      (position.pixels + delta).clamp(
        position.minScrollExtent,
        position.maxScrollExtent,
      ),
    );
  }

  GlobalKey _rowKey(String id) =>
      _rowKeys.putIfAbsent(id, () => GlobalKey(debugLabel: id));

  GlobalKey _bodyKey(String id) =>
      _bodyKeys.putIfAbsent(id, () => GlobalKey(debugLabel: 'thinking:$id'));

  /// Drops the row keys of messages no longer in the list.
  void _pruneRowKeys(List<ConversationMessage> messages) {
    if (_rowKeys.length <= messages.length) {
      return;
    }
    final ids = {for (final message in messages) message.id};
    _rowKeys.removeWhere((id, _) => !ids.contains(id));
    _bodyKeys.removeWhere((id, _) => !ids.contains(id));
  }

  /// Whether the reader is at (or near) the newest message. The list is
  /// reversed, so the bottom is offset 0.
  bool _isNearBottom() {
    if (!_scroll.hasClients) {
      return true;
    }
    return _scroll.position.pixels <= _stickToBottomSlop;
  }

  void _jumpToBottom() {
    if (!mounted || !_scroll.hasClients || _scroll.position.pixels == 0) {
      return;
    }
    _scroll.jumpTo(0);
  }

  /// Sends the draft optimistically: the composer clears and the prompt shows
  /// as a bubble at once; a refusal brings the text back (unless something
  /// new was typed meanwhile) with the reason in the note row.
  Future<void> _send() async {
    final text = _draft.text;
    if (text.trim().isEmpty || widget.session.sendingPrompt) {
      return;
    }
    setState(() => _sendError = null);
    final sending = widget.session.sendPrompt(text);
    // [sendPrompt] has already cleared [TerminalSessionController.chatDraft]
    // and appended the pending bubble when it accepted the prompt.
    final accepted = widget.session.sendingPrompt;
    if (accepted) {
      _draft.clear();
      _jumpToBottom();
    }
    final result = await sending;
    if (!mounted) {
      return;
    }
    if (result.ok) {
      return;
    }
    if (accepted && _draft.text.isEmpty) {
      _draft.text = text;
      _draft.selection = TextSelection.collapsed(offset: text.length);
    }
    setState(() => _sendError = result.error);
  }

  /// Opens or shuts [id]'s reasoning.
  ///
  /// The list is reversed and pinned to the newest message, so height added
  /// inside a row is borrowed from the rows above it: left alone, the tapped
  /// label is shoved up the screen by the whole height of the text it reveals,
  /// which reads as the disclosure opening upwards. So the body's height and
  /// the list's scroll are driven by one clock: each frame the body grows and
  /// the list is shifted by exactly that much, and the label the reader tapped
  /// holds its place while the text unfolds below it.
  void _toggleThinking(String id) {
    // A disclosure still moving: land it before starting the next one.
    _settleReveal();
    final opening = !_expandedThinking.remove(id);
    if (opening) {
      _expandedThinking.add(id);
    }
    _reveal = _Reveal(id: id, from: opening ? 0 : 1, to: opening ? 1 : 0);
    setState(() {});
    // The first tick lands on the frame that also lays the body out at its
    // full height behind the clip — the frame that measures it. Every tick
    // after that is compensated.
    _revealCtrl.forward(from: 0);
  }

  /// Ends an in-flight reveal where it stands, keeping the geometry it had
  /// reached.
  void _settleReveal() {
    final reveal = _reveal;
    _reveal = null;
    _revealCtrl.stop();
    if (reveal != null) {
      _shiftContent((reveal.to - reveal.shown) * _bodyHeight(reveal.id));
    }
  }

  /// One frame of a reveal: draw the body at [shown] and pull the list up by
  /// the height that adds. Runs before the frame lays out, so both land in the
  /// same frame and the row's label does not move.
  void _handleRevealTick() {
    final reveal = _reveal;
    if (reveal == null) {
      return;
    }
    final shown =
        reveal.from +
        (reveal.to - reveal.from) * Curves.easeOut.transform(_revealCtrl.value);
    _shiftContent((shown - reveal.shown) * _bodyHeight(reveal.id));
    reveal.shown = shown;
    if (_revealCtrl.isCompleted) {
      // Done: a shut disclosure drops its body, an open one keeps it and falls
      // back to [_expandedThinking].
      _reveal = null;
    }
    setState(() {});
  }

  /// How much of [id]'s reasoning body to draw: 1 open, 0 shut, in between
  /// while it moves. Null when the message has no body on screen at all.
  double? _thinkingFraction(String id) {
    final reveal = _reveal;
    if (reveal != null && reveal.id == id) {
      return reveal.shown;
    }
    return _expandedThinking.contains(id) ? 1 : null;
  }

  /// The laid-out height of [id]'s reasoning body, or 0 when it is not built.
  double _bodyHeight(String id) {
    final box = _bodyKeys[id]?.currentContext?.findRenderObject();
    return box is RenderBox && box.attached && box.hasSize
        ? box.size.height
        : 0;
  }

  Future<void> _copy(String text) async {
    await Clipboard.setData(ClipboardData(text: text));
    if (!mounted) {
      return;
    }
    ScaffoldMessenger.maybeOf(context)?.showSnackBar(
      const SnackBar(
        content: Text('Copied message'),
        duration: Duration(seconds: 1),
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final session = widget.session;
    final palette = widget.palette;
    final brightness = widget.brightness;
    final snapshot = session.conversation;
    final status = session.conversationStatus;
    final blocked = status?.isBlocked ?? false;

    return Container(
      key: terminalConversationViewKey,
      color: palette.canvasFor(brightness),
      child: Column(
        children: [
          Expanded(child: _buildMessages(snapshot)),
          if (blocked && status != null)
            _BlockedComposerBar(
              session: session,
              status: status,
              palette: palette,
              brightness: brightness,
              onOpenTerminal: widget.onOpenTerminal,
              onOpenTabs: widget.onOpenTabs,
            )
          else
            _Composer(
              controller: _draft,
              focusNode: _composerFocus,
              session: session,
              status: status,
              sending: session.sendingPrompt,
              error: _sendError,
              palette: palette,
              brightness: brightness,
              onSend: _send,
              onOpenTerminal: widget.onOpenTerminal,
              onOpenTabs: widget.onOpenTabs,
              onUploadImage: widget.onUploadImage == null
                  ? null
                  : () => widget.onUploadImage!(_insertUploadedPaths),
            ),
        ],
      ),
    );
  }

  Widget _buildMessages(ConversationSnapshot? snapshot) {
    final session = widget.session;
    final muted = widget.palette.mutedForegroundFor(widget.brightness);
    final messages = session.conversationMessages;
    _pruneRowKeys(messages);
    if (messages.isEmpty) {
      final String label;
      if (session.conversationFailed) {
        label = 'Could not load the conversation.';
      } else if (snapshot == null) {
        label = 'Loading conversation…';
      } else {
        label = 'No messages yet.';
      }
      return Center(
        child: Padding(
          padding: const EdgeInsets.all(24),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              Text(label, style: TextStyle(color: muted, fontSize: 14)),
              if (session.conversationFailed) ...[
                const SizedBox(height: 12),
                TextButton.icon(
                  onPressed: widget.onOpenTerminal,
                  icon: const Icon(Icons.terminal_rounded, size: 18),
                  label: const Text('Open Terminal'),
                ),
              ],
            ],
          ),
        ),
      );
    }
    return GestureDetector(
      // A tap on the reading area dismisses the soft keyboard.
      onTap: _composerFocus.unfocus,
      behavior: HitTestBehavior.translucent,
      // Reversed so the list is anchored at the newest message: it opens at
      // the bottom on frame 0 (offset 0) with no jump down from the top, a
      // shrinking viewport (the soft keyboard) keeps the bottom in view, and
      // history above stays put as replies stream in. Index 0 is the newest.
      // Shrink-wrapped under a top alignment, so a conversation shorter than
      // the screen still starts at the top rather than hanging at the bottom.
      child: Align(
        alignment: Alignment.topCenter,
        child: ListView.builder(
          controller: _scroll,
          reverse: true,
          shrinkWrap: true,
          // EdgeInsets stay visual under `reverse`: 16 below the newest one.
          padding: const EdgeInsets.fromLTRB(12, 12, 12, 16),
          itemCount: messages.length,
          // Keyed by message id, so a message added at the bottom (index 0)
          // moves the existing rows up an index without rebuilding them: their
          // laid-out offsets hold and a reader scrolled up keeps their place.
          findChildIndexCallback: (key) {
            if (key is! ValueKey<String>) {
              return null;
            }
            final position = messages.lastIndexWhere((m) => m.id == key.value);
            return position < 0 ? null : messages.length - 1 - position;
          },
          itemBuilder: (context, index) {
            final position = messages.length - 1 - index;
            final message = messages[position];
            return Padding(
              key: ValueKey<String>(message.id),
              padding: EdgeInsets.only(top: position == 0 ? 0 : 14),
              child: KeyedSubtree(
                key: _rowKey(message.id),
                child: message.isUser
                    ? _UserBubble(
                        message: message,
                        palette: widget.palette,
                        brightness: widget.brightness,
                        codeFontFamily: widget.codeFontFamily,
                        onOpenLink: widget.onOpenLink,
                        onCopy: () => _copy(message.text),
                      )
                    : _AssistantMessage(
                        message: message,
                        thinkingFraction: _thinkingFraction(message.id),
                        bodyKey: _bodyKey(message.id),
                        onToggleThinking: () => _toggleThinking(message.id),
                        palette: widget.palette,
                        brightness: widget.brightness,
                        codeFontFamily: widget.codeFontFamily,
                        onOpenLink: widget.onOpenLink,
                        onCopy: () => _copy(message.text),
                      ),
              ),
            );
          },
        ),
      ),
    );
  }
}

/// The bottom bar shown in place of the composer while the agent waits on the
/// terminal, keeping the `[N]` tab button reachable alongside a one-tap jump
/// back to the terminal.
class _BlockedComposerBar extends StatelessWidget {
  const _BlockedComposerBar({
    required this.session,
    required this.status,
    required this.palette,
    required this.brightness,
    required this.onOpenTerminal,
    this.onOpenTabs,
  });

  final TerminalSessionController session;
  final AgentStatus status;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onOpenTerminal;
  final VoidCallback? onOpenTabs;

  @override
  Widget build(BuildContext context) {
    final coral = agentStatusColor(AgentState.blocked, palette, brightness)!;
    final foreground = palette.foregroundFor(brightness);
    final panelFill = palette.panelFor(brightness);
    final tabs = onOpenTabs != null && session.hasTabs;

    return Material(
      key: conversationBlockedBannerKey,
      color: panelFill,
      child: Container(
        decoration: BoxDecoration(
          border: Border(
            top: BorderSide(color: palette.hairlineFor(brightness)),
          ),
        ),
        padding: const EdgeInsets.fromLTRB(8, 10, 8, 10),
        child: Row(
          crossAxisAlignment: CrossAxisAlignment.end,
          children: [
            if (tabs) ...[
              TerminalTabCountButton(
                session: session,
                palette: palette,
                brightness: brightness,
                surface: panelFill,
                onPressed: onOpenTabs!,
              ),
              const SizedBox(width: _composerTabGap),
            ],
            Expanded(
              child: Container(
                height: _composerRowHeight,
                decoration: BoxDecoration(
                  color: coral.withValues(alpha: 0.14),
                  borderRadius: BorderRadius.circular(_composerRowHeight / 2),
                ),
                foregroundDecoration: BoxDecoration(
                  borderRadius: BorderRadius.circular(_composerRowHeight / 2),
                  border: Border.all(color: coral.withValues(alpha: 0.45)),
                ),
                child: Row(
                  children: [
                    const SizedBox(width: 14),
                    Icon(Icons.front_hand_rounded, size: 18, color: coral),
                    const SizedBox(width: 8),
                    Expanded(
                      child: Text(
                        agentStatusLabel(status),
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(
                          color: foreground,
                          fontSize: 14.5,
                          fontWeight: FontWeight.w600,
                          height: 1.2,
                        ),
                      ),
                    ),
                    const SizedBox(width: 8),
                    Padding(
                      padding: const EdgeInsets.all(4),
                      child: FilledButton(
                        key: conversationOpenTerminalKey,
                        onPressed: onOpenTerminal,
                        style: FilledButton.styleFrom(
                          backgroundColor: coral,
                          foregroundColor: palette.canvasFor(brightness),
                          minimumSize: const Size(0, 40),
                          padding: const EdgeInsets.symmetric(horizontal: 16),
                          shape: const StadiumBorder(),
                          tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                          textStyle: Theme.of(context).textTheme.labelLarge
                              ?.copyWith(
                                fontSize: 14,
                                fontWeight: FontWeight.w700,
                              ),
                        ),
                        child: const Text('Reply'),
                      ),
                    ),
                  ],
                ),
              ),
            ),
          ],
        ),
      ),
    );
  }
}

/// A user prompt: a tinted card on the right.
class _UserBubble extends StatelessWidget {
  const _UserBubble({
    required this.message,
    required this.palette,
    required this.brightness,
    required this.onCopy,
    this.codeFontFamily,
    this.onOpenLink,
  });

  final ConversationMessage message;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onCopy;
  final String? codeFontFamily;
  final ValueChanged<String>? onOpenLink;

  @override
  Widget build(BuildContext context) {
    final accent = palette.accentFor(brightness);
    return Align(
      alignment: Alignment.centerRight,
      child: FractionallySizedBox(
        widthFactor: 0.86,
        alignment: Alignment.centerRight,
        child: Align(
          alignment: Alignment.centerRight,
          child: GestureDetector(
            key: conversationMessageKey(message.id),
            onLongPress: onCopy,
            child: Container(
              padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 9),
              decoration: BoxDecoration(
                color: accent.withValues(alpha: 0.16),
                borderRadius: const BorderRadius.only(
                  topLeft: Radius.circular(14),
                  topRight: Radius.circular(14),
                  bottomLeft: Radius.circular(14),
                  bottomRight: Radius.circular(4),
                ),
                border: Border.all(color: accent.withValues(alpha: 0.28)),
              ),
              // A short prompt hugs its text; the renderer alone would
              // stretch to the bubble's maximum width.
              child: IntrinsicWidth(
                child: TunnMarkdown(
                  data: message.text,
                  palette: palette,
                  brightness: brightness,
                  codeFontFamily: codeFontFamily,
                  onOpenLink: onOpenLink,
                ),
              ),
            ),
          ),
        ),
      ),
    );
  }
}

/// An assistant reply: full-width prose with an optional thinking disclosure
/// above it. [thinkingFraction] is how much of that disclosure to draw — 1 when
/// it is open, 0 to 1 while it opens or shuts, null when the message has no
/// reasoning on screen at all.
class _AssistantMessage extends StatelessWidget {
  const _AssistantMessage({
    required this.message,
    required this.thinkingFraction,
    required this.bodyKey,
    required this.onToggleThinking,
    required this.palette,
    required this.brightness,
    required this.onCopy,
    this.codeFontFamily,
    this.onOpenLink,
  });

  final ConversationMessage message;
  final double? thinkingFraction;
  final GlobalKey bodyKey;
  final VoidCallback onToggleThinking;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onCopy;
  final String? codeFontFamily;
  final ValueChanged<String>? onOpenLink;

  @override
  Widget build(BuildContext context) {
    final muted = palette.mutedForegroundFor(brightness);
    final thinking = message.thinking;
    final reveal = thinkingFraction;
    final toolSummary = message.toolSummary;
    return Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        if (thinking.isNotEmpty) ...[
          InkWell(
            key: conversationThinkingToggleKey(message.id),
            onTap: onToggleThinking,
            borderRadius: BorderRadius.circular(6),
            child: Padding(
              padding: const EdgeInsets.symmetric(vertical: 4),
              child: Row(
                children: [
                  Transform.rotate(
                    angle: (reveal ?? 0) * _thinkingChevronTurn,
                    child: Icon(
                      Icons.chevron_right_rounded,
                      size: 18,
                      color: muted,
                    ),
                  ),
                  const SizedBox(width: 2),
                  Text(
                    'Thinking',
                    style: TextStyle(
                      color: muted,
                      fontSize: 12.5,
                      fontStyle: FontStyle.italic,
                      fontWeight: FontWeight.w500,
                    ),
                  ),
                ],
              ),
            ),
          ),
          if (reveal != null)
            // Clipped, not removed, while it opens or shuts: the body is laid
            // out at its full height behind the clip, so the view can pull the
            // list up by exactly what the body adds as it grows. Once it is
            // open the clip goes away and it paints as the plain block it
            // always was.
            reveal >= 1
                ? _thinkingBody()
                : ClipRect(
                    child: Align(
                      alignment: Alignment.topLeft,
                      heightFactor: reveal,
                      child: _thinkingBody(),
                    ),
                  ),
          const SizedBox(height: 2),
        ],
        if (toolSummary.isNotEmpty)
          Padding(
            key: conversationToolRowKey(message.id),
            padding: EdgeInsets.only(
              top: thinking.isEmpty ? 2 : 0,
              bottom: message.text.isEmpty ? 0 : 6,
            ),
            child: Text(
              toolSummary,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: muted,
                fontSize: 11.5,
                height: 1.3,
                fontFamily: codeFontFamily ?? 'monospace',
                fontFamilyFallback: const ['Menlo', 'Courier', 'monospace'],
              ),
            ),
          ),
        if (message.text.isNotEmpty)
          GestureDetector(
            key: conversationMessageKey(message.id),
            onLongPress: onCopy,
            child: TunnMarkdown(
              data: message.text,
              palette: palette,
              brightness: brightness,
              codeFontFamily: codeFontFamily,
              onOpenLink: onOpenLink,
            ),
          ),
      ],
    );
  }

  /// The reasoning text: muted italics behind a hairline rule. Keyed so the
  /// view can read its full height while the disclosure is still clipped shut.
  Widget _thinkingBody() => KeyedSubtree(
    key: bodyKey,
    child: Container(
      key: conversationThinkingBodyKey(message.id),
      margin: const EdgeInsets.only(left: 8, top: 2, bottom: 6),
      padding: const EdgeInsets.only(left: 10),
      decoration: BoxDecoration(
        border: Border(
          left: BorderSide(color: palette.borderFor(brightness), width: 2),
        ),
      ),
      child: Text(
        message.thinking,
        style: TextStyle(
          color: palette.mutedForegroundFor(brightness),
          fontSize: 13,
          height: 1.4,
          fontStyle: FontStyle.italic,
        ),
      ),
    ),
  );
}

/// The bottom input: an independent `[N]` tab button beside a capsule that
/// holds a multi-line field, an optional image upload button, and the send
/// button, under a status line for a blocked agent or a refused send.
///
/// The bar's height is fixed: the status line is always laid out (empty while
/// there is nothing to say), the working dot rides a slot the field reserves in
/// both states, and the `[N]` button keeps one width for any count, so nothing
/// the agent or the muxer does moves the bar or the transcript above it. Only
/// the reader's own multi-line draft grows the capsule.
class _Composer extends StatelessWidget {
  const _Composer({
    required this.controller,
    required this.focusNode,
    required this.session,
    required this.status,
    required this.sending,
    required this.error,
    required this.palette,
    required this.brightness,
    required this.onSend,
    required this.onOpenTerminal,
    this.onOpenTabs,
    this.onUploadImage,
  });

  final TextEditingController controller;
  final FocusNode focusNode;
  final TerminalSessionController session;
  final AgentStatus? status;
  final bool sending;
  final String? error;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onSend;
  final VoidCallback onOpenTerminal;
  final VoidCallback? onOpenTabs;
  final VoidCallback? onUploadImage;

  @override
  Widget build(BuildContext context) {
    final accent = palette.accentFor(brightness);
    final capsuleFill = palette.panelElevatedFor(brightness);
    // The panel the whole composer sits on: the `[N]` button beside the
    // capsule paints its tint over this, not over the capsule's own fill.
    final panelFill = palette.panelFor(brightness);
    // The working dot rides the message field's own trailing edge, so the
    // field's box, the composer's height and every rect in the row are the
    // same whether the agent is working or idle.
    final working = status?.state == AgentState.working;
    final tabs = onOpenTabs != null && session.hasTabs;
    return Material(
      key: conversationComposerKey,
      color: palette.panelFor(brightness),
      child: Container(
        decoration: BoxDecoration(
          border: Border(
            top: BorderSide(color: palette.hairlineFor(brightness)),
          ),
        ),
        padding: EdgeInsets.fromLTRB(8, error != null ? 4 : 10, 8, 10),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            if (error != null) ...[
              _note(context),
              const SizedBox(height: 4),
            ],
            // The `[N]` control is its own button to the LEFT of the input
            // capsule, not a child of it: the input box stays just the field
            // and Send, and the tab control's tap target never overlaps the
            // field. Bottom-aligned, so neither the button nor the send disc
            // moves while the reader's own draft grows the capsule upwards.
            Row(
              crossAxisAlignment: CrossAxisAlignment.end,
              children: [
                if (tabs) ...[
                  // The `[N]` tab button leads the composer row, so switching
                  // tabs is a one-handed reach in Chat view too.
                  TerminalTabCountButton(
                    session: session,
                    palette: palette,
                    brightness: brightness,
                    surface: panelFill,
                    onPressed: onOpenTabs!,
                  ),
                  const SizedBox(width: _composerTabGap),
                ],
                // The capsule: the message field, optional upload button, and
                // send button, so the input surface never wraps the tab
                // control.
                Expanded(
                  child: ListenableBuilder(
                    listenable: focusNode,
                    builder: (context, child) => AnimatedContainer(
                      key: conversationComposerCapsuleKey,
                      duration: const Duration(milliseconds: 120),
                      constraints: const BoxConstraints(
                        minHeight: _composerRowHeight,
                      ),
                      decoration: BoxDecoration(
                        color: capsuleFill,
                        borderRadius: BorderRadius.circular(
                          _composerRowHeight / 2,
                        ),
                      ),
                      // The outline is painted over the capsule rather than
                      // laid out inside it, so the field and send share the
                      // capsule's full 44pt and sit on its exact centre line.
                      foregroundDecoration: BoxDecoration(
                        borderRadius: BorderRadius.circular(
                          _composerRowHeight / 2,
                        ),
                        border: Border.all(
                          color: focusNode.hasFocus
                              ? accent.withValues(alpha: 0.55)
                              : palette.borderFor(brightness),
                        ),
                      ),
                      child: child,
                    ),
                    child: Row(
                      // Bottom-aligned, so the upload and send controls stay on
                      // the last line while the reader's own draft grows the
                      // capsule.
                      crossAxisAlignment: CrossAxisAlignment.end,
                      children: [
                        Expanded(child: _field(working)),
                        if (onUploadImage != null) _uploadButton(),
                        _sendButton(accent, capsuleFill),
                      ],
                    ),
                  ),
                ),
              ],
            ),
          ],
        ),
      ),
    );
  }

  Widget _field(bool working) => TextField(
    key: conversationComposerFieldKey,
    controller: controller,
    focusNode: focusNode,
    keyboardType: TextInputType.multiline,
    textCapitalization: TextCapitalization.sentences,
    textAlignVertical: TextAlignVertical.center,
    minLines: 1,
    maxLines: 5,
    style: TextStyle(color: palette.foregroundFor(brightness), fontSize: 15),
    decoration: InputDecoration(
      isDense: true,
      hintText: 'Message…',
      // The capsule draws the shape; the field is bare text inside it.
      filled: false,
      border: InputBorder.none,
      enabledBorder: InputBorder.none,
      focusedBorder: InputBorder.none,
      disabledBorder: InputBorder.none,
      constraints: const BoxConstraints(minHeight: _composerRowHeight),
      // The dot sits inside the field at its trailing edge; its slot is
      // reserved in both states, so the field never resizes and a long draft
      // never reflows when the agent starts or stops working.
      suffixIcon: SizedBox(
        width: 22,
        height: 20,
        child: Align(
          alignment: Alignment.centerLeft,
          child: working
              ? Tooltip(
                  message: agentStatusLabel(status!),
                  child: AgentStatusDot(
                    key: conversationWorkingKey,
                    color: agentStatusColor(
                      AgentState.working,
                      palette,
                      brightness,
                    )!,
                    size: 7,
                  ),
                )
              : null,
        ),
      ),
      suffixIconConstraints: const BoxConstraints(minWidth: 0, minHeight: 0),
      contentPadding: const EdgeInsets.fromLTRB(
        // The field is the capsule's leading edge now that the `[N]` button
        // sits outside it, so it gets the full inner padding.
        16,
        // A point more above than below: Roboto's ascent outweighs its
        // descent, so equal padding draws the line visibly high against the
        // send arrow.
        13,
        0,
        11,
      ),
    ),
  );

  /// Image upload: sits inside the capsule immediately to the left of Send.
  Widget _uploadButton() => SizedBox(
    width: 40,
    height: _composerRowHeight,
    child: Center(
      child: IconButton(
        key: conversationUploadKey,
        tooltip: 'Upload image',
        onPressed: onUploadImage,
        iconSize: 20,
        icon: const Icon(Icons.add_photo_alternate_outlined),
        style: IconButton.styleFrom(
          fixedSize: const Size(40, _composerRowHeight),
          minimumSize: const Size(40, _composerRowHeight),
          padding: EdgeInsets.zero,
          tapTargetSize: MaterialTapTargetSize.shrinkWrap,
          foregroundColor: palette.mutedForegroundFor(brightness),
        ),
      ),
    ),
  );

  /// Send: a disc inset in the capsule's trailing end, concentric with it —
  /// filled accent once there is something to send, the field's quiet tint
  /// otherwise. The whole 44pt end of the capsule is its hit target.
  Widget _sendButton(Color accent, Color surface) => SizedBox.square(
    dimension: _composerRowHeight,
    child: Center(
      child: ValueListenableBuilder<TextEditingValue>(
        valueListenable: controller,
        builder: (context, value, _) {
          final enabled = !sending && value.text.trim().isNotEmpty;
          final foreground = palette.foregroundFor(brightness);
          return IconButton(
            key: conversationSendKey,
            tooltip: 'Send',
            onPressed: enabled ? onSend : null,
            iconSize: 18,
            icon: const Icon(Icons.arrow_upward_rounded),
            style: IconButton.styleFrom(
              fixedSize: const Size.square(_composerRowHeight - 14),
              minimumSize: const Size.square(_composerRowHeight - 14),
              shape: const CircleBorder(),
              padding: EdgeInsets.zero,
              // Padded: the button lays out at the 44pt slot and takes taps
              // anywhere in it while drawing the 30pt disc.
              tapTargetSize: MaterialTapTargetSize.padded,
              backgroundColor: accent,
              foregroundColor: palette.onAccentFor(brightness),
              disabledBackgroundColor: Color.alphaBlend(
                foreground.withValues(alpha: 0.06),
                surface,
              ),
              disabledForegroundColor: palette.subtleForegroundFor(brightness),
            ),
          );
        },
      ),
    ),
  );

  /// The status line over the capsule. Its height is reserved whether or not
  /// there is an error, so a refused send never adds a row.
  Widget _note(BuildContext context) {
    final error = this.error;
    final noteColor = palette.dangerFor(brightness);
    return SizedBox(
      height: _composerNoteHeight,
      child: error == null
          ? null
          : Padding(
              key: conversationComposerNoteKey,
              // Lined up with the capsule's inner ends: the icon under the
              // chip's edge, `Open Terminal` ending under the send disc.
              padding: const EdgeInsets.only(left: 6),
              child: Row(
                children: [
                  Icon(
                    Icons.error_outline_rounded,
                    size: 13,
                    color: noteColor,
                  ),
                  const SizedBox(width: 6),
                  Expanded(
                    child: Text(
                      error,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: TextStyle(
                        color: noteColor,
                        fontSize: 12,
                        height: 1.2,
                      ),
                    ),
                  ),
                  TextButton(
                    onPressed: onOpenTerminal,
                    style: TextButton.styleFrom(
                      minimumSize: const Size(0, _composerNoteHeight),
                      padding: const EdgeInsets.symmetric(horizontal: 8),
                      tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                      visualDensity: VisualDensity.compact,
                      textStyle: Theme.of(context).textTheme.labelLarge
                          ?.copyWith(
                            fontSize: 12,
                            fontWeight: FontWeight.w700,
                          ),
                    ),
                    child: const Text('Open Terminal'),
                  ),
                ],
              ),
            ),
    );
  }
}
