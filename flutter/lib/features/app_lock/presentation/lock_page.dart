import 'package:conduit/core/presentation/theme_sheet.dart';
import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:flutter/material.dart';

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
                            // One modality-neutral mark: the platform decides
                            // whether unlocking means Face ID, Touch ID or a
                            // passcode, so the page does not draw a biometric.
                            SizedBox.square(
                              dimension: 28,
                              child: checking
                                  ? Padding(
                                      padding: const EdgeInsets.all(4),
                                      child: CircularProgressIndicator(
                                        strokeWidth: 2.4,
                                        color: tone,
                                      ),
                                    )
                                  : Icon(
                                      Icons.lock_open_rounded,
                                      size: 28,
                                      color: tone,
                                    ),
                            ),
                            const SizedBox(height: 20),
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
                            // initState already raises the system prompt, so
                            // this is a quiet retry, not the primary action.
                            TextButton(
                              onPressed: checking
                                  ? null
                                  : widget.controller.unlock,
                              child: Text(unavailable ? 'Retry' : 'Unlock'),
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
