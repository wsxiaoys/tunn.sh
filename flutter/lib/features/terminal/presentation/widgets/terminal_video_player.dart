import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_video_fullscreen_page.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_video_playback_controls.dart';
import 'package:video_player/video_player.dart';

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
        // Defer disposal until TerminalVideoFullscreenPage's dispose() runs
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

  void _syncMuted(bool nextMuted) {
    if (mounted) {
      setState(() => _muted = nextMuted);
    } else {
      _muted = nextMuted;
    }
  }

  void _syncPlaybackSpeed(double speed) {
    if (mounted) {
      setState(() => _playbackSpeed = speed);
    } else {
      _playbackSpeed = speed;
    }
  }

  Future<void> _setMuted(bool nextMuted) async {
    final controller = _controller;
    _syncMuted(nextMuted);
    if (controller != null && controller.value.isInitialized) {
      await controller.setVolume(nextMuted ? 0.0 : 1.0);
    }
  }

  Future<void> _setPlaybackSpeed(double speed) async {
    final controller = _controller;
    _syncPlaybackSpeed(speed);
    if (controller != null && controller.value.isInitialized) {
      await controller.setPlaybackSpeed(speed);
    }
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

  void _onScrubEnd(VideoPlayerController controller, double v) {
    final generation = _initGeneration;
    setState(() => _scrubMs = v);
    unawaited(
      controller.seekTo(Duration(milliseconds: v.round())).whenComplete(() {
        if (mounted && generation == _initGeneration) {
          setState(() => _scrubbing = false);
        }
      }),
    );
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
            return TerminalVideoFullscreenPage(
              controller: controller,
              title: widget.title,
              palette: widget.palette,
              brightness: widget.brightness,
              initialMuted: _muted,
              initialSpeed: _playbackSpeed,
              onMutedChanged: _syncMuted,
              onSpeedChanged: _syncPlaybackSpeed,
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
    final isPlaying = value.isPlaying;
    final isCompleted = isVideoCompleted(value);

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
                      onTap: () => unawaited(toggleVideoPlayPause(controller)),
                      child: AspectRatio(
                        aspectRatio: videoAspectRatio(value),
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
          child: TerminalVideoTransportBar(
            value: value,
            scrubbing: _scrubbing,
            scrubMs: _scrubMs,
            playbackSpeed: _playbackSpeed,
            muted: _muted,
            foreground: foreground,
            mutedForeground: muted,
            accent: accent,
            inactiveTrackColor: hairline,
            sliderOverlayColor: accent.withValues(alpha: 0.16),
            speedBorderColor: hairline,
            menuBackground: palette.panelElevatedFor(brightness),
            scrubberKey: const ValueKey('terminal-video-player-scrubber'),
            playPauseKey: const ValueKey('terminal-video-player-play-pause'),
            speedKey: const ValueKey('terminal-video-player-speed'),
            muteKey: const ValueKey('terminal-video-player-mute'),
            fullscreenKey: const ValueKey('terminal-video-player-fullscreen'),
            isFullscreen: false,
            onScrubStart: _onScrubStart,
            onScrubUpdate: _onScrubUpdate,
            onScrubEnd: (v) => _onScrubEnd(controller, v),
            onTogglePlayPause: () =>
                unawaited(toggleVideoPlayPause(controller)),
            onSelectSpeed: (speed) => unawaited(_setPlaybackSpeed(speed)),
            onToggleMute: () => unawaited(_setMuted(!_muted)),
            onToggleFullscreen: () => unawaited(_openFullscreen()),
          ),
        ),
      ],
    );
  }
}
