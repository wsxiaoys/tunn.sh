package sh.tunn.app

import android.app.Activity
import android.content.Context
import android.content.SharedPreferences
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.embedding.engine.dart.DartExecutor
import io.flutter.plugin.common.BinaryMessenger
import kotlinx.coroutines.Dispatchers
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.ArgumentMatchers.anyInt
import org.mockito.ArgumentMatchers.anyString
import org.mockito.Mockito.`when`
import org.mockito.Mockito.mock
import java.util.Base64

class TunnPushBridgeTest {

    @After
    fun tearDown() {
        TunnPushBridge.setAppForeground(false)
    }

    @Test
    fun emitDeliveredAlertInvokesFlutterApiOnlyWhenAppIsForegrounded() {
        val activity = mock(Activity::class.java)
        val appContext = mock(Context::class.java)
        val prefs = mock(SharedPreferences::class.java)
        val engine = mock(FlutterEngine::class.java)
        val dartExecutor = mock(DartExecutor::class.java)

        `when`(activity.applicationContext).thenReturn(appContext)
        `when`(appContext.applicationContext).thenReturn(appContext)
        `when`(appContext.getSharedPreferences(anyString(), anyInt())).thenReturn(prefs)

        val sentChannels = mutableListOf<String>()
        val messenger = mock(BinaryMessenger::class.java) { invocation ->
            if (invocation.method.name == "send" && invocation.arguments.isNotEmpty()) {
                (invocation.arguments[0] as? String)?.let(sentChannels::add)
            }
            null
        }
        `when`(engine.dartExecutor).thenReturn(dartExecutor)
        `when`(dartExecutor.binaryMessenger).thenReturn(messenger)

        val bridge = TunnPushBridge(
            activity = activity,
            appContext = appContext,
            mainDispatcher = Dispatchers.Unconfined,
            postToMain = { it.run() },
        )
        bridge.register(engine)

        val channel = "dev.flutter.pigeon.tunn_app.TunnPushFlutterApi.onDeliveredAlert"

        // Backgrounded: must not invoke onDeliveredAlert.
        TunnPushBridge.setAppForeground(false)
        TunnPushBridge.emitDeliveredAlert()
        assertTrue("expected no channel sends while backgrounded", sentChannels.isEmpty())

        // Foregrounded: must invoke onDeliveredAlert on the registered Flutter API.
        TunnPushBridge.setAppForeground(true)
        TunnPushBridge.emitDeliveredAlert()
        assertEquals(listOf(channel), sentChannels)

        bridge.detach()
    }

    private data class LiveSummaryShowCall(
        val working: Int,
        val blocked: Int,
        val error: Int,
        val done: Int,
        val isEnd: Boolean,
    )

    private class FakeLiveSummaryNotifier(
        var shown: Boolean = false,
    ) : LiveSummaryNotifier {
        val showCalls = mutableListOf<LiveSummaryShowCall>()
        var cancelCalls = 0

        override fun show(working: Int, blocked: Int, error: Int, done: Int, isEnd: Boolean) {
            showCalls.add(LiveSummaryShowCall(working, blocked, error, done, isEnd))
            shown = true
        }

        override fun cancel() {
            cancelCalls += 1
            shown = false
        }

        override fun isShown(): Boolean = shown
    }

    private fun inMemoryPushKeyStore(): PushKeyStore {
        val values = LinkedHashMap<String, Any>()
        val backend = object : PushStoreBackend {
            override fun allKeys(): Set<String> = values.keys.toSet()
            override fun allStrings(): Map<String, String> =
                values.entries.mapNotNull { (k, v) -> (v as? String)?.let { k to it } }.toMap()
            override fun getString(key: String): String? = values[key] as? String
            override fun putString(key: String, value: String): Boolean {
                values[key] = value
                return true
            }
            override fun remove(keys: Collection<String>): Boolean {
                keys.forEach { values.remove(it) }
                return true
            }
            override fun getBoolean(key: String, default: Boolean): Boolean =
                (values[key] as? Boolean) ?: default
            override fun putBoolean(key: String, value: Boolean): Boolean {
                values[key] = value
                return true
            }
            override fun getLong(key: String, default: Long): Long =
                (values[key] as? Long) ?: default
            override fun putLong(key: String, value: Long): Boolean {
                values[key] = value
                return true
            }
        }
        val cipher = object : PushStoreCipher {
            override fun encrypt(plaintext: ByteArray): String =
                Base64.getEncoder().encodeToString(plaintext)
            override fun decrypt(encoded: String): DecryptResult =
                DecryptResult.Ok(Base64.getDecoder().decode(encoded))
        }
        return PushKeyStore(backend, cipher)
    }

    private fun makeBridge(
        store: PushKeyStore = inMemoryPushKeyStore(),
        notifier: FakeLiveSummaryNotifier = FakeLiveSummaryNotifier(),
    ): TunnPushBridge {
        val activity = mock(Activity::class.java)
        val appContext = mock(Context::class.java)
        `when`(activity.applicationContext).thenReturn(appContext)
        `when`(appContext.applicationContext).thenReturn(appContext)
        return TunnPushBridge(
            activity = activity,
            appContext = appContext,
            mainDispatcher = Dispatchers.Unconfined,
            postToMain = { it.run() },
            pushKeyStore = store,
            liveSummaryNotifier = notifier,
        )
    }

    @Test
    fun clearSharedPushKeychainClearsKeychainAndQueuesWithoutResettingLiveActivityFlag() {
        val store = inMemoryPushKeyStore()
        store.writeKeychainData("secret".toByteArray(Charsets.UTF_8))
        store.setLiveActivityEnabled(true)
        store.enqueueAlert(
            DeliveredPushAlert(
                id = "a1",
                room = "room-1",
                node = "node-1",
                tab = "tab-1",
                state = "blocked",
                receivedAt = DeliveredPushAlert.formatTimestamp(1_000L),
            ),
        )

        val bridge = makeBridge(store = store)

        assertTrue(bridge.clearSharedPushKeychain())
        assertNull(store.readKeychainData())
        assertTrue(store.drainAll().isEmpty())
        assertTrue("clearSharedPushKeychain must preserve liveActivityEnabled", store.isLiveActivityEnabled())
    }

    @Test
    fun endLiveActivitySoftIsNoOpWhenSummaryNotShown() {
        val store = inMemoryPushKeyStore().apply { setLiveActivityEnabled(true) }
        val notifier = FakeLiveSummaryNotifier(shown = false)
        val bridge = makeBridge(store = store, notifier = notifier)

        bridge.endLiveActivity(dismissImmediately = false)

        assertTrue("expected no notification posted when summary is not shown", notifier.showCalls.isEmpty())
        assertEquals(0, notifier.cancelCalls)
        assertFalse(notifier.shown)
    }

    @Test
    fun endLiveActivitySoftTransitionsToDoneSummaryWhenShown() {
        val store = inMemoryPushKeyStore().apply { setLiveActivityEnabled(true) }
        val notifier = FakeLiveSummaryNotifier(shown = true)
        val bridge = makeBridge(store = store, notifier = notifier)

        bridge.endLiveActivity(dismissImmediately = false)

        assertEquals(
            listOf(LiveSummaryShowCall(working = 0, blocked = 0, error = 0, done = 1, isEnd = true)),
            notifier.showCalls,
        )
        assertEquals(0, notifier.cancelCalls)
    }

    @Test
    fun endLiveActivityImmediateCancelsNotification() {
        val store = inMemoryPushKeyStore().apply { setLiveActivityEnabled(true) }
        val notifier = FakeLiveSummaryNotifier(shown = true)
        val bridge = makeBridge(store = store, notifier = notifier)

        bridge.endLiveActivity(dismissImmediately = true)

        assertTrue(notifier.showCalls.isEmpty())
        assertEquals(1, notifier.cancelCalls)
        assertFalse(notifier.shown)
    }

    @Test
    fun endLiveActivitySoftCancelsWhenLiveActivityDisabled() {
        val store = inMemoryPushKeyStore().apply { setLiveActivityEnabled(false) }
        val notifier = FakeLiveSummaryNotifier(shown = true)
        val bridge = makeBridge(store = store, notifier = notifier)

        bridge.endLiveActivity(dismissImmediately = false)

        assertTrue(notifier.showCalls.isEmpty())
        assertEquals(1, notifier.cancelCalls)
        assertFalse(notifier.shown)
    }

    @Test
    fun syncLiveActivityZeroActiveIsNoOpWhenSummaryNotShown() {
        val store = inMemoryPushKeyStore().apply { setLiveActivityEnabled(true) }
        val notifier = FakeLiveSummaryNotifier(shown = false)
        val bridge = makeBridge(store = store, notifier = notifier)

        bridge.syncLiveActivity(
            BridgeLiveActivityCounts(
                working = 0L,
                blocked = 0L,
                error = 0L,
                done = 3L,
            ),
        )

        assertTrue("expected no phantom All done notification", notifier.showCalls.isEmpty())
        assertFalse(notifier.shown)
    }

    @Test
    fun syncLiveActivityZeroActiveUpdatesExistingSummaryWhenShown() {
        val store = inMemoryPushKeyStore().apply { setLiveActivityEnabled(true) }
        val notifier = FakeLiveSummaryNotifier(shown = true)
        val bridge = makeBridge(store = store, notifier = notifier)

        bridge.syncLiveActivity(
            BridgeLiveActivityCounts(
                working = 0L,
                blocked = 0L,
                error = 0L,
                done = 2L,
            ),
        )

        assertEquals(
            listOf(LiveSummaryShowCall(working = 0, blocked = 0, error = 0, done = 2, isEnd = false)),
            notifier.showCalls,
        )
    }

    @Test
    fun syncLiveActivityShowsWhenActiveAgentsPresent() {
        val store = inMemoryPushKeyStore().apply { setLiveActivityEnabled(true) }
        val notifier = FakeLiveSummaryNotifier(shown = false)
        val bridge = makeBridge(store = store, notifier = notifier)

        bridge.syncLiveActivity(
            BridgeLiveActivityCounts(
                working = 1L,
                blocked = 0L,
                error = 0L,
                done = 0L,
            ),
        )

        assertEquals(
            listOf(LiveSummaryShowCall(working = 1, blocked = 0, error = 0, done = 0, isEnd = false)),
            notifier.showCalls,
        )
        assertTrue(notifier.shown)
    }
}
