package sh.tunn.app

import android.content.Context
import android.content.MutableContextWrapper
import android.util.Log
import android.view.ViewGroup
import android.webkit.RenderProcessGoneDetail
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import io.flutter.plugin.common.BinaryMessenger
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch

/**
 * One greppable line per pool transition so the pool's contract is observable
 * from logcat (`adb logcat -s TunnPool`). Transition narration only — the
 * tabId, the transition and the URL — no page content and no credentials.
 */
internal const val POOL_LOG_TAG = "TunnPool"

internal fun poolLog(message: String) = Log.i(POOL_LOG_TAG, message)

/**
 * What the pool needs from whoever currently owns a pooled web view: the ability
 * to be detached from it when a replacement view adopts the same tabId.
 */
internal interface PooledViewOwner {
    fun detachForHandoff()
}

/** One pooled browser [WebView], keyed by the tab's stable `tabId`. */
internal class PooledEntry(
    val tabId: String,
    var webView: WebView,
    var lastUrl: String? = null,
    var hasLoadedOnce: Boolean = false,
    var lastLoadFailed: Boolean = false,
    var dead: Boolean = false,
    var released: Boolean = false,
    var owner: PooledViewOwner? = null,
)

/** What the pool hands a newly created platform view: a reused or fresh view. */
internal class PooledAcquire(
    val entry: PooledEntry,
    val reused: Boolean,
    val loadUrl: String?,
)

/**
 * Process-wide keep-alive pool of parked [WebView] instances for browser
 * tabs, keyed by the stable `tabId` forwarded in `creationParams["tabId"]`.
 *
 * The pool enforces no cap and keeps no LRU order of its own: Dart owns the
 * 15-view cap and eviction policy and calls [releaseView] / [releaseAllViews]
 * over the default (unsuffixed) [TunnBrowserViewPoolHostApi] channel to
 * execute destroys.
 */
internal object TunnBrowserViewPool : TunnBrowserViewPoolHostApi {
    private val entries = LinkedHashMap<String, PooledEntry>()
    internal var flutterApi: TunnBrowserViewPoolFlutterApi? = null
    internal var mainDispatcher: CoroutineDispatcher = Dispatchers.Main
    // Lazily allocated on first dead-view notification and cancelled+cleared in detach()
    // so plain JVM unit tests never touch Dispatchers.Main and subsequent attach() cycles work.
    private var poolScope: CoroutineScope? = null

    fun attach(messenger: BinaryMessenger) {
        flutterApi = TunnBrowserViewPoolFlutterApi(binaryMessenger = messenger)
    }

    fun detach() {
        flutterApi = null
        poolScope?.cancel()
        poolScope = null
        releaseAllEntries(reason = "detach")
    }

    /**
     * Hands [owner] the web view for [tabId]: the parked one when a live entry
     * exists (zero-reload re-attach), a freshly created one when the parked
     * entry's renderer died, or a brand-new entry when [tabId] is unknown.
     */
    fun acquire(
        tabId: String,
        context: Context,
        owner: PooledViewOwner,
        initialUrl: String?,
        createWebView: () -> WebView,
    ): PooledAcquire {
        val existing = entries[tabId]
        if (existing != null) {
            val previousOwner = existing.owner
            if (previousOwner != null && previousOwner !== owner) {
                previousOwner.detachForHandoff()
            }
            if (existing.dead || existing.lastLoadFailed) {
                val reason = if (existing.dead) "parked-renderer-dead" else "last-load-failed"
                teardownWebView(existing.webView)
                val fresh = createWebView()
                existing.webView = fresh
                existing.dead = false
                existing.hasLoadedOnce = false
                existing.lastLoadFailed = false
                existing.released = false
                existing.owner = owner
                val targetUrl = initialUrl?.takeIf { it.isNotEmpty() }
                    ?: existing.lastUrl?.takeIf { it.isNotEmpty() }
                if (!targetUrl.isNullOrEmpty()) {
                    existing.lastUrl = targetUrl
                }
                poolLog("recreate tabId=$tabId reason=$reason")
                return PooledAcquire(entry = existing, reused = false, loadUrl = targetUrl)
            }
            val targetUrl = initialUrl?.takeIf { it.isNotEmpty() }
                ?: existing.lastUrl?.takeIf { it.isNotEmpty() }
            // Guard against the async ProxyController.setProxyOverride window:
            // if the previous view was parked or handed off before applyProxy()
            // issued the initial load (or before a page committed), never hand
            // back a blank WebView as-is.
            when (
                pooledReuseDecision(
                    hasLoadedOnce = existing.hasLoadedOnce,
                    hasCommittedUrl = existing.webView.url?.isNotEmpty() == true,
                    targetUrl = targetUrl,
                )
            ) {
                PooledReuse.REUSE_AS_IS -> {
                    (existing.webView.parent as? ViewGroup)?.removeView(existing.webView)
                    (existing.webView.context as? MutableContextWrapper)?.baseContext = context
                    existing.owner = owner
                    poolLog("reuseAsIs tabId=$tabId (zero reload)")
                    return PooledAcquire(entry = existing, reused = true, loadUrl = null)
                }
                PooledReuse.REUSE_AND_LOAD -> {
                    (existing.webView.parent as? ViewGroup)?.removeView(existing.webView)
                    (existing.webView.context as? MutableContextWrapper)?.baseContext = context
                    existing.owner = owner
                    existing.hasLoadedOnce = false
                    existing.lastUrl = targetUrl
                    poolLog("reuseAndLoad tabId=$tabId url=$targetUrl")
                    return PooledAcquire(entry = existing, reused = false, loadUrl = targetUrl)
                }
                PooledReuse.RECREATE -> {
                    teardownWebView(existing.webView)
                    val fresh = createWebView()
                    existing.webView = fresh
                    existing.dead = false
                    existing.released = false
                    existing.hasLoadedOnce = false
                    existing.lastLoadFailed = false
                    existing.owner = owner
                    poolLog("recreate tabId=$tabId reason=no-committed-page")
                    return PooledAcquire(entry = existing, reused = false, loadUrl = null)
                }
            }
        }

        val fresh = createWebView()
        val entry = PooledEntry(
            tabId = tabId,
            webView = fresh,
            lastUrl = initialUrl,
            owner = owner,
        )
        entries[tabId] = entry
        poolLog("acquire tabId=$tabId fresh=true loadUrl=$initialUrl")
        return PooledAcquire(entry = entry, reused = false, loadUrl = initialUrl)
    }

    fun park(entry: PooledEntry, owner: PooledViewOwner) {
        (entry.webView.parent as? ViewGroup)?.removeView(entry.webView)
        (entry.webView.context as? MutableContextWrapper)?.let { wrapper ->
            wrapper.applicationContext?.let { appContext ->
                wrapper.baseContext = appContext
            }
        }
        val currentUrl = entry.webView.url?.takeIf { it.isNotEmpty() }
        if (currentUrl != null) {
            entry.lastUrl = currentUrl
        }
        if (entry.owner === owner) {
            entry.owner = null
        }
        clearListeners(entry.webView)
        entry.webView.webViewClient = parkedLivenessClient(entry)
        poolLog("park tabId=${entry.tabId} lastUrl=${entry.lastUrl}")
    }

    fun clearListeners(webView: WebView) {
        webView.webChromeClient = null
        webView.setOnLongClickListener(null)
        webView.setFindListener(null)
        webView.setOnScrollChangeListener(null)
        webView.setOnTouchListener(null)
    }

    fun teardownWebView(webView: WebView) {
        clearListeners(webView)
        webView.webViewClient = WebViewClient()
        (webView.parent as? ViewGroup)?.removeView(webView)
        runCatching { webView.stopLoading() }
        runCatching { webView.destroy() }
    }

    /**
     * Enforces [TunnBrowserPolicies.schemeDecision] for navigations initiated by a
     * parked (hidden) [WebView]. Unlike a visible view, [BrowserSchemeDecision.OPEN_EXTERNALLY]
     * schemes (`mailto:`, `tel:`, `sms:`) and [BrowserSchemeDecision.BLOCK] schemes are
     * cancelled silently so a hidden background tab cannot hijack the foreground or
     * navigate to disallowed schemes (mirroring iOS `TunnBrowserViewPool.parkedNavigationPolicy`).
     */
    internal fun parkedNavigationShouldCancel(scheme: String?): Boolean =
        when (TunnBrowserPolicies.schemeDecision(scheme)) {
            BrowserSchemeDecision.ALLOW_IN_WEBVIEW -> false
            BrowserSchemeDecision.OPEN_EXTERNALLY,
            BrowserSchemeDecision.BLOCK,
            -> true
        }

    private fun parkedLivenessClient(entry: PooledEntry): WebViewClient = object : WebViewClient() {
        override fun shouldOverrideUrlLoading(
            view: WebView?,
            request: WebResourceRequest?,
        ): Boolean = parkedNavigationShouldCancel(request?.url?.scheme)

        override fun onRenderProcessGone(
            view: WebView?,
            detail: RenderProcessGoneDetail?
        ): Boolean {
            if (view === entry.webView &&
                !entry.released &&
                entry.owner == null &&
                entries[entry.tabId] === entry
            ) {
                if (!entry.dead) {
                    entry.dead = true
                    poolLog("dead tabId=${entry.tabId} parkedRendererGone=true")
                    val api = flutterApi
                    if (api != null) {
                        val scope = poolScope
                            ?: CoroutineScope(SupervisorJob() + mainDispatcher).also { poolScope = it }
                        scope.launch {
                            runCatching { api.onViewDead(entry.tabId) }
                        }
                    }
                    return@onRenderProcessGone true
                }
                poolLog("dead tabId=${entry.tabId} alreadyFlagged=true")
            }
            return true
        }
    }

    override suspend fun releaseView(tabId: String) {
        val entry = entries.remove(tabId) ?: return
        entry.released = true
        poolLog("release tabId=$tabId ownerless=${entry.owner == null}")
        if (entry.owner == null) {
            teardownWebView(entry.webView)
        }
    }

    /** Drops [entry] from the pool if it is still the entry registered for its tab. */
    fun forget(entry: PooledEntry) {
        if (entries[entry.tabId] === entry) {
            entries.remove(entry.tabId)
        }
    }

    override suspend fun releaseAllViews() {
        releaseAllEntries(reason = "releaseAll")
    }

    private fun releaseAllEntries(reason: String) {
        val snapshot = entries.values.toList()
        entries.clear()
        poolLog("$reason count=${snapshot.size}")
        for (entry in snapshot) {
            entry.released = true
            if (entry.owner == null) {
                teardownWebView(entry.webView)
            }
        }
    }
}
