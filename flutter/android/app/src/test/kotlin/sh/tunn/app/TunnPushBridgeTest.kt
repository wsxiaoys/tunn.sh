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
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.ArgumentMatchers.anyInt
import org.mockito.ArgumentMatchers.anyString
import org.mockito.Mockito.`when`
import org.mockito.Mockito.mock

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
}
