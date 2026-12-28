import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/native/tunn_relay_exec.dart';
import 'package:tunn_app/features/push/domain/push_service.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';

final RegExp _hexTokenPattern = RegExp(r'^[0-9a-fA-F]+$');
final RegExp _fcmTokenPattern = RegExp(r'^[A-Za-z0-9:_-]+$');
const int _maxFcmTokenLength = 512;

/// Runs `push register` and `push unregister` over the embedded engine's shared
/// relay connection pool (`tunn_relay_exec`).
class NativePushRelayClient implements PushRelayClient {
  NativePushRelayClient({RelayExecInvoker? invoke, this._relayHostKey = ''})
    : _invoke = invoke ?? isolateRelayExec;

  final RelayExecInvoker _invoke;
  final String _relayHostKey;

  @override
  Future<void> registerToken({
    required RelayConfig relay,
    required RoomIdentity identity,
    String platform = 'ios',
    required String env,
    required String token,
  }) async {
    final normalizedPlatform = platform.trim();
    if (normalizedPlatform != 'ios' && normalizedPlatform != 'android') {
      throw AppFailure('Unsupported push platform: $platform');
    }
    final normalizedEnv = env.trim();
    if (normalizedEnv != 'sandbox' && normalizedEnv != 'prod') {
      throw AppFailure('Invalid push environment: $env');
    }
    final normalizedToken = token.trim();
    if (normalizedPlatform == 'ios') {
      if (normalizedToken.isEmpty ||
          !_hexTokenPattern.hasMatch(normalizedToken)) {
        throw const AppFailure('Invalid APNs device token.');
      }
    } else {
      if (normalizedToken.isEmpty ||
          normalizedToken.length > _maxFcmTokenLength ||
          !_fcmTokenPattern.hasMatch(normalizedToken)) {
        throw const AppFailure('Invalid FCM device token.');
      }
    }
    await _exec(
      relay: relay,
      identity: identity,
      cmd:
          'push register --platform $normalizedPlatform --env $normalizedEnv --token $normalizedToken',
    );
  }

  @override
  Future<void> unregister({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async {
    await _exec(relay: relay, identity: identity, cmd: 'push unregister');
  }

  @override
  Future<void> registerLiveActivity({
    required RoomIdentity identity,
    required RelayConfig relay,
    required bool enabled,
    String? platform,
    String? env,
    String? startToken,
    String? updateToken,
    bool clearUpdateToken = false,
    bool armed = false,
  }) async {
    if (!enabled) {
      await _exec(
        relay: relay,
        identity: identity,
        cmd: 'push live --enabled=false',
      );
      return;
    }

    final args = <String>['push', 'live', '--enabled=true'];

    final normalizedPlatform = platform?.trim();
    if (normalizedPlatform != null && normalizedPlatform.isNotEmpty) {
      if (normalizedPlatform != 'ios' && normalizedPlatform != 'android') {
        throw AppFailure('Unsupported push platform: $platform');
      }
      args.addAll(['--platform', normalizedPlatform]);
    }

    final normalizedEnv = env?.trim();
    if (normalizedEnv != null && normalizedEnv.isNotEmpty) {
      if (normalizedEnv != 'sandbox' && normalizedEnv != 'prod') {
        throw AppFailure('Invalid push environment: $env');
      }
      args.addAll(['--env', normalizedEnv]);
    }

    final normalizedStart = startToken?.trim();
    if (normalizedStart != null && normalizedStart.isNotEmpty) {
      if (!_hexTokenPattern.hasMatch(normalizedStart)) {
        throw const AppFailure('Invalid Live Activity start token.');
      }
      args.addAll(['--start-token', normalizedStart.toLowerCase()]);
    }

    final normalizedUpdate = updateToken?.trim();
    if (clearUpdateToken) {
      args.add('--clear-update-token');
    } else if (normalizedUpdate != null && normalizedUpdate.isNotEmpty) {
      if (!_hexTokenPattern.hasMatch(normalizedUpdate)) {
        throw const AppFailure('Invalid Live Activity update token.');
      }
      args.addAll(['--update-token', normalizedUpdate.toLowerCase()]);
    }

    if (normalizedPlatform == 'ios') {
      args.add('--armed=$armed');
    }

    await _exec(relay: relay, identity: identity, cmd: args.join(' '));
  }

  Future<String> _exec({
    required RelayConfig relay,
    required RoomIdentity identity,
    required String cmd,
  }) async {
    if (!relay.isValid) {
      throw const AppFailure('Invalid relay configuration.');
    }
    final effectiveHostKey = relay.hostKey.trim().isNotEmpty
        ? relay.hostKey.trim()
        : _relayHostKey;
    final raw = await _invoke(
      relay: relay.endpoint,
      user: defaultRelayUsername,
      keyPem: identity.privateKeyPem,
      relayHostKey: effectiveHostKey,
      cmd: cmd,
    );
    if (raw == null) {
      throw const AppFailure(
        'The embedded tunn dial engine is unavailable on this build.',
      );
    }
    return parseTunnRelayExec(raw);
  }
}

