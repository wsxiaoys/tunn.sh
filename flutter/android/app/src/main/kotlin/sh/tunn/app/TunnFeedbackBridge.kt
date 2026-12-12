package sh.tunn.app

import android.app.Activity
import android.content.pm.PackageManager
import android.os.Build
import androidx.annotation.RequiresApi
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.BinaryMessenger

/**
 * Bridges Android 14+ screenshot capture callbacks and redacted device metadata
 * to Flutter via Pigeon's `TunnFeedbackHostApi` and `TunnFeedbackEventApi`.
 */
class TunnFeedbackBridge(private val activity: Activity) :
    ScreenshotEventsStreamHandler(),
    TunnFeedbackHostApi {
    private var binaryMessenger: BinaryMessenger? = null
    private var eventChannel: ScreenshotEventsEventChannel? = null
    private var eventSink: PigeonEventSink<Boolean>? = null
    private var activityStarted: Boolean = false
    private var screenCaptureCallback: Any? = null

    fun register(flutterEngine: FlutterEngine) {
        detach()
        val messenger = flutterEngine.dartExecutor.binaryMessenger
        binaryMessenger = messenger
        eventChannel = ScreenshotEventsStreamHandler.register(
            messenger = messenger,
            streamHandler = this,
        )
        TunnFeedbackHostApi.setUp(messenger, this)
    }

    fun detach() {
        unregisterScreenCapture()
        eventChannel?.setStreamHandler(null)
        eventChannel = null
        binaryMessenger?.let { TunnFeedbackHostApi.setUp(it, null) }
        binaryMessenger = null
        eventSink = null
    }

    fun onStart() {
        activityStarted = true
        syncScreenCaptureRegistration()
    }

    fun onStop() {
        activityStarted = false
        unregisterScreenCapture()
    }

    override fun onListen(p0: Any?, sink: PigeonEventSink<Boolean>) {
        eventSink = sink
        syncScreenCaptureRegistration()
    }

    override fun onCancel(p0: Any?) {
        eventSink = null
        unregisterScreenCapture()
    }

    override fun getDeviceInfo(): BridgeFeedbackDeviceInfo {
        var appVersion = ""
        var buildNumber = ""
        try {
            val pm = activity.packageManager
            val info = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
                pm.getPackageInfo(activity.packageName, PackageManager.PackageInfoFlags.of(0))
            } else {
                @Suppress("DEPRECATION")
                pm.getPackageInfo(activity.packageName, 0)
            }
            appVersion = info.versionName ?: ""
            buildNumber = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
                info.longVersionCode.toString()
            } else {
                @Suppress("DEPRECATION")
                info.versionCode.toString()
            }
        } catch (_: Exception) {
            // Leave empty if package info cannot be read.
        }

        val manufacturer = (Build.MANUFACTURER ?: "").trim()
        val model = (Build.MODEL ?: "").trim()
        val deviceModel = when {
            manufacturer.isEmpty() -> model
            model.startsWith(manufacturer, ignoreCase = true) -> model
            else -> "$manufacturer $model".trim()
        }

        return BridgeFeedbackDeviceInfo(
            platform = "android",
            appVersion = appVersion,
            buildNumber = buildNumber,
            osVersion = Build.VERSION.RELEASE ?: "",
            deviceModel = deviceModel,
        )
    }

    private fun syncScreenCaptureRegistration() {
        if (!activityStarted || eventSink == null) {
            unregisterScreenCapture()
            return
        }
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            return
        }
        if (screenCaptureCallback != null) {
            return
        }
        screenCaptureCallback = Api34ScreenCapture.register(activity) {
            eventSink?.success(true)
        }
    }

    private fun unregisterScreenCapture() {
        val cb = screenCaptureCallback ?: return
        screenCaptureCallback = null
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            Api34ScreenCapture.unregister(activity, cb)
        }
    }

    @RequiresApi(Build.VERSION_CODES.UPSIDE_DOWN_CAKE)
    private object Api34ScreenCapture {
        fun register(activity: Activity, onCapture: () -> Unit): Any? {
            val callback = Activity.ScreenCaptureCallback { onCapture() }
            return try {
                activity.registerScreenCaptureCallback(activity.mainExecutor, callback)
                callback
            } catch (_: SecurityException) {
                null
            } catch (_: RuntimeException) {
                null
            }
        }

        fun unregister(activity: Activity, callback: Any) {
            try {
                activity.unregisterScreenCaptureCallback(callback as Activity.ScreenCaptureCallback)
            } catch (_: IllegalStateException) {
                // Already unregistered or activity finishing.
            } catch (_: RuntimeException) {
                // Ignore teardown races.
            }
        }
    }
}
