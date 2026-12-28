import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

/// The display slots for muxer [tab] ([resolveAgentRowDisplay] over the tab's
/// own title, harness, status and location).
///
/// Every surface that names a tab — the tab selector rows, the iPad header's
/// current-tab chip and the iPad sidebar leaves — reads its title from
/// [AgentRowDisplay.primaryText] here, so phone and iPad name a tab the same.
AgentRowDisplay resolveTerminalTabDisplay(TerminalTab tab) =>
    resolveAgentRowDisplay(
      title: tab.title,
      app: tab.app,
      status: tab.status,
      fallbackId: tab.id,
      cwd: tab.cwd,
      cwdLabel: tab.cwdLabel,
      workspaceLabel: tab.workspaceLabel,
    );
