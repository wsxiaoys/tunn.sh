import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/terminal/domain/share_to_agent_model.dart';

/// Root key for the Share-to-Agent bottom sheet body.
const shareToAgentSheetKey = Key('shareToAgentSheet');

/// Close button in the Share-to-Agent header.
const shareToAgentCloseKey = Key('shareToAgentClose');

/// Node selector chip for [nodeName].
Key shareToAgentNodeKey(String nodeName) => Key('shareToAgentNode:$nodeName');

/// Empty-state banner shown when no nodes are online.
const shareToAgentNoOnlineNodesKey = Key('shareToAgentNoOnlineNodes');

/// Empty-state banner shown when the selected node reports zero coding agents.
const shareToAgentNoAgentsKey = Key('shareToAgentNoAgents');

/// Attachment preview card for [attachmentId].
Key shareToAgentAttachmentKey(String attachmentId) =>
    Key('shareToAgentAttachment:$attachmentId');

/// Image markup/annotate action button on an image attachment.
Key shareToAgentAttachmentAnnotateKey(String attachmentId) =>
    Key('shareToAgentAttachmentAnnotate:$attachmentId');

/// Remove (`×`) button on an attachment card.
Key shareToAgentAttachmentRemoveKey(String attachmentId) =>
    Key('shareToAgentAttachmentRemove:$attachmentId');

/// Caption displaying the remote upload directory for shared attachments.
const shareToAgentUploadHintKey = Key('shareToAgentUploadHint');

/// Coding-agent harness chip for [harness]. Shell (`''`) is never rendered.
Key shareToAgentHarnessKey(String harness) => Key('shareToAgentHarness:$harness');

/// Tappable display area of the compact directory pill.
const shareToAgentDirectoryPillKey = Key('shareToAgentDirectoryPill');

/// Inline directory text field shown when editing the working directory.
const shareToAgentDirectoryFieldKey = Key('shareToAgentDirectoryField');

/// Recent-folder suggestion chip for [path].
Key shareToAgentRecentDirKey(String path) => Key('shareToAgentRecentDir:$path');

/// Multiline initial prompt field.
const shareToAgentPromptFieldKey = Key('shareToAgentPromptField');

/// Inline progress banner shown while simulating/performing attachment upload.
const shareToAgentUploadingBannerKey = Key('shareToAgentUploadingBanner');

/// Inline error banner shown above the submit button when submission fails.
const shareToAgentErrorBannerKey = Key('shareToAgentErrorBanner');

/// Primary submit button in the Share-to-Agent sheet.
const shareToAgentSubmitKey = Key('shareToAgentSubmit');

/// Optional callback invoked when the user taps Markup on an image attachment.
/// Returning an updated attachment replaces the card; returning `null` leaves
/// it unchanged.
typedef ShareToAgentAnnotateCallback =
    Future<ShareToAgentAttachment?> Function(ShareToAgentAttachment attachment);

/// Progress updater passed to [ShareToAgentExecuteSubmitCallback].
typedef ShareToAgentProgressCallback =
    void Function(double? fraction, String? statusText);

/// Executes the real upload + new-tab submission inside the sheet.
///
/// Returns `null` on success, or a user-facing error message to keep the sheet
/// open with an inline error banner for retry.
typedef ShareToAgentExecuteSubmitCallback =
    Future<String?> Function(
      ShareToAgentSubmission submission,
      ShareToAgentProgressCallback onProgress,
    );
