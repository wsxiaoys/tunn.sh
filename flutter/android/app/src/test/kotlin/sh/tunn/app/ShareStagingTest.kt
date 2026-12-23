package sh.tunn.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.io.File
import java.io.InputStream
import java.io.OutputStream
import java.nio.file.Files

class ShareStagingTest {

    @Test
    fun isWithinBatchRootAcceptsABatchDirectoryAndRejectsTraversal() {
        val tempParent = Files.createTempDirectory("share-staging-parent-").toFile()
        try {
            val root = File(tempParent, "shared_incoming").apply { mkdirs() }
            assertTrue(ShareStaging.isWithinBatchRoot(root, File(root, "batch")))
            assertFalse(ShareStaging.isWithinBatchRoot(root, File(root, "..")))
            assertFalse(ShareStaging.isWithinBatchRoot(root, File(File(root, ".."), "escape")))
            assertFalse(ShareStaging.isWithinBatchRoot(root, File(tempParent, "shared_incoming-sibling")))
            assertFalse(ShareStaging.isWithinBatchRoot(root, File(root.parentFile, "other")))
        } finally {
            tempParent.deleteRecursively()
        }
    }

    @Test
    fun sanitizeFileNameCannotEscapeTheBatchDirectory() {
        val batchDir = Files.createTempDirectory("share-staging-batch-").toFile()
        try {
            val crafted = listOf(
                "../evil.txt",
                "..\\..\\evil.txt",
                "..",
                ".",
                "",
                "\u0000",
                "a/b\\c.txt",
                "\n..\t",
            )
            for ((index, raw) in crafted.withIndex()) {
                val sanitized = ShareStaging.sanitizeFileName(raw, index = index, mimeType = null)
                assertFalse("sanitized name must not contain '/': $sanitized", sanitized.contains('/'))
                assertFalse("sanitized name must not contain '\\': $sanitized", sanitized.contains('\\'))
                val resolved = File(batchDir, sanitized)
                assertTrue(
                    "expected sanitized name '$sanitized' (from '$raw') to stay inside batchDir",
                    ShareStaging.isWithinBatchRoot(batchDir, resolved),
                )
            }
        } finally {
            batchDir.deleteRecursively()
        }
    }

    @Test
    fun sanitizeFileNameFallsBackToAGeneratedNameForDotAndEmptyNames() {
        assertEquals("shared_1", ShareStaging.sanitizeFileName("..", index = 0, mimeType = null))
        assertEquals("shared_2", ShareStaging.sanitizeFileName(".", index = 1, mimeType = null))
        assertEquals("shared_3", ShareStaging.sanitizeFileName("", index = 2, mimeType = null))
        assertEquals("shared_4", ShareStaging.sanitizeFileName("...", index = 3, mimeType = null))
    }

    @Test
    fun sanitizeFileNameReplacesInternalControlWhitespace() {
        assertEquals(
            "report_2026_final.pdf",
            ShareStaging.sanitizeFileName("report\n\t2026\r\nfinal.pdf", index = 0, mimeType = null),
        )
    }

    @Test
    fun sanitizeFileNameTruncatesToMaxFilenameLengthAndKeepsTheExtension() {
        val longStem = "a".repeat(200)
        val sanitized = ShareStaging.sanitizeFileName("$longStem.png", index = 0, mimeType = null)
        assertTrue(sanitized.length <= ShareStaging.MAX_FILENAME_LENGTH)
        assertEquals(ShareStaging.MAX_FILENAME_LENGTH, sanitized.length)
        assertTrue(sanitized.endsWith(".png"))

        val maxPreservedExt = "x".repeat(11)
        val withMaxPreservedExt = ShareStaging.sanitizeFileName("$longStem.$maxPreservedExt", index = 0, mimeType = null)
        assertEquals(ShareStaging.MAX_FILENAME_LENGTH, withMaxPreservedExt.length)
        assertTrue(withMaxPreservedExt.endsWith(".$maxPreservedExt"))

        val longExt = "x".repeat(12)
        val withLongExt = ShareStaging.sanitizeFileName("$longStem.$longExt", index = 0, mimeType = null)
        assertEquals(ShareStaging.MAX_FILENAME_LENGTH, withLongExt.length)
        assertFalse(withLongExt.endsWith(".$longExt"))
    }

    @Test
    fun copyBoundedRefusesAStreamThatExceedsTheCap() {
        val overOut = ByteArrayOutputStream()
        assertNull(ShareStaging.copyBounded(ByteArrayInputStream(ByteArray(9)), overOut, maxBytes = 8))

        val exactOut = ByteArrayOutputStream()
        assertEquals(8L, ShareStaging.copyBounded(ByteArrayInputStream(ByteArray(8)), exactOut, maxBytes = 8))
        assertEquals(8, exactOut.size())

        assertEquals(100L * 1024L * 1024L, ShareStaging.MAX_FILE_BYTES)

        val discardOut = object : OutputStream() {
            override fun write(b: Int) {}
            override fun write(b: ByteArray, off: Int, len: Int) {}
        }
        class ZeroStream(private var remaining: Long) : InputStream() {
            override fun read(): Int {
                if (remaining <= 0L) return -1
                remaining--
                return 0
            }

            override fun read(b: ByteArray, off: Int, len: Int): Int {
                if (remaining <= 0L) return -1
                val n = minOf(remaining, len.toLong()).toInt()
                remaining -= n
                return n
            }
        }

        assertNull(ShareStaging.copyBounded(ZeroStream(ShareStaging.MAX_FILE_BYTES + 1L), discardOut))
        assertEquals(
            ShareStaging.MAX_FILE_BYTES,
            ShareStaging.copyBounded(ZeroStream(ShareStaging.MAX_FILE_BYTES), discardOut),
        )
    }

    @Test
    fun deduplicateFileNameYieldsDistinctNamesForRepeats() {
        val used = HashSet<String>()
        assertEquals("a.txt", ShareStaging.deduplicateFileName("a.txt", used))
        assertEquals("a_2.txt", ShareStaging.deduplicateFileName("a.txt", used))
        assertEquals("a_3.txt", ShareStaging.deduplicateFileName("a.txt", used))
        assertEquals("A_4.TXT", ShareStaging.deduplicateFileName("A.TXT", used))
        assertEquals("readme", ShareStaging.deduplicateFileName("readme", used))
        assertEquals("readme_2", ShareStaging.deduplicateFileName("readme", used))
    }
}
