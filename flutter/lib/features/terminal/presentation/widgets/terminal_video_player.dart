import 'dart:async';
import 'dart:io';
import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:video_player/video_player.dart';

const List<double> _kPlaybackSpeeds = <double>[0.5, 1.0, 1.25, 1.5, 2.0];

String _formatVideoDuration(Duration duration) {
  final clamped = duration.isNegative ? Duration.zero : duration;
  final totalSeconds = clamped.inSeconds;
  final hours = totalSeconds ~/ 3600;
  final minutes = (totalSeconds % 3600) ~/ 60;
  final seconds = totalSeconds % 60;
  final ss = seconds.toString().padLeft(2, '0');
  if (hours > 0) {
    final mm = minutes.toString().padLeft(2, '0');
    return '$hours:$mm:$ss';
  }
  return '$minutes:$ss';
}

String _formatPlaybackSpeed(double speed) {
  if (speed == speed.roundToDouble()) {
    return '${speed.round()}×';
  }
  return '$speed×';
}

bool _isVideoCompleted(VideoPlayerValue value) {
  return value.duration > Duration.zero &&
      value.position >= value.duration &&
      !value.isPlaying;
}

/// Plays a local video file with tap-to-toggle playback, a subtle paused play
/// indicator, playback speed selection, fullscreen mode, and a bottom
/// scrub/transport bar styled with [AppPalette].
class TerminalVideoPlayer extends StatefulWidget {
  const TerminalVideoPlayer({
    required this.filePath,
    required this.palette,
    required this.brightness,
    this.title,
    super.key,
  });

  final String filePath;
  final String? title;
  final AppPalette palette;
  final Brightness brightness;

  @override
  State<TerminalVideoPlayer> createState() => _TerminalVideoPlayerState();
}

class _TerminalVideoPlayerState extends State<TerminalVideoPlayer> {
  VideoPlayerController? _controller;
  bool _initializing = true;
  String? _error;
  bool _muted = false;
  double _playbackSpeed = 1.0;
  bool _scrubbing = false;
  double _scrubMs = 0;
  VideoPlayerController? _fullscreenController;
  VideoPlayerController? _deferredDisposeController;
  int _initGeneration = 0;

  @override
  void initState() {
    super.initState();
    unawaited(_initController(resetState: false));
  }

  @override
  void didUpdateWidget(covariant TerminalVideoPlayer oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.filePath != widget.filePath) {
      unawaited(_initController());
    }
  }

  @override
  void dispose() {
    _initGeneration++;
    _disposeController();
    super.dispose();
  }

  void _disposeController() {
    final controller = _controller;
    _controller = null;
    if (controller != null) {
      controller.removeListener(_onControllerUpdated);
      if (identical(controller, _fullscreenController)) {
        // Defer disposal until _FullscreenVideoPlayerPageState.dispose() runs
        // after the pop transition finishes.
        _deferredDisposeController = controller;
      } else {
        unawaited(controller.dispose());
      }
    }
  }

  Future<void> _initController({bool resetState = true}) async {
    final generation = ++_initGeneration;
    _disposeController();
    if (resetState && mounted) {
      setState(() {
        _initializing = true;
        _error = null;
        _scrubbing = false;
        _scrubMs = 0;
      });
    }
    final controller = VideoPlayerController.file(File(widget.filePath));
    _controller = controller;
    controller.addListener(_onControllerUpdated);
    try {
      await controller.initialize();
      if (!mounted || generation != _initGeneration) {
        return;
      }
      if (_muted) {
        await controller.setVolume(0.0);
      }
      if (_playbackSpeed != 1.0) {
        await controller.setPlaybackSpeed(_playbackSpeed);
      }
      if (!mounted || generation != _initGeneration) {
        return;
      }
      setState(() {
        _initializing = false;
        if (controller.value.hasError) {
          _error = 'Could not play this video';
        }
      });
    } catch (_) {
      if (!mounted || generation != _initGeneration) {
        return;
      }
      setState(() {
        _initializing = false;
        _error = 'Could not play this video';
      });
    }
  }

  void _onControllerUpdated() {
    if (!mounted) {
      return;
    }
    final controller = _controller;
    if (controller == null) {
      return;
    }
    if (controller.value.hasError && _error == null) {
      setState(() {
        _error = 'Could not play this video';
      });
      return;
    }
    setState(() {});
  }

  Future<void> _togglePlayPause() async {
    final controller = _controller;
    if (controller == null || !controller.value.isInitialized) {
      return;
    }
    final value = controller.value;
    if (value.isPlaying) {
      await controller.pause();
    } else if (_isVideoCompleted(value)) {
      await controller.seekTo(Duration.zero);
      await controller.play();
    } else {
      await controller.play();
    }
  }

  Future<void> _setMuted(bool nextMuted) async {
    final controller = _controller;
    if (mounted) {
      setState(() => _muted = nextMuted);
    } else {
      _muted = nextMuted;
    }
    if (controller != null && controller.value.isInitialized) {
      await controller.setVolume(nextMuted ? 0.0 : 1.0);
    }
  }

  Future<void> _setPlaybackSpeed(double speed) async {
    final controller = _controller;
    if (mounted) {
      setState(() => _playbackSpeed = speed);
    } else {
      _playbackSpeed = speed;
    }
    if (controller != null && controller.value.isInitialized) {
      await controller.setPlaybackSpeed(speed);
    }
  }

  void _handleFullscreenDisposed(VideoPlayerController controller) {
    if (identical(_fullscreenController, controller)) {
      _fullscreenController = null;
    }
    if (identical(_deferredDisposeController, controller)) {
      _deferredDisposeController = null;
      unawaited(controller.dispose());
    }
    if (mounted) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          setState(() {});
        }
      });
    }
  }

  Future<void> _openFullscreen() async {
    final controller = _controller;
    if (_fullscreenController != null ||
        controller == null ||
        !controller.value.isInitialized) {
      return;
    }
    setState(() => _fullscreenController = controller);
    var routeMounted = false;
    try {
      await Navigator.of(context).push<void>(
        MaterialPageRoute<void>(
          fullscreenDialog: true,
          builder: (_) {
            routeMounted = true;
            return _FullscreenVideoPlayerPage(
              controller: controller,
              title: widget.title,
              palette: widget.palette,
              brightness: widget.brightness,
              initialMuted: _muted,
              initialSpeed: _playbackSpeed,
              onMutedChanged: (nextMuted) {
                if (mounted) {
                  setState(() => _muted = nextMuted);
                } else {
                  _muted = nextMuted;
                }
              },
              onSpeedChanged: (nextSpeed) {
                if (mounted) {
                  setState(() => _playbackSpeed = nextSpeed);
                } else {
                  _playbackSpeed = nextSpeed;
                }
              },
              onDisposed: () => _handleFullscreenDisposed(controller),
            );
          },
        ),
      );
    } finally {
      if (!routeMounted) {
        _handleFullscreenDisposed(controller);
      }
    }
  }

  @override
  Widget build(BuildContext context) {
    final palette = widget.palette;
    final brightness = widget.brightness;
    final foreground = palette.foregroundFor(brightness);
    final muted = palette.mutedForegroundFor(brightness);
    final accent = palette.accentFor(brightness);
    final hairline = palette.hairlineFor(brightness);

    if (_initializing) {
      return TunnSurfaceOverlay(
        loading: true,
        spinnerColor: accent,
        title: 'Preparing video…',
        titleStyle: TextStyle(
          color: muted,
          fontSize: 13,
          fontWeight: FontWeight.w500,
        ),
      );
    }

    final controller = _controller;
    if (_error != null ||
        controller == null ||
        !controller.value.isInitialized) {
      return Center(
        child: Padding(
          padding: const EdgeInsets.all(32),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              Icon(Icons.videocam_off_outlined, size: 40, color: muted),
              const SizedBox(height: 12),
              Text(
                _error ?? 'Could not play this video',
                textAlign: TextAlign.center,
                style: TextStyle(
                  color: foreground,
                  fontSize: 14,
                  fontWeight: FontWeight.w600,
                ),
              ),
            ],
          ),
        ),
      );
    }

    final value = controller.value;
    final duration = value.duration;
    final canScrub = duration > Duration.zero;
    final durationMs = math.max(1.0, duration.inMilliseconds.toDouble());
    final rawPositionMs = _scrubbing
        ? _scrubMs
        : value.position.inMilliseconds.toDouble();
    final clampedPositionMs = rawPositionMs.clamp(0.0, durationMs);
    final displayPosition = Duration(milliseconds: clampedPositionMs.round());
    final isPlaying = value.isPlaying;
    final isCompleted = _isVideoCompleted(value);
    final aspectRatio = value.aspectRatio > 0 ? value.aspectRatio : 16 / 9;

    const compactConstraints = BoxConstraints(minWidth: 36, minHeight: 36);

    return Column(
      children: [
        Expanded(
          child: ColoredBox(
            color: palette.canvasFor(brightness),
            child: identical(controller, _fullscreenController)
                ? const SizedBox.expand()
                : Center(
                    child: GestureDetector(
                      key: const ValueKey('terminal-video-player-surface'),
                      behavior: HitTestBehavior.opaque,
                      onTap: () => unawaited(_togglePlayPause()),
                      child: AspectRatio(
                        aspectRatio: aspectRatio,
                        child: Stack(
                          alignment: Alignment.center,
                          children: [
                            VideoPlayer(controller),
                            if (!isPlaying)
                              IgnorePointer(
                                child: Container(
                                  width: 56,
                                  height: 56,
                                  decoration: BoxDecoration(
                                    color: Colors.black.withValues(alpha: 0.56),
                                    shape: BoxShape.circle,
                                    border: Border.all(
                                      color: Colors.white.withValues(
                                        alpha: 0.28,
                                      ),
                                    ),
                                  ),
                                  alignment: Alignment.center,
                                  child: Icon(
                                    isCompleted
                                        ? Icons.replay_rounded
                                        : Icons.play_arrow_rounded,
                                    size: 32,
                                    color: Colors.white,
                                  ),
                                ),
                              ),
                          ],
                        ),
                      ),
                    ),
                  ),
          ),
        ),
        Container(
          padding: const EdgeInsets.fromLTRB(6, 4, 6, 8),
          decoration: BoxDecoration(
            color: palette.panelElevatedFor(brightness),
            border: Border(top: BorderSide(color: hairline)),
          ),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              SliderTheme(
                data: SliderTheme.of(context).copyWith(
                  trackHeight: 3,
                  activeTrackColor: accent,
                  inactiveTrackColor: hairline,
                  thumbColor: accent,
                  overlayColor: accent.withValues(alpha: 0.16),
                  thumbShape: const RoundSliderThumbShape(
                    enabledThumbRadius: 6,
                  ),
                  overlayShape: const RoundSliderOverlayShape(
                    overlayRadius: 14,
                  ),
                ),
                child: Slider(
                  key: const ValueKey('terminal-video-player-scrubber'),
                  min: 0,
                  max: durationMs,
                  value: clampedPositionMs,
                  onChangeStart: canScrub
                      ? (v) {
                          setState(() {
                            _scrubbing = true;
                            _scrubMs = v;
                          });
                        }
                      : null,
                  onChanged: canScrub
                      ? (v) {
                          setState(() => _scrubMs = v);
                        }
                      : null,
                  onChangeEnd: canScrub
                      ? (v) {
                          final generation = _initGeneration;
                          setState(() => _scrubMs = v);
                          unawaited(
                            controller
                                .seekTo(Duration(milliseconds: v.round()))
                                .whenComplete(() {
                                  if (mounted &&
                                      generation == _initGeneration) {
                                    setState(() => _scrubbing = false);
                                  }
                                }),
                          );
                        }
                      : null,
                ),
              ),
              Row(
                children: [
                  IconButton(
                    key: const ValueKey('terminal-video-player-play-pause'),
                    tooltip: isPlaying
                        ? 'Pause'
                        : (isCompleted ? 'Replay' : 'Play'),
                    color: foreground,
                    padding: EdgeInsets.zero,
                    constraints: compactConstraints,
                    visualDensity: VisualDensity.compact,
                    icon: Icon(
                      isPlaying
                          ? Icons.pause_rounded
                          : (isCompleted
                                ? Icons.replay_rounded
                                : Icons.play_arrow_rounded),
                      size: 22,
                    ),
                    onPressed: () => unawaited(_togglePlayPause()),
                  ),
                  const SizedBox(width: 2),
                  Expanded(
                    child: Text(
                      '${_formatVideoDuration(displayPosition)} / ${_formatVideoDuration(duration)}',
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: TextStyle(
                        color: muted,
                        fontSize: 12,
                        fontWeight: FontWeight.w500,
                        fontFeatures: const [FontFeature.tabularFigures()],
                      ),
                    ),
                  ),
                  _PlaybackSpeedMenuButton(
                    buttonKey: const ValueKey('terminal-video-player-speed'),
                    speed: _playbackSpeed,
                    foreground: foreground,
                    accent: accent,
                    hairline: hairline,
                    menuBackground: palette.panelElevatedFor(brightness),
                    onSelected: (speed) => unawaited(_setPlaybackSpeed(speed)),
                  ),
                  IconButton(
                    key: const ValueKey('terminal-video-player-mute'),
                    tooltip: _muted ? 'Unmute' : 'Mute',
                    color: foreground,
                    padding: EdgeInsets.zero,
                    constraints: compactConstraints,
                    visualDensity: VisualDensity.compact,
                    icon: Icon(
                      _muted
                          ? Icons.volume_off_rounded
                          : Icons.volume_up_rounded,
                      size: 20,
                    ),
                    onPressed: () => unawaited(_setMuted(!_muted)),
                  ),
                  IconButton(
                    key: const ValueKey('terminal-video-player-fullscreen'),
                    tooltip: 'Fullscreen',
                    color: foreground,
                    padding: EdgeInsets.zero,
                    constraints: compactConstraints,
                    visualDensity: VisualDensity.compact,
                    icon: const Icon(Icons.fullscreen_rounded, size: 22),
                    onPressed: () => unawaited(_openFullscreen()),
                  ),
                ],
              ),
            ],
          ),
        ),
      ],
    );
  }
}

class _PlaybackSpeedMenuButton extends StatelessWidget {
  const _PlaybackSpeedMenuButton({
    required this.speed,
    required this.foreground,
    required this.accent,
    required this.hairline,
    required this.menuBackground,
    required this.onSelected,
    this.buttonKey,
  });

  final Key? buttonKey;
  final double speed;
  final Color foreground;
  final Color accent;
  final Color hairline;
  final Color menuBackground;
  final ValueChanged<double> onSelected;

  @override
  Widget build(BuildContext context) {
    final isNonDefault = speed != 1.0;
    final tint = isNonDefault ? accent : foreground;

    return PopupMenuButton<double>(
      key: buttonKey,
      tooltip: 'Playback speed',
      initialValue: speed,
      color: menuBackground,
      onSelected: onSelected,
      itemBuilder: (_) => <PopupMenuEntry<double>>[
        for (final option in _kPlaybackSpeeds)
          PopupMenuItem<double>(
            value: option,
            height: 36,
            child: Row(
              mainAxisSize: MainAxisSize.min,
              children: [
                SizedBox(
                  width: 18,
                  child: option == speed
                      ? Icon(Icons.check_rounded, size: 16, color: accent)
                      : null,
                ),
                const SizedBox(width: 6),
                Text(
                  _formatPlaybackSpeed(option),
                  style: TextStyle(
                    color: option == speed ? accent : foreground,
                    fontSize: 13,
                    fontWeight: option == speed
                        ? FontWeight.w600
                        : FontWeight.w400,
                    fontFeatures: const [FontFeature.tabularFigures()],
                  ),
                ),
              ],
            ),
          ),
      ],
      child: Padding(
        padding: const EdgeInsets.symmetric(horizontal: 4, vertical: 6),
        child: Container(
          padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 3),
          decoration: BoxDecoration(
            color: isNonDefault
                ? accent.withValues(alpha: 0.14)
                : Colors.transparent,
            borderRadius: BorderRadius.circular(6),
            border: Border.all(
              color: isNonDefault ? accent.withValues(alpha: 0.5) : hairline,
            ),
          ),
          child: Text(
            _formatPlaybackSpeed(speed),
            style: TextStyle(
              color: tint,
              fontSize: 11.5,
              fontWeight: FontWeight.w600,
              height: 1.1,
              fontFeatures: const [FontFeature.tabularFigures()],
            ),
          ),
        ),
      ),
    );
  }
}

class _FullscreenVideoPlayerPage extends StatefulWidget {
  const _FullscreenVideoPlayerPage({
    required this.controller,
    required this.palette,
    required this.brightness,
    required this.initialMuted,
    required this.initialSpeed,
    required this.onMutedChanged,
    required this.onSpeedChanged,
    required this.onDisposed,
    this.title,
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
  State<_FullscreenVideoPlayerPage> createState() =>
      _FullscreenVideoPlayerPageState();
}

class _FullscreenVideoPlayerPageState
    extends State<_FullscreenVideoPlayerPage> {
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

  Future<void> _togglePlayPause() async {
    final controller = widget.controller;
    final value = controller.value;
    if (value.isPlaying) {
      await controller.pause();
    } else if (_isVideoCompleted(value)) {
      await controller.seekTo(Duration.zero);
      await controller.play();
    } else {
      await controller.play();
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

  @override
  Widget build(BuildContext context) {
    final controller = widget.controller;
    final value = controller.value;
    final duration = value.duration;
    final canScrub = duration > Duration.zero;
    final durationMs = math.max(1.0, duration.inMilliseconds.toDouble());
    final rawPositionMs = _scrubbing
        ? _scrubMs
        : value.position.inMilliseconds.toDouble();
    final clampedPositionMs = rawPositionMs.clamp(0.0, durationMs);
    final displayPosition = Duration(milliseconds: clampedPositionMs.round());
    final isPlaying = value.isPlaying;
    final isCompleted = _isVideoCompleted(value);
    final aspectRatio = value.aspectRatio > 0 ? value.aspectRatio : 16 / 9;
    final showControls = _controlsVisible || !isPlaying;
    final accent = widget.palette.accentFor(Brightness.dark);
    final menuBg = widget.palette.panelElevatedFor(Brightness.dark);

    const compactConstraints = BoxConstraints(minWidth: 36, minHeight: 36);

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
                aspectRatio: aspectRatio,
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
                    tooltip: isPlaying
                        ? 'Pause'
                        : (isCompleted ? 'Replay' : 'Play'),
                    icon: isPlaying
                        ? Icons.pause_rounded
                        : (isCompleted
                              ? Icons.replay_rounded
                              : Icons.play_arrow_rounded),
                    size: 60,
                    iconSize: 34,
                    onPressed: () => unawaited(_togglePlayPause()),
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
                    child: Column(
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        SliderTheme(
                          data: SliderTheme.of(context).copyWith(
                            trackHeight: 3,
                            activeTrackColor: accent,
                            inactiveTrackColor: Colors.white.withValues(
                              alpha: 0.28,
                            ),
                            thumbColor: accent,
                            overlayColor: accent.withValues(alpha: 0.2),
                            thumbShape: const RoundSliderThumbShape(
                              enabledThumbRadius: 6,
                            ),
                            overlayShape: const RoundSliderOverlayShape(
                              overlayRadius: 14,
                            ),
                          ),
                          child: Slider(
                            key: const ValueKey(
                              'terminal-video-player-fullscreen-scrubber',
                            ),
                            min: 0,
                            max: durationMs,
                            value: clampedPositionMs,
                            onChangeStart: canScrub
                                ? (v) {
                                    setState(() {
                                      _scrubbing = true;
                                      _scrubMs = v;
                                    });
                                  }
                                : null,
                            onChanged: canScrub
                                ? (v) {
                                    setState(() => _scrubMs = v);
                                  }
                                : null,
                            onChangeEnd: canScrub
                                ? (v) {
                                    final seekGen = ++_seekGeneration;
                                    setState(() => _scrubMs = v);
                                    unawaited(
                                      controller
                                          .seekTo(
                                            Duration(milliseconds: v.round()),
                                          )
                                          .whenComplete(() {
                                            if (mounted &&
                                                seekGen == _seekGeneration) {
                                              setState(
                                                () => _scrubbing = false,
                                              );
                                            }
                                          }),
                                    );
                                  }
                                : null,
                          ),
                        ),
                        Row(
                          children: [
                            IconButton(
                              tooltip: isPlaying
                                  ? 'Pause'
                                  : (isCompleted ? 'Replay' : 'Play'),
                              color: Colors.white,
                              padding: EdgeInsets.zero,
                              constraints: compactConstraints,
                              visualDensity: VisualDensity.compact,
                              icon: Icon(
                                isPlaying
                                    ? Icons.pause_rounded
                                    : (isCompleted
                                          ? Icons.replay_rounded
                                          : Icons.play_arrow_rounded),
                                size: 22,
                              ),
                              onPressed: () => unawaited(_togglePlayPause()),
                            ),
                            const SizedBox(width: 2),
                            Expanded(
                              child: Text(
                                '${_formatVideoDuration(displayPosition)} / ${_formatVideoDuration(duration)}',
                                maxLines: 1,
                                overflow: TextOverflow.ellipsis,
                                style: const TextStyle(
                                  color: Colors.white70,
                                  fontSize: 12,
                                  fontWeight: FontWeight.w500,
                                  fontFeatures: [FontFeature.tabularFigures()],
                                ),
                              ),
                            ),
                            _PlaybackSpeedMenuButton(
                              buttonKey: const ValueKey(
                                'terminal-video-player-fullscreen-speed',
                              ),
                              speed: _speed,
                              foreground: Colors.white,
                              accent: accent,
                              hairline: Colors.white.withValues(alpha: 0.3),
                              menuBackground: menuBg,
                              onSelected: (speed) =>
                                  unawaited(_selectSpeed(speed)),
                            ),
                            IconButton(
                              key: const ValueKey(
                                'terminal-video-player-fullscreen-mute',
                              ),
                              tooltip: _muted ? 'Unmute' : 'Mute',
                              color: Colors.white,
                              padding: EdgeInsets.zero,
                              constraints: compactConstraints,
                              visualDensity: VisualDensity.compact,
                              icon: Icon(
                                _muted
                                    ? Icons.volume_off_rounded
                                    : Icons.volume_up_rounded,
                                size: 20,
                              ),
                              onPressed: () => unawaited(_toggleMute()),
                            ),
                            IconButton(
                              tooltip: 'Exit fullscreen',
                              color: Colors.white,
                              padding: EdgeInsets.zero,
                              constraints: compactConstraints,
                              visualDensity: VisualDensity.compact,
                              icon: const Icon(
                                Icons.fullscreen_exit_rounded,
                                size: 22,
                              ),
                              onPressed: () => Navigator.of(context).pop(),
                            ),
                          ],
                        ),
                      ],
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
