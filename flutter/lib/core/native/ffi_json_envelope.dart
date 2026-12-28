import 'dart:convert';

import 'package:tunn_app/core/app_failure.dart';

/// Decodes a JSON object envelope returned by the embedded Go FFI bridge.
///
/// - Throws [AppFailure] with [invalidMessage] when [rawJson] is not valid JSON
///   or does not decode to a JSON object (`Map<String, Object?>`).
/// - When [errorMessage] is non-null and the envelope carries a non-empty
///   string `'error'` field, throws `AppFailure(errorMessage, error)`.
/// - When [requireOk] is `true` and `decoded['ok'] != true`, throws
///   [AppFailure] with [missingOkMessage] (falling back to [errorMessage] or
///   [invalidMessage]).
Map<String, Object?> decodeFfiJsonEnvelope(
  String rawJson, {
  required String invalidMessage,
  String? errorMessage,
  bool requireOk = false,
  String? missingOkMessage,
}) {
  final Object? decoded;
  try {
    decoded = jsonDecode(rawJson);
  } on FormatException {
    throw AppFailure(invalidMessage);
  }
  if (decoded is! Map<String, Object?>) {
    throw AppFailure(invalidMessage);
  }
  if (errorMessage != null) {
    final error = decoded['error'];
    if (error is String && error.isNotEmpty) {
      throw AppFailure(errorMessage, error);
    }
  }
  if (requireOk && decoded['ok'] != true) {
    throw AppFailure(missingOkMessage ?? errorMessage ?? invalidMessage);
  }
  return decoded;
}
