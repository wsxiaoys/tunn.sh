import 'dart:async';

import 'package:conduit/app_resume_coordinator.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/app_theme.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/core/theme/theme_preferences_repository.dart';
import 'package:conduit/features/app_lock/data/local_app_authenticator.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:conduit/features/app_lock/presentation/lock_page.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/browser/data/tunn_socks_library.dart';
import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:conduit/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:conduit/features/room/data/inbox_ack_repository.dart';
import 'package:conduit/features/room/data/native_room_client.dart';
import 'package:conduit/features/room/data/native_room_watch.dart';
import 'package:conduit/features/room/data/secure_room_repository.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_shell.dart';
import 'package:conduit/features/sftp/data/dart_ssh_sftp_repository.dart';
import 'package:conduit/features/sftp/domain/sftp_repository.dart';
import 'package:conduit/features/terminal/data/connectivity_plus_network.dart';
import 'package:conduit/features/terminal/data/dart_ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/data/tunn_dial_library.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';
import 'package:markdown_engine_flutter/markdown_engine_flutter.dart';

void main() {
  WidgetsFlutterBinding.ensureInitialized();
  unawaited(SystemChrome.setEnabledSystemUIMode(SystemUiMode.edgeToEdge));

  // Ad-hoc-signed macOS dev builds have no keychain entitlement, so the
  // data-protection keychain (the macOS default) is unavailable. Fall back to
  // the legacy keychain for local desktop testing.
  final secureStorage = FlutterSecureStorage(
    mOptions: defaultTargetPlatform == TargetPlatform.macOS
        ? const MacOsOptions(usesDataProtectionKeychain: false)
        : const MacOsOptions(),
  );
  // Only the Ed25519 identity stays in the Keychain; every other preference
  // goes through the JSON file store so rebuilds don't trigger a prompt per key.
  final kvStore = FileKvStore();
  final themeController = ThemeController(ThemePreferencesRepository(kvStore));
  final lockController = AppLockController(LocalAppAuthenticator());

  // The room-first client: an app-generated key in the Keychain, a live node
  // list from `ssh tunn.sh info --json`, and a two-hop terminal for each
  // node. The relay is addressed as a bastion, so the existing bastion
  // machinery drives both hops.
  final RoomController roomController = RoomController(
    SecureRoomRepository(secureStorage, kvStore, const Dartssh2SshKeyService()),
    // Runs `info --json` over the embedded engine's pooled relay connection,
    // so a room refresh reuses the same warm relay connection a terminal open
    // uses. The engine is the only production room client: a build without it
    // fails loudly rather than falling back to a cold SSH handshake.
    NativeRoomClient(),
  );

  RoomTarget? resolveBastionHost(String id) =>
      roomController.isRelayHost(id) ? roomController.relayHost : null;

  final terminalRepository = DartSshTerminalRepository(
    resolveBastionHost: resolveBastionHost,
  );
  final workspaceController = TerminalWorkspaceController(
    terminalRepository,
    ConnectivityPlusNetwork(),
  );
  final sftpRepository = DartSshSftpRepository(
    resolveBastionHost: resolveBastionHost,
  );

  // The Browser's bookmarks and recent URLs, so pinning a dev URL survives an
  // app restart.
  final browserStorage = BrowserStorageRepository(kvStore);
  final inboxAckRepository = InboxAckRepository(kvStore);

  // The embedded SOCKS5 engine that backs the standalone Browser, loaded from
  // the same `libtunn` the dial bridge uses. When the symbols are missing (a
  // build without the engine) the loader returns null and the Browser reports
  // itself unavailable instead of crashing.
  final socksLibrary = TunnSocksLibrary.tryLoad();
  final TunnSocksProxy? socksProxy = socksLibrary == null
      ? null
      : TunnSocksProxy(socksLibrary);

  // The embedded dial engine, resolved once here so the foreground-resume path
  // can drop its pooled relay connections (tunn_relay_reset) without loading the
  // dylib again on the UI thread. Null when this build has no engine.
  final dialLibrary = TunnDialLibrary.tryLoad();
  final RoomWatchSource? roomWatch = dialLibrary == null
      ? null
      : NativeRoomWatch(dialLibrary);

  unawaited(themeController.load());
  // Load the TeX math font and prime the Mermaid registry off the UI thread,
  // so the first reply with math or a diagram does not render cold.
  unawaited(MarkdownBuiltInRenderers.warmUp());

  runApp(
    TunnApp(
      themeController: themeController,
      lockController: lockController,
      roomController: roomController,
      terminalRepository: terminalRepository,
      workspaceController: workspaceController,
      sftpRepository: sftpRepository,
      browserStorage: browserStorage,
      inboxAckRepository: inboxAckRepository,
      socksProxy: socksProxy,
      dialLibrary: dialLibrary,
      roomWatch: roomWatch,
    ),
  );
}

class TunnApp extends StatefulWidget {
  const TunnApp({
    required this.themeController,
    required this.lockController,
    required this.roomController,
    required this.terminalRepository,
    required this.workspaceController,
    required this.sftpRepository,
    required this.browserStorage,
    this.inboxAckRepository,
    this.socksProxy,
    this.dialLibrary,
    this.resetRelay,
    this.roomWatch,
    super.key,
  });

  final ThemeController themeController;
  final AppLockController lockController;
  final RoomController roomController;
  final SshTerminalRepository terminalRepository;
  final TerminalWorkspaceController workspaceController;
  final SftpRepository sftpRepository;

  /// The Browser's bookmark / recent-URL persistence.
  final BrowserStorageRepository browserStorage;

  /// Per-room Inbox acknowledgement persistence.
  final InboxAckRepository? inboxAckRepository;

  /// The room's SOCKS5 proxy for the standalone Browser, or null when the
  /// embedded engine is absent.
  final TunnSocksProxy? socksProxy;

  /// The embedded dial engine, or null when this build has no engine. Used to
  /// drop pooled relay connections on a foreground resume.
  final TunnDialBackend? dialLibrary;

  /// Optional override for dropping pooled relay connections on foreground
  /// resume (used in tests to verify async resume ordering without FFI).
  final Future<void> Function()? resetRelay;

  /// Live `info --json --watch` source, or null when the embedded engine is
  /// absent.
  final RoomWatchSource? roomWatch;

  @override
  State<TunnApp> createState() => _TunnAppState();
}

class _TunnAppState extends State<TunnApp> with WidgetsBindingObserver {
  late final AppResumeCoordinator _resumeCoordinator;

  @override
  void initState() {
    super.initState();
    _resumeCoordinator = AppResumeCoordinator(
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      socksProxy: widget.socksProxy,
      dialLibrary: widget.dialLibrary,
      resetRelay: widget.resetRelay,
    );
    WidgetsBinding.instance.addObserver(this);
    widget.themeController.addListener(_syncTerminalPreferences);
    _syncTerminalPreferences();
  }

  @override
  void didUpdateWidget(covariant TunnApp oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.themeController != widget.themeController) {
      oldWidget.themeController.removeListener(_syncTerminalPreferences);
      widget.themeController.addListener(_syncTerminalPreferences);
      _syncTerminalPreferences();
    }
    _resumeCoordinator.update(
      roomController: widget.roomController,
      workspaceController: widget.workspaceController,
      socksProxy: widget.socksProxy,
      dialLibrary: widget.dialLibrary,
      resetRelay: widget.resetRelay,
    );
  }

  void _syncTerminalPreferences() {
    widget.workspaceController.setEnterSequence(
      widget.themeController.terminalEnterSequence,
    );
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    _resumeCoordinator.handleLifecycleState(state);
  }

  @override
  void dispose() {
    WidgetsBinding.instance.removeObserver(this);
    widget.themeController.removeListener(_syncTerminalPreferences);
    _resumeCoordinator.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: widget.themeController,
      builder: (context, _) {
        return MaterialApp(
          title: 'tunn.sh',
          debugShowCheckedModeBanner: false,
          theme: AppTheme.build(
            brightness: Brightness.light,
            palette: widget.themeController.palette,
          ),
          darkTheme: AppTheme.build(
            brightness: Brightness.dark,
            palette: widget.themeController.palette,
          ),
          themeMode: widget.themeController.themeMode,
          builder: (context, child) {
            final overlayStyle = AppTheme.systemUiOverlayStyle(
              Theme.of(context).brightness,
            );
            SystemChrome.setSystemUIOverlayStyle(overlayStyle);
            return AnnotatedRegion<SystemUiOverlayStyle>(
              value: overlayStyle,
              child: child ?? const SizedBox.shrink(),
            );
          },
          home: ListenableBuilder(
            listenable: Listenable.merge([
              widget.lockController,
              widget.roomController,
            ]),
            builder: (context, _) {
              if (!widget.lockController.isUnlocked) {
                return LockPage(
                  controller: widget.lockController,
                  themeController: widget.themeController,
                );
              }

              return RoomShell(
                roomController: widget.roomController,
                terminalRepository: widget.terminalRepository,
                workspaceController: widget.workspaceController,
                themeController: widget.themeController,
                lockController: widget.lockController,
                sftpRepository: widget.sftpRepository,
                browserStorage: widget.browserStorage,
                inboxAckRepository: widget.inboxAckRepository,
                socksProxy: widget.socksProxy,
                dialLibrary: widget.dialLibrary,
                resetRelay: widget.resetRelay,
                roomWatch: widget.roomWatch,
                resumeCoordinator: _resumeCoordinator,
                relayHostKey: widget.roomController.relay.hostKey,
              );
            },
          ),
        );
      },
    );
  }
}
