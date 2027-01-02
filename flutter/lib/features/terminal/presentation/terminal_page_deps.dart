import 'package:flutter/foundation.dart';
import 'package:flutter/widgets.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

/// Which native picker the terminal's upload action should open.
enum TerminalUploadSource {
  /// Photo library / images (default single tap on the upload keycap).
  image,

  /// Arbitrary local files / documents (long-press on the upload keycap).
  file,
}

/// Picks local files for upload; injectable so tests can avoid the native
/// file picker. Returns null when the user cancels.
typedef TerminalUploadFilePicker =
    Future<List<SftpUploadFile>?> Function(TerminalUploadSource source);

/// Opens [url] in the unified room Browser from a terminal link tap.
/// [initialCommentMode] defaults to `true` for loopback links rewritten to
/// `<node>.tunn` and `false` for non-loopback links.
typedef TerminalOpenBrowserUrl =
    void Function(String url, {bool initialCommentMode});

/// Sends a formatted inline-comment prompt to [session] using the terminal's
/// compose-send flow (120ms delayed Enter flush + confirmation toast).
typedef TerminalSendCommentsPrompt =
    bool Function(
      TerminalSessionController session,
      String prompt,
      int commentCount,
    );

/// Lightweight handle that lets `TerminalPage` invoke narrow commands on the
/// attached embedded Chat WebView surface without depending on
/// `features/browser/`.
class TerminalAgentWebController {
  TerminalAgentWebController({this.dismissTimeout = defaultDismissTimeout});

  /// Bounded timeout so a slow or unresponsive WebView never blocks Back
  /// navigation.
  static const Duration defaultDismissTimeout = Duration(milliseconds: 150);

  final Duration dismissTimeout;
  Future<bool> Function()? _dismissOverlay;

  /// Attaches [dismissOverlay] as the active handler and returns an
  /// identity-safe detach callback that clears it only if still current.
  VoidCallback attach({required Future<bool> Function() dismissOverlay}) {
    _dismissOverlay = dismissOverlay;
    return () {
      if (identical(_dismissOverlay, dismissOverlay)) {
        _dismissOverlay = null;
      }
    };
  }

  /// Attempts to dismiss an open in-chat overlay (e.g. ModelPicker, SlashMenu,
  /// SubagentView). Returns `true` iff an overlay consumed the dismissal;
  /// returns `false` when no handler is attached, no overlay was open, or the
  /// request times out / fails.
  Future<bool> dismissEmbeddedOverlay() async {
    final handler = _dismissOverlay;
    if (handler == null) {
      return false;
    }
    try {
      return await handler().timeout(dismissTimeout);
    } catch (_) {
      return false;
    }
  }
}

/// Parameters passed to [TerminalAgentWebViewBuilder] when rendering the
/// chromeless Standalone `tunn-sh-chat` WebView for an agent-backed tab.
@immutable
class TerminalAgentWebViewRequest {
  const TerminalAgentWebViewRequest({
    required this.url,
    required this.nodeId,
    required this.nodeName,
    required this.tabId,
    required this.tabTitle,
    required this.reloadToken,
    this.onOpenLink,
    this.isVisible = true,
    this.controller,
  });

  /// Fully resolved `tunn-sh-chat` embed URL
  /// (`http://<node>.tunn:<chatPort>/?embed=1#/pane/<encodedTabId>?theme=<dark|light>&bg=...`).
  final String url;

  /// Stable identifier of the node hosting `tunn-sh-chat`.
  final String nodeId;

  /// Display hostname of the node hosting `tunn-sh-chat`.
  final String nodeName;

  /// Active muxer tab id.
  final String tabId;

  /// Display title of the active muxer tab.
  final String tabTitle;

  /// Monotonic counter incremented whenever the user triggers Reload page.
  final int reloadToken;

  /// Optional callback invoked when the embedded `tunn-sh-chat` WebView emits
  /// a `target="_blank"` navigation (e.g. a tapped link in chat output).
  final ValueChanged<String>? onOpenLink;

  /// Whether the embedded Chat WebView surface is currently visible (as
  /// opposed to mounted `Offstage` while viewing Terminal).
  final bool isVisible;

  /// Optional controller allowing `TerminalPage` to request in-chat overlay
  /// dismissal on Android system Back without importing `features/browser/`.
  final TerminalAgentWebController? controller;

  @override
  bool operator ==(Object other) =>
      other is TerminalAgentWebViewRequest &&
      other.url == url &&
      other.nodeId == nodeId &&
      other.nodeName == nodeName &&
      other.tabId == tabId &&
      other.tabTitle == tabTitle &&
      other.reloadToken == reloadToken &&
      other.onOpenLink == onOpenLink &&
      other.isVisible == isVisible &&
      other.controller == controller;

  @override
  int get hashCode => Object.hash(
    url,
    nodeId,
    nodeName,
    tabId,
    tabTitle,
    reloadToken,
    onOpenLink,
    isVisible,
    controller,
  );
}

/// Builds the below-header chromeless WebView surface for Standalone Chat
/// mode inside `TerminalPage`.
typedef TerminalAgentWebViewBuilder =
    Widget Function(BuildContext context, TerminalAgentWebViewRequest request);

/// Optional dependencies and configuration for `TerminalPage`.
class TerminalPageDeps {
  const TerminalPageDeps({
    this.draftStore,
    this.uploadFilePicker,
    this.onOpenBrowserUrl,
    this.onRestoreFloatedBrowser,
    this.onRegisterCommentSender,
    this.blockedTargets,
    this.onSelectBlockedTarget,
    this.nextBlockedPillDuration = const Duration(seconds: 10),
    this.screenshotEvents,
    this.captureScreenshotOverride,
    this.recentScreenshotTtl = const Duration(seconds: 30),
    this.backTooltip = 'Room',
    this.backTooltipListenable,
    this.agentWebViewBuilder,
    this.coldChatStateTimeout = const Duration(seconds: 2),
    this.coldChatConnectingDelay = const Duration(milliseconds: 180),
    this.harnessLaunchChatGraceTimeout = const Duration(seconds: 5),
  });

  final ComposeDraftStore? draftStore;
  final TerminalUploadFilePicker? uploadFilePicker;

  /// Opens [url] in the unified room Browser. Null disables the tap-to-open
  /// flow, so a tap on a printed URL does nothing.
  final TerminalOpenBrowserUrl? onOpenBrowserUrl;

  /// Restores a floated browser window in the room Browser.
  final ValueChanged<TerminalFloatingItem>? onRestoreFloatedBrowser;

  /// Registers `TerminalPage`'s compose-send handler with the host shell so
  /// comments submitted from `BrowserPage` deliver via the active terminal
  /// session's 120ms Enter-flush flow. Cleared with `null` on dispose.
  final ValueChanged<TerminalSendCommentsPrompt?>? onRegisterCommentSender;

  /// Ordered list of other `blocked` agents in the room (excluding the
  /// currently viewed `(node, tab)`), surfaced as a floating "Next blocked"
  /// pill above the keyboard/keypad while blocked and right after unblocking.
  final ValueListenable<List<BlockedAgentTarget>>? blockedTargets;

  /// Jumps directly to a blocked agent target (same-node tab or cross-node).
  final ValueChanged<BlockedAgentTarget>? onSelectBlockedTarget;

  /// Auto-dismiss timeout for the post-unblock "Next blocked" pill.
  final Duration nextBlockedPillDuration;

  /// Optional OS screenshot event stream; when an event arrives while this page
  /// is mounted, a PNG snapshot is cached for [recentScreenshotTtl] so the
  /// keyboard bar's upload keycap becomes screenshot-aware.
  final Stream<void>? screenshotEvents;

  /// Optional PNG capture override for deterministic widget tests.
  final Future<Uint8List?> Function()? captureScreenshotOverride;

  /// How long a captured screenshot remains armed on the upload keycap.
  final Duration recentScreenshotTtl;

  /// Tooltip for the terminal header back button when [backTooltipListenable]
  /// is null (defaults to `'Room'`).
  final String backTooltip;

  /// Optional live tooltip label for the terminal header back button (e.g.
  /// updating from `'Inbox'` to `'Room'` when the last unread alert resolves).
  final ValueListenable<String>? backTooltipListenable;

  /// Optional builder for the below-header Standalone Chat WebView surface
  /// pre-loaded `Offstage` on chat-enabled tabs. When null,
  /// `TerminalAgentWebOverlay` renders a built-in fallback surface.
  final TerminalAgentWebViewBuilder? agentWebViewBuilder;

  /// Bounded safety timeout for holding the Chat cover over `TerminalPane`
  /// after SSH connects while waiting for the first live control
  /// `TermState` poll when `terminalChatMode == true`.
  final Duration coldChatStateTimeout;

  /// Brief grace delay before rendering the centered `Connecting to ...`
  /// indicator on the cold-connect Chat cover so fast connects transition
  /// straight from the solid themed canvas into Chat without a spinner blink.
  final Duration coldChatConnectingDelay;

  /// Bounded client-side fallback grace window for holding the solid themed
  /// canvas when a harness-launched tab resolves to a concrete tab ID whose
  /// initial `TermState` still reports `chat: false` (protects older nodes
  /// without server-side startup chat hints).
  final Duration harnessLaunchChatGraceTimeout;
}
