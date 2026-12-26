import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/dev_preview_host.dart';
import 'package:tunn_app/core/domain/dev_preview_view_pool.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:tunn_app/features/terminal/domain/blocked_agent_target.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_dev_preview_bridge.dart';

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

/// Optional dependencies and configuration for `TerminalPage`.
class TerminalPageDeps {
  const TerminalPageDeps({
    this.draftStore,
    this.uploadFilePicker,
    this.onOpenBrowserUrl,
    this.onRestoreFloatedBrowser,
    this.devPreviewHost,
    this.devPreviewBridgeFactory,
    this.devPreviewViewPool,
    this.blockedTargets,
    this.onSelectBlockedTarget,
    this.nextBlockedPillDuration = const Duration(seconds: 7),
    this.screenshotEvents,
    this.captureScreenshotOverride,
    this.recentScreenshotTtl = const Duration(seconds: 30),
    this.backTooltip = 'Room',
    this.backTooltipListenable,
  });

  final ComposeDraftStore? draftStore;
  final TerminalUploadFilePicker? uploadFilePicker;

  /// Opens [url] in the room Browser. Null disables the tap-to-open flow, so a
  /// tap on a printed URL does nothing.
  final ValueChanged<String>? onOpenBrowserUrl;

  /// Restores a floated external browser window in the room Browser.
  final ValueChanged<TerminalFloatingItem>? onRestoreFloatedBrowser;

  /// Optional host capabilities for in-terminal Dev Preview bookmarking and
  /// per-origin `Host: localhost` rewriting.
  final DevPreviewHost? devPreviewHost;

  /// Optional factory that creates a live WebView bridge for the in-terminal
  /// Dev Preview overlay. When null, loopback links open in [onOpenBrowserUrl].
  final TerminalDevPreviewBridgeFactory? devPreviewBridgeFactory;

  /// Optional global keep-alive pool for in-terminal Dev Preview views.
  final DevPreviewViewPool? devPreviewViewPool;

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
}
