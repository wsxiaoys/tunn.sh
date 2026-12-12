import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/platform/external_url_bridge.g.dart';

final TunnExternalUrlHostApi _defaultExternalUrlHostApi =
    TunnExternalUrlHostApi();

/// Optional test override for [openExternalUrl].
@visibleForTesting
TunnExternalUrlHostApi? debugExternalUrlHostApiOverride;

/// Opens [url] in the system browser (Safari on the phone), outside the app.
///
/// Returns true when the platform accepted the URL. A platform without the
/// Pigeon host handler (tests, Linux) or a refused URL yields false rather than
/// throwing.
Future<bool> openExternalUrl(String url) async {
  final api = debugExternalUrlHostApiOverride ?? _defaultExternalUrlHostApi;
  try {
    return await api.open(url);
  } on MissingPluginException {
    return false;
  } on PlatformException {
    return false;
  }
}
