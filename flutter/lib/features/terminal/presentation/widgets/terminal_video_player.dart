import 'dart:async';
import 'dart:io';
import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:video_player/video_player.dart';

/// Plays a local video file with tap-to-toggle playback, a subtle paused play
/// indicator, and a bottom scrub/transport bar styled with [AppPalette].
class TerminalVideoPlayer extends StatefulWidget {
  const TerminalVideoPlayer({
    required this.filePath,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final String filePath;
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
  bool _scrubbing = false;
  double _scrubMs = 0;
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
      unawaited(controller.dispose());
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

  bool _isCompleted(VideoPlayerValue value) {
    return value.duration > Duration.zero &&
        value.position >= value.duration &&
        !value.isPlaying;
  }

  Future<void> _togglePlayPause() async {
    final controller = _controller;
    if (controller == null || !controller.value.isInitialized) {
      return;
    }
    final value = controller.value;
    if (value.isPlaying) {
      await controller.pause();
    } else if (_isCompleted(value)) {
      await controller.seekTo(Duration.zero);
      await controller.play();
    } else {
      await controller.play();
    }
  }

  Future<void> _toggleMute() async {
    final controller = _controller;
    final nextMuted = !_muted;
    setState(() => _muted = nextMuted);
    if (controller != null && controller.value.isInitialized) {
      await controller.setVolume(nextMuted ? 0.0 : 1.0);
    }
  }

  static String _formatDuration(Duration duration) {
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
    final isCompleted = _isCompleted(value);
    final aspectRatio = value.aspectRatio > 0 ? value.aspectRatio : 16 / 9;

    return Column(
      children: [
        Expanded(
          child: ColoredBox(
            color: palette.canvasFor(brightness),
            child: Center(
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
                                color: Colors.white.withValues(alpha: 0.28),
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
          padding: const EdgeInsets.fromLTRB(8, 4, 8, 8),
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
                    visualDensity: VisualDensity.compact,
                    icon: Icon(
                      isPlaying
                          ? Icons.pause_rounded
                          : (isCompleted
                                ? Icons.replay_rounded
                                : Icons.play_arrow_rounded),
                    ),
                    onPressed: () => unawaited(_togglePlayPause()),
                  ),
                  const SizedBox(width: 4),
                  Text(
                    '${_formatDuration(displayPosition)} / ${_formatDuration(duration)}',
                    style: TextStyle(
                      color: muted,
                      fontSize: 12,
                      fontWeight: FontWeight.w500,
                      fontFeatures: const [FontFeature.tabularFigures()],
                    ),
                  ),
                  const Spacer(),
                  IconButton(
                    key: const ValueKey('terminal-video-player-mute'),
                    tooltip: _muted ? 'Unmute' : 'Mute',
                    color: foreground,
                    visualDensity: VisualDensity.compact,
                    icon: Icon(
                      _muted
                          ? Icons.volume_off_rounded
                          : Icons.volume_up_rounded,
                    ),
                    onPressed: () => unawaited(_toggleMute()),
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
