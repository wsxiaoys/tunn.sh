package sh.tunn.app

import android.graphics.Bitmap
import android.graphics.Canvas
import android.os.Handler
import android.os.Looper
import android.webkit.CookieManager
import android.webkit.WebStorage
import android.webkit.WebView
import io.flutter.plugin.common.BinaryMessenger
import java.io.ByteArrayOutputStream
import java.util.concurrent.atomic.AtomicBoolean
import kotlin.coroutines.resume
import kotlinx.coroutines.CancellableContinuation
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withContext

internal interface TunnBrowserBridgeTarget {
    val currentWebView: WebView
    val isDisposed: Boolean
    val isLoadingPage: Boolean
    val currentProgress: Double

    fun requestLoadUrl(url: String)
    fun onHistoryNavigation()
    fun requestReload()
    fun stopRefreshing()
    fun applyPageZoom(zoom: Double)
    fun updateProxyConfig(proxy: BridgeBrowserProxyConfig, onComplete: (Throwable?) -> Unit)
}

/**
 * Implements the per-view Pigeon [TunnBrowserHostApi] commands and emits
 * outbound [TunnBrowserFlutterApi] events for a single [TunnBrowserPlatformView].
 */
internal class TunnBrowserHostBridge(
    private val messenger: BinaryMessenger,
    private val viewId: Int,
    private val mainHandler: Handler,
    private val target: TunnBrowserBridgeTarget,
    mainDispatcher: CoroutineDispatcher = Dispatchers.Main,
    private val removeAllCookies: ((Boolean) -> Unit) -> Unit = { callback ->
        CookieManager.getInstance().removeAllCookies(callback)
    },
    private val flushCookies: () -> Unit = {
        CookieManager.getInstance().flush()
    },
    private val deleteWebStorage: () -> Unit = {
        WebStorage.getInstance().deleteAllData()
    },
) : TunnBrowserHostApi {

    private val bridgeScope = CoroutineScope(SupervisorJob() + mainDispatcher)
    private val flutterApi = TunnBrowserFlutterApi(
        binaryMessenger = messenger,
        messageChannelSuffix = "$viewId",
    )

    private var activeFindQuery: String? = null
    private var lastMatchCount: Int = 0
    private var pendingFindCallback: ((Result<BridgeBrowserFindResult>) -> Unit)? = null
    private val pendingEvalContinuations = mutableSetOf<CancellableContinuation<String?>>()

    fun bind() {
        TunnBrowserHostApi.setUp(messenger, this, messageChannelSuffix = "$viewId")
    }

    fun shutdown() {
        resetFindState()
        completePendingEvals()
        bridgeScope.cancel()
        TunnBrowserHostApi.setUp(messenger, null, messageChannelSuffix = "$viewId")
    }

    fun resetFindState() {
        activeFindQuery = null
        lastMatchCount = 0
        completePendingFind()
    }

    fun resetInteractiveState() {
        resetFindState()
        completePendingEvals()
    }

    fun onFindResult(activeMatchOrdinal: Int, numberOfMatches: Int, isDoneCounting: Boolean) {
        if (!isDoneCounting) return
        lastMatchCount = numberOfMatches
        val active = TunnBrowserPolicies.activeFindMatch(activeMatchOrdinal, numberOfMatches)
        completePendingFind(active, numberOfMatches)
    }

    fun emitFavicon(iconDataUrl: String?) {
        if (target.isDisposed) return
        bridgeScope.launch {
            runCatching { flutterApi.onFavicon(iconDataUrl) }
        }
    }

    fun emitOpenNewTab(url: String) {
        if (target.isDisposed) return
        bridgeScope.launch {
            runCatching { flutterApi.onOpenNewTab(url) }
        }
    }

    fun emitLoadError(url: String, code: Long, message: String) {
        if (target.isDisposed) return
        val payload = BridgeBrowserLoadError(
            url = url,
            code = code,
            message = message,
        )
        bridgeScope.launch {
            runCatching { flutterApi.onLoadError(payload) }
        }
    }

    fun emitChromeCollapsed(collapsed: Boolean) {
        if (target.isDisposed) return
        bridgeScope.launch {
            runCatching { flutterApi.onChromeCollapsed(collapsed) }
        }
    }

    fun pushNavigationState() {
        if (target.isDisposed) return
        val wv = target.currentWebView
        val state = BridgeBrowserNavigationState(
            url = wv.url ?: "",
            title = wv.title ?: "",
            canGoBack = wv.canGoBack(),
            canGoForward = wv.canGoForward(),
            isLoading = target.isLoadingPage,
            progress = target.currentProgress,
        )
        bridgeScope.launch {
            runCatching { flutterApi.onNavigationState(state) }
        }
    }

    // MARK: - TunnBrowserHostApi

    override fun loadUrl(url: String) {
        if (target.isDisposed) return
        if (!TunnBrowserPolicies.isValidLoadUrl(url)) {
            throw BrowserBridgeError(
                code = "bad-url",
                message = "loadUrl needs a valid URL string.",
                details = null,
            )
        }
        target.requestLoadUrl(url)
    }

    override fun goBack() {
        if (target.isDisposed) return
        val wv = target.currentWebView
        if (wv.canGoBack()) {
            target.onHistoryNavigation()
            wv.goBack()
        }
    }

    override fun goForward() {
        if (target.isDisposed) return
        val wv = target.currentWebView
        if (wv.canGoForward()) {
            target.onHistoryNavigation()
            wv.goForward()
        }
    }

    override fun reload() {
        if (target.isDisposed) return
        target.requestReload()
    }

    override fun stopLoading() {
        if (target.isDisposed) return
        target.currentWebView.stopLoading()
        target.stopRefreshing()
    }

    override suspend fun findInPage(query: String, forward: Boolean): BridgeBrowserFindResult {
        if (target.isDisposed) {
            return BridgeBrowserFindResult(activeMatch = 0L, totalMatches = 0L)
        }
        val wv = target.currentWebView
        if (query.isEmpty()) {
            resetFindState()
            wv.clearMatches()
            return BridgeBrowserFindResult(activeMatch = 0L, totalMatches = 0L)
        }
        completePendingFind()
        return suspendCancellableCoroutine { continuation ->
            val callback: (Result<BridgeBrowserFindResult>) -> Unit = { res ->
                if (continuation.isActive) {
                    continuation.resumeWith(res)
                }
            }
            pendingFindCallback = callback
            continuation.invokeOnCancellation {
                if (pendingFindCallback === callback) {
                    pendingFindCallback = null
                }
            }
            if (query != activeFindQuery) {
                activeFindQuery = query
                lastMatchCount = 0
                wv.findAllAsync(query)
            } else if (lastMatchCount > 0) {
                wv.findNext(forward)
            } else {
                wv.findAllAsync(query)
            }
        }
    }

    override suspend fun clearFindInPage() {
        if (target.isDisposed) return
        resetFindState()
        target.currentWebView.clearMatches()
    }

    override fun setPageZoom(zoom: Double) {
        if (target.isDisposed) return
        target.applyPageZoom(zoom)
    }

    override suspend fun clearSiteData() {
        if (target.isDisposed) return
        suspendCancellableCoroutine { continuation ->
            val resumed = AtomicBoolean(false)
            removeAllCookies { _ ->
                if (resumed.compareAndSet(false, true) && continuation.isActive) {
                    continuation.resume(Unit)
                }
            }
        }
        flushCookies()
        deleteWebStorage()
        if (!target.isDisposed) {
            target.currentWebView.clearCache(true)
        }
    }

    override suspend fun updateProxy(proxy: BridgeBrowserProxyConfig) {
        if (target.isDisposed) return
        val validated = TunnBrowserPolicies.validateProxyConfig(proxy)
            ?: throw BrowserBridgeError(
                code = "bad-proxy",
                message = "updateProxy needs a valid host and port.",
                details = null,
            )
        suspendCancellableCoroutine { continuation ->
            val resumed = AtomicBoolean(false)
            val finish: (Throwable?) -> Unit = { error ->
                if (resumed.compareAndSet(false, true) && continuation.isActive) {
                    if (error == null) {
                        continuation.resume(Unit)
                    } else {
                        continuation.resumeWith(
                            Result.failure(
                                BrowserBridgeError(
                                    code = "bad-proxy",
                                    message = error.message ?: "Failed to apply WebView proxy",
                                    details = null,
                                ),
                            ),
                        )
                    }
                }
            }
            try {
                target.updateProxyConfig(validated, finish)
            } catch (t: Throwable) {
                finish(t)
            }
        }
    }

    override suspend fun evaluateJavaScript(script: String): String? {
        if (target.isDisposed) return null
        return suspendCancellableCoroutine { continuation ->
            synchronized(pendingEvalContinuations) {
                if (target.isDisposed) {
                    if (continuation.isActive) {
                        continuation.resume(null)
                    }
                    return@suspendCancellableCoroutine
                }
                pendingEvalContinuations.add(continuation)
            }
            continuation.invokeOnCancellation {
                synchronized(pendingEvalContinuations) {
                    pendingEvalContinuations.remove(continuation)
                }
            }
            val resumeOnce: (String?) -> Unit = { value ->
                synchronized(pendingEvalContinuations) {
                    pendingEvalContinuations.remove(continuation)
                }
                if (continuation.isActive) {
                    continuation.resume(value)
                }
            }
            val runEval = {
                if (target.isDisposed) {
                    resumeOnce(null)
                } else {
                    try {
                        target.currentWebView.evaluateJavascript(script) { raw ->
                            resumeOnce(TunnBrowserPolicies.decodeEvaluateJavascriptResult(raw))
                        }
                    } catch (_: Throwable) {
                        resumeOnce(null)
                    }
                }
            }
            if (Looper.myLooper() == Looper.getMainLooper()) {
                runEval()
            } else {
                mainHandler.post(runEval)
            }
        }
    }

    override suspend fun takeSnapshot(): ByteArray? {
        if (target.isDisposed) return null
        val wv = target.currentWebView
        val width = wv.width
        val height = wv.height
        if (width <= 0 || height <= 0) return null
        val captured = try {
            Bitmap.createBitmap(width, height, Bitmap.Config.ARGB_8888).also { bmp ->
                val canvas = Canvas(bmp)
                canvas.translate(-wv.scrollX.toFloat(), -wv.scrollY.toFloat())
                wv.draw(canvas)
            }
        } catch (_: Throwable) {
            return null
        }
        return try {
            withContext(Dispatchers.Default) {
                val out = ByteArrayOutputStream()
                if (captured.compress(Bitmap.CompressFormat.PNG, 100, out)) {
                    out.toByteArray()
                } else {
                    null
                }
            }
        } catch (_: Throwable) {
            null
        } finally {
            captured.recycle()
        }
    }

    private fun completePendingFind(active: Int = 0, total: Int = 0) {
        val pending = pendingFindCallback ?: return
        pendingFindCallback = null
        pending(
            Result.success(
                BridgeBrowserFindResult(
                    activeMatch = active.toLong(),
                    totalMatches = total.toLong(),
                ),
            ),
        )
    }

    private fun completePendingEvals() {
        val pending = synchronized(pendingEvalContinuations) {
            val copy = pendingEvalContinuations.toList()
            pendingEvalContinuations.clear()
            copy
        }
        for (continuation in pending) {
            if (continuation.isActive) {
                continuation.resume(null)
            }
        }
    }
}
