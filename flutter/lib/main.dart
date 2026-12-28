import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:path_provider/path_provider.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/theme/app_theme.dart';

export 'package:tunn_app/app/app_dependencies.dart';

Future<void> main() async {
  WidgetsFlutterBinding.ensureInitialized();
  unawaited(SystemChrome.setEnabledSystemUIMode(SystemUiMode.edgeToEdge));
  final appSupportDir = await getApplicationSupportDirectory();
  // Seeds ThemeController's iPad form-factor defaults before the first frame;
  // AppShell keeps it in sync with later window-size changes.
  final implicitView = WidgetsBinding.instance.platformDispatcher.implicitView;
  final windowSize = implicitView == null || implicitView.devicePixelRatio <= 0
      ? null
      : implicitView.physicalSize / implicitView.devicePixelRatio;
  final deps = AppDependencies.production(
    appSupportDir: appSupportDir,
    windowSize: windowSize,
  );
  deps.startBackgroundWarmup();
  runApp(TunnApp(deps: deps, ownsDeps: true));
}

class TunnApp extends StatefulWidget {
  const TunnApp({required this.deps, this.ownsDeps = false, super.key});

  final AppDependencies deps;

  /// When `true` (used by `main()`), [TunnApp] disposes [deps] on unmount.
  final bool ownsDeps;

  @override
  State<TunnApp> createState() => _TunnAppState();
}

class _TunnAppState extends State<TunnApp> {
  final GlobalKey<NavigatorState> _navigatorKey = GlobalKey<NavigatorState>();

  @override
  void initState() {
    super.initState();
    widget.deps.resumeCoordinator.startObservingLifecycle();
    widget.deps.themeController.addListener(_syncTerminalPreferences);
    _syncTerminalPreferences();
  }

  @override
  void didUpdateWidget(covariant TunnApp oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (identical(oldWidget.deps, widget.deps)) {
      return;
    }
    oldWidget.deps.resumeCoordinator.stopObservingLifecycle();
    widget.deps.resumeCoordinator.startObservingLifecycle();
    if (oldWidget.deps.themeController != widget.deps.themeController) {
      oldWidget.deps.themeController.removeListener(_syncTerminalPreferences);
      widget.deps.themeController.addListener(_syncTerminalPreferences);
    }
    _syncTerminalPreferences();
  }

  void _syncTerminalPreferences() {
    widget.deps.workspaceController.setEnterSequence(
      widget.deps.themeController.terminalEnterSequence,
    );
    // Once a session exists, TerminalPage owns the effective Fit Width value:
    // the embedded tablet workspace always forces it on, while a
    // compact phone route follows the theme preference. Letting a late theme
    // notification (for example the initial preference load) write
    // `autoResize=false` here would release hc size control on an iPad session
    // and leave the remote pane stuck at its previous orientation's grid.
    if (!widget.deps.themeController.isTabletShell ||
        !widget.deps.workspaceController.hasSessions) {
      widget.deps.workspaceController.setAutoResize(
        widget.deps.themeController.terminalAutoResize,
      );
    }
  }

  @override
  void dispose() {
    widget.deps.themeController.removeListener(_syncTerminalPreferences);
    widget.deps.resumeCoordinator.stopObservingLifecycle();
    if (widget.ownsDeps) {
      widget.deps.dispose();
    }
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final themeController = widget.deps.themeController;
    return ListenableBuilder(
      listenable: themeController.appThemeListenable,
      builder: (context, _) {
        return MaterialApp(
          navigatorKey: _navigatorKey,
          title: 'tunn.sh',
          debugShowCheckedModeBanner: false,
          theme: AppTheme.build(
            brightness: Brightness.light,
            palette: themeController.palette,
          ),
          darkTheme: AppTheme.build(
            brightness: Brightness.dark,
            palette: themeController.palette,
          ),
          themeMode: themeController.themeMode,
          builder: (context, child) {
            final overlayStyle = AppTheme.systemUiOverlayStyle(
              Theme.of(context).brightness,
            );
            SystemChrome.setSystemUIOverlayStyle(overlayStyle);
            return AnnotatedRegion<SystemUiOverlayStyle>(
              value: overlayStyle,
              child: AppFeedbackHost(
                deps: widget.deps,
                navigatorKey: _navigatorKey,
                child: child ?? const SizedBox.shrink(),
              ),
            );
          },
          home: AppShell(deps: widget.deps),
        );
      },
    );
  }
}
