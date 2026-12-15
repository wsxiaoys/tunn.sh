import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:video_player/video_player.dart';

const List<double> kTerminalVideoPlaybackSpeeds = <double>[
  0.5,
  1.0,
  1.25,
  1.5,
  2.0,
];

String formatVideoDuration(Duration duration) {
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

String formatPlaybackSpeed(double speed) {
  if (speed == speed.roundToDouble()) {
    return '${speed.round()}×';
  }
  return '$speed×';
}

bool isVideoCompleted(VideoPlayerValue value) {
  return value.duration > Duration.zero &&
      value.position >= value.duration &&
      !value.isPlaying;
}

double videoAspectRatio(VideoPlayerValue value) {
  return value.aspectRatio > 0 ? value.aspectRatio : 16 / 9;
}

String videoPlaybackTooltip(VideoPlayerValue value) {
  if (value.isPlaying) {
    return 'Pause';
  }
  return isVideoCompleted(value) ? 'Replay' : 'Play';
}

IconData videoPlaybackIcon(VideoPlayerValue value) {
  if (value.isPlaying) {
    return Icons.pause_rounded;
  }
  return isVideoCompleted(value)
      ? Icons.replay_rounded
      : Icons.play_arrow_rounded;
}

Future<void> toggleVideoPlayPause(VideoPlayerController? controller) async {
  if (controller == null || !controller.value.isInitialized) {
    return;
  }
  final value = controller.value;
  if (value.isPlaying) {
    await controller.pause();
  } else if (isVideoCompleted(value)) {
    await controller.seekTo(Duration.zero);
    await controller.play();
  } else {
    await controller.play();
  }
}

/// Shared bottom scrub-bar + transport controls used by both inline and
/// fullscreen video players.
class TerminalVideoTransportBar extends StatelessWidget {
  const TerminalVideoTransportBar({
    required this.value,
    required this.scrubbing,
    required this.scrubMs,
    required this.playbackSpeed,
    required this.muted,
    required this.foreground,
    required this.mutedForeground,
    required this.accent,
    required this.inactiveTrackColor,
    required this.sliderOverlayColor,
    required this.speedBorderColor,
    required this.menuBackground,
    required this.onScrubStart,
    required this.onScrubUpdate,
    required this.onScrubEnd,
    required this.onTogglePlayPause,
    required this.onSelectSpeed,
    required this.onToggleMute,
    required this.onToggleFullscreen,
    required this.isFullscreen,
    this.scrubberKey,
    this.playPauseKey,
    this.speedKey,
    this.muteKey,
    this.fullscreenKey,
    super.key,
  });

  static const BoxConstraints _compactConstraints = BoxConstraints(
    minWidth: 36,
    minHeight: 36,
  );

  final VideoPlayerValue value;
  final bool scrubbing;
  final double scrubMs;
  final double playbackSpeed;
  final bool muted;
  final Color foreground;
  final Color mutedForeground;
  final Color accent;
  final Color inactiveTrackColor;
  final Color sliderOverlayColor;
  final Color speedBorderColor;
  final Color menuBackground;
  final ValueChanged<double> onScrubStart;
  final ValueChanged<double> onScrubUpdate;
  final ValueChanged<double> onScrubEnd;
  final VoidCallback onTogglePlayPause;
  final ValueChanged<double> onSelectSpeed;
  final VoidCallback onToggleMute;
  final VoidCallback onToggleFullscreen;
  final bool isFullscreen;
  final Key? scrubberKey;
  final Key? playPauseKey;
  final Key? speedKey;
  final Key? muteKey;
  final Key? fullscreenKey;

  @override
  Widget build(BuildContext context) {
    final duration = value.duration;
    final canScrub = duration > Duration.zero;
    final durationMs = math.max(1.0, duration.inMilliseconds.toDouble());
    final rawPositionMs = scrubbing
        ? scrubMs
        : value.position.inMilliseconds.toDouble();
    final clampedPositionMs = rawPositionMs.clamp(0.0, durationMs);
    final displayPosition = Duration(milliseconds: clampedPositionMs.round());

    return Column(
      mainAxisSize: MainAxisSize.min,
      children: [
        SliderTheme(
          data: SliderTheme.of(context).copyWith(
            trackHeight: 3,
            activeTrackColor: accent,
            inactiveTrackColor: inactiveTrackColor,
            thumbColor: accent,
            overlayColor: sliderOverlayColor,
            thumbShape: const RoundSliderThumbShape(enabledThumbRadius: 6),
            overlayShape: const RoundSliderOverlayShape(overlayRadius: 14),
          ),
          child: Slider(
            key: scrubberKey,
            min: 0,
            max: durationMs,
            value: clampedPositionMs,
            onChangeStart: canScrub ? onScrubStart : null,
            onChanged: canScrub ? onScrubUpdate : null,
            onChangeEnd: canScrub ? onScrubEnd : null,
          ),
        ),
        Row(
          children: [
            IconButton(
              key: playPauseKey,
              tooltip: videoPlaybackTooltip(value),
              color: foreground,
              padding: EdgeInsets.zero,
              constraints: _compactConstraints,
              visualDensity: VisualDensity.compact,
              icon: Icon(videoPlaybackIcon(value), size: 22),
              onPressed: onTogglePlayPause,
            ),
            const SizedBox(width: 2),
            Expanded(
              child: Text(
                '${formatVideoDuration(displayPosition)} / ${formatVideoDuration(duration)}',
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                style: TextStyle(
                  color: mutedForeground,
                  fontSize: 12,
                  fontWeight: FontWeight.w500,
                  fontFeatures: const [FontFeature.tabularFigures()],
                ),
              ),
            ),
            TerminalVideoSpeedMenuButton(
              buttonKey: speedKey,
              speed: playbackSpeed,
              foreground: foreground,
              accent: accent,
              hairline: speedBorderColor,
              menuBackground: menuBackground,
              onSelected: onSelectSpeed,
            ),
            IconButton(
              key: muteKey,
              tooltip: muted ? 'Unmute' : 'Mute',
              color: foreground,
              padding: EdgeInsets.zero,
              constraints: _compactConstraints,
              visualDensity: VisualDensity.compact,
              icon: Icon(
                muted ? Icons.volume_off_rounded : Icons.volume_up_rounded,
                size: 20,
              ),
              onPressed: onToggleMute,
            ),
            IconButton(
              key: fullscreenKey,
              tooltip: isFullscreen ? 'Exit fullscreen' : 'Fullscreen',
              color: foreground,
              padding: EdgeInsets.zero,
              constraints: _compactConstraints,
              visualDensity: VisualDensity.compact,
              icon: Icon(
                isFullscreen
                    ? Icons.fullscreen_exit_rounded
                    : Icons.fullscreen_rounded,
                size: 22,
              ),
              onPressed: onToggleFullscreen,
            ),
          ],
        ),
      ],
    );
  }
}

class TerminalVideoSpeedMenuButton extends StatelessWidget {
  const TerminalVideoSpeedMenuButton({
    required this.speed,
    required this.foreground,
    required this.accent,
    required this.hairline,
    required this.menuBackground,
    required this.onSelected,
    this.buttonKey,
    super.key,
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
        for (final option in kTerminalVideoPlaybackSpeeds)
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
                  formatPlaybackSpeed(option),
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
            formatPlaybackSpeed(speed),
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
