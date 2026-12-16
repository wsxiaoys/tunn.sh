import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_video_playback_controls.dart';
import 'package:video_player/video_player.dart';

class TerminalVideoFullscreenPage extends StatefulWidget {
  const TerminalVideoFullscreenPage({
    required this.controller,
    required this.palette,
    required this.brightness,
    required this.initialMuted,
    required this.initialSpeed,
    required this.onMutedChanged,
    required this.onSpeedChanged,
    required this.onDisposed,
    this.title,
    super.key,
  });

  final VideoPlayerController controller;
  final String? title;
  final AppPalette palette;
  final Brightness brightness;
  final bool initialMuted;
  final double initialSpeed;
  final ValueChanged<bool> onMutedChanged;
  final ValueChanged<double> onSpeedChanged;
  final VoidCallback onDisposed;

  @override
  State<TerminalVideoFullscreenPage> createState() =>
      _TerminalVideoFullscreenPageState();
}

class _TerminalVideoFullscreenPageState
    extends State<TerminalVideoFullscreenPage> {
  static const Duration _skipDelta = Duration(seconds: 10);

  late bool _muted = widget.initialMuted;
  late double _speed = widget.initialSpeed;
  bool _controlsVisible = true;
  bool _scrubbing = false;
  double _scrubMs = 0;
  int _seekGeneration = 0;

  @override
  void initState() {
    super.initState();
    widget.controller.addListener(_onControllerUpdated);
    _enterImmersiveMode();
  }

  @override
  void didUpdateWidget(covariant TerminalVideoFullscreenPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.controller != widget.controller) {
      oldWidget.controller.removeListener(_onControllerUpdated);
      widget.controller.addListener(_onControllerUpdated);
      _seekGeneration++;
      _scrubbing = false;
    }
  }

  @override
  void dispose() {
    widget.controller.removeListener(_onControllerUpdated);
    _exitImmersiveMode();
    super.dispose();
    widget.onDisposed();
  }

  void _enterImmersiveMode() {
    try {
      unawaited(
        SystemChrome.setEnabledSystemUIMode(
          SystemUiMode.immersiveSticky,
        ).catchError((_) {}),
      );
      unawaited(
        SystemChrome.setPreferredOrientations(const <DeviceOrientation>[
          DeviceOrientation.portraitUp,
          DeviceOrientation.landscapeLeft,
          DeviceOrientation.landscapeRight,
        ]).catchError((_) {}),
      );
    } catch (_) {}
  }

  void _exitImmersiveMode() {
    try {
      unawaited(
        SystemChrome.setEnabledSystemUIMode(
          SystemUiMode.edgeToEdge,
        ).catchError((_) {}),
      );
      unawaited(
        SystemChrome.setPreferredOrientations(
          const <DeviceOrientation>[],
        ).catchError((_) {}),
      );
    } catch (_) {}
  }

  void _onControllerUpdated() {
    if (mounted) {
      setState(() {});
    }
  }

  Future<void> _skipBy(Duration delta) async {
    final controller = widget.controller;
    final value = controller.value;
    final duration = value.duration;
    if (duration <= Duration.zero) {
      return;
    }
    _seekGeneration++;
    final basePosition = _scrubbing
        ? Duration(milliseconds: _scrubMs.round())
        : value.position;
    if (_scrubbing) {
      setState(() => _scrubbing = false);
    }
    final targetMs = (basePosition + delta).inMilliseconds.clamp(
      0,
      duration.inMilliseconds,
    );
    await controller.seekTo(Duration(milliseconds: targetMs));
  }

  Future<void> _toggleMute() async {
    final next = !_muted;
    setState(() => _muted = next);
    widget.onMutedChanged(next);
    await widget.controller.setVolume(next ? 0.0 : 1.0);
  }

  Future<void> _selectSpeed(double speed) async {
    setState(() => _speed = speed);
    widget.onSpeedChanged(speed);
    await widget.controller.setPlaybackSpeed(speed);
  }

  void _onScrubStart(double v) {
    setState(() {
      _scrubbing = true;
      _scrubMs = v;
    });
  }

  void _onScrubUpdate(double v) {
    setState(() => _scrubMs = v);
  }

  void _onScrubEnd(double v) {
    final seekGen = ++_seekGeneration;
    setState(() => _scrubMs = v);
    unawaited(
      widget.controller
          .seekTo(Duration(milliseconds: v.round()))
          .whenComplete(() {
            if (mounted && seekGen == _seekGeneration) {
              setState(() => _scrubbing = false);
            }
          }),
    );
  }

  @override
  Widget build(BuildContext context) {
    final controller = widget.controller;
    final value = controller.value;
    final canScrub = value.duration > Duration.zero;
    final showControls = _controlsVisible || !value.isPlaying;
    final accent = widget.palette.accentFor(Brightness.dark);
    final menuBg = widget.palette.panelElevatedFor(Brightness.dark);

    return Scaffold(
      backgroundColor: Colors.black,
      body: Stack(
        fit: StackFit.expand,
        children: [
          GestureDetector(
            key: const ValueKey('terminal-video-player-fullscreen-surface'),
            behavior: HitTestBehavior.opaque,
            onTap: () => setState(() => _controlsVisible = !_controlsVisible),
            child: Center(
              child: AspectRatio(
                aspectRatio: videoAspectRatio(value),
                child: VideoPlayer(controller),
              ),
            ),
          ),
          if (showControls) ...[
            // Top translucent header bar.
            Positioned(
              top: 0,
              left: 0,
              right: 0,
              child: DecoratedBox(
                decoration: BoxDecoration(
                  gradient: LinearGradient(
                    begin: Alignment.topCenter,
                    end: Alignment.bottomCenter,
                    colors: [
                      Colors.black.withValues(alpha: 0.72),
                      Colors.black.withValues(alpha: 0.0),
                    ],
                  ),
                ),
                child: SafeArea(
                  bottom: false,
                  child: Padding(
                    padding: const EdgeInsets.fromLTRB(12, 6, 8, 12),
                    child: Row(
                      children: [
                        Expanded(
                          child: Text(
                            widget.title ?? '',
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: const TextStyle(
                              color: Colors.white,
                              fontSize: 14,
                              fontWeight: FontWeight.w600,
                            ),
                          ),
                        ),
                        IconButton(
                          key: const ValueKey(
                            'terminal-video-player-fullscreen-exit',
                          ),
                          tooltip: 'Exit fullscreen',
                          color: Colors.white,
                          icon: const Icon(Icons.fullscreen_exit_rounded),
                          onPressed: () => Navigator.of(context).pop(),
                        ),
                      ],
                    ),
                  ),
                ),
              ),
            ),
            // Center transport controls (-10s, Play/Pause/Replay, +10s).
            Center(
              child: Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  _FullscreenCenterButton(
                    buttonKey: const ValueKey(
                      'terminal-video-player-skip-back',
                    ),
                    tooltip: 'Back 10 seconds',
                    icon: Icons.replay_10_rounded,
                    size: 46,
                    iconSize: 26,
                    onPressed: canScrub
                        ? () => unawaited(_skipBy(-_skipDelta))
                        : null,
                  ),
                  const SizedBox(width: 24),
                  _FullscreenCenterButton(
                    buttonKey: const ValueKey(
                      'terminal-video-player-fullscreen-play-pause',
                    ),
                    tooltip: videoPlaybackTooltip(value),
                    icon: videoPlaybackIcon(value),
                    size: 60,
                    iconSize: 34,
                    onPressed: () =>
                        unawaited(toggleVideoPlayPause(controller)),
                  ),
                  const SizedBox(width: 24),
                  _FullscreenCenterButton(
                    buttonKey: const ValueKey(
                      'terminal-video-player-skip-forward',
                    ),
                    tooltip: 'Forward 10 seconds',
                    icon: Icons.forward_10_rounded,
                    size: 46,
                    iconSize: 26,
                    onPressed: canScrub
                        ? () => unawaited(_skipBy(_skipDelta))
                        : null,
                  ),
                ],
              ),
            ),
            // Bottom translucent transport bar.
            Positioned(
              left: 0,
              right: 0,
              bottom: 0,
              child: DecoratedBox(
                decoration: BoxDecoration(
                  gradient: LinearGradient(
                    begin: Alignment.bottomCenter,
                    end: Alignment.topCenter,
                    colors: [
                      Colors.black.withValues(alpha: 0.78),
                      Colors.black.withValues(alpha: 0.0),
                    ],
                  ),
                ),
                child: SafeArea(
                  top: false,
                  child: Padding(
                    padding: const EdgeInsets.fromLTRB(8, 12, 8, 8),
                    child: TerminalVideoTransportBar(
                      value: value,
                      scrubbing: _scrubbing,
                      scrubMs: _scrubMs,
                      playbackSpeed: _speed,
                      muted: _muted,
                      foreground: Colors.white,
                      mutedForeground: Colors.white70,
                      accent: accent,
                      inactiveTrackColor: Colors.white.withValues(alpha: 0.28),
                      sliderOverlayColor: accent.withValues(alpha: 0.2),
                      speedBorderColor: Colors.white.withValues(alpha: 0.3),
                      menuBackground: menuBg,
                      scrubberKey: const ValueKey(
                        'terminal-video-player-fullscreen-scrubber',
                      ),
                      speedKey: const ValueKey(
                        'terminal-video-player-fullscreen-speed',
                      ),
                      muteKey: const ValueKey(
                        'terminal-video-player-fullscreen-mute',
                      ),
                      isFullscreen: true,
                      onScrubStart: _onScrubStart,
                      onScrubUpdate: _onScrubUpdate,
                      onScrubEnd: _onScrubEnd,
                      onTogglePlayPause: () =>
                          unawaited(toggleVideoPlayPause(controller)),
                      onSelectSpeed: (speed) => unawaited(_selectSpeed(speed)),
                      onToggleMute: () => unawaited(_toggleMute()),
                      onToggleFullscreen: () => Navigator.of(context).pop(),
                    ),
                  ),
                ),
              ),
            ),
          ],
        ],
      ),
    );
  }
}

class _FullscreenCenterButton extends StatelessWidget {
  const _FullscreenCenterButton({
    required this.tooltip,
    required this.icon,
    required this.size,
    required this.iconSize,
    required this.onPressed,
    this.buttonKey,
  });

  final Key? buttonKey;
  final String tooltip;
  final IconData icon;
  final double size;
  final double iconSize;
  final VoidCallback? onPressed;

  @override
  Widget build(BuildContext context) {
    final enabled = onPressed != null;
    return Tooltip(
      message: tooltip,
      child: Material(
        color: Colors.black.withValues(alpha: 0.56),
        shape: CircleBorder(
          side: BorderSide(color: Colors.white.withValues(alpha: 0.28)),
        ),
        clipBehavior: Clip.antiAlias,
        child: InkWell(
          key: buttonKey,
          onTap: onPressed,
          child: SizedBox(
            width: size,
            height: size,
            child: Icon(
              icon,
              size: iconSize,
              color: enabled
                  ? Colors.white
                  : Colors.white.withValues(alpha: 0.38),
            ),
          ),
        ),
      ),
    );
  }
}
