package sh.tunn.app

import android.Manifest
import android.app.Activity
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.provider.Settings
import androidx.core.app.ActivityCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.content.ContextCompat
import com.google.firebase.FirebaseApp
import com.google.firebase.messaging.FirebaseMessaging
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.MethodCall
import io.flutter.plugin.common.MethodChannel

/**
 * Bridges FCM registration, Android notification permissions/taps, and
 * encrypted local push keychain/inbox storage over the `sh.tunn/push`
 * MethodChannel, mirroring iOS `TunnPushBridge` 1-to-1.
 *
 * Dart -> Native methods:
 * - `requestPermission()` -> `{"granted": Bool, "status": String}`
 * - `getStatus()` -> `{"status": String, "env": "prod", "platform": "android", "token"?: String}`
 * - `getInitialNotification()` -> `Map<String, Any>?` (one-shot consume of cold-launch tap)
 * - `syncSharedPushKeychain(args)` -> `Bool`
 * - `clearSharedPushKeychain()` -> `Bool`
 * - `drainDeliveredAlerts()` -> `List<Map<String, Any>>`
 * - `drainDismissedAlerts()` -> `List<Map<String, Any>>`
 * - `clearDeliveredNotifications(args?)` -> `null`
 * - `reconcileDeliveredNotifications(args)` -> `null`
 * - `clearBadge()` -> `null`
 * - `openSettings()` -> `Bool`
 * - `isLiveActivitySupported()` -> `Bool`
 * - `setLiveActivityEnabled(args)` -> `null`
 * - `syncLiveActivity(args)` -> `null`
 * - `endLiveActivity(args)` -> `null`
 * - `getInitialDeepLink()` -> `String?`
 *
 * Native -> Dart callbacks:
 * - `onToken({"token": String, "env": "prod", "platform": "android"})`
 * - `onNotificationTap(payloadMap)`
 * - `onAlertDismiss({"id": String, "room": String, "node": String, "dismissed_at": String})`
 * - `onDeepLink("tunn://inbox")`
 */
class TunnPushBridge(private val activity: Activity) {
    private val appContext: Context = activity.applicationContext
    private val mainHandler = Handler(Looper.getMainLooper())
    private val pushKeyStore = PushKeyStore(appContext)
    private val prefs by lazy {
        appContext.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)
    }

    private var channel: MethodChannel? = null
    private var pendingInitialNotification: Map<String, Any>? = null
    private var initialNotificationConsumed = false
    private var pendingInitialDeepLink: String? = null
    private var initialDeepLinkConsumed = false
    private var pendingPermissionResult: MethodChannel.Result? = null

    fun register(flutterEngine: FlutterEngine) {
        TunnNotificationHelper.ensureChannel(appContext)
        TunnNotificationHelper.ensureLiveChannel(appContext)
        val methodChannel = MethodChannel(
            flutterEngine.dartExecutor.binaryMessenger,
            CHANNEL_NAME,
        )
        methodChannel.setMethodCallHandler { call, result ->
            handleMethodCall(call, result)
        }
        channel = methodChannel
        activeBridge = this
    }

    fun detach() {
        pendingPermissionResult = null
        channel?.setMethodCallHandler(null)
        channel = null
        if (activeBridge === this) {
            activeBridge = null
        }
    }

    fun handleIntent(intent: Intent?) {
        val deepLink = TunnNotificationHelper.extractDeepLink(intent)
        if (deepLink != null) {
            TunnNotificationHelper.clearDeepLinkExtras(intent)
            val ch = channel
            if (initialDeepLinkConsumed && ch != null) {
                mainHandler.post {
                    ch.invokeMethod("onDeepLink", deepLink)
                }
            } else {
                pendingInitialDeepLink = deepLink
            }
            return
        }

        val payload = TunnNotificationHelper.extractTapPayload(intent) ?: return
        TunnNotificationHelper.clearTapExtras(intent)

        val ch = channel
        if (initialNotificationConsumed && ch != null) {
            mainHandler.post {
                ch.invokeMethod("onNotificationTap", payload)
            }
        } else {
            pendingInitialNotification = payload
        }
    }

    fun onRequestPermissionsResult(
        requestCode: Int,
        grantResults: IntArray,
    ): Boolean {
        if (requestCode != REQUEST_CODE_POST_NOTIFICATIONS) return false
        val pending = pendingPermissionResult
        pendingPermissionResult = null

        val granted = grantResults.isNotEmpty() &&
            grantResults[0] == PackageManager.PERMISSION_GRANTED &&
            NotificationManagerCompat.from(appContext).areNotificationsEnabled()

        if (granted) {
            fetchFcmToken()
        }

        val status = if (granted) "authorized" else "denied"
        pending?.success(
            mapOf(
                "granted" to granted,
                "status" to status,
            )
        )
        return true
    }

    private fun handleMethodCall(call: MethodCall, result: MethodChannel.Result) {
        when (call.method) {
            "requestPermission" -> requestPermission(result)
            "getStatus" -> getStatus(result)
            "getInitialNotification" -> {
                initialNotificationConsumed = true
                val payload = pendingInitialNotification
                pendingInitialNotification = null
                result.success(payload)
            }
            "syncSharedPushKeychain" -> syncSharedPushKeychain(call.arguments, result)
            "clearSharedPushKeychain" -> {
                val ok = pushKeyStore.clearAll()
                if (ok) {
                    result.success(true)
                } else {
                    result.error(
                        "keychain_clear_failed",
                        "Failed to clear encrypted push keychain",
                        null,
                    )
                }
            }
            "drainDeliveredAlerts" -> {
                val alerts = pushKeyStore.drainAll()
                result.success(alerts.map { it.toWireMap() })
            }
            "drainDismissedAlerts" -> {
                val dismissed = pushKeyStore.drainAllDismissed()
                result.success(dismissed.map { it.toWireMap() })
            }
            "clearDeliveredNotifications" -> clearDeliveredNotifications(call.arguments, result)
            "reconcileDeliveredNotifications" -> reconcileDeliveredNotifications(call.arguments, result)
            "clearBadge" -> result.success(null)
            "openSettings" -> openSettings(result)
            "isLiveActivitySupported" -> result.success(true)
            "setLiveActivityEnabled" -> setLiveActivityEnabled(call.arguments, result)
            "syncLiveActivity" -> syncLiveActivity(call.arguments, result)
            "endLiveActivity" -> endLiveActivity(call.arguments, result)
            "getInitialDeepLink" -> {
                initialDeepLinkConsumed = true
                val deepLink = pendingInitialDeepLink
                pendingInitialDeepLink = null
                result.success(deepLink)
            }
            else -> result.notImplemented()
        }
    }

    private fun setLiveActivityEnabled(arguments: Any?, result: MethodChannel.Result) {
        val args = arguments as? Map<*, *>
        val enabled = args?.get("enabled") == true
        pushKeyStore.setLiveActivityEnabled(enabled)
        if (!enabled) {
            TunnNotificationHelper.cancelLiveSummaryNotification(appContext)
        }
        result.success(null)
    }

    private fun syncLiveActivity(arguments: Any?, result: MethodChannel.Result) {
        if (!pushKeyStore.isLiveActivityEnabled()) {
            result.success(null)
            return
        }
        val args = arguments as? Map<*, *>
        val working = (args?.get("working") as? Number)?.toInt() ?: 0
        val blocked = (args?.get("blocked") as? Number)?.toInt() ?: 0
        val error = (args?.get("error") as? Number)?.toInt() ?: 0
        val done = (args?.get("done") as? Number)?.toInt() ?: 0
        TunnNotificationHelper.showLiveSummaryNotification(
            context = appContext,
            working = working,
            blocked = blocked,
            error = error,
            done = done,
            isEnd = false,
        )
        result.success(null)
    }

    private fun endLiveActivity(arguments: Any?, result: MethodChannel.Result) {
        val args = arguments as? Map<*, *>
        val dismissImmediately = args?.get("dismiss_immediately") == true
        if (dismissImmediately || !pushKeyStore.isLiveActivityEnabled()) {
            TunnNotificationHelper.cancelLiveSummaryNotification(appContext)
        } else {
            TunnNotificationHelper.showLiveSummaryNotification(
                context = appContext,
                working = 0,
                blocked = 0,
                error = 0,
                done = 1,
                isEnd = true,
            )
        }
        result.success(null)
    }

    private fun requestPermission(result: MethodChannel.Result) {
        if (!isFirebaseConfigured(appContext)) {
            result.success(
                mapOf(
                    "granted" to false,
                    "status" to "unknown",
                )
            )
            return
        }

        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            val permissionGranted = ContextCompat.checkSelfPermission(
                activity,
                Manifest.permission.POST_NOTIFICATIONS,
            ) == PackageManager.PERMISSION_GRANTED
            if (permissionGranted) {
                val enabled = NotificationManagerCompat.from(appContext).areNotificationsEnabled()
                if (enabled) {
                    fetchFcmToken()
                }
                result.success(
                    mapOf(
                        "granted" to enabled,
                        "status" to if (enabled) "authorized" else "denied",
                    )
                )
                return
            }

            prefs.edit().putBoolean(KEY_PERMISSION_REQUESTED, true).apply()
            pendingPermissionResult?.success(
                mapOf(
                    "granted" to false,
                    "status" to computeAuthorizationStatus(),
                )
            )
            pendingPermissionResult = result
            ActivityCompat.requestPermissions(
                activity,
                arrayOf(Manifest.permission.POST_NOTIFICATIONS),
                REQUEST_CODE_POST_NOTIFICATIONS,
            )
        } else {
            val enabled = NotificationManagerCompat.from(appContext).areNotificationsEnabled()
            if (enabled) {
                fetchFcmToken()
            }
            result.success(
                mapOf(
                    "granted" to enabled,
                    "status" to if (enabled) "authorized" else "denied",
                )
            )
        }
    }

    private fun getStatus(result: MethodChannel.Result) {
        if (!isFirebaseConfigured(appContext)) {
            result.success(
                mapOf(
                    "status" to "unknown",
                    "env" to PUSH_ENV,
                    "platform" to PLATFORM,
                )
            )
            return
        }

        val status = computeAuthorizationStatus()
        val response = LinkedHashMap<String, Any>(4)
        response["status"] = status
        response["env"] = PUSH_ENV
        response["platform"] = PLATFORM

        val token = cachedToken
        if (!token.isNullOrEmpty()) {
            response["token"] = token
        } else if (status == "authorized") {
            fetchFcmToken()
        }
        result.success(response)
    }

    private fun computeAuthorizationStatus(): String {
        val enabled = NotificationManagerCompat.from(appContext).areNotificationsEnabled()
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            val granted = ContextCompat.checkSelfPermission(
                appContext,
                Manifest.permission.POST_NOTIFICATIONS,
            ) == PackageManager.PERMISSION_GRANTED
            if (granted) {
                return if (enabled) "authorized" else "denied"
            }
            val alreadyRequested = prefs.getBoolean(KEY_PERMISSION_REQUESTED, false)
            return if (alreadyRequested) "denied" else "notDetermined"
        }
        return if (enabled) "authorized" else "denied"
    }

    private fun fetchFcmToken() {
        if (!isFirebaseConfigured(appContext)) return
        runCatching {
            FirebaseMessaging.getInstance().token.addOnSuccessListener { token ->
                if (!token.isNullOrEmpty()) {
                    handleNewToken(token)
                }
            }
        }
    }

    private fun syncSharedPushKeychain(arguments: Any?, result: MethodChannel.Result) {
        val payloadBytes = SharedPushKeychain.normalizeKeychainBlob(arguments)
        if (payloadBytes == null || payloadBytes.isEmpty()) {
            result.error(
                "invalid_arguments",
                "Expected shared push keychain JSON payload",
                null,
            )
            return
        }

        if (pushKeyStore.writeKeychainData(payloadBytes)) {
            result.success(true)
        } else {
            result.error(
                "keychain_write_failed",
                "Failed to persist encrypted push keychain",
                null,
            )
        }
    }

    private fun clearDeliveredNotifications(arguments: Any?, result: MethodChannel.Result) {
        val args = arguments as? Map<*, *>
        val node = (args?.get("node") as? String)?.takeIf { it.isNotEmpty() }
        val tab = (args?.get("tab") as? String)?.takeIf { it.isNotEmpty() }
        TunnNotificationHelper.clearDeliveredNotifications(appContext, node, tab)
        result.success(null)
    }

    private fun reconcileDeliveredNotifications(arguments: Any?, result: MethodChannel.Result) {
        val args = arguments as? Map<*, *>
        val roomId = (args?.get("room") as? String)?.takeIf { it.isNotEmpty() }
        val onlineNodes = (args?.get("online_nodes") as? List<*>)
            ?.mapNotNull { (it as? String)?.takeIf { s -> s.isNotEmpty() } }
            ?.toSet()
            .orEmpty()
        if (roomId == null || onlineNodes.isEmpty()) {
            result.success(null)
            return
        }
        val activeAlertIds = (args?.get("active_alert_ids") as? List<*>)
            ?.mapNotNull { (it as? String)?.takeIf { s -> s.isNotEmpty() } }
            ?.toSet()
            .orEmpty()
        TunnNotificationHelper.reconcileDeliveredNotifications(
            context = appContext,
            roomId = roomId,
            onlineNodes = onlineNodes,
            activeAlertIds = activeAlertIds,
        )
        result.success(null)
    }

    private fun openSettings(result: MethodChannel.Result) {
        val opened = try {
            val intent = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
                Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS).apply {
                    putExtra(Settings.EXTRA_APP_PACKAGE, activity.packageName)
                }
            } else {
                Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS).apply {
                    putExtra("app_package", activity.packageName)
                    putExtra("app_uid", activity.applicationInfo.uid)
                }
            }
            intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            activity.startActivity(intent)
            true
        } catch (_: Exception) {
            try {
                val fallback = Intent(
                    Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
                    Uri.fromParts("package", activity.packageName, null),
                ).apply {
                    addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                }
                activity.startActivity(fallback)
                true
            } catch (_: Exception) {
                false
            }
        }
        result.success(opened)
    }

    private fun emitToken(token: String) {
        val ch = channel ?: return
        val payload = mapOf(
            "token" to token,
            "env" to PUSH_ENV,
            "platform" to PLATFORM,
        )
        mainHandler.post {
            ch.invokeMethod("onToken", payload)
        }
    }

    fun emitAlertDismiss(record: DismissedPushAlert) {
        mainHandler.post {
            if (!isAppForeground) return@post
            val ch = channel ?: return@post
            ch.invokeMethod(
                "onAlertDismiss",
                record.toWireMap(),
                object : MethodChannel.Result {
                    override fun success(result: Any?) {
                        if (result == true) {
                            pushKeyStore.removeDismissed(
                                id = record.id,
                                node = record.node,
                                room = record.room,
                            )
                        }
                    }

                    override fun error(
                        errorCode: String,
                        errorMessage: String?,
                        errorDetails: Any?,
                    ) {
                        // Leave tombstone queued for next foreground drain.
                    }

                    override fun notImplemented() {
                        // Leave tombstone queued for next foreground drain.
                    }
                },
            )
        }
    }

    companion object {
        const val CHANNEL_NAME = "sh.tunn/push"
        private const val PREFS_NAME = "sh_tunn_push_prefs"
        private const val KEY_PERMISSION_REQUESTED = "permission_requested"
        private const val REQUEST_CODE_POST_NOTIFICATIONS = 10421
        private const val PUSH_ENV = "prod"
        private const val PLATFORM = "android"

        @Volatile
        var isAppForeground: Boolean = false
            private set

        @Volatile
        private var cachedToken: String? = null

        @Volatile
        private var activeBridge: TunnPushBridge? = null

        fun setAppForeground(foreground: Boolean) {
            isAppForeground = foreground
        }

        fun handleNewToken(token: String) {
            if (token.isEmpty()) return
            cachedToken = token
            activeBridge?.emitToken(token)
        }

        fun emitAlertDismiss(record: DismissedPushAlert) {
            activeBridge?.emitAlertDismiss(record)
        }

        fun isFirebaseConfigured(context: Context): Boolean {
            return runCatching {
                val apps = FirebaseApp.getApps(context.applicationContext)
                if (apps.isEmpty()) return false
                val opts = apps.first().options
                val appId = opts.applicationId
                val projectId = opts.projectId
                appId.isNotEmpty() &&
                    !appId.startsWith("REPLACE_WITH_") &&
                    !projectId.isNullOrEmpty() &&
                    !projectId.startsWith("REPLACE_WITH_")
            }.getOrDefault(false)
        }
    }
}
