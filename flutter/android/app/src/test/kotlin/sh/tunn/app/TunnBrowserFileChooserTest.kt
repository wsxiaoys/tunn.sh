package sh.tunn.app

import android.app.Activity
import android.content.ActivityNotFoundException
import android.content.ClipData
import android.content.Intent
import android.net.Uri
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertSame
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.Mockito.anyBoolean
import org.mockito.Mockito.eq
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.verify
import org.mockito.Mockito.`when` as whenever

class TunnBrowserFileChooserTest {

    private val mimeTable = mapOf(
        "png" to "image/png",
        "jpg" to "image/jpeg",
        "jpeg" to "image/jpeg",
        "pdf" to "application/pdf",
        "txt" to "text/plain",
    )

    private fun fakeParams(
        mode: Int = WebChromeClient.FileChooserParams.MODE_OPEN,
        acceptTypes: Array<String>? = emptyArray(),
    ): WebChromeClient.FileChooserParams = mock(WebChromeClient.FileChooserParams::class.java).apply {
        whenever(this.mode).thenReturn(mode)
        whenever(this.acceptTypes).thenReturn(acceptTypes)
    }

    private fun recordingCallback(): Pair<ValueCallback<Array<Uri>>, MutableList<Array<Uri>?>> {
        val received = mutableListOf<Array<Uri>?>()
        val cb = ValueCallback<Array<Uri>> { value -> received.add(value) }
        return cb to received
    }

    @Test
    fun requestCodeDoesNotOverlapVpnPrepareRequestCode() {
        assertNotEquals(
            TunnVpnBridge.VPN_PREPARE_REQUEST_CODE,
            TunnBrowserFileChooser.FILE_CHOOSER_REQUEST_CODE,
        )
    }

    @Test
    fun buildIntentSpecDefaultsToWildcardSingleSelection() {
        val nullSpec = TunnBrowserFileChooser.buildFileChooserIntentSpec(
            params = null,
            extensionToMimeType = mimeTable::get,
        )
        assertEquals(Intent.ACTION_GET_CONTENT, nullSpec.action)
        assertEquals(Intent.CATEGORY_OPENABLE, nullSpec.category)
        assertEquals("*/*", nullSpec.mimeType)
        assertTrue(nullSpec.extraMimeTypes.isEmpty())
        assertFalse(nullSpec.allowMultiple)

        val blankSpec = TunnBrowserFileChooser.buildFileChooserIntentSpec(
            params = fakeParams(acceptTypes = arrayOf("", "  ")),
            extensionToMimeType = mimeTable::get,
        )
        assertEquals("*/*", blankSpec.mimeType)
        assertTrue(blankSpec.extraMimeTypes.isEmpty())
        assertFalse(blankSpec.allowMultiple)
    }

    @Test
    fun buildIntentSpecHandlesMultipleModeAndSingleOrMultipleMimeTypes() {
        val singleImage = TunnBrowserFileChooser.buildFileChooserIntentSpec(
            params = fakeParams(
                mode = WebChromeClient.FileChooserParams.MODE_OPEN,
                acceptTypes = arrayOf("image/*"),
            ),
            extensionToMimeType = mimeTable::get,
        )
        assertEquals("image/*", singleImage.mimeType)
        assertTrue(singleImage.extraMimeTypes.isEmpty())
        assertFalse(singleImage.allowMultiple)

        val multiMixed = TunnBrowserFileChooser.buildFileChooserIntentSpec(
            params = fakeParams(
                mode = WebChromeClient.FileChooserParams.MODE_OPEN_MULTIPLE,
                acceptTypes = arrayOf(".PNG", "application/pdf", "image/jpeg; charset=utf-8", ".png"),
            ),
            extensionToMimeType = mimeTable::get,
        )
        assertEquals("*/*", multiMixed.mimeType)
        assertEquals(
            listOf("image/png", "application/pdf", "image/jpeg"),
            multiMixed.extraMimeTypes,
        )
        assertTrue(multiMixed.allowMultiple)

        val singleExtension = TunnBrowserFileChooser.buildFileChooserIntentSpec(
            params = fakeParams(acceptTypes = arrayOf(".pdf")),
            extensionToMimeType = mimeTable::get,
        )
        assertEquals("application/pdf", singleExtension.mimeType)
        assertTrue(singleExtension.extraMimeTypes.isEmpty())
    }

    @Test
    fun buildIntentSpecFallsBackToWildcardForWildcardOrUnknownTypes() {
        val withWildcard = TunnBrowserFileChooser.buildFileChooserIntentSpec(
            params = fakeParams(acceptTypes = arrayOf("image/png", "*/*")),
            extensionToMimeType = mimeTable::get,
        )
        assertEquals("*/*", withWildcard.mimeType)
        assertTrue(withWildcard.extraMimeTypes.isEmpty())

        val withUnknownExtension = TunnBrowserFileChooser.buildFileChooserIntentSpec(
            params = fakeParams(acceptTypes = arrayOf(".png", ".unknownext")),
            extensionToMimeType = mimeTable::get,
        )
        assertEquals("*/*", withUnknownExtension.mimeType)
        assertTrue(withUnknownExtension.extraMimeTypes.isEmpty())

        val withInvalidToken = TunnBrowserFileChooser.buildFileChooserIntentSpec(
            params = fakeParams(acceptTypes = arrayOf("not-a-mime")),
            extensionToMimeType = mimeTable::get,
        )
        assertEquals("*/*", withInvalidToken.mimeType)
        assertTrue(withInvalidToken.extraMimeTypes.isEmpty())
    }

    @Test
    fun buildFileChooserIntentAppliesExtrasToIntent() {
        val actions = mutableListOf<String>()
        val mockIntent = mock(Intent::class.java)
        val params = fakeParams(
            mode = WebChromeClient.FileChooserParams.MODE_OPEN_MULTIPLE,
            acceptTypes = arrayOf("image/png", ".pdf"),
        )

        val built = TunnBrowserFileChooser.buildFileChooserIntent(
            params = params,
            extensionToMimeType = mimeTable::get,
            intentFactory = { action ->
                actions.add(action)
                mockIntent
            },
        )

        assertSame(mockIntent, built)
        assertEquals(listOf(Intent.ACTION_GET_CONTENT), actions)
        verify(mockIntent).addCategory(Intent.CATEGORY_OPENABLE)
        verify(mockIntent).type = "*/*"
        verify(mockIntent).putExtra(
            eq(Intent.EXTRA_MIME_TYPES),
            eq(arrayOf("image/png", "application/pdf")),
        )
        verify(mockIntent).putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true)
    }

    @Test
    fun buildFileChooserIntentOmitsMultipleExtraInSingleMode() {
        val mockIntent = mock(Intent::class.java)
        val params = fakeParams(
            mode = WebChromeClient.FileChooserParams.MODE_OPEN,
            acceptTypes = arrayOf("image/png"),
        )

        TunnBrowserFileChooser.buildFileChooserIntent(
            params = params,
            extensionToMimeType = mimeTable::get,
            intentFactory = { mockIntent },
        )

        verify(mockIntent).addCategory(Intent.CATEGORY_OPENABLE)
        verify(mockIntent).type = "image/png"
        verify(mockIntent, never()).putExtra(eq(Intent.EXTRA_ALLOW_MULTIPLE), anyBoolean())
    }

    @Test
    fun extractSelectedUrisHandlesSingleMultiCanceledAndFallback() {
        val uri1 = mock(Uri::class.java)
        val uri2 = mock(Uri::class.java)

        // Canceled or null data returns null.
        val canceledData = mock(Intent::class.java).apply {
            whenever(data).thenReturn(uri1)
        }
        assertNull(TunnBrowserFileChooser.extractSelectedUris(Activity.RESULT_CANCELED, canceledData))
        assertNull(TunnBrowserFileChooser.extractSelectedUris(Activity.RESULT_OK, null))

        // Single selection via data.data.
        val singleData = mock(Intent::class.java).apply {
            whenever(data).thenReturn(uri1)
        }
        assertArrayEquals(
            arrayOf(uri1),
            TunnBrowserFileChooser.extractSelectedUris(Activity.RESULT_OK, singleData),
        )

        // Multi-selection via clipData (ignoring null-URI entries).
        val item1 = mock(ClipData.Item::class.java).apply { whenever(uri).thenReturn(uri1) }
        val itemNull = mock(ClipData.Item::class.java).apply { whenever(uri).thenReturn(null) }
        val item2 = mock(ClipData.Item::class.java).apply { whenever(uri).thenReturn(uri2) }
        val clip = mock(ClipData::class.java).apply {
            whenever(itemCount).thenReturn(3)
            whenever(getItemAt(0)).thenReturn(item1)
            whenever(getItemAt(1)).thenReturn(itemNull)
            whenever(getItemAt(2)).thenReturn(item2)
        }
        val multiData = mock(Intent::class.java).apply {
            whenever(clipData).thenReturn(clip)
            whenever(data).thenReturn(uri1)
        }
        assertArrayEquals(
            arrayOf(uri1, uri2),
            TunnBrowserFileChooser.extractSelectedUris(Activity.RESULT_OK, multiData),
        )

        // Fallback parser when neither clipData nor data.data is set.
        val fallbackData = mock(Intent::class.java)
        assertArrayEquals(
            arrayOf(uri2),
            TunnBrowserFileChooser.extractSelectedUris(
                resultCode = Activity.RESULT_OK,
                data = fallbackData,
                parseFallbackResult = { _, _ -> arrayOf(uri2) },
            ),
        )
    }

    @Test
    fun openAndOnActivityResultDeliverSingleMultiAndCancelResults() {
        val launched = mutableListOf<Pair<Intent, Int>>()
        val chooser = TunnBrowserFileChooser(
            launchIntent = { intent, code -> launched.add(intent to code) },
            extensionToMimeType = mimeTable::get,
            intentFactory = { mock(Intent::class.java) },
        )

        // Single result delivery.
        val (cb1, received1) = recordingCallback()
        assertTrue(chooser.openFileChooser(cb1, fakeParams()))
        assertTrue(chooser.hasPendingCallback())
        assertEquals(1, launched.size)
        assertEquals(TunnBrowserFileChooser.FILE_CHOOSER_REQUEST_CODE, launched[0].second)

        // Unrelated request code is ignored and leaves callback pending.
        assertFalse(chooser.onActivityResult(requestCode = 9999, resultCode = Activity.RESULT_OK, data = null))
        assertTrue(chooser.hasPendingCallback())
        assertTrue(received1.isEmpty())

        val uri1 = mock(Uri::class.java)
        val okData = mock(Intent::class.java).apply { whenever(data).thenReturn(uri1) }
        assertTrue(
            chooser.onActivityResult(
                TunnBrowserFileChooser.FILE_CHOOSER_REQUEST_CODE,
                Activity.RESULT_OK,
                okData,
            ),
        )
        assertFalse(chooser.hasPendingCallback())
        assertEquals(1, received1.size)
        assertArrayEquals(arrayOf(uri1), received1[0])

        // Canceled result delivers null.
        val (cb2, received2) = recordingCallback()
        assertTrue(chooser.openFileChooser(cb2, fakeParams()))
        assertTrue(
            chooser.onActivityResult(
                TunnBrowserFileChooser.FILE_CHOOSER_REQUEST_CODE,
                Activity.RESULT_CANCELED,
                null,
            ),
        )
        assertFalse(chooser.hasPendingCallback())
        assertEquals(1, received2.size)
        assertNull(received2[0])

        // Extra result when nothing is pending consumes our request code cleanly.
        assertTrue(
            chooser.onActivityResult(
                TunnBrowserFileChooser.FILE_CHOOSER_REQUEST_CODE,
                Activity.RESULT_CANCELED,
                null,
            ),
        )
    }

    @Test
    fun openingSecondChooserCancelsStalePendingCallback() {
        val chooser = TunnBrowserFileChooser(
            launchIntent = { _, _ -> },
            extensionToMimeType = mimeTable::get,
            intentFactory = { mock(Intent::class.java) },
        )

        val (firstCb, firstReceived) = recordingCallback()
        val (secondCb, secondReceived) = recordingCallback()

        assertTrue(chooser.openFileChooser(firstCb, fakeParams()))
        assertTrue(chooser.openFileChooser(secondCb, fakeParams()))

        assertEquals(1, firstReceived.size)
        assertNull(firstReceived[0])
        assertTrue(secondReceived.isEmpty())

        val uri = mock(Uri::class.java)
        val data = mock(Intent::class.java).apply { whenever(this.data).thenReturn(uri) }
        assertTrue(
            chooser.onActivityResult(
                TunnBrowserFileChooser.FILE_CHOOSER_REQUEST_CODE,
                Activity.RESULT_OK,
                data,
            ),
        )
        assertEquals(1, firstReceived.size)
        assertEquals(1, secondReceived.size)
        assertArrayEquals(arrayOf(uri), secondReceived[0])
    }

    @Test
    fun launchFailuresClearPendingAndDoNotFreezeSubsequentOpens() {
        var throwMode = "activity_not_found"
        val chooser = TunnBrowserFileChooser(
            launchIntent = { _, _ ->
                when (throwMode) {
                    "activity_not_found" -> throw ActivityNotFoundException("no picker")
                    "security" -> throw SecurityException("denied")
                }
            },
            extensionToMimeType = mimeTable::get,
            intentFactory = { mock(Intent::class.java) },
        )

        val (cb1, received1) = recordingCallback()
        assertFalse(chooser.openFileChooser(cb1, fakeParams()))
        assertFalse(chooser.hasPendingCallback())
        // Returning false delegates cancellation to WebView; callback must not be double-invoked.
        assertTrue(received1.isEmpty())

        throwMode = "security"
        val (cb2, received2) = recordingCallback()
        assertFalse(chooser.openFileChooser(cb2, fakeParams()))
        assertFalse(chooser.hasPendingCallback())
        assertTrue(received2.isEmpty())

        // Subsequent launch works cleanly.
        throwMode = "ok"
        val (cb3, received3) = recordingCallback()
        assertTrue(chooser.openFileChooser(cb3, fakeParams()))
        assertTrue(chooser.hasPendingCallback())
        chooser.cancelPending()
        assertEquals(1, received3.size)
        assertNull(received3[0])
    }

    @Test
    fun cancelPendingRespectsOwnerAndIsIdempotent() {
        val chooser = TunnBrowserFileChooser(
            launchIntent = { _, _ -> },
            extensionToMimeType = mimeTable::get,
            intentFactory = { mock(Intent::class.java) },
        )
        val ownerA = Any()
        val ownerB = Any()

        val (cbA, receivedA) = recordingCallback()
        assertTrue(chooser.openFileChooser(cbA, fakeParams(), owner = ownerA))

        // Different owner must not cancel ownerA's active chooser.
        chooser.cancelPending(owner = ownerB)
        assertTrue(chooser.hasPendingCallback())
        assertTrue(receivedA.isEmpty())

        // Matching owner cancels once.
        chooser.cancelPending(owner = ownerA)
        assertFalse(chooser.hasPendingCallback())
        assertEquals(1, receivedA.size)
        assertNull(receivedA[0])

        // Second cancel is a no-op.
        chooser.cancelPending(owner = ownerA)
        chooser.cancelPending()
        assertEquals(1, receivedA.size)

        // Unconditional cancel (e.g. MainActivity.onDestroy) cancels any owner.
        val (cbB, receivedB) = recordingCallback()
        assertTrue(chooser.openFileChooser(cbB, fakeParams(), owner = ownerB))
        chooser.cancelPending()
        assertFalse(chooser.hasPendingCallback())
        assertEquals(1, receivedB.size)
        assertNull(receivedB[0])
    }
}
