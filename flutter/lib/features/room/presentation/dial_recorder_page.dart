import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/dial_probe.dart';
import 'package:tunn_app/features/room/domain/dial_recorder.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/presentation/dial_recorder_controller.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

const List<Duration> _holdDurationOptions = <Duration>[
  Duration(seconds: 15),
  Duration(seconds: 45),
  Duration(seconds: 90),
];

/// No-terminal diagnostic recorder page that keeps the screen awake, probes all
/// online nodes in the room (`netcheck` → `tunn ping` + lightweight `TunnDial`
/// session hold), records live route transitions, and shares the full log via
/// Feedback.
class DialRecorderPage extends StatefulWidget {
  const DialRecorderPage({
    required this.palette,
    this.controller,
    this.roomController,
    this.netcheckProbe,
    this.pingProbe,
    this.dialProbe,
    this.debugLogStore,
    this.onSubmitFeedback,
    this.relayHostKey = '',
    this.setWakelock,
    this.clock = DateTime.now,
    this.autoStart = false,
    this.initialHoldDuration,
    this.initialLoop,
    this.initialAutoShareFeedback,
    super.key,
  }) : assert(
         controller != null ||
             (roomController != null &&
                 netcheckProbe != null &&
                 pingProbe != null &&
                 debugLogStore != null),
         'Provide either controller or roomController, netcheckProbe, '
         'pingProbe, and debugLogStore.',
       );

  final AppPalette palette;
  final DialRecorderController? controller;
  final RoomController? roomController;
  final NetcheckProbe? netcheckProbe;
  final PingProbe? pingProbe;
  final DialProbe? dialProbe;
  final DebugLogStore? debugLogStore;
  final DialRecorderFeedbackSubmitter? onSubmitFeedback;
  final String relayHostKey;
  final Future<void> Function(bool enabled)? setWakelock;
  final DateTime Function() clock;
  final bool autoStart;
  final Duration? initialHoldDuration;
  final bool? initialLoop;
  final bool? initialAutoShareFeedback;

  @override
  State<DialRecorderPage> createState() => _DialRecorderPageState();
}

class _DialRecorderPageState extends State<DialRecorderPage> {
  DialRecorderController? _ownedController;

  DialRecorderController get _controller =>
      widget.controller ?? _ownedController!;

  @override
  void initState() {
    super.initState();
    if (widget.controller == null) {
      _ownedController = DialRecorderController(
        roomController: widget.roomController!,
        netcheckProbe: widget.netcheckProbe!,
        pingProbe: widget.pingProbe!,
        dialProbe: widget.dialProbe,
        debugLogStore: widget.debugLogStore!,
        onSubmitFeedback: widget.onSubmitFeedback,
        relayHostKey: widget.relayHostKey,
        setWakelock: widget.setWakelock,
        clock: widget.clock,
        holdDuration:
            widget.initialHoldDuration ?? const Duration(seconds: 45),
        loop: widget.initialLoop ?? false,
        autoShareFeedback: widget.initialAutoShareFeedback ?? true,
      );
    }
    if (widget.autoStart) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted) return;
        unawaited(_controller.start());
      });
    }
  }

  @override
  void dispose() {
    _ownedController?.dispose();
    super.dispose();
  }

  Future<void> _shareFeedback() async {
    await _controller.shareFeedback();
    if (!mounted) return;
    if (_controller.statusError != null) {
      showTunnToast(context, 'Feedback upload failed');
    } else if (_controller.feedbackSubmitted) {
      showTunnToast(context, 'Diagnostics shared via Feedback');
    }
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('Network diagnostic')),
      body: TunnBackdrop(
        palette: widget.palette,
        child: SafeArea(
          child: ListenableBuilder(
            listenable: _controller,
            builder: (context, _) {
              return SingleChildScrollView(
                padding: const EdgeInsets.fromLTRB(
                  TunnSpace.lg,
                  TunnSpace.md,
                  TunnSpace.lg,
                  TunnSpace.xxl,
                ),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.stretch,
                  children: [
                    _StatusCard(
                      controller: _controller,
                      palette: widget.palette,
                    ),
                    const SizedBox(height: TunnSpace.lg),
                    _ControlsCard(
                      controller: _controller,
                      palette: widget.palette,
                      onShareFeedback: () => unawaited(_shareFeedback()),
                    ),
                    const SizedBox(height: TunnSpace.xl),
                    const TunnSectionLabel('Timeline'),
                    const SizedBox(height: TunnSpace.md),
                    _TimelineCard(events: _controller.events),
                  ],
                ),
              );
            },
          ),
        ),
      ),
    );
  }
}

class _StatusCard extends StatelessWidget {
  const _StatusCard({required this.controller, required this.palette});

  final DialRecorderController controller;
  final AppPalette palette;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final brightness = theme.brightness;
    final accent = palette.accentFor(brightness);
    final warning = palette.warningFor(brightness);
    final danger = palette.dangerFor(brightness);
    final muted = theme.textTheme.bodySmall?.copyWith(
      color: scheme.onSurfaceVariant,
    );

    final IconData icon;
    final Color? tint;
    final String headline;
    final String detail;

    if (controller.isSubmittingFeedback ||
        controller.phase == DialRecorderPhase.submitting) {
      icon = Icons.cloud_upload_outlined;
      tint = accent;
      headline = 'Submitting';
      detail = 'Uploading timeline and debug log via Feedback…';
    } else if (controller.isRecording) {
      icon = Icons.radar_outlined;
      tint = accent;
      headline = controller.round > 0
          ? 'Recording · Round ${controller.round}'
          : 'Recording';
      detail = _activePhaseDetail(controller);
    } else if (controller.phase == DialRecorderPhase.failed ||
        controller.statusError != null) {
      icon = Icons.error_outline_rounded;
      tint = danger;
      headline = 'Error';
      detail = controller.statusError ?? 'Recording failed.';
    } else if (controller.feedbackSubmitted) {
      icon = Icons.check_circle_outline_rounded;
      tint = accent;
      headline = 'Submitted';
      detail = 'Diagnostics and debug log uploaded via Feedback.';
    } else if (controller.phase == DialRecorderPhase.done) {
      icon = Icons.check_circle_outline_rounded;
      tint = accent;
      headline = 'Done';
      detail = '${controller.events.length} event(s) captured.';
    } else {
      icon = Icons.fiber_manual_record_outlined;
      tint = null;
      headline = 'Idle';
      detail = 'Ready to probe all online nodes in this room.';
    }

    final route = controller.activeRoute;
    final remaining = controller.holdRemaining;

    return Card(
      key: const ValueKey('dial-recorder-status-card'),
      elevation: 0,
      color: scheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.lg),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Row(
              children: [
                TunnIconWell.icon(icon, tint: tint),
                const SizedBox(width: TunnSpace.md),
                Expanded(
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      Text(
                        headline,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TunnListRow.titleStyleOf(context),
                      ),
                      const SizedBox(height: 2),
                      Text(
                        detail,
                        maxLines: 2,
                        overflow: TextOverflow.ellipsis,
                        style: muted,
                      ),
                    ],
                  ),
                ),
                if (controller.isRecording || controller.isSubmittingFeedback)
                  const SizedBox.square(
                    dimension: 18,
                    child: CircularProgressIndicator(strokeWidth: 2),
                  ),
              ],
            ),
            if (controller.isRecording &&
                (route != null || remaining != null)) ...[
              const SizedBox(height: TunnSpace.md),
              Wrap(
                spacing: TunnSpace.sm,
                runSpacing: TunnSpace.xs,
                crossAxisAlignment: WrapCrossAlignment.center,
                children: [
                  if (route != null)
                    TunnStatusPill(
                      label: _formatRouteLabel(route),
                      color: route.linkDown
                          ? warning
                          : (route.kind == TunnelRouteKind.relay
                                ? warning
                                : accent),
                    ),
                  if (remaining != null)
                    Text(
                      '${remaining.inSeconds}s left',
                      style: theme.textTheme.bodySmall?.copyWith(
                        fontFamily: kMonospaceFontFamily,
                        fontFamilyFallback: kMonospaceFontFallback,
                        color: scheme.onSurfaceVariant,
                      ),
                    ),
                ],
              ),
            ],
            if (controller.isRecording) ...[
              const SizedBox(height: TunnSpace.md),
              Row(
                children: [
                  Icon(
                    Icons.light_mode_outlined,
                    size: 14,
                    color: scheme.onSurfaceVariant,
                  ),
                  const SizedBox(width: TunnSpace.xs),
                  Expanded(
                    child: Text(
                      'Screen stays awake while recording',
                      style: muted,
                    ),
                  ),
                ],
              ),
            ],
          ],
        ),
      ),
    );
  }

  static String _activePhaseDetail(DialRecorderController controller) {
    final node = controller.activeNode;
    return switch (controller.phase) {
      DialRecorderPhase.netcheck => 'Running relay netcheck…',
      DialRecorderPhase.pinging =>
        node != null ? 'Pinging $node…' : 'Pinging node…',
      DialRecorderPhase.holding =>
        node != null ? 'Holding dial session on $node' : 'Holding dial session',
      DialRecorderPhase.submitting => 'Submitting via Feedback…',
      _ => 'Probing online nodes…',
    };
  }

  static String _formatRouteLabel(TunnelRoute route) {
    final rttMs = route.rtt.inMilliseconds;
    final routeName =
        route.kind == TunnelRouteKind.peerRelay && route.amp
            ? 'amp'
            : route.kind;
    final base = rttMs > 0 ? '$routeName · ${rttMs}ms' : routeName;
    if (route.linkDown) {
      return '$base · reconnecting';
    }
    return base;
  }
}

class _ControlsCard extends StatelessWidget {
  const _ControlsCard({
    required this.controller,
    required this.palette,
    required this.onShareFeedback,
  });

  final DialRecorderController controller;
  final AppPalette palette;
  final VoidCallback onShareFeedback;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final brightness = theme.brightness;
    final accent = palette.accentFor(brightness);
    final danger = palette.dangerFor(brightness);
    final muted = theme.textTheme.bodySmall?.copyWith(
      color: scheme.onSurfaceVariant,
    );
    final showShareButton =
        !controller.isRecording && controller.events.isNotEmpty;
    final holdOptions = <Duration>[
      ..._holdDurationOptions,
      if (!_holdDurationOptions.contains(controller.holdDuration))
        controller.holdDuration,
    ]..sort();

    return Card(
      key: const ValueKey('dial-recorder-controls-card'),
      elevation: 0,
      color: scheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.lg),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Text('Hold duration per node', style: muted),
            const SizedBox(height: TunnSpace.sm),
            Wrap(
              spacing: TunnSpace.sm,
              children: [
                for (final option in holdOptions)
                  ChoiceChip(
                    key: ValueKey('dial-recorder-hold-${option.inSeconds}s'),
                    label: Text('${option.inSeconds}s'),
                    selected: controller.holdDuration == option,
                    onSelected: controller.isRecording
                        ? null
                        : (selected) {
                            if (selected) {
                              controller.holdDuration = option;
                            }
                          },
                  ),
              ],
            ),
            const SizedBox(height: TunnSpace.md),
            Divider(height: 1, thickness: 1, color: scheme.outlineVariant),
            const SizedBox(height: TunnSpace.sm),
            Row(
              children: [
                Expanded(
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Text(
                        'Loop continuously',
                        style: TunnListRow.titleStyleOf(context),
                      ),
                      const SizedBox(height: 2),
                      Text(
                        'Repeat netcheck, ping, and dial holds until stopped',
                        style: muted,
                      ),
                    ],
                  ),
                ),
                const SizedBox(width: TunnSpace.sm),
                Switch.adaptive(
                  key: const ValueKey('dial-recorder-loop-switch'),
                  value: controller.loop,
                  activeThumbColor: accent,
                  activeTrackColor: accent.withValues(alpha: 0.45),
                  materialTapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  onChanged: (value) => controller.loop = value,
                ),
              ],
            ),
            const SizedBox(height: TunnSpace.md),
            Row(
              children: [
                Expanded(
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Text(
                        'Auto-share via Feedback',
                        style: TunnListRow.titleStyleOf(context),
                      ),
                      const SizedBox(height: 2),
                      Text(
                        'Anonymize node names & IPs, then upload timeline and debug.log when done',
                        style: muted,
                      ),
                    ],
                  ),
                ),
                const SizedBox(width: TunnSpace.sm),
                Switch.adaptive(
                  key: const ValueKey('dial-recorder-autoshare-switch'),
                  value: controller.autoShareFeedback,
                  activeThumbColor: accent,
                  activeTrackColor: accent.withValues(alpha: 0.45),
                  materialTapTargetSize: MaterialTapTargetSize.shrinkWrap,
                  onChanged: (value) => controller.autoShareFeedback = value,
                ),
              ],
            ),
            const SizedBox(height: TunnSpace.lg),
            FilledButton.icon(
              key: const ValueKey('dial-recorder-toggle-button'),
              style: controller.isRecording
                  ? FilledButton.styleFrom(
                      backgroundColor: danger,
                      foregroundColor: scheme.onError,
                    )
                  : null,
              onPressed: controller.isRecording
                  ? controller.stop
                  : (controller.isSubmittingFeedback
                        ? null
                        : () => unawaited(controller.start())),
              icon: Icon(
                controller.isRecording
                    ? Icons.stop_rounded
                    : Icons.fiber_manual_record_rounded,
              ),
              label: Text(
                controller.isRecording ? 'Stop diagnostic' : 'Run diagnostic',
              ),
            ),
            if (showShareButton) ...[
              const SizedBox(height: TunnSpace.sm),
              OutlinedButton.icon(
                key: const ValueKey('dial-recorder-share-button'),
                onPressed: controller.isSubmittingFeedback
                    ? null
                    : onShareFeedback,
                icon: const Icon(Icons.send_outlined),
                label: const Text('Share via Feedback'),
              ),
            ],
          ],
        ),
      ),
    );
  }
}

class _TimelineCard extends StatelessWidget {
  const _TimelineCard({required this.events});

  final List<DialRecorderEvent> events;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final mono = theme.textTheme.bodySmall?.copyWith(
      fontFamily: kMonospaceFontFamily,
      fontFamilyFallback: kMonospaceFontFallback,
      height: 1.4,
    );

    return Card(
      key: const ValueKey('dial-recorder-timeline'),
      elevation: 0,
      color: scheme.surfaceContainerHighest,
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.lg),
        child: events.isEmpty
            ? Text(
                'Start a recording to probe all online nodes and capture '
                'tunnel logs.',
                style: theme.textTheme.bodyMedium?.copyWith(
                  color: scheme.onSurfaceVariant,
                  height: 1.35,
                ),
              )
            : SelectableText(
                events.map((event) => event.formatLine()).join('\n'),
                style: mono,
              ),
      ),
    );
  }
}
