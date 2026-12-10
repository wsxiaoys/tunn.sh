import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_docs_view.dart';

/// The Changes tab body of [TerminalFilesPanel]: git branch header plus staged,
/// unstaged, and untracked file lists.
class TerminalFilesChangesView extends StatelessWidget {
  const TerminalFilesChangesView({
    required this.git,
    required this.busy,
    required this.cwd,
    required this.home,
    required this.scrollController,
    required this.palette,
    required this.brightness,
    required this.loadingBody,
    required this.onOpenChange,
    super.key,
  });

  final CachedGitStatus? git;
  final bool busy;
  final String? cwd;
  final String? home;
  final ScrollController scrollController;
  final AppPalette palette;
  final Brightness brightness;
  final Widget loadingBody;
  final void Function(GitChange change, bool staged) onOpenChange;

  @override
  Widget build(BuildContext context) {
    final status = git;
    if (busy && status == null) {
      return loadingBody;
    }
    if (status == null) {
      return TerminalFilesEmptyState(
        icon: Icons.account_tree_outlined,
        message: 'Not a git repository',
        palette: palette,
        brightness: brightness,
      );
    }
    if (!status.isRepo) {
      return TerminalFilesEmptyState(
        icon: Icons.account_tree_outlined,
        message: status.message ?? 'Not a git repository',
        palette: palette,
        brightness: brightness,
      );
    }
    final groups = groupChanges(status.changes);
    final total =
        groups.staged.length + groups.changes.length + groups.untracked.length;
    return Column(
      children: [
        _branchHeader(context, status),
        Expanded(
          child: total == 0
              ? TerminalFilesEmptyState(
                  icon: Icons.check_circle_outline_rounded,
                  message: 'Working tree clean',
                  palette: palette,
                  brightness: brightness,
                )
              : _changesList(context, groups),
        ),
      ],
    );
  }

  Widget _branchHeader(BuildContext context, CachedGitStatus status) {
    final branch = status.branch;
    final muted = palette.mutedForegroundFor(brightness);
    return Padding(
      padding: const EdgeInsets.fromLTRB(12, 8, 12, 8),
      child: Row(
        children: [
          Icon(Icons.call_split_rounded, size: 14, color: muted),
          const SizedBox(width: 6),
          Flexible(
            child: Text(
              branch?.name ?? 'HEAD',
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: palette.foregroundFor(brightness),
                fontWeight: FontWeight.w700,
                fontSize: 13,
              ),
            ),
          ),
          if ((branch?.ahead ?? 0) > 0)
            Padding(
              padding: const EdgeInsets.only(left: 6),
              child: Text(
                '↑${branch!.ahead}',
                style: TextStyle(
                  color: palette.accentFor(brightness),
                  fontSize: 12,
                ),
              ),
            ),
          if ((branch?.behind ?? 0) > 0)
            Padding(
              padding: const EdgeInsets.only(left: 6),
              child: Text(
                '↓${branch!.behind}',
                style: TextStyle(
                  color: palette.warningFor(brightness),
                  fontSize: 12,
                ),
              ),
            ),
          const SizedBox(width: 8),
          Expanded(
            child: Text(
              tildePath(status.repo.isEmpty ? (cwd ?? '') : status.repo, home ?? ''),
              textAlign: TextAlign.right,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: muted,
                fontFamily: kMonospaceFontFamily,
                fontFamilyFallback: kMonospaceFontFallback,
                fontSize: 11,
              ),
            ),
          ),
        ],
      ),
    );
  }

  Widget _changesList(BuildContext context, GitChangeGroup groups) {
    final sections = <(String, List<GitChange>, bool)>[
      if (groups.staged.isNotEmpty) ('Staged', groups.staged, true),
      if (groups.changes.isNotEmpty) ('Changes', groups.changes, false),
      if (groups.untracked.isNotEmpty) ('Untracked', groups.untracked, false),
    ];
    return ListView.builder(
      controller: scrollController,
      itemCount: sections.length,
      itemBuilder: (context, index) {
        final (label, items, staged) = sections[index];
        return Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            _sectionHeader(context, label, items.length),
            for (final change in items) _changeRow(context, change, staged),
          ],
        );
      },
    );
  }

  Widget _sectionHeader(BuildContext context, String label, int count) {
    final muted = palette.mutedForegroundFor(brightness);
    return Padding(
      padding: const EdgeInsets.fromLTRB(14, 10, 14, 4),
      child: Row(
        children: [
          Text(
            label.toUpperCase(),
            style: TextStyle(
              color: muted,
              fontSize: 10.5,
              fontWeight: FontWeight.w700,
              letterSpacing: 0.6,
            ),
          ),
          const SizedBox(width: 6),
          Text('$count', style: TextStyle(color: muted, fontSize: 10.5)),
        ],
      ),
    );
  }

  Widget _changeRow(BuildContext context, GitChange change, bool staged) {
    final mark = changeMark(change);
    final dir = dirName(change.path);
    final where = (dir == '/' || dir == '.' || dir.isEmpty) ? '' : dir;
    final from = change.from;
    final subtitle = (where.isEmpty && from == null)
        ? null
        : (from == null ? where : '$where${where.isEmpty ? '' : ' · '}← $from');
    return ListTile(
      dense: true,
      leading: TerminalGitMarkBadge(
        mark: mark,
        palette: palette,
        brightness: brightness,
      ),
      title: Text(
        baseName(change.path),
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: TextStyle(color: palette.foregroundFor(brightness)),
      ),
      subtitle: subtitle == null
          ? null
          : Text(
              subtitle,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: TextStyle(
                color: palette.mutedForegroundFor(brightness),
                fontSize: 11,
              ),
            ),
      onTap: () => onOpenChange(change, staged),
    );
  }
}

/// The color-coded letter badge a git change row leads with.
class TerminalGitMarkBadge extends StatelessWidget {
  const TerminalGitMarkBadge({
    required this.mark,
    required this.palette,
    required this.brightness,
    super.key,
  });

  final String mark;
  final AppPalette palette;
  final Brightness brightness;

  @override
  Widget build(BuildContext context) {
    final color = switch (mark) {
      'A' => palette.success,
      'D' || 'U' => palette.dangerFor(brightness),
      'R' || 'C' => palette.accentSecondary,
      '?' => palette.warningFor(brightness),
      _ => palette.accentFor(brightness),
    };
    return Container(
      width: 22,
      height: 22,
      alignment: Alignment.center,
      decoration: BoxDecoration(
        color: color.withValues(alpha: 0.16),
        borderRadius: BorderRadius.circular(5),
      ),
      child: Text(
        mark,
        style: TextStyle(
          color: color,
          fontSize: 12,
          fontWeight: FontWeight.w800,
          fontFamily: kMonospaceFontFamily,
          fontFamilyFallback: kMonospaceFontFallback,
        ),
      ),
    );
  }
}
