import 'dart:async';
import 'dart:typed_data';

import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/dev_preview_host.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_dev_preview_bridge.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_dev_preview_overlay.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';

void usePhoneViewport(WidgetTester tester) {
  tester.view.physicalSize = const Size(390, 844);
  tester.view.devicePixelRatio = 1.0;
  addTearDown(() {
    tester.view.resetPhysicalSize();
    tester.view.resetDevicePixelRatio();
  });
}

Future<void> pumpDevPreviewOverlay(
  WidgetTester tester, {
  Key? key,
  TerminalDevPreviewSession? session,
  AppPalette palette = AppPalette.tunn,
  Brightness brightness = Brightness.dark,
  TerminalDevPreviewWebViewBridge? bridge,
  Widget? previewBody,
  List<TerminalDevPreviewComment> initialComments =
      const <TerminalDevPreviewComment>[],
  bool initialElementPickerActive = false,
  bool initialCommentsTrayOpen = false,
  TerminalDevPreviewInlineDraft? initialInlineDraft,
  VoidCallback? onReload,
  VoidCallback? onBookmark,
  VoidCallback? onFloat,
  VoidCallback? onClose,
  FutureOr<bool> Function(
    List<TerminalDevPreviewComment> comments, {
    String? summary,
  })?
  onSendComments,
  ValueChanged<List<TerminalDevPreviewComment>>? onCommentsChanged,
  ValueChanged<String>? onNavigateUrl,
  bool setPhoneViewport = true,
}) async {
  if (setPhoneViewport) {
    usePhoneViewport(tester);
  }
  await tester.pumpWidget(
    MaterialApp(
      home: TerminalDevPreviewOverlay(
        key: key,
        session: session ?? mockTerminalDevPreviewSession(),
        palette: palette,
        brightness: brightness,
        bridge: bridge,
        previewBody: previewBody,
        initialComments: initialComments,
        initialElementPickerActive: initialElementPickerActive,
        initialCommentsTrayOpen: initialCommentsTrayOpen,
        initialInlineDraft: initialInlineDraft,
        onReload: onReload,
        devPreviewHost: onBookmark == null
            ? null
            : DevPreviewHost.callbacks(
                onBookmarkPreview: (_, {title}) => onBookmark(),
              ),
        onFloat: onFloat,
        onClose: onClose,
        onSendComments: onSendComments,
        onCommentsChanged: onCommentsChanged,
        onNavigateUrl: onNavigateUrl,
      ),
    ),
  );
}

Future<
  ({
    TerminalWorkspaceController workspace,
    FakeTerminalSession terminalSession,
    List<FakeDevPreviewBridge> bridges,
  })
>
pumpTerminalPageAndOpenDevPreview(
  WidgetTester tester, {
  String hostName = 'workstation-a',
  SftpRepository? sftpRepository,
  Stream<void>? screenshotEvents,
  Uint8List? snapshotBytes,
  void Function(TerminalWorkspaceController workspace)? beforePump,
  bool openDevPreview = true,
  VoidCallback? onLinkSheetOpen,
  bool Function(String url)? resolvePreviewRewriteHost,
  void Function(String url, bool enabled)? onPreviewRewriteHostChanged,
}) async {
  usePhoneViewport(tester);

  final themeController = ThemeController(InMemoryThemePreferences());
  await themeController.load();
  final terminalSession = FakeTerminalSession();
  final workspace = TerminalWorkspaceController(
    FakeTerminalRepository.immediate(terminalSession),
  );
  addTearDown(workspace.dispose);
  final sessionController = workspace.open(
    buildHost(hostName).copyWith(name: hostName),
  );
  beforePump?.call(workspace);

  final createdBridges = <FakeDevPreviewBridge>[];
  await tester.pumpWidget(
    MaterialApp(
      home: TerminalPage(
        workspace: workspace,
        themeController: themeController,
        sftpRepository:
            sftpRepository ??
            FakeSftpRepository(
              FakeSftpSession(home: '/home/dev', listMissingAsEmpty: true),
            ),
        deps: TerminalPageDeps(
          onOpenBrowserUrl: (_) {},
          devPreviewHost:
              resolvePreviewRewriteHost == null &&
                  onPreviewRewriteHostChanged == null
              ? null
              : DevPreviewHost.callbacks(
                  resolvePreviewRewriteHost: resolvePreviewRewriteHost,
                  onPreviewRewriteHostChanged: onPreviewRewriteHostChanged,
                ),
          screenshotEvents: screenshotEvents,
          devPreviewBridgeFactory:
              ({
                required String initialUrl,
                required ValueChanged<String>? onUrlChanged,
                String? tabId,
              }) {
                final bridge = FakeDevPreviewBridge(
                  initialUrl: initialUrl,
                  onUrlChanged: onUrlChanged,
                  snapshotBytes: snapshotBytes,
                  tabId: tabId,
                );
                createdBridges.add(bridge);
                return bridge;
              },
        ),
      ),
    ),
  );
  await tester.pump();
  await tester.pump(const Duration(milliseconds: 300));

  if (openDevPreview) {
    sessionController.writeTerminal(
      'Server ready at http://localhost:5173/dashboard\r\n',
    );
    await tester.pump();
    final view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
    view.onTapUp!(
      TapUpDetails(kind: PointerDeviceKind.touch),
      const VtCellOffset(22, 0),
    );
    await tester.pumpAndSettle();
    onLinkSheetOpen?.call();
    await tester.tap(find.text('Preview'));
    await tester.pumpAndSettle();
  }

  return (
    workspace: workspace,
    terminalSession: terminalSession,
    bridges: createdBridges,
  );
}

class FakeDevPreviewBridge implements TerminalDevPreviewWebViewBridge {
  FakeDevPreviewBridge({
    required this.initialUrl,
    this.onUrlChanged,
    this.snapshotBytes,
    this.tabId,
  });

  static const Key viewKey = Key('fake_dev_preview_bridge_view');

  final String initialUrl;
  final ValueChanged<String>? onUrlChanged;
  final Uint8List? snapshotBytes;

  @override
  final String? tabId;

  final List<String> loadedUrls = <String>[];
  final List<bool> pickerHistory = <bool>[];
  int reloadCount = 0;
  int disposeCount = 0;
  int closeCount = 0;
  int consumePickedCount = 0;
  int takeSnapshotCount = 0;
  TerminalDevPreviewSelection? nextTextSelection;
  TerminalDevPreviewSelection? nextPickedElement;

  @override
  Widget buildView(BuildContext context) {
    return ColoredBox(
      key: viewKey,
      color: const Color(0xFF101418),
      child: Center(child: Text('Live WebView: $initialUrl')),
    );
  }

  @override
  Future<void> loadUrl(String url) async {
    loadedUrls.add(url);
  }

  @override
  Future<void> reload() async {
    reloadCount++;
  }

  @override
  Future<Uint8List?> takeSnapshot() async {
    takeSnapshotCount++;
    return snapshotBytes;
  }

  @override
  Future<TerminalDevPreviewSelection?> readTextSelection() async =>
      nextTextSelection;

  @override
  Future<void> setElementPickerEnabled(bool enabled) async {
    pickerHistory.add(enabled);
  }

  @override
  Future<TerminalDevPreviewSelection?> consumePickedElement() async {
    consumePickedCount++;
    final picked = nextPickedElement;
    nextPickedElement = null;
    return picked;
  }

  @override
  Future<void> dispose() async {
    disposeCount++;
  }

  @override
  Future<void> close() async {
    closeCount++;
    await dispose();
  }
}
