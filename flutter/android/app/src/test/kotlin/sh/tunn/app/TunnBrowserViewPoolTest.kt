package sh.tunn.app

import android.content.Context
import android.content.Intent
import android.content.MutableContextWrapper
import android.net.Uri
import android.webkit.RenderProcessGoneDetail
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import io.flutter.plugin.common.BinaryMessenger
import java.nio.ByteBuffer
import kotlin.coroutines.CoroutineContext
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNotSame
import org.junit.Assert.assertNull
import org.junit.Assert.assertSame
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.ArgumentCaptor
import org.mockito.ArgumentMatchers.any
import org.mockito.ArgumentMatchers.anyString
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.verify
import org.mockito.Mockito.`when` as whenever

class TunnBrowserViewPoolTest {

    @After
    fun tearDown() {
        TunnBrowserViewPool.detach()
        TunnBrowserViewPool.mainDispatcher = Dispatchers.Main
    }

    private class FakeOwner : PooledViewOwner {
        var handoffCount = 0
        override fun detachForHandoff() {
            handoffCount++
        }
    }

    private fun fakeWebView(url: String?): WebView {
        val wv = mock(WebView::class.java)
        whenever(wv.url).thenReturn(url)
        return wv
    }

    @Test
    fun acquireParksAndReacquiresTheSameWebViewWithoutReloading() {
        val tabId = "tab-reuse-without-reload"
        val wv = fakeWebView("http://localhost:3000/app")
        val context = mock(Context::class.java)
        val owner1 = FakeOwner()

        val first = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = owner1,
            initialUrl = "http://localhost:3000/app",
            createWebView = { wv },
        )
        assertFalse(first.reused)
        assertSame(wv, first.entry.webView)

        first.entry.hasLoadedOnce = true
        TunnBrowserViewPool.park(first.entry, owner1)

        val owner2 = FakeOwner()
        val second = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = owner2,
            initialUrl = null,
            createWebView = { throw AssertionError("createWebView must not be called on reuse") },
        )
        assertSame(wv, second.entry.webView)
        assertTrue(second.reused)
        assertNull(second.loadUrl)
        verify(wv, never()).loadUrl(anyString())
        verify(wv, never()).reload()
    }

    @Test
    fun acquireWithANewOwnerDetachesThePreviousOwner() {
        val tabId = "tab-handoff-detaches-previous-owner"
        val wv = fakeWebView("http://localhost:3000/handoff")
        val context = mock(Context::class.java)
        val ownerA = FakeOwner()
        val ownerB = FakeOwner()

        val first = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = ownerA,
            initialUrl = "http://localhost:3000/handoff",
            createWebView = { wv },
        )
        first.entry.hasLoadedOnce = true

        val second = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = ownerB,
            initialUrl = null,
            createWebView = { throw AssertionError("createWebView must not be called on handoff") },
        )
        assertEquals(1, ownerA.handoffCount)
        assertEquals(0, ownerB.handoffCount)
        assertSame(wv, second.entry.webView)
        assertTrue(second.reused)
        assertSame(ownerB, second.entry.owner)
    }

    @Test
    fun parkedRendererGoneMarksTheEntryDeadAndDoesNotReload() {
        val tabId = "tab-parked-renderer-gone"
        val wv1 = fakeWebView("http://localhost:3000/live")
        val wv2 = fakeWebView(null)
        val context = mock(Context::class.java)
        val owner1 = FakeOwner()

        val first = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = owner1,
            initialUrl = "http://localhost:3000/live",
            createWebView = { wv1 },
        )
        first.entry.hasLoadedOnce = true
        TunnBrowserViewPool.park(first.entry, owner1)

        val clientCaptor = ArgumentCaptor.forClass(WebViewClient::class.java)
        verify(wv1).setWebViewClient(clientCaptor.capture())

        val handled = clientCaptor.value.onRenderProcessGone(
            wv1,
            mock(RenderProcessGoneDetail::class.java),
        )
        assertTrue(handled)
        assertTrue(first.entry.dead)
        verify(wv1, never()).loadUrl(anyString())
        verify(wv1, never()).reload()

        val owner2 = FakeOwner()
        val second = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = owner2,
            initialUrl = null,
            createWebView = { wv2 },
        )
        assertFalse(second.reused)
        assertNotSame(wv1, second.entry.webView)
        assertSame(wv2, second.entry.webView)
        assertFalse(second.entry.dead)
        assertEquals("http://localhost:3000/live", second.loadUrl)
    }

    @Test
    fun forgetDropsTheEntrySoTheNextAcquireCreatesAFreshOne() {
        val tabId = "tab-forget-drops-entry"
        val wv1 = fakeWebView("http://localhost:3000/one")
        val wv2 = fakeWebView(null)
        val context = mock(Context::class.java)
        val owner1 = FakeOwner()

        val first = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = owner1,
            initialUrl = "http://localhost:3000/one",
            createWebView = { wv1 },
        )
        TunnBrowserViewPool.forget(first.entry)

        val owner2 = FakeOwner()
        val second = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = owner2,
            initialUrl = "http://localhost:3000/two",
            createWebView = { wv2 },
        )
        assertNotSame(first.entry, second.entry)
        assertSame(wv2, second.entry.webView)
        assertFalse(second.reused)
    }

    @Test
    fun clearListenersReleasesEveryListener() {
        val wv = mock(WebView::class.java)
        TunnBrowserViewPool.clearListeners(wv)

        verify(wv).setWebChromeClient(null)
        verify(wv).setOnLongClickListener(null)
        verify(wv).setFindListener(null)
        verify(wv).setOnScrollChangeListener(null)
    }

    @Test
    fun teardownWebViewReleasesListenersStopsAndDestroys() {
        val wv = mock(WebView::class.java)
        TunnBrowserViewPool.teardownWebView(wv)

        verify(wv).setWebChromeClient(null)
        verify(wv).setOnLongClickListener(null)
        verify(wv).setFindListener(null)
        verify(wv).setOnScrollChangeListener(null)
        verify(wv).stopLoading()
        verify(wv).destroy()
    }

    @Test
    fun parkResetsMutableContextWrapperBaseContextToApplicationContext() {
        val tabId = "tab-park-resets-context"
        val appContext = mock(Context::class.java)
        val wrappedContext = mock(MutableContextWrapper::class.java)
        whenever(wrappedContext.applicationContext).thenReturn(appContext)
        val wv = fakeWebView("http://localhost:3000/context")
        whenever(wv.context).thenReturn(wrappedContext)

        val owner = FakeOwner()
        val acquired = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = wrappedContext,
            owner = owner,
            initialUrl = "http://localhost:3000/context",
            createWebView = { wv },
        )
        TunnBrowserViewPool.park(acquired.entry, owner)

        verify(wrappedContext).baseContext = appContext
        TunnBrowserViewPool.forget(acquired.entry)
    }

    @Test
    fun detachClearsFlutterApiReference() {
        val messenger = mock(BinaryMessenger::class.java)
        TunnBrowserViewPool.attach(messenger)
        assertNotNull(TunnBrowserViewPool.flutterApi)

        TunnBrowserViewPool.detach()
        assertNull(TunnBrowserViewPool.flutterApi)
    }

    @Test
    fun detachDestroysOwnerlessParkedWebViewsAndEmptiesPool() {
        val context = mock(Context::class.java)
        val wv1 = fakeWebView("http://localhost:3000/parked-1")
        val wv2 = fakeWebView("http://localhost:3000/parked-2")
        val owner1 = FakeOwner()
        val owner2 = FakeOwner()

        val first = TunnBrowserViewPool.acquire(
            tabId = "tab-detach-parked-1",
            context = context,
            owner = owner1,
            initialUrl = "http://localhost:3000/parked-1",
            createWebView = { wv1 },
        )
        first.entry.hasLoadedOnce = true
        TunnBrowserViewPool.park(first.entry, owner1)

        val second = TunnBrowserViewPool.acquire(
            tabId = "tab-detach-parked-2",
            context = context,
            owner = owner2,
            initialUrl = "http://localhost:3000/parked-2",
            createWebView = { wv2 },
        )
        second.entry.hasLoadedOnce = true
        TunnBrowserViewPool.park(second.entry, owner2)

        TunnBrowserViewPool.detach()

        assertTrue(first.entry.released)
        assertTrue(second.entry.released)
        verify(wv1).stopLoading()
        verify(wv1).destroy()
        verify(wv2).stopLoading()
        verify(wv2).destroy()

        // Pool is empty: reacquiring the same tabId constructs a brand-new WebView.
        val freshWv = fakeWebView(null)
        val owner3 = FakeOwner()
        val reacquired = TunnBrowserViewPool.acquire(
            tabId = "tab-detach-parked-1",
            context = context,
            owner = owner3,
            initialUrl = "http://localhost:3000/parked-1",
            createWebView = { freshWv },
        )
        assertFalse(reacquired.reused)
        assertNotSame(first.entry, reacquired.entry)
        assertSame(freshWv, reacquired.entry.webView)
    }

    @Test
    fun detachMarksStillOwnedEntriesReleasedWithoutDestroyingThem() {
        val context = mock(Context::class.java)
        val ownedWv = fakeWebView("http://localhost:3000/active")
        val parkedWv = fakeWebView("http://localhost:3000/parked")
        val activeOwner = FakeOwner()
        val parkedOwner = FakeOwner()

        val owned = TunnBrowserViewPool.acquire(
            tabId = "tab-detach-owned",
            context = context,
            owner = activeOwner,
            initialUrl = "http://localhost:3000/active",
            createWebView = { ownedWv },
        )
        val parked = TunnBrowserViewPool.acquire(
            tabId = "tab-detach-parked-sibling",
            context = context,
            owner = parkedOwner,
            initialUrl = "http://localhost:3000/parked",
            createWebView = { parkedWv },
        )
        parked.entry.hasLoadedOnce = true
        TunnBrowserViewPool.park(parked.entry, parkedOwner)

        TunnBrowserViewPool.detach()

        // Still-owned entry is flagged released (so subsequent platform-view dispose()
        // tears it down instead of re-parking) without double-destroying it immediately.
        assertTrue(owned.entry.released)
        assertSame(activeOwner, owned.entry.owner)
        verify(ownedWv, never()).stopLoading()
        verify(ownedWv, never()).destroy()

        // Sibling ownerless parked entry is torn down immediately.
        assertTrue(parked.entry.released)
        verify(parkedWv).stopLoading()
        verify(parkedWv).destroy()

        // Pool no longer tracks the old owned entry, so a fresh acquire does not hand off
        // from activeOwner and a stale forget(owned.entry) does not drop the new entry.
        val replacementWv = fakeWebView(null)
        val newOwner = FakeOwner()
        val reacquired = TunnBrowserViewPool.acquire(
            tabId = "tab-detach-owned",
            context = context,
            owner = newOwner,
            initialUrl = "http://localhost:3000/active",
            createWebView = { replacementWv },
        )
        assertEquals(0, activeOwner.handoffCount)
        assertFalse(reacquired.reused)
        assertNotSame(owned.entry, reacquired.entry)
        assertSame(replacementWv, reacquired.entry.webView)

        TunnBrowserViewPool.forget(owned.entry)
        reacquired.entry.hasLoadedOnce = true
        TunnBrowserViewPool.park(reacquired.entry, newOwner)
        val thirdOwner = FakeOwner()
        val stillPresent = TunnBrowserViewPool.acquire(
            tabId = "tab-detach-owned",
            context = context,
            owner = thirdOwner,
            initialUrl = null,
            createWebView = { throw AssertionError("new entry must not be evicted by stale forget") },
        )
        assertSame(reacquired.entry, stillPresent.entry)
    }

    @Test
    fun detachCancelsActivePoolScopeAndSubsequentAttachRecreatesScopeForOnViewDead() {
        val launchedJobs = mutableListOf<Job>()
        TunnBrowserViewPool.mainDispatcher = object : CoroutineDispatcher() {
            override fun dispatch(context: CoroutineContext, block: Runnable) {
                val job = context[Job]
                if (job != null && job !in launchedJobs) {
                    launchedJobs.add(job)
                }
                block.run()
            }
        }

        val onViewDeadChannel = "dev.flutter.pigeon.tunn_app.TunnBrowserViewPoolFlutterApi.onViewDead"
        fun recordingMessenger(received: MutableList<Pair<String, Any?>>): BinaryMessenger =
            mock(BinaryMessenger::class.java) { invocation ->
                if (invocation.method.name == "send" && invocation.arguments.size >= 2) {
                    val channel = invocation.arguments[0] as? String
                    val payload = (invocation.arguments[1] as? ByteBuffer)?.let { buf ->
                        val dup = buf.duplicate()
                        dup.rewind()
                        TunnBrowserViewPoolFlutterApi.codec.decodeMessage(dup)
                    }
                    if (channel != null) {
                        received.add(channel to payload)
                    }
                }
                null
            }

        val context = mock(Context::class.java)
        val firstMessages = mutableListOf<Pair<String, Any?>>()
        TunnBrowserViewPool.attach(recordingMessenger(firstMessages))

        val wv1 = fakeWebView("http://localhost:3000/one")
        val owner1 = FakeOwner()
        val first = TunnBrowserViewPool.acquire(
            tabId = "tab-before-detach",
            context = context,
            owner = owner1,
            initialUrl = "http://localhost:3000/one",
            createWebView = { wv1 },
        )
        first.entry.hasLoadedOnce = true
        TunnBrowserViewPool.park(first.entry, owner1)

        val captor1 = ArgumentCaptor.forClass(WebViewClient::class.java)
        verify(wv1).setWebViewClient(captor1.capture())
        assertTrue(
            captor1.value.onRenderProcessGone(wv1, mock(RenderProcessGoneDetail::class.java)),
        )

        assertEquals(1, launchedJobs.size)
        val firstJob = launchedJobs[0]
        assertTrue(firstJob.isActive)
        assertFalse(firstJob.isCancelled)
        assertEquals(listOf(onViewDeadChannel to listOf("tab-before-detach")), firstMessages)

        // Detach must cancel the active poolScope and clear it so a later attach gets a fresh scope.
        TunnBrowserViewPool.detach()
        assertTrue(firstJob.isCancelled)
        assertFalse(firstJob.isActive)

        val secondMessages = mutableListOf<Pair<String, Any?>>()
        TunnBrowserViewPool.attach(recordingMessenger(secondMessages))

        val wv2 = fakeWebView("http://localhost:3000/two")
        val owner2 = FakeOwner()
        val second = TunnBrowserViewPool.acquire(
            tabId = "tab-after-reattach",
            context = context,
            owner = owner2,
            initialUrl = "http://localhost:3000/two",
            createWebView = { wv2 },
        )
        second.entry.hasLoadedOnce = true
        TunnBrowserViewPool.park(second.entry, owner2)

        val captor2 = ArgumentCaptor.forClass(WebViewClient::class.java)
        verify(wv2).setWebViewClient(captor2.capture())
        assertTrue(
            captor2.value.onRenderProcessGone(wv2, mock(RenderProcessGoneDetail::class.java)),
        )

        assertEquals(2, launchedJobs.size)
        val secondJob = launchedJobs[1]
        assertNotSame(firstJob, secondJob)
        assertTrue(secondJob.isActive)
        assertFalse(secondJob.isCancelled)
        assertEquals(listOf(onViewDeadChannel to listOf("tab-after-reattach")), secondMessages)
        assertEquals(1, firstMessages.size)
    }

    private fun requestWithScheme(scheme: String?): WebResourceRequest {
        val uri = mock(Uri::class.java)
        whenever(uri.scheme).thenReturn(scheme)
        val req = mock(WebResourceRequest::class.java)
        whenever(req.url).thenReturn(uri)
        return req
    }

    @Test
    fun parkedNavigationShouldCancelAllowsWebSchemesAndNull() {
        val allowed = listOf(null, "http", "https", "HTTP", "HTTPS", "about", "data", "blob", "javascript")
        for (scheme in allowed) {
            assertFalse(
                "Expected parked navigation with scheme=$scheme to be allowed",
                TunnBrowserViewPool.parkedNavigationShouldCancel(scheme),
            )
        }
    }

    @Test
    fun parkedNavigationShouldCancelBlocksExternalAndDisallowedSchemes() {
        val cancelled = listOf("mailto", "MAILTO", "tel", "sms", "file", "intent", "market", "facetime", "custom", "")
        for (scheme in cancelled) {
            assertTrue(
                "Expected parked navigation with scheme=$scheme to be cancelled",
                TunnBrowserViewPool.parkedNavigationShouldCancel(scheme),
            )
        }
    }

    @Test
    fun parkedLivenessClientEnforcesSchemePolicyWithoutOpeningExternalOrMutatingLastUrl() {
        val tabId = "tab-parked-scheme-policy"
        val wv = fakeWebView("http://localhost:3000/original")
        val context = mock(Context::class.java)
        val owner = FakeOwner()

        val first = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = owner,
            initialUrl = "http://localhost:3000/original",
            createWebView = { wv },
        )
        first.entry.hasLoadedOnce = true
        TunnBrowserViewPool.park(first.entry, owner)

        val clientCaptor = ArgumentCaptor.forClass(WebViewClient::class.java)
        verify(wv).setWebViewClient(clientCaptor.capture())
        val client = clientCaptor.value

        // Null request, null URL, and allowed web schemes are permitted (return false).
        assertFalse(client.shouldOverrideUrlLoading(wv, null as WebResourceRequest?))
        val nullUrlReq = mock(WebResourceRequest::class.java)
        whenever(nullUrlReq.url).thenReturn(null)
        assertFalse(client.shouldOverrideUrlLoading(wv, nullUrlReq))
        for (scheme in listOf(null, "http", "https", "HTTPS", "about", "data", "blob", "javascript")) {
            assertFalse(
                "Parked client should allow scheme=$scheme",
                client.shouldOverrideUrlLoading(wv, requestWithScheme(scheme)),
            )
        }

        // External schemes and blocked schemes are silently cancelled (return true) without firing intents.
        for (scheme in listOf("mailto", "MAILTO", "tel", "sms", "file", "intent", "market", "facetime", "custom", "")) {
            assertTrue(
                "Parked client should cancel scheme=$scheme",
                client.shouldOverrideUrlLoading(wv, requestWithScheme(scheme)),
            )
        }
        verify(context, never()).startActivity(any(Intent::class.java))

        // Re-acquiring preserves the original lastUrl unchanged.
        val second = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = FakeOwner(),
            initialUrl = null,
            createWebView = { throw AssertionError("createWebView must not be called on reuse") },
        )
        assertTrue(second.reused)
        assertEquals("http://localhost:3000/original", second.entry.lastUrl)
    }

    @Test
    fun acquireRecreatesParkedWebViewWhenLastLoadFailed() {
        val tabId = "tab-parked-last-load-failed"
        val failedUrl = "http://workstation-a.tunn:17318/?embed=1#/pane/pane-a?theme=dark"
        val retryTargetUrl = "http://workstation-a.tunn:17318/?embed=1#/pane/pane-b?theme=dark"
        val wv1 = fakeWebView(failedUrl)
        val wv2 = fakeWebView(null)
        val wv3 = fakeWebView(null)
        val context = mock(Context::class.java)
        val owner1 = FakeOwner()

        val first = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = owner1,
            initialUrl = failedUrl,
            createWebView = { wv1 },
        )
        first.entry.hasLoadedOnce = true
        first.entry.lastLoadFailed = true
        TunnBrowserViewPool.park(first.entry, owner1)

        // Re-acquiring with a new target URL tears down the failed 502 WebView and returns reused=false.
        val owner2 = FakeOwner()
        val second = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = owner2,
            initialUrl = retryTargetUrl,
            createWebView = { wv2 },
        )
        assertFalse(second.reused)
        assertSame(first.entry, second.entry)
        assertNotSame(wv1, second.entry.webView)
        assertSame(wv2, second.entry.webView)
        assertFalse(second.entry.lastLoadFailed)
        assertFalse(second.entry.hasLoadedOnce)
        assertEquals(retryTargetUrl, second.loadUrl)
        assertEquals(retryTargetUrl, second.entry.lastUrl)
        verify(wv1).stopLoading()
        verify(wv1).destroy()

        // If the recreated view also fails and is re-acquired with initialUrl=null, it recreates and falls back to lastUrl.
        second.entry.hasLoadedOnce = true
        second.entry.lastLoadFailed = true
        TunnBrowserViewPool.park(second.entry, owner2)

        val owner3 = FakeOwner()
        val third = TunnBrowserViewPool.acquire(
            tabId = tabId,
            context = context,
            owner = owner3,
            initialUrl = null,
            createWebView = { wv3 },
        )
        assertFalse(third.reused)
        assertSame(wv3, third.entry.webView)
        assertFalse(third.entry.lastLoadFailed)
        assertEquals(retryTargetUrl, third.loadUrl)
        verify(wv2).stopLoading()
        verify(wv2).destroy()
    }
}
