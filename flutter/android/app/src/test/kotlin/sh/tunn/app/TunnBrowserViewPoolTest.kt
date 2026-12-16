package sh.tunn.app

import android.content.Context
import android.content.MutableContextWrapper
import android.webkit.RenderProcessGoneDetail
import android.webkit.WebView
import android.webkit.WebViewClient
import io.flutter.plugin.common.BinaryMessenger
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNotSame
import org.junit.Assert.assertNull
import org.junit.Assert.assertSame
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.ArgumentCaptor
import org.mockito.ArgumentMatchers.anyString
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.verify
import org.mockito.Mockito.`when` as whenever

class TunnBrowserViewPoolTest {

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
}
