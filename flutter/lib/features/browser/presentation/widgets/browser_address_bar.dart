import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/features/browser/presentation/browser_address_suggestions.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';

/// Shared height for both the read-only display and the focused editing field,
/// so the bar does not jump when it gains focus, gains text, or is cleared.
const double _addressBarHeight = 40;

/// The editable address bar.
///
/// While it is blurred it renders as a read-only, input-styled display of the
/// current address in its clean host form ([formatBrowserDisplayUrl]) that
/// ellipsizes at the right edge instead of hard-clipping mid-character; tapping
/// it focuses the bar. While it is focused it becomes the editable field
/// showing the full URL, with a clear button, so the whole bar is available for
/// typing.
///
/// Its leading icon says where the current URL points: the room tunnel
/// (`*.tunn`), a secure public site (`https://`), or the open web.
class BrowserAddressBar extends StatelessWidget {
  const BrowserAddressBar({
    required this.controller,
    required this.focusNode,
    required this.url,
    required this.accent,
    required this.editing,
    required this.onTap,
    required this.onSubmitted,
    required this.onChanged,
    this.rewriteHostActive = false,
    this.exitNodeName,
    this.onTapExitBadge,
    super.key,
  });

  final TextEditingController controller;
  final FocusNode focusNode;
  final String url;
  final Color accent;

  /// Whether the bar is in its editable form (the page drives this, because the
  /// field's focus node is not attached while the read-only display shows).
  final bool editing;

  /// Whether "Rewrite Host to localhost" is active for the current page, so
  /// the read-only capsule displays a compact `localhost` badge.
  final bool rewriteHostActive;

  /// Active exit node name for public (non-`*.tunn`) URLs, or null when off.
  final String? exitNodeName;

  /// Called when the user taps the exit badge in the read-only display bar.
  final VoidCallback? onTapExitBadge;

  /// Enters the editable form (tapping the read-only display).
  final VoidCallback onTap;
  final ValueChanged<String> onSubmitted;

  /// Called when the user edits the field (never for a programmatic swap), so
  /// the page can start filtering the suggestions.
  final ValueChanged<String> onChanged;

  bool get _isTunnel {
    final host = browserHostOf(url);
    return host != null && host.endsWith('.tunn');
  }

  IconData get _prefixIcon {
    if (_isTunnel) {
      return Icons.vpn_lock_rounded;
    }
    if (url.toLowerCase().startsWith('https://')) {
      return Icons.lock_outline_rounded;
    }
    return Icons.language_rounded;
  }

  @override
  Widget build(BuildContext context) {
    // Rebuild on the text change, so the read-only display keeps in step with
    // the active tab (and the clear button appears only while there is
    // something to clear — a `SizedBox.shrink()` would still reserve the suffix
    // constraint's width, which would keep clipping the port).
    return ListenableBuilder(
      listenable: controller,
      builder: (context, _) {
        return Padding(
          padding: const EdgeInsets.symmetric(vertical: 4),
          child: editing ? _editableField(context) : _displayField(context),
        );
      },
    );
  }

  /// The editing form: the full URL with a clear button, on the same filled
  /// capsule as the display (the accent focus ring is the only change), tall
  /// enough that the iOS selection handles stay clear of the border.
  Widget _editableField(BuildContext context) {
    final theme = Theme.of(context);
    return SizedBox(
      height: _addressBarHeight,
      child: TextField(
        key: const ValueKey('address-field'),
        controller: controller,
        focusNode: focusNode,
        // The field is only built once the user asks to edit, so it takes focus
        // itself; the page's focus listener then selects the whole URL.
        autofocus: true,
        keyboardType: TextInputType.url,
        textInputAction: TextInputAction.go,
        textAlignVertical: TextAlignVertical.center,
        autocorrect: false,
        enableSuggestions: false,
        onChanged: onChanged,
        onSubmitted: onSubmitted,
        style: _addressTextStyle(theme),
        decoration: InputDecoration(
          isDense: true,
          filled: true,
          fillColor: theme.colorScheme.surfaceContainerHighest,
          contentPadding: const EdgeInsets.symmetric(
            horizontal: TunnSpace.md,
            vertical: 8,
          ),
          hintText: 'laptop:8080',
          prefixIcon: Icon(
            _prefixIcon,
            size: 18,
            color: _isTunnel ? accent : null,
          ),
          prefixIconConstraints: const BoxConstraints(
            minWidth: 38,
            maxHeight: _addressBarHeight,
          ),
          enabledBorder: OutlineInputBorder(
            borderRadius: BorderRadius.circular(TunnRadius.control),
            borderSide: BorderSide.none,
          ),
          suffixIcon: controller.text.isEmpty
              ? null
              : IconButton(
                  tooltip: 'Clear',
                  padding: EdgeInsets.zero,
                  constraints: const BoxConstraints(
                    minWidth: 38,
                    minHeight: 38,
                    maxHeight: _addressBarHeight,
                  ),
                  style: const ButtonStyle(
                    tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  ),
                  icon: const Icon(Icons.cancel_rounded, size: 18),
                  onPressed: () {
                    controller.clear();
                    focusNode.requestFocus();
                  },
                ),
          suffixIconConstraints: const BoxConstraints(
            minWidth: 38,
            maxHeight: _addressBarHeight,
          ),
        ),
      ),
    );
  }

  /// The address text style shared by the display and the editing field, so
  /// the URL does not jump size when the bar is focused.
  static TextStyle? _addressTextStyle(ThemeData theme) =>
      theme.textTheme.bodyLarge?.copyWith(fontSize: 15, height: 1.3);

  /// The read-only form: the address on a single line, on a filled capsule
  /// (the same surface as the editing field). The line ellipsizes so
  /// `host.tunn:port` never reads as a clipped half-glyph on a narrow phone.
  /// Tapping it opens the editor.
  Widget _displayField(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final text = controller.text;
    final style = _addressTextStyle(theme);
    return Material(
      key: const ValueKey('address-display'),
      color: scheme.surfaceContainerHighest,
      borderRadius: BorderRadius.circular(TunnRadius.control),
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: onTap,
        child: Container(
          height: _addressBarHeight,
          padding: const EdgeInsets.symmetric(horizontal: TunnSpace.md),
          child: Row(
            children: [
              Icon(
                _prefixIcon,
                size: 18,
                color: _isTunnel ? accent : scheme.onSurfaceVariant,
              ),
              const SizedBox(width: TunnSpace.sm),
              Expanded(
                child: text.isEmpty
                    ? Text(
                        'laptop:8080',
                        key: const ValueKey('address-display-hint'),
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: style?.copyWith(color: scheme.onSurfaceVariant),
                      )
                    : Text(
                        text,
                        key: const ValueKey('address-display-text'),
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: style,
                      ),
              ),
              if (rewriteHostActive) ...[
                const SizedBox(width: TunnSpace.xs),
                Container(
                  key: const ValueKey('address-bar-rewrite-host-badge'),
                  padding: const EdgeInsets.symmetric(
                    horizontal: 6,
                    vertical: 2,
                  ),
                  decoration: BoxDecoration(
                    color: accent.withValues(alpha: 0.14),
                    borderRadius: BorderRadius.circular(6),
                  ),
                  child: Text(
                    'localhost',
                    style: theme.textTheme.labelSmall?.copyWith(
                      color: accent,
                      fontSize: 11,
                      fontWeight: FontWeight.w600,
                      height: 1.2,
                    ),
                  ),
                ),
              ] else if (!_isTunnel &&
                  url.isNotEmpty &&
                  onTapExitBadge != null) ...[
                const SizedBox(width: TunnSpace.xs),
                Builder(
                  builder: (context) {
                    final exitActive =
                        exitNodeName != null && exitNodeName!.isNotEmpty;
                    return GestureDetector(
                      behavior: HitTestBehavior.opaque,
                      onTap: onTapExitBadge,
                      child: Container(
                        key: const ValueKey('address-bar-exit-badge'),
                        constraints: const BoxConstraints(maxWidth: 112),
                        padding: const EdgeInsets.symmetric(
                          horizontal: 7,
                          vertical: 2,
                        ),
                        decoration: BoxDecoration(
                          color: exitActive
                              ? scheme.onSurface.withValues(alpha: 0.07)
                              : scheme.surfaceContainerHigh,
                          borderRadius: BorderRadius.circular(6),
                          border: Border.all(color: scheme.outlineVariant),
                        ),
                        child: Row(
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            if (exitActive) ...[
                              Container(
                                width: 6,
                                height: 6,
                                decoration: BoxDecoration(
                                  color: accent.withValues(alpha: 0.85),
                                  shape: BoxShape.circle,
                                ),
                              ),
                              const SizedBox(width: 5),
                            ] else ...[
                              Icon(
                                Icons.outbound_rounded,
                                size: 12,
                                color: scheme.onSurfaceVariant,
                              ),
                              const SizedBox(width: 3),
                            ],
                            Flexible(
                              child: Text(
                                exitActive ? exitNodeName! : 'Exit',
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: theme.textTheme.labelSmall?.copyWith(
                                  color: exitActive
                                      ? scheme.onSurface
                                      : scheme.onSurfaceVariant,
                                  fontSize: 11,
                                  fontWeight: FontWeight.w500,
                                  height: 1.2,
                                ),
                              ),
                            ),
                          ],
                        ),
                      ),
                    );
                  },
                ),
              ],
            ],
          ),
        ),
      ),
    );
  }
}

/// The address bar's autocomplete dropdown: the ranked suggestions, each a
/// compact two-line row (an icon for its source, a primary line, a secondary
/// line). Tapping a row calls [onSelect].
class BrowserAddressSuggestionsList extends StatelessWidget {
  const BrowserAddressSuggestionsList({
    required this.suggestions,
    required this.onSelect,
    super.key,
  });

  final List<BrowserAddressSuggestion> suggestions;
  final ValueChanged<BrowserAddressSuggestion> onSelect;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    // A sheet dropped from the top bar: the sheet surface, rounded at the
    // bottom with the sheets' radius, over the scrim.
    return Material(
      color: theme.colorScheme.surfaceContainerHigh,
      shape: const RoundedRectangleBorder(
        borderRadius: BorderRadius.vertical(bottom: Radius.circular(16)),
      ),
      clipBehavior: Clip.antiAlias,
      child: ConstrainedBox(
        constraints: const BoxConstraints(maxHeight: 320),
        child: ListView(
          shrinkWrap: true,
          padding: const EdgeInsets.symmetric(vertical: TunnSpace.xs),
          children: [
            for (final suggestion in suggestions)
              ListTile(
                key: ValueKey(
                  'suggestion-${suggestion.kind.name}-${suggestion.url}',
                ),
                minTileHeight: 56,
                contentPadding: const EdgeInsets.symmetric(
                  horizontal: TunnSpace.lg,
                ),
                horizontalTitleGap: TunnSpace.md,
                leading: TunnIconWell.icon(_iconFor(suggestion.kind), size: 32),
                title: Text(
                  suggestion.title,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: theme.textTheme.bodyLarge?.copyWith(fontSize: 15),
                ),
                subtitle: Text(
                  suggestion.subtitle,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: theme.textTheme.bodySmall?.copyWith(
                    color: theme.colorScheme.onSurfaceVariant,
                  ),
                ),
                onTap: () => onSelect(suggestion),
              ),
          ],
        ),
      ),
    );
  }

  static IconData _iconFor(BrowserSuggestionKind kind) {
    switch (kind) {
      case BrowserSuggestionKind.bookmark:
        return Icons.star_rounded;
      case BrowserSuggestionKind.recent:
        return Icons.history_rounded;
      case BrowserSuggestionKind.node:
        return Icons.vpn_lock_rounded;
    }
  }
}
