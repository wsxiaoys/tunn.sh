package sh.tunn.app

import android.webkit.MimeTypeMap
import java.io.File
import java.io.InputStream
import java.io.OutputStream
import java.util.Locale

internal object ShareStaging {
    const val COPY_BUFFER_BYTES = 64 * 1024
    const val MAX_FILE_BYTES = 100L * 1024L * 1024L // 100 MiB
    const val MAX_FILENAME_LENGTH = 120
    const val ORPHAN_BATCH_MAX_AGE_MS = 24L * 60L * 60L * 1000L // 24 hours

    /**
     * True when [target] resolves inside [root]; the containment check that guards
     * cleanup of a batch directory.
     */
    fun isWithinBatchRoot(root: File, target: File): Boolean =
        target.canonicalPath.startsWith(root.canonicalPath + File.separator)

    /**
     * Removes orphaned staging entries directly under [root] whose last
     * modification timestamp is strictly older than [maxAgeMs], preserving any
     * entry whose name is in [excludingBatchIds], verifying containment via
     * [isWithinBatchRoot], and conservatively skipping entries whose
     * `lastModified()` timestamp cannot be read (`<= 0L`).
     */
    fun pruneStaleBatches(
        root: File,
        maxAgeMs: Long = ORPHAN_BATCH_MAX_AGE_MS,
        excludingBatchIds: Set<String> = emptySet(),
        nowMs: Long = System.currentTimeMillis(),
    ) {
        if (!root.exists() || !root.isDirectory) {
            return
        }
        val children = root.listFiles() ?: return
        for (child in children) {
            if (child.name in excludingBatchIds) {
                continue
            }
            val withinRoot = runCatching { isWithinBatchRoot(root, child) }.getOrDefault(false)
            if (!withinRoot) {
                continue
            }
            val modifiedMs = runCatching { child.lastModified() }.getOrDefault(0L)
            if (modifiedMs <= 0L) {
                continue
            }
            if (nowMs - modifiedMs > maxAgeMs) {
                runCatching { child.deleteRecursively() }
            }
        }
    }

    /**
     * Copies [input] to [dest] but abandons the copy (null) once more than [maxBytes]
     * would be written.
     */
    fun copyBounded(input: InputStream, dest: OutputStream, maxBytes: Long = MAX_FILE_BYTES): Long? {
        val buffer = ByteArray(COPY_BUFFER_BYTES)
        var total = 0L
        while (true) {
            val read = input.read(buffer)
            if (read <= 0) break
            total += read
            if (total > maxBytes) {
                return null
            }
            dest.write(buffer, 0, read)
        }
        dest.flush()
        return total
    }

    fun defaultFileName(index: Int, mimeType: String?): String {
        val ext = mimeType?.let { MimeTypeMap.getSingleton().getExtensionFromMimeType(it) }
            ?.takeIf { it.isNotBlank() }
        return if (ext != null) {
            "shared_${index + 1}.$ext"
        } else {
            "shared_${index + 1}"
        }
    }

    fun sanitizeFileName(raw: String, index: Int, mimeType: String?): String {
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

    fun deduplicateFileName(candidate: String, usedNames: MutableSet<String>): String {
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
}
