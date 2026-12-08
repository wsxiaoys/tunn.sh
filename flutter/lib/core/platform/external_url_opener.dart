import 'package:flutter/services.dart';

/// The app-wide channel the iOS (`AppDelegate.swift`), macOS
/// (`MainFlutterWindow.swift`), and Android (`MainActivity.kt`) runners
/// register to hand a URL to the system: `UIApplication.shared.open` /
/// `NSWorkspace.shared.open` / `Intent.ACTION_VIEW`.
const MethodChannel externalUrlChannel = MethodChannel('sh.tunn/external_url');

/// Opens [url] in the system browser (Safari on the phone), outside the app.
///
/// Returns true when the platform accepted the URL. A platform without the
/// channel (tests, Linux) or a refused URL yields false rather than throwing.
Future<bool> openExternalUrl(String url) async {
  try {
    final opened = await externalUrlChannel.invokeMethod<bool>('open', {
      'url': url,
    });
    return opened ?? false;
  } on MissingPluginException {
    return false;
  } on PlatformException {
    return false;
  }
}
