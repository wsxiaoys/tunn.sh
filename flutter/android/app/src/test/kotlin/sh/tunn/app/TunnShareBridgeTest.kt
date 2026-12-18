package sh.tunn.app

import android.content.Context
import android.os.Handler
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.Mockito.`when`
import org.mockito.Mockito.mock
import java.io.File
import java.nio.file.Files
import java.util.concurrent.ExecutorService
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit

class TunnShareBridgeTest {

    @Test
    fun maxAttachmentsMatchesIosShareExtensionCap() {
        assertEquals(10, TunnShareBridge.MAX_ATTACHMENTS)
    }

    @Test
    fun detachShutsDownIoExecutorAndRecreatesCleanlyOnSubsequentWork() {
        val cacheDir = Files.createTempDirectory("share-bridge-test-").toFile()
        try {
            val context = mock(Context::class.java)
            `when`(context.cacheDir).thenReturn(cacheDir)

            val createdExecutors = mutableListOf<ExecutorService>()
            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = mock(Handler::class.java),
                executorFactory = {
                    val exec = Executors.newSingleThreadExecutor { runnable ->
                        Thread(runnable, "test-share-io").apply { isDaemon = true }
                    }
                    createdExecutors.add(exec)
                    exec
                },
            )

            // Executor is lazily allocated only when background work is needed.
            assertEquals(0, createdExecutors.size)

            val batch1 = File(File(cacheDir, "shared_incoming"), "batch-1").apply {
                mkdirs()
                File(this, "file.txt").writeText("hello")
            }
            bridge.cleanupShareBatch("batch-1")
            assertEquals(1, createdExecutors.size)
            assertFalse(createdExecutors[0].isShutdown)

            // Detaching must shut down the executor cleanly without leaking a thread.
            bridge.detach()
            assertTrue(createdExecutors[0].isShutdown)
            assertTrue(createdExecutors[0].awaitTermination(5, TimeUnit.SECONDS))
            assertFalse("batch-1 should have been deleted before shutdown completed", batch1.exists())

            // Subsequent work after detach recreates a fresh executor cleanly.
            val batch2 = File(File(cacheDir, "shared_incoming"), "batch-2").apply {
                mkdirs()
                File(this, "file.txt").writeText("world")
            }
            bridge.cleanupShareBatch("batch-2")
            assertEquals(2, createdExecutors.size)
            assertFalse(createdExecutors[1].isShutdown)

            bridge.detach()
            assertTrue(createdExecutors[1].isShutdown)
            assertTrue(createdExecutors[1].awaitTermination(5, TimeUnit.SECONDS))
            assertFalse("batch-2 should have been deleted before shutdown completed", batch2.exists())
        } finally {
            cacheDir.deleteRecursively()
        }
    }

    @Test
    fun cleanupShareBatchIgnoresInvalidBatchIdsWithoutCreatingExecutor() {
        val cacheDir = Files.createTempDirectory("share-bridge-invalid-").toFile()
        try {
            val context = mock(Context::class.java)
            `when`(context.cacheDir).thenReturn(cacheDir)

            var createdCount = 0
            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = mock(Handler::class.java),
                executorFactory = {
                    createdCount++
                    Executors.newSingleThreadExecutor()
                },
            )

            bridge.cleanupShareBatch("../escape")
            bridge.cleanupShareBatch("")
            assertEquals(0, createdCount)
        } finally {
            cacheDir.deleteRecursively()
        }
    }

    @Test
    fun classifyTextAndUrlPreservesSubjectWhenBothExtrasPresent() {
        // Browser share: EXTRA_SUBJECT is the page title, EXTRA_TEXT is the URL.
        assertEquals(
            Pair("Example Page Title", "https://example.com/docs"),
            TunnShareBridge.classifyTextAndUrl(
                rawText = "  https://example.com/docs  ",
                rawSubject = "  Example Page Title  ",
            ),
        )

        // Duplicate subject matching the URL is not repeated as text.
        assertEquals(
            Pair(null, "https://example.com/docs"),
            TunnShareBridge.classifyTextAndUrl(
                rawText = "https://example.com/docs",
                rawSubject = "https://example.com/docs",
            ),
        )

        // Subject + body text (neither is a single URL): keep subject as title line.
        assertEquals(
            Pair("Weekly summary\nHere are the notes.", null),
            TunnShareBridge.classifyTextAndUrl(
                rawText = "Here are the notes.",
                rawSubject = "Weekly summary",
            ),
        )

        // Subject already prefixes the text: avoid duplicating it.
        assertEquals(
            Pair("Weekly summary: details", null),
            TunnShareBridge.classifyTextAndUrl(
                rawText = "Weekly summary: details",
                rawSubject = "Weekly summary",
            ),
        )

        // Single-extra fallbacks and blank inputs.
        assertEquals(
            Pair(null, "https://example.com"),
            TunnShareBridge.classifyTextAndUrl(rawText = "https://example.com", rawSubject = null),
        )
        assertEquals(
            Pair("Only subject", null),
            TunnShareBridge.classifyTextAndUrl(rawText = "   ", rawSubject = "Only subject"),
        )
        assertEquals(
            Pair(null, null),
            TunnShareBridge.classifyTextAndUrl(rawText = " ", rawSubject = ""),
        )
    }
}
