import 'dart:math' as math;
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';

/// Thumb-reachable floating pill that opens the inline comment composer without
/// consuming bottom bar height.
class TerminalInlineCommentPill extends StatelessWidget {
  const TerminalInlineCommentPill({
    required this.palette,
    required this.brightness,
    required this.onPressed,
    this.buttonKey,
    this.label = 'Comment',
    this.tooltip = 'Add inline comment for agent',
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onPressed;
  final Key? buttonKey;
  final String label;
  final String tooltip;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final surface = palette.panelElevatedFor(brightness);
    final accent = palette.accentFor(brightness);
    final foreground = palette.foregroundFor(brightness);

    return Tooltip(
      message: tooltip,
      child: DecoratedBox(
        decoration: BoxDecoration(
          borderRadius: BorderRadius.circular(22),
          boxShadow: [
            BoxShadow(
              color: Colors.black.withValues(alpha: dark ? 0.45 : 0.16),
              blurRadius: 16,
              offset: const Offset(0, 6),
            ),
          ],
        ),
        child: Material(
          color: surface,
          borderRadius: BorderRadius.circular(22),
          child: InkWell(
            key: buttonKey,
            onTap: onPressed,
            borderRadius: BorderRadius.circular(22),
            child: Container(
              padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 9),
              decoration: BoxDecoration(
                borderRadius: BorderRadius.circular(22),
                border: Border.all(color: accent.withValues(alpha: 0.55)),
              ),
              child: Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  Icon(Icons.add_comment_outlined, size: 16, color: accent),
                  const SizedBox(width: 6),
                  Text(
                    label,
                    style: TextStyle(
                      fontSize: 13,
                      fontWeight: FontWeight.w700,
                      color: foreground,
                    ),
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }
}

/// Accent floating pill shown once one or more inline comments are queued;
/// tapping opens [TerminalInlineCommentsReviewTray] to inspect, edit, prune,
/// and send all items.
class TerminalInlineCommentsTrayTrigger extends StatelessWidget {
  const TerminalInlineCommentsTrayTrigger({
    required this.count,
    required this.palette,
    required this.brightness,
    required this.onPressed,
    this.buttonKey,
    super.key,
  });

  final int count;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onPressed;
  final Key? buttonKey;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final accent = palette.accentFor(brightness);
    final onAccent = palette.onAccentFor(brightness);
    final label = count == 1 ? '1 comment' : '$count comments';

    return Tooltip(
      message: 'Review queued comments and send to agent',
      child: DecoratedBox(
        decoration: BoxDecoration(
          borderRadius: BorderRadius.circular(22),
          boxShadow: [
            BoxShadow(
              color: accent.withValues(alpha: dark ? 0.38 : 0.28),
              blurRadius: 16,
              offset: const Offset(0, 6),
            ),
          ],
        ),
        child: Material(
          color: accent,
          borderRadius: BorderRadius.circular(22),
          child: InkWell(
            key: buttonKey,
            onTap: onPressed,
            borderRadius: BorderRadius.circular(22),
            child: Padding(
              padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 9),
              child: Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  Icon(
                    Icons.chat_bubble_outline_rounded,
                    size: 14,
                    color: onAccent,
                  ),
                  const SizedBox(width: 6),
                  Text(
                    label,
                    style: TextStyle(
                      fontSize: 12,
                      fontWeight: FontWeight.w700,
                      color: onAccent,
                    ),
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }
}

/// Sleek bottom tray for reviewing, editing, pruning, clearing, and sending all
/// queued inline comments to the terminal agent in one tap.
class TerminalInlineCommentsReviewTray extends StatelessWidget {
  const TerminalInlineCommentsReviewTray({
    required this.comments,
    required this.palette,
    required this.brightness,
    required this.sending,
    required this.onCollapse,
    required this.onRemoveComment,
    required this.onSendComments,
    this.onEditComment,
    this.onClearAll,
    this.summaryController,
    this.summaryHintText = 'Add an optional summary...',
    this.summaryFieldKey,
    this.trayKey,
    this.sendButtonKey,
    this.clearAllKey,
    this.removeKeyFor,
    this.editKeyFor,
    super.key,
  });

  final List<TerminalInlineComment> comments;
  final AppPalette palette;
  final Brightness brightness;
  final bool sending;
  final VoidCallback onCollapse;
  final ValueChanged<String> onRemoveComment;
  final VoidCallback onSendComments;
  final ValueChanged<TerminalInlineComment>? onEditComment;
  final VoidCallback? onClearAll;
  final TextEditingController? summaryController;
  final String summaryHintText;
  final Key? summaryFieldKey;
  final Key? trayKey;
  final Key? sendButtonKey;
  final Key? clearAllKey;
  final Key Function(String id)? removeKeyFor;
  final Key Function(String id)? editKeyFor;

  String _kindBadgeLabel(TerminalInlineComment item) {
    return switch (item.kind) {
      TerminalInlineCommentKind.text => 'Text',
      TerminalInlineCommentKind.element => 'Element',
      TerminalInlineCommentKind.screenshot => 'Shot',
      TerminalInlineCommentKind.line =>
        item.lineNumber != null ? 'L${item.lineNumber}' : 'Line',
      TerminalInlineCommentKind.hunk => 'Hunk',
      TerminalInlineCommentKind.quote => 'Quote',
    };
  }

  String _targetDisplay(TerminalInlineComment item) {
    return switch (item.kind) {
      TerminalInlineCommentKind.text ||
      TerminalInlineCommentKind.quote => '"${item.targetLabel}"',
      TerminalInlineCommentKind.element ||
      TerminalInlineCommentKind.screenshot ||
      TerminalInlineCommentKind.line ||
      TerminalInlineCommentKind.hunk => item.targetLabel,
    };
  }

  String _subtitleFor(TerminalInlineComment item) {
    if (item.kind == TerminalInlineCommentKind.line) {
      final snippet = item.snippet?.replaceAll(RegExp(r'\s+'), ' ').trim();
      if (snippet != null && snippet.isNotEmpty) {
        return snippet;
      }
    }
    return item.anchor;
  }

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final surface = palette.panelElevatedFor(brightness);
    final itemBg = palette.canvasFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final border = palette.borderFor(brightness);
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final onAccent = palette.onAccentFor(brightness);
    final screenHeight = MediaQuery.sizeOf(context).height;
    final bottomInset = MediaQuery.viewInsetsOf(context).bottom;
    final availableHeight = math.max(0.0, screenHeight - bottomInset);
    final maxHeight = bottomInset > 0
        ? math.min(screenHeight * 0.52, availableHeight * 0.85)
        : screenHeight * 0.52;
    final headerTitle = comments.length == 1
        ? '1 inline comment'
        : '${comments.length} inline comments';
    final sendLabel = 'Send ${comments.length} to agent';

    return Padding(
      padding: EdgeInsets.only(bottom: bottomInset),
      child: ConstrainedBox(
        constraints: BoxConstraints(maxHeight: maxHeight),
        child: Container(
          key: trayKey,
          width: double.infinity,
          decoration: BoxDecoration(
            color: surface,
            borderRadius: const BorderRadius.vertical(top: Radius.circular(18)),
            border: Border(
              top: BorderSide(color: accent.withValues(alpha: 0.45)),
            ),
            boxShadow: [
              BoxShadow(
                color: Colors.black.withValues(alpha: dark ? 0.55 : 0.20),
                blurRadius: 24,
                offset: const Offset(0, -6),
              ),
            ],
          ),
          child: SafeArea(
            top: false,
            bottom: bottomInset == 0,
            child: Column(
              mainAxisSize: MainAxisSize.min,
              children: [
                Padding(
                  padding: const EdgeInsets.fromLTRB(16, 12, 10, 10),
                  child: Row(
                    children: [
                      Icon(Icons.forum_outlined, size: 16, color: accent),
                      const SizedBox(width: 8),
                      Expanded(
                        child: Text(
                          headerTitle,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(
                            fontSize: 13,
                            fontWeight: FontWeight.w700,
                            color: foreground,
                          ),
                        ),
                      ),
                      if (onClearAll != null) ...[
                        InkWell(
                          key: clearAllKey,
                          onTap: sending ? null : onClearAll,
                          borderRadius: BorderRadius.circular(8),
                          child: Padding(
                            padding: const EdgeInsets.symmetric(
                              horizontal: 8,
                              vertical: 5,
                            ),
                            child: Text(
                              'Clear',
                              style: TextStyle(
                                fontSize: 12,
                                fontWeight: FontWeight.w600,
                                color: sending
                                    ? muted.withValues(alpha: 0.45)
                                    : palette.dangerFor(brightness),
                              ),
                            ),
                          ),
                        ),
                        const SizedBox(width: 2),
                      ],
                      Tooltip(
                        message: 'Collapse comments',
                        child: InkResponse(
                          onTap: onCollapse,
                          radius: 18,
                          child: SizedBox(
                            width: 32,
                            height: 32,
                            child: Icon(
                              Icons.keyboard_arrow_down_rounded,
                              size: 20,
                              color: muted,
                            ),
                          ),
                        ),
                      ),
                    ],
                  ),
                ),
                Divider(height: 1, thickness: 1, color: hairline),
                Flexible(
                  child: ListView.separated(
                    shrinkWrap: true,
                    padding: const EdgeInsets.fromLTRB(14, 10, 14, 10),
                    itemCount: comments.length,
                    separatorBuilder: (_, _) => const SizedBox(height: 8),
                    itemBuilder: (context, index) {
                      final item = comments[index];
                      final kindLabel = _kindBadgeLabel(item);
                      final targetDisplay = _targetDisplay(item);
                      final subtitle = _subtitleFor(item);
                      final canEdit = onEditComment != null && !sending;

                      final cardContent = Column(
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Row(
                            children: [
                              Container(
                                padding: const EdgeInsets.symmetric(
                                  horizontal: 6,
                                  vertical: 2,
                                ),
                                decoration: BoxDecoration(
                                  color: accent,
                                  borderRadius: BorderRadius.circular(7),
                                ),
                                child: Text(
                                  '#${index + 1}',
                                  style: TextStyle(
                                    fontFamily: kMonospaceFontFamily,
                                    fontSize: 10,
                                    fontWeight: FontWeight.w800,
                                    color: onAccent,
                                  ),
                                ),
                              ),
                              const SizedBox(width: 6),
                              Container(
                                padding: const EdgeInsets.symmetric(
                                  horizontal: 6,
                                  vertical: 2,
                                ),
                                decoration: BoxDecoration(
                                  color: accent.withValues(
                                    alpha: dark ? 0.18 : 0.12,
                                  ),
                                  borderRadius: BorderRadius.circular(6),
                                  border: Border.all(
                                    color: accent.withValues(alpha: 0.4),
                                  ),
                                ),
                                child: Text(
                                  kindLabel,
                                  style: TextStyle(
                                    fontFamily: kMonospaceFontFamily,
                                    fontSize: 9,
                                    fontWeight: FontWeight.w700,
                                    color: accent,
                                  ),
                                ),
                              ),
                              const SizedBox(width: 6),
                              Expanded(
                                child: Text(
                                  targetDisplay,
                                  maxLines: 1,
                                  overflow: TextOverflow.ellipsis,
                                  style: TextStyle(
                                    fontFamily: kMonospaceFontFamily,
                                    fontSize: 11,
                                    fontWeight: FontWeight.w700,
                                    color: foreground,
                                  ),
                                ),
                              ),
                              if (onEditComment != null)
                                Tooltip(
                                  message: 'Edit comment',
                                  child: InkResponse(
                                    key: editKeyFor?.call(item.id),
                                    onTap: canEdit
                                        ? () => onEditComment!(item)
                                        : null,
                                    radius: 16,
                                    child: SizedBox(
                                      width: 26,
                                      height: 26,
                                      child: Icon(
                                        Icons.edit_outlined,
                                        size: 14,
                                        color: muted,
                                      ),
                                    ),
                                  ),
                                ),
                              Tooltip(
                                message: 'Remove comment',
                                child: InkResponse(
                                  key: removeKeyFor?.call(item.id),
                                  onTap: sending
                                      ? null
                                      : () => onRemoveComment(item.id),
                                  radius: 16,
                                  child: SizedBox(
                                    width: 26,
                                    height: 26,
                                    child: Icon(
                                      Icons.close_rounded,
                                      size: 16,
                                      color: muted,
                                    ),
                                  ),
                                ),
                              ),
                            ],
                          ),
                          const SizedBox(height: 5),
                          if (item.kind == TerminalInlineCommentKind.screenshot)
                            Row(
                              crossAxisAlignment: CrossAxisAlignment.start,
                              children: [
                                _ScreenshotThumbnail(
                                  bytes: item.screenshotBytes,
                                  palette: palette,
                                  brightness: brightness,
                                ),
                                const SizedBox(width: 9),
                                Expanded(
                                  child: Column(
                                    crossAxisAlignment:
                                        CrossAxisAlignment.start,
                                    children: [
                                      if (subtitle.isNotEmpty) ...[
                                        Text(
                                          subtitle,
                                          maxLines: 1,
                                          overflow: TextOverflow.ellipsis,
                                          style: TextStyle(
                                            fontFamily: kMonospaceFontFamily,
                                            fontSize: 10,
                                            color: muted,
                                          ),
                                        ),
                                        const SizedBox(height: 3),
                                      ],
                                      Text(
                                        item.comment,
                                        style: TextStyle(
                                          fontSize: 12,
                                          color: foreground,
                                          height: 1.32,
                                        ),
                                      ),
                                    ],
                                  ),
                                ),
                              ],
                            )
                          else ...[
                            if (subtitle.isNotEmpty) ...[
                              Text(
                                subtitle,
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: TextStyle(
                                  fontFamily: kMonospaceFontFamily,
                                  fontSize: 10,
                                  color: muted,
                                ),
                              ),
                              const SizedBox(height: 4),
                            ],
                            Text(
                              item.comment,
                              style: TextStyle(
                                fontSize: 12,
                                color: foreground,
                                height: 1.32,
                              ),
                            ),
                          ],
                        ],
                      );

                      return Material(
                        color: itemBg,
                        borderRadius: BorderRadius.circular(12),
                        child: InkWell(
                          onTap: canEdit ? () => onEditComment!(item) : null,
                          borderRadius: BorderRadius.circular(12),
                          child: Container(
                            padding: const EdgeInsets.all(10),
                            decoration: BoxDecoration(
                              borderRadius: BorderRadius.circular(12),
                              border: Border.all(color: border),
                            ),
                            child: cardContent,
                          ),
                        ),
                      );
                    },
                  ),
                ),
                if (summaryController != null)
                  Padding(
                    padding: const EdgeInsets.fromLTRB(14, 2, 14, 6),
                    child: ValueListenableBuilder<TextEditingValue>(
                      valueListenable: summaryController!,
                      builder: (context, value, _) {
                        return TextField(
                          key: summaryFieldKey,
                          controller: summaryController,
                          enabled: !sending,
                          textInputAction: TextInputAction.done,
                          minLines: 1,
                          maxLines: 3,
                          style: TextStyle(
                            fontSize: 12,
                            color: foreground,
                            height: 1.32,
                          ),
                          decoration: InputDecoration(
                            hintText: summaryHintText,
                            hintStyle: TextStyle(fontSize: 12, color: muted),
                            filled: true,
                            fillColor: itemBg,
                            isDense: true,
                            contentPadding: const EdgeInsets.symmetric(
                              horizontal: 10,
                              vertical: 9,
                            ),
                            suffixIcon: value.text.isEmpty
                                ? null
                                : IconButton(
                                    tooltip: 'Clear summary',
                                    onPressed: sending
                                        ? null
                                        : summaryController!.clear,
                                    visualDensity: VisualDensity.compact,
                                    padding: EdgeInsets.zero,
                                    constraints: const BoxConstraints(
                                      minWidth: 28,
                                      minHeight: 28,
                                    ),
                                    icon: Icon(
                                      Icons.close_rounded,
                                      size: 15,
                                      color: muted,
                                    ),
                                  ),
                            suffixIconConstraints: const BoxConstraints(
                              minWidth: 28,
                              minHeight: 28,
                            ),
                            enabledBorder: OutlineInputBorder(
                              borderRadius: BorderRadius.circular(10),
                              borderSide: BorderSide(color: border),
                            ),
                            focusedBorder: OutlineInputBorder(
                              borderRadius: BorderRadius.circular(10),
                              borderSide: BorderSide(color: accent, width: 1.3),
                            ),
                          ),
                        );
                      },
                    ),
                  ),
                Padding(
                  padding: const EdgeInsets.fromLTRB(14, 4, 14, 12),
                  child: SizedBox(
                    width: double.infinity,
                    child: Material(
                      color: sending ? accent.withValues(alpha: 0.55) : accent,
                      borderRadius: BorderRadius.circular(12),
                      child: InkWell(
                        key: sendButtonKey,
                        onTap: sending ? null : onSendComments,
                        borderRadius: BorderRadius.circular(12),
                        child: Padding(
                          padding: const EdgeInsets.symmetric(
                            horizontal: 14,
                            vertical: 11,
                          ),
                          child: Row(
                            mainAxisAlignment: MainAxisAlignment.center,
                            children: [
                              Icon(
                                Icons.send_rounded,
                                size: 15,
                                color: onAccent,
                              ),
                              const SizedBox(width: 8),
                              Text(
                                sendLabel,
                                style: TextStyle(
                                  fontSize: 13,
                                  fontWeight: FontWeight.w700,
                                  color: onAccent,
                                ),
                              ),
                            ],
                          ),
                        ),
                      ),
                    ),
                  ),
                ),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

class _ScreenshotThumbnail extends StatelessWidget {
  const _ScreenshotThumbnail({
    required this.bytes,
    required this.palette,
    required this.brightness,
  });

  final Uint8List? bytes;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final border = palette.borderFor(brightness);
    final bg = dark ? const Color(0xFF0E1420) : const Color(0xFFEDF1F8);
    const markupRed = Color(0xFFFF5A5F);

    if (bytes != null) {
      return ClipRRect(
        borderRadius: BorderRadius.circular(7),
        child: Container(
          width: 52,
          height: 38,
          decoration: BoxDecoration(border: Border.all(color: border)),
          child: Image.memory(bytes!, fit: BoxFit.cover),
        ),
      );
    }

    return Container(
      width: 52,
      height: 38,
      decoration: BoxDecoration(
        color: bg,
        borderRadius: BorderRadius.circular(7),
        border: Border.all(color: markupRed.withValues(alpha: 0.55)),
      ),
      child: Stack(
        children: [
          Positioned(
            left: 6,
            top: 6,
            right: 16,
            child: Container(
              height: 4,
              decoration: BoxDecoration(
                color: border,
                borderRadius: BorderRadius.circular(2),
              ),
            ),
          ),
          Positioned(
            left: 6,
            bottom: 6,
            right: 6,
            height: 12,
            child: Container(
              decoration: BoxDecoration(
                color: border.withValues(alpha: 0.55),
                borderRadius: BorderRadius.circular(3),
              ),
            ),
          ),
          Positioned(
            right: 6,
            top: 5,
            child: Container(
              width: 14,
              height: 14,
              decoration: BoxDecoration(
                shape: BoxShape.circle,
                border: Border.all(color: markupRed, width: 1.6),
              ),
            ),
          ),
          const Positioned(
            left: 16,
            top: 11,
            child: Icon(Icons.north_east_rounded, size: 14, color: markupRed),
          ),
        ],
      ),
    );
  }
}

/// Google Docs / Figma-style floating inline comment composer anchored over the
/// bottom of Dev Preview, File Viewer, or Git Diff Viewer.
class TerminalInlineCommentPopover extends StatelessWidget {
  const TerminalInlineCommentPopover({
    required this.draft,
    required this.controller,
    required this.palette,
    required this.brightness,
    required this.sending,
    required this.onCancel,
    required this.onSaveComment,
    required this.onSendToAgent,
    this.popoverKey,
    this.inputKey,
    this.submitKey,
    this.sendButtonKey,
    super.key,
  });

  final TerminalInlineCommentDraft draft;
  final TextEditingController controller;
  final AppPalette palette;
  final Brightness brightness;
  final bool sending;
  final VoidCallback onCancel;
  final VoidCallback onSaveComment;
  final VoidCallback onSendToAgent;
  final Key? popoverKey;
  final Key? inputKey;
  final Key? submitKey;
  final Key? sendButtonKey;

  IconData _iconFor(TerminalInlineCommentKind kind) {
    return switch (kind) {
      TerminalInlineCommentKind.element => Icons.ads_click_rounded,
      TerminalInlineCommentKind.line => Icons.format_list_numbered_rounded,
      TerminalInlineCommentKind.hunk => Icons.difference_rounded,
      TerminalInlineCommentKind.quote => Icons.format_quote_rounded,
      TerminalInlineCommentKind.text ||
      TerminalInlineCommentKind.screenshot => Icons.add_comment_rounded,
    };
  }

  String _targetLabel() {
    return switch (draft.kind) {
      TerminalInlineCommentKind.text ||
      TerminalInlineCommentKind.quote => '"${draft.targetLabel}"',
      TerminalInlineCommentKind.element ||
      TerminalInlineCommentKind.screenshot ||
      TerminalInlineCommentKind.line ||
      TerminalInlineCommentKind.hunk => draft.targetLabel,
    };
  }

  String _subtitle() {
    if (draft.kind == TerminalInlineCommentKind.line) {
      final snippet = draft.snippet?.replaceAll(RegExp(r'\s+'), ' ').trim();
      if (snippet != null && snippet.isNotEmpty) {
        return snippet;
      }
    }
    return draft.anchor;
  }

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final surface = palette.panelElevatedFor(brightness);
    final inputBg = palette.canvasFor(brightness);
    final border = palette.borderFor(brightness);
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final onAccent = palette.onAccentFor(brightness);
    final targetLabel = _targetLabel();
    final subtitle = _subtitle();
    final saveLabel = draft.isEditing ? 'Save' : 'Add comment';

    return SingleChildScrollView(
      child: Container(
        key: popoverKey,
        width: double.infinity,
        padding: const EdgeInsets.all(14),
        decoration: BoxDecoration(
          color: surface,
          borderRadius: BorderRadius.circular(16),
          border: Border.all(color: accent.withValues(alpha: 0.45)),
          boxShadow: [
            BoxShadow(
              color: Colors.black.withValues(alpha: dark ? 0.55 : 0.18),
              blurRadius: 24,
              offset: const Offset(0, 10),
            ),
          ],
        ),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Row(
              children: [
                Icon(_iconFor(draft.kind), size: 16, color: accent),
                const SizedBox(width: 8),
                Flexible(
                  child: Container(
                    padding: const EdgeInsets.symmetric(
                      horizontal: 8,
                      vertical: 3,
                    ),
                    decoration: BoxDecoration(
                      color: accent.withValues(alpha: dark ? 0.22 : 0.14),
                      borderRadius: BorderRadius.circular(7),
                      border: Border.all(color: accent.withValues(alpha: 0.45)),
                    ),
                    child: Text(
                      targetLabel,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: TextStyle(
                        fontFamily: kMonospaceFontFamily,
                        fontSize: 11,
                        fontWeight: FontWeight.w700,
                        color: foreground,
                      ),
                    ),
                  ),
                ),
              ],
            ),
            if (subtitle.isNotEmpty) ...[
              const SizedBox(height: 6),
              Text(
                subtitle,
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                style: TextStyle(
                  fontFamily: kMonospaceFontFamily,
                  fontSize: 10,
                  color: muted,
                ),
              ),
            ],
            const SizedBox(height: 10),
            TextField(
              key: inputKey,
              controller: controller,
              minLines: 2,
              maxLines: 3,
              style: TextStyle(fontSize: 13, color: foreground, height: 1.35),
              decoration: InputDecoration(
                hintText: 'Add inline comment for agent...',
                hintStyle: TextStyle(fontSize: 13, color: muted),
                filled: true,
                fillColor: inputBg,
                isDense: true,
                contentPadding: const EdgeInsets.symmetric(
                  horizontal: 11,
                  vertical: 10,
                ),
                enabledBorder: OutlineInputBorder(
                  borderRadius: BorderRadius.circular(10),
                  borderSide: BorderSide(color: border),
                ),
                focusedBorder: OutlineInputBorder(
                  borderRadius: BorderRadius.circular(10),
                  borderSide: BorderSide(color: accent, width: 1.4),
                ),
              ),
            ),
            const SizedBox(height: 10),
            SizedBox(
              width: double.infinity,
              child: Wrap(
                alignment: WrapAlignment.end,
                crossAxisAlignment: WrapCrossAlignment.center,
                spacing: 8,
                runSpacing: 8,
                children: [
                  InkWell(
                    onTap: onCancel,
                    borderRadius: BorderRadius.circular(8),
                    child: Padding(
                      padding: const EdgeInsets.symmetric(
                        horizontal: 10,
                        vertical: 8,
                      ),
                      child: Text(
                        'Cancel',
                        style: TextStyle(
                          fontSize: 12,
                          fontWeight: FontWeight.w600,
                          color: muted,
                        ),
                      ),
                    ),
                  ),
                  InkWell(
                    key: submitKey,
                    onTap: sending ? null : onSaveComment,
                    borderRadius: BorderRadius.circular(10),
                    child: Container(
                      padding: const EdgeInsets.symmetric(
                        horizontal: 11,
                        vertical: 8,
                      ),
                      decoration: BoxDecoration(
                        borderRadius: BorderRadius.circular(10),
                        border: Border.all(
                          color: sending
                              ? border.withValues(alpha: 0.45)
                              : border,
                        ),
                      ),
                      child: Text(
                        saveLabel,
                        style: TextStyle(
                          fontSize: 12,
                          fontWeight: FontWeight.w600,
                          color: sending
                              ? foreground.withValues(alpha: 0.45)
                              : foreground,
                        ),
                      ),
                    ),
                  ),
                  InkWell(
                    key: sendButtonKey,
                    onTap: sending ? null : onSendToAgent,
                    borderRadius: BorderRadius.circular(10),
                    child: Container(
                      padding: const EdgeInsets.symmetric(
                        horizontal: 12,
                        vertical: 8,
                      ),
                      decoration: BoxDecoration(
                        color: sending
                            ? accent.withValues(alpha: 0.55)
                            : accent,
                        borderRadius: BorderRadius.circular(10),
                      ),
                      child: Text(
                        'Send to agent',
                        style: TextStyle(
                          fontSize: 12,
                          fontWeight: FontWeight.w700,
                          color: onAccent,
                        ),
                      ),
                    ),
                  ),
                ],
              ),
            ),
          ],
        ),
      ),
    );
  }
}

/// Key bundle for [buildTerminalInlineCommentsOverlayLayers] so each host
/// surface preserves its own stable widget test keys.
class TerminalInlineCommentsOverlayKeys {
  const TerminalInlineCommentsOverlayKeys({
    this.trayTriggerKey,
    this.trayKey,
    this.summaryFieldKey,
    this.traySendButtonKey,
    this.clearAllKey,
    this.removeKeyFor,
    this.editKeyFor,
    this.popoverKey,
    this.inputKey,
    this.submitKey,
    this.popoverSendButtonKey,
  });

  final Key? trayTriggerKey;
  final Key? trayKey;
  final Key? summaryFieldKey;
  final Key? traySendButtonKey;
  final Key? clearAllKey;
  final Key Function(String id)? removeKeyFor;
  final Key Function(String id)? editKeyFor;
  final Key? popoverKey;
  final Key? inputKey;
  final Key? submitKey;
  final Key? popoverSendButtonKey;
}

/// Builds the floating inline-comment overlay layers (optional tray trigger
/// pill, review tray with scrim, and active draft popover with scrim) to be
/// spread directly into a host [Stack] so hit-testing pass-through matches
/// direct stack children.
List<Widget> buildTerminalInlineCommentsOverlayLayers({
  required BuildContext context,
  required List<TerminalInlineComment> comments,
  required TerminalInlineCommentDraft? activeDraft,
  required bool showTray,
  required bool sending,
  required AppPalette palette,
  required Brightness brightness,
  required TextEditingController commentController,
  required TextEditingController summaryController,
  required VoidCallback onCloseTray,
  required ValueChanged<String> onRemoveComment,
  required ValueChanged<TerminalInlineComment> onEditComment,
  required VoidCallback onClearAll,
  required VoidCallback onSendComments,
  required VoidCallback onCancelDraft,
  required VoidCallback onSaveComment,
  required VoidCallback onSendDraftToAgent,
  required TerminalInlineCommentsOverlayKeys keys,
  bool showTrayTrigger = false,
  VoidCallback? onOpenTray,
  bool wrapPopoverInSafeArea = false,
}) {
  final dark = brightness == Brightness.dark;
  return <Widget>[
    if (showTrayTrigger &&
        comments.isNotEmpty &&
        activeDraft == null &&
        !showTray)
      Positioned(
        right: 14,
        bottom: 16,
        child: TerminalInlineCommentsTrayTrigger(
          count: comments.length,
          palette: palette,
          brightness: brightness,
          onPressed: onOpenTray,
          buttonKey: keys.trayTriggerKey,
        ),
      ),
    if (showTray) ...[
      Positioned.fill(
        child: GestureDetector(
          behavior: HitTestBehavior.opaque,
          onTap: onCloseTray,
          child: ColoredBox(
            color: Colors.black.withValues(alpha: dark ? 0.36 : 0.16),
          ),
        ),
      ),
      Align(
        alignment: Alignment.bottomCenter,
        child: TerminalInlineCommentsReviewTray(
          comments: comments,
          palette: palette,
          brightness: brightness,
          sending: sending,
          onCollapse: onCloseTray,
          onRemoveComment: onRemoveComment,
          onEditComment: onEditComment,
          onClearAll: onClearAll,
          onSendComments: onSendComments,
          summaryController: summaryController,
          summaryFieldKey: keys.summaryFieldKey,
          trayKey: keys.trayKey,
          sendButtonKey: keys.traySendButtonKey,
          clearAllKey: keys.clearAllKey,
          removeKeyFor: keys.removeKeyFor,
          editKeyFor: keys.editKeyFor,
        ),
      ),
    ],
    if (activeDraft != null) ...[
      Positioned.fill(
        child: GestureDetector(
          behavior: HitTestBehavior.opaque,
          onTap: onCancelDraft,
          child: ColoredBox(
            color: Colors.black.withValues(alpha: dark ? 0.34 : 0.14),
          ),
        ),
      ),
      Align(
        alignment: Alignment.bottomCenter,
        child: _maybeWrapSafeArea(
          enabled: wrapPopoverInSafeArea,
          child: Padding(
            padding: EdgeInsets.fromLTRB(
              14,
              12,
              14,
              16 + MediaQuery.viewInsetsOf(context).bottom,
            ),
            child: TerminalInlineCommentPopover(
              draft: activeDraft,
              controller: commentController,
              palette: palette,
              brightness: brightness,
              sending: sending,
              onCancel: onCancelDraft,
              onSaveComment: onSaveComment,
              onSendToAgent: onSendDraftToAgent,
              popoverKey: keys.popoverKey,
              inputKey: keys.inputKey,
              submitKey: keys.submitKey,
              sendButtonKey: keys.popoverSendButtonKey,
            ),
          ),
        ),
      ),
    ],
  ];
}

Widget _maybeWrapSafeArea({required bool enabled, required Widget child}) {
  if (!enabled) return child;
  return SafeArea(top: false, child: child);
}
