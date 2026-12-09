import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/theme_sheet.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';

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
        final message = widget.controller.message;
        final theme = Theme.of(context);
        final colorScheme = theme.colorScheme;
        final tone = unavailable
            ? colorScheme.error
            : colorScheme.onSurfaceVariant;

        return Scaffold(
          body: TunnBackdrop(
            palette: widget.themeController.palette,
            child: Stack(
              fit: StackFit.expand,
              children: [
                // Keep the wordmark pinned to the exact full-screen centre so
                // it aligns seamlessly with LaunchScreen.storyboard and the
                // iOS privacy overlay (which centre on the full window,
                // ignoring safe area).
                Column(
                  children: [
                    const Expanded(child: SizedBox.shrink()),
                    const TunnWordmark(size: 34),
                    Expanded(
                      child: SafeArea(
                        top: false,
                        child: Align(
                          alignment: Alignment.topCenter,
                          child: SingleChildScrollView(
                            padding: const EdgeInsets.all(24),
                            child: ConstrainedBox(
                              constraints: const BoxConstraints(maxWidth: 380),
                              child: Column(
                                mainAxisSize: MainAxisSize.min,
                                children: [
                                  if (message != null) ...[
                                    Text(
                                      message,
                                      textAlign: TextAlign.center,
                                      style: theme.textTheme.bodyMedium
                                          ?.copyWith(color: tone),
                                    ),
                                    const SizedBox(height: 16),
                                  ],
                                  // The wordmark is the whole hero, so the
                                  // only mark on the page is on the button.
                                  // initState already raises the system
                                  // prompt, so this is a quiet retry, not the
                                  // primary action.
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
                                    label: Text(
                                      unavailable ? 'Retry' : 'Unlock',
                                    ),
                                  ),
                                  if (unavailable) ...[
                                    const SizedBox(height: 10),
                                    SizedBox(
                                      width: double.infinity,
                                      child: OutlinedButton(
                                        onPressed: widget
                                            .controller
                                            .continueWithoutAuth,
                                        child: const Text(
                                          'Continue without auth',
                                        ),
                                      ),
                                    ),
                                  ],
                                ],
                              ),
                            ),
                          ),
                        ),
                      ),
                    ),
                  ],
                ),
                SafeArea(
                  child: Align(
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
                ),
              ],
            ),
          ),
        );
      },
    );
  }
}
