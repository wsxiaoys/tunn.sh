// Canonicalization and churn filtering for native OS network path
// snapshots emitted over the Pigeon `TunnNetworkEventApi` channel.
//
// Pure Dart (no `package:flutter` imports) so the decision logic is directly
// unit-testable on any host.

/// Builds a canonical fingerprint from structured raw network path fields
/// reported by Apple (`NWPathMonitor`) or Android (`ConnectivityManager`).
///
/// This is the single source of truth for network path canonicalization across
/// iOS, macOS, and Android: native platforms emit raw snapshots via Pigeon and
/// Dart normalizes them here using the exact same rules as
/// [canonicalNetworkPathFingerprint] (dropping non-actionable IPv6 link-local /
/// multicast / unspecified literals, sorting and deduping items and tokens,
/// preserving `primary=` interface priority and `exp`/`con` flags).
String canonicalNetworkPathSnapshot({
  required String status,
  int? networkHandle,
  String? primaryInterface,
  List<String> interfaces = const <String>[],
  List<String> gateways = const <String>[],
  List<String> linkAddresses = const <String>[],
  List<String> routes = const <String>[],
  List<String> capabilities = const <String>[],
  bool? isExpensive,
  bool? isConstrained,
}) {
  final trimmedStatus = status.trim();
  if (trimmedStatus.isEmpty) {
    return '';
  }
  if (trimmedStatus == 'unsatisfied' || trimmedStatus == 'lost') {
    return trimmedStatus;
  }

  final firstToken =
      networkHandle != null ? 'net=$networkHandle' : trimmedStatus;
  final normalizedRest = <String>{};

  void addToken(String prefix, Iterable<String> items) {
    final token = _canonicalizeItems(prefix, items);
    if (token != null) {
      normalizedRest.add(token);
    }
  }

  if (primaryInterface != null) {
    addToken('primary=', <String>[primaryInterface]);
  }
  if (interfaces.isNotEmpty) {
    addToken('if=', interfaces);
  }
  if (gateways.isNotEmpty) {
    addToken('gw=', gateways);
  }
  if (linkAddresses.isNotEmpty) {
    addToken('addr=', linkAddresses);
  }
  if (routes.isNotEmpty) {
    addToken('rt=', routes);
  }
  if (capabilities.isNotEmpty) {
    addToken('cap=', capabilities);
  }

  final flagItems = <String>[
    if (isExpensive != null) 'exp=${isExpensive ? 1 : 0}',
    if (isConstrained != null) 'con=${isConstrained ? 1 : 0}',
  ];
  if (flagItems.isNotEmpty) {
    addToken('', flagItems);
  }

  if (normalizedRest.isEmpty) {
    return firstToken;
  }
  final sortedRest = normalizedRest.toList()..sort();
  return '$firstToken|${sortedRest.join('|')}';
}

/// Normalizes a raw native network path fingerprint so benign OS refreshes
/// (interface-list reordering, duplicate entries, IPv6 link-local / multicast /
/// unspecified gateway or address churn) compare equal to their predecessor.
///
/// Algorithm:
/// 1. Split on `|`, trim each token, drop empty tokens.
/// 2. Keep the first token (status / Android `net=…` marker) as-is, in place.
/// 3. For each remaining token, split its items on `,`, trim, drop empty items
///    and non-actionable address literals (IPv6 link-local `fe80:…`, IPv6
///    multicast `ff…`, bare unspecified `::`), dedupe, sort ascending, and
///    rejoin with `,`. Tokens whose items are all dropped disappear.
/// 4. Sort and dedupe the remaining tokens ascending, then rejoin with `|`.
///
/// Note: `if=` interface lists are treated as a set so benign secondary
/// interface reordering is suppressed, while `primary=<iface>` preserves the
/// active route interface so primary Wi-Fi <-> cellular handoffs always change
/// the canonical fingerprint. `exp`/`con` flag changes remain actionable.
/// Never throws on arbitrary input.
String canonicalNetworkPathFingerprint(String raw) {
  final trimmed = raw.trim();
  if (trimmed.isEmpty) {
    return '';
  }

  final rawTokens = <String>[];
  for (final part in trimmed.split('|')) {
    final token = part.trim();
    if (token.isNotEmpty) {
      rawTokens.add(token);
    }
  }
  if (rawTokens.isEmpty) {
    return '';
  }

  final firstToken = rawTokens.first;
  if (rawTokens.length == 1) {
    return firstToken;
  }

  final normalizedRest = <String>{};
  for (var i = 1; i < rawTokens.length; i++) {
    final canonicalToken = _canonicalizeToken(rawTokens[i]);
    if (canonicalToken != null) {
      normalizedRest.add(canonicalToken);
    }
  }

  if (normalizedRest.isEmpty) {
    return firstToken;
  }
  final sortedRest = normalizedRest.toList()..sort();
  return '$firstToken|${sortedRest.join('|')}';
}

String? _canonicalizeToken(String token) {
  final commaParts = token.split(',');
  final nonEmptyParts = <String>[];
  for (final part in commaParts) {
    final trimmedPart = part.trim();
    if (trimmedPart.isNotEmpty) {
      nonEmptyParts.add(trimmedPart);
    }
  }

  final isBareKeyValueList =
      commaParts.length > 1 &&
      nonEmptyParts.isNotEmpty &&
      nonEmptyParts.every((part) => part.contains('='));

  var prefix = '';
  List<String> rawItems;

  if (isBareKeyValueList) {
    rawItems = commaParts;
  } else {
    final eqIndex = token.indexOf('=');
    final commaIndex = token.indexOf(',');
    if (eqIndex > 0 && (commaIndex == -1 || eqIndex < commaIndex)) {
      final key = token.substring(0, eqIndex).trim();
      if (key.isNotEmpty) {
        prefix = '$key=';
        rawItems = token.substring(eqIndex + 1).split(',');
      } else {
        rawItems = commaParts;
      }
    } else {
      rawItems = commaParts;
    }
  }

  return _canonicalizeItems(prefix, rawItems);
}

String? _canonicalizeItems(String prefix, Iterable<String> rawItems) {
  final keptItems = <String>{};
  for (final rawItem in rawItems) {
    final item = rawItem.trim();
    if (item.isEmpty || _isNonActionableAddressLiteral(item)) {
      continue;
    }
    keptItems.add(item);
  }
  if (keptItems.isEmpty) {
    return null;
  }
  final sortedItems = keptItems.toList()..sort();
  return '$prefix${sortedItems.join(',')}';
}

bool _isNonActionableAddressLiteral(String item) {
  var candidate = item.trim().toLowerCase();
  if (candidate.isEmpty) {
    return false;
  }

  // Unwrap bracketed IPv6 literal with optional :port suffix (e.g. [fe80::1%en0]:0).
  if (candidate.startsWith('[')) {
    final closeBracket = candidate.indexOf(']');
    if (closeBracket <= 1) {
      return false;
    }
    final trailing = candidate.substring(closeBracket + 1);
    if (trailing.isNotEmpty && !_isPortSuffix(trailing)) {
      return false;
    }
    candidate = candidate.substring(1, closeBracket);
  }

  // Strip optional CIDR prefix length (e.g. fe80::1/64 from Android LinkAddress).
  final slashIndex = candidate.indexOf('/');
  if (slashIndex != -1) {
    final prefixLen = candidate.substring(slashIndex + 1);
    if (!_isDigits(prefixLen)) {
      return false;
    }
    candidate = candidate.substring(0, slashIndex);
  }

  // Strip optional IPv6 %zone suffix (e.g. fe80::1%en0).
  final percentIndex = candidate.indexOf('%');
  if (percentIndex != -1) {
    final zone = candidate.substring(percentIndex + 1);
    if (zone.isEmpty || _containsWhitespace(zone)) {
      return false;
    }
    candidate = candidate.substring(0, percentIndex);
  }

  if (candidate.isEmpty) {
    return false;
  }

  var hasSeparator = false;
  var hasColon = false;
  for (var i = 0; i < candidate.length; i++) {
    final code = candidate.codeUnitAt(i);
    final isDigit = code >= 0x30 && code <= 0x39;
    final isHexLower = code >= 0x61 && code <= 0x66;
    final isColon = code == 0x3A;
    final isDot = code == 0x2E;
    if (!isDigit && !isHexLower && !isColon && !isDot) {
      return false;
    }
    if (isColon) {
      hasColon = true;
      hasSeparator = true;
    } else if (isDot) {
      hasSeparator = true;
    }
  }
  if (!hasSeparator || !hasColon) {
    return false;
  }

  if (candidate == '::') {
    return true;
  }
  if (candidate.startsWith('fe80:')) {
    return true;
  }
  if (candidate.startsWith('ff')) {
    return true;
  }
  return false;
}

bool _isPortSuffix(String trailing) {
  if (!trailing.startsWith(':') || trailing.length < 2) {
    return false;
  }
  return _isDigits(trailing.substring(1));
}

bool _isDigits(String value) {
  if (value.isEmpty) {
    return false;
  }
  for (var i = 0; i < value.length; i++) {
    final code = value.codeUnitAt(i);
    if (code < 0x30 || code > 0x39) {
      return false;
    }
  }
  return true;
}

bool _containsWhitespace(String value) {
  for (var i = 0; i < value.length; i++) {
    final code = value.codeUnitAt(i);
    if (code == 0x20 || code == 0x09 || code == 0x0A || code == 0x0D) {
      return true;
    }
  }
  return false;
}

/// Stateful de-noise filter for native network path fingerprints.
///
/// Suppresses benign OS refreshes that canonicalize to the same path and
/// A -> B -> A oscillations within a short [churnWindow], treats `unsatisfied`
/// / `lost` markers as baseline resets rather than actionable events, and lets
/// genuine path changes and post-window refreshes through.
class NetworkPathChangeFilter {
  NetworkPathChangeFilter({
    this.churnWindow = defaultChurnWindow,
    DateTime Function()? clock,
  }) : _clock = clock ?? DateTime.now;

  /// Short suppression window for identical canonical path fingerprints and
  /// rapid A -> B -> A oscillation.
  ///
  /// Both iOS suspension-based reappearance and Android's 75 ms callback
  /// debounce operate outside a benign refresh burst; keeping this window
  /// short prevents sub-second churn from triggering a rebind storm while the
  /// resume/probe path covers longer interruptions.
  static const Duration defaultChurnWindow = Duration(seconds: 2);

  final Duration churnWindow;
  final DateTime Function() _clock;

  String? _lastCanonical;
  String? _previousCanonical;
  DateTime? _lastActionableAt;

  /// True when [raw] is a rebind-worthy path change rather than a benign OS
  /// refresh, drop marker, or rapid oscillation.
  bool isActionable(String raw) {
    final canonical = canonicalNetworkPathFingerprint(raw);
    final now = _clock();

    if (canonical == 'unsatisfied' || canonical == 'lost') {
      // A dropped path is not itself a rebind target; record it as the
      // baseline so a subsequent real change (even back to the same network)
      // is actionable.
      _lastCanonical = canonical;
      _previousCanonical = null;
      _lastActionableAt = now;
      return false;
    }

    final lastCanonical = _lastCanonical;
    final lastActionableAt = _lastActionableAt;
    if (lastCanonical != null && lastActionableAt != null) {
      final diff = now.difference(lastActionableAt);
      if (diff >= Duration.zero && diff < churnWindow) {
        if (canonical == lastCanonical) {
          return false; // benign refresh: same canonical within the window
        }
        if (_previousCanonical != null && canonical == _previousCanonical) {
          return false; // A -> B -> A oscillation within the window
        }
      }
    }

    _previousCanonical = _lastCanonical;
    _lastCanonical = canonical;
    _lastActionableAt = now;
    return true;
  }

  /// Seeds the remembered baseline without emitting an actionable event
  /// (used for the initial snapshot reported when a native monitor attaches).
  void seedBaseline(String raw) {
    final canonical = canonicalNetworkPathFingerprint(raw);
    _lastCanonical = canonical;
    _previousCanonical = null;
    _lastActionableAt = _clock();
  }

  /// Clears the remembered baseline (called when the native stream
  /// re-subscribes).
  void reset() {
    _lastCanonical = null;
    _previousCanonical = null;
    _lastActionableAt = null;
  }
}
