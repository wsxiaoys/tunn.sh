import 'package:flutter/foundation.dart';

/// Deterministically anonymizes node names and IP addresses in feedback
/// diagnostics and debug logs while preserving ports, timestamps, route kinds,
/// and cross-line correlation within a single submission.
///
/// Create one [FeedbackRedactor] per [FeedbackSubmission] so the same node name
/// or IP address maps to the same placeholder across both `diagnostics` and
/// `debug.log`.
class FeedbackRedactor {
  FeedbackRedactor({Iterable<String> knownNodes = const <String>[]}) {
    final unique = <String>{};
    for (final raw in knownNodes) {
      final trimmed = raw.trim();
      if (trimmed.isNotEmpty) {
        unique.add(trimmed);
      }
    }
    final sorted = unique.toList(growable: false)
      ..sort((a, b) {
        final lenCmp = b.length.compareTo(a.length);
        return lenCmp != 0 ? lenCmp : a.compareTo(b);
      });
    for (final name in sorted) {
      _aliasNode(name);
    }
    _knownNodes = sorted;
    _knownNodesPattern = _buildKnownNodesPattern(sorted);
  }

  late final List<String> _knownNodes;
  late final RegExp? _knownNodesPattern;

  final Map<String, String> _nodeAliases = <String, String>{};
  final Map<String, String> _lanV4Aliases = <String, String>{};
  final Map<String, String> _pubV4Aliases = <String, String>{};
  final Map<String, String> _ulaV6Aliases = <String, String>{};
  final Map<String, String> _llV6Aliases = <String, String>{};
  final Map<String, String> _pubV6Aliases = <String, String>{};

  static final RegExp _alreadyAliasedNode = RegExp(r'^node-\d+$');

  static final RegExp _tunnBracketNode = RegExp(
    r'\[([A-Za-z0-9][A-Za-z0-9._-]*)\.tunn\]',
  );
  static final RegExp _peerRelayDialing = RegExp(
    r'(peer-relay:\s*dialing\s+)([A-Za-z0-9][A-Za-z0-9._-]*)',
  );
  static final RegExp _peerRelayPrefix = RegExp(
    r'(?<!probe )(peer-relay\s+)([A-Za-z0-9][A-Za-z0-9._-]*)(:\s)',
  );
  static final RegExp _viaNode = RegExp(
    r'(\bvia\s+)([a-z0-9][a-z0-9-]{0,31})\b',
  );

  static const Set<String> _reservedViaTokens = <String>{
    'relay',
    'direct',
    'direct-lan',
    'direct-wan',
    'peer-relay',
    'stun',
    'udp',
    'tcp',
    'quic',
    'ssh',
  };

  static final RegExp _bracketedIpv6 = RegExp(
    r'\[([0-9A-Fa-f:.]+)(?:%[^\]]+)?\]',
  );
  static final RegExp _unbracketedIpv6 = RegExp(
    r'(?<![0-9A-Za-z:])((?:[0-9A-Fa-f]{0,4}:){2,7}(?:(?:\d{1,3}\.){3}\d{1,3}|[0-9A-Fa-f]{0,4}))(?:%[A-Za-z0-9._-]+)?(:)?(?![0-9A-Za-z:.])',
  );
  static final RegExp _ipv4 = RegExp(
    r'(?<![0-9.])(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})(?![0-9.])',
  );

  /// Redacts [input] using this redactor's stable alias tables.
  String redact(String input) {
    if (input.isEmpty) return input;
    var out = input;

    // 1. Node names in known log/diagnostic structures.
    out = out.replaceAllMapped(
      _tunnBracketNode,
      (m) => '[${_aliasNode(m.group(1)!)}.tunn]',
    );
    out = out.replaceAllMapped(
      _peerRelayDialing,
      (m) => '${m.group(1)!}${_aliasNode(m.group(2)!)}',
    );
    out = out.replaceAllMapped(
      _peerRelayPrefix,
      (m) => '${m.group(1)!}${_aliasNode(m.group(2)!)}${m.group(3)!}',
    );
    out = out.replaceAllMapped(_viaNode, (m) {
      final candidate = m.group(2)!;
      if (_reservedViaTokens.contains(candidate)) {
        return m.group(0)!;
      }
      return '${m.group(1)!}${_aliasNode(candidate)}';
    });

    // 2. Pre-registered known room node names (longest-first, word-bounded).
    final knownPattern = _knownNodesPattern;
    if (knownPattern != null && _knownNodes.isNotEmpty) {
      out = out.replaceAllMapped(knownPattern, (m) => _aliasNode(m.group(0)!));
    }

    // 3. IPv6 addresses (before IPv4 so IPv4-mapped IPv6 stays intact).
    out = out.replaceAllMapped(_bracketedIpv6, (m) {
      final replacement = _redactIpv6Literal(m.group(1)!);
      return replacement == null ? m.group(0)! : '[$replacement]';
    });
    out = out.replaceAllMapped(_unbracketedIpv6, (m) {
      final raw = m.group(0)!;
      var literal = m.group(1)!;
      var trailingColon = m.group(2) ?? '';
      var replacement = _redactIpv6Literal(literal);
      if (replacement == null &&
          trailingColon.isEmpty &&
          literal.endsWith(':') &&
          !literal.endsWith('::')) {
        literal = literal.substring(0, literal.length - 1);
        trailingColon = ':';
        replacement = _redactIpv6Literal(literal);
      }
      return replacement == null ? raw : '$replacement$trailingColon';
    });

    // 4. IPv4 addresses (ports like `:51820` are outside the match and kept).
    out = out.replaceAllMapped(_ipv4, (m) {
      final a = int.parse(m.group(1)!);
      final b = int.parse(m.group(2)!);
      final c = int.parse(m.group(3)!);
      final d = int.parse(m.group(4)!);
      if (a > 255 || b > 255 || c > 255 || d > 255) {
        return m.group(0)!;
      }
      // Keep loopback (127.0.0.0/8) and unspecified (0.0.0.0) intact.
      if (a == 127 || (a == 0 && b == 0 && c == 0 && d == 0)) {
        return m.group(0)!;
      }
      final canonical = '$a.$b.$c.$d';
      final isPrivate =
          a == 10 ||
          (a == 172 && b >= 16 && b <= 31) ||
          (a == 192 && b == 168) ||
          (a == 100 && b >= 64 && b <= 127) ||
          (a == 169 && b == 254);
      if (isPrivate) {
        return _lanV4Aliases.putIfAbsent(
          canonical,
          () => '<lan-v4-${_lanV4Aliases.length + 1}>',
        );
      }
      return _pubV4Aliases.putIfAbsent(
        canonical,
        () => '<pub-v4-${_pubV4Aliases.length + 1}>',
      );
    });

    return out;
  }

  String _aliasNode(String name) {
    if (_alreadyAliasedNode.hasMatch(name)) {
      return name;
    }
    return _nodeAliases.putIfAbsent(
      name,
      () => 'node-${_nodeAliases.length + 1}',
    );
  }

  String? _redactIpv6Literal(String literal) {
    if (!literal.contains(':')) return null;
    final List<int> bytes;
    try {
      bytes = Uri.parseIPv6Address(literal);
    } on FormatException {
      return null;
    }
    if (bytes.length != 16) return null;

    // Keep unspecified (::) and loopback (::1) as-is.
    var allZeroPrefix = true;
    for (var i = 0; i < 15; i++) {
      if (bytes[i] != 0) {
        allZeroPrefix = false;
        break;
      }
    }
    if (allZeroPrefix && (bytes[15] == 0 || bytes[15] == 1)) {
      return null;
    }

    final key = bytes.map((b) => b.toRadixString(16).padLeft(2, '0')).join();
    // ULA fc00::/7
    if ((bytes[0] & 0xfe) == 0xfc) {
      return _ulaV6Aliases.putIfAbsent(
        key,
        () => '<ula-v6-${_ulaV6Aliases.length + 1}>',
      );
    }
    // Link-local fe80::/10
    if (bytes[0] == 0xfe && (bytes[1] & 0xc0) == 0x80) {
      return _llV6Aliases.putIfAbsent(
        key,
        () => '<ll-v6-${_llV6Aliases.length + 1}>',
      );
    }
    return _pubV6Aliases.putIfAbsent(
      key,
      () => '<pub-v6-${_pubV6Aliases.length + 1}>',
    );
  }

  static RegExp? _buildKnownNodesPattern(List<String> sortedNames) {
    if (sortedNames.isEmpty) return null;
    final alternation = sortedNames.map(RegExp.escape).join('|');
    return RegExp('(?<![A-Za-z0-9-])(?:$alternation)(?![A-Za-z0-9-])');
  }
}

/// Convenience helper for one-shot redaction of a single feedback string.
String redactFeedbackText(
  String input, {
  Iterable<String> knownNodes = const <String>[],
}) => FeedbackRedactor(knownNodes: knownNodes).redact(input);

@visibleForTesting
const String feedbackRedactorVersion = '1';
