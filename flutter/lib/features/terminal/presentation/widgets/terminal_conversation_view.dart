import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/terminal/domain/conversation.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// The Chat view's root.
const terminalConversationViewKey = Key('terminalConversationView');

/// The read-only `harness · model` pill.
const conversationModelPillKey = Key('conversationModelPill');

/// The "agent is working" indicator beside the model pill.
const conversationWorkingKey = Key('conversationWorking');

/// The sticky banner shown while the agent is blocked on the terminal.
const conversationBlockedBannerKey = Key('conversationBlockedBanner');

/// The blocked banner's Open Terminal button.
const conversationOpenTerminalKey = Key('conversationOpenTerminal');

/// The composer's text field.
const conversationComposerFieldKey = Key('conversationComposerField');

/// The composer's send button.
const conversationSendKey = Key('conversationSend');

/// The composer's inline note (blocked) or error (a refused send).
const conversationComposerNoteKey = Key('conversationComposerNote');

/// One message's bubble.
Key conversationMessageKey(String id) => Key('conversationMessage:$id');

/// One assistant message's `Thought` disclosure toggle.
Key conversationThinkingToggleKey(String id) =>
    Key('conversationThinkingToggle:$id');

/// One assistant message's expanded thinking text.
Key conversationThinkingBodyKey(String id) =>
    Key('conversationThinkingBody:$id');

/// How close to the bottom (logical px) the list must be for a new message to
/// scroll it down; further up, the reader keeps their place.
const double _stickToBottomSlop = 96;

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

  @override
  State<TerminalConversationView> createState() =>
      _TerminalConversationViewState();
}

class _TerminalConversationViewState extends State<TerminalConversationView> {
  final _scroll = ScrollController();
  late final TextEditingController _draft = TextEditingController(
    text: widget.session.chatDraft,
  );
  final _composerFocus = FocusNode();
  final Set<String> _expandedThinking = <String>{};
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
    super.dispose();
  }

  void _handleDraftChanged() {
    widget.session.chatDraft = _draft.text;
    if (_sendError != null) {
      setState(() => _sendError = null);
    }
  }

  void _handleSessionChanged() {
    if (!mounted) {
      return;
    }
    final count = widget.session.conversationMessages.length;
    if (count == _seenMessages) {
      setState(() {});
      return;
    }
    // Decide before the new rows lay out: only a reader already at the bottom
    // (or the first load) follows new messages down.
    final follow =
        _seenMessages == 0 || count < _seenMessages || _isNearBottom();
    _seenMessages = count;
    if (count == 0) {
      _expandedThinking.clear();
    }
    setState(() {});
    if (follow) {
      WidgetsBinding.instance.addPostFrameCallback((_) => _jumpToBottom());
    }
  }

  bool _isNearBottom() {
    if (!_scroll.hasClients) {
      return true;
    }
    final position = _scroll.position;
    return position.maxScrollExtent - position.pixels <= _stickToBottomSlop;
  }

  void _jumpToBottom() {
    if (!mounted || !_scroll.hasClients) {
      return;
    }
    _scroll.jumpTo(_scroll.position.maxScrollExtent);
  }

  Future<void> _send() async {
    final text = _draft.text;
    if (text.trim().isEmpty || widget.session.sendingPrompt) {
      return;
    }
    setState(() => _sendError = null);
    final result = await widget.session.sendPrompt(text);
    if (!mounted) {
      return;
    }
    if (result.ok) {
      // Only clear what was sent: anything typed while it was in flight stays.
      if (_draft.text == text) {
        _draft.clear();
      }
      WidgetsBinding.instance.addPostFrameCallback((_) => _jumpToBottom());
      return;
    }
    setState(() => _sendError = result.error);
  }

  void _toggleThinking(String id) {
    setState(() {
      if (!_expandedThinking.remove(id)) {
        _expandedThinking.add(id);
      }
    });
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
    final harness = (snapshot?.harness.isNotEmpty ?? false)
        ? snapshot!.harness
        : session.activeHarness;

    return Container(
      key: terminalConversationViewKey,
      color: palette.canvasFor(brightness),
      child: Column(
        children: [
          _ConversationTopBar(
            harness: harness,
            model: snapshot?.model ?? '',
            working: status?.state == AgentState.working,
            palette: palette,
            brightness: brightness,
          ),
          if (blocked && status != null)
            _BlockedBanner(
              status: status,
              palette: palette,
              brightness: brightness,
              onOpenTerminal: widget.onOpenTerminal,
            ),
          Expanded(child: _buildMessages(snapshot)),
          _Composer(
            controller: _draft,
            focusNode: _composerFocus,
            session: session,
            harness: harness,
            blocked: blocked,
            sending: session.sendingPrompt,
            error: _sendError,
            palette: palette,
            brightness: brightness,
            onSend: _send,
            onOpenTerminal: widget.onOpenTerminal,
            onOpenTabs: widget.onOpenTabs,
          ),
        ],
      ),
    );
  }

  Widget _buildMessages(ConversationSnapshot? snapshot) {
    final session = widget.session;
    final muted = widget.palette.mutedForegroundFor(widget.brightness);
    final messages = session.conversationMessages;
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
      child: ListView.builder(
        controller: _scroll,
        padding: const EdgeInsets.fromLTRB(12, 12, 12, 16),
        itemCount: messages.length,
        itemBuilder: (context, index) {
          final message = messages[index];
          return Padding(
            padding: EdgeInsets.only(top: index == 0 ? 0 : 14),
            child: message.isUser
                ? _UserBubble(
                    message: message,
                    palette: widget.palette,
                    brightness: widget.brightness,
                    codeFontFamily: widget.codeFontFamily,
                    onCopy: () => _copy(message.text),
                  )
                : _AssistantMessage(
                    message: message,
                    expanded: _expandedThinking.contains(message.id),
                    onToggleThinking: () => _toggleThinking(message.id),
                    palette: widget.palette,
                    brightness: widget.brightness,
                    codeFontFamily: widget.codeFontFamily,
                    onCopy: () => _copy(message.text),
                  ),
          );
        },
      ),
    );
  }
}

/// The compact row above the messages: the read-only `harness · model` pill
/// and a quiet working indicator.
class _ConversationTopBar extends StatelessWidget {
  const _ConversationTopBar({
    required this.harness,
    required this.model,
    required this.working,
    required this.palette,
    required this.brightness,
  });

  final String harness;
  final String model;
  final bool working;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final label = model.isEmpty ? harness : '$harness · $model';
    final workingColor = agentStatusColor(
      AgentState.working,
      palette,
      brightness,
    )!;
    return Container(
      height: 34,
      padding: const EdgeInsets.symmetric(horizontal: 12),
      decoration: BoxDecoration(
        border: Border(
          bottom: BorderSide(color: palette.hairlineFor(brightness)),
        ),
      ),
      child: Row(
        children: [
          Flexible(
            child: Tooltip(
              message: label,
              child: Container(
                key: conversationModelPillKey,
                padding: const EdgeInsets.symmetric(horizontal: 8, vertical: 3),
                decoration: BoxDecoration(
                  color: accent.withValues(alpha: 0.12),
                  borderRadius: BorderRadius.circular(999),
                  border: Border.all(color: accent.withValues(alpha: 0.3)),
                ),
                child: Row(
                  mainAxisSize: MainAxisSize.min,
                  children: [
                    Icon(Icons.smart_toy_outlined, size: 13, color: accent),
                    const SizedBox(width: 5),
                    Flexible(
                      child: Text(
                        label,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(
                          color: accent,
                          fontSize: 11.5,
                          fontWeight: FontWeight.w600,
                          height: 1.1,
                        ),
                      ),
                    ),
                  ],
                ),
              ),
            ),
          ),
          if (working) ...[
            const SizedBox(width: 10),
            Row(
              key: conversationWorkingKey,
              mainAxisSize: MainAxisSize.min,
              children: [
                AgentStatusDot(color: workingColor, size: 7),
                const SizedBox(width: 5),
                Text(
                  'Working…',
                  style: TextStyle(color: muted, fontSize: 11.5, height: 1.1),
                ),
              ],
            ),
          ],
        ],
      ),
    );
  }
}

/// The sticky warm banner shown while the agent waits on the terminal, with a
/// one-tap jump back to it.
class _BlockedBanner extends StatelessWidget {
  const _BlockedBanner({
    required this.status,
    required this.palette,
    required this.brightness,
    required this.onOpenTerminal,
  });

  final AgentStatus status;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onOpenTerminal;

  @override
  Widget build(BuildContext context) {
    final coral = agentStatusColor(AgentState.blocked, palette, brightness)!;
    final foreground = palette.foregroundFor(brightness);
    return Container(
      key: conversationBlockedBannerKey,
      padding: const EdgeInsets.fromLTRB(12, 8, 8, 8),
      decoration: BoxDecoration(
        color: coral.withValues(alpha: 0.16),
        border: Border(bottom: BorderSide(color: coral.withValues(alpha: 0.5))),
      ),
      child: Row(
        children: [
          Icon(Icons.front_hand_rounded, size: 18, color: coral),
          const SizedBox(width: 10),
          Expanded(
            child: Text(
              agentStatusLabel(status),
              maxLines: 2,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: foreground,
                fontSize: 13.5,
                fontWeight: FontWeight.w600,
                height: 1.25,
              ),
            ),
          ),
          const SizedBox(width: 8),
          FilledButton(
            key: conversationOpenTerminalKey,
            onPressed: onOpenTerminal,
            style: FilledButton.styleFrom(
              backgroundColor: coral,
              foregroundColor: palette.canvasFor(brightness),
              minimumSize: const Size(0, 34),
              padding: const EdgeInsets.symmetric(horizontal: 12),
              tapTargetSize: MaterialTapTargetSize.shrinkWrap,
              textStyle: Theme.of(context).textTheme.labelLarge?.copyWith(
                fontSize: 13,
                fontWeight: FontWeight.w700,
              ),
            ),
            child: const Text('Open Terminal'),
          ),
        ],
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
  });

  final ConversationMessage message;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onCopy;
  final String? codeFontFamily;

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
              child: ConversationProse(
                text: message.text,
                palette: palette,
                brightness: brightness,
                codeFontFamily: codeFontFamily,
              ),
            ),
          ),
        ),
      ),
    );
  }
}

/// An assistant reply: full-width prose with an optional collapsed thinking
/// disclosure above it.
class _AssistantMessage extends StatelessWidget {
  const _AssistantMessage({
    required this.message,
    required this.expanded,
    required this.onToggleThinking,
    required this.palette,
    required this.brightness,
    required this.onCopy,
    this.codeFontFamily,
  });

  final ConversationMessage message;
  final bool expanded;
  final VoidCallback onToggleThinking;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onCopy;
  final String? codeFontFamily;

  @override
  Widget build(BuildContext context) {
    final muted = palette.mutedForegroundFor(brightness);
    final thinking = message.thinking;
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
                  AnimatedRotation(
                    turns: expanded ? 0.25 : 0,
                    duration: const Duration(milliseconds: 160),
                    child: Icon(
                      Icons.chevron_right_rounded,
                      size: 18,
                      color: muted,
                    ),
                  ),
                  const SizedBox(width: 2),
                  Text(
                    'Thought',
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
          AnimatedSize(
            duration: const Duration(milliseconds: 180),
            curve: Curves.easeOut,
            alignment: Alignment.topCenter,
            child: expanded
                ? Container(
                    key: conversationThinkingBodyKey(message.id),
                    margin: const EdgeInsets.only(left: 8, top: 2, bottom: 6),
                    padding: const EdgeInsets.only(left: 10),
                    decoration: BoxDecoration(
                      border: Border(
                        left: BorderSide(
                          color: palette.borderFor(brightness),
                          width: 2,
                        ),
                      ),
                    ),
                    child: Text(
                      thinking,
                      style: TextStyle(
                        color: muted,
                        fontSize: 13,
                        height: 1.4,
                        fontStyle: FontStyle.italic,
                      ),
                    ),
                  )
                : const SizedBox(width: double.infinity),
          ),
          const SizedBox(height: 2),
        ],
        GestureDetector(
          key: conversationMessageKey(message.id),
          onLongPress: onCopy,
          child: ConversationProse(
            text: message.text,
            palette: palette,
            brightness: brightness,
            codeFontFamily: codeFontFamily,
          ),
        ),
      ],
    );
  }
}

/// Message text with light code styling: ``` fenced blocks become scrollable
/// monospace panels and `inline` spans a tinted monospace run. Nothing else
/// of Markdown is interpreted, so prose reads exactly as the agent wrote it.
class ConversationProse extends StatelessWidget {
  const ConversationProse({
    required this.text,
    required this.palette,
    required this.brightness,
    this.codeFontFamily,
    super.key,
  });

  final String text;
  final AppPalette palette;
  final Brightness brightness;
  final String? codeFontFamily;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final codeBackground = palette.panelElevatedFor(brightness);
    final body = TextStyle(color: foreground, fontSize: 15, height: 1.45);
    final mono = TextStyle(
      fontFamily: codeFontFamily ?? 'monospace',
      fontFamilyFallback: const ['Menlo', 'Courier', 'monospace'],
      fontSize: 13,
    );
    final children = <Widget>[];
    for (final segment in splitConversationProse(text)) {
      if (segment.code) {
        children.add(
          Container(
            width: double.infinity,
            margin: const EdgeInsets.symmetric(vertical: 4),
            decoration: BoxDecoration(
              color: codeBackground,
              borderRadius: BorderRadius.circular(8),
              border: Border.all(color: palette.hairlineFor(brightness)),
            ),
            child: SingleChildScrollView(
              scrollDirection: Axis.horizontal,
              padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 8),
              child: Text(
                segment.text,
                style: mono.copyWith(color: foreground, height: 1.35),
              ),
            ),
          ),
        );
      } else if (segment.text.trim().isNotEmpty) {
        children.add(
          Text.rich(
            TextSpan(
              style: body,
              children: _inlineSpans(
                segment.text.trim(),
                mono.copyWith(
                  color: foreground,
                  backgroundColor: codeBackground,
                ),
              ),
            ),
          ),
        );
      }
    }
    if (children.isEmpty) {
      return const SizedBox.shrink();
    }
    if (children.length == 1) {
      return children.single;
    }
    return Column(
      crossAxisAlignment: CrossAxisAlignment.start,
      children: [
        for (var i = 0; i < children.length; i++) ...[
          if (i > 0) const SizedBox(height: 6),
          children[i],
        ],
      ],
    );
  }

  List<InlineSpan> _inlineSpans(String text, TextStyle codeStyle) {
    final spans = <InlineSpan>[];
    final parts = text.split('`');
    // An odd count of backticks leaves the last run unclosed: render it as
    // prose rather than swallowing it into a code span.
    final balanced = parts.length.isOdd;
    for (var i = 0; i < parts.length; i++) {
      final part = parts[i];
      final isCode = i.isOdd && (balanced || i < parts.length - 1);
      if (part.isEmpty) {
        continue;
      }
      if (isCode) {
        spans.add(TextSpan(text: '\u2009$part\u2009', style: codeStyle));
      } else if (i.isOdd) {
        spans.add(TextSpan(text: '`$part'));
      } else {
        spans.add(TextSpan(text: part));
      }
    }
    return spans;
  }
}

/// One run of a message: prose, or the body of a fenced code block.
@immutable
class ConversationProseSegment {
  const ConversationProseSegment(this.text, {this.code = false});

  final String text;
  final bool code;

  @override
  bool operator ==(Object other) =>
      other is ConversationProseSegment &&
      other.text == text &&
      other.code == code;

  @override
  int get hashCode => Object.hash(text, code);

  @override
  String toString() => 'ConversationProseSegment($text, code: $code)';
}

/// Splits [text] at ``` fences. A fence's language tag is dropped and an
/// unclosed fence runs to the end (an agent still streaming its reply).
List<ConversationProseSegment> splitConversationProse(String text) {
  final segments = <ConversationProseSegment>[];
  final lines = text.split('\n');
  final buffer = <String>[];
  var inCode = false;
  void flush() {
    if (buffer.isEmpty) {
      return;
    }
    segments.add(ConversationProseSegment(buffer.join('\n'), code: inCode));
    buffer.clear();
  }

  for (final line in lines) {
    if (line.trimLeft().startsWith('```')) {
      flush();
      inCode = !inCode;
      continue;
    }
    buffer.add(line);
  }
  flush();
  return segments;
}

/// The bottom input: a multi-line field and a send button, disabled while the
/// agent is blocked on the terminal. A refused send keeps the draft and shows
/// the reason with a shortcut to the terminal.
class _Composer extends StatelessWidget {
  const _Composer({
    required this.controller,
    required this.focusNode,
    required this.session,
    required this.harness,
    required this.blocked,
    required this.sending,
    required this.error,
    required this.palette,
    required this.brightness,
    required this.onSend,
    required this.onOpenTerminal,
    this.onOpenTabs,
  });

  final TextEditingController controller;
  final FocusNode focusNode;
  final TerminalSessionController session;
  final String harness;
  final bool blocked;
  final bool sending;
  final String? error;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onSend;
  final VoidCallback onOpenTerminal;
  final VoidCallback? onOpenTabs;

  @override
  Widget build(BuildContext context) {
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final error = this.error;
    final String? note =
        error ?? (blocked ? 'Waiting in terminal — tap Open Terminal' : null);
    final noteColor = error != null ? palette.dangerFor(brightness) : muted;
    return Material(
      color: palette.panelFor(brightness),
      child: Container(
        decoration: BoxDecoration(
          border: Border(
            top: BorderSide(color: palette.hairlineFor(brightness)),
          ),
        ),
        padding: const EdgeInsets.fromLTRB(8, 6, 4, 6),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            if (note != null)
              Padding(
                key: conversationComposerNoteKey,
                padding: const EdgeInsets.fromLTRB(4, 0, 4, 4),
                child: Row(
                  children: [
                    Icon(
                      error != null
                          ? Icons.error_outline_rounded
                          : Icons.info_outline_rounded,
                      size: 14,
                      color: noteColor,
                    ),
                    const SizedBox(width: 6),
                    Expanded(
                      child: Text(
                        note,
                        maxLines: 2,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(color: noteColor, fontSize: 12),
                      ),
                    ),
                    if (error != null)
                      TextButton(
                        onPressed: onOpenTerminal,
                        style: TextButton.styleFrom(
                          minimumSize: const Size(0, 28),
                          padding: const EdgeInsets.symmetric(horizontal: 8),
                          tapTargetSize: MaterialTapTargetSize.shrinkWrap,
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
            Row(
              crossAxisAlignment: CrossAxisAlignment.end,
              children: [
                if (onOpenTabs != null && session.hasTabs) ...[
                  // The `[N]` tab selector sits beside the field so switching
                  // tabs is a one-handed reach in Chat view too.
                  TerminalTabCountButton(
                    session: session,
                    palette: palette,
                    brightness: brightness,
                    onPressed: onOpenTabs!,
                    // The composer's own surface, so the alert dot's cutout
                    // ring matches what the badge sits on.
                    background: palette.panelFor(brightness),
                  ),
                  const SizedBox(width: 2),
                ],
                Expanded(
                  child: TextField(
                    key: conversationComposerFieldKey,
                    controller: controller,
                    focusNode: focusNode,
                    keyboardType: TextInputType.multiline,
                    textCapitalization: TextCapitalization.sentences,
                    minLines: 1,
                    maxLines: 5,
                    style: TextStyle(
                      color: palette.foregroundFor(brightness),
                      fontSize: 15,
                    ),
                    decoration: InputDecoration(
                      isDense: true,
                      hintText: harness.isEmpty
                          ? 'Message…'
                          : 'Message $harness…',
                      border: OutlineInputBorder(
                        borderRadius: BorderRadius.circular(18),
                      ),
                      contentPadding: const EdgeInsets.symmetric(
                        horizontal: 14,
                        vertical: 10,
                      ),
                    ),
                  ),
                ),
                const SizedBox(width: 2),
                ValueListenableBuilder<TextEditingValue>(
                  valueListenable: controller,
                  builder: (context, value, _) {
                    final enabled =
                        !blocked && !sending && value.text.trim().isNotEmpty;
                    return IconButton(
                      key: conversationSendKey,
                      tooltip: 'Send',
                      onPressed: enabled ? onSend : null,
                      color: accent,
                      icon: const Icon(Icons.arrow_upward_rounded),
                      style: IconButton.styleFrom(
                        backgroundColor: enabled
                            ? accent.withValues(alpha: 0.18)
                            : null,
                      ),
                    );
                  },
                ),
              ],
            ),
          ],
        ),
      ),
    );
  }
}
