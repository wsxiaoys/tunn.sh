package sh.tunn.app

import android.content.ContentResolver
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Handler
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.embedding.engine.dart.DartExecutor
import io.flutter.plugin.common.BinaryMessenger
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.ArgumentMatchers.any
import org.mockito.ArgumentMatchers.anyBoolean
import org.mockito.ArgumentMatchers.anyString
import org.mockito.Mockito.doAnswer
import org.mockito.Mockito.mock
import org.mockito.Mockito.`when`
import java.io.ByteArrayInputStream
import java.io.File
import java.io.IOException
import java.io.InputStream
import java.nio.file.Files
import java.util.concurrent.CountDownLatch
import java.util.concurrent.ExecutorService
import java.util.concurrent.Executors
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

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

    @Test
    fun overwritingPendingPayloadDeletesSupersededBatchDirectory() {
        val cacheDir = Files.createTempDirectory("share-bridge-overwrite-").toFile()
        try {
            val resolver = mock(ContentResolver::class.java)
            val context = mockContext(cacheDir, resolver)

            val uri1 = mockContentUri("first.txt")
            val uri2 = mockContentUri("second.txt")
            `when`(resolver.openInputStream(uri1)).thenReturn(ByteArrayInputStream("one".toByteArray()))
            `when`(resolver.openInputStream(uri2)).thenReturn(ByteArrayInputStream("two".toByteArray()))

            val createdExecutors = mutableListOf<ExecutorService>()
            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = immediateHandler(),
                executorFactory = { newTrackingExecutor(createdExecutors) },
            )

            bridge.handleIntent(mockSendIntent(uri = uri1))
            awaitExecutorIdle(createdExecutors[0])

            val incomingRoot = File(cacheDir, "shared_incoming")
            val firstBatches = incomingRoot.listFiles()?.toList().orEmpty()
            assertEquals(1, firstBatches.size)
            val firstBatchDir = firstBatches[0]
            assertTrue(firstBatchDir.exists())

            // Second share overwrites pendingPayload before Flutter consumes the first.
            bridge.handleIntent(mockSendIntent(uri = uri2))
            awaitExecutorIdle(createdExecutors[0])
            // Wait for the cleanupShareBatch task queued during deliverPayload to finish.
            awaitExecutorIdle(createdExecutors[0])

            assertFalse("superseded batch dir should be deleted", firstBatchDir.exists())
            val remaining = bridge.takePendingShare()
            assertNotNull(remaining)
            assertEquals(1, remaining!!.attachments.size)
            assertEquals("second.txt", remaining.attachments[0].fileName)
            assertTrue(File(remaining.attachments[0].localPath).exists())

            bridge.detach()
            assertTrue(createdExecutors[0].awaitTermination(5, TimeUnit.SECONDS))
        } finally {
            cacheDir.deleteRecursively()
        }
    }

    @Test
    fun detachDeletesUnconsumedPendingBatchBeforeShuttingDownExecutor() {
        val cacheDir = Files.createTempDirectory("share-bridge-detach-pending-").toFile()
        try {
            val resolver = mock(ContentResolver::class.java)
            val context = mockContext(cacheDir, resolver)

            val uri = mockContentUri("report.pdf")
            `when`(resolver.openInputStream(uri)).thenReturn(ByteArrayInputStream("pdf-data".toByteArray()))

            val createdExecutors = mutableListOf<ExecutorService>()
            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = immediateHandler(),
                executorFactory = { newTrackingExecutor(createdExecutors) },
            )

            bridge.handleIntent(mockSendIntent(uri = uri))
            awaitExecutorIdle(createdExecutors[0])

            val incomingRoot = File(cacheDir, "shared_incoming")
            val stagedBatches = incomingRoot.listFiles()?.toList().orEmpty()
            assertEquals(1, stagedBatches.size)
            val batchDir = stagedBatches[0]
            assertTrue(batchDir.exists())

            bridge.detach()
            assertEquals(1, createdExecutors.size)
            assertTrue(createdExecutors[0].isShutdown)
            assertTrue(createdExecutors[0].awaitTermination(5, TimeUnit.SECONDS))

            assertFalse("unconsumed pending batch dir should be deleted on detach", batchDir.exists())
            assertNull(bridge.takePendingShare())
        } finally {
            cacheDir.deleteRecursively()
        }
    }

    @Test
    fun detachDoesNotSpawnExecutorWhenPendingPayloadIsNullOrHasNoAttachments() {
        val cacheDir = Files.createTempDirectory("share-bridge-detach-lazy-").toFile()
        try {
            val context = mockContext(cacheDir, mock(ContentResolver::class.java))
            val createdExecutors = mutableListOf<ExecutorService>()
            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = immediateHandler(),
                executorFactory = { newTrackingExecutor(createdExecutors) },
            )

            // Null pendingPayload: detach must not spawn ioExecutor.
            bridge.detach()
            assertEquals(0, createdExecutors.size)

            // Text-only pendingPayload (no attachments): detach clears it without spawning ioExecutor.
            bridge.handleIntent(mockSendIntent(text = "hello world"))
            assertEquals(0, createdExecutors.size)
            bridge.detach()
            assertEquals(0, createdExecutors.size)
            assertNull(bridge.takePendingShare())
        } finally {
            cacheDir.deleteRecursively()
        }
    }

    @Test
    fun inFlightIoStagingCompletingAfterDetachDeletesBatchWithoutRespawningExecutor() {
        val cacheDir = Files.createTempDirectory("share-bridge-inflight-detach-").toFile()
        try {
            val resolver = mock(ContentResolver::class.java)
            val context = mockContext(cacheDir, resolver)

            val readStarted = CountDownLatch(1)
            val allowFinish = CountDownLatch(1)
            val blockingStream = object : InputStream() {
                private var sentChunk = false
                override fun read(): Int = -1
                override fun read(b: ByteArray, off: Int, len: Int): Int {
                    if (!sentChunk) {
                        sentChunk = true
                        val data = "staged-payload".toByteArray()
                        System.arraycopy(data, 0, b, off, data.size)
                        return data.size
                    }
                    readStarted.countDown()
                    assertTrue(allowFinish.await(5, TimeUnit.SECONDS))
                    return -1
                }
            }

            val uri = mockContentUri("blocking.bin")
            `when`(resolver.openInputStream(uri)).thenReturn(blockingStream)

            val createdExecutors = mutableListOf<ExecutorService>()
            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = immediateHandler(),
                executorFactory = { newTrackingExecutor(createdExecutors) },
            )

            bridge.handleIntent(mockSendIntent(uri = uri))
            assertTrue("IO staging should have started reading", readStarted.await(5, TimeUnit.SECONDS))

            // Detach while IO staging is still in flight.
            bridge.detach()
            assertEquals(1, createdExecutors.size)
            assertTrue(createdExecutors[0].isShutdown)

            // Let copy finish; post-detach check must delete batchDir directly without respawning ioExecutor.
            allowFinish.countDown()
            assertTrue(createdExecutors[0].awaitTermination(5, TimeUnit.SECONDS))

            val incomingRoot = File(cacheDir, "shared_incoming")
            assertTrue(
                "no batch dir should remain after post-detach staging",
                incomingRoot.listFiles().orEmpty().isEmpty(),
            )
            assertNull(bridge.takePendingShare())
            assertEquals("detach must not respawn ioExecutor", 1, createdExecutors.size)
        } finally {
            cacheDir.deleteRecursively()
        }
    }

    @Test
    fun queuedMainHandlerDeliveryAfterDetachDeletesBatchWithoutRespawningExecutor() {
        val cacheDir = Files.createTempDirectory("share-bridge-queued-delivery-").toFile()
        try {
            val resolver = mock(ContentResolver::class.java)
            val context = mockContext(cacheDir, resolver)

            val uri = mockContentUri("queued.txt")
            `when`(resolver.openInputStream(uri)).thenReturn(ByteArrayInputStream("queued-body".toByteArray()))

            val mainQueue = LinkedBlockingQueue<Runnable>()
            val createdExecutors = mutableListOf<ExecutorService>()
            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = queuingHandler(mainQueue),
                executorFactory = { newTrackingExecutor(createdExecutors) },
            )

            bridge.handleIntent(mockSendIntent(uri = uri))
            val deliveryRunnable = mainQueue.poll(5, TimeUnit.SECONDS)
            assertNotNull("mainHandler runnable should have been queued", deliveryRunnable)

            val incomingRoot = File(cacheDir, "shared_incoming")
            val stagedBatches = incomingRoot.listFiles()?.toList().orEmpty()
            assertEquals(1, stagedBatches.size)
            val batchDir = stagedBatches[0]
            assertTrue(batchDir.exists())

            // Detach before the queued mainHandler delivery executes.
            bridge.detach()
            assertEquals(1, createdExecutors.size)
            assertTrue(createdExecutors[0].awaitTermination(5, TimeUnit.SECONDS))

            // Now run the stale mainHandler delivery.
            deliveryRunnable!!.run()

            assertFalse("stale delivery must delete batchDir", batchDir.exists())
            assertNull("stale delivery must not populate pendingPayload", bridge.takePendingShare())
            assertEquals("stale delivery must not respawn ioExecutor", 1, createdExecutors.size)
        } finally {
            cacheDir.deleteRecursively()
        }
    }

    @Test
    fun midCopyIoExceptionDeletesPartialFileAndEmptyBatchDirEvenWithSharedText() {
        val cacheDir = Files.createTempDirectory("share-bridge-midcopy-err-").toFile()
        try {
            val resolver = mock(ContentResolver::class.java)
            val context = mockContext(cacheDir, resolver)

            val failingStream = object : InputStream() {
                private var calls = 0
                override fun read(): Int = throw IOException("simulated failure")
                override fun read(b: ByteArray, off: Int, len: Int): Int {
                    if (calls++ == 0) {
                        val partial = "partial-corrupt-bytes".toByteArray()
                        System.arraycopy(partial, 0, b, off, partial.size)
                        return partial.size
                    }
                    throw IOException("simulated mid-stream failure")
                }
            }

            val uri = mockContentUri("corrupt.bin")
            `when`(resolver.openInputStream(uri)).thenReturn(failingStream)

            val createdExecutors = mutableListOf<ExecutorService>()
            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = immediateHandler(),
                executorFactory = { newTrackingExecutor(createdExecutors) },
            )

            bridge.handleIntent(mockSendIntent(uri = uri, text = "accompanying note"))
            awaitExecutorIdle(createdExecutors[0])

            val payload = bridge.takePendingShare()
            assertNotNull("text share should still be delivered", payload)
            assertEquals("accompanying note", payload!!.sharedText)
            assertTrue("failed attachment should be dropped", payload.attachments.isEmpty())

            val incomingRoot = File(cacheDir, "shared_incoming")
            assertTrue(
                "partial file and empty batchDir must both be removed",
                incomingRoot.listFiles().orEmpty().isEmpty(),
            )

            bridge.detach()
            assertTrue(createdExecutors[0].awaitTermination(5, TimeUnit.SECONDS))
        } finally {
            cacheDir.deleteRecursively()
        }
    }

    @Test
    fun midCopyIoExceptionInMultiAttachmentBatchDeletesOnlyPartialFile() {
        val cacheDir = Files.createTempDirectory("share-bridge-partial-multi-").toFile()
        try {
            val resolver = mock(ContentResolver::class.java)
            val context = mockContext(cacheDir, resolver)

            val goodUri = mockContentUri("good.txt")
            val badUri = mockContentUri("bad.bin")
            `when`(resolver.openInputStream(goodUri)).thenReturn(ByteArrayInputStream("good-bytes".toByteArray()))
            `when`(resolver.openInputStream(badUri)).thenReturn(object : InputStream() {
                private var calls = 0
                override fun read(): Int = throw IOException("mid-copy fail")
                override fun read(b: ByteArray, off: Int, len: Int): Int {
                    if (calls++ == 0) {
                        val partial = "half".toByteArray()
                        System.arraycopy(partial, 0, b, off, partial.size)
                        return partial.size
                    }
                    throw IOException("mid-copy fail")
                }
            })

            val createdExecutors = mutableListOf<ExecutorService>()
            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = immediateHandler(),
                executorFactory = { newTrackingExecutor(createdExecutors) },
            )

            bridge.handleIntent(mockSendMultipleIntent(arrayListOf(goodUri, badUri)))
            awaitExecutorIdle(createdExecutors[0])

            val payload = bridge.takePendingShare()
            assertNotNull(payload)
            assertEquals(1, payload!!.attachments.size)
            assertEquals("good.txt", payload.attachments[0].fileName)

            val batchDir = File(payload.attachments[0].localPath).parentFile!!
            val filesInBatch = batchDir.listFiles()?.map { it.name }.orEmpty()
            assertEquals(listOf("good.txt"), filesInBatch)

            bridge.detach()
            assertTrue(createdExecutors[0].awaitTermination(5, TimeUnit.SECONDS))
        } finally {
            cacheDir.deleteRecursively()
        }
    }

    @Test
    fun copyUrisToBatchRejectsWriteOutsideBatchRootViaSymlink() {
        val cacheDir = Files.createTempDirectory("share-bridge-containment-").toFile()
        try {
            val resolver = mock(ContentResolver::class.java)
            val context = mockContext(cacheDir, resolver)

            val outsideFile = File(cacheDir, "outside-secret.txt").apply {
                writeText("original")
            }
            val batchDir = File(File(cacheDir, "shared_incoming"), "batch-symlink").apply {
                mkdirs()
            }
            Files.createSymbolicLink(File(batchDir, "escape.txt").toPath(), outsideFile.toPath())

            val uri = mockContentUri("escape.txt")
            `when`(resolver.openInputStream(uri)).thenReturn(ByteArrayInputStream("overwritten".toByteArray()))

            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = immediateHandler(),
            )

            val results = bridge.copyUrisToBatch(listOf(uri), batchDir, fallbackMimeType = null)
            assertTrue("symlink target outside batchDir must be rejected", results.isEmpty())
            assertEquals("outside file must remain untouched", "original", outsideFile.readText())
            assertFalse("empty batchDir should be removed after rejection", batchDir.exists())
        } finally {
            cacheDir.deleteRecursively()
        }
    }

    @Test
    fun registerPreservesColdStartPendingShareAndGeneration() {
        val cacheDir = Files.createTempDirectory("share-bridge-coldstart-").toFile()
        try {
            val resolver = mock(ContentResolver::class.java)
            val context = mockContext(cacheDir, resolver)

            val uri = mockContentUri("cold.txt")
            `when`(resolver.openInputStream(uri)).thenReturn(ByteArrayInputStream("cold-start".toByteArray()))

            val mainQueue = LinkedBlockingQueue<Runnable>()
            val createdExecutors = mutableListOf<ExecutorService>()
            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = queuingHandler(mainQueue),
                executorFactory = { newTrackingExecutor(createdExecutors) },
            )

            // Cold-start sequence: handleIntent() runs in onCreate() before register() in configureFlutterEngine().
            bridge.handleIntent(mockSendIntent(uri = uri))
            val deliveryRunnable = mainQueue.poll(5, TimeUnit.SECONDS)
            assertNotNull(deliveryRunnable)

            val engine = mock(FlutterEngine::class.java)
            val dartExecutor = mock(DartExecutor::class.java)
            val messenger = mock(BinaryMessenger::class.java)
            `when`(engine.dartExecutor).thenReturn(dartExecutor)
            `when`(dartExecutor.binaryMessenger).thenReturn(messenger)

            bridge.register(engine)
            deliveryRunnable!!.run()

            val pending = bridge.takePendingShare()
            assertNotNull("register() must preserve cold-start share", pending)
            assertEquals(1, pending!!.attachments.size)
            assertTrue(File(pending.attachments[0].localPath).exists())

            bridge.detach()
            assertTrue(createdExecutors[0].awaitTermination(5, TimeUnit.SECONDS))
        } finally {
            cacheDir.deleteRecursively()
        }
    }

    private fun mockContext(cacheDir: File, resolver: ContentResolver): Context {
        val context = mock(Context::class.java)
        `when`(context.cacheDir).thenReturn(cacheDir)
        `when`(context.contentResolver).thenReturn(resolver)
        return context
    }

    private fun mockContentUri(fileName: String): Uri {
        val uri = mock(Uri::class.java)
        `when`(uri.scheme).thenReturn(ContentResolver.SCHEME_CONTENT)
        `when`(uri.lastPathSegment).thenReturn(fileName)
        return uri
    }

    @Suppress("DEPRECATION")
    private fun mockSendIntent(
        uri: Uri? = null,
        text: String? = null,
        mimeType: String? = null,
    ): Intent {
        val consumed = AtomicBoolean(false)
        val intent = mock(Intent::class.java)
        `when`(intent.action).thenReturn(Intent.ACTION_SEND)
        `when`(intent.type).thenReturn(mimeType)
        `when`(intent.getCharSequenceExtra(Intent.EXTRA_TEXT)).thenReturn(text)
        `when`(intent.getParcelableExtra<Uri>(Intent.EXTRA_STREAM)).thenReturn(uri)
        doAnswer { consumed.get() }.`when`(intent).getBooleanExtra(anyString(), anyBoolean())
        doAnswer { invocation ->
            consumed.set(invocation.getArgument(1))
            intent
        }.`when`(intent).putExtra(anyString(), anyBoolean())
        return intent
    }

    @Suppress("DEPRECATION")
    private fun mockSendMultipleIntent(
        uris: ArrayList<Uri>,
        text: String? = null,
    ): Intent {
        val consumed = AtomicBoolean(false)
        val intent = mock(Intent::class.java)
        `when`(intent.action).thenReturn(Intent.ACTION_SEND_MULTIPLE)
        `when`(intent.getCharSequenceExtra(Intent.EXTRA_TEXT)).thenReturn(text)
        `when`(intent.getParcelableArrayListExtra<Uri>(Intent.EXTRA_STREAM)).thenReturn(uris)
        doAnswer { consumed.get() }.`when`(intent).getBooleanExtra(anyString(), anyBoolean())
        doAnswer { invocation ->
            consumed.set(invocation.getArgument(1))
            intent
        }.`when`(intent).putExtra(anyString(), anyBoolean())
        return intent
    }

    private fun immediateHandler(): Handler {
        val handler = mock(Handler::class.java)
        doAnswer { invocation ->
            invocation.getArgument<Runnable>(0).run()
            true
        }.`when`(handler).post(any(Runnable::class.java))
        return handler
    }

    private fun queuingHandler(queue: LinkedBlockingQueue<Runnable>): Handler {
        val handler = mock(Handler::class.java)
        doAnswer { invocation ->
            queue.add(invocation.getArgument(0))
            true
        }.`when`(handler).post(any(Runnable::class.java))
        return handler
    }

    private fun newTrackingExecutor(created: MutableList<ExecutorService>): ExecutorService {
        val exec = Executors.newSingleThreadExecutor { runnable ->
            Thread(runnable, "test-share-io").apply { isDaemon = true }
        }
        created.add(exec)
        return exec
    }

    private fun awaitExecutorIdle(executor: ExecutorService) {
        executor.submit {}.get(5, TimeUnit.SECONDS)
    }

    @Test
    fun registerPrunesStaleOrphansOnIoExecutorWhilePreservingInFlightAndPendingBatches() {
        val cacheDir = Files.createTempDirectory("share-bridge-startup-prune-").toFile()
        try {
            val resolver = mock(ContentResolver::class.java)
            val context = mockContext(cacheDir, resolver)

            val incomingRoot = File(cacheDir, "shared_incoming").apply { mkdirs() }
            val realNowMs = System.currentTimeMillis()
            // Advance simulated clock 48h ahead so even a freshly created batch would look
            // >24h old by mtime unless explicitly excluded via activeStagingBatchIds / pendingPayload.
            val futureNowMs = realNowMs + 48L * 60L * 60L * 1000L

            val staleOrphan = File(incomingRoot, "stale-orphan").apply {
                mkdirs()
                File(this, "old.bin").writeText("leaked")
                assertTrue(setLastModified(futureNowMs - 25L * 60L * 60L * 1000L))
            }
            val freshOrphan = File(incomingRoot, "fresh-orphan").apply {
                mkdirs()
                File(this, "recent.bin").writeText("recent")
                assertTrue(setLastModified(futureNowMs - 2L * 60L * 60L * 1000L))
            }
            val zeroMtimeOrphan = File(incomingRoot, "zero-mtime-orphan").apply {
                mkdirs()
                File(this, "unknown.bin").writeText("unknown")
                assertTrue(setLastModified(0L))
            }
            assertEquals(0L, zeroMtimeOrphan.lastModified())

            val uri = mockContentUri("cold-share.txt")
            `when`(resolver.openInputStream(uri)).thenReturn(ByteArrayInputStream("cold-payload".toByteArray()))

            val mainQueue = LinkedBlockingQueue<Runnable>()
            val createdExecutors = mutableListOf<ExecutorService>()
            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = queuingHandler(mainQueue),
                executorFactory = { newTrackingExecutor(createdExecutors) },
                nowMs = { futureNowMs },
            )

            // MainActivity cold-start order: handleIntent() runs before register().
            // Keep deliveryRunnable queued on mainQueue so pendingPayload is still null
            // when register()'s startup prune runs on ioExecutor; activeStagingBatchIds must protect it.
            bridge.handleIntent(mockSendIntent(uri = uri))

            val engine = mock(FlutterEngine::class.java)
            val dartExecutor = mock(DartExecutor::class.java)
            val messenger = mock(BinaryMessenger::class.java)
            `when`(engine.dartExecutor).thenReturn(dartExecutor)
            `when`(dartExecutor.binaryMessenger).thenReturn(messenger)

            bridge.register(engine)
            assertEquals("register() must reuse the same single-threaded ioExecutor", 1, createdExecutors.size)
            awaitExecutorIdle(createdExecutors[0])

            assertFalse("stale orphan batch must be pruned on startup", staleOrphan.exists())
            assertTrue("fresh orphan batch must be preserved", freshOrphan.exists())
            assertTrue("zero-mtime orphan must be conservatively preserved", zeroMtimeOrphan.exists())

            val deliveryRunnable = mainQueue.poll(5, TimeUnit.SECONDS)
            assertNotNull("cold-start delivery runnable should be queued", deliveryRunnable)
            deliveryRunnable!!.run()

            // Verify the cold-start batch survived startup pruning, and create a second stale orphan
            // to prove a subsequent register() also excludes pendingPayload.batchId.
            val staleOrphan2 = File(incomingRoot, "stale-orphan-2").apply {
                mkdirs()
                File(this, "old2.bin").writeText("leaked2")
                assertTrue(setLastModified(futureNowMs - 30L * 60L * 60L * 1000L))
            }
            bridge.register(engine)
            awaitExecutorIdle(createdExecutors[0])

            assertFalse("second stale orphan must be pruned", staleOrphan2.exists())
            val pending = bridge.takePendingShare()
            assertNotNull("pendingPayload must survive startup pruning", pending)
            assertEquals(1, pending!!.attachments.size)
            assertTrue(
                "pendingPayload attachment file must survive startup pruning",
                File(pending.attachments[0].localPath).exists(),
            )

            bridge.detach()
            assertTrue(createdExecutors[0].awaitTermination(5, TimeUnit.SECONDS))
        } finally {
            cacheDir.deleteRecursively()
        }
    }

    @Test
    fun registerStartupPruningSkipsWhenDetachedBeforeExecution() {
        val cacheDir = Files.createTempDirectory("share-bridge-prune-detached-").toFile()
        try {
            val context = mockContext(cacheDir, mock(ContentResolver::class.java))
            val incomingRoot = File(cacheDir, "shared_incoming").apply { mkdirs() }
            val nowMs = 1_700_000_000_000L
            val staleOrphan = File(incomingRoot, "stale-orphan").apply {
                mkdirs()
                File(this, "old.bin").writeText("leaked")
                assertTrue(setLastModified(nowMs - 48L * 60L * 60L * 1000L))
            }

            val queuedTasks = mutableListOf<Runnable>()
            val mockExecutor = mock(ExecutorService::class.java)
            `when`(mockExecutor.isShutdown).thenReturn(false)
            doAnswer { invocation ->
                queuedTasks.add(invocation.getArgument(0))
                null
            }.`when`(mockExecutor).execute(any(Runnable::class.java))

            val bridge = TunnShareBridge(
                appContext = context,
                mainHandler = immediateHandler(),
                executorFactory = { mockExecutor },
                nowMs = { nowMs },
            )

            val engine = mock(FlutterEngine::class.java)
            val dartExecutor = mock(DartExecutor::class.java)
            val messenger = mock(BinaryMessenger::class.java)
            `when`(engine.dartExecutor).thenReturn(dartExecutor)
            `when`(dartExecutor.binaryMessenger).thenReturn(messenger)

            bridge.register(engine)
            assertEquals(1, queuedTasks.size)

            // Detach before the queued maintenance runnable executes.
            bridge.detach()
            queuedTasks[0].run()

            assertTrue(
                "detached generation must abort queued startup pruning without touching disk",
                staleOrphan.exists(),
            )
        } finally {
            cacheDir.deleteRecursively()
        }
    }
}
