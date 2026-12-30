package sh.tunn.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class TunnFirebaseMessagingServiceTest {

    private data class AlertFixture(
        val keychain: SharedPushKeychain,
        val alertData: Map<String, String>,
        val dismissData: Map<String, String>,
        val id: String,
        val room: String,
        val node: String,
    )

    private fun loadAlertFixture(): AlertFixture {
        val vectors = loadTestFixture("testdata/envelopes/vectors.json")
        val identities = vectors.getJSONObject("identities")
        val recipient = identities.getJSONObject("recipient")
        val host = identities.getJSONObject("host")
        val alertVec = vectors.getJSONObject("alert_envelope").getJSONArray("valid").getJSONObject(0)
        val dismissVec = vectors.getJSONObject("alert_dismiss").getJSONArray("valid").getJSONObject(0)

        val room = alertVec.getString("room_id")
        val node = alertVec.getString("node_name")
        val id = alertVec.getString("id")
        val keychain = SharedPushKeychain(
            x25519Priv = recipient.getString("x25519_priv_unclamped"),
            roomId = room,
            nodes = mapOf(node to host.getString("ed25519_pub")),
        )

        val keysObj = alertVec.getJSONObject("keys")
        val firstKey = keysObj.getString(keysObj.keys().next())
        val alertData = mapOf(
            "v" to "1",
            "id" to id,
            "room" to room,
            "node" to node,
            "ct" to alertVec.getString("ct"),
            "sig" to alertVec.getString("sig"),
            "key" to firstKey,
        )
        val dismissData = mapOf(
            "v" to "1",
            "action" to "dismiss",
            "id" to dismissVec.getString("id"),
            "room" to dismissVec.getString("room_id"),
            "node" to dismissVec.getString("node_name"),
            "sig" to dismissVec.getString("sig"),
        )
        return AlertFixture(
            keychain = keychain,
            alertData = alertData,
            dismissData = dismissData,
            id = id,
            room = room,
            node = node,
        )
    }

    private fun makeStoreWithKeychain(
        keychain: SharedPushKeychain,
        backend: PushStoreBackend = InMemoryPushStoreBackend(),
        cipher: PushStoreCipher = FakePushStoreCipher(),
    ): PushKeyStore {
        val store = PushKeyStore(backend, cipher)
        assertTrue(store.writeKeychainData(keychain.encodeBytes()))
        return store
    }

    @Test
    fun handleAlertMessageShowsBackgroundNotificationOnPersistFailedAndSkipsForegroundDrain() {
        val fixture = loadAlertFixture()
        val backend = InMemoryPushStoreBackend()
        val cipher = object : PushStoreCipher {
            private val delegate = FakePushStoreCipher()
            var failEncrypt = false

            override fun encrypt(plaintext: ByteArray): String? =
                if (failEncrypt) null else delegate.encrypt(plaintext)

            override fun decrypt(encoded: String): DecryptResult = delegate.decrypt(encoded)
        }
        val store = makeStoreWithKeychain(fixture.keychain, backend = backend, cipher = cipher)
        cipher.failEncrypt = true

        // Background delivery: transient persist failure must still post the verified alert notification.
        var shownEnvelope: PushAlertEnvelope? = null
        var shownPresentation: PushAlertPresentation? = null
        var foregroundCalls = 0
        val bgHandled = TunnFirebaseMessagingService.handleAlertMessage(
            data = fixture.alertData,
            store = store,
            isAppForeground = false,
            onDeliveredInForeground = { foregroundCalls++ },
            showNotification = { env, pres ->
                shownEnvelope = env
                shownPresentation = pres
            },
        )
        assertTrue(bgHandled)
        assertNotNull("verified background notification must not be dropped on PERSIST_FAILED", shownPresentation)
        assertEquals(fixture.id, shownEnvelope?.id)
        assertEquals(0, foregroundCalls)
        assertTrue(store.drainAll().isEmpty())

        // Foreground delivery: skip wasted foreground inbox drain since nothing was persisted.
        var fgShown = false
        val fgHandled = TunnFirebaseMessagingService.handleAlertMessage(
            data = fixture.alertData,
            store = store,
            isAppForeground = true,
            onDeliveredInForeground = { foregroundCalls++ },
            showNotification = { _, _ -> fgShown = true },
        )
        assertTrue(fgHandled)
        assertFalse(fgShown)
        assertEquals(0, foregroundCalls)
    }

    @Test
    fun handleAlertMessageSuppressesNotificationAndForegroundDrainWhenAlreadyDismissed() {
        val fixture = loadAlertFixture()
        val store = makeStoreWithKeychain(fixture.keychain)
        assertTrue(
            store.recordDismissAndRemoveAlert(
                DismissedPushAlert(
                    id = fixture.id,
                    room = fixture.room,
                    node = fixture.node,
                    dismissedAt = DeliveredPushAlert.formatTimestamp(1_000L),
                ),
            ),
        )

        var shown = false
        var foregroundCalls = 0
        assertTrue(
            TunnFirebaseMessagingService.handleAlertMessage(
                data = fixture.alertData,
                store = store,
                isAppForeground = false,
                onDeliveredInForeground = { foregroundCalls++ },
                showNotification = { _, _ -> shown = true },
            ),
        )
        assertTrue(
            TunnFirebaseMessagingService.handleAlertMessage(
                data = fixture.alertData,
                store = store,
                isAppForeground = true,
                onDeliveredInForeground = { foregroundCalls++ },
                showNotification = { _, _ -> shown = true },
            ),
        )
        assertFalse(shown)
        assertEquals(0, foregroundCalls)
        assertTrue(store.drainAll().isEmpty())
    }

    @Test
    fun handleAlertMessageRoutesEnqueuedAlertByForegroundStateAndIgnoresNonAlertData() {
        val fixture = loadAlertFixture()
        val store = makeStoreWithKeychain(fixture.keychain)

        assertFalse(
            TunnFirebaseMessagingService.handleAlertMessage(
                data = emptyMap(),
                store = store,
                isAppForeground = false,
                onDeliveredInForeground = {},
                showNotification = { _, _ -> },
            ),
        )

        var foregroundCalls = 0
        var shownPresentation: PushAlertPresentation? = null
        assertTrue(
            TunnFirebaseMessagingService.handleAlertMessage(
                data = fixture.alertData,
                store = store,
                isAppForeground = true,
                onDeliveredInForeground = { foregroundCalls++ },
                showNotification = { _, pres -> shownPresentation = pres },
            ),
        )
        assertEquals(1, foregroundCalls)
        assertNull(shownPresentation)
        assertEquals(listOf(fixture.id), store.drainAll().map { it.id })
    }

    @Test
    fun handleDismissMessageReturnsFalseForNonDismissAndTrueWithoutFallthroughWhenUnverified() {
        val fixture = loadAlertFixture()
        val emptyStore = inMemoryPushKeyStore()
        var removedCount = 0
        var fgCount = 0

        // Non-dismiss payloads must return false so alert handling can run.
        assertFalse(
            TunnFirebaseMessagingService.handleDismissMessage(
                data = fixture.alertData,
                store = emptyStore,
                isAppForeground = true,
                removeDeliveredNotifications = { removedCount++ },
                onDismissInForeground = { fgCount++ },
            ),
        )

        // Missing keychain: must return true (no fallthrough) without mutating state or notifying.
        assertTrue(
            TunnFirebaseMessagingService.handleDismissMessage(
                data = fixture.dismissData,
                store = emptyStore,
                isAppForeground = true,
                removeDeliveredNotifications = { removedCount++ },
                onDismissInForeground = { fgCount++ },
            ),
        )
        assertEquals(0, removedCount)
        assertEquals(0, fgCount)
        assertFalse(emptyStore.containsDismissed(fixture.id))

        // Invalid signature: must return true (no fallthrough) without mutating state or notifying.
        val storeWithKeychain = makeStoreWithKeychain(fixture.keychain)
        val badSigData = fixture.dismissData + ("sig" to "00".repeat(64))
        assertTrue(
            TunnFirebaseMessagingService.handleDismissMessage(
                data = badSigData,
                store = storeWithKeychain,
                isAppForeground = true,
                removeDeliveredNotifications = { removedCount++ },
                onDismissInForeground = { fgCount++ },
            ),
        )
        assertEquals(0, removedCount)
        assertEquals(0, fgCount)
        assertFalse(storeWithKeychain.containsDismissed(fixture.id))
    }

    @Test
    fun handleDismissMessageRecordsTombstoneRemovesAlertCancelsNotificationsAndRespectsForeground() {
        val fixture = loadAlertFixture()
        val store = makeStoreWithKeychain(fixture.keychain)
        assertEquals(
            EnqueueAlertResult.ENQUEUED,
            store.enqueueAlertIfNotDismissed(
                DeliveredPushAlert(
                    id = fixture.id,
                    room = fixture.room,
                    node = fixture.node,
                    tab = "pane-1",
                    state = "blocked",
                    receivedAt = DeliveredPushAlert.formatTimestamp(1_000L),
                ),
            ),
        )

        val removed = mutableListOf<PushAlertDismiss>()
        val fgRecords = mutableListOf<DismissedPushAlert>()
        assertTrue(
            TunnFirebaseMessagingService.handleDismissMessage(
                data = fixture.dismissData,
                store = store,
                isAppForeground = false,
                removeDeliveredNotifications = { removed.add(it) },
                onDismissInForeground = { fgRecords.add(it) },
            ),
        )
        assertTrue(store.containsDismissed(fixture.id, node = fixture.node, room = fixture.room))
        assertTrue("queued alert must be removed by dismiss", store.drainAll().isEmpty())
        assertEquals(1, removed.size)
        assertEquals(fixture.id, removed[0].id)
        assertTrue("background dismiss must not fire foreground callback", fgRecords.isEmpty())

        // Foreground dismiss must also invoke onDismissInForeground.
        assertTrue(
            TunnFirebaseMessagingService.handleDismissMessage(
                data = fixture.dismissData,
                store = store,
                isAppForeground = true,
                removeDeliveredNotifications = { removed.add(it) },
                onDismissInForeground = { fgRecords.add(it) },
            ),
        )
        assertEquals(2, removed.size)
        assertEquals(1, fgRecords.size)
        assertEquals(fixture.id, fgRecords[0].id)
        assertEquals(fixture.room, fgRecords[0].room)
        assertEquals(fixture.node, fgRecords[0].node)
    }

    @Test
    fun handleDismissMessageStillCancelsNotificationsWhenTombstonePersistFails() {
        val fixture = loadAlertFixture()
        val backend = InMemoryPushStoreBackend()
        val cipher = object : PushStoreCipher {
            private val delegate = FakePushStoreCipher()
            var failEncrypt = false

            override fun encrypt(plaintext: ByteArray): String? =
                if (failEncrypt) null else delegate.encrypt(plaintext)

            override fun decrypt(encoded: String): DecryptResult = delegate.decrypt(encoded)
        }
        val store = makeStoreWithKeychain(fixture.keychain, backend = backend, cipher = cipher)
        cipher.failEncrypt = true

        var removedDismiss: PushAlertDismiss? = null
        var fgRecord: DismissedPushAlert? = null
        assertTrue(
            TunnFirebaseMessagingService.handleDismissMessage(
                data = fixture.dismissData,
                store = store,
                isAppForeground = true,
                removeDeliveredNotifications = { removedDismiss = it },
                onDismissInForeground = { fgRecord = it },
            ),
        )
        assertNotNull(
            "verified dismiss must still cancel delivered notifications even if persist fails",
            removedDismiss,
        )
        assertEquals(fixture.id, removedDismiss?.id)
        assertNotNull(fgRecord)
    }
}
