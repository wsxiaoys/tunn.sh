package sh.tunn.app

import android.app.Activity
import android.content.ContentResolver
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.provider.OpenableColumns
import android.webkit.MimeTypeMap
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.BinaryMessenger
import java.io.File
import java.io.FileOutputStream
import java.net.URI
import java.util.Locale
import java.util.UUID
import java.util.concurrent.ExecutorService
import java.util.concurrent.Executors

/**
 * Bridges incoming Android Share Intents (`ACTION_SEND` / `ACTION_SEND_MULTIPLE`)
 * to Flutter over Pigeon's `TunnShareHostApi` and `TunnShareEventApi`.
 *
 * Shared `content://` URIs are copied on a background executor into
 * `<cacheDir>/shared_incoming/<batchId>/` so Flutter can read them safely after
 * the transient URI read permission expires.
 */
class TunnShareBridge internal constructor(
    private val appContext: Context,
    private val mainHandler: Handler = Handler(Looper.getMainLooper()),
    private val executorFactory: () -> ExecutorService = {
        Executors.newSingleThreadExecutor { runnable ->
            Thread(runnable, "tunn-share-io").apply { isDaemon = true }
        }
    },
    private val nowMs: () -> Long = { System.currentTimeMillis() },
) :
    IncomingSharesStreamHandler(),
    TunnShareHostApi {

    constructor(activity: Activity) : this(appContext = activity.applicationContext)

    private val executorLock = Any()
    private var ioExecutor: ExecutorService? = null

    private val stateLock = Any()
    private var detachGeneration: Long = 0L
    private var eventSink: PigeonEventSink<BridgeSharePayload>? = null
    private var pendingPayload: BridgeSharePayload? = null
    private val activeStagingBatchIds = HashSet<String>()

    private var binaryMessenger: BinaryMessenger? = null
    private var eventChannel: IncomingSharesEventChannel? = null

    private fun isDetached(generation: Long): Boolean = synchronized(stateLock) {
        detachGeneration != generation
    }

    private fun deleteBatchDirSync(batchId: String) {
        if (!BATCH_ID_REGEX.matches(batchId)) {
            return
        }
        runCatching {
            val root = File(appContext.cacheDir, SHARED_INCOMING_DIR)
            val target = File(root, batchId)
            if (target.exists() && ShareStaging.isWithinBatchRoot(root, target)) {
                target.deleteRecursively()
            }
        }
    }

    private fun submitIoTask(task: () -> Unit) = synchronized(executorLock) {
        val existing = ioExecutor
        val executor = if (existing != null && !existing.isShutdown) {
            existing
        } else {
            executorFactory().also { ioExecutor = it }
        }
        executor.execute(task)
    }

    private fun shutdownIoExecutor() = synchronized(executorLock) {
        val current = ioExecutor
        ioExecutor = null
        current?.shutdown()
    }

    private fun detachBindings() {
        eventChannel?.setStreamHandler(null)
        eventChannel = null
        binaryMessenger?.let { TunnShareHostApi.setUp(it, null) }
        binaryMessenger = null
        synchronized(stateLock) {
            eventSink = null
        }
    }

    fun register(flutterEngine: FlutterEngine) {
        detachBindings()
        val messenger = flutterEngine.dartExecutor.binaryMessenger
        binaryMessenger = messenger
        eventChannel = IncomingSharesStreamHandler.register(
            messenger = messenger,
            streamHandler = this,
        )
        TunnShareHostApi.setUp(messenger, this)
        scheduleStartupMaintenance()
    }

    private fun scheduleStartupMaintenance() {
        val generation = synchronized(stateLock) { detachGeneration }
        submitIoTask {
            val excludedBatchIds = synchronized(stateLock) {
                if (detachGeneration != generation) {
                    return@submitIoTask
                }
                buildSet {
                    pendingPayload?.batchId?.let(::add)
                    addAll(activeStagingBatchIds)
                }
            }
            runCatching {
                ShareStaging.pruneStaleBatches(
                    root = File(appContext.cacheDir, SHARED_INCOMING_DIR),
                    maxAgeMs = ShareStaging.ORPHAN_BATCH_MAX_AGE_MS,
                    excludingBatchIds = excludedBatchIds,
                    nowMs = nowMs(),
                )
            }
        }
    }

    fun detach() {
        detachBindings()
        val stalePending = synchronized(stateLock) {
            detachGeneration++
            val existing = pendingPayload
            pendingPayload = null
            eventSink = null
            activeStagingBatchIds.clear()
            existing
        }
        if (stalePending != null && stalePending.attachments.isNotEmpty()) {
            cleanupShareBatch(stalePending.batchId)
        }
        shutdownIoExecutor()
    }

    override fun onListen(p0: Any?, sink: PigeonEventSink<BridgeSharePayload>) {
        synchronized(stateLock) {
            eventSink = sink
        }
    }

    override fun onCancel(p0: Any?) {
        synchronized(stateLock) {
            eventSink = null
        }
    }

    override fun takePendingShare(): BridgeSharePayload? = synchronized(stateLock) {
        val payload = pendingPayload
        pendingPayload = null
        payload
    }

    override fun cleanupShareBatch(batchId: String) {
        if (!BATCH_ID_REGEX.matches(batchId)) {
            return
        }
        submitIoTask {
            deleteBatchDirSync(batchId)
        }
    }

    fun handleIntent(intent: Intent?) {
        if (intent == null) return
        val action = intent.action ?: return
        if (action != Intent.ACTION_SEND && action != Intent.ACTION_SEND_MULTIPLE) {
            return
        }
        if (intent.getBooleanExtra(EXTRA_SHARE_CONSUMED, false)) {
            return
        }
        intent.putExtra(EXTRA_SHARE_CONSUMED, true)

        val rawText = intent.getCharSequenceExtra(Intent.EXTRA_TEXT)?.toString()
        val rawSubject = intent.getCharSequenceExtra(Intent.EXTRA_SUBJECT)?.toString()
        val intentMimeType = intent.type?.takeIf { it.isNotBlank() && !it.contains('*') }
        val uris = extractUris(intent, action)

        val (sharedText, sharedUrl) = classifyTextAndUrl(rawText, rawSubject)
        if (sharedText == null && sharedUrl == null && uris.isEmpty()) {
            return
        }

        val batchId = UUID.randomUUID().toString()
        if (uris.isEmpty()) {
            val generation = synchronized(stateLock) { detachGeneration }
            deliverPayload(
                BridgeSharePayload(
                    batchId = batchId,
                    sharedText = sharedText,
                    sharedUrl = sharedUrl,
                    attachments = emptyList(),
                ),
                generation = generation,
            )
            return
        }

        val generation = synchronized(stateLock) {
            activeStagingBatchIds.add(batchId)
            detachGeneration
        }

        submitIoTask {
            if (isDetached(generation)) {
                synchronized(stateLock) { activeStagingBatchIds.remove(batchId) }
                return@submitIoTask
            }
            var handedOffToDeliver = false
            try {
                val batchDir = File(File(appContext.cacheDir, SHARED_INCOMING_DIR), batchId)
                val attachments = copyUrisToBatch(
                    uris = uris,
                    batchDir = batchDir,
                    fallbackMimeType = intentMimeType,
                    shouldAbort = { isDetached(generation) },
                )
                if (isDetached(generation)) {
                    deleteBatchDirSync(batchId)
                    return@submitIoTask
                }
                if (sharedText == null && sharedUrl == null && attachments.isEmpty()) {
                    deleteBatchDirSync(batchId)
                    return@submitIoTask
                }
                handedOffToDeliver = true
                deliverPayload(
                    BridgeSharePayload(
                        batchId = batchId,
                        sharedText = sharedText,
                        sharedUrl = sharedUrl,
                        attachments = attachments,
                    ),
                    generation = generation,
                )
            } finally {
                if (!handedOffToDeliver) {
                    synchronized(stateLock) { activeStagingBatchIds.remove(batchId) }
                }
            }
        }
    }

    private fun deliverPayload(payload: BridgeSharePayload, generation: Long) {
        mainHandler.post {
            var isStale = false
            var sink: PigeonEventSink<BridgeSharePayload>? = null
            var replaced: BridgeSharePayload? = null
            synchronized(stateLock) {
                activeStagingBatchIds.remove(payload.batchId)
                if (detachGeneration != generation) {
                    isStale = true
                } else {
                    sink = eventSink
                    if (sink == null) {
                        replaced = pendingPayload
                        pendingPayload = payload
                    }
                }
            }
            val activeSink = sink
            val superseded = replaced
            when {
                isStale -> {
                    if (payload.attachments.isNotEmpty()) {
                        deleteBatchDirSync(payload.batchId)
                    }
                }
                activeSink != null -> {
                    activeSink.success(payload)
                }
                superseded != null && superseded.attachments.isNotEmpty() -> {
                    if (isDetached(generation)) {
                        deleteBatchDirSync(superseded.batchId)
                    } else {
                        cleanupShareBatch(superseded.batchId)
                    }
                }
            }
        }
    }

    private fun extractUris(intent: Intent, action: String): List<Uri> {
        val collected = LinkedHashSet<Uri>()
        when (action) {
            Intent.ACTION_SEND -> {
                val single: Uri? = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
                    intent.getParcelableExtra(Intent.EXTRA_STREAM, Uri::class.java)
                } else {
                    @Suppress("DEPRECATION")
                    intent.getParcelableExtra(Intent.EXTRA_STREAM)
                }
                if (single != null) {
                    collected.add(single)
                }
            }
            Intent.ACTION_SEND_MULTIPLE -> {
                val multiple: ArrayList<Uri>? = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
                    intent.getParcelableArrayListExtra(Intent.EXTRA_STREAM, Uri::class.java)
                } else {
                    @Suppress("DEPRECATION")
                    intent.getParcelableArrayListExtra(Intent.EXTRA_STREAM)
                }
                if (multiple != null) {
                    collected.addAll(multiple)
                }
            }
        }

        if (collected.isEmpty()) {
            val clipData = intent.clipData
            if (clipData != null) {
                for (i in 0 until clipData.itemCount) {
                    val uri = clipData.getItemAt(i)?.uri
                    if (uri != null) {
                        collected.add(uri)
                    }
                }
            }
        }

        return collected.filter(::isAllowedShareUri).take(MAX_ATTACHMENTS)
    }

    private fun isAllowedShareUri(uri: Uri): Boolean =
        uri.scheme.equals(ContentResolver.SCHEME_CONTENT, ignoreCase = true)

    internal fun copyUrisToBatch(
        uris: List<Uri>,
        batchDir: File,
        fallbackMimeType: String?,
        shouldAbort: () -> Boolean = { false },
    ): List<BridgeSharedAttachment> {
        if (!batchDir.exists() && !batchDir.mkdirs()) {
            return emptyList()
        }
        val resolver = appContext.contentResolver
        val usedNames = HashSet<String>()
        val results = ArrayList<BridgeSharedAttachment>(uris.size)

        for ((index, uri) in uris.withIndex()) {
            if (shouldAbort()) {
                break
            }
            var stagedFile: File? = null
            val attachment = runCatching {
                val resolvedMime = resolver.getType(uri)?.takeIf { it.isNotBlank() }
                    ?: fallbackMimeType
                val rawName = resolveDisplayName(uri)
                    ?: ShareStaging.defaultFileName(index, resolvedMime)
                val safeName = ShareStaging.deduplicateFileName(
                    ShareStaging.sanitizeFileName(rawName, index, resolvedMime),
                    usedNames,
                )
                val destFile = File(batchDir, safeName)
                if (!ShareStaging.isWithinBatchRoot(batchDir, destFile)) {
                    return@runCatching null
                }
                stagedFile = destFile
                val copiedBytes = copyStreamBounded(uri, destFile) ?: run {
                    runCatching { destFile.delete() }
                    return@runCatching null
                }
                val finalMime = resolvedMime ?: guessMimeTypeFromName(safeName)
                val isImage = isImageMimeOrName(finalMime, safeName)
                BridgeSharedAttachment(
                    id = UUID.randomUUID().toString(),
                    fileName = safeName,
                    localPath = destFile.absolutePath,
                    sizeBytes = copiedBytes,
                    mimeType = finalMime,
                    isImage = isImage,
                )
            }.onFailure {
                stagedFile?.let { file -> runCatching { file.delete() } }
            }.getOrNull()

            if (attachment != null) {
                results.add(attachment)
            }
        }
        if (results.isEmpty()) {
            runCatching { batchDir.deleteRecursively() }
        }
        return results
    }

    private fun copyStreamBounded(uri: Uri, destFile: File): Long? {
        if (!isAllowedShareUri(uri)) return null
        val input = appContext.contentResolver.openInputStream(uri) ?: return null
        return input.use { src ->
            FileOutputStream(destFile).use { dst ->
                ShareStaging.copyBounded(src, dst)
            }
        }
    }

    private fun resolveDisplayName(uri: Uri): String? {
        runCatching {
            appContext.contentResolver.query(
                uri,
                arrayOf(OpenableColumns.DISPLAY_NAME),
                null,
                null,
                null,
            )?.use { cursor ->
                if (cursor.moveToFirst()) {
                    val colIndex = cursor.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                    if (colIndex >= 0) {
                        val name = cursor.getString(colIndex)?.trim()
                        if (!name.isNullOrEmpty()) {
                            return name
                        }
                    }
                }
            }
        }
        return uri.lastPathSegment?.substringAfterLast('/')?.trim()?.takeIf { it.isNotEmpty() }
    }

    private fun guessMimeTypeFromName(fileName: String): String? {
        val ext = fileName.substringAfterLast('.', "").lowercase(Locale.US)
        if (ext.isEmpty()) return null
        return MimeTypeMap.getSingleton()?.getMimeTypeFromExtension(ext)
    }

    private fun isImageMimeOrName(mimeType: String?, fileName: String): Boolean {
        if (mimeType != null && mimeType.lowercase(Locale.US).startsWith("image/")) {
            return true
        }
        val ext = fileName.substringAfterLast('.', "").lowercase(Locale.US)
        return ext in IMAGE_EXTENSIONS
    }

    companion object {
        private const val SHARED_INCOMING_DIR = "shared_incoming"
        private const val EXTRA_SHARE_CONSUMED = "sh.tunn.app.SHARE_CONSUMED"
        internal const val MAX_ATTACHMENTS = 10
        private val BATCH_ID_REGEX = Regex("^[a-zA-Z0-9_-]{1,64}$")
        private val IMAGE_EXTENSIONS = setOf(
            "png", "jpg", "jpeg", "gif", "webp", "heic", "heif", "bmp", "svg", "avif", "tif", "tiff",
        )

        /**
         * Classifies incoming `Intent.EXTRA_TEXT` and `Intent.EXTRA_SUBJECT`
         * into `(sharedText, sharedUrl)`, preserving `rawSubject` as a title
         * when both extras are present (for example, Android browsers sharing
         * a page title in `EXTRA_SUBJECT` and its URL in `EXTRA_TEXT`).
         */
        internal fun classifyTextAndUrl(
            rawText: String?,
            rawSubject: String?,
        ): Pair<String?, String?> {
            val trimmedText = rawText?.trim()?.takeIf { it.isNotEmpty() }
            val trimmedSubject = rawSubject?.trim()?.takeIf { it.isNotEmpty() }
            if (trimmedText == null && trimmedSubject == null) {
                return Pair(null, null)
            }
            if (trimmedText == null) {
                return if (isSingleHttpUrl(trimmedSubject!!)) {
                    Pair(null, trimmedSubject)
                } else {
                    Pair(trimmedSubject, null)
                }
            }
            if (trimmedSubject == null) {
                return if (isSingleHttpUrl(trimmedText)) {
                    Pair(null, trimmedText)
                } else {
                    Pair(trimmedText, null)
                }
            }
            if (isSingleHttpUrl(trimmedText)) {
                return if (trimmedSubject == trimmedText) {
                    Pair(null, trimmedText)
                } else {
                    Pair(trimmedSubject, trimmedText)
                }
            }
            if (isSingleHttpUrl(trimmedSubject)) {
                return Pair(trimmedText, trimmedSubject)
            }
            if (trimmedText == trimmedSubject || trimmedText.startsWith(trimmedSubject)) {
                return Pair(trimmedText, null)
            }
            return Pair("$trimmedSubject\n$trimmedText", null)
        }

        internal fun isSingleHttpUrl(value: String): Boolean {
            if (value.any { it.isWhitespace() }) return false
            val parsed = runCatching { URI(value) }.getOrNull() ?: return false
            val scheme = parsed.scheme?.lowercase(Locale.US) ?: return false
            if (scheme != "http" && scheme != "https") return false
            return !parsed.host.isNullOrBlank() || !parsed.rawAuthority.isNullOrBlank()
        }
    }
}
