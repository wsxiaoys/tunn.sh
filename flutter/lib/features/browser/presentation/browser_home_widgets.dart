import 'dart:math' as math;
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// The ports offered as one-tap chips when launching a node's dev server.
const List<int> defaultBrowserPorts = <int>[3000, 5173, 8000, 8080];

/// The primary label for an open [BrowserTab]: its page title, its host, or
/// `'New tab'` when blank.
String browserTabTitle(BrowserTab tab) {
  if (tab.title.isNotEmpty) {
    return tab.title;
  }
  final host = browserHostOf(tab.url);
  return host ?? 'New tab';
}

/// The muted second line for [tab]: the clean, scheme-stripped URL, or
/// `'Start page'` for a blank tab — never the raw `about:blank`.
String browserTabSubtitle(BrowserTab tab) {
  final url = tab.url;
  if (url.isEmpty) {
    return 'Start page';
  }
  return formatBrowserDisplayUrl(url);
}

/// Compact display URL for Web Hub and Start Page rows: strips the scheme via
/// [formatBrowserDisplayUrl] and drops `.tunn` on single-label room nodes
/// (e.g. `workstation-a:5173/docs`), leaving multi-label or bare `.tunn`
/// hosts unchanged.
String formatCompactTunnUrl(String url) {
  final display = formatBrowserDisplayUrl(url);
  final nodeName = parseTunnNodeName(url);
  if (nodeName == null) {
    return display;
  }
  return display.replaceFirstMapped(
    RegExp(
      '(^|//|@)${RegExp.escape(nodeName)}' r'\.tunn(?=:|\?|#|/|$)',
      caseSensitive: false,
    ),
    (m) => '${m[1]}$nodeName',
  );
}

/// The body every browser bottom sheet shares: safe-area aware, a fixed
/// bottom inset, and (optionally) scrollable for short screens. The theme's
/// drag handle sits above it, so every sheet has the same grabber.
class BrowserSheetBody extends StatelessWidget {
  const BrowserSheetBody({
    required this.children,
    this.scrollable = false,
    super.key,
  });

  final List<Widget> children;
  final bool scrollable;

  @override
  Widget build(BuildContext context) {
    final column = Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [...children, const SizedBox(height: TunnSpace.sm)],
    );
    return SafeArea(
      child: scrollable ? SingleChildScrollView(child: column) : column,
    );
  }
}

/// The header row every browser sheet opens with: an optional leading well
/// or icon, the title (with an optional muted subtitle) and an optional
/// compact trailing action.
class BrowserSheetHeader extends StatelessWidget {
  const BrowserSheetHeader({
    required this.title,
    this.subtitle,
    this.leading,
    this.trailing,
    super.key,
  });

  final String title;
  final String? subtitle;
  final Widget? leading;
  final Widget? trailing;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final subtitle = this.subtitle;
    return Padding(
      padding: EdgeInsets.fromLTRB(
        TunnSpace.lg,
        0,
        trailing == null ? TunnSpace.lg : TunnSpace.sm,
        TunnSpace.md,
      ),
      child: Row(
        children: [
          if (leading != null) ...[
            leading!,
            const SizedBox(width: TunnSpace.md),
          ],
          Expanded(
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Text(
                  title,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: theme.textTheme.titleMedium,
                ),
                if (subtitle != null && subtitle.isNotEmpty)
                  Text(
                    subtitle,
                    maxLines: 1,
                    overflow: TextOverflow.ellipsis,
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: theme.colorScheme.onSurfaceVariant,
                    ),
                  ),
              ],
            ),
          ),
          ?trailing,
        ],
      ),
    );
  }
}

/// The remove background a swipe-left reveals behind a browser row.
class BrowserRemoveBackground extends StatelessWidget {
  const BrowserRemoveBackground({required this.alignment, super.key});

  final Alignment alignment;

  @override
  Widget build(BuildContext context) {
    final danger = Theme.of(context).colorScheme.error;
    return Container(
      alignment: alignment,
      padding: const EdgeInsets.symmetric(horizontal: TunnSpace.xl),
      decoration: BoxDecoration(
        color: danger.withValues(alpha: 0.16),
        borderRadius: BorderRadius.circular(TunnRadius.control),
      ),
      child: Icon(Icons.delete_outline_rounded, color: danger),
    );
  }
}

/// One pinned bookmark in the browser home/hub: its icon (the captured favicon
/// or a tonal monogram), its name over the display URL, and a quiet fullscreen
/// mark when it opens fullscreen. Tap to open, the pencil to edit (name / URL /
/// fullscreen), swipe left or tap the filled star to unpin.
enum _BookmarkMenuAction { resetHome, openNewTab, closeTab, edit, remove }

class BrowserBookmarkTile extends StatelessWidget {
  const BrowserBookmarkTile({
    required this.bookmark,
    required this.onTap,
    required this.onEdit,
    required this.onRemove,
    this.isLive = false,
    this.onCloseTab,
    this.onResetHome,
    this.onOpenInNewTab,
    this.subtitleOverride,
    super.key,
  });

  final BrowserBookmark bookmark;
  final VoidCallback onTap;
  final VoidCallback onEdit;
  final VoidCallback onRemove;
  final bool isLive;
  final VoidCallback? onCloseTab;
  final VoidCallback? onResetHome;
  final VoidCallback? onOpenInNewTab;
  final String? subtitleOverride;

  void _handleAction(_BookmarkMenuAction action) {
    switch (action) {
      case _BookmarkMenuAction.resetHome:
        onResetHome?.call();
      case _BookmarkMenuAction.openNewTab:
        onOpenInNewTab?.call();
      case _BookmarkMenuAction.closeTab:
        onCloseTab?.call();
      case _BookmarkMenuAction.edit:
        onEdit();
      case _BookmarkMenuAction.remove:
        onRemove();
    }
  }

  Future<void> _showLongPressMenu(BuildContext context) async {
    final action = await showModalBottomSheet<_BookmarkMenuAction>(
      context: context,
      showDragHandle: true,
      builder: (sheetContext) => BrowserSheetBody(
        children: [
          BrowserSheetHeader(
            leading: BrowserBookmarkIcon(
              name: bookmark.title,
              url: bookmark.url,
              iconDataUrl: bookmark.iconDataUrl,
              size: 40,
            ),
            title: bookmark.title,
            subtitle: formatBrowserDisplayUrl(bookmark.url),
          ),
          if (isLive && onResetHome != null)
            ListTile(
              leading: const Icon(Icons.home_outlined),
              title: const Text('Reset to home'),
              onTap: () => Navigator.of(
                sheetContext,
              ).pop(_BookmarkMenuAction.resetHome),
            ),
          if (onOpenInNewTab != null)
            ListTile(
              leading: const Icon(Icons.open_in_new_rounded),
              title: const Text('Open in new tab'),
              onTap: () => Navigator.of(
                sheetContext,
              ).pop(_BookmarkMenuAction.openNewTab),
            ),
          if (isLive && onCloseTab != null)
            ListTile(
              leading: const Icon(Icons.close_rounded),
              title: const Text('Close tab'),
              onTap: () => Navigator.of(
                sheetContext,
              ).pop(_BookmarkMenuAction.closeTab),
            ),
          ListTile(
            leading: const Icon(Icons.edit_outlined),
            title: const Text('Edit'),
            onTap: () =>
                Navigator.of(sheetContext).pop(_BookmarkMenuAction.edit),
          ),
          ListTile(
            leading: Icon(
              Icons.delete_outline_rounded,
              color: Theme.of(sheetContext).colorScheme.error,
            ),
            title: Text(
              'Remove',
              style: TextStyle(color: Theme.of(sheetContext).colorScheme.error),
            ),
            onTap: () =>
                Navigator.of(sheetContext).pop(_BookmarkMenuAction.remove),
          ),
        ],
      ),
    );
    if (action != null) {
      _handleAction(action);
    }
  }

  @override
  Widget build(BuildContext context) {
    final scheme = Theme.of(context).colorScheme;
    final Widget iconWidget = BrowserBookmarkIcon(
      name: bookmark.title,
      url: bookmark.url,
      iconDataUrl: bookmark.iconDataUrl,
      size: 36,
      highlightBorderColor: isLive ? scheme.primary : null,
    );
    final Widget leading = isLive
        ? SizedBox.square(
            dimension: 36,
            child: Stack(
              clipBehavior: Clip.none,
              children: [
                iconWidget,
                Positioned(
                  right: -2,
                  bottom: -2,
                  child: Container(
                    key: ValueKey('bookmark-active-dot:${bookmark.url}'),
                    width: 10,
                    height: 10,
                    decoration: BoxDecoration(
                      color: scheme.primary,
                      shape: BoxShape.circle,
                      border: Border.all(
                        color: scheme.surfaceContainerHighest,
                        width: 2,
                      ),
                    ),
                  ),
                ),
              ],
            ),
          )
        : iconWidget;

    final menuButton = PopupMenuButton<_BookmarkMenuAction>(
      key: ValueKey('bookmark-menu:${bookmark.url}'),
      tooltip: 'Bookmark options',
      icon: Icon(
        Icons.more_vert_rounded,
        size: 19,
        color: scheme.onSurfaceVariant,
      ),
      padding: EdgeInsets.zero,
      onSelected: _handleAction,
      itemBuilder: (context) => [
        if (isLive && onResetHome != null)
          const PopupMenuItem(
            value: _BookmarkMenuAction.resetHome,
            child: Text('Reset to home'),
          ),
        if (onOpenInNewTab != null)
          const PopupMenuItem(
            value: _BookmarkMenuAction.openNewTab,
            child: Text('Open in new tab'),
          ),
        if (isLive && onCloseTab != null)
          const PopupMenuItem(
            value: _BookmarkMenuAction.closeTab,
            child: Text('Close tab'),
          ),
        const PopupMenuItem(
          value: _BookmarkMenuAction.edit,
          child: Text('Edit'),
        ),
        PopupMenuItem(
          value: _BookmarkMenuAction.remove,
          child: Text('Remove', style: TextStyle(color: scheme.error)),
        ),
      ],
    );

    return Dismissible(
      key: ValueKey('bookmark-${bookmark.url}'),
      direction: DismissDirection.endToStart,
      onDismissed: (_) => onRemove(),
      background: const BrowserRemoveBackground(
        alignment: Alignment.centerRight,
      ),
      child: TunnListRow(
        onTap: onTap,
        onLongPress: () => _showLongPressMenu(context),
        leading: leading,
        title: bookmark.title,
        subtitle: subtitleOverride ?? formatBrowserDisplayUrl(bookmark.url),
        accessory: bookmark.standalone
            ? Tooltip(
                message: 'Opens fullscreen',
                child: Icon(
                  Icons.fullscreen_rounded,
                  key: ValueKey('bookmark-fullscreen-${bookmark.url}'),
                  size: 17,
                  color: scheme.onSurfaceVariant,
                ),
              )
            : null,
        trailing: [
          if (isLive && onCloseTab != null)
            TunnRowAction(
              key: ValueKey('bookmark-close-tab:${bookmark.url}'),
              tooltip: 'Close tab',
              icon: Icons.close_rounded,
              onPressed: onCloseTab,
            ),
          menuButton,
        ],
      ),
    );
  }
}

/// A bookmark's icon: the favicon captured when it was pinned, else a quiet
/// tonal monogram. The monogram borrows only a hue derived from the bookmark's
/// host — a soft wash on the panel under a light, desaturated first letter of
/// its name — so a list of bookmarks reads as part of the dark UI rather than
/// a strip of saturated badges. Both variants share the well radius and a
/// hairline edge.
class BrowserBookmarkIcon extends StatelessWidget {
  const BrowserBookmarkIcon({
    required this.name,
    required this.url,
    required this.size,
    this.iconDataUrl,
    this.highlightBorderColor,
    super.key,
  });

  final String name;
  final String url;
  final double size;
  final String? iconDataUrl;
  final Color? highlightBorderColor;

  @override
  Widget build(BuildContext context) {
    final radius = BorderRadius.circular(TunnRadius.well);
    final edge =
        highlightBorderColor?.withValues(alpha: 0.7) ??
        Theme.of(context).colorScheme.outlineVariant;
    final bytes = _decodeDataUrl(iconDataUrl);
    final Widget face = bytes != null
        ? ColoredBox(
            color: Theme.of(context).colorScheme.surfaceContainerHighest,
            child: Padding(
              // A favicon is drawn to its edges; a little inset keeps it from
              // touching the hairline frame.
              padding: EdgeInsets.all(size * 0.14),
              child: Image.memory(
                bytes,
                key: const ValueKey('bookmark-favicon'),
                fit: BoxFit.contain,
                gaplessPlayback: true,
                errorBuilder: (context, _, _) => _monogram(context),
              ),
            ),
          )
        : _monogram(context);
    return Container(
      width: size,
      height: size,
      foregroundDecoration: BoxDecoration(
        borderRadius: radius,
        border: Border.all(color: edge),
      ),
      child: ClipRRect(borderRadius: radius, child: face),
    );
  }

  Widget _monogram(BuildContext context) {
    final theme = Theme.of(context);
    final dark = theme.brightness == Brightness.dark;
    final hue = HSLColor.fromColor(
      _monogramAccent(browserHostOf(url) ?? url, theme.brightness),
    );
    final background = Color.alphaBlend(
      hue.toColor().withValues(alpha: dark ? 0.18 : 0.12),
      theme.colorScheme.surfaceContainerHighest,
    );
    final foreground = hue
        .withSaturation(math.min(hue.saturation, 0.5))
        .withLightness(dark ? 0.78 : 0.36)
        .toColor();
    final trimmed = name.trim();
    final label = trimmed.isEmpty
        ? '?'
        : String.fromCharCodes(trimmed.runes.take(1)).toUpperCase();
    return Container(
      key: const ValueKey('bookmark-monogram'),
      width: size,
      height: size,
      alignment: Alignment.center,
      color: background,
      child: Text(
        label,
        style: TextStyle(
          color: foreground,
          fontSize: size * 0.42,
          fontWeight: FontWeight.w600,
          height: 1,
        ),
      ),
    );
  }
}

/// What the bookmark edit sheet pops: the edited name, URL and fullscreen
/// setting.
class BrowserBookmarkDraft {
  const BrowserBookmarkDraft({
    required this.name,
    required this.url,
    required this.standalone,
  });

  final String name;
  final String url;
  final bool standalone;
}

/// The bookmark edit sheet: an icon preview, the `Name` and `URL` fields, and
/// the `Fullscreen` switch. Pops a [BrowserBookmarkDraft] on save, or null when
/// cancelled.
class BrowserBookmarkEditSheet extends StatefulWidget {
  const BrowserBookmarkEditSheet({required this.bookmark, super.key});

  final BrowserBookmark bookmark;

  @override
  State<BrowserBookmarkEditSheet> createState() =>
      _BrowserBookmarkEditSheetState();
}

class _BrowserBookmarkEditSheetState extends State<BrowserBookmarkEditSheet> {
  late final TextEditingController _name = TextEditingController(
    text: widget.bookmark.title,
  );
  late final TextEditingController _url = TextEditingController(
    text: widget.bookmark.url,
  );
  late bool _standalone = widget.bookmark.standalone;

  @override
  void dispose() {
    _name.dispose();
    _url.dispose();
    super.dispose();
  }

  bool get _canSave => _url.text.trim().isNotEmpty;

  void _save() {
    if (!_canSave) {
      return;
    }
    Navigator.of(context).pop(
      BrowserBookmarkDraft(
        name: _name.text.trim(),
        url: _url.text.trim(),
        standalone: _standalone,
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final labelStyle = theme.textTheme.labelMedium?.copyWith(
      color: scheme.onSurfaceVariant,
    );
    final url = _url.text.trim();
    return BrowserSheetBody(
      scrollable: true,
      children: [
        // The header previews the row: the monogram follows the name as it is
        // typed, next to the address it will open.
        BrowserSheetHeader(
          leading: BrowserBookmarkIcon(
            name: _name.text,
            url: url,
            iconDataUrl: widget.bookmark.iconDataUrl,
            size: 44,
          ),
          title: 'Edit bookmark',
          subtitle: url.isEmpty ? null : formatBrowserDisplayUrl(url),
        ),
        Padding(
          padding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              Text('Name', style: labelStyle),
              const SizedBox(height: TunnSpace.sm),
              TextField(
                key: const ValueKey('bookmark-edit-name'),
                controller: _name,
                textInputAction: TextInputAction.next,
                autocorrect: false,
                onChanged: (_) => setState(() {}),
                decoration: const InputDecoration(hintText: 'Bookmark name'),
              ),
              const SizedBox(height: TunnSpace.lg),
              Text('URL', style: labelStyle),
              const SizedBox(height: TunnSpace.sm),
              TextField(
                key: const ValueKey('bookmark-edit-url'),
                controller: _url,
                keyboardType: TextInputType.url,
                textInputAction: TextInputAction.done,
                autocorrect: false,
                enableSuggestions: false,
                onChanged: (_) => setState(() {}),
                onSubmitted: (_) => _save(),
                decoration: const InputDecoration(
                  hintText: 'http://laptop.tunn:3000',
                ),
              ),
              const SizedBox(height: TunnSpace.lg),
              // The switch lives in the same bordered surface as the fields,
              // so the form reads as one group of settings.
              Material(
                color: theme.inputDecorationTheme.fillColor,
                shape: RoundedRectangleBorder(
                  borderRadius: BorderRadius.circular(TunnRadius.control),
                  side: BorderSide(color: scheme.outlineVariant),
                ),
                clipBehavior: Clip.antiAlias,
                child: SwitchListTile(
                  key: const ValueKey('bookmark-edit-fullscreen'),
                  contentPadding: const EdgeInsets.only(
                    left: TunnSpace.md + 2,
                    right: TunnSpace.sm,
                  ),
                  shape: RoundedRectangleBorder(
                    borderRadius: BorderRadius.circular(TunnRadius.control),
                  ),
                  value: _standalone,
                  onChanged: (value) => setState(() => _standalone = value),
                  title: Text(
                    'Fullscreen',
                    style: theme.textTheme.bodyLarge?.copyWith(fontSize: 15),
                  ),
                  subtitle: Text(
                    'Open without the address bar; the toolbar stays',
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: scheme.onSurfaceVariant,
                    ),
                  ),
                ),
              ),
              const SizedBox(height: TunnSpace.xl),
              Row(
                children: [
                  Expanded(
                    child: OutlinedButton(
                      onPressed: () => Navigator.of(context).pop(),
                      child: const Text('Cancel'),
                    ),
                  ),
                  const SizedBox(width: TunnSpace.md),
                  Expanded(
                    child: FilledButton(
                      key: const ValueKey('bookmark-edit-save'),
                      onPressed: _canSave ? _save : null,
                      style: FilledButton.styleFrom(
                        minimumSize: const Size.fromHeight(48),
                      ),
                      child: const Text('Save'),
                    ),
                  ),
                ],
              ),
              const SizedBox(height: TunnSpace.sm),
            ],
          ),
        ),
      ],
    );
  }
}

/// Shows the bookmark edit sheet for [bookmark] and resolves with the saved
/// [BrowserBookmarkDraft], or null when cancelled.
Future<BrowserBookmarkDraft?> showBrowserBookmarkEditSheet(
  BuildContext context, {
  required BrowserBookmark bookmark,
}) {
  return showModalBottomSheet<BrowserBookmarkDraft>(
    context: context,
    showDragHandle: true,
    isScrollControlled: true,
    builder: (context) => Padding(
      padding: EdgeInsets.only(
        bottom: MediaQuery.viewInsetsOf(context).bottom,
      ),
      child: BrowserBookmarkEditSheet(bookmark: bookmark),
    ),
  );
}

/// Opens the bookmark edit sheet for [bookmark] and writes the edited values
/// back to [workspace] in place.
Future<void> editBrowserBookmark(
  BuildContext context, {
  required BrowserWorkspaceController workspace,
  required BrowserBookmark bookmark,
}) async {
  final draft = await showBrowserBookmarkEditSheet(
    context,
    bookmark: bookmark,
  );
  if (draft == null) {
    return;
  }
  await workspace.updateBookmark(
    bookmark.url,
    title: draft.name,
    newUrl: draft.url,
    standalone: draft.standalone,
  );
}

/// One recent URL in the browser home/hub: tap to open, swipe left or tap the
/// close icon to drop it.
class BrowserRecentTile extends StatelessWidget {
  const BrowserRecentTile({
    required this.url,
    required this.onTap,
    required this.onRemove,
    this.titleOverride,
    super.key,
  });

  final String url;
  final VoidCallback onTap;
  final VoidCallback onRemove;
  final String? titleOverride;

  @override
  Widget build(BuildContext context) {
    return Dismissible(
      key: ValueKey('recent-$url'),
      direction: DismissDirection.endToStart,
      onDismissed: (_) => onRemove(),
      background: const BrowserRemoveBackground(
        alignment: Alignment.centerRight,
      ),
      child: TunnListRow(
        onTap: onTap,
        leading: TunnIconWell.icon(Icons.history_rounded),
        // The clean host form, so the list is not cluttered with schemes.
        title: titleOverride ?? formatBrowserDisplayUrl(url),
        trailing: [
          TunnRowAction(
            tooltip: 'Remove recent',
            icon: Icons.close_rounded,
            onPressed: onRemove,
          ),
        ],
      ),
    );
  }
}

/// The port picker for one node: quick chips plus a custom port field. Pops the
/// chosen port, or null when dismissed.
class BrowserPortSheet extends StatefulWidget {
  const BrowserPortSheet({
    required this.node,
    required this.ports,
    super.key,
  });

  final RoomNode node;
  final List<int> ports;

  @override
  State<BrowserPortSheet> createState() => _BrowserPortSheetState();
}

class _BrowserPortSheetState extends State<BrowserPortSheet> {
  final TextEditingController _portController = TextEditingController();

  @override
  void dispose() {
    _portController.dispose();
    super.dispose();
  }

  void _submitCustom() {
    final port = int.tryParse(_portController.text.trim());
    if (port == null || port <= 0 || port > 65535) {
      return;
    }
    Navigator.of(context).pop(port);
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final muted = theme.colorScheme.onSurfaceVariant;
    return BrowserSheetBody(
      children: [
        BrowserSheetHeader(
          leading: TunnIconWell.icon(Icons.computer_rounded),
          title: widget.node.name,
          subtitle: 'Opens http://${widget.node.name}.tunn:<port>',
        ),
        Padding(
          padding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              Text('Common ports', style: theme.textTheme.labelMedium),
              const SizedBox(height: TunnSpace.sm),
              Wrap(
                spacing: TunnSpace.sm,
                runSpacing: TunnSpace.sm,
                children: [
                  for (final port in widget.ports)
                    ActionChip(
                      label: Text('$port'),
                      onPressed: () => Navigator.of(context).pop(port),
                    ),
                ],
              ),
              const SizedBox(height: TunnSpace.lg),
              Text(
                'Custom port',
                style: theme.textTheme.labelMedium?.copyWith(color: muted),
              ),
              const SizedBox(height: TunnSpace.sm),
              Row(
                children: [
                  Expanded(
                    child: TextField(
                      controller: _portController,
                      keyboardType: TextInputType.number,
                      textInputAction: TextInputAction.go,
                      onSubmitted: (_) => _submitCustom(),
                      decoration: const InputDecoration(hintText: 'e.g. 4321'),
                    ),
                  ),
                  const SizedBox(width: TunnSpace.sm),
                  FilledButton(
                    onPressed: _submitCustom,
                    style: FilledButton.styleFrom(
                      minimumSize: const Size(72, 46),
                    ),
                    child: const Text('Open'),
                  ),
                ],
              ),
              const SizedBox(height: TunnSpace.sm),
            ],
          ),
        ),
      ],
    );
  }
}

/// Shows the port picker for [node] and resolves with the chosen port, or null.
Future<int?> showBrowserPortSheet(
  BuildContext context, {
  required RoomNode node,
  required List<int> ports,
}) {
  return showModalBottomSheet<int>(
    context: context,
    isScrollControlled: true,
    showDragHandle: true,
    // Flutter's modal bottom sheet does not apply viewInsets on its own, so
    // pad by the keyboard height to keep the custom-port field above it.
    builder: (context) => Padding(
      padding: EdgeInsets.only(
        bottom: MediaQuery.viewInsetsOf(context).bottom,
      ),
      child: BrowserPortSheet(node: node, ports: ports),
    ),
  );
}

/// The decoded bytes per bookmark icon `data:` URI, so a rebuilt row hands
/// [Image.memory] the same buffer and hits the image cache instead of decoding
/// the icon again. Bounded: cleared once it outgrows [_decodedIconCacheSize].
final Map<String, Uint8List?> _decodedIcons = <String, Uint8List?>{};
const int _decodedIconCacheSize = 64;

/// The bytes behind a `data:` URI icon, or null when it is missing, blank, or
/// not a decodable data URI.
Uint8List? _decodeDataUrl(String? dataUrl) {
  if (dataUrl == null || dataUrl.trim().isEmpty) {
    return null;
  }
  if (_decodedIcons.containsKey(dataUrl)) {
    return _decodedIcons[dataUrl];
  }
  Uint8List? bytes;
  try {
    final decoded = Uri.tryParse(dataUrl)?.data?.contentAsBytes();
    bytes = decoded == null || decoded.isEmpty ? null : decoded;
  } catch (_) {
    bytes = null;
  }
  if (_decodedIcons.length >= _decodedIconCacheSize) {
    _decodedIcons.clear();
  }
  return _decodedIcons[dataUrl] = bytes;
}

/// A stable hue for a bookmark's monogram, derived from [seed] (its host, so a
/// rename keeps the colour) and tuned for the active brightness.
Color _monogramAccent(String seed, Brightness brightness) {
  final sum = seed.codeUnits.fold<int>(0, (acc, unit) => acc + unit);
  final hue = (sum * 37) % 360;
  return HSLColor.fromAHSL(
    1,
    hue.toDouble(),
    0.5,
    brightness == Brightness.dark ? 0.42 : 0.62,
  ).toColor();
}
