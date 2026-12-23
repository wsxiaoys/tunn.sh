import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/shell_layout_class.dart';

/// Widget key placed on the wide dialog surface rendered by
/// [showTunnAdaptiveSheet].
const Key kAdaptiveDialogSurfaceKey = ValueKey('tunn-adaptive-sheet-dialog');

/// Widget key placed on the wide right-drawer surface rendered by
/// [showTunnAdaptiveSheet].
const Key kAdaptiveRightDrawerSurfaceKey = ValueKey(
  'tunn-adaptive-sheet-right-drawer',
);

/// Wide presentation style used by [showTunnAdaptiveSheet] when the current
/// shell layout uses floating tablet modals.
enum AdaptiveWidePresentation {
  /// Centered floating dialog with fade + subtle scale transition.
  dialog,

  /// Full-height right-edge drawer with slide-in transition.
  rightDrawer,
}

/// Returns true when the current layout class uses floating wide/tablet
/// modal presentation (centered dialog or right drawer) instead of a mobile
/// bottom sheet.
bool isAdaptiveSheetWide(BuildContext context) =>
    shellLayoutClassOf(context).usesFloatingModals;

/// Presents a modal sheet that adapts cleanly between narrow/mobile viewports
/// (`showModalBottomSheet`) and wide/tablet viewports (`showGeneralDialog` as
/// a centered macOS-style dialog or right-edge drawer).
Future<T?> showTunnAdaptiveSheet<T>({
  required BuildContext context,
  required WidgetBuilder builder,

  /// Optional compact/mobile builder when the bottom-sheet chrome must differ
  /// from the floating wide dialog body.
  WidgetBuilder? compactBuilder,
  AdaptiveWidePresentation widePresentation = AdaptiveWidePresentation.dialog,
  double maxWidth = 480,
  double? maxHeight,
  double drawerWidth = 420,
  bool isScrollControlled = true,
  bool useSafeArea = true,
  bool? showDragHandle,
  bool isDismissible = true,
  bool enableDrag = true,
  bool? useRootNavigator,
  Color? backgroundColor,
  ShapeBorder? shape,
  String? barrierLabel,
  Key? wideSurfaceKey,
}) {
  if (!isAdaptiveSheetWide(context)) {
    return showModalBottomSheet<T>(
      context: context,
      builder: compactBuilder ?? builder,
      isScrollControlled: isScrollControlled,
      useSafeArea: useSafeArea,
      useRootNavigator: useRootNavigator ?? false,
      showDragHandle: showDragHandle,
      isDismissible: isDismissible,
      enableDrag: enableDrag,
      backgroundColor: backgroundColor,
      shape: shape,
    );
  }

  final resolvedBarrierLabel =
      barrierLabel ??
      MaterialLocalizations.of(context).modalBarrierDismissLabel;

  switch (widePresentation) {
    case AdaptiveWidePresentation.dialog:
      return showGeneralDialog<T>(
        context: context,
        useRootNavigator: useRootNavigator ?? true,
        barrierDismissible: isDismissible,
        barrierLabel: resolvedBarrierLabel,
        barrierColor: Colors.black.withValues(alpha: 0.42),
        transitionDuration: const Duration(milliseconds: 180),
        pageBuilder: (dialogContext, _, _) {
          final theme = Theme.of(dialogContext);
          final dark = theme.brightness == Brightness.dark;
          final size = MediaQuery.sizeOf(dialogContext);
          final resolvedMaxHeight = maxHeight ?? (size.height * 0.85);
          final surfaceColor = backgroundColor ?? theme.colorScheme.surface;
          final borderColor = theme.colorScheme.outlineVariant.withValues(
            alpha: 0.45,
          );

          Widget content = SafeArea(
            child: Center(
              child: Padding(
                padding: EdgeInsets.fromLTRB(
                  24,
                  24,
                  24,
                  24 + MediaQuery.viewInsetsOf(dialogContext).bottom,
                ),
                child: ConstrainedBox(
                  constraints: BoxConstraints(
                    maxWidth: maxWidth,
                    maxHeight: resolvedMaxHeight,
                  ),
                  child: DecoratedBox(
                    key: wideSurfaceKey ?? kAdaptiveDialogSurfaceKey,
                    decoration: BoxDecoration(
                      borderRadius: BorderRadius.circular(14),
                      boxShadow: [
                        BoxShadow(
                          color: Colors.black.withValues(
                            alpha: dark ? 0.44 : 0.16,
                          ),
                          blurRadius: 28,
                          offset: const Offset(0, 12),
                        ),
                      ],
                    ),
                    child: Material(
                      color: surfaceColor,
                      shape: RoundedRectangleBorder(
                        borderRadius: BorderRadius.circular(14),
                        side: BorderSide(color: borderColor),
                      ),
                      clipBehavior: Clip.antiAlias,
                      child: builder(dialogContext),
                    ),
                  ),
                ),
              ),
            ),
          );
          if (!isDismissible) {
            content = PopScope(canPop: false, child: content);
          }
          return content;
        },
        transitionBuilder: (dialogContext, animation, _, child) {
          final curved = CurvedAnimation(
            parent: animation,
            curve: Curves.easeOutCubic,
            reverseCurve: Curves.easeInCubic,
          );
          return FadeTransition(
            opacity: curved,
            child: ScaleTransition(
              scale: Tween<double>(begin: 0.96, end: 1.0).animate(curved),
              child: child,
            ),
          );
        },
      );

    case AdaptiveWidePresentation.rightDrawer:
      return showGeneralDialog<T>(
        context: context,
        useRootNavigator: useRootNavigator ?? true,
        barrierDismissible: isDismissible,
        barrierLabel: resolvedBarrierLabel,
        barrierColor: Colors.black.withValues(alpha: 0.36),
        transitionDuration: const Duration(milliseconds: 220),
        pageBuilder: (dialogContext, _, _) {
          final theme = Theme.of(dialogContext);
          final dark = theme.brightness == Brightness.dark;
          final surfaceColor = backgroundColor ?? theme.colorScheme.surface;
          final borderColor = theme.colorScheme.outlineVariant.withValues(
            alpha: 0.45,
          );

          Widget content = Align(
            alignment: Alignment.centerRight,
            child: SizedBox(
              width: drawerWidth,
              height: double.infinity,
              child: DecoratedBox(
                key: wideSurfaceKey ?? kAdaptiveRightDrawerSurfaceKey,
                decoration: BoxDecoration(
                  boxShadow: [
                    BoxShadow(
                      color: Colors.black.withValues(alpha: dark ? 0.45 : 0.14),
                      blurRadius: 24,
                      offset: const Offset(-4, 0),
                    ),
                  ],
                ),
                child: Material(
                  color: surfaceColor,
                  child: DecoratedBox(
                    position: DecorationPosition.foreground,
                    decoration: BoxDecoration(
                      border: Border(left: BorderSide(color: borderColor)),
                    ),
                    child: builder(dialogContext),
                  ),
                ),
              ),
            ),
          );
          if (!isDismissible) {
            content = PopScope(canPop: false, child: content);
          }
          return content;
        },
        transitionBuilder: (dialogContext, animation, _, child) {
          final curved = CurvedAnimation(
            parent: animation,
            curve: Curves.easeOutCubic,
            reverseCurve: Curves.easeInCubic,
          );
          return SlideTransition(
            position: Tween<Offset>(
              begin: const Offset(1, 0),
              end: Offset.zero,
            ).animate(curved),
            child: child,
          );
        },
      );
  }
}
