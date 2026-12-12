package sh.tunn.probe.probe_app

import android.annotation.SuppressLint
import android.content.Context
import android.content.ContextWrapper
import android.content.MutableContextWrapper
import android.os.Handler
import android.os.Looper
import android.util.Log
import android.view.View
import android.view.ViewGroup
import android.webkit.RenderProcessGoneDetail
import android.webkit.WebSettings
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.FrameLayout
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.MethodChannel
import io.flutter.plugin.common.StandardMessageCodec
import io.flutter.plugin.platform.PlatformView
import io.flutter.plugin.platform.PlatformViewFactory
import java.io.File
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import java.util.TimeZone

object ProbeBrowserWebView {
    const val VIEW_TYPE = "sh.tunn.probe/browser_webview"
    const val CHANNEL_NAME = "sh.tunn.probe/webview_pool"
    private const val TAG = "WebViewPoolProbe"

    private var appContext: Context? = null
    private var logFile: File? = null
    private val mainHandler = Handler(Looper.getMainLooper())

    var launchProbe: String = "AD"
    var launchServer: String = "http://10.0.2.2:8765"
    var launchIdleSec: Int = 65
    var launchCap: Int = 15

    fun register(flutterEngine: FlutterEngine, context: Context) {
        appContext = context.applicationContext
        val dir = context.getExternalFilesDir(null)
        logFile = if (dir != null) File(dir, "probe_results.log") else null

        flutterEngine.platformViewsController.registry.registerViewFactory(
            VIEW_TYPE,
            ProbeBrowserViewFactory()
        )

        MethodChannel(
            flutterEngine.dartExecutor.binaryMessenger,
            CHANNEL_NAME
        ).setMethodCallHandler { call, result ->
            when (call.method) {
                "getLaunchConfig" -> {
                    result.success(
                        mapOf(
                            "probe" to launchProbe,
                            "server" to launchServer,
                            "idleSec" to launchIdleSec,
                            "cap" to launchCap,
                            "externalFilesDir" to (context.getExternalFilesDir(null)?.absolutePath ?: ""),
                        )
                    )
                }
                "resetPool" -> {
                    val cap = call.argument<Int>("cap") ?: 15
                    val truncate = call.argument<Boolean>("truncateLog") ?: true
                    WebViewPool.reset(cap)
                    if (truncate) {
                        resetLogFile()
                    }
                    result.success(true)
                }
                "logEvent" -> {
                    val line = call.argument<String>("line") ?: ""
                    logEvent(line)
                    result.success(true)
                }
                "getEntryState" -> {
                    val poolKey = call.argument<String>("poolKey") ?: ""
                    result.success(WebViewPool.getEntryState(poolKey))
                }
                "evalToken" -> {
                    val poolKey = call.argument<String>("poolKey") ?: ""
                    val timeoutMs = (call.argument<Number>("timeoutMs")?.toLong()) ?: 5000L
                    WebViewPool.evalToken(poolKey, timeoutMs) { response ->
                        result.success(response)
                    }
                }
                "reloadEntry" -> {
                    val poolKey = call.argument<String>("poolKey") ?: ""
                    val ok = WebViewPool.reloadEntry(poolKey, context)
                    result.success(ok)
                }
                "getPoolSummary" -> {
                    result.success(WebViewPool.summary())
                }
                "readVmRssKb" -> {
                    val label = call.argument<String>("label") ?: ""
                    val stats = readProcStatus()
                    if (label.isNotEmpty()) {
                        logEvent(
                            "rss label=$label vmRssKb=${stats["vmRssKb"]} rssAnonKb=${stats["rssAnonKb"]} " +
                                "rssFileKb=${stats["rssFileKb"]} vmSizeKb=${stats["vmSizeKb"]} " +
                                "poolEntries=${WebViewPool.entryCount()} hiddenCount=${WebViewPool.hiddenCount()}"
                        )
                    }
                    result.success(stats)
                }
                "checkTriggerFile" -> {
                    val name = call.argument<String>("name") ?: ""
                    val dirPath = context.getExternalFilesDir(null)
                    val exists = dirPath != null && File(dirPath, name).exists()
                    result.success(exists)
                }
                "clearTriggerFile" -> {
                    val name = call.argument<String>("name") ?: ""
                    val dirPath = context.getExternalFilesDir(null)
                    if (dirPath != null) {
                        runCatching { File(dirPath, name).delete() }
                    }
                    result.success(true)
                }
                else -> result.notImplemented()
            }
        }
    }

    @Synchronized
    fun resetLogFile() {
        val f = logFile ?: return
        runCatching {
            f.parentFile?.mkdirs()
            f.writeText("")
        }
    }

    @Synchronized
    fun logEvent(line: String) {
        val fmt = SimpleDateFormat("yyyy-MM-dd'T'HH:mm:ss.SSS'Z'", Locale.US).apply {
            timeZone = TimeZone.getTimeZone("UTC")
        }
        val stamped = "[${fmt.format(Date())}] $line"
        Log.i(TAG, stamped)
        val f = logFile ?: return
        runCatching {
            f.parentFile?.mkdirs()
            f.appendText(stamped + "\n")
        }
    }

    fun describeContextChain(context: Context): String {
        val chain = mutableListOf<String>()
        var current: Context? = context
        var depth = 0
        while (current != null && depth < 8) {
            chain.add(current.javaClass.name)
            current = if (current is ContextWrapper) current.baseContext else null
            depth++
        }
        return chain.joinToString(" -> ")
    }

    fun describeParentChain(view: View): String {
        val chain = mutableListOf<String>()
        var parent = view.parent
        var depth = 0
        while (parent != null && depth < 12) {
            chain.add(parent.javaClass.name)
            parent = parent.parent
            depth++
        }
        return chain.joinToString(" -> ")
    }

    private fun readProcStatus(): Map<String, Any> {
        var vmRssKb = -1L
        var rssAnonKb = -1L
        var rssFileKb = -1L
        var vmSizeKb = -1L
        runCatching {
            File("/proc/self/status").forEachLine { line ->
                when {
                    line.startsWith("VmRSS:") -> vmRssKb = parseKb(line)
                    line.startsWith("RssAnon:") -> rssAnonKb = parseKb(line)
                    line.startsWith("RssFile:") -> rssFileKb = parseKb(line)
                    line.startsWith("VmSize:") -> vmSizeKb = parseKb(line)
                }
            }
        }
        return mapOf(
            "vmRssKb" to vmRssKb,
            "rssAnonKb" to rssAnonKb,
            "rssFileKb" to rssFileKb,
            "vmSizeKb" to vmSizeKb,
        )
    }

    private fun parseKb(line: String): Long {
        val parts = line.trim().split(Regex("\\s+"))
        return parts.getOrNull(1)?.toLongOrNull() ?: -1L
    }

    fun postDelayed(delayMs: Long, runnable: Runnable) {
        mainHandler.postDelayed(runnable, delayMs)
    }

    fun removeCallbacks(runnable: Runnable) {
        mainHandler.removeCallbacks(runnable)
    }
}

private class PooledEntry(
    val poolKey: String,
    var webView: WebView,
    val initialUrl: String,
    var lastLoadedUrl: String? = null,
    var pageFinishedCount: Int = 0,
    var pageFinishedSignal: Boolean = false,
    var renderProcessGone: Boolean = false,
    var renderProcessGoneWhileDetached: Boolean = false,
    var renderProcessDidCrash: Boolean? = null,
    var renderProcessPriority: Int? = null,
    var attachedViewId: Int? = null,
    var activeContainer: FrameLayout? = null,
    var destroyed: Boolean = false,
)

private object WebViewPool {
    private var maxHiddenCap: Int = 15
    private val entries = LinkedHashMap<String, PooledEntry>()
    private val hiddenOrder = ArrayDeque<String>()
    private val destroyedKeys = mutableListOf<String>()

    fun entryCount(): Int = entries.size
    fun hiddenCount(): Int = hiddenOrder.size

    fun reset(cap: Int) {
        for (entry in entries.values) {
            entry.destroyed = true
            (entry.webView.parent as? ViewGroup)?.removeView(entry.webView)
            runCatching { entry.webView.stopLoading() }
            runCatching { entry.webView.destroy() }
        }
        entries.clear()
        hiddenOrder.clear()
        destroyedKeys.clear()
        maxHiddenCap = cap
    }

    @SuppressLint("SetJavaScriptEnabled")
    private fun createConfiguredWebView(context: Context, entryProvider: () -> PooledEntry): WebView {
        val wrapped = MutableContextWrapper(context)
        return WebView(wrapped).apply {
            settings.javaScriptEnabled = true
            settings.domStorageEnabled = true
            settings.cacheMode = WebSettings.LOAD_NO_CACHE
            webViewClient = object : WebViewClient() {
                override fun onPageFinished(view: WebView?, url: String?) {
                    val entry = entryProvider()
                    if (view !== entry.webView || entry.destroyed) return
                    entry.pageFinishedCount += 1
                    entry.pageFinishedSignal = true
                    entry.lastLoadedUrl = url
                    ProbeBrowserWebView.logEvent(
                        "page_finished poolKey=${entry.poolKey} attachedViewId=${entry.attachedViewId} " +
                            "count=${entry.pageFinishedCount} url=$url"
                    )
                }

                override fun onRenderProcessGone(
                    view: WebView?,
                    detail: RenderProcessGoneDetail?
                ): Boolean {
                    val entry = entryProvider()
                    if (view !== entry.webView) return false
                    entry.renderProcessGone = true
                    entry.renderProcessGoneWhileDetached = (entry.attachedViewId == null)
                    entry.renderProcessDidCrash = detail?.didCrash()
                    entry.renderProcessPriority = detail?.rendererPriorityAtExit()
                    ProbeBrowserWebView.logEvent(
                        "render_process_gone poolKey=${entry.poolKey} attachedViewId=${entry.attachedViewId} " +
                            "whileDetached=${entry.renderProcessGoneWhileDetached} " +
                            "didCrash=${entry.renderProcessDidCrash} priority=${entry.renderProcessPriority}"
                    )
                    // Return true so Android does not kill the host app process,
                    // mirroring TunnBrowserWebView.kt. Leave recovery to explicit on-demand reload
                    // so Probe B can observe the liveness signal before reloading.
                    return true
                }
            }
        }
    }

    fun acquire(
        context: Context,
        viewId: Int,
        poolKey: String,
        initialUrl: String,
        container: FrameLayout,
    ): PooledEntry {
        val existing = entries[poolKey]
        val reused = existing != null && !existing.destroyed
        ProbeBrowserWebView.logEvent(
            "create viewId=$viewId poolKey=$poolKey reused=$reused " +
                "contextClass=${context.javaClass.name} " +
                "isMutableContextWrapper=${context is MutableContextWrapper} " +
                "contextChain=${ProbeBrowserWebView.describeContextChain(context)}"
        )

        if (reused && existing != null) {
            hiddenOrder.remove(poolKey)
            (existing.webView.parent as? ViewGroup)?.removeView(existing.webView)
            (existing.webView.context as? MutableContextWrapper)?.baseContext = context
            existing.attachedViewId = viewId
            existing.activeContainer = container
            container.addView(
                existing.webView,
                ViewGroup.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT,
                    ViewGroup.LayoutParams.MATCH_PARENT,
                )
            )
            return existing
        }

        lateinit var entry: PooledEntry
        val webView = createConfiguredWebView(context) { entry }
        entry = PooledEntry(
            poolKey = poolKey,
            webView = webView,
            initialUrl = initialUrl,
            attachedViewId = viewId,
            activeContainer = container,
        )
        entries[poolKey] = entry
        container.addView(
            webView,
            ViewGroup.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT,
                ViewGroup.LayoutParams.MATCH_PARENT,
            )
        )
        if (initialUrl.isNotEmpty()) {
            webView.loadUrl(initialUrl)
        }
        return entry
    }

    fun releaseOnDispose(viewId: Int, entry: PooledEntry, container: FrameLayout) {
        ProbeBrowserWebView.logEvent(
            "dispose viewId=$viewId poolKey=${entry.poolKey} " +
                "renderProcessGone=${entry.renderProcessGone}"
        )
        container.removeView(entry.webView)
        if (entry.attachedViewId == viewId) {
            entry.attachedViewId = null
            entry.activeContainer = null
        }
        if (!entry.destroyed && entries[entry.poolKey] === entry) {
            hiddenOrder.remove(entry.poolKey)
            hiddenOrder.addLast(entry.poolKey)
            while (hiddenOrder.size > maxHiddenCap) {
                val evictKey = hiddenOrder.removeFirst()
                val evicted = entries.remove(evictKey)
                if (evicted != null) {
                    evicted.destroyed = true
                    (evicted.webView.parent as? ViewGroup)?.removeView(evicted.webView)
                    runCatching { evicted.webView.stopLoading() }
                    runCatching { evicted.webView.destroy() }
                    destroyedKeys.add(evictKey)
                    ProbeBrowserWebView.logEvent(
                        "evict poolKey=$evictKey reason=cap cap=$maxHiddenCap " +
                            "remainingHidden=${hiddenOrder.size} totalEntries=${entries.size}"
                    )
                }
            }
        }
    }

    fun evalToken(poolKey: String, timeoutMs: Long, callback: (Map<String, Any?>) -> Unit) {
        val entry = entries[poolKey]
        if (entry == null || entry.destroyed) {
            callback(mapOf("status" to "missing", "value" to null))
            return
        }
        var completed = false
        val timeoutRunnable = Runnable {
            if (!completed) {
                completed = true
                ProbeBrowserWebView.logEvent("token poolKey=$poolKey status=timeout timeoutMs=$timeoutMs")
                callback(mapOf("status" to "timeout", "value" to null))
            }
        }
        ProbeBrowserWebView.postDelayed(timeoutMs, timeoutRunnable)
        try {
            entry.webView.evaluateJavascript("window.__PROBE_TOKEN__") { raw ->
                if (!completed) {
                    completed = true
                    ProbeBrowserWebView.removeCallbacks(timeoutRunnable)
                    val unquoted = unquoteJsString(raw)
                    ProbeBrowserWebView.logEvent(
                        "token poolKey=$poolKey status=ok raw=$raw value=$unquoted"
                    )
                    callback(mapOf("status" to "ok", "raw" to raw, "value" to unquoted))
                }
            }
        } catch (t: Throwable) {
            if (!completed) {
                completed = true
                ProbeBrowserWebView.removeCallbacks(timeoutRunnable)
                ProbeBrowserWebView.logEvent("token poolKey=$poolKey status=error error=${t.message}")
                callback(mapOf("status" to "error", "error" to (t.message ?: t.toString()), "value" to null))
            }
        }
    }

    private fun unquoteJsString(raw: String?): String? {
        if (raw == null || raw == "null" || raw == "undefined") return null
        if (raw.length >= 2 && raw.startsWith("\"") && raw.endsWith("\"")) {
            return raw.substring(1, raw.length - 1)
        }
        return raw
    }

    fun reloadEntry(poolKey: String, fallbackContext: Context): Boolean {
        val entry = entries[poolKey] ?: return false
        if (entry.destroyed) return false
        val targetUrl = entry.lastLoadedUrl ?: entry.initialUrl
        val container = entry.activeContainer
        if (entry.renderProcessGone) {
            val crashed = entry.webView
            (crashed.parent as? ViewGroup)?.removeView(crashed)
            runCatching { crashed.destroy() }
            val ctx = container?.context ?: fallbackContext
            val fresh = createConfiguredWebView(ctx) { entry }
            entry.webView = fresh
            entry.renderProcessGone = false
            entry.renderProcessGoneWhileDetached = false
            entry.renderProcessDidCrash = null
            entry.renderProcessPriority = null
            entry.pageFinishedSignal = false
            if (container != null) {
                container.addView(
                    fresh,
                    ViewGroup.LayoutParams(
                        ViewGroup.LayoutParams.MATCH_PARENT,
                        ViewGroup.LayoutParams.MATCH_PARENT,
                    )
                )
            }
            ProbeBrowserWebView.logEvent(
                "reload poolKey=$poolKey mode=recreate_after_death url=$targetUrl"
            )
            fresh.loadUrl(targetUrl)
            return true
        }
        entry.pageFinishedSignal = false
        ProbeBrowserWebView.logEvent("reload poolKey=$poolKey mode=webview_reload url=$targetUrl")
        entry.webView.reload()
        return true
    }

    fun getEntryState(poolKey: String): Map<String, Any?> {
        val entry = entries[poolKey]
        if (entry == null) {
            return mapOf(
                "exists" to false,
                "destroyed" to destroyedKeys.contains(poolKey),
            )
        }
        return mapOf(
            "exists" to true,
            "destroyed" to entry.destroyed,
            "attachedViewId" to entry.attachedViewId,
            "pageFinishedCount" to entry.pageFinishedCount,
            "pageFinishedSignal" to entry.pageFinishedSignal,
            "renderProcessGone" to entry.renderProcessGone,
            "renderProcessGoneWhileDetached" to entry.renderProcessGoneWhileDetached,
            "renderProcessDidCrash" to entry.renderProcessDidCrash,
            "renderProcessPriority" to entry.renderProcessPriority,
            "url" to (entry.lastLoadedUrl ?: entry.initialUrl),
        )
    }

    fun summary(): Map<String, Any> {
        return mapOf(
            "maxHiddenCap" to maxHiddenCap,
            "aliveKeys" to entries.keys.toList(),
            "hiddenKeys" to hiddenOrder.toList(),
            "destroyedKeys" to destroyedKeys.toList(),
        )
    }
}

private class ProbeBrowserViewFactory : PlatformViewFactory(StandardMessageCodec.INSTANCE) {
    override fun create(context: Context, viewId: Int, args: Any?): PlatformView {
        @Suppress("UNCHECKED_CAST")
        val params = args as? Map<String, Any?> ?: emptyMap()
        return ProbeBrowserPlatformView(context, viewId, params)
    }
}

private class ProbeBrowserPlatformView(
    context: Context,
    private val viewId: Int,
    params: Map<String, Any?>,
) : PlatformView {

    private val poolKey: String = (params["poolKey"] as? String) ?: "view_$viewId"
    private val initialUrl: String = (params["initialUrl"] as? String).orEmpty()

    private val container: FrameLayout = FrameLayout(context).apply {
        addOnAttachStateChangeListener(object : View.OnAttachStateChangeListener {
            override fun onViewAttachedToWindow(v: View) {
                ProbeBrowserWebView.logEvent(
                    "attach viewId=$viewId poolKey=$poolKey " +
                        "containerClass=${v.javaClass.name} " +
                        "parentChain=${ProbeBrowserWebView.describeParentChain(v)}"
                )
            }

            override fun onViewDetachedFromWindow(v: View) {
                ProbeBrowserWebView.logEvent("detach_window viewId=$viewId poolKey=$poolKey")
            }
        })
    }

    private val entry: PooledEntry = WebViewPool.acquire(
        context = context,
        viewId = viewId,
        poolKey = poolKey,
        initialUrl = initialUrl,
        container = container,
    )

    override fun getView(): View = container

    override fun dispose() {
        WebViewPool.releaseOnDispose(viewId, entry, container)
    }
}
