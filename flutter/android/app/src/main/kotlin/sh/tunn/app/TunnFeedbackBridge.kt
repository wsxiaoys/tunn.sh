package sh.tunn.app

import android.app.Activity
import android.content.pm.PackageManager
import android.os.Build
import androidx.annotation.RequiresApi
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.EventChannel
import io.flutter.plugin.common.MethodChannel

/**
 * Bridges Android 14+ screenshot capture callbacks (`sh.tunn.app/screenshot_events`)
 * and redacted device metadata (`sh.tunn.app/feedback_device_info`) to Flutter.
 */
class TunnFeedbackBridge(private val activity: Activity) : EventChannel.StreamHandler {
    private var eventChannel: EventChannel? = null
    private var methodChannel: MethodChannel? = null
    private var eventSink: EventChannel.EventSink? = null
    private var activityStarted: Boolean = false
    private var screenCaptureCallback: Any? = null

    fun register(flutterEngine: FlutterEngine) {
        detach()
        val messenger = flutterEngine.dartExecutor.binaryMessenger

        val events = EventChannel(messenger, SCREENSHOT_CHANNEL)
        events.setStreamHandler(this)
        eventChannel = events

        val methods = MethodChannel(messenger, DEVICE_INFO_CHANNEL)
        methods.setMethodCallHandler { call, result ->
            if (call.method == "getDeviceInfo") {
                result.success(buildDeviceInfo())
            } else {
                result.notImplemented()
            }
        }
        methodChannel = methods
    }

    fun detach() {
        unregisterScreenCapture()
        eventChannel?.setStreamHandler(null)
        eventChannel = null
        methodChannel?.setMethodCallHandler(null)
        methodChannel = null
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

    override fun onListen(arguments: Any?, events: EventChannel.EventSink?) {
        eventSink = events
        syncScreenCaptureRegistration()
    }

    override fun onCancel(arguments: Any?) {
        eventSink = null
        unregisterScreenCapture()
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

    private fun buildDeviceInfo(): Map<String, String> {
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

        return mapOf(
            "platform" to "android",
            "appVersion" to appVersion,
            "buildNumber" to buildNumber,
            "osVersion" to (Build.VERSION.RELEASE ?: ""),
            "deviceModel" to deviceModel,
        )
    }

    companion object {
        const val SCREENSHOT_CHANNEL = "sh.tunn.app/screenshot_events"
        const val DEVICE_INFO_CHANNEL = "sh.tunn.app/feedback_device_info"
    }
}
