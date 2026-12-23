import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/ipad_mock/domain/ipad_mock_models.dart';

/// Crisp mock terminal surface with syntax-colored session output,
/// sleeping/offline node card, docked Blocked Approval Bar, optional Compose
/// input bar, and compact iPad bottom accessory bar.
class IpadTerminalCanvas extends StatefulWidget {
  const IpadTerminalCanvas({
    required this.controller,
    super.key,
  });

  final IpadWorkspaceMockController controller;

  @override
  State<IpadTerminalCanvas> createState() => _IpadTerminalCanvasState();
}

class _IpadTerminalCanvasState extends State<IpadTerminalCanvas> {
  final TextEditingController _composeController = TextEditingController();

  @override
  void dispose() {
    _composeController.dispose();
    super.dispose();
  }

  void _submitCompose() {
    final text = _composeController.text.trim();
    if (text.isEmpty) return;
    widget.controller.sendComposeMessage(text);
    _composeController.clear();
  }

  @override
  Widget build(BuildContext context) {
    final controller = widget.controller;
    final brightness = controller.brightness;
    final palette = controller.palette;
    final termTheme = palette.terminalThemeFor(brightness);
    final node = controller.selectedNode;
    final tab = controller.selectedTab;

    return ColoredBox(
      color: termTheme.background,
      child: Column(
        children: <Widget>[
          Expanded(
            child: !node.isOnline || tab == null
                ? _OfflineOrSleepingNodeCard(
                    node: node,
                    palette: palette,
                    brightness: brightness,
                    onWake: node.isSleeping
                        ? () => controller.wakeNode(node.id)
                        : null,
                  )
                : _TerminalOutputList(
                    tab: tab,
                    termTheme: termTheme,
                  ),
          ),

          // Docked Blocked Approval Bar
          if (node.isOnline &&
              tab != null &&
              tab.state == AgentState.blocked &&
              tab.blockedPrompt != null)
            _BlockedApprovalBar(
              tab: tab,
              palette: palette,
              brightness: brightness,
              compact:
                  controller.softKeyboardOpen && controller.composeBarOpen,
              onApprove: () => controller.approveBlockedTab(tab.id),
              onDeny: () => controller.denyBlockedTab(tab.id),
              onReply: () {
                if (!controller.composeBarOpen) {
                  controller.toggleComposeBar();
                } else {
                  controller.setSoftKeyboardOpen(true);
                }
              },
            ),

          // Optional Compose Input Bar
          if (node.isOnline && tab != null && controller.composeBarOpen)
            _ComposeBar(
              textController: _composeController,
              palette: palette,
              brightness: brightness,
              onSubmit: _submitCompose,
            ),

          // Compact iPad Bottom Accessory Bar (hidden on Desktop; replaced by
          // slim desktop shortcut footer so terminal gets full vertical height)
          if (controller.desktopMode)
            _DesktopTerminalStatusStrip(
              palette: palette,
              brightness: brightness,
            )
          else
            _TerminalAccessoryBar(
              palette: palette,
              brightness: brightness,
              softKeyboardOpen: controller.softKeyboardOpen,
              onToggleSoftKeyboard: controller.toggleSoftKeyboard,
              onQuickKey: (keyLabel) {
                if (node.isOnline && tab != null) {
                  controller.sendComposeMessage('[$keyLabel]');
                }
              },
            ),
        ],
      ),
    );
  }
}

class _TerminalOutputList extends StatelessWidget {
  const _TerminalOutputList({
    required this.tab,
    required this.termTheme,
  });

  final MockIpadTab tab;
  final AppTerminalTheme termTheme;

  @override
  Widget build(BuildContext context) {
    return ListView.builder(
      key: Key('terminal_output_${tab.id}'),
      padding: const EdgeInsets.fromLTRB(18, 16, 18, 20),
      itemCount: tab.lines.length,
      itemBuilder: (context, index) {
        final line = tab.lines[index];
        return Padding(
          padding: const EdgeInsets.only(bottom: 5),
          child: SelectableText(
            line.text,
            style: TextStyle(
              fontFamily: 'IoskeleyMonoTermNerdFontMono',
              fontSize: 13,
              height: 1.5,
              color: _lineColor(line.kind, termTheme),
              fontWeight: line.kind == MockTerminalLineKind.prompt
                  ? FontWeight.w600
                  : FontWeight.w400,
            ),
          ),
        );
      },
    );
  }

  Color _lineColor(MockTerminalLineKind kind, AppTerminalTheme theme) {
    return switch (kind) {
      MockTerminalLineKind.normal => theme.foreground,
      MockTerminalLineKind.prompt => theme.brightCyan,
      MockTerminalLineKind.command => theme.brightWhite,
      MockTerminalLineKind.added => theme.green,
      MockTerminalLineKind.removed => theme.red,
      MockTerminalLineKind.info => theme.blue,
      MockTerminalLineKind.warning => theme.yellow,
      MockTerminalLineKind.accent => theme.magenta,
    };
  }
}

class _OfflineOrSleepingNodeCard extends StatelessWidget {
  const _OfflineOrSleepingNodeCard({
    required this.node,
    required this.palette,
    required this.brightness,
    required this.onWake,
  });

  final MockIpadNode node;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onWake;

  @override
  Widget build(BuildContext context) {
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final isSleeping = node.isSleeping;

    return Center(
      child: ConstrainedBox(
        constraints: const BoxConstraints(maxWidth: 400),
        child: Container(
          key: Key('node_state_card_${node.id}'),
          margin: const EdgeInsets.all(24),
          padding: const EdgeInsets.all(24),
          decoration: BoxDecoration(
            color: panel,
            borderRadius: BorderRadius.circular(TunnRadius.tile),
            border: Border.all(color: hairline),
          ),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: <Widget>[
              TunnIconWell.icon(
                isSleeping
                    ? Icons.bedtime_outlined
                    : Icons.cloud_off_rounded,
                tint: isSleeping ? palette.warningFor(brightness) : muted,
                size: 44,
              ),
              const SizedBox(height: 14),
              Text(
                isSleeping
                    ? '${node.name} is sleeping'
                    : '${node.name} is offline',
                style: TextStyle(
                  color: fg,
                  fontSize: 16,
                  fontWeight: FontWeight.w700,
                ),
              ),
              const SizedBox(height: 6),
              Text(
                '${node.platform} · ${node.note}',
                textAlign: TextAlign.center,
                style: TextStyle(color: muted, fontSize: 13),
              ),
              if (onWake != null) ...<Widget>[
                const SizedBox(height: 18),
                FilledButton.icon(
                  key: Key('wake_node_button_${node.id}'),
                  onPressed: onWake,
                  style: FilledButton.styleFrom(
                    backgroundColor: accent,
                    foregroundColor: palette.onAccentFor(brightness),
                    padding: const EdgeInsets.symmetric(
                      horizontal: 18,
                      vertical: 11,
                    ),
                    shape: RoundedRectangleBorder(
                      borderRadius: BorderRadius.circular(TunnRadius.control),
                    ),
                  ),
                  icon: const Icon(Icons.bolt_rounded, size: 17),
                  label: const Text(
                    'Wake & Connect',
                    style: TextStyle(fontWeight: FontWeight.w600),
                  ),
                ),
              ],
            ],
          ),
        ),
      ),
    );
  }
}

class _BlockedApprovalBar extends StatelessWidget {
  const _BlockedApprovalBar({
    required this.tab,
    required this.palette,
    required this.brightness,
    required this.onApprove,
    required this.onDeny,
    required this.onReply,
    this.compact = false,
  });

  final MockIpadTab tab;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onApprove;
  final VoidCallback onDeny;
  final VoidCallback onReply;
  final bool compact;

  @override
  Widget build(BuildContext context) {
    final blockedColor = agentStatusColor(
      AgentState.blocked,
      palette,
      brightness,
    )!;
    final elevated = palette.panelElevatedFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);

    return Container(
      key: const Key('blocked_approval_bar'),
      margin: EdgeInsets.fromLTRB(16, 0, 16, compact ? 8 : 12),
      padding: EdgeInsets.symmetric(
        horizontal: 14,
        vertical: compact ? 8 : 14,
      ),
      decoration: BoxDecoration(
        color: elevated,
        borderRadius: BorderRadius.circular(TunnRadius.control),
        border: Border.all(color: blockedColor.withValues(alpha: 0.6)),
      ),
      child: LayoutBuilder(
        builder: (context, constraints) {
          final stackVertically = constraints.maxWidth < 560;
          final promptSection = Row(
            children: <Widget>[
              AgentStatusDot(color: blockedColor, size: 9),
              const SizedBox(width: 10),
              Expanded(
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  mainAxisSize: MainAxisSize.min,
                  children: <Widget>[
                    Text(
                      'APPROVAL REQUIRED',
                      style: TextStyle(
                        color: blockedColor,
                        fontSize: 10.5,
                        fontWeight: FontWeight.w700,
                        letterSpacing: 1.0,
                      ),
                    ),
                    const SizedBox(height: 2),
                    Text(
                      tab.blockedPrompt!,
                      style: TextStyle(
                        color: fg,
                        fontSize: 13.5,
                        fontWeight: FontWeight.w600,
                      ),
                    ),
                  ],
                ),
              ),
            ],
          );

          final actions = Wrap(
            spacing: 8,
            runSpacing: 8,
            children: <Widget>[
              FilledButton.icon(
                key: const Key('approve_blocked_button'),
                onPressed: onApprove,
                style: FilledButton.styleFrom(
                  backgroundColor: palette.success,
                  foregroundColor: Colors.black,
                  padding: const EdgeInsets.symmetric(
                    horizontal: 14,
                    vertical: 9,
                  ),
                  minimumSize: Size.zero,
                  tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  shape: RoundedRectangleBorder(
                    borderRadius: BorderRadius.circular(TunnRadius.well),
                  ),
                ),
                icon: const Icon(Icons.check_rounded, size: 15),
                label: const Text(
                  'Approve',
                  style: TextStyle(fontSize: 12.5, fontWeight: FontWeight.w700),
                ),
              ),
              OutlinedButton(
                key: const Key('deny_blocked_button'),
                onPressed: onDeny,
                style: OutlinedButton.styleFrom(
                  foregroundColor: fg,
                  side: BorderSide(color: palette.borderFor(brightness)),
                  padding: const EdgeInsets.symmetric(
                    horizontal: 12,
                    vertical: 9,
                  ),
                  minimumSize: Size.zero,
                  tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  shape: RoundedRectangleBorder(
                    borderRadius: BorderRadius.circular(TunnRadius.well),
                  ),
                ),
                child: const Text(
                  'Deny',
                  style: TextStyle(fontSize: 12.5, fontWeight: FontWeight.w600),
                ),
              ),
              if (!compact)
                TextButton(
                  key: const Key('reply_blocked_button'),
                  onPressed: onReply,
                  style: TextButton.styleFrom(
                    foregroundColor: muted,
                    padding: const EdgeInsets.symmetric(
                      horizontal: 10,
                      vertical: 9,
                    ),
                    minimumSize: Size.zero,
                    tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  ),
                  child: const Text(
                    'Send reply…',
                    style: TextStyle(fontSize: 12.5, fontWeight: FontWeight.w600),
                  ),
                ),
            ],
          );

          if (stackVertically) {
            return Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              mainAxisSize: MainAxisSize.min,
              children: <Widget>[
                promptSection,
                const SizedBox(height: 12),
                actions,
              ],
            );
          }

          return Row(
            children: <Widget>[
              Expanded(child: promptSection),
              const SizedBox(width: 14),
              actions,
            ],
          );
        },
      ),
    );
  }
}

class _ComposeBar extends StatelessWidget {
  const _ComposeBar({
    required this.textController,
    required this.palette,
    required this.brightness,
    required this.onSubmit,
  });

  final TextEditingController textController;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onSubmit;

  @override
  Widget build(BuildContext context) {
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);

    return Container(
      key: const Key('terminal_compose_bar'),
      padding: const EdgeInsets.fromLTRB(14, 8, 14, 8),
      decoration: BoxDecoration(
        color: panel,
        border: Border(top: BorderSide(color: hairline)),
      ),
      child: Row(
        children: <Widget>[
          Expanded(
            child: TextField(
              key: const Key('terminal_compose_input'),
              controller: textController,
              onSubmitted: (_) => onSubmit(),
              style: TextStyle(
                color: fg,
                fontSize: 13,
                fontFamily: 'IoskeleyMonoTermNerdFontMono',
              ),
              decoration: InputDecoration(
                isDense: true,
                hintText: 'Send command or reply to active session…',
                hintStyle: TextStyle(color: muted, fontSize: 12.5),
                contentPadding: const EdgeInsets.symmetric(
                  horizontal: 12,
                  vertical: 9,
                ),
                filled: true,
                fillColor: palette.canvasFor(brightness),
                border: OutlineInputBorder(
                  borderRadius: BorderRadius.circular(TunnRadius.well),
                  borderSide: BorderSide(color: hairline),
                ),
                enabledBorder: OutlineInputBorder(
                  borderRadius: BorderRadius.circular(TunnRadius.well),
                  borderSide: BorderSide(color: hairline),
                ),
                focusedBorder: OutlineInputBorder(
                  borderRadius: BorderRadius.circular(TunnRadius.well),
                  borderSide: BorderSide(color: accent),
                ),
              ),
            ),
          ),
          const SizedBox(width: 8),
          FilledButton(
            key: const Key('terminal_compose_send'),
            onPressed: onSubmit,
            style: FilledButton.styleFrom(
              backgroundColor: accent,
              foregroundColor: palette.onAccentFor(brightness),
              padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 10),
              minimumSize: Size.zero,
              shape: RoundedRectangleBorder(
                borderRadius: BorderRadius.circular(TunnRadius.well),
              ),
            ),
            child: const Text(
              'Send',
              style: TextStyle(fontSize: 12.5, fontWeight: FontWeight.w700),
            ),
          ),
        ],
      ),
    );
  }
}

class _TerminalAccessoryBar extends StatelessWidget {
  const _TerminalAccessoryBar({
    required this.palette,
    required this.brightness,
    required this.softKeyboardOpen,
    required this.onToggleSoftKeyboard,
    required this.onQuickKey,
  });

  static const List<String> _keys = <String>[
    'ESC',
    'TAB',
    'CTRL',
    '↑',
    '↓',
    '←',
    '→',
  ];

  final AppPalette palette;
  final Brightness brightness;
  final bool softKeyboardOpen;
  final VoidCallback onToggleSoftKeyboard;
  final ValueChanged<String> onQuickKey;

  @override
  Widget build(BuildContext context) {
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final keyBg = palette.keyBackgroundFor(brightness);
    final keyEdge = palette.keyEdgeFor(brightness);
    final fg = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final subtle = palette.subtleForegroundFor(brightness);

    return Container(
      height: 40,
      padding: const EdgeInsets.symmetric(horizontal: 12),
      decoration: BoxDecoration(
        color: panel,
        border: Border(top: BorderSide(color: hairline)),
      ),
      child: LayoutBuilder(
        builder: (context, constraints) {
          final showHints = !softKeyboardOpen && constraints.maxWidth >= 660;
          return Row(
            children: <Widget>[
              Expanded(
                child: SingleChildScrollView(
                  scrollDirection: Axis.horizontal,
                  child: Row(
                    children: <Widget>[
                      for (final label in _keys) ...<Widget>[
                        InkWell(
                          borderRadius: BorderRadius.circular(6),
                          onTap: () => onQuickKey(label),
                          child: Container(
                            padding: const EdgeInsets.symmetric(
                              horizontal: 9,
                              vertical: 4,
                            ),
                            decoration: BoxDecoration(
                              color: keyBg,
                              borderRadius: BorderRadius.circular(6),
                              border: Border.all(color: keyEdge),
                            ),
                            child: Text(
                              label,
                              style: TextStyle(
                                color: fg,
                                fontSize: 11,
                                fontWeight: FontWeight.w600,
                                fontFamily: 'IoskeleyMonoTermNerdFontMono',
                              ),
                            ),
                          ),
                        ),
                        const SizedBox(width: 6),
                      ],
                    ],
                  ),
                ),
              ),
              if (showHints) ...<Widget>[
                const SizedBox(width: 12),
                Text(
                  '⌘K Switch   ⌘\\ Sidebar   ⌘B Files',
                  style: TextStyle(
                    color: subtle,
                    fontSize: 11,
                    fontWeight: FontWeight.w500,
                    fontFamilyFallback: const [
                      'IoskeleyMonoTermNerdFontMono',
                    ],
                  ),
                ),
              ],
              const SizedBox(width: 8),
              Tooltip(
                message: softKeyboardOpen
                    ? 'Hide Soft Keyboard'
                    : 'Show Soft Keyboard (Touch Mock)',
                child: InkWell(
                  key: const Key('accessory_soft_keyboard_toggle'),
                  borderRadius: BorderRadius.circular(6),
                  onTap: onToggleSoftKeyboard,
                  child: Container(
                    padding: const EdgeInsets.symmetric(
                      horizontal: 8,
                      vertical: 4,
                    ),
                    decoration: BoxDecoration(
                      color: softKeyboardOpen
                          ? palette.accentFor(brightness).withValues(
                              alpha: 0.14,
                            )
                          : keyBg,
                      borderRadius: BorderRadius.circular(6),
                      border: Border.all(
                        color: softKeyboardOpen
                            ? palette.accentFor(brightness).withValues(
                                alpha: 0.4,
                              )
                            : keyEdge,
                      ),
                    ),
                    child: Icon(
                      softKeyboardOpen
                          ? Icons.keyboard_hide_rounded
                          : Icons.keyboard_alt_outlined,
                      size: 15,
                      color: softKeyboardOpen
                          ? palette.accentFor(brightness)
                          : muted,
                    ),
                  ),
                ),
              ),
            ],
          );
        },
      ),
    );
  }
}


class _DesktopTerminalStatusStrip extends StatelessWidget {
  const _DesktopTerminalStatusStrip({
    required this.palette,
    required this.brightness,
  });

  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final panel = palette.panelFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final subtle = palette.subtleForegroundFor(brightness);

    return Container(
      key: const Key('desktop_terminal_status_strip'),
      height: 26,
      padding: const EdgeInsets.symmetric(horizontal: 14),
      decoration: BoxDecoration(
        color: panel,
        border: Border(top: BorderSide(color: hairline)),
      ),
      child: Row(
        children: <Widget>[
          Expanded(
            child: Text(
              'Desktop · libtunn + ~/.ssh/id_ed25519',
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: subtle,
                fontSize: 10.5,
                fontFamily: 'IoskeleyMonoTermNerdFontMono',
              ),
            ),
          ),
          const SizedBox(width: 12),
          Flexible(
            child: Text(
              '⌘K Switch   ⌘\\ Sidebar   ⌘B Files   ⌘T New Tab',
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              textAlign: TextAlign.right,
              style: TextStyle(
                color: subtle,
                fontSize: 10.5,
                fontWeight: FontWeight.w500,
                fontFamilyFallback: const ['IoskeleyMonoTermNerdFontMono'],
              ),
            ),
          ),
        ],
      ),
    );
  }
}
