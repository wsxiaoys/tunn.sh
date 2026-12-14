import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

void main() {
  group('agentStatusDotColor vs agentStatusColor', () {
    for (final brightness in Brightness.values) {
      test(
        'done dot uses muted success while alert color stays full ($brightness)',
        () {
          const palette = AppPalette.catppuccin;

          expect(
            agentStatusDotColor(AgentState.done, palette, brightness),
            palette.success.withValues(alpha: 0.5),
          );
          expect(
            agentStatusColor(AgentState.done, palette, brightness),
            palette.success,
          );
        },
      );

      test('other states map to expected dot colors ($brightness)', () {
        const palette = AppPalette.catppuccin;

        expect(
          agentStatusDotColor(AgentState.blocked, palette, brightness),
          agentStatusColor(AgentState.blocked, palette, brightness),
        );
        expect(
          agentStatusDotColor(AgentState.error, palette, brightness),
          palette.dangerFor(brightness),
        );
        expect(
          agentStatusDotColor(AgentState.working, palette, brightness),
          palette.foregroundFor(brightness).withValues(alpha: 0.45),
        );
        expect(
          agentStatusDotColor(AgentState.idle, palette, brightness),
          isNull,
        );
      });
    }
  });
}
