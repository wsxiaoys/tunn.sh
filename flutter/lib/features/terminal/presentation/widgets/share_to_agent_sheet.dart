import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/share_to_agent_model.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_upload_sheet.dart'
    show formatUploadSize;

/// Root key for the Share-to-Agent bottom sheet body.
const shareToAgentSheetKey = Key('shareToAgentSheet');

/// Close button in the Share-to-Agent header.
const shareToAgentCloseKey = Key('shareToAgentClose');

/// Node selector chip for [nodeName].
Key shareToAgentNodeKey(String nodeName) => Key('shareToAgentNode:$nodeName');

/// Empty-state banner shown when no nodes are online.
const shareToAgentNoOnlineNodesKey = Key('shareToAgentNoOnlineNodes');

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

/// Opens the Share-to-Agent configurator in a modal bottom sheet matching the
/// app's terminal sheet chrome. Resolves with the confirmed
/// [ShareToAgentSubmission], or `null` if dismissed.
Future<ShareToAgentSubmission?> showShareToAgentSheet({
  required BuildContext context,
  required AppPalette palette,
  required Brightness brightness,
  required ShareToAgentPayload payload,
  required List<ShareToAgentNodeOption> nodes,
  String? initialHarness,
  ShareToAgentAnnotateCallback? onAnnotateAttachment,
  ShareToAgentExecuteSubmitCallback? onExecuteSubmit,
  Duration simulateUploadDuration = Duration.zero,
  DateTime Function() clock = DateTime.now,
}) {
  return showModalBottomSheet<ShareToAgentSubmission>(
    context: context,
    useSafeArea: true,
    isScrollControlled: true,
    showDragHandle: true,
    backgroundColor: palette.panelFor(brightness),
    shape: const RoundedRectangleBorder(
      borderRadius: BorderRadius.vertical(top: Radius.circular(18)),
    ),
    builder: (sheetContext) {
      final viewInsets = MediaQuery.viewInsetsOf(sheetContext);
      return Padding(
        padding: EdgeInsets.only(bottom: viewInsets.bottom),
        child: ShareToAgentSheet(
          palette: palette,
          brightness: brightness,
          payload: payload,
          nodes: nodes,
          initialHarness: initialHarness,
          onAnnotateAttachment: onAnnotateAttachment,
          onExecuteSubmit: onExecuteSubmit,
          simulateUploadDuration: simulateUploadDuration,
          clock: clock,
          onClose: () => Navigator.of(sheetContext).maybePop(),
          onSubmit: (submission) => Navigator.of(sheetContext).pop(submission),
        ),
      );
    },
  );
}

/// Interactive sheet for routing OS-shared attachments, text, or URLs into a
/// **new** coding-agent tab on a chosen online room node.
class ShareToAgentSheet extends StatefulWidget {
  const ShareToAgentSheet({
    required this.palette,
    required this.brightness,
    required this.payload,
    required this.nodes,
    required this.onSubmit,
    this.onClose,
    this.initialHarness,
    this.onAnnotateAttachment,
    this.onExecuteSubmit,
    this.simulateUploadDuration = Duration.zero,
    this.clock = DateTime.now,
    super.key,
  });

  final AppPalette palette;
  final Brightness brightness;
  final ShareToAgentPayload payload;
  final List<ShareToAgentNodeOption> nodes;
  final ValueChanged<ShareToAgentSubmission> onSubmit;
  final VoidCallback? onClose;
  final String? initialHarness;
  final ShareToAgentAnnotateCallback? onAnnotateAttachment;
  final ShareToAgentExecuteSubmitCallback? onExecuteSubmit;
  final Duration simulateUploadDuration;
  final DateTime Function() clock;

  @override
  State<ShareToAgentSheet> createState() => _ShareToAgentSheetState();
}

class _ShareToAgentSheetState extends State<ShareToAgentSheet> {
  ShareToAgentNodeOption? _selectedNode;
  String _selectedHarness = '';
  late List<ShareToAgentAttachment> _attachments;
  late final TextEditingController _promptController;
  final TextEditingController _dirController = TextEditingController();
  final FocusNode _dirFocusNode = FocusNode();
  bool _editingDir = false;
  bool _annotating = false;
  bool _uploading = false;
  double? _uploadFraction;
  String? _uploadStatusText;
  String? _submitError;

  @override
  void initState() {
    super.initState();
    _attachments = List<ShareToAgentAttachment>.of(widget.payload.attachments);
    _promptController = TextEditingController(
      text: widget.payload.initialPromptText,
    )..addListener(_onPromptChanged);
    _dirFocusNode.addListener(_onDirFocusChanged);

    _selectedNode = selectDefaultShareNode(widget.nodes);
    _selectedHarness = _resolveHarnessForNode(
      _selectedNode,
      preferred: widget.initialHarness,
    );
  }

  @override
  void didUpdateWidget(covariant ShareToAgentSheet oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.nodes != widget.nodes) {
      _reconcileNodes(widget.nodes);
    }
  }

  void _reconcileNodes(List<ShareToAgentNodeOption> nodes) {
    final previousNode = _selectedNode;
    ShareToAgentNodeOption? matched;
    if (previousNode != null) {
      for (final candidate in nodes) {
        if (candidate.name == previousNode.name && candidate.isOnline) {
          matched = candidate;
          break;
        }
      }
    }
    final nextNode = matched ?? selectDefaultShareNode(nodes);
    final nextHarness = _resolveHarnessForNode(
      nextNode,
      preferred: _selectedHarness.isNotEmpty
          ? _selectedHarness
          : widget.initialHarness,
    );

    if (nextNode == null || !nextNode.supportsCwd) {
      if (_editingDir) {
        _dirFocusNode.unfocus();
        _editingDir = false;
      }
      _dirController.text = '';
    } else if (previousNode != null && nextNode.name != previousNode.name) {
      if (_editingDir) {
        _dirFocusNode.unfocus();
        _editingDir = false;
      }
      final expandedPrevDir = expandTildePath(
        _dirController.text,
        previousNode.home,
      );
      final dirValidForNewNode =
          expandedPrevDir.isNotEmpty &&
          nextNode.recentDirs.contains(expandedPrevDir);
      _dirController.text = dirValidForNewNode
          ? (nextNode.home != null
                ? tildePath(expandedPrevDir, nextNode.home!)
                : expandedPrevDir)
          : '';
    }

    _selectedNode = nextNode;
    _selectedHarness = nextHarness;
  }

  @override
  void dispose() {
    _promptController
      ..removeListener(_onPromptChanged)
      ..dispose();
    _dirFocusNode
      ..removeListener(_onDirFocusChanged)
      ..dispose();
    _dirController.dispose();
    super.dispose();
  }

  void _onPromptChanged() {
    if (mounted) {
      setState(() {});
    }
  }

  void _onDirFocusChanged() {
    if (!_dirFocusNode.hasFocus && _editingDir && mounted) {
      setState(() => _editingDir = false);
    }
  }

  String _resolveHarnessForNode(
    ShareToAgentNodeOption? node, {
    String? preferred,
  }) {
    if (node == null) {
      return '';
    }
    final available = node.codingAgentHarnesses;
    if (available.isEmpty) {
      return '';
    }
    final candidate = preferred?.trim().toLowerCase() ?? '';
    if (candidate.isNotEmpty && available.contains(candidate)) {
      return candidate;
    }
    return available.first;
  }

  void _selectNode(ShareToAgentNodeOption node) {
    if (!node.isOnline || _uploading || node.name == _selectedNode?.name) {
      return;
    }
    final previousNode = _selectedNode;
    final nextHarness = _resolveHarnessForNode(
      node,
      preferred: _selectedHarness,
    );
    final expandedPrevDir = previousNode != null
        ? expandTildePath(_dirController.text, previousNode.home)
        : '';
    final dirValidForNewNode =
        expandedPrevDir.isNotEmpty &&
        node.supportsCwd &&
        node.recentDirs.contains(expandedPrevDir);

    if (_editingDir) {
      _dirFocusNode.unfocus();
      _editingDir = false;
    }

    setState(() {
      _selectedNode = node;
      _selectedHarness = nextHarness;
      _submitError = null;
      if (!node.supportsCwd || !dirValidForNewNode) {
        _dirController.text = '';
      } else {
        _dirController.text = node.home != null
            ? tildePath(expandedPrevDir, node.home!)
            : expandedPrevDir;
      }
    });
  }

  void _startEditingDir() {
    if (_uploading) {
      return;
    }
    setState(() => _editingDir = true);
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (mounted && _editingDir) {
        _dirFocusNode.requestFocus();
      }
    });
  }

  void _selectRecentDir(String dir) {
    if (_uploading) {
      return;
    }
    final node = _selectedNode;
    if (_editingDir) {
      _dirFocusNode.unfocus();
    }
    setState(() {
      _editingDir = false;
      _dirController.text = node?.home != null
          ? tildePath(normalizeFolderPath(dir), node!.home!)
          : dir;
    });
  }

  Future<void> _annotateAttachment(ShareToAgentAttachment attachment) async {
    if (_uploading || _annotating || !attachment.isImage) {
      return;
    }
    if (widget.onAnnotateAttachment != null) {
      setState(() => _annotating = true);
      try {
        final updated = await widget.onAnnotateAttachment!(attachment);
        if (!mounted || _uploading || updated == null) {
          return;
        }
        setState(() {
          final index = _attachments.indexWhere((a) => a.id == attachment.id);
          if (index != -1) {
            _attachments[index] = updated;
          }
        });
      } finally {
        if (mounted) {
          setState(() => _annotating = false);
        }
      }
      return;
    }
    setState(() {
      final index = _attachments.indexWhere((a) => a.id == attachment.id);
      if (index != -1) {
        _attachments[index] = _attachments[index].copyWith(
          markupApplied: !_attachments[index].markupApplied,
        );
      }
    });
  }

  void _removeAttachment(String id) {
    if (_uploading || _annotating) {
      return;
    }
    setState(() {
      _attachments.removeWhere((a) => a.id == id);
    });
  }

  bool get _hasContent =>
      _attachments.isNotEmpty || _promptController.text.trim().isNotEmpty;

  bool get _canSubmit =>
      !_uploading &&
      !_annotating &&
      _selectedNode != null &&
      _selectedNode!.isOnline &&
      _selectedHarness.isNotEmpty &&
      _hasContent;

  Future<void> _handleSubmit() async {
    final node = _selectedNode;
    if (!_canSubmit || node == null) {
      return;
    }

    String? cwd;
    if (node.supportsCwd) {
      final expanded = expandTildePath(_dirController.text, node.home);
      if (expanded.isNotEmpty) {
        cwd = expanded;
      }
    }

    final submission = ShareToAgentSubmission(
      nodeName: node.name,
      harness: _selectedHarness,
      cwd: cwd,
      prompt: _promptController.text.trim(),
      attachments: List<ShareToAgentAttachment>.unmodifiable(_attachments),
    );

    final executeSubmit = widget.onExecuteSubmit;
    if (executeSubmit != null) {
      setState(() {
        _uploading = true;
        _uploadFraction = null;
        _uploadStatusText = null;
        _submitError = null;
      });
      String? errorMessage;
      try {
        errorMessage = await executeSubmit(submission, (fraction, statusText) {
          if (!mounted || !_uploading) {
            return;
          }
          setState(() {
            _uploadFraction = fraction?.clamp(0.0, 1.0);
            _uploadStatusText = statusText;
          });
        });
      } catch (error) {
        errorMessage = error.toString();
      }
      if (!mounted) {
        return;
      }
      if (errorMessage != null && errorMessage.trim().isNotEmpty) {
        setState(() {
          _uploading = false;
          _uploadFraction = null;
          _uploadStatusText = null;
          _submitError = errorMessage!.trim();
        });
        return;
      }
      setState(() {
        _uploading = false;
        _uploadFraction = null;
        _uploadStatusText = null;
      });
      widget.onSubmit(submission);
      return;
    }

    if (_attachments.isNotEmpty &&
        widget.simulateUploadDuration > Duration.zero) {
      setState(() => _uploading = true);
      await Future<void>.delayed(widget.simulateUploadDuration);
      if (!mounted) {
        return;
      }
      setState(() => _uploading = false);
    }

    widget.onSubmit(submission);
  }

  void _handleClose() {
    if (_uploading) {
      return;
    }
    if (widget.onClose != null) {
      widget.onClose!();
    } else {
      Navigator.of(context).maybePop();
    }
  }

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final canvas = palette.canvasFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final panelElevated = palette.panelElevatedFor(brightness);
    final accent = palette.accentFor(brightness);

    final node = _selectedNode;
    final harnesses = node?.codingAgentHarnesses ?? const <String>[];
    final selectedLabel = shareToAgentHarnessLabel(_selectedHarness);
    final now = widget.clock();
    final uploadDirDisplay =
        node?.uploadDestinationDisplay(now) ??
        const ShareToAgentNodeOption(
          name: '',
          isOnline: false,
        ).uploadDestinationDisplay(now);

    final recentDirs = node?.recentDirs ?? const <String>[];
    final recentLabels = disambiguatedFolderLabels(
      recentDirs,
      home: node?.home,
    );
    final currentExpandedDir = (node != null && node.supportsCwd)
        ? expandTildePath(_dirController.text, node.home)
        : '';
    final rawDirText = _dirController.text.trim();
    final hasDirText = rawDirText.isNotEmpty;
    final dirDisplayText = !hasDirText
        ? 'Default folder'
        : (node?.home != null && rawDirText.startsWith('/')
              ? tildePath(normalizeFolderPath(rawDirText), node!.home!)
              : rawDirText);

    final danger = palette.dangerFor(brightness);

    return PopScope(
      canPop: !_uploading,
      child: Column(
        key: shareToAgentSheetKey,
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
        Padding(
          padding: const EdgeInsets.fromLTRB(20, 0, 8, 6),
          child: Row(
            children: [
              Expanded(
                child: Text(
                  'Share to new agent',
                  style: TextStyle(
                    color: foreground,
                    fontSize: 15,
                    fontWeight: FontWeight.w800,
                  ),
                ),
              ),
              IconButton(
                key: shareToAgentCloseKey,
                tooltip: 'Close',
                visualDensity: VisualDensity.compact,
                color: muted,
                icon: const Icon(Icons.close_rounded, size: 20),
                onPressed: _uploading ? null : _handleClose,
              ),
            ],
          ),
        ),
        Flexible(
          child: SingleChildScrollView(
            padding: const EdgeInsets.fromLTRB(16, 4, 16, 12),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                AnimatedOpacity(
                  opacity: _uploading ? 0.55 : 1.0,
                  duration: const Duration(milliseconds: 150),
                  child: Column(
                    mainAxisSize: MainAxisSize.min,
                    crossAxisAlignment: CrossAxisAlignment.stretch,
                    children: [
                      if (widget.nodes.isNotEmpty) ...[
                        _SectionLabel(label: 'Node', color: muted),
                        const SizedBox(height: 6),
                        SingleChildScrollView(
                          scrollDirection: Axis.horizontal,
                          child: Row(
                            children: [
                              for (var i = 0; i < widget.nodes.length; i += 1) ...[
                                if (i > 0) const SizedBox(width: 8),
                                _NodeChip(
                                  key: shareToAgentNodeKey(widget.nodes[i].name),
                                  node: widget.nodes[i],
                                  selected:
                                      node != null &&
                                      node.name == widget.nodes[i].name,
                                  palette: palette,
                                  brightness: brightness,
                                  onTap: widget.nodes[i].isOnline && !_uploading
                                      ? () => _selectNode(widget.nodes[i])
                                      : null,
                                ),
                              ],
                            ],
                          ),
                        ),
                      ],
                      if (node == null) ...[
                        if (widget.nodes.isNotEmpty) const SizedBox(height: 10),
                        _NoOnlineNodesBanner(
                          foreground: foreground,
                          muted: muted,
                          hairline: hairline,
                          panelElevated: panelElevated,
                        ),
                      ],
                      if (_attachments.isNotEmpty) ...[
                        const SizedBox(height: 12),
                        SingleChildScrollView(
                          scrollDirection: Axis.horizontal,
                          child: Row(
                            children: [
                              for (var i = 0; i < _attachments.length; i += 1) ...[
                                if (i > 0) const SizedBox(width: 8),
                                _AttachmentCard(
                                  key: shareToAgentAttachmentKey(
                                    _attachments[i].id,
                                  ),
                                  attachment: _attachments[i],
                                  foreground: foreground,
                                  muted: muted,
                                  hairline: hairline,
                                  panelElevated: panelElevated,
                                  accent: accent,
                                  disabled: _uploading || _annotating,
                                  onAnnotate: _attachments[i].isImage
                                      ? () =>
                                            _annotateAttachment(_attachments[i])
                                      : null,
                                  onRemove: () =>
                                      _removeAttachment(_attachments[i].id),
                                ),
                              ],
                            ],
                          ),
                        ),
                        const SizedBox(height: 6),
                        Row(
                          key: shareToAgentUploadHintKey,
                          children: [
                            Icon(Icons.upload_outlined, size: 13, color: muted),
                            const SizedBox(width: 5),
                            Expanded(
                              child: Text(
                                'Uploads to $uploadDirDisplay',
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: TextStyle(
                                  color: muted,
                                  fontSize: 11,
                                  fontFamily: kMonospaceFontFamily,
                                  fontFamilyFallback: kMonospaceFontFallback,
                                ),
                              ),
                            ),
                          ],
                        ),
                      ],
                      if (node != null && harnesses.isNotEmpty) ...[
                        const SizedBox(height: 12),
                        _SectionLabel(label: 'Agent', color: muted),
                        const SizedBox(height: 6),
                        SingleChildScrollView(
                          scrollDirection: Axis.horizontal,
                          child: Row(
                            children: [
                              for (var i = 0; i < harnesses.length; i += 1) ...[
                                if (i > 0) const SizedBox(width: 8),
                                _ShareChoiceChip(
                                  key: shareToAgentHarnessKey(harnesses[i]),
                                  leading: AgentHarnessIcon(
                                    harness: harnesses[i],
                                    size: 15,
                                    color: _selectedHarness == harnesses[i]
                                        ? foreground
                                        : muted,
                                  ),
                                  label: shareToAgentHarnessLabel(harnesses[i]),
                                  selected: _selectedHarness == harnesses[i],
                                  palette: palette,
                                  brightness: brightness,
                                  onTap: _uploading
                                      ? null
                                      : () => setState(
                                          () => _selectedHarness = harnesses[i],
                                        ),
                                ),
                              ],
                            ],
                          ),
                        ),
                      ],
                      if (node != null && node.supportsCwd) ...[
                        const SizedBox(height: 12),
                        _buildCompactDirectoryPill(
                          node: node,
                          foreground: foreground,
                          muted: muted,
                          hairline: hairline,
                          panelElevated: panelElevated,
                          hasDirText: hasDirText,
                          dirDisplayText: dirDisplayText,
                        ),
                        if (recentDirs.isNotEmpty) ...[
                          const SizedBox(height: 8),
                          SingleChildScrollView(
                            scrollDirection: Axis.horizontal,
                            child: Row(
                              children: [
                                for (
                                  var i = 0;
                                  i < recentDirs.length;
                                  i += 1
                                ) ...[
                                  if (i > 0) const SizedBox(width: 6),
                                  _ShareChoiceChip(
                                    key: shareToAgentRecentDirKey(
                                      recentDirs[i],
                                    ),
                                    label:
                                        recentLabels[recentDirs[i]] ??
                                        baseName(recentDirs[i]),
                                    selected:
                                        currentExpandedDir == recentDirs[i],
                                    compact: true,
                                    palette: palette,
                                    brightness: brightness,
                                    onTap: _uploading
                                        ? null
                                        : () => _selectRecentDir(recentDirs[i]),
                                  ),
                                ],
                              ],
                            ),
                          ),
                        ],
                      ],
                      const SizedBox(height: 12),
                      _buildPromptField(
                        selectedLabel: selectedLabel,
                        foreground: foreground,
                        muted: muted,
                        hairline: hairline,
                        panelElevated: panelElevated,
                      ),
                    ],
                  ),
                ),
                if (_uploading) ...[
                  const SizedBox(height: 12),
                  _UploadingBanner(
                    count: _attachments.length,
                    uploadDirDisplay: uploadDirDisplay,
                    selectedLabel: selectedLabel,
                    fraction: _uploadFraction,
                    statusText: _uploadStatusText,
                    foreground: foreground,
                    muted: muted,
                    hairline: hairline,
                    panelElevated: panelElevated,
                    accent: accent,
                  ),
                ],
              ],
            ),
          ),
        ),
        Divider(height: 1, color: hairline),
        SafeArea(
          top: false,
          child: Padding(
            padding: const EdgeInsets.fromLTRB(16, 10, 16, 10),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                if (!_uploading && _submitError != null) ...[
                  _SubmitErrorBanner(
                    message: _submitError!,
                    danger: danger,
                    foreground: foreground,
                  ),
                  const SizedBox(height: 8),
                ],
                if (!_uploading && node != null && !_hasContent) ...[
                  Padding(
                    padding: const EdgeInsets.only(bottom: 8),
                    child: Text(
                      'Add a prompt or attachment to start.',
                      textAlign: TextAlign.center,
                      style: TextStyle(color: muted, fontSize: 12),
                    ),
                  ),
                ],
                FilledButton(
                  key: shareToAgentSubmitKey,
                  onPressed: _canSubmit ? _handleSubmit : null,
                  style: FilledButton.styleFrom(
                    backgroundColor: foreground,
                    foregroundColor: canvas,
                    disabledBackgroundColor: foreground.withValues(alpha: 0.14),
                    disabledForegroundColor: muted,
                    minimumSize: const Size.fromHeight(44),
                    shape: RoundedRectangleBorder(
                      borderRadius: BorderRadius.circular(10),
                    ),
                  ),
                  child: _buildSubmitLabel(
                    selectedLabel: selectedLabel,
                    muted: muted,
                  ),
                ),
              ],
            ),
          ),
        ),
      ],
      ),
    );
  }

  Widget _buildSubmitLabel({
    required String selectedLabel,
    required Color muted,
  }) {
    if (_uploading) {
      return Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          SizedBox(
            width: 14,
            height: 14,
            child: CircularProgressIndicator(strokeWidth: 2, color: muted),
          ),
          const SizedBox(width: 8),
          Text(
            _attachments.isNotEmpty ? 'Uploading…' : 'Starting…',
            style: TextStyle(fontWeight: FontWeight.w700, color: muted),
          ),
        ],
      );
    }
    final label = _attachments.isNotEmpty
        ? 'Upload & Start $selectedLabel'
        : 'Start $selectedLabel';
    return Row(
      mainAxisSize: MainAxisSize.min,
      children: [
        Flexible(
          child: Text(
            label,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: const TextStyle(fontWeight: FontWeight.w700),
          ),
        ),
        const SizedBox(width: 6),
        Icon(
          _attachments.isNotEmpty
              ? Icons.upload_rounded
              : Icons.arrow_upward_rounded,
          size: 16,
        ),
      ],
    );
  }

  Widget _buildCompactDirectoryPill({
    required ShareToAgentNodeOption node,
    required Color foreground,
    required Color muted,
    required Color hairline,
    required Color panelElevated,
    required bool hasDirText,
    required String dirDisplayText,
  }) {
    return Material(
      color: panelElevated,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(8),
        side: BorderSide(
          color: _editingDir ? foreground.withValues(alpha: 0.55) : hairline,
        ),
      ),
      clipBehavior: Clip.antiAlias,
      child: ConstrainedBox(
        constraints: const BoxConstraints(minHeight: 40),
        child: _editingDir
            ? Center(
                child: TextField(
                  key: shareToAgentDirectoryFieldKey,
                  focusNode: _dirFocusNode,
                  controller: _dirController,
                  enabled: !_uploading,
                  onChanged: (_) => setState(() {}),
                  textInputAction: TextInputAction.done,
                  onSubmitted: (_) {
                    _dirFocusNode.unfocus();
                    setState(() => _editingDir = false);
                  },
                  cursorColor: foreground,
                  style: TextStyle(
                    color: foreground,
                    fontSize: 13,
                    fontFamily: kMonospaceFontFamily,
                    fontFamilyFallback: kMonospaceFontFallback,
                  ),
                  decoration: InputDecoration(
                    border: InputBorder.none,
                    isDense: true,
                    contentPadding: const EdgeInsets.symmetric(
                      horizontal: 10,
                      vertical: 10,
                    ),
                    hintText: node.home != null
                        ? '~/Projects/app'
                        : '/path/to/folder',
                    hintStyle: TextStyle(
                      color: muted.withValues(alpha: 0.7),
                      fontSize: 13,
                      fontFamily: kMonospaceFontFamily,
                      fontFamilyFallback: kMonospaceFontFallback,
                    ),
                  ),
                ),
              )
            : InkWell(
                key: shareToAgentDirectoryPillKey,
                onTap: _uploading ? null : _startEditingDir,
                child: Padding(
                  padding: const EdgeInsets.symmetric(
                    horizontal: 10,
                    vertical: 9,
                  ),
                  child: Row(
                    children: [
                      Icon(Icons.folder_outlined, size: 16, color: muted),
                      const SizedBox(width: 8),
                      Expanded(
                        child: Text(
                          dirDisplayText,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: TextStyle(
                            color: hasDirText ? foreground : muted,
                            fontSize: 13,
                            fontFamily: hasDirText
                                ? kMonospaceFontFamily
                                : null,
                            fontFamilyFallback: hasDirText
                                ? kMonospaceFontFallback
                                : null,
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

  Widget _buildPromptField({
    required String selectedLabel,
    required Color foreground,
    required Color muted,
    required Color hairline,
    required Color panelElevated,
  }) {
    final hint = _attachments.isNotEmpty
        ? 'Add instructions (optional)…'
        : 'Prompt for $selectedLabel…';
    return TextField(
      key: shareToAgentPromptFieldKey,
      controller: _promptController,
      enabled: !_uploading,
      cursorColor: foreground,
      minLines: 2,
      maxLines: 5,
      keyboardType: TextInputType.multiline,
      textInputAction: TextInputAction.newline,
      style: TextStyle(color: foreground, fontSize: 14, height: 1.35),
      decoration: InputDecoration(
        hintText: hint,
        hintStyle: TextStyle(color: muted.withValues(alpha: 0.75), fontSize: 14),
        filled: true,
        fillColor: panelElevated,
        isDense: true,
        contentPadding: const EdgeInsets.symmetric(
          horizontal: 12,
          vertical: 10,
        ),
        border: _inputBorder(10, hairline),
        enabledBorder: _inputBorder(10, hairline),
        disabledBorder: _inputBorder(10, hairline),
        focusedBorder: _inputBorder(10, foreground.withValues(alpha: 0.55)),
      ),
    );
  }

  OutlineInputBorder _inputBorder(double radius, Color color) =>
      OutlineInputBorder(
        borderRadius: BorderRadius.circular(radius),
        borderSide: BorderSide(color: color),
      );
}

class _SectionLabel extends StatelessWidget {
  const _SectionLabel({required this.label, required this.color});

  final String label;
  final Color color;

  @override
  Widget build(BuildContext context) {
    return Text(
      label,
      style: TextStyle(
        color: color,
        fontSize: 11,
        fontWeight: FontWeight.w700,
        letterSpacing: 0.3,
      ),
    );
  }
}

class _NodeChip extends StatelessWidget {
  const _NodeChip({
    required this.node,
    required this.selected,
    required this.palette,
    required this.brightness,
    required this.onTap,
    super.key,
  });

  final ShareToAgentNodeOption node;
  final bool selected;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final enabled = node.isOnline && onTap != null;
    final textColor = !node.isOnline
        ? muted.withValues(alpha: 0.5)
        : (selected ? foreground : muted);

    return Material(
      color: selected
          ? foreground.withValues(alpha: 0.14)
          : palette.panelElevatedFor(brightness),
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(8),
        side: BorderSide(
          color: selected ? foreground.withValues(alpha: 0.65) : hairline,
        ),
      ),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: enabled ? onTap : null,
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 11, vertical: 8),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              Container(
                width: 7,
                height: 7,
                decoration: BoxDecoration(
                  shape: BoxShape.circle,
                  color: node.isOnline
                      ? palette.success
                      : muted.withValues(alpha: 0.4),
                ),
              ),
              const SizedBox(width: 7),
              Text(
                node.name,
                style: TextStyle(
                  color: textColor,
                  fontSize: 13,
                  fontWeight: selected ? FontWeight.w700 : FontWeight.w500,
                ),
              ),
              if (!node.isOnline) ...[
                const SizedBox(width: 5),
                Text(
                  'offline',
                  style: TextStyle(
                    color: muted.withValues(alpha: 0.45),
                    fontSize: 11,
                  ),
                ),
              ] else if (selected) ...[
                const SizedBox(width: 5),
                Icon(Icons.check_rounded, size: 15, color: foreground),
              ],
            ],
          ),
        ),
      ),
    );
  }
}

class _NoOnlineNodesBanner extends StatelessWidget {
  const _NoOnlineNodesBanner({
    required this.foreground,
    required this.muted,
    required this.hairline,
    required this.panelElevated,
  });

  final Color foreground;
  final Color muted;
  final Color hairline;
  final Color panelElevated;

  @override
  Widget build(BuildContext context) {
    return Container(
      key: shareToAgentNoOnlineNodesKey,
      padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 10),
      decoration: BoxDecoration(
        color: panelElevated,
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: hairline),
      ),
      child: Row(
        children: [
          Icon(Icons.cloud_off_rounded, size: 18, color: muted),
          const SizedBox(width: 10),
          Expanded(
            child: Text(
              'No online nodes available. Bring a machine online to start a new agent tab.',
              style: TextStyle(color: foreground, fontSize: 12, height: 1.35),
            ),
          ),
        ],
      ),
    );
  }
}

class _AttachmentCard extends StatelessWidget {
  const _AttachmentCard({
    required this.attachment,
    required this.foreground,
    required this.muted,
    required this.hairline,
    required this.panelElevated,
    required this.accent,
    required this.disabled,
    required this.onAnnotate,
    required this.onRemove,
    super.key,
  });

  final ShareToAgentAttachment attachment;
  final Color foreground;
  final Color muted;
  final Color hairline;
  final Color panelElevated;
  final Color accent;
  final bool disabled;
  final VoidCallback? onAnnotate;
  final VoidCallback onRemove;

  @override
  Widget build(BuildContext context) {
    return Container(
      constraints: const BoxConstraints(maxWidth: 280),
      padding: const EdgeInsets.fromLTRB(8, 8, 6, 8),
      decoration: BoxDecoration(
        color: panelElevated,
        borderRadius: BorderRadius.circular(10),
        border: Border.all(
          color: attachment.markupApplied
              ? accent.withValues(alpha: 0.6)
              : hairline,
        ),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: [
          _buildPreview(),
          const SizedBox(width: 8),
          Flexible(
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Text(
                  attachment.fileName,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    color: foreground,
                    fontSize: 12,
                    fontWeight: FontWeight.w600,
                  ),
                ),
                const SizedBox(height: 2),
                Wrap(
                  spacing: 6,
                  runSpacing: 2,
                  crossAxisAlignment: WrapCrossAlignment.center,
                  children: [
                    Text(
                      formatUploadSize(attachment.sizeBytes),
                      style: TextStyle(color: muted, fontSize: 11),
                    ),
                    if (attachment.markupApplied)
                      Container(
                        padding: const EdgeInsets.symmetric(
                          horizontal: 5,
                          vertical: 1,
                        ),
                        decoration: BoxDecoration(
                          color: accent.withValues(alpha: 0.16),
                          borderRadius: BorderRadius.circular(4),
                        ),
                        child: Text(
                          'Marked up',
                          style: TextStyle(
                            color: accent,
                            fontSize: 10,
                            fontWeight: FontWeight.w700,
                          ),
                        ),
                      ),
                  ],
                ),
              ],
            ),
          ),
          if (onAnnotate != null) ...[
            const SizedBox(width: 4),
            IconButton(
              key: shareToAgentAttachmentAnnotateKey(attachment.id),
              tooltip: 'Markup image',
              visualDensity: VisualDensity.compact,
              constraints: const BoxConstraints.tightFor(width: 28, height: 28),
              padding: EdgeInsets.zero,
              iconSize: 16,
              color: attachment.markupApplied ? accent : muted,
              icon: const Icon(Icons.edit_outlined),
              onPressed: disabled ? null : onAnnotate,
            ),
          ],
          IconButton(
            key: shareToAgentAttachmentRemoveKey(attachment.id),
            tooltip: 'Remove',
            visualDensity: VisualDensity.compact,
            constraints: const BoxConstraints.tightFor(width: 28, height: 28),
            padding: EdgeInsets.zero,
            iconSize: 16,
            color: muted,
            icon: const Icon(Icons.close_rounded),
            onPressed: disabled ? null : onRemove,
          ),
        ],
      ),
    );
  }

  Widget _buildPreview() {
    if (attachment.isImage && attachment.thumbnailBytes != null) {
      return ClipRRect(
        borderRadius: BorderRadius.circular(6),
        child: Image.memory(
          attachment.thumbnailBytes!,
          width: 38,
          height: 38,
          fit: BoxFit.cover,
          errorBuilder: (_, _, _) => _placeholderIcon(),
        ),
      );
    }
    return _placeholderIcon();
  }

  Widget _placeholderIcon() {
    return Container(
      width: 38,
      height: 38,
      decoration: BoxDecoration(
        color: foreground.withValues(alpha: 0.08),
        borderRadius: BorderRadius.circular(6),
      ),
      child: Icon(
        attachment.isImage
            ? Icons.image_outlined
            : Icons.insert_drive_file_outlined,
        size: 18,
        color: muted,
      ),
    );
  }
}

class _UploadingBanner extends StatelessWidget {
  const _UploadingBanner({
    required this.count,
    required this.uploadDirDisplay,
    required this.selectedLabel,
    required this.fraction,
    required this.statusText,
    required this.foreground,
    required this.muted,
    required this.hairline,
    required this.panelElevated,
    required this.accent,
  });

  final int count;
  final String uploadDirDisplay;
  final String selectedLabel;
  final double? fraction;
  final String? statusText;
  final Color foreground;
  final Color muted;
  final Color hairline;
  final Color panelElevated;
  final Color accent;

  @override
  Widget build(BuildContext context) {
    final fileWord = count == 1 ? 'file' : 'files';
    final headline = (statusText != null && statusText!.trim().isNotEmpty)
        ? statusText!.trim()
        : (count > 0
              ? 'Uploading $count $fileWord…'
              : 'Starting $selectedLabel…');
    return Container(
      key: shareToAgentUploadingBannerKey,
      padding: const EdgeInsets.all(10),
      decoration: BoxDecoration(
        color: panelElevated,
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: hairline),
      ),
      child: Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          Text(
            headline,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: TextStyle(
              color: foreground,
              fontSize: 12,
              fontWeight: FontWeight.w600,
            ),
          ),
          if (count > 0) ...[
            const SizedBox(height: 2),
            Text(
              uploadDirDisplay,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: muted,
                fontSize: 11,
                fontFamily: kMonospaceFontFamily,
                fontFamilyFallback: kMonospaceFontFallback,
              ),
            ),
          ],
          const SizedBox(height: 8),
          ClipRRect(
            borderRadius: BorderRadius.circular(4),
            child: LinearProgressIndicator(
              value: fraction,
              minHeight: 4,
              color: accent,
              backgroundColor: muted.withValues(alpha: 0.2),
            ),
          ),
        ],
      ),
    );
  }
}

class _SubmitErrorBanner extends StatelessWidget {
  const _SubmitErrorBanner({
    required this.message,
    required this.danger,
    required this.foreground,
  });

  final String message;
  final Color danger;
  final Color foreground;

  @override
  Widget build(BuildContext context) {
    return Container(
      key: shareToAgentErrorBannerKey,
      padding: const EdgeInsets.symmetric(horizontal: 10, vertical: 8),
      decoration: BoxDecoration(
        color: danger.withValues(alpha: 0.12),
        borderRadius: BorderRadius.circular(8),
        border: Border.all(color: danger.withValues(alpha: 0.45)),
      ),
      child: Row(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Padding(
            padding: const EdgeInsets.only(top: 1),
            child: Icon(Icons.error_outline_rounded, size: 16, color: danger),
          ),
          const SizedBox(width: 8),
          Expanded(
            child: Text(
              message,
              style: TextStyle(color: foreground, fontSize: 12, height: 1.35),
            ),
          ),
        ],
      ),
    );
  }
}

class _ShareChoiceChip extends StatelessWidget {
  const _ShareChoiceChip({
    required this.label,
    required this.selected,
    required this.palette,
    required this.brightness,
    required this.onTap,
    this.leading,
    this.compact = false,
    super.key,
  });

  final Widget? leading;
  final String label;
  final bool selected;
  final bool compact;
  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback? onTap;

  @override
  Widget build(BuildContext context) {
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    return Material(
      color: selected
          ? foreground.withValues(alpha: 0.14)
          : palette.panelElevatedFor(brightness),
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(8),
        side: BorderSide(
          color: selected ? foreground.withValues(alpha: 0.65) : hairline,
        ),
      ),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: onTap,
        child: Padding(
          padding: EdgeInsets.symmetric(
            horizontal: compact ? 10 : 12,
            vertical: compact ? 6 : 8,
          ),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              if (leading != null) ...[
                leading!,
                const SizedBox(width: 7),
              ],
              Text(
                label,
                style: TextStyle(
                  color: selected ? foreground : muted,
                  fontSize: compact ? 12 : 13,
                  fontWeight: selected ? FontWeight.w700 : FontWeight.w500,
                ),
              ),
              if (selected && !compact) ...[
                const SizedBox(width: 5),
                Icon(Icons.check_rounded, size: 15, color: foreground),
              ],
            ],
          ),
        ),
      ),
    );
  }
}
