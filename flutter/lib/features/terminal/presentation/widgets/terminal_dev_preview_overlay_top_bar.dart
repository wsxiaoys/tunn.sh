part of 'terminal_dev_preview_overlay.dart';

class _DevPreviewTopBar extends StatelessWidget {
  const _DevPreviewTopBar({
    required this.session,
    required this.palette,
    required this.brightness,
    required this.editingUrl,
    required this.urlController,
    required this.urlFocusNode,
    required this.onTapPill,
    required this.onSubmitUrl,
    required this.onCancelUrlEdit,
    required this.onBack,
    required this.onReload,
    required this.onBookmark,
    required this.isBookmarked,
    required this.rewriteHostActive,
    required this.onOptions,
    required this.onFloat,
  });

  final TerminalDevPreviewSession session;
  final AppPalette palette;
  final Brightness brightness;
  final bool editingUrl;
  final TextEditingController urlController;
  final FocusNode urlFocusNode;
  final VoidCallback onTapPill;
  final ValueChanged<String> onSubmitUrl;
  final VoidCallback onCancelUrlEdit;
  final VoidCallback? onBack;
  final VoidCallback? onReload;
  final VoidCallback? onBookmark;
  final bool isBookmarked;
  final bool rewriteHostActive;
  final VoidCallback? onOptions;
  final VoidCallback? onFloat;

  @override
  Widget build(BuildContext context) {
    final panel = palette.panelFor(brightness);
    final panelElevated = palette.panelElevatedFor(brightness);
    final hairline = palette.hairlineFor(brightness);
    final border = palette.borderFor(brightness);
    final accent = palette.accentFor(brightness);
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);

    return DecoratedBox(
      decoration: BoxDecoration(
        color: panel,
        border: Border(bottom: BorderSide(color: hairline)),
      ),
      child: SafeArea(
        bottom: false,
        child: SizedBox(
          height: 46,
          child: Padding(
            padding: const EdgeInsets.fromLTRB(6, 0, 10, 0),
            child: Row(
              children: [
                _TopBarIconButton(
                  buttonKey: TerminalDevPreviewOverlay.backButtonKey,
                  icon: Icons.arrow_back_rounded,
                  tooltip: 'Back',
                  color: foreground,
                  onPressed: onBack,
                ),
                const SizedBox(width: 4),
                Expanded(
                  child: editingUrl
                      ? Container(
                          height: 30,
                          padding: const EdgeInsets.only(left: 10, right: 4),
                          decoration: BoxDecoration(
                            color: panelElevated,
                            borderRadius: BorderRadius.circular(14),
                            border: Border.all(color: accent),
                          ),
                          child: Row(
                            children: [
                              Expanded(
                                child: TextField(
                                  key: TerminalDevPreviewOverlay.urlInputKey,
                                  controller: urlController,
                                  focusNode: urlFocusNode,
                                  keyboardType: TextInputType.url,
                                  textInputAction: TextInputAction.go,
                                  autocorrect: false,
                                  enableSuggestions: false,
                                  maxLines: 1,
                                  onSubmitted: onSubmitUrl,
                                  style: TextStyle(
                                    fontFamily: kMonospaceFontFamily,
                                    fontSize: 12,
                                    color: foreground,
                                  ),
                                  decoration: InputDecoration(
                                    isDense: true,
                                    border: InputBorder.none,
                                    enabledBorder: InputBorder.none,
                                    focusedBorder: InputBorder.none,
                                    contentPadding: EdgeInsets.zero,
                                    hintText: '${session.nodeName}:<port>',
                                    hintStyle: TextStyle(
                                      fontFamily: kMonospaceFontFamily,
                                      fontSize: 12,
                                      color: muted,
                                    ),
                                  ),
                                ),
                              ),
                              InkResponse(
                                key: TerminalDevPreviewOverlay.urlCancelKey,
                                onTap: onCancelUrlEdit,
                                radius: 14,
                                child: SizedBox(
                                  width: 24,
                                  height: 24,
                                  child: Icon(
                                    Icons.close_rounded,
                                    size: 15,
                                    color: muted,
                                  ),
                                ),
                              ),
                            ],
                          ),
                        )
                      : Align(
                          alignment: Alignment.centerLeft,
                          child: GestureDetector(
                            onTap: onTapPill,
                            child: Container(
                              key: TerminalDevPreviewOverlay.pillKey,
                              padding: const EdgeInsets.symmetric(
                                horizontal: 10,
                                vertical: 5,
                              ),
                              decoration: BoxDecoration(
                                color: panelElevated,
                                borderRadius: BorderRadius.circular(14),
                                border: Border.all(color: border),
                              ),
                              child: Row(
                                mainAxisSize: MainAxisSize.min,
                                children: [
                                  Container(
                                    width: 7,
                                    height: 7,
                                    decoration: BoxDecoration(
                                      color: session.hmrConnected
                                          ? palette.success
                                          : palette.warningFor(brightness),
                                      shape: BoxShape.circle,
                                    ),
                                  ),
                                  const SizedBox(width: 7),
                                  Flexible(
                                    child: Text(
                                      '${session.nodeName}:${session.port}',
                                      maxLines: 1,
                                      overflow: TextOverflow.ellipsis,
                                      style: TextStyle(
                                        fontFamily: kMonospaceFontFamily,
                                        fontSize: 12,
                                        fontWeight: FontWeight.w600,
                                        color: foreground,
                                      ),
                                    ),
                                  ),
                                ],
                              ),
                            ),
                          ),
                        ),
                ),
                const SizedBox(width: 6),
                _TopBarIconButton(
                  buttonKey: TerminalDevPreviewOverlay.reloadButtonKey,
                  icon: Icons.refresh_rounded,
                  tooltip: 'Reload preview',
                  color: muted,
                  onPressed: onReload,
                ),
                _TopBarIconButton(
                  buttonKey: TerminalDevPreviewOverlay.bookmarkButtonKey,
                  icon: isBookmarked
                      ? Icons.star_rounded
                      : Icons.star_outline_rounded,
                  tooltip: isBookmarked ? 'Bookmarked' : 'Bookmark',
                  color: isBookmarked
                      ? palette.accentFor(brightness)
                      : muted,
                  onPressed: onBookmark,
                ),
                _TopBarIconButton(
                  buttonKey: TerminalDevPreviewOverlay.optionsButtonKey,
                  icon: Icons.tune_rounded,
                  tooltip: 'Preview options',
                  color: rewriteHostActive ? accent : muted,
                  onPressed: onOptions,
                ),
                // Plugs into #756 `TerminalFloatingDock` and preserves the
                // WebView bridge and session state across float/restore.
                _TopBarIconButton(
                  buttonKey: TerminalDevPreviewOverlay.floatButtonKey,
                  icon: Icons.picture_in_picture_alt_rounded,
                  tooltip: 'Minimize to floating window',
                  color: muted,
                  onPressed: onFloat,
                ),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

class _TopBarIconButton extends StatelessWidget {
  const _TopBarIconButton({
    required this.buttonKey,
    required this.icon,
    required this.tooltip,
    required this.color,
    required this.onPressed,
  });

  final Key buttonKey;
  final IconData icon;
  final String tooltip;
  final Color color;
  final VoidCallback? onPressed;

  @override
  Widget build(BuildContext context) {
    return Tooltip(
      message: tooltip,
      child: InkResponse(
        key: buttonKey,
        onTap: onPressed,
        radius: 18,
        child: SizedBox(
          width: 34,
          height: 34,
          child: Icon(icon, size: 19, color: color),
        ),
      ),
    );
  }
}

/// Floating top-center hint pill shown while explicit Element Picker mode is
/// active.
class _ElementPickerHintPill extends StatelessWidget {
  const _ElementPickerHintPill({
    required this.palette,
    required this.brightness,
    required this.onDone,
  });

  final AppPalette palette;
  final Brightness brightness;
  final VoidCallback onDone;

  @override
  Widget build(BuildContext context) {
    final dark = brightness == Brightness.dark;
    final surface = palette.panelElevatedFor(brightness);
    final accent = palette.accentFor(brightness);
    final foreground = palette.foregroundFor(brightness);

    return DecoratedBox(
      decoration: BoxDecoration(
        borderRadius: BorderRadius.circular(20),
        boxShadow: [
          BoxShadow(
            color: Colors.black.withValues(alpha: dark ? 0.48 : 0.16),
            blurRadius: 16,
            offset: const Offset(0, 6),
          ),
        ],
      ),
      child: Material(
        color: surface,
        borderRadius: BorderRadius.circular(20),
        child: Container(
          padding: const EdgeInsets.fromLTRB(12, 7, 8, 7),
          decoration: BoxDecoration(
            borderRadius: BorderRadius.circular(20),
            border: Border.all(color: accent.withValues(alpha: 0.65)),
          ),
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              Icon(Icons.ads_click_rounded, size: 15, color: accent),
              const SizedBox(width: 7),
              Flexible(
                child: Text(
                  'Select an element to comment',
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: TextStyle(
                    fontSize: 12,
                    fontWeight: FontWeight.w700,
                    color: foreground,
                  ),
                ),
              ),
              const SizedBox(width: 8),
              InkWell(
                onTap: onDone,
                borderRadius: BorderRadius.circular(12),
                child: Container(
                  padding: const EdgeInsets.symmetric(
                    horizontal: 8,
                    vertical: 3,
                  ),
                  decoration: BoxDecoration(
                    color: accent.withValues(alpha: dark ? 0.2 : 0.12),
                    borderRadius: BorderRadius.circular(12),
                  ),
                  child: Row(
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      Text(
                        'Done',
                        style: TextStyle(
                          fontSize: 11,
                          fontWeight: FontWeight.w700,
                          color: accent,
                        ),
                      ),
                      const SizedBox(width: 3),
                      Icon(Icons.close_rounded, size: 13, color: accent),
                    ],
                  ),
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}
