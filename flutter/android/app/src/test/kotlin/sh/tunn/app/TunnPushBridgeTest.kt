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

    @Test
    fun clearSharedPushKeychainClearsKeychainAndQueuesWithoutResettingLiveActivityFlag() {
        val activity = mock(Activity::class.java)
        val appContext = mock(Context::class.java)
        `when`(activity.applicationContext).thenReturn(appContext)
        `when`(appContext.applicationContext).thenReturn(appContext)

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
        }
        val cipher = object : PushStoreCipher {
            override fun encrypt(plaintext: ByteArray): String =
                Base64.getEncoder().encodeToString(plaintext)
            override fun decrypt(encoded: String): DecryptResult =
                DecryptResult.Ok(Base64.getDecoder().decode(encoded))
        }
        val store = PushKeyStore(backend, cipher)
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

        val bridge = TunnPushBridge(
            activity = activity,
            appContext = appContext,
            mainDispatcher = Dispatchers.Unconfined,
            postToMain = { it.run() },
            pushKeyStore = store,
        )

        assertTrue(bridge.clearSharedPushKeychain())
        assertNull(store.readKeychainData())
        assertTrue(store.drainAll().isEmpty())
        assertTrue("clearSharedPushKeychain must preserve liveActivityEnabled", store.isLiveActivityEnabled())
    }
}
