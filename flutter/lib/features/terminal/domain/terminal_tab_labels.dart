import 'package:tunn_app/features/terminal/domain/term_state.dart';

/// A muxer tab's display label: the [base] name plus, only when another tab
/// shares that base, a disambiguating [qualifier] (a location) or [ordinal]
/// (the tab's 1-based position, matching the ⌘1…⌘9 shortcuts).
///
/// The iPad header chip, the sidebar leaves and the All tabs list all name a
/// tab through [terminalTabLabels], so the same tab reads the same everywhere.
class TerminalTabLabel {
  const TerminalTabLabel(this.base, {this.qualifier = '', this.ordinal});

  /// The tab's own name ([terminalTabBaseLabel]).
  final String base;

  /// A location that tells this tab apart from same-named tabs; empty when
  /// [base] is unique or an [ordinal] is used instead.
  final String qualifier;

  /// The tab's 1-based position, used when no location tells it apart.
  final int? ordinal;

  /// Whether another tab shares [base].
  bool get isDisambiguated => qualifier.isNotEmpty || ordinal != null;

  /// The full label: [base] decorated with the disambiguator.
  String get text => decorate(base);

  /// Appends the disambiguator to [name]: `name · api`, `name #2`, or [name]
  /// unchanged when [base] is unique.
  String decorate(String name) {
    if (qualifier.isNotEmpty) {
      return '$name · $qualifier';
    }
    if (ordinal != null) {
      return '$name #$ordinal';
    }
    return name;
  }
}

/// The tab's own name: its title, else its harness, else its folder, else
/// `Tab N` (1-based [index]).
String terminalTabBaseLabel(TerminalTab tab, int index) {
  final title = tab.title.trim();
  if (title.isNotEmpty) return title;
  final app = tab.app.trim();
  if (app.isNotEmpty) return app;
  final cwd = tab.cwdLabel.trim();
  if (cwd.isNotEmpty) return cwd;
  return 'Tab ${index + 1}';
}

/// Labels for [tabs], in order. A tab whose base label is unique keeps it;
/// same-named tabs are told apart by the first of `cwdLabel`,
/// `workspaceLabel` or the last `cwd` segment that differs from the name, and
/// fall back to `#N` (the tab's ⌘N position) when that location is missing or
/// still shared.
List<TerminalTabLabel> terminalTabLabels(List<TerminalTab> tabs) {
  final bases = [
    for (var i = 0; i < tabs.length; i++) terminalTabBaseLabel(tabs[i], i),
  ];
  final indicesByBase = <String, List<int>>{};
  for (var i = 0; i < bases.length; i++) {
    indicesByBase.putIfAbsent(bases[i], () => []).add(i);
  }
  final labels = [for (final base in bases) TerminalTabLabel(base)];
  for (final group in indicesByBase.values) {
    if (group.length < 2) {
      continue;
    }
    final qualifiers = {
      for (final i in group) i: _locationQualifier(tabs[i], bases[i]),
    };
    final counts = <String, int>{};
    for (final qualifier in qualifiers.values) {
      if (qualifier.isNotEmpty) {
        counts[qualifier] = (counts[qualifier] ?? 0) + 1;
      }
    }
    for (final i in group) {
      final qualifier = qualifiers[i]!;
      labels[i] = qualifier.isNotEmpty && counts[qualifier] == 1
          ? TerminalTabLabel(bases[i], qualifier: qualifier)
          : TerminalTabLabel(bases[i], ordinal: i + 1);
    }
  }
  return labels;
}

String _locationQualifier(TerminalTab tab, String base) {
  for (final candidate in [
    tab.cwdLabel.trim(),
    tab.workspaceLabel.trim(),
    _lastPathSegment(tab.cwd.trim()),
  ]) {
    if (candidate.isNotEmpty && candidate != base) {
      return candidate;
    }
  }
  return '';
}

String _lastPathSegment(String path) {
  var trimmed = path;
  while (trimmed.length > 1 && trimmed.endsWith('/')) {
    trimmed = trimmed.substring(0, trimmed.length - 1);
  }
  final slash = trimmed.lastIndexOf('/');
  return slash == -1 || trimmed == '/' ? trimmed : trimmed.substring(slash + 1);
}
