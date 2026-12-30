package sh.tunn.app

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertSame
import org.junit.Assert.assertTrue
import org.junit.Test
import java.security.InvalidKeyException
import java.security.UnrecoverableKeyException
import javax.crypto.AEADBadTagException

class PushKeyStoreTest {

    private fun makeAlert(
        id: String,
        receivedAtMillis: Long,
        node: String = "workstation-a",
        room: String = "room-1",
    ): DeliveredPushAlert = DeliveredPushAlert(
        id = id,
        room = room,
        node = node,
        tab = "pane-1",
        state = "blocked",
        receivedAt = DeliveredPushAlert.formatTimestamp(receivedAtMillis),
    )

    private fun makeDismissed(
        id: String,
        dismissedAtMillis: Long,
        node: String = "workstation-a",
        room: String = "room-1",
    ): DismissedPushAlert = DismissedPushAlert(
        id = id,
        room = room,
        node = node,
        dismissedAt = DeliveredPushAlert.formatTimestamp(dismissedAtMillis),
    )

    @Test
    fun enqueueAlertDrainsInReceivedAtOrderAndRemovesOnlyTheKeysRead() {
        val backend = InMemoryPushStoreBackend()
        val store = PushKeyStore(backend, FakePushStoreCipher())

        assertTrue(store.setLiveActivityEnabled(true))
        assertEquals(EnqueueAlertResult.ENQUEUED, store.enqueueAlertIfNotDismissed(makeAlert("a3", 3_000L)))
        assertEquals(EnqueueAlertResult.ENQUEUED, store.enqueueAlertIfNotDismissed(makeAlert("a2b", 2_000L)))
        assertEquals(EnqueueAlertResult.ENQUEUED, store.enqueueAlertIfNotDismissed(makeAlert("a1", 1_000L)))
        assertEquals(EnqueueAlertResult.ENQUEUED, store.enqueueAlertIfNotDismissed(makeAlert("a2a", 2_000L)))

        val drained = store.drainAll()
        assertEquals(listOf("a1", "a2a", "a2b", "a3"), drained.map { it.id })
        assertTrue(store.drainAll().isEmpty())
        assertTrue("drainAll must not delete unrelated keys", store.isLiveActivityEnabled())

        assertEquals(EnqueueAlertResult.ENQUEUED, store.enqueueAlertIfNotDismissed(makeAlert("a1", 4_000L)))
        assertEquals(listOf("a1"), store.drainAll().map { it.id })
    }

    @Test
    fun enqueueAlertBoundsTheQueueToMaxItemsDroppingTheOldest() {
        val backend = InMemoryPushStoreBackend()
        val store = PushKeyStore(backend, FakePushStoreCipher())
        val maxItems = 5

        for (i in 0 until maxItems + 5) {
            assertEquals(
                EnqueueAlertResult.ENQUEUED,
                store.enqueueAlertIfNotDismissed(
                    makeAlert("alert-$i", 1_000L * (i + 1)),
                    maxItems = maxItems,
                ),
            )
        }

        val drained = store.drainAll()
        assertEquals(maxItems, drained.size)
        assertEquals(
            listOf("alert-5", "alert-6", "alert-7", "alert-8", "alert-9"),
            drained.map { it.id },
        )
    }

    @Test
    fun enqueueAlertIfNotDismissedIsSuppressedByATombstoneAndRecordDismissRemovesTheInboxEntry() {
        val backend = InMemoryPushStoreBackend()
        val store = PushKeyStore(backend, FakePushStoreCipher())

        assertEquals(EnqueueAlertResult.ENQUEUED, store.enqueueAlertIfNotDismissed(makeAlert("a1", 1_000L)))
        assertTrue(store.recordDismissAndRemoveAlert(makeDismissed("a1", 2_000L)))

        assertTrue(store.containsDismissed("a1", node = "workstation-a", room = "room-1"))
        assertFalse(store.containsDismissed("a1", node = "other-node", room = "room-1"))
        assertEquals(
            EnqueueAlertResult.ALREADY_DISMISSED,
            store.enqueueAlertIfNotDismissed(makeAlert("a1", 3_000L)),
        )
        assertTrue(store.drainAll().isEmpty())

        assertTrue(store.recordDismissAndRemoveAlert(makeDismissed("a2", 1_500L)))
        assertTrue(store.removeDismissed("a1", node = "workstation-a", room = "room-1"))
        assertFalse(store.containsDismissed("a1"))

        val drainedDismissed = store.drainAllDismissed()
        assertEquals(listOf("a2"), drainedDismissed.map { it.id })
        assertTrue(store.drainAllDismissed().isEmpty())

        assertEquals(EnqueueAlertResult.ENQUEUED, store.enqueueAlertIfNotDismissed(makeAlert("a1", 4_000L)))
        assertEquals(listOf("a1"), store.drainAll().map { it.id })
    }

    @Test
    fun enqueueRejectsAlertsWithAnEmptyId() {
        val backend = InMemoryPushStoreBackend()
        val store = PushKeyStore(backend, FakePushStoreCipher())

        assertEquals(
            EnqueueAlertResult.PERSIST_FAILED,
            store.enqueueAlertIfNotDismissed(makeAlert("", 1_000L)),
        )
        assertFalse(store.recordDismissAndRemoveAlert(makeDismissed("", 1_000L)))
        assertFalse(store.containsDismissed(""))
        assertFalse(store.removeDismissed(""))
        assertTrue(backend.allKeys().isEmpty())
    }

    @Test
    fun enqueueAlertIfNotDismissedReturnsPersistFailedOnEncryptOrWriteError() {
        val backend = InMemoryPushStoreBackend()
        val failingEncryptCipher = object : PushStoreCipher {
            private val delegate = FakePushStoreCipher()
            var failEncrypt = false

            override fun encrypt(plaintext: ByteArray): String? =
                if (failEncrypt) null else delegate.encrypt(plaintext)

            override fun decrypt(encoded: String): DecryptResult = delegate.decrypt(encoded)
        }
        val store = PushKeyStore(backend, failingEncryptCipher)

        // Seed a tombstone while encryption works, then fail encryption.
        assertTrue(store.recordDismissAndRemoveAlert(makeDismissed("dismissed-1", 1_000L)))
        failingEncryptCipher.failEncrypt = true

        assertEquals(
            EnqueueAlertResult.ALREADY_DISMISSED,
            store.enqueueAlertIfNotDismissed(makeAlert("dismissed-1", 2_000L)),
        )
        assertEquals(
            EnqueueAlertResult.PERSIST_FAILED,
            store.enqueueAlertIfNotDismissed(makeAlert("fresh-1", 2_000L)),
        )
        assertTrue(store.drainAll().isEmpty())

        // Backend putString failure must also return PERSIST_FAILED.
        val failingWriteBackend = object : PushStoreBackend by InMemoryPushStoreBackend() {
            override fun putString(key: String, value: String): Boolean = false
        }
        val writeFailStore = PushKeyStore(failingWriteBackend, FakePushStoreCipher())
        assertEquals(
            EnqueueAlertResult.PERSIST_FAILED,
            writeFailStore.enqueueAlertIfNotDismissed(makeAlert("fresh-2", 3_000L)),
        )
        assertTrue(writeFailStore.drainAll().isEmpty())
    }

    @Test
    fun keychainDataRoundTripsThroughTheCipherAndClearRemovesIt() {
        val backend = InMemoryPushStoreBackend()
        val store = PushKeyStore(backend, FakePushStoreCipher())
        val keychain = SharedPushKeychain(
            x25519Priv = "887af58a36202e05c4c1cfec5bf6c61fad66bca851536004074b31f1b56e4ac9",
            roomId = "room-1",
            nodes = mapOf(
                "workstation-a" to "03a107bff3ce10be1d70dd18e74bc09967e4d6309ba50d5f1ddc8664125531b8"
            ),
        )
        val bytes = keychain.encodeBytes()

        assertTrue(store.writeKeychainData(bytes))
        assertArrayEquals(bytes, store.readKeychainData())
        assertEquals(keychain, store.readKeychain())

        assertFalse(store.writeKeychainData(ByteArray(0)))
        assertTrue(store.clearSharedPushData())
        assertNull(store.readKeychainData())
        assertNull(store.readKeychain())
    }

    @Test
    fun readKeychainDataClearsOnPermanentFailureAndPreservesOnTransientFailure() {
        val backend = InMemoryPushStoreBackend()
        val cipher = FakePushStoreCipher()
        val store = PushKeyStore(backend, cipher)
        val secret = "secret".toByteArray(Charsets.UTF_8)

        assertTrue(store.writeKeychainData(secret))
        assertFalse(backend.allKeys().isEmpty())

        // Transient failure must preserve the stored keychain entry.
        cipher.failureMode = DecryptResult.TransientFailure
        assertNull(store.readKeychainData())
        assertFalse("transient decrypt failure must preserve stored keychain", backend.allKeys().isEmpty())

        // Once the transient error resolves, the preserved keychain is readable again.
        cipher.failureMode = null
        assertArrayEquals(secret, store.readKeychainData())

        // Permanent failure must clear the unreadable entry.
        cipher.failureMode = DecryptResult.PermanentFailure
        assertNull(store.readKeychainData())
        assertTrue("permanent decrypt failure must clear stored keychain", backend.allKeys().isEmpty())
    }

    @Test
    fun androidKeystoreCipherClassifiesPermanentAndTransientDecryptErrors() {
        assertSame(
            DecryptResult.PermanentFailure,
            AndroidKeystoreCipher.classifyDecryptError(AEADBadTagException("bad tag")),
        )
        assertSame(
            DecryptResult.PermanentFailure,
            AndroidKeystoreCipher.classifyDecryptError(UnrecoverableKeyException("gone")),
        )
        assertSame(
            DecryptResult.PermanentFailure,
            AndroidKeystoreCipher.classifyDecryptError(InvalidKeyException("invalid")),
        )
        assertSame(
            DecryptResult.PermanentFailure,
            AndroidKeystoreCipher.classifyDecryptError(RuntimeException("wrapped", AEADBadTagException("bad"))),
        )
        assertTrue(
            AndroidKeystoreCipher.isPermanentKeyInvalidation(
                RuntimeException("wrapped", InvalidKeyException("invalid")),
            ),
        )
        assertFalse(
            AndroidKeystoreCipher.isPermanentKeyInvalidation(
                RuntimeException("wrapped", AEADBadTagException("bad")),
            ),
        )
        assertSame(
            DecryptResult.TransientFailure,
            AndroidKeystoreCipher.classifyDecryptError(IllegalStateException("binder busy")),
        )
        assertSame(
            DecryptResult.TransientFailure,
            AndroidKeystoreCipher.classifyDecryptError(RuntimeException("transient keystore error")),
        )
    }

    @Test
    fun clearSharedPushDataPreservesLiveActivityFlagWhileClearingKeychainAndQueues() {
        val backend = InMemoryPushStoreBackend()
        val store = PushKeyStore(backend, FakePushStoreCipher())

        assertTrue(store.writeKeychainData("secret".toByteArray(Charsets.UTF_8)))
        assertTrue(store.setLiveActivityEnabled(true))
        assertTrue(store.acceptLiveSummaryTimestamp(1_700_000_000L))
        assertEquals(EnqueueAlertResult.ENQUEUED, store.enqueueAlertIfNotDismissed(makeAlert("a1", 1_000L)))
        assertTrue(store.recordDismissAndRemoveAlert(makeDismissed("d1", 2_000L)))

        assertTrue(store.clearSharedPushData())
        assertNull(store.readKeychainData())
        assertNull(store.lastLiveSummaryTimestamp())
        assertTrue(store.drainAll().isEmpty())
        assertTrue(store.drainAllDismissed().isEmpty())
        assertTrue("clearSharedPushData must preserve liveActivityEnabled", store.isLiveActivityEnabled())
    }
}
