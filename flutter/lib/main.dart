import 'dart:async';

import 'package:conduit/core/presentation/system_navigation_insets.dart';
import 'package:conduit/core/theme/app_theme.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/core/theme/theme_preferences_repository.dart';
import 'package:conduit/features/app_lock/data/local_app_authenticator.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:conduit/features/app_lock/presentation/lock_page.dart';
import 'package:conduit/features/hosts/data/dartssh2_ssh_key_service.dart';
import 'package:conduit/features/hosts/data/secure_saved_hosts_repository.dart';
import 'package:conduit/features/hosts/domain/saved_host.dart';
import 'package:conduit/features/hosts/presentation/hosts_controller.dart';
import 'package:conduit/features/room/data/dartssh2_room_client.dart';
import 'package:conduit/features/room/data/secure_room_repository.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_shell.dart';
import 'package:conduit/features/sftp/data/dart_ssh_sftp_repository.dart';
import 'package:conduit/features/sftp/data/file_picker_file_export.dart';
import 'package:conduit/features/sftp/data/secure_upload_manifest_repository.dart';
import 'package:conduit/features/sftp/domain/file_export.dart';
import 'package:conduit/features/sftp/domain/sftp_repository.dart';
import 'package:conduit/features/sftp/domain/upload_manifest.dart';
import 'package:conduit/features/terminal/data/connectivity_plus_network.dart';
import 'package:conduit/features/terminal/data/dart_ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/data/secure_host_key_verifier.dart';
import 'package:conduit/features/terminal/domain/host_key_verifier.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/presentation/host_key_prompt_coordinator.dart';
import 'package:conduit/features/terminal/presentation/terminal_background_keepalive.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';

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
  final themeController = ThemeController(
    ThemePreferencesRepository(secureStorage),
  );
  final lockController = AppLockController(LocalAppAuthenticator());
  final hostsController = HostsController(
    SecureSavedHostsRepository(secureStorage),
  );

  final promptCoordinator = HostKeyPromptCoordinator();
  final hostKeyVerifier = SecureHostKeyVerifier(
    secureStorage,
    promptCoordinator,
  );

  // The room-first client: an app-generated key in the Keychain, a live node
  // list from `ssh tunn.sh info --json`, and a two-hop terminal/SFTP for each
  // node. The relay is addressed as a bastion, so the existing Conduit bastion
  // machinery drives both hops.
  final RoomController roomController = RoomController(
    SecureRoomRepository(secureStorage, const Dartssh2SshKeyService()),
    Dartssh2RoomClient(hostKeyVerifier),
  );

  SavedHost? resolveBastionHost(String id) {
    if (roomController.isRelayHost(id)) {
      return roomController.relayHost;
    }
    for (final host in hostsController.hosts) {
      if (host.id == id) {
        return host;
      }
    }
    return null;
  }

  final terminalRepository = DartSshTerminalRepository(
    hostKeyVerifier,
    resolveBastionHost: resolveBastionHost,
  );
  final workspaceController = TerminalWorkspaceController(
    terminalRepository,
    ConnectivityPlusNetwork(),
  );
  final sftpRepository = DartSshSftpRepository(
    hostKeyVerifier,
    resolveBastionHost: resolveBastionHost,
  );
  final uploadManifestRepository = SecureUploadManifestRepository(
    secureStorage,
  );
  const fileExport = FilePickerFileExport();

  unawaited(themeController.load());

  runApp(
    ConduitApp(
      themeController: themeController,
      lockController: lockController,
      hostsController: hostsController,
      roomController: roomController,
      terminalRepository: terminalRepository,
      workspaceController: workspaceController,
      hostKeyVerifier: hostKeyVerifier,
      promptCoordinator: promptCoordinator,
      sftpRepository: sftpRepository,
      uploadManifestRepository: uploadManifestRepository,
      fileExport: fileExport,
    ),
  );
}

class ConduitApp extends StatefulWidget {
  const ConduitApp({
    required this.themeController,
    required this.lockController,
    required this.hostsController,
    required this.roomController,
    required this.terminalRepository,
    required this.workspaceController,
    required this.hostKeyVerifier,
    required this.promptCoordinator,
    required this.sftpRepository,
    required this.uploadManifestRepository,
    required this.fileExport,
    super.key,
  });

  final ThemeController themeController;
  final AppLockController lockController;
  final HostsController hostsController;
  final RoomController roomController;
  final SshTerminalRepository terminalRepository;
  final TerminalWorkspaceController workspaceController;
  final HostKeyVerifier hostKeyVerifier;
  final HostKeyPromptCoordinator promptCoordinator;
  final SftpRepository sftpRepository;
  final UploadManifestRepository uploadManifestRepository;
  final FileExport fileExport;

  @override
  State<ConduitApp> createState() => _ConduitAppState();
}

class _ConduitAppState extends State<ConduitApp> with WidgetsBindingObserver {
  final _backgroundKeepalive = const TerminalBackgroundKeepalive();
  AppLifecycleState _lifecycleState = AppLifecycleState.resumed;
  bool _keepaliveRunning = false;
  int _keepaliveSessionCount = 0;
  bool _notificationPermissionRequested = false;

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    widget.workspaceController.addListener(_syncBackgroundKeepalive);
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
    final previous = _lifecycleState;
    _lifecycleState = state;
    _syncBackgroundKeepalive();

    if (state == AppLifecycleState.resumed) {
      for (final session in widget.workspaceController.sessions) {
        session.forceResize();
      }
      // Only refresh the room / re-verify sessions when genuinely returning
      // from the background — not on the initial resumed state.
      if (previous == AppLifecycleState.paused ||
          previous == AppLifecycleState.hidden) {
        unawaited(widget.roomController.refreshSilently());
        unawaited(widget.workspaceController.handleAppResumed());
      }
    }
  }

  void _syncBackgroundKeepalive() {
    final sessionCount = widget.workspaceController.liveSessionCount;
    _maybeRequestNotificationPermission(sessionCount);
    final shouldRun =
        sessionCount > 0 &&
        (_lifecycleState == AppLifecycleState.hidden ||
            _lifecycleState == AppLifecycleState.paused);

    if (shouldRun == _keepaliveRunning &&
        (!shouldRun || sessionCount == _keepaliveSessionCount)) {
      return;
    }

    _keepaliveRunning = shouldRun;
    _keepaliveSessionCount = shouldRun ? sessionCount : 0;
    unawaited(
      (shouldRun
              ? _backgroundKeepalive.start(sessionCount: sessionCount)
              : _backgroundKeepalive.stop())
          .catchError((_) {
            _keepaliveRunning = !shouldRun;
            _keepaliveSessionCount = 0;
          }),
    );
  }

  void _maybeRequestNotificationPermission(int sessionCount) {
    if (_notificationPermissionRequested ||
        sessionCount == 0 ||
        _lifecycleState != AppLifecycleState.resumed ||
        defaultTargetPlatform != TargetPlatform.android) {
      return;
    }
    _notificationPermissionRequested = true;
    unawaited(
      _backgroundKeepalive.requestNotificationPermission().catchError((_) {}),
    );
  }

  @override
  void dispose() {
    WidgetsBinding.instance.removeObserver(this);
    widget.workspaceController.removeListener(_syncBackgroundKeepalive);
    widget.themeController.removeListener(_syncTerminalPreferences);
    unawaited(_backgroundKeepalive.stop());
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
              child: Stack(
                children: [
                  child ?? const SizedBox.shrink(),
                  AndroidThreeButtonNavigationBackground(
                    color: Theme.of(context).scaffoldBackgroundColor,
                  ),
                ],
              ),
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
                hostsController: widget.hostsController,
                terminalRepository: widget.terminalRepository,
                workspaceController: widget.workspaceController,
                themeController: widget.themeController,
                lockController: widget.lockController,
                hostKeyVerifier: widget.hostKeyVerifier,
                promptCoordinator: widget.promptCoordinator,
                sftpRepository: widget.sftpRepository,
                uploadManifestRepository: widget.uploadManifestRepository,
                fileExport: widget.fileExport,
              );
            },
          ),
        );
      },
    );
  }
}
