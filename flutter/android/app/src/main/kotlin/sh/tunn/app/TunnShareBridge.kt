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
class TunnShareBridge(activity: Activity) :
    IncomingSharesStreamHandler(),
    TunnShareHostApi {

    private val appContext: Context = activity.applicationContext
    private val mainHandler = Handler(Looper.getMainLooper())
    private val ioExecutor: ExecutorService = Executors.newSingleThreadExecutor { runnable ->
        Thread(runnable, "tunn-share-io").apply { isDaemon = true }
    }

    private var binaryMessenger: BinaryMessenger? = null
    private var eventChannel: IncomingSharesEventChannel? = null
    private var eventSink: PigeonEventSink<BridgeSharePayload>? = null
    private var pendingPayload: BridgeSharePayload? = null

    fun register(flutterEngine: FlutterEngine) {
        detach()
        val messenger = flutterEngine.dartExecutor.binaryMessenger
        binaryMessenger = messenger
        eventChannel = IncomingSharesStreamHandler.register(
            messenger = messenger,
            streamHandler = this,
        )
        TunnShareHostApi.setUp(messenger, this)
    }

    fun detach() {
        eventChannel?.setStreamHandler(null)
        eventChannel = null
        binaryMessenger?.let { TunnShareHostApi.setUp(it, null) }
        binaryMessenger = null
        eventSink = null
    }

    override fun onListen(p0: Any?, sink: PigeonEventSink<BridgeSharePayload>) {
        eventSink = sink
    }

    override fun onCancel(p0: Any?) {
        eventSink = null
    }

    override fun takePendingShare(): BridgeSharePayload? {
        val payload = pendingPayload
        pendingPayload = null
        return payload
    }

    override fun cleanupShareBatch(batchId: String) {
        if (!BATCH_ID_REGEX.matches(batchId)) {
            return
        }
        ioExecutor.execute {
            runCatching {
                val root = File(appContext.cacheDir, SHARED_INCOMING_DIR)
                val target = File(root, batchId)
                if (target.exists() && target.canonicalPath.startsWith(root.canonicalPath + File.separator)) {
                    target.deleteRecursively()
                }
            }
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
            deliverPayload(
                BridgeSharePayload(
                    batchId = batchId,
                    sharedText = sharedText,
                    sharedUrl = sharedUrl,
                    attachments = emptyList(),
                )
            )
            return
        }

        ioExecutor.execute {
            val batchDir = File(File(appContext.cacheDir, SHARED_INCOMING_DIR), batchId)
            val attachments = copyUrisToBatch(uris, batchDir, intentMimeType)
            if (sharedText == null && sharedUrl == null && attachments.isEmpty()) {
                runCatching { batchDir.deleteRecursively() }
                return@execute
            }
            deliverPayload(
                BridgeSharePayload(
                    batchId = batchId,
                    sharedText = sharedText,
                    sharedUrl = sharedUrl,
                    attachments = attachments,
                )
            )
        }
    }

    private fun deliverPayload(payload: BridgeSharePayload) {
        mainHandler.post {
            val sink = eventSink
            if (sink != null) {
                sink.success(payload)
            } else {
                pendingPayload = payload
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

    private fun classifyTextAndUrl(
        rawText: String?,
        rawSubject: String?,
    ): Pair<String?, String?> {
        val trimmedText = rawText?.trim()?.takeIf { it.isNotEmpty() }
        val trimmedSubject = rawSubject?.trim()?.takeIf { it.isNotEmpty() }
        val candidate = trimmedText ?: trimmedSubject ?: return Pair(null, null)

        if (isSingleHttpUrl(candidate)) {
            return Pair(null, candidate)
        }
        return Pair(candidate, null)
    }

    private fun isSingleHttpUrl(value: String): Boolean {
        if (value.any { it.isWhitespace() }) return false
        val parsed = runCatching { Uri.parse(value) }.getOrNull() ?: return false
        val scheme = parsed.scheme?.lowercase(Locale.US) ?: return false
        if (scheme != "http" && scheme != "https") return false
        return !parsed.host.isNullOrBlank()
    }

    private fun copyUrisToBatch(
        uris: List<Uri>,
        batchDir: File,
        fallbackMimeType: String?,
    ): List<BridgeSharedAttachment> {
        if (!batchDir.exists() && !batchDir.mkdirs()) {
            return emptyList()
        }
        val resolver = appContext.contentResolver
        val usedNames = HashSet<String>()
        val results = ArrayList<BridgeSharedAttachment>(uris.size)

        for ((index, uri) in uris.withIndex()) {
            val attachment = runCatching {
                val resolvedMime = resolver.getType(uri)?.takeIf { it.isNotBlank() }
                    ?: fallbackMimeType
                val rawName = resolveDisplayName(uri)
                    ?: defaultFileName(index, resolvedMime)
                val safeName = deduplicateFileName(
                    sanitizeFileName(rawName, index, resolvedMime),
                    usedNames,
                )
                val destFile = File(batchDir, safeName)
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
            }.getOrNull()

            if (attachment != null) {
                results.add(attachment)
            }
        }
        return results
    }

    private fun copyStreamBounded(uri: Uri, destFile: File): Long? {
        if (!isAllowedShareUri(uri)) return null
        val input = appContext.contentResolver.openInputStream(uri) ?: return null
        return input.use { src ->
            FileOutputStream(destFile).use { dst ->
                val buffer = ByteArray(COPY_BUFFER_BYTES)
                var total = 0L
                while (true) {
                    val read = src.read(buffer)
                    if (read <= 0) break
                    total += read
                    if (total > MAX_FILE_BYTES) {
                        return null
                    }
                    dst.write(buffer, 0, read)
                }
                dst.flush()
                total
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

    private fun defaultFileName(index: Int, mimeType: String?): String {
        val ext = mimeType?.let { MimeTypeMap.getSingleton().getExtensionFromMimeType(it) }
            ?.takeIf { it.isNotBlank() }
        return if (ext != null) {
            "shared_${index + 1}.$ext"
        } else {
            "shared_${index + 1}"
        }
    }

    private fun sanitizeFileName(raw: String, index: Int, mimeType: String?): String {
        val stripped = raw
            .replace('/', '_')
            .replace('\\', '_')
            .replace("\u0000", "")
            .trim()
            .trimStart('.')
        val cleaned = stripped.replace(Regex("[\\r\\n\\t]+"), "_")
        if (cleaned.isEmpty() || cleaned == "." || cleaned == "..") {
            return defaultFileName(index, mimeType)
        }
        return if (cleaned.length > MAX_FILENAME_LENGTH) {
            val dot = cleaned.lastIndexOf('.')
            if (dot > 0 && cleaned.length - dot <= 12) {
                val ext = cleaned.substring(dot)
                cleaned.substring(0, MAX_FILENAME_LENGTH - ext.length) + ext
            } else {
                cleaned.substring(0, MAX_FILENAME_LENGTH)
            }
        } else {
            cleaned
        }
    }

    private fun deduplicateFileName(candidate: String, usedNames: MutableSet<String>): String {
        val lower = candidate.lowercase(Locale.US)
        if (usedNames.add(lower)) {
            return candidate
        }
        val dot = candidate.lastIndexOf('.')
        val stem = if (dot > 0) candidate.substring(0, dot) else candidate
        val ext = if (dot > 0) candidate.substring(dot) else ""
        var counter = 2
        while (true) {
            val next = "${stem}_$counter$ext"
            if (usedNames.add(next.lowercase(Locale.US))) {
                return next
            }
            counter++
        }
    }

    private fun guessMimeTypeFromName(fileName: String): String? {
        val ext = fileName.substringAfterLast('.', "").lowercase(Locale.US)
        if (ext.isEmpty()) return null
        return MimeTypeMap.getSingleton().getMimeTypeFromExtension(ext)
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
        private const val COPY_BUFFER_BYTES = 64 * 1024
        private const val MAX_FILE_BYTES = 100L * 1024L * 1024L // 100 MiB
        private const val MAX_ATTACHMENTS = 20
        private const val MAX_FILENAME_LENGTH = 120
        private val BATCH_ID_REGEX = Regex("^[a-zA-Z0-9_-]{1,64}$")
        private val IMAGE_EXTENSIONS = setOf(
            "png", "jpg", "jpeg", "gif", "webp", "heic", "heif", "bmp", "svg", "avif", "tif", "tiff",
        )
    }
}
