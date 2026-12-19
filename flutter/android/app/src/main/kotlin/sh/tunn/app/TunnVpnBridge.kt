package sh.tunn.app

import android.app.Activity
import android.content.Intent
import android.net.VpnService
import android.os.Handler
import android.os.Looper
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.BinaryMessenger
import io.flutter.plugin.common.EventChannel
import io.flutter.plugin.common.MethodCall
import io.flutter.plugin.common.MethodChannel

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
 * Bridges Flutter's `tunn.sh/system_vpn` MethodChannel and
 * `tunn.sh/system_vpn/events` EventChannel to Android's [TunnVpnService].
 */
class TunnVpnBridge internal constructor(
    private val prepareVpn: () -> Intent?,
    private val launchPrepareIntent: (Intent, Int) -> Unit,
    private val controller: TunnVpnController,
    private val postMain: (() -> Unit) -> Unit,
) : MethodChannel.MethodCallHandler, EventChannel.StreamHandler {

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
        const val METHOD_CHANNEL_NAME = "tunn.sh/system_vpn"
        const val EVENT_CHANNEL_NAME = "tunn.sh/system_vpn/events"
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

    private var methodChannel: MethodChannel? = null
    private var eventChannel: EventChannel? = null
    private var eventSink: EventChannel.EventSink? = null
    private var pendingInstallResult: MethodChannel.Result? = null

    private val stateListener: (TunnVpnSnapshot) -> Unit = { snapshot ->
        postMain {
            eventSink?.success(snapshot.toMap())
        }
    }

    fun register(flutterEngine: FlutterEngine) {
        register(flutterEngine.dartExecutor.binaryMessenger)
    }

    internal fun register(messenger: BinaryMessenger) {
        detach()
        methodChannel = MethodChannel(messenger, METHOD_CHANNEL_NAME).also {
            it.setMethodCallHandler(this)
        }
        eventChannel = EventChannel(messenger, EVENT_CHANNEL_NAME).also {
            it.setStreamHandler(this)
        }
    }

    fun detach() {
        controller.removeListener(stateListener)
        methodChannel?.setMethodCallHandler(null)
        methodChannel = null
        eventChannel?.setStreamHandler(null)
        eventChannel = null
        eventSink = null
        pendingInstallResult?.let { pending ->
            pendingInstallResult = null
            postMain { pending.success("denied") }
        }
    }

    fun onActivityResult(requestCode: Int, resultCode: Int): Boolean {
        if (requestCode != VPN_PREPARE_REQUEST_CODE) return false
        val pending = pendingInstallResult ?: return true
        pendingInstallResult = null
        val granted = resultCode == Activity.RESULT_OK
        postMain {
            if (granted) {
                emitCurrentState(profileInstalled = true)
                pending.success("installed")
            } else {
                pending.success("denied")
            }
        }
        return true
    }

    // MARK: - EventChannel.StreamHandler

    override fun onListen(arguments: Any?, events: EventChannel.EventSink?) {
        eventSink = events
        controller.addListener(stateListener)
        emitCurrentState(profileInstalled = isProfileInstalled())
    }

    override fun onCancel(arguments: Any?) {
        controller.removeListener(stateListener)
        eventSink = null
    }

    // MARK: - MethodChannel.MethodCallHandler

    override fun onMethodCall(call: MethodCall, result: MethodChannel.Result) {
        when (call.method) {
            "getState" -> handleGetState(result)
            "installProfile" -> handleInstallProfile(result)
            "start" -> handleStart(call.arguments, result)
            "stop" -> handleStop(result)
            "updateNodes" -> handleUpdateNodes(call.arguments, result)
            "setExit" -> handleSetExit(call.arguments, result)
            "setRoutePolicy" -> handleSetRoutePolicy(call.arguments, result)
            "setRewriteHosts" -> handleSetRewriteHosts(call.arguments, result)
            else -> result.notImplemented()
        }
    }

    private fun handleGetState(result: MethodChannel.Result) {
        val installed = isProfileInstalled()
        controller.queryState(installed) { snapshot ->
            postMain { result.success(snapshot.toMap()) }
        }
    }

    private fun handleInstallProfile(result: MethodChannel.Result) {
        val prepareIntent = try {
            prepareVpn()
        } catch (e: Exception) {
            postMain { result.error("unavailable", e.message ?: "VPN service is unavailable.", null) }
            return
        }
        if (prepareIntent == null) {
            postMain { result.success("already_installed") }
            return
        }

        // Cancel any superseded permission prompt cleanly.
        pendingInstallResult?.let { prev ->
            pendingInstallResult = null
            postMain { prev.success("denied") }
        }
        pendingInstallResult = result

        try {
            launchPrepareIntent(prepareIntent, VPN_PREPARE_REQUEST_CODE)
        } catch (e: Exception) {
            pendingInstallResult = null
            postMain {
                result.error("install_failed", e.message ?: "Could not launch VPN permission dialog.", null)
            }
        }
    }

    private fun handleStart(arguments: Any?, result: MethodChannel.Result) {
        val params = TunnVpnStartParams.fromMap(arguments as? Map<*, *>)
        if (params == null) {
            postMain { result.error("bad_args", "Missing start arguments.", null) }
            return
        }
        if (!isProfileInstalled()) {
            postMain { result.error("not_installed", "VPN permission has not been granted.", null) }
            return
        }
        controller.start(params) { outcome ->
            postMain {
                outcome.fold(
                    onSuccess = { snapshot -> result.success(snapshot.toMap()) },
                    onFailure = { err ->
                        result.error("start_failed", err.message ?: "System VPN failed to start.", null)
                    },
                )
            }
        }
    }

    private fun handleStop(result: MethodChannel.Result) {
        controller.stop {
            postMain { result.success(null) }
        }
    }

    private fun handleUpdateNodes(arguments: Any?, result: MethodChannel.Result) {
        val args = arguments as? Map<*, *>
        val nodesJSON = TunnVpnStartParams.encodeNodesJson(args?.get("nodes"))
        controller.updateNodes(nodesJSON) { outcome ->
            postMain {
                outcome.fold(
                    onSuccess = { result.success(null) },
                    onFailure = { err ->
                        result.error(
                            "update_nodes_failed",
                            err.message ?: "Failed to update tunnel nodes.",
                            null,
                        )
                    },
                )
            }
        }
    }

    private fun handleSetExit(arguments: Any?, result: MethodChannel.Result) {
        val args = arguments as? Map<*, *>
        val node = (args?.get("node") as? String).orEmpty()
        controller.setExit(node, isProfileInstalled()) { outcome ->
            postMain {
                outcome.fold(
                    onSuccess = { snapshot -> result.success(snapshot.toMap()) },
                    onFailure = { err ->
                        result.error(
                            "set_exit_failed",
                            err.message ?: "Failed to switch exit node.",
                            null,
                        )
                    },
                )
            }
        }
    }

    private fun handleSetRoutePolicy(arguments: Any?, result: MethodChannel.Result) {
        val args = arguments as? Map<*, *>
        val policy = (args?.get("policy") as? String).orEmpty()
        controller.setRoutePolicy(policy) { outcome ->
            postMain {
                outcome.fold(
                    onSuccess = { result.success(null) },
                    onFailure = { err ->
                        result.error(
                            "set_route_policy_failed",
                            err.message ?: "Failed to update route policy.",
                            null,
                        )
                    },
                )
            }
        }
    }

    private fun handleSetRewriteHosts(arguments: Any?, result: MethodChannel.Result) {
        val args = arguments as? Map<*, *>
        val originsJSON = TunnVpnStartParams.encodeStringListJson(args?.get("origins"))
        controller.setRewriteHosts(originsJSON) { outcome ->
            postMain {
                outcome.fold(
                    onSuccess = { result.success(null) },
                    onFailure = { err ->
                        result.error(
                            "set_rewrite_hosts_failed",
                            err.message ?: "Failed to update rewrite hosts.",
                            null,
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
        postMain { eventSink?.success(snap.toMap()) }
    }
}
