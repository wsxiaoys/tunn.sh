import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/platform/external_url_opener.dart';

import '../../support/terminal_doubles.dart';

void main() {
  tearDown(() {
    debugExternalUrlHostApiOverride = null;
  });

  test('openExternalUrl forwards url to Pigeon host API', () async {
    final opened = <String>[];
    debugExternalUrlHostApiOverride = FakeExternalUrlHostApi((url) async {
      opened.add(url);
      return true;
    });

    expect(await openExternalUrl('https://tunn.sh'), isTrue);
    expect(opened, ['https://tunn.sh']);
  });

  test('openExternalUrl returns false when host refuses or throws platform errors', () async {
    debugExternalUrlHostApiOverride = FakeExternalUrlHostApi(
      (_) async => false,
    );
    expect(await openExternalUrl('file:///etc/passwd'), isFalse);

    debugExternalUrlHostApiOverride = FakeExternalUrlHostApi(
      (_) => Future<bool>.error(MissingPluginException('missing')),
    );
    expect(await openExternalUrl('https://tunn.sh'), isFalse);

    debugExternalUrlHostApiOverride = FakeExternalUrlHostApi(
      (_) => Future<bool>.error(PlatformException(code: 'failed')),
    );
    expect(await openExternalUrl('https://tunn.sh'), isFalse);
  });
}
