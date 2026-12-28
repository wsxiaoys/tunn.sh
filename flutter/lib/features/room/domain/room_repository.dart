import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';

/// Persists the app's single room identity (in the Keychain/Keystore) and
/// relay configuration (in local storage).
abstract interface class RoomRepository {
  /// Returns the persisted identity, or null before the first launch has
  /// generated one.
  Future<RoomIdentity?> loadIdentity();

  /// Generates a fresh device keypair (hardware-backed NIST P-256 when
  /// supported, otherwise software Ed25519), persists it, and returns it.
  Future<RoomIdentity> createIdentity();

  /// Atomically persists [identity], replacing any previously stored identity
  /// without generating a new keypair (used when upgrading from software to
  /// hardware key).
  Future<void> saveIdentity(RoomIdentity identity);

  /// Forgets the identity (deleting any associated hardware key so
  /// re-onboarding starts fresh).
  Future<void> clearIdentity();

  Future<RelayConfig> loadRelay();

  Future<void> saveRelay(RelayConfig config);

  /// The persisted pairing state, or null when it has never been set:
  ///
  /// - `true` — the identity has connected to a room; open straight into it.
  /// - `false` — the user explicitly disconnected (or regenerated the key);
  ///   stay on onboarding and never probe the relay until they reconnect.
  /// - `null` — never set: a fresh install, or an iOS reinstall that wiped
  ///   local storage while the Keychain identity survived. Both fall through
  ///   to [RoomController.init]'s reinstall probe.
  Future<bool?> loadPaired();

  Future<void> savePaired(bool paired);

  /// The last room the relay reported, cached so a cold launch can render the
  /// room immediately while it is re-fetched. Null when nothing is cached (or
  /// the cache is unreadable).
  Future<RoomInfo?> loadCachedRoom();

  /// Caches [room] as the last-known room; null clears the cache.
  Future<void> saveCachedRoom(RoomInfo? room);

  /// Loads the locally persisted active invite, or null if none is stored (or
  /// the stored payload is unreadable).
  Future<ActiveInvite?> loadActiveInvite();

  /// Persists [invite] so an active invite survives suspend/relaunch; null
  /// clears the stored invite.
  Future<void> saveActiveInvite(ActiveInvite? invite);
}
