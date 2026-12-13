import 'package:tunn_app/features/push/domain/push_service.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';

class NoopPushRelayClient implements PushRelayClient {
  @override
  Future<void> registerToken({
    required RelayConfig relay,
    required RoomIdentity identity,
    String platform = 'ios',
    required String env,
    required String token,
  }) async {}

  @override
  Future<void> unregister({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async {}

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
  }) async {}
}
