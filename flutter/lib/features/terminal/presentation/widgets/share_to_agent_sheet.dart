import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/share_to_agent_model.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet_body.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet_keys.dart';

export 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet_keys.dart';

/// Opens the Share-to-Agent configurator in a modal bottom sheet matching the
/// app's terminal sheet chrome. Resolves with the confirmed
/// [ShareToAgentSubmission], or `null` if dismissed.
Future<ShareToAgentSubmission?> showShareToAgentSheet({
  required BuildContext context,
  required AppPalette palette,
  required Brightness brightness,
  required ShareToAgentPayload payload,
  required List<ShareToAgentNodeOption> nodes,
  Listenable? nodesListenable,
  List<ShareToAgentNodeOption> Function()? nodesBuilder,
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
      Widget buildSheet(List<ShareToAgentNodeOption> currentNodes) {
        return ShareToAgentSheet(
          palette: palette,
          brightness: brightness,
          payload: payload,
          nodes: currentNodes,
          initialHarness: initialHarness,
          onAnnotateAttachment: onAnnotateAttachment,
          onExecuteSubmit: onExecuteSubmit,
          simulateUploadDuration: simulateUploadDuration,
          clock: clock,
          onClose: () => Navigator.of(sheetContext).maybePop(),
          onSubmit: (submission) => Navigator.of(sheetContext).pop(submission),
        );
      }

      final viewInsets = MediaQuery.viewInsetsOf(sheetContext);
      return Padding(
        padding: EdgeInsets.only(bottom: viewInsets.bottom),
        child: nodesListenable != null && nodesBuilder != null
            ? ListenableBuilder(
                listenable: nodesListenable,
                builder: (context, _) => buildSheet(nodesBuilder()),
              )
            : buildSheet(nodes),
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
  bool _pendingReconcileAfterUpload = false;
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

  void _reconcileNodes(
    List<ShareToAgentNodeOption> nodes, {
    bool clearSubmitErrorOnNodeChange = true,
  }) {
    if (_uploading) {
      _pendingReconcileAfterUpload = true;
      return;
    }
    final previousNode = _selectedNode;
    ShareToAgentNodeOption? matched;
    if (previousNode != null) {
      for (final candidate in nodes) {
        if (candidate.name == previousNode.name && candidate.isSelectable) {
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

    if (clearSubmitErrorOnNodeChange && nextNode?.name != previousNode?.name) {
      _submitError = null;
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
    if (!node.isSelectable || _uploading || node.name == _selectedNode?.name) {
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
      _selectedNode!.isSelectable &&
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
        _pendingReconcileAfterUpload = false;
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
        final needsReconcile = _pendingReconcileAfterUpload;
        _pendingReconcileAfterUpload = false;
        setState(() {
          _uploading = false;
          _uploadFraction = null;
          _uploadStatusText = null;
          _submitError = errorMessage!.trim();
          if (needsReconcile) {
            _reconcileNodes(widget.nodes, clearSubmitErrorOnNodeChange: false);
          }
        });
        return;
      }
      _pendingReconcileAfterUpload = false;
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
    final node = _selectedNode;
    final now = widget.clock();
    final uploadDirDisplay =
        node?.uploadDestinationDisplay(now) ??
        const ShareToAgentNodeOption(
          name: '',
          isOnline: false,
        ).uploadDestinationDisplay(now);

    return ShareToAgentSheetBody(
      palette: widget.palette,
      brightness: widget.brightness,
      nodes: widget.nodes,
      selectedNode: node,
      selectedHarness: _selectedHarness,
      attachments: _attachments,
      uploadDirDisplay: uploadDirDisplay,
      dirController: _dirController,
      dirFocusNode: _dirFocusNode,
      promptController: _promptController,
      editingDir: _editingDir,
      annotating: _annotating,
      uploading: _uploading,
      uploadFraction: _uploadFraction,
      uploadStatusText: _uploadStatusText,
      submitError: _submitError,
      hasContent: _hasContent,
      canSubmit: _canSubmit,
      onClose: _handleClose,
      onSelectNode: _selectNode,
      onAnnotateAttachment: _annotateAttachment,
      onRemoveAttachment: _removeAttachment,
      onSelectHarness: (harness) => setState(() => _selectedHarness = harness),
      onStartEditingDir: _startEditingDir,
      onDirChanged: () => setState(() {}),
      onDirSubmitted: () {
        _dirFocusNode.unfocus();
        setState(() => _editingDir = false);
      },
      onSelectRecentDir: _selectRecentDir,
      onSubmit: _handleSubmit,
    );
  }
}
