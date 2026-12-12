import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/platform/external_url_bridge.g.dart';
import 'package:tunn_app/core/platform/external_url_opener.dart';

class _FakeExternalUrlHostApi implements TunnExternalUrlHostApi {
  _FakeExternalUrlHostApi(this._handler);

  final Future<bool> Function(String url) _handler;

  @override
  BinaryMessenger? get pigeonVar_binaryMessenger => null;

  @override
  String get pigeonVar_messageChannelSuffix => '';

  @override
  Future<bool> open(String url) => _handler(url);
}

void main() {
  tearDown(() {
    debugExternalUrlHostApiOverride = null;
  });

  test('openExternalUrl forwards url to Pigeon host API', () async {
    final opened = <String>[];
    debugExternalUrlHostApiOverride = _FakeExternalUrlHostApi((url) async {
      opened.add(url);
      return true;
    });

    expect(await openExternalUrl('https://tunn.sh'), isTrue);
    expect(opened, ['https://tunn.sh']);
  });

  test('openExternalUrl returns false when host refuses or throws platform errors', () async {
    debugExternalUrlHostApiOverride = _FakeExternalUrlHostApi(
      (_) async => false,
    );
    expect(await openExternalUrl('file:///etc/passwd'), isFalse);

    debugExternalUrlHostApiOverride = _FakeExternalUrlHostApi(
      (_) => Future<bool>.error(MissingPluginException('missing')),
    );
    expect(await openExternalUrl('https://tunn.sh'), isFalse);

    debugExternalUrlHostApiOverride = _FakeExternalUrlHostApi(
      (_) => Future<bool>.error(PlatformException(code: 'failed')),
    );
    expect(await openExternalUrl('https://tunn.sh'), isFalse);
  });
}
