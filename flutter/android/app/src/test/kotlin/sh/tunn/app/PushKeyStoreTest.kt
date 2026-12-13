package sh.tunn.app

import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.Base64

class PushKeyStoreTest {

    private class InMemoryBackend : PushStoreBackend {
        private val values = LinkedHashMap<String, Any>()

        override fun allKeys(): Set<String> = values.keys.toSet()

        override fun allStrings(): Map<String, String> {
            val out = LinkedHashMap<String, String>()
            for ((k, v) in values) {
                if (v is String) {
                    out[k] = v
                }
            }
            return out
        }

        override fun getString(key: String): String? = values[key] as? String

        override fun putString(key: String, value: String): Boolean {
            values[key] = value
            return true
        }

        override fun remove(keys: Collection<String>): Boolean {
            for (key in keys) {
                values.remove(key)
            }
            return true
        }

        override fun getBoolean(key: String, default: Boolean): Boolean =
            (values[key] as? Boolean) ?: default

        override fun putBoolean(key: String, value: Boolean): Boolean {
            values[key] = value
            return true
        }
    }

    private class FakeCipher : PushStoreCipher {
        var failDecrypt: Boolean = false

        override fun encrypt(plaintext: ByteArray): String? =
            Base64.getEncoder().encodeToString(plaintext)

        override fun decrypt(encoded: String): ByteArray? {
            if (failDecrypt) return null
            return runCatching { Base64.getDecoder().decode(encoded) }.getOrNull()
        }
    }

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
        val backend = InMemoryBackend()
        val store = PushKeyStore(backend, FakeCipher())

        assertTrue(store.setLiveActivityEnabled(true))
        assertTrue(store.enqueueAlert(makeAlert("a3", 3_000L)))
        assertTrue(store.enqueueAlert(makeAlert("a2b", 2_000L)))
        assertTrue(store.enqueueAlert(makeAlert("a1", 1_000L)))
        assertTrue(store.enqueueAlert(makeAlert("a2a", 2_000L)))

        val drained = store.drainAll()
        assertEquals(listOf("a1", "a2a", "a2b", "a3"), drained.map { it.id })
        assertTrue(store.drainAll().isEmpty())
        assertTrue("drainAll must not delete unrelated keys", store.isLiveActivityEnabled())

        assertTrue(store.enqueueAlertIfNotDismissed(makeAlert("a1", 4_000L)))
        assertEquals(listOf("a1"), store.drainAll().map { it.id })
    }

    @Test
    fun enqueueAlertBoundsTheQueueToMaxItemsDroppingTheOldest() {
        val backend = InMemoryBackend()
        val store = PushKeyStore(backend, FakeCipher())
        val maxItems = 5

        for (i in 0 until maxItems + 5) {
            assertTrue(
                store.enqueueAlert(
                    makeAlert("alert-$i", 1_000L * (i + 1)),
                    maxItems = maxItems,
                )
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
        val backend = InMemoryBackend()
        val store = PushKeyStore(backend, FakeCipher())

        assertTrue(store.enqueueAlert(makeAlert("a1", 1_000L)))
        assertTrue(store.recordDismissAndRemoveAlert(makeDismissed("a1", 2_000L)))

        assertTrue(store.containsDismissed("a1", node = "workstation-a", room = "room-1"))
        assertFalse(store.containsDismissed("a1", node = "other-node", room = "room-1"))
        assertFalse(store.enqueueAlertIfNotDismissed(makeAlert("a1", 3_000L)))
        assertTrue(store.drainAll().isEmpty())

        assertTrue(store.enqueueDismissed(makeDismissed("a2", 1_500L)))
        assertTrue(store.removeDismissed("a1", node = "workstation-a", room = "room-1"))
        assertFalse(store.containsDismissed("a1"))

        val drainedDismissed = store.drainAllDismissed()
        assertEquals(listOf("a2"), drainedDismissed.map { it.id })
        assertTrue(store.drainAllDismissed().isEmpty())

        assertTrue(store.enqueueAlertIfNotDismissed(makeAlert("a1", 4_000L)))
        assertEquals(listOf("a1"), store.drainAll().map { it.id })
    }

    @Test
    fun enqueueRejectsAlertsWithAnEmptyId() {
        val backend = InMemoryBackend()
        val store = PushKeyStore(backend, FakeCipher())

        assertFalse(store.enqueueAlert(makeAlert("", 1_000L)))
        assertFalse(store.enqueueAlertIfNotDismissed(makeAlert("", 1_000L)))
        assertFalse(store.enqueueDismissed(makeDismissed("", 1_000L)))
        assertFalse(store.removeAlert(""))
        assertTrue(backend.allKeys().isEmpty())
    }

    @Test
    fun keychainDataRoundTripsThroughTheCipherAndClearRemovesIt() {
        val backend = InMemoryBackend()
        val store = PushKeyStore(backend, FakeCipher())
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
        assertTrue(store.clearKeychain())
        assertNull(store.readKeychainData())
        assertNull(store.readKeychain())
    }

    @Test
    fun readKeychainDataReturnsNullAndClearsAnUnreadableEntry() {
        val backend = InMemoryBackend()
        val cipher = FakeCipher()
        val store = PushKeyStore(backend, cipher)

        assertTrue(store.writeKeychainData("secret".toByteArray(Charsets.UTF_8)))
        assertFalse(backend.allKeys().isEmpty())

        cipher.failDecrypt = true
        assertNull(store.readKeychainData())
        assertTrue("unreadable keychain entry must be cleared", backend.allKeys().isEmpty())
    }

    @Test
    fun clearAllRemovesTheKeychainLiveActivityFlagAndBothQueues() {
        val backend = InMemoryBackend()
        val store = PushKeyStore(backend, FakeCipher())

        assertTrue(store.writeKeychainData("secret".toByteArray(Charsets.UTF_8)))
        assertTrue(store.setLiveActivityEnabled(true))
        assertTrue(store.enqueueAlert(makeAlert("a1", 1_000L)))
        assertTrue(store.enqueueDismissed(makeDismissed("d1", 2_000L)))

        assertTrue(store.clearAll())
        assertNull(store.readKeychainData())
        assertFalse(store.isLiveActivityEnabled())
        assertTrue(store.drainAll().isEmpty())
        assertTrue(store.drainAllDismissed().isEmpty())
        assertTrue(backend.allKeys().isEmpty())
    }
}
