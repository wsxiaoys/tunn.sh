import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// The chromatic accent colour for an attention-worthy agent [state], or null
/// for passive states ([AgentState.working] and [AgentState.idle]) that do not
/// need human attention and render in toned-down monochrome instead.
Color? agentStatusColor(
  AgentState state,
  AppPalette palette,
  Brightness brightness,
) => switch (state) {
  AgentState.idle || AgentState.working => null,
  // Warm coral: urgent, but distinct from a hard error's red.
  AgentState.blocked => Color.lerp(
    palette.dangerFor(brightness),
    palette.warningFor(brightness),
    0.35,
  )!,
  AgentState.done => palette.success,
  AgentState.error => palette.dangerFor(brightness),
};

/// The dot colour for an agent [state] in compact status indicators: full
/// chromatic for urgent states ([AgentState.blocked], [AgentState.error]),
/// muted mint for [AgentState.done], muted monochrome for
/// [AgentState.working], and null for [AgentState.idle] so resting rows draw
/// nothing.
Color? agentStatusDotColor(
  AgentState state,
  AppPalette palette,
  Brightness brightness,
) => switch (state) {
  AgentState.blocked ||
  AgentState.error => agentStatusColor(state, palette, brightness),
  AgentState.done => palette.success.withValues(alpha: 0.5),
  AgentState.working => palette
      .foregroundFor(brightness)
      .withValues(alpha: 0.45),
  AgentState.idle => null,
};

/// Whether [state]'s compact dot is a hollow ring rather than a solid dot.
///
/// The shared tab status language: blocked / error are solid chromatic dots,
/// working is a hollow monochrome ring, done is a soft solid mint, and idle
/// draws nothing ([agentStatusDotColor] is null).
bool agentStatusDotIsRing(AgentState state) => state == AgentState.working;

/// A small status dot (solid by default, or a hollow ring when [outlined]).
class AgentStatusDot extends StatelessWidget {
  const AgentStatusDot({
    required this.color,
    this.size = 8,
    this.ring,
    this.outlined = false,
    super.key,
  });

  final Color color;
  final double size;

  /// An optional outline that separates a solid dot from what it overlaps.
  final Color? ring;

  /// Draws a hollow monochrome ring instead of a solid filled circle.
  final bool outlined;

  @override
  Widget build(BuildContext context) {
    final ring = this.ring;
    return Container(
      width: size,
      height: size,
      decoration: BoxDecoration(
        color: outlined ? Colors.transparent : color,
        shape: BoxShape.circle,
        border: outlined
            ? Border.all(color: color, width: 1.5)
            : (ring == null ? null : Border.all(color: ring, width: 1.5)),
      ),
    );
  }
}
