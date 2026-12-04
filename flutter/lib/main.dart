import 'dart:async';

import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/app_theme.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/core/theme/theme_preferences_repository.dart';
import 'package:conduit/features/alerts/data/alert_prefs_repository.dart';
import 'package:conduit/features/alerts/data/method_channel_push_token_source.dart';
import 'package:conduit/features/alerts/presentation/push_controller.dart';
import 'package:conduit/features/app_lock/data/local_app_authenticator.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:conduit/features/app_lock/presentation/lock_page.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/browser/data/tunn_socks_library.dart';
import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:conduit/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:conduit/features/room/data/native_room_client.dart';
import 'package:conduit/features/room/data/secure_room_repository.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_shell.dart';
import 'package:conduit/features/sftp/data/dart_ssh_sftp_repository.dart';
import 'package:conduit/features/sftp/data/secure_upload_manifest_repository.dart';
import 'package:conduit/features/sftp/domain/sftp_repository.dart';
import 'package:conduit/features/sftp/domain/upload_manifest.dart';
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
  final pushController = PushController(
    tokenSource: MethodChannelPushTokenSource(),
    repository: AlertPrefsRepository(kvStore),
    identityProvider: () => roomController.identity,
  );
  final workspaceController = TerminalWorkspaceController(
    terminalRepository,
    ConnectivityPlusNetwork(),
    DefaultView.chat,
    pushController,
  );
  final sftpRepository = DartSshSftpRepository(
    resolveBastionHost: resolveBastionHost,
  );
  final uploadManifestRepository = SecureUploadManifestRepository(kvStore);

  // The Browser's bookmarks and recent URLs, so pinning a dev URL survives an
  // app restart.
  final browserStorage = BrowserStorageRepository(kvStore);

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

  unawaited(themeController.load());
  unawaited(pushController.init());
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
      uploadManifestRepository: uploadManifestRepository,
      browserStorage: browserStorage,
      pushController: pushController,
      socksProxy: socksProxy,
      dialLibrary: dialLibrary,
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
    required this.uploadManifestRepository,
    required this.browserStorage,
    this.pushController,
    this.socksProxy,
    this.dialLibrary,
    super.key,
  });

  final ThemeController themeController;
  final AppLockController lockController;
  final RoomController roomController;
  final SshTerminalRepository terminalRepository;
  final TerminalWorkspaceController workspaceController;
  final SftpRepository sftpRepository;
  final UploadManifestRepository uploadManifestRepository;

  /// The Browser's bookmark / recent-URL persistence.
  final BrowserStorageRepository browserStorage;

  /// Offline push controller (APNs token registration, alert prefs, and
  /// deep-links). Null in tests that do not exercise push.
  final PushController? pushController;

  /// The room's SOCKS5 proxy for the standalone Browser, or null when the
  /// embedded engine is absent.
  final TunnSocksProxy? socksProxy;

  /// The embedded dial engine, or null when this build has no engine. Used to
  /// drop pooled relay connections on a foreground resume.
  final TunnDialLibrary? dialLibrary;

  @override
  State<TunnApp> createState() => _TunnAppState();
}

class _TunnAppState extends State<TunnApp> with WidgetsBindingObserver {
  bool _wasBackgrounded = false;

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    widget.themeController.addListener(_syncTerminalPreferences);
    _syncTerminalPreferences();
  }

  void _syncTerminalPreferences() {
    widget.workspaceController.setEnterSequence(
      widget.themeController.terminalEnterSequence,
    );
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    if (state == AppLifecycleState.paused ||
        state == AppLifecycleState.hidden) {
      _wasBackgrounded = true;
      return;
    }

    if (state == AppLifecycleState.resumed) {
      for (final session in widget.workspaceController.sessions) {
        session.forceResize();
      }
      // Track backgrounding with a latch instead of checking the immediately
      // preceding state: on iOS the resume sequence is paused -> inactive ->
      // resumed, so the previous state at resumed is always inactive.
      if (_wasBackgrounded) {
        _wasBackgrounded = false;
        unawaited(widget.roomController.refreshSilently());
        unawaited(widget.workspaceController.handleAppResumed());
      }
    }
  }

  @override
  void dispose() {
    WidgetsBinding.instance.removeObserver(this);
    widget.themeController.removeListener(_syncTerminalPreferences);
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
            listenable: widget.lockController,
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
                uploadManifestRepository: widget.uploadManifestRepository,
                browserStorage: widget.browserStorage,
                pushController: widget.pushController,
                socksProxy: widget.socksProxy,
                dialLibrary: widget.dialLibrary,
              );
            },
          ),
        );
      },
    );
  }
}
