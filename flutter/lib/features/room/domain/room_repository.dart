import 'package:conduit/features/room/domain/room_identity.dart';

/// Persistence for the room client's identity and relay address, both held in
/// the device's secure storage.
abstract interface class RoomRepository {
  /// Loads the stored identity, or null before the first launch has generated
  /// one.
  Future<RoomIdentity?> loadIdentity();

  /// Generates an Ed25519 keypair, persists it, and returns it.
  Future<RoomIdentity> createIdentity();

  /// Forgets the identity (re-onboarding starts a fresh key).
  Future<void> clearIdentity();

  Future<RelayConfig> loadRelay();

  Future<void> saveRelay(RelayConfig config);

  /// Whether the identity has ever connected to a room. Drives whether the app
  /// opens on the onboarding screen or goes straight to the room.
  Future<bool> loadPaired();

  Future<void> savePaired(bool paired);
}
