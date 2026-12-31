package sh.tunn.app

import android.app.Activity
import android.content.Intent
import android.net.VpnService
import android.os.Handler
import android.os.Looper
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.BinaryMessenger
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlin.coroutines.resume
import kotlin.coroutines.resumeWithException

/**
 * Abstraction over [TunnVpnRuntime] so [TunnVpnBridge] can be unit-tested on
 * the JVM without launching an Android [VpnService].
 */
internal interface TunnVpnController {
    fun addListener(listener: (TunnVpnSnapshot) -> Unit)
    fun removeListener(listener: (TunnVpnSnapshot) -> Unit)
    fun currentSnapshot(profileInstalled: Boolean): TunnVpnSnapshot
    fun queryState(profileInstalled: Boolean, callback: (TunnVpnSnapshot) -> Unit)
    fun start(params: TunnVpnStartParams, callback: (Result<TunnVpnSnapshot>) -> Unit)
    fun stop(callback: () -> Unit)
    fun updateNodes(nodesJSON: String, callback: (Result<Unit>) -> Unit)
    fun setExit(
        nodeName: String,
        profileInstalled: Boolean,
        callback: (Result<TunnVpnSnapshot>) -> Unit,
    )
    fun setRoutePolicy(policy: String, callback: (Result<Unit>) -> Unit)
    fun setRewriteHosts(originsJSON: String, callback: (Result<Unit>) -> Unit)
}

internal class AndroidTunnVpnController(
    private val activity: Activity,
) : TunnVpnController {
    override fun addListener(listener: (TunnVpnSnapshot) -> Unit) =
        TunnVpnRuntime.addListener(listener)

    override fun removeListener(listener: (TunnVpnSnapshot) -> Unit) =
        TunnVpnRuntime.removeListener(listener)

    override fun currentSnapshot(profileInstalled: Boolean): TunnVpnSnapshot =
        TunnVpnRuntime.currentSnapshot(profileInstalled)

    override fun queryState(profileInstalled: Boolean, callback: (TunnVpnSnapshot) -> Unit) =
        TunnVpnRuntime.queryState(profileInstalled, callback)

    override fun start(params: TunnVpnStartParams, callback: (Result<TunnVpnSnapshot>) -> Unit) =
        TunnVpnRuntime.requestStart(activity, params, callback)

    override fun stop(callback: () -> Unit) =
        TunnVpnRuntime.requestStop(activity, callback)

    override fun updateNodes(nodesJSON: String, callback: (Result<Unit>) -> Unit) =
        TunnVpnRuntime.updateNodes(nodesJSON, callback)

    override fun setExit(
        nodeName: String,
        profileInstalled: Boolean,
        callback: (Result<TunnVpnSnapshot>) -> Unit,
    ) = TunnVpnRuntime.setExit(nodeName, profileInstalled, callback)

    override fun setRoutePolicy(policy: String, callback: (Result<Unit>) -> Unit) =
        TunnVpnRuntime.setRoutePolicy(policy, callback)

    override fun setRewriteHosts(originsJSON: String, callback: (Result<Unit>) -> Unit) =
        TunnVpnRuntime.setRewriteHosts(originsJSON, callback)
}

/**
 * Bridges Flutter's Pigeon `TunnVpnHostApi` / `TunnVpnFlutterApi` contract to
 * Android's [TunnVpnService].
 */
class TunnVpnBridge internal constructor(
    private val prepareVpn: () -> Intent?,
    private val launchPrepareIntent: (Intent, Int) -> Unit,
    private val controller: TunnVpnController,
    private val postMain: (() -> Unit) -> Unit,
    private val mainDispatcher: CoroutineDispatcher = Dispatchers.Main,
    private val onStateChangedOverride: ((BridgeVpnSnapshot) -> Unit)? = null,
) : TunnVpnHostApi {

    constructor(activity: Activity) : this(
        prepareVpn = { VpnService.prepare(activity) },
        launchPrepareIntent = { intent, reqCode ->
            @Suppress("DEPRECATION")
            activity.startActivityForResult(intent, reqCode)
        },
        controller = AndroidTunnVpnController(activity),
        postMain = createMainPoster(),
    )

    companion object {
        const val VPN_PREPARE_REQUEST_CODE = 0x5456

        private fun createMainPoster(): (() -> Unit) -> Unit {
            val handler = Handler(Looper.getMainLooper())
            return { block ->
                if (Looper.myLooper() == Looper.getMainLooper()) {
                    block()
                } else {
                    handler.post(block)
                }
            }
        }
    }

    private var binaryMessenger: BinaryMessenger? = null
    private var flutterApi: TunnVpnFlutterApi? = null
    private var bridgeScope: CoroutineScope? = null
    private var pendingInstallCallback: ((BridgeVpnInstallResult) -> Unit)? = null

    private val stateListener: (TunnVpnSnapshot) -> Unit = { snapshot ->
        pushSnapshot(snapshot.toBridge())
    }

    init {
        if (onStateChangedOverride != null) {
            controller.addListener(stateListener)
        }
    }

    fun register(flutterEngine: FlutterEngine) {
        register(flutterEngine.dartExecutor.binaryMessenger)
    }

    internal fun register(messenger: BinaryMessenger) {
        detach()
        binaryMessenger = messenger
        bridgeScope = CoroutineScope(SupervisorJob() + mainDispatcher)
        TunnVpnHostApi.setUp(messenger, this)
        flutterApi = TunnVpnFlutterApi(messenger)
        controller.addListener(stateListener)
    }

    fun detach() {
        controller.removeListener(stateListener)
        bridgeScope?.cancel()
        bridgeScope = null
        binaryMessenger?.let { TunnVpnHostApi.setUp(it, null) }
        binaryMessenger = null
        flutterApi = null
        pendingInstallCallback?.let { pending ->
            pendingInstallCallback = null
            postMain { pending(BridgeVpnInstallResult.DENIED) }
        }
    }

    fun onActivityResult(requestCode: Int, resultCode: Int): Boolean {
        if (requestCode != VPN_PREPARE_REQUEST_CODE) return false
        val pending = pendingInstallCallback ?: return true
        pendingInstallCallback = null
        val granted = resultCode == Activity.RESULT_OK
        postMain {
            if (granted) {
                emitCurrentState(profileInstalled = true)
                pending(BridgeVpnInstallResult.INSTALLED)
            } else {
                pending(BridgeVpnInstallResult.DENIED)
            }
        }
        return true
    }

    // MARK: - TunnVpnHostApi

    override suspend fun getState(): BridgeVpnSnapshot {
        val installed = isProfileInstalled()
        return suspendCancellableCoroutine { cont ->
            controller.queryState(installed) { snapshot ->
                postMain {
                    if (cont.isActive) cont.resume(snapshot.toBridge())
                }
            }
        }
    }

    override suspend fun installProfile(): BridgeVpnInstallResult {
        val prepareIntent = try {
            prepareVpn()
        } catch (e: Exception) {
            throw VpnBridgeError("unavailable", e.message ?: "VPN service is unavailable.")
        }
        if (prepareIntent == null) {
            return BridgeVpnInstallResult.ALREADY_INSTALLED
        }

        return suspendCancellableCoroutine { cont ->
            // Cancel any superseded permission prompt cleanly.
            pendingInstallCallback?.let { prev ->
                pendingInstallCallback = null
                postMain { prev(BridgeVpnInstallResult.DENIED) }
            }
            val callback: (BridgeVpnInstallResult) -> Unit = { result ->
                if (cont.isActive) cont.resume(result)
            }
            pendingInstallCallback = callback
            cont.invokeOnCancellation {
                if (pendingInstallCallback === callback) {
                    pendingInstallCallback = null
                }
            }

            try {
                launchPrepareIntent(prepareIntent, VPN_PREPARE_REQUEST_CODE)
            } catch (e: Exception) {
                if (pendingInstallCallback === callback) {
                    pendingInstallCallback = null
                }
                if (cont.isActive) {
                    cont.resumeWithException(
                        VpnBridgeError(
                            "install_failed",
                            e.message ?: "Could not launch VPN permission dialog.",
                        ),
                    )
                }
            }
        }
    }

    override suspend fun start(config: BridgeVpnStartConfig): BridgeVpnSnapshot {
        if (config.keyPem.isBlank()) {
            throw VpnBridgeError("bad_args", "Missing VPN SSH key.")
        }
        if (!isProfileInstalled()) {
            emitCurrentState(profileInstalled = false)
            throw VpnBridgeError("not_installed", "VPN permission has not been granted.")
        }
        val params = TunnVpnStartParams.fromBridge(config)
        return awaitControllerResult("start_failed", "System VPN failed to start.", TunnVpnSnapshot::toBridge) {
            controller.start(params, it)
        }
    }

    override suspend fun stop() {
        suspendCancellableCoroutine { cont ->
            controller.stop {
                postMain {
                    if (cont.isActive) cont.resume(Unit)
                }
            }
        }
    }

    override suspend fun updateNodes(nodes: List<BridgeVpnNode>) {
        val nodesJSON = TunnVpnStartParams.encodeNodesJson(nodes)
        awaitControllerResult("update_nodes_failed", "Failed to update tunnel nodes.", {}) {
            controller.updateNodes(nodesJSON, it)
        }
    }

    override suspend fun setExit(nodeName: String): BridgeVpnSnapshot =
        awaitControllerResult("set_exit_failed", "Failed to switch exit node.", TunnVpnSnapshot::toBridge) {
            controller.setExit(nodeName, isProfileInstalled(), it)
        }

    override suspend fun setRoutePolicy(policy: String) {
        awaitControllerResult("set_route_policy_failed", "Failed to update route policy.", {}) {
            controller.setRoutePolicy(policy, it)
        }
    }

    override suspend fun setRewriteHosts(origins: List<String>) {
        val originsJSON = TunnVpnStartParams.encodeStringListJson(origins)
        awaitControllerResult("set_rewrite_hosts_failed", "Failed to update rewrite hosts.", {}) {
            controller.setRewriteHosts(originsJSON, it)
        }
    }

    override suspend fun configureDebugLog(enabled: Boolean): String? {
        // Android's VpnService runs in the same process as Flutter, so
        // libtunn.so's rolling debug log is already managed by the main app.
        return null
    }

    override suspend fun clearDebugLog() {
        // Shared with main process debug logger; nothing extra to clear.
    }

    private suspend fun <T, R> awaitControllerResult(
        errorCode: String,
        defaultErrorMessage: String,
        transform: (T) -> R,
        invoke: ((Result<T>) -> Unit) -> Unit,
    ): R = suspendCancellableCoroutine { cont ->
        invoke { outcome ->
            postMain {
                if (!cont.isActive) return@postMain
                outcome.fold(
                    onSuccess = { cont.resume(transform(it)) },
                    onFailure = { err ->
                        cont.resumeWithException(
                            VpnBridgeError(errorCode, err.message ?: defaultErrorMessage),
                        )
                    },
                )
            }
        }
    }

    private fun isProfileInstalled(): Boolean =
        runCatching { prepareVpn() == null }.getOrDefault(false)

    private fun emitCurrentState(profileInstalled: Boolean) {
        val snap = controller.currentSnapshot(profileInstalled)
        pushSnapshot(snap.toBridge())
    }

    private fun pushSnapshot(snapshot: BridgeVpnSnapshot) {
        val override = onStateChangedOverride
        if (override != null) {
            postMain { override(snapshot) }
            return
        }
        val api = flutterApi ?: return
        val scope = bridgeScope ?: return
        postMain {
            scope.launch {
                runCatching { api.onStateChanged(snapshot) }
            }
        }
    }
}
