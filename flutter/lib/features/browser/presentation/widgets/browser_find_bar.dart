import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';

/// The inline find-in-page bar: a query field, the `active/total` match counter,
/// previous/next steppers, and a close button.
class BrowserFindInPageBar extends StatelessWidget {
  const BrowserFindInPageBar({
    required this.controller,
    required this.focusNode,
    required this.result,
    required this.onChanged,
    required this.onPrevious,
    required this.onNext,
    required this.onClose,
    super.key,
  });

  final TextEditingController controller;
  final FocusNode focusNode;
  final BrowserFindResult result;
  final ValueChanged<String> onChanged;
  final VoidCallback onPrevious;
  final VoidCallback onNext;
  final VoidCallback onClose;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    Widget step(String tooltip, IconData icon, VoidCallback onPressed) =>
        IconButton(
          tooltip: tooltip,
          icon: Icon(icon, size: 22),
          onPressed: onPressed,
          style: IconButton.styleFrom(
            fixedSize: const Size.square(40),
            foregroundColor: scheme.onSurface,
          ),
        );
    // The bar continues the top chrome: the canvas under a hairline, with the
    // field on the same filled capsule as the address bar.
    return DecoratedBox(
      decoration: BoxDecoration(
        color: theme.scaffoldBackgroundColor,
        border: Border(bottom: BorderSide(color: scheme.outlineVariant)),
      ),
      child: Material(
        type: MaterialType.transparency,
        child: Padding(
          padding: const EdgeInsets.fromLTRB(
            TunnSpace.md,
            TunnSpace.sm,
            TunnSpace.xs,
            TunnSpace.sm,
          ),
          child: Row(
            children: [
              Expanded(
                child: TextField(
                  key: const ValueKey('find-in-page-field'),
                  controller: controller,
                  focusNode: focusNode,
                  autocorrect: false,
                  enableSuggestions: false,
                  textInputAction: TextInputAction.search,
                  onChanged: onChanged,
                  onSubmitted: (_) => onNext(),
                  style: theme.textTheme.bodyLarge?.copyWith(fontSize: 15),
                  decoration: InputDecoration(
                    isDense: true,
                    filled: true,
                    fillColor: scheme.surfaceContainerHighest,
                    contentPadding: const EdgeInsets.symmetric(vertical: 10),
                    hintText: 'Find in page',
                    prefixIcon: const Icon(Icons.search_rounded, size: 18),
                    prefixIconConstraints: const BoxConstraints(minWidth: 36),
                    suffixIcon: Padding(
                      padding: const EdgeInsets.only(right: TunnSpace.md),
                      child: Text(
                        result.label,
                        key: const ValueKey('find-in-page-counter'),
                        style: theme.textTheme.labelMedium?.copyWith(
                          fontFeatures: const [FontFeature.tabularFigures()],
                        ),
                      ),
                    ),
                    suffixIconConstraints: const BoxConstraints(minWidth: 0),
                    enabledBorder: OutlineInputBorder(
                      borderRadius: BorderRadius.circular(TunnRadius.control),
                      borderSide: BorderSide.none,
                    ),
                  ),
                ),
              ),
              const SizedBox(width: TunnSpace.xs),
              step(
                'Previous match',
                Icons.keyboard_arrow_up_rounded,
                onPrevious,
              ),
              step('Next match', Icons.keyboard_arrow_down_rounded, onNext),
              step('Close find', Icons.close_rounded, onClose),
            ],
          ),
        ),
      ),
    );
  }
}
