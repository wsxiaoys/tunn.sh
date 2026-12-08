import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/theme_sheet.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';

/// Height of the empty hero slot above the wordmark. Detail, not a layout
/// metric: it restores the position the block had while the lock page still
/// drew a hero (see the comment at the call site).
const double _heroSlotHeight = 158;

class LockPage extends StatefulWidget {
  const LockPage({
    required this.controller,
    required this.themeController,
    super.key,
  });

  final AppLockController controller;
  final ThemeController themeController;

  @override
  State<LockPage> createState() => _LockPageState();
}

class _LockPageState extends State<LockPage> {
  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addPostFrameCallback(
      (_) => widget.controller.unlock(),
    );
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: Listenable.merge([widget.controller, widget.themeController]),
      builder: (context, _) {
        final status = widget.controller.status;
        final checking = status == AppLockStatus.checking;
        final unavailable = status == AppLockStatus.unavailable;
        final theme = Theme.of(context);
        final colorScheme = theme.colorScheme;
        final tone = unavailable
            ? colorScheme.error
            : colorScheme.onSurfaceVariant;

        return Scaffold(
          body: TunnBackdrop(
            palette: widget.themeController.palette,
            child: SafeArea(
              child: Stack(
                children: [
                  Align(
                    alignment: Alignment.topRight,
                    child: Padding(
                      padding: const EdgeInsets.all(14),
                      child: IconButton(
                        tooltip: 'Appearance',
                        icon: const Icon(Icons.palette_outlined),
                        color: colorScheme.onSurfaceVariant,
                        onPressed: () => showThemeSheet(
                          context: context,
                          controller: widget.themeController,
                        ),
                      ),
                    ),
                  ),
                  Center(
                    child: Padding(
                      padding: const EdgeInsets.all(24),
                      child: ConstrainedBox(
                        constraints: const BoxConstraints(maxWidth: 380),
                        child: Column(
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            // The wordmark is the hero; the hero slot above it
                            // stays reserved (empty) so the block keeps the
                            // vertical position it has in the full-screen
                            // design. Dropping the old 140pt hero plus its 32pt
                            // gap from a centred column lifts the whole block,
                            // wordmark included, by ~79pt (509.0pt -> 430.0pt
                            // down a 440x956 screen).
                            const SizedBox(height: _heroSlotHeight),
                            const TunnWordmark(size: 34),
                            const SizedBox(height: 14),
                            Text(
                              widget.controller.message ??
                                  'Private SSH workspaces, protected locally.',
                              textAlign: TextAlign.center,
                              style: theme.textTheme.bodyMedium?.copyWith(
                                color: tone,
                              ),
                            ),
                            const SizedBox(height: 20),
                            // The wordmark is the whole hero, so the only mark
                            // on the page is on the button. initState already
                            // raises the system prompt, so this is a quiet
                            // retry, not the primary action.
                            TextButton.icon(
                              onPressed: checking
                                  ? null
                                  : widget.controller.unlock,
                              icon: checking
                                  ? SizedBox.square(
                                      dimension: 16,
                                      child: CircularProgressIndicator(
                                        strokeWidth: 2.2,
                                        color: tone,
                                      ),
                                    )
                                  : const Icon(
                                      Icons.lock_open_rounded,
                                      size: 18,
                                    ),
                              label: Text(unavailable ? 'Retry' : 'Unlock'),
                            ),
                            if (unavailable) ...[
                              const SizedBox(height: 10),
                              SizedBox(
                                width: double.infinity,
                                child: OutlinedButton(
                                  onPressed:
                                      widget.controller.continueWithoutAuth,
                                  child: const Text('Continue without auth'),
                                ),
                              ),
                            ],
                          ],
                        ),
                      ),
                    ),
                  ),
                ],
              ),
            ),
          ),
        );
      },
    );
  }
}
