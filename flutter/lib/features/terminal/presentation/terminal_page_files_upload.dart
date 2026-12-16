part of 'terminal_page.dart';

extension _TerminalPageFilesUpload on _TerminalPageState {
  Future<PlainTextFilePathClaim> _claimPlainTextFilePathTap(
    TerminalSessionController session,
    TerminalFilePathTarget target,
  ) async {
    if (!session.isConnected) {
      return PlainTextFilePathClaim.superseded;
    }
    final generation = ++_tapResolutionGeneration;
    final ResolvedTerminalFile? resolved;
    try {
      resolved = await resolveTerminalFilePath(
        target: target,
        filesCache: session.filesCache,
        cwd: session.cwd,
      );
    } catch (_) {
      return PlainTextFilePathClaim.superseded;
    }
    if (!mounted ||
        generation != _tapResolutionGeneration ||
        widget.workspace.activeSession != session ||
        ModalRoute.of(context)?.isCurrent != true) {
      return PlainTextFilePathClaim.superseded;
    }
    if (resolved == null) {
      return PlainTextFilePathClaim.notAFile;
    }
    unawaited(_handleTerminalFilePathTap(session, target, resolved: resolved));
    return PlainTextFilePathClaim.claimed;
  }

  Future<void> _handleTerminalFilePathTap(
    TerminalSessionController session,
    TerminalFilePathTarget target, {
    ResolvedTerminalFile? resolved,
  }) {
    final generation = ++_tapResolutionGeneration;
    return handleTerminalFilePathTap(
      context: context,
      session: session,
      target: target,
      resolvedHint: resolved,
      isStillCurrent: () =>
          generation == _tapResolutionGeneration &&
          widget.workspace.activeSession == session,
      onOpenFilesPanel: _openFilesPanel,
      onOpenFileViewer: _openFileViewer,
    );
  }

  Future<List<SftpUploadFile>?> _pickUploadFiles(TerminalUploadSource source) {
    final custom = widget.deps.uploadFilePicker;
    if (custom != null) {
      return custom(source);
    }
    return pickDefaultTerminalUploadFiles(source: source);
  }

  void _insertQuotedPaths(
    TerminalSessionController session,
    String quotedPaths,
  ) {
    final token = quotedPaths.trim();
    if (token.isEmpty) {
      return;
    }
    if (_effectiveInputLineMode(session)) {
      _composeController.value = insertSpacedToken(
        _composeController.value,
        token,
      );
    } else {
      session.sendText('$token ');
    }
  }

  void _syncScreenshotSubscription() {
    unawaited(_screenshotSub?.cancel());
    _screenshotSub = null;
    final events = widget.deps.screenshotEvents;
    if (events == null) {
      return;
    }
    _screenshotSub = events.listen(
      (_) => unawaited(_handleScreenshotEvent()),
      onError: (Object _) {},
    );
  }

  bool get _isTopRoute {
    final route = ModalRoute.of(context);
    return route == null || route.isCurrent;
  }

  Future<Uint8List?> _captureScreenPng() async {
    final override = widget.deps.captureScreenshotOverride;
    if (override != null) {
      return override();
    }
    if (_devPreviewSession != null &&
        _devPreviewRouteOpen &&
        _devPreviewBridge != null &&
        _devPreviewNodeId == widget.workspace.activeSession?.host.id) {
      try {
        final snapshot = await _devPreviewBridge!.takeSnapshot();
        if (snapshot != null && snapshot.isNotEmpty) {
          return snapshot;
        }
      } catch (_) {
        // Fall through to RepaintBoundary capture.
      }
    }
    return _captureBoundaryPng();
  }

  Future<Uint8List?> _captureBoundaryPng() async {
    final boundaryContext = _screenshotBoundaryKey.currentContext;
    if (boundaryContext == null) {
      return null;
    }
    final renderObject = boundaryContext.findRenderObject();
    if (renderObject is! RenderRepaintBoundary) {
      return null;
    }
    if (!renderObject.hasSize || renderObject.size.isEmpty) {
      return null;
    }
    if (renderObject.debugNeedsPaint) {
      await WidgetsBinding.instance.endOfFrame;
      if (!mounted) {
        return null;
      }
    }
    const maxBytes = 2 * 1024 * 1024;
    final devicePixelRatio = MediaQuery.maybeDevicePixelRatioOf(context) ?? 1.0;
    final initialRatio = math.min(math.max(devicePixelRatio, 1.0), 2.0);
    try {
      Future<Uint8List?> renderAt(double ratio) async {
        final image = await renderObject.toImage(pixelRatio: ratio);
        try {
          final byteData = await image.toByteData(
            format: ui.ImageByteFormat.png,
          );
          return byteData?.buffer.asUint8List();
        } finally {
          image.dispose();
        }
      }

      final bytes = await renderAt(initialRatio);
      if (bytes != null && bytes.length > maxBytes && initialRatio > 1.0) {
        return await renderAt(1.0);
      }
      return bytes;
    } catch (_) {
      return null;
    }
  }

  String _pasteTextFileName() {
    final now = DateTime.now();
    String two(int value) => value.toString().padLeft(2, '0');
    final stamp =
        '${now.year}${two(now.month)}${two(now.day)}-'
        '${two(now.hour)}${two(now.minute)}${two(now.second)}';
    return 'paste-$stamp.txt';
  }

  String _screenshotFileName({String? uri}) {
    if (uri != null && uri.isNotEmpty) {
      final parsed = Uri.tryParse(uri);
      final segment = (parsed != null && parsed.pathSegments.isNotEmpty)
          ? parsed.pathSegments.last
          : uri.split('/').last;
      if (segment.isNotEmpty && segment != '.' && segment != '..') {
        return _ensurePngExtension(segment);
      }
    }
    final now = DateTime.now();
    String two(int value) => value.toString().padLeft(2, '0');
    final stamp =
        '${now.year}${two(now.month)}${two(now.day)}-'
        '${two(now.hour)}${two(now.minute)}${two(now.second)}';
    return 'screenshot-$stamp.png';
  }

  String _ensurePngExtension(String name) {
    final lower = name.toLowerCase();
    if (lower.endsWith('.png')) {
      return name;
    }
    final dot = name.lastIndexOf('.');
    if (dot > 0) {
      return '${name.substring(0, dot)}.png';
    }
    return '$name.png';
  }

  Future<Uint8List> _readUploadFileBytes(SftpUploadFile file) async {
    final builder = BytesBuilder(copy: false);
    await for (final chunk in file.openRead()) {
      builder.add(chunk);
    }
    return builder.takeBytes();
  }

  Future<void> _uploadFiles(
    TerminalSessionController session,
    List<SftpUploadFile> files, {
    ValueChanged<String>? onInsert,
    bool focusTerminalAfter = true,
  }) async {
    if (!mounted || files.isEmpty) {
      return;
    }
    final controller = TerminalUploadController(
      host: session.host,
      repository: widget.sftpRepository,
      openSftp: session.openSftp,
    );
    controller.prepare(files);
    unawaited(controller.uploadAll());
    await showTerminalUploadSheet(
      context: context,
      controller: controller,
      // Insert without submitting so the user can add text around the paths.
      onInsert: onInsert ?? (paths) => _insertQuotedPaths(session, paths),
    );
    controller.dispose();
    if (focusTerminalAfter) {
      _focusTerminalIfDirect();
    }
  }

  Future<void> _uploadMarkedUpBytes(
    TerminalSessionController session,
    Uint8List pngBytes, {
    required String fileName,
    ValueChanged<String>? onInsert,
    bool focusTerminalAfter = true,
  }) async {
    final uploadFile = SftpUploadFile(
      source: () => Stream<List<int>>.value(pngBytes),
      name: fileName,
      size: pngBytes.length,
    );
    await _uploadFiles(
      session,
      <SftpUploadFile>[uploadFile],
      onInsert: onInsert,
      focusTerminalAfter: focusTerminalAfter,
    );
  }

  Future<void> _handleUploadTap(TerminalSessionController session) async {
    final recent = _recentScreenshotBytes;
    if (recent == null) {
      await _openUploadFlow(session, source: TerminalUploadSource.image);
      return;
    }
    _clearRecentScreenshot();
    _tapResolutionGeneration += 1;
    final result = await showTerminalImageMarkupPage(
      context: context,
      imageBytes: recent,
      palette: widget.themeController.palette,
      confirmLabel: 'Upload',
      showPickOther: true,
    );
    if (!mounted || result == null) {
      return;
    }
    if (result.pickOtherRequested) {
      await _openUploadFlow(session, source: TerminalUploadSource.image);
      return;
    }
    final pngBytes = result.pngBytes;
    if (pngBytes != null) {
      await _uploadMarkedUpBytes(
        session,
        pngBytes,
        fileName: _screenshotFileName(),
      );
    }
  }

  Future<void> _handleComposeLargeTextPasted(
    TerminalSessionController session,
    String text,
  ) async {
    if (!mounted || text.isEmpty || _uploadingPastedText) {
      return;
    }
    _uploadingPastedText = true;
    try {
      _tapResolutionGeneration += 1;
      final bytes = Uint8List.fromList(utf8.encode(text));
      final uploadFile = SftpUploadFile(
        source: () => Stream<List<int>>.value(bytes),
        name: _pasteTextFileName(),
        size: bytes.length,
      );
      await _uploadFiles(
        session,
        <SftpUploadFile>[uploadFile],
        focusTerminalAfter: false,
      );
    } finally {
      _uploadingPastedText = false;
    }
  }

  Future<void> _handleComposeImageInserted(
    TerminalSessionController session,
    Uint8List bytes,
    String mimeType,
    String? uri,
  ) async {
    if (!mounted || bytes.isEmpty) {
      return;
    }
    _tapResolutionGeneration += 1;
    final result = await showTerminalImageMarkupPage(
      context: context,
      imageBytes: bytes,
      palette: widget.themeController.palette,
      confirmLabel: 'Upload',
    );
    final pngBytes = result?.pngBytes;
    if (!mounted || pngBytes == null) {
      return;
    }
    await _uploadMarkedUpBytes(
      session,
      pngBytes,
      fileName: _screenshotFileName(uri: uri),
    );
  }

  Future<void> _openUploadFlow(
    TerminalSessionController session, {
    required TerminalUploadSource source,
    ValueChanged<String>? onInsert,
    bool focusTerminalAfter = true,
  }) async {
    _tapResolutionGeneration += 1;
    final List<SftpUploadFile>? files;
    try {
      files = await _pickUploadFiles(source);
    } catch (error) {
      if (mounted) {
        showTunnToast(context, 'Could not read the selected files.');
      }
      return;
    }
    if (files == null || files.isEmpty || !mounted) {
      return;
    }
    // Single image: open markup directly so the user can annotate or tap
    // Upload in one step without an intermediate pending/confirming sheet.
    if (files.length == 1 && isUploadImageFileName(files.first.name)) {
      final picked = files.first;
      Uint8List? bytes;
      try {
        bytes = await _readUploadFileBytes(picked);
      } catch (_) {
        bytes = null;
      }
      if (!mounted) {
        return;
      }
      if (bytes != null && bytes.isNotEmpty) {
        final result = await showTerminalImageMarkupPage(
          context: context,
          imageBytes: bytes,
          palette: widget.themeController.palette,
          confirmLabel: 'Upload',
        );
        final pngBytes = result?.pngBytes;
        if (!mounted || pngBytes == null) {
          return;
        }
        await _uploadMarkedUpBytes(
          session,
          pngBytes,
          fileName: _ensurePngExtension(picked.name),
          onInsert: onInsert,
          focusTerminalAfter: focusTerminalAfter,
        );
        return;
      }
    }
    // Multiple files or non-image: upload immediately (no confirming step).
    await _uploadFiles(
      session,
      files,
      onInsert: onInsert,
      focusTerminalAfter: focusTerminalAfter,
    );
  }
}
