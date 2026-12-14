part of 'terminal_dev_preview_overlay.dart';

/// Draft state for an active inline comment anchored to a selected UI copy /
/// element inside [TerminalDevPreviewOverlay].
class TerminalDevPreviewInlineDraft {
  const TerminalDevPreviewInlineDraft({
    required this.selectedText,
    required this.selector,
    this.initialText = '',
    this.targetKind = TerminalDevPreviewCommentTargetKind.text,
    this.editingCommentId,
  });

  final String selectedText;
  final String selector;
  final String initialText;
  final TerminalDevPreviewCommentTargetKind targetKind;
  final String? editingCommentId;

  TerminalInlineCommentDraft toInlineDraft() {
    return TerminalInlineCommentDraft(
      kind: switch (targetKind) {
        TerminalDevPreviewCommentTargetKind.text =>
          TerminalInlineCommentKind.text,
        TerminalDevPreviewCommentTargetKind.element =>
          TerminalInlineCommentKind.element,
        TerminalDevPreviewCommentTargetKind.screenshot =>
          TerminalInlineCommentKind.screenshot,
      },
      targetLabel: selectedText,
      anchor: selector,
      initialText: initialText,
      editingCommentId: editingCommentId,
    );
  }
}
