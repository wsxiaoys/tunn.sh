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
import io.flutter.plugin.common.BinaryMessenger
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.suspendCancellableCoroutine

internal interface LiveSummaryNotifier {
    fun show(working: Int, blocked: Int, error: Int, done: Int, isEnd: Boolean)
    fun cancel()
    fun isShown(): Boolean
}

internal class AndroidLiveSummaryNotifier(
    private val appContext: Context,
) : LiveSummaryNotifier {
    override fun show(working: Int, blocked: Int, error: Int, done: Int, isEnd: Boolean) {
        TunnNotificationHelper.showLiveSummaryNotification(
            context = appContext,
            working = working,
            blocked = blocked,
            error = error,
            done = done,
            isEnd = isEnd,
        )
    }

    override fun cancel() {
        TunnNotificationHelper.cancelLiveSummaryNotification(appContext)
    }

    override fun isShown(): Boolean = TunnNotificationHelper.isLiveSummaryShown(appContext)
}

/**
 * Bridges FCM registration, Android notification permissions/taps, and
 * encrypted local push keychain/inbox storage over the Pigeon-generated
 * `TunnPushHostApi` / `TunnPushFlutterApi` contract, mirroring iOS
 * `TunnPushBridge` 1-to-1.
 */
class TunnPushBridge internal constructor(
    private val activity: Activity,
    private val appContext: Context = activity.applicationContext,
    private val mainDispatcher: CoroutineDispatcher = Dispatchers.Main,
    private val postToMain: (Runnable) -> Unit = { runnable ->
        Handler(Looper.getMainLooper()).post(runnable)
    },
    private val pushKeyStore: PushKeyStore = PushKeyStore(appContext),
    private val liveSummaryNotifier: LiveSummaryNotifier = AndroidLiveSummaryNotifier(appContext),
) : TunnPushHostApi {
    constructor(activity: Activity) : this(activity = activity, appContext = activity.applicationContext)

    private val prefs by lazy {
        appContext.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)
    }

    private var binaryMessenger: BinaryMessenger? = null
    private var flutterApi: TunnPushFlutterApi? = null
    private var bridgeScope: CoroutineScope? = null
    private var pendingInitialNotification: BridgePushTapPayload? = null
    private var initialNotificationConsumed = false
    private var pendingInitialDeepLink: String? = null
    private var initialDeepLinkConsumed = false
    private var pendingPermissionCallback: ((Result<BridgePushPermissionResult>) -> Unit)? = null

    fun register(flutterEngine: FlutterEngine) {
        TunnNotificationHelper.ensureChannel(appContext)
        TunnNotificationHelper.ensureLiveChannel(appContext)
        val messenger = flutterEngine.dartExecutor.binaryMessenger
        binaryMessenger = messenger
        bridgeScope?.cancel()
        bridgeScope = CoroutineScope(SupervisorJob() + mainDispatcher)
        TunnPushHostApi.setUp(messenger, this)
        flutterApi = TunnPushFlutterApi(messenger)
        activeBridge = this
    }

    fun detach() {
        val pending = pendingPermissionCallback
        pendingPermissionCallback = null
        pending?.invoke(
            Result.success(
                BridgePushPermissionResult(
                    granted = false,
                    status = BridgePushAuthorizationStatus.UNKNOWN,
                )
            )
        )
        bridgeScope?.cancel()
        bridgeScope = null
        binaryMessenger?.let { TunnPushHostApi.setUp(it, null) }
        binaryMessenger = null
        flutterApi = null
        if (activeBridge === this) {
            activeBridge = null
        }
    }

    fun handleIntent(intent: Intent?) {
        val deepLink = TunnNotificationHelper.extractDeepLink(intent)
        if (deepLink != null) {
            TunnNotificationHelper.clearDeepLinkExtras(intent)
            val api = flutterApi
            val scope = bridgeScope
            if (initialDeepLinkConsumed && api != null && scope != null) {
                scope.launch {
                    runCatching { api.onDeepLink(deepLink) }
                }
            } else {
                pendingInitialDeepLink = deepLink
            }
            return
        }

        val payload = TunnNotificationHelper.extractTapPayload(intent) ?: return
        TunnNotificationHelper.clearTapExtras(intent)

        val api = flutterApi
        val scope = bridgeScope
        if (initialNotificationConsumed && api != null && scope != null) {
            scope.launch {
                runCatching { api.onNotificationTap(payload) }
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
        val pending = pendingPermissionCallback
        pendingPermissionCallback = null

        val granted = grantResults.isNotEmpty() &&
            grantResults[0] == PackageManager.PERMISSION_GRANTED &&
            NotificationManagerCompat.from(appContext).areNotificationsEnabled()

        if (granted) {
            fetchFcmToken()
        }

        val status = if (granted) {
            BridgePushAuthorizationStatus.AUTHORIZED
        } else {
            BridgePushAuthorizationStatus.DENIED
        }
        pending?.invoke(
            Result.success(
                BridgePushPermissionResult(
                    granted = granted,
                    status = status,
                )
            )
        )
        return true
    }

    // MARK: - TunnPushHostApi

    override suspend fun requestPermission(): BridgePushPermissionResult {
        if (binaryMessenger == null || activity.isFinishing || activity.isDestroyed) {
            return BridgePushPermissionResult(
                granted = false,
                status = BridgePushAuthorizationStatus.UNKNOWN,
            )
        }
        if (!isFirebaseConfigured(appContext)) {
            return BridgePushPermissionResult(
                granted = false,
                status = BridgePushAuthorizationStatus.UNKNOWN,
            )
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
                return BridgePushPermissionResult(
                    granted = enabled,
                    status = if (enabled) {
                        BridgePushAuthorizationStatus.AUTHORIZED
                    } else {
                        BridgePushAuthorizationStatus.DENIED
                    },
                )
            }

            prefs.edit().putBoolean(KEY_PERMISSION_REQUESTED, true).apply()
            val previous = pendingPermissionCallback
            pendingPermissionCallback = null
            previous?.invoke(
                Result.success(
                    BridgePushPermissionResult(
                        granted = false,
                        status = computeAuthorizationStatus(),
                    )
                )
            )

            return suspendCancellableCoroutine { continuation ->
                val callback: (Result<BridgePushPermissionResult>) -> Unit = { res ->
                    if (continuation.isActive) {
                        continuation.resumeWith(res)
                    }
                }
                pendingPermissionCallback = callback
                continuation.invokeOnCancellation {
                    if (pendingPermissionCallback === callback) {
                        pendingPermissionCallback = null
                    }
                }
                ActivityCompat.requestPermissions(
                    activity,
                    arrayOf(Manifest.permission.POST_NOTIFICATIONS),
                    REQUEST_CODE_POST_NOTIFICATIONS,
                )
            }
        } else {
            val enabled = NotificationManagerCompat.from(appContext).areNotificationsEnabled()
            if (enabled) {
                fetchFcmToken()
            }
            return BridgePushPermissionResult(
                granted = enabled,
                status = if (enabled) {
                    BridgePushAuthorizationStatus.AUTHORIZED
                } else {
                    BridgePushAuthorizationStatus.DENIED
                },
            )
        }
    }

    override suspend fun getStatus(): BridgePushStatus {
        if (!isFirebaseConfigured(appContext)) {
            return BridgePushStatus(
                status = BridgePushAuthorizationStatus.UNKNOWN,
                platform = PLATFORM,
                env = PUSH_ENV,
                token = null,
            )
        }

        val status = computeAuthorizationStatus()
        val token = cachedToken?.takeIf { it.isNotEmpty() }
        if (token == null && status == BridgePushAuthorizationStatus.AUTHORIZED) {
            fetchFcmToken()
        }
        return BridgePushStatus(
            status = status,
            platform = PLATFORM,
            env = PUSH_ENV,
            token = token,
        )
    }

    override fun getInitialNotification(): BridgePushTapPayload? {
        initialNotificationConsumed = true
        val payload = pendingInitialNotification
        pendingInitialNotification = null
        return payload
    }

    override fun syncSharedPushKeychain(keychain: BridgeSharedPushKeychain): Boolean {
        val hwKeyId = keychain.hwKeyId?.takeIf { it.isNotEmpty() }
        if ((keychain.x25519Priv.isEmpty() && hwKeyId == null) || keychain.roomId.isEmpty()) {
            throw PushBridgeError(
                code = "invalid_arguments",
                message = "Expected non-empty roomId and either x25519Priv or hwKeyId in shared push keychain",
                details = null,
            )
        }
        val payloadBytes = SharedPushKeychain(
            x25519Priv = keychain.x25519Priv,
            roomId = keychain.roomId,
            nodes = keychain.nodes,
            hwKeyId = hwKeyId,
        ).encodeBytes()
        if (pushKeyStore.writeKeychainData(payloadBytes)) {
            return true
        }
        throw PushBridgeError(
            code = "keychain_write_failed",
            message = "Failed to persist encrypted push keychain",
            details = null,
        )
    }

    override fun clearSharedPushKeychain(): Boolean {
        if (pushKeyStore.clearSharedPushData()) {
            return true
        }
        throw PushBridgeError(
            code = "keychain_clear_failed",
            message = "Failed to clear encrypted push keychain",
            details = null,
        )
    }

    override fun drainDeliveredAlerts(): List<BridgeDeliveredPushAlert> {
        return pushKeyStore.drainAll().map { alert ->
            BridgeDeliveredPushAlert(
                id = alert.id,
                room = alert.room,
                node = alert.node,
                tab = alert.tab,
                state = alert.state,
                kind = alert.kind?.takeIf { it.isNotEmpty() },
                title = alert.title,
                app = alert.app,
                workspace = alert.workspace,
                workspaceLabel = alert.workspaceLabel,
                cwd = alert.cwd,
                cwdLabel = alert.cwdLabel,
                msg = alert.msg,
                snippet = alert.snippet,
                since = alert.since,
                receivedAt = alert.receivedAt,
            )
        }
    }

    override fun drainDismissedAlerts(): List<BridgePushAlertDismissEvent> {
        return pushKeyStore.drainAllDismissed().map { record ->
            BridgePushAlertDismissEvent(
                id = record.id,
                room = record.room,
                node = record.node,
                dismissedAt = record.dismissedAt,
            )
        }
    }

    override suspend fun clearDeliveredNotifications(node: String?, tab: String?) {
        val normalizedNode = node?.takeIf { it.isNotEmpty() }
        val normalizedTab = tab?.takeIf { it.isNotEmpty() }
        TunnNotificationHelper.clearDeliveredNotifications(
            appContext,
            normalizedNode,
            normalizedTab,
        )
    }

    override suspend fun reconcileDeliveredNotifications(
        roomId: String,
        onlineNodes: List<String>,
        activeAlertIds: List<String>,
    ) {
        val normalizedNodes = onlineNodes.filter { it.isNotEmpty() }.toSet()
        if (roomId.isEmpty() || normalizedNodes.isEmpty()) {
            return
        }
        val normalizedAlerts = activeAlertIds.filter { it.isNotEmpty() }.toSet()
        TunnNotificationHelper.reconcileDeliveredNotifications(
            context = appContext,
            roomId = roomId,
            onlineNodes = normalizedNodes,
            activeAlertIds = normalizedAlerts,
        )
    }

    override suspend fun clearBadge() {
        // Android manages notification badges automatically from active notifications.
    }

    override suspend fun openSettings(): Boolean {
        if (binaryMessenger == null || activity.isFinishing || activity.isDestroyed) {
            return false
        }
        return try {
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
    }

    override fun isLiveActivitySupported(): Boolean = true

    override fun setLiveActivityEnabled(enabled: Boolean) {
        pushKeyStore.setLiveActivityEnabled(enabled)
        if (!enabled) {
            liveSummaryNotifier.cancel()
        }
    }

    override fun syncLiveActivity(counts: BridgeLiveActivityCounts) {
        if (!pushKeyStore.isLiveActivityEnabled()) {
            return
        }
        val working = counts.working.toInt()
        val blocked = counts.blocked.toInt()
        val error = counts.error.toInt()
        val done = counts.done.toInt()
        if (maxOf(0, working) + maxOf(0, blocked) + maxOf(0, error) == 0 &&
            !liveSummaryNotifier.isShown()
        ) {
            return
        }
        liveSummaryNotifier.show(
            working = working,
            blocked = blocked,
            error = error,
            done = done,
            isEnd = false,
        )
    }

    override fun endLiveActivity(dismissImmediately: Boolean) {
        if (dismissImmediately || !pushKeyStore.isLiveActivityEnabled()) {
            liveSummaryNotifier.cancel()
        } else if (liveSummaryNotifier.isShown()) {
            liveSummaryNotifier.show(
                working = 0,
                blocked = 0,
                error = 0,
                done = 1,
                isEnd = true,
            )
        }
    }

    override fun getInitialDeepLink(): String? {
        initialDeepLinkConsumed = true
        val deepLink = pendingInitialDeepLink
        pendingInitialDeepLink = null
        return deepLink
    }

    // MARK: - Helpers

    private fun computeAuthorizationStatus(): BridgePushAuthorizationStatus {
        val enabled = NotificationManagerCompat.from(appContext).areNotificationsEnabled()
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            val granted = ContextCompat.checkSelfPermission(
                appContext,
                Manifest.permission.POST_NOTIFICATIONS,
            ) == PackageManager.PERMISSION_GRANTED
            if (granted) {
                return if (enabled) {
                    BridgePushAuthorizationStatus.AUTHORIZED
                } else {
                    BridgePushAuthorizationStatus.DENIED
                }
            }
            val alreadyRequested = prefs.getBoolean(KEY_PERMISSION_REQUESTED, false)
            return if (alreadyRequested) {
                BridgePushAuthorizationStatus.DENIED
            } else {
                BridgePushAuthorizationStatus.NOT_DETERMINED
            }
        }
        return if (enabled) {
            BridgePushAuthorizationStatus.AUTHORIZED
        } else {
            BridgePushAuthorizationStatus.DENIED
        }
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

    private fun emitToken(token: String) {
        postToMain(Runnable {
            val api = flutterApi ?: return@Runnable
            val scope = bridgeScope ?: return@Runnable
            val event = BridgePushTokenEvent(
                token = token,
                env = PUSH_ENV,
                platform = PLATFORM,
            )
            scope.launch {
                runCatching { api.onToken(event) }
            }
        })
    }

    fun emitDeliveredAlert() {
        postToMain(Runnable {
            if (!isAppForeground) return@Runnable
            val api = flutterApi ?: return@Runnable
            val scope = bridgeScope ?: return@Runnable
            scope.launch {
                runCatching { api.onDeliveredAlert() }
            }
        })
    }

    fun emitAlertDismiss(record: DismissedPushAlert) {
        postToMain(Runnable {
            if (!isAppForeground) return@Runnable
            val api = flutterApi ?: return@Runnable
            val scope = bridgeScope ?: return@Runnable
            val event = BridgePushAlertDismissEvent(
                id = record.id,
                room = record.room,
                node = record.node,
                dismissedAt = record.dismissedAt,
            )
            scope.launch {
                val acknowledged = runCatching { api.onAlertDismiss(event) }.getOrDefault(false)
                if (acknowledged) {
                    pushKeyStore.removeDismissed(
                        id = record.id,
                        node = record.node,
                        room = record.room,
                    )
                }
            }
        })
    }

    companion object {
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

        fun emitDeliveredAlert() {
            activeBridge?.emitDeliveredAlert()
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
