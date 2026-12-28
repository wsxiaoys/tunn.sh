package sh.tunn.app

import android.os.Build
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyInfo
import android.security.keystore.KeyProperties
import android.security.keystore.StrongBoxUnavailableException
import androidx.annotation.RequiresApi
import org.bouncycastle.asn1.sec.SECNamedCurves
import org.bouncycastle.util.encoders.Base64
import java.io.ByteArrayOutputStream
import java.math.BigInteger
import java.security.AlgorithmParameters
import java.security.InvalidAlgorithmParameterException
import java.security.KeyFactory
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.MessageDigest
import java.security.PrivateKey
import java.security.ProviderException
import java.security.Signature
import java.security.interfaces.ECPublicKey
import java.security.spec.ECGenParameterSpec
import java.security.spec.ECParameterSpec
import java.security.spec.ECPoint
import java.security.spec.ECPublicKeySpec
import java.util.UUID
import javax.crypto.KeyAgreement

/**
 * Typed exception surfaced by [HardwareKeyStore] across [TunnKeyBridge],
 * [TunnHardwareLibtunnCallbacks], and [PushAlertCrypto]. Error codes mirror
 * Apple's `HardwareKeyStoreError` for cross-platform Dart handling.
 */
class HardwareKeyStoreException(
    val code: String,
    override val message: String,
    cause: Throwable? = null,
) : Exception(message, cause) {
    companion object {
        const val CODE_UNSUPPORTED = "hardware_unsupported"
        const val CODE_INVALID_KEY_ID = "invalid_key_id"
        const val CODE_INVALID_PUBLIC_KEY = "invalid_public_key"
        const val CODE_INVALID_SIGNATURE = "invalid_signature"
        const val CODE_KEY_NOT_FOUND = "key_not_found"
        const val CODE_KEYSTORE_ERROR = "keystore_error"
        const val CODE_CRYPTO_ERROR = "crypto_error"

        fun unsupported(detail: String, cause: Throwable? = null) =
            HardwareKeyStoreException(CODE_UNSUPPORTED, detail, cause)

        fun invalidKeyId(detail: String) =
            HardwareKeyStoreException(CODE_INVALID_KEY_ID, detail)

        fun invalidPublicKey(detail: String, cause: Throwable? = null) =
            HardwareKeyStoreException(CODE_INVALID_PUBLIC_KEY, detail, cause)

        fun invalidSignature(detail: String) =
            HardwareKeyStoreException(CODE_INVALID_SIGNATURE, detail)

        fun keyNotFound(keyId: String) =
            HardwareKeyStoreException(CODE_KEY_NOT_FOUND, "Hardware key not found: $keyId")

        fun keystoreError(detail: String, cause: Throwable? = null) =
            HardwareKeyStoreException(CODE_KEYSTORE_ERROR, detail, cause)

        fun cryptoError(detail: String, cause: Throwable? = null) =
            HardwareKeyStoreException(CODE_CRYPTO_ERROR, detail, cause)
    }
}

/**
 * Pure hardware key metadata returned by [HardwareKeyStore] and mapped to
 * Pigeon's [HardwareKeyInfo] in [TunnKeyBridge].
 */
data class HardwareKeyRecord(
    val keyId: String,
    val publicKeyOpenSSH: String,
    val fingerprintSha256: String,
    val backing: String,
    val publicKeyUncompressed: ByteArray,
) {
    override fun equals(other: Any?): Boolean {
        if (this === other) return true
        if (other !is HardwareKeyRecord) return false
        return keyId == other.keyId &&
            publicKeyOpenSSH == other.publicKeyOpenSSH &&
            fingerprintSha256 == other.fingerprintSha256 &&
            backing == other.backing &&
            publicKeyUncompressed.contentEquals(other.publicKeyUncompressed)
    }

    override fun hashCode(): Int {
        var result = keyId.hashCode()
        result = 31 * result + publicKeyOpenSSH.hashCode()
        result = 31 * result + fingerprintSha256.hashCode()
        result = 31 * result + backing.hashCode()
        result = 31 * result + publicKeyUncompressed.contentHashCode()
        return result
    }
}

/**
 * Surface consumed by [TunnKeyBridge] so unit tests can substitute a fake
 * without touching `AndroidKeyStore`.
 */
internal interface HardwareKeyStoreApi {
    fun isHardwareKeySupported(): Boolean
    fun generateHardwareKey(keyId: String): HardwareKeyRecord
    fun getHardwarePublicKey(keyId: String): HardwareKeyRecord?
    fun signHardwareKey(keyId: String, payload: ByteArray): ByteArray
    fun ecdhHardwareKey(keyId: String, peerUncompressedPub65: ByteArray): ByteArray
    fun deleteHardwareKey(keyId: String)
}

/**
 * Low-level hardware keystore operations abstracted behind an internal
 * interface so JVM unit tests can exercise StrongBox -> TEE fallback,
 * software-only fail-closed rejection, API < 31 gating, and real JCA P-256
 * signing/ECDH without an Android device.
 */
internal interface HardwareKeyStoreBackend {
    data class GeneratedKey(
        val publicKeyUncompressed: ByteArray,
        val securityLevel: Int,
    )

    data class StoredPublicKey(
        val publicKeyUncompressed: ByteArray,
        val securityLevel: Int,
    )

    fun apiLevel(): Int

    /**
     * Generates a P-256 (`secp256r1`) key with `PURPOSE_SIGN | PURPOSE_AGREE_KEY`
     * and `DIGEST_SHA256` at [alias]. When [strongBox] is `true`, requests
     * StrongBox hardware backing and throws [StrongBoxUnavailableException] (or
     * provider/parameter exception) if StrongBox is unavailable.
     */
    fun generateP256Key(alias: String, strongBox: Boolean): GeneratedKey

    fun loadPublicKey(alias: String): StoredPublicKey?

    fun signSha256Ecdsa(alias: String, payload: ByteArray): ByteArray?

    fun agreeEcdh(alias: String, peerPublicKey: ECPublicKey): ByteArray?

    fun deleteKey(alias: String)
}

/**
 * Manages non-exportable NIST P-256 keys inside `AndroidKeyStore` on Android
 * 12+ (API 31+, where `KeyProperties.PURPOSE_AGREE_KEY` is supported).
 *
 * - Prefers StrongBox (`backing = "strongbox"`), falling back to TEE
 *   (`backing = "tee"`) when StrongBox is unavailable.
 * - Verifies `KeyInfo.getSecurityLevel()` is `SECURITY_LEVEL_STRONGBOX` or
 *   `SECURITY_LEVEL_TRUSTED_ENVIRONMENT` and fails closed (deleting any
 *   software-only key) otherwise.
 * - On API < 31, `isHardwareKeySupported()` returns `false` cleanly so Flutter
 *   falls back to software `ssh-ed25519`.
 *
 * Canonical ABI contract (matching `flutter/pigeons/key_bridge.dart` and
 * `cmd/libtunn`'s `tunn_set_hardware_signer_callback` /
 * `tunn_set_hardware_ecdh_callback` from T-124):
 * - [signHardwareKey] hashes `payload` with SHA-256 and signs with NIST P-256
 *   ECDSA, returning a canonical ASN.1 DER X9.62 signature
 *   (`SEQUENCE { INTEGER r, INTEGER s }`).
 * - [ecdhHardwareKey] validates the 65-byte uncompressed SEC1 peer public key
 *   (`0x04 || X(32) || Y(32)`) on NIST P-256 and returns the 32-byte raw ECDH
 *   shared secret (X coordinate).
 */
object HardwareKeyStore : HardwareKeyStoreApi {
    const val BACKING_STRONGBOX = "strongbox"
    const val BACKING_TEE = "tee"
    const val ALIAS_PREFIX = "sh.tunn.hwkey."
    const val MAX_KEY_ID_UTF8_BYTES = 256

    const val MIN_HARDWARE_KEY_API = Build.VERSION_CODES.S // API 31

    const val P256_COORDINATE_BYTE_LENGTH = 32
    const val P256_UNCOMPRESSED_PUBLIC_KEY_BYTE_LENGTH = 65
    const val P256_SHARED_SECRET_BYTE_LENGTH = 32
    const val P256_RAW_SIGNATURE_BYTE_LENGTH = 64
    const val P256_MAX_DER_SIGNATURE_BYTE_LENGTH = 128

    // Security level constants matching android.security.keystore.KeyProperties
    // (duplicated here as plain ints so JVM unit tests on JDK 17 do not depend
    // on Android stub constants).
    internal const val SECURITY_LEVEL_TRUSTED_ENVIRONMENT = 1
    internal const val SECURITY_LEVEL_STRONGBOX = 2

    private const val SSH_KEY_TYPE_ECDSA_P256 = "ecdsa-sha2-nistp256"
    private const val SSH_CURVE_NAME_P256 = "nistp256"

    /**
     * NIST P-256 curve group order N in big-endian bytes:
     * `0xFFFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632551`.
     */
    val P256_GROUP_ORDER_BYTES: ByteArray = byteArrayOf(
        0xFF.toByte(), 0xFF.toByte(), 0xFF.toByte(), 0xFF.toByte(),
        0x00, 0x00, 0x00, 0x00,
        0xFF.toByte(), 0xFF.toByte(), 0xFF.toByte(), 0xFF.toByte(),
        0xFF.toByte(), 0xFF.toByte(), 0xFF.toByte(), 0xFF.toByte(),
        0xBC.toByte(), 0xE6.toByte(), 0xFA.toByte(), 0xAD.toByte(),
        0xA7.toByte(), 0x17, 0x9E.toByte(), 0x84.toByte(),
        0xF3.toByte(), 0xB9.toByte(), 0xCA.toByte(), 0xC2.toByte(),
        0xFC.toByte(), 0x63, 0x25, 0x51,
    )

    private val p256CurveParams by lazy {
        SECNamedCurves.getByName("secp256r1")
    }

    private val p256JcaParameterSpec: ECParameterSpec by lazy {
        AlgorithmParameters.getInstance("EC").run {
            init(ECGenParameterSpec("secp256r1"))
            getParameterSpec(ECParameterSpec::class.java)
        }
    }

    private val defaultBackend: HardwareKeyStoreBackend = AndroidKeyStoreBackend

    @Volatile
    internal var backend: HardwareKeyStoreBackend = defaultBackend

    private val probeLock = Any()

    @Volatile
    private var cachedSupported: Boolean? = null

    internal fun resetForTesting() {
        synchronized(probeLock) {
            backend = defaultBackend
            cachedSupported = null
        }
    }

    // MARK: - Availability

    /**
     * Returns `true` only on Android API 31+ when StrongBox or TEE-backed
     * NIST P-256 key generation (`PURPOSE_SIGN | PURPOSE_AGREE_KEY`) succeeds
     * and `KeyInfo.getSecurityLevel()` confirms genuine hardware backing.
     *
     * Never throws: returns `false` cleanly on API < 31, emulators without
     * hardware KeyMint/Keymaster, or software-only keystores.
     */
    override fun isHardwareKeySupported(): Boolean {
        val currentBackend = backend
        if (currentBackend.apiLevel() < MIN_HARDWARE_KEY_API) {
            return false
        }
        if (cachedSupported == true) {
            return true
        }
        synchronized(probeLock) {
            if (cachedSupported == true) {
                return true
            }
            val probeAlias = "${ALIAS_PREFIX}probe.${UUID.randomUUID()}"
            return try {
                val generated = generateStrongBoxOrTee(currentBackend, probeAlias)
                val backing = backingForSecurityLevel(generated.securityLevel)
                if (backing != null) {
                    cachedSupported = true
                    true
                } else {
                    false
                }
            } catch (_: Throwable) {
                false
            } finally {
                runCatching { currentBackend.deleteKey(probeAlias) }
            }
        }
    }

    // MARK: - Key Lifecycle

    /**
     * Generates a new non-exportable NIST P-256 hardware key at [keyId],
     * replacing any pre-existing key with the same [keyId].
     */
    override fun generateHardwareKey(keyId: String): HardwareKeyRecord {
        val alias = keystoreAlias(keyId)
        val currentBackend = backend
        requireSupportedApi(currentBackend)

        // Replace any stale key for this keyId before generating a fresh key.
        runCatching { currentBackend.deleteKey(alias) }

        val generated = try {
            generateStrongBoxOrTee(currentBackend, alias)
        } catch (e: HardwareKeyStoreException) {
            runCatching { currentBackend.deleteKey(alias) }
            throw e
        } catch (e: Throwable) {
            runCatching { currentBackend.deleteKey(alias) }
            throw HardwareKeyStoreException.keystoreError(
                "Failed to generate Android Keystore P-256 key: ${e.message ?: e.javaClass.simpleName}",
                e,
            )
        }

        val backing = backingForSecurityLevel(generated.securityLevel)
        if (backing == null) {
            runCatching { currentBackend.deleteKey(alias) }
            throw HardwareKeyStoreException.unsupported(
                "Android Keystore key is not hardware-backed (securityLevel=${generated.securityLevel}).",
            )
        }

        val (openSSH, fingerprint) = try {
            formatOpenSSHP256PublicKey(generated.publicKeyUncompressed)
        } catch (e: Throwable) {
            runCatching { currentBackend.deleteKey(alias) }
            throw e
        }

        return HardwareKeyRecord(
            keyId = keyId,
            publicKeyOpenSSH = openSSH,
            fingerprintSha256 = fingerprint,
            backing = backing,
            publicKeyUncompressed = generated.publicKeyUncompressed.copyOf(),
        )
    }

    /**
     * Looks up an existing hardware key by [keyId] and returns its public key
     * metadata, or `null` if absent (or on API < 31).
     */
    override fun getHardwarePublicKey(keyId: String): HardwareKeyRecord? {
        val alias = keystoreAlias(keyId)
        val currentBackend = backend
        if (currentBackend.apiLevel() < MIN_HARDWARE_KEY_API) {
            return null
        }

        val stored = try {
            currentBackend.loadPublicKey(alias)
        } catch (e: HardwareKeyStoreException) {
            throw e
        } catch (e: Throwable) {
            throw HardwareKeyStoreException.keystoreError(
                "Failed to load Android Keystore key: ${e.message ?: e.javaClass.simpleName}",
                e,
            )
        } ?: return null

        val backing = backingForSecurityLevel(stored.securityLevel)
            ?: throw HardwareKeyStoreException.unsupported(
                "Android Keystore key is not hardware-backed (securityLevel=${stored.securityLevel}).",
            )

        val (openSSH, fingerprint) = formatOpenSSHP256PublicKey(stored.publicKeyUncompressed)
        return HardwareKeyRecord(
            keyId = keyId,
            publicKeyOpenSSH = openSSH,
            fingerprintSha256 = fingerprint,
            backing = backing,
            publicKeyUncompressed = stored.publicKeyUncompressed.copyOf(),
        )
    }

    /**
     * Deletes the hardware key identified by [keyId]. Idempotent when absent
     * or on API < 31.
     */
    override fun deleteHardwareKey(keyId: String) {
        val alias = keystoreAlias(keyId)
        val currentBackend = backend
        if (currentBackend.apiLevel() < MIN_HARDWARE_KEY_API) {
            return
        }
        try {
            currentBackend.deleteKey(alias)
        } catch (e: HardwareKeyStoreException) {
            throw e
        } catch (e: Throwable) {
            throw HardwareKeyStoreException.keystoreError(
                "Failed to delete Android Keystore key: ${e.message ?: e.javaClass.simpleName}",
                e,
            )
        }
    }

    // MARK: - Signing & ECDH

    /**
     * Hashes [payload] with SHA-256 and signs it with the hardware P-256 key
     * identified by [keyId], returning a verified canonical ASN.1 DER X9.62
     * signature (`SEQUENCE { INTEGER r, INTEGER s }`).
     */
    override fun signHardwareKey(keyId: String, payload: ByteArray): ByteArray {
        val alias = keystoreAlias(keyId)
        val currentBackend = backend
        requireSupportedApi(currentBackend)

        val stored = try {
            currentBackend.loadPublicKey(alias)
        } catch (e: HardwareKeyStoreException) {
            throw e
        } catch (e: Throwable) {
            throw HardwareKeyStoreException.keystoreError(
                "Failed to inspect Android Keystore key: ${e.message ?: e.javaClass.simpleName}",
                e,
            )
        } ?: throw HardwareKeyStoreException.keyNotFound(keyId)

        if (backingForSecurityLevel(stored.securityLevel) == null) {
            throw HardwareKeyStoreException.unsupported(
                "Refusing to sign with non-hardware-backed key (securityLevel=${stored.securityLevel}).",
            )
        }

        val rawDer = try {
            currentBackend.signSha256Ecdsa(alias, payload)
        } catch (e: HardwareKeyStoreException) {
            throw e
        } catch (e: Throwable) {
            throw HardwareKeyStoreException.cryptoError(
                "Hardware ECDSA signing failed: ${e.message ?: e.javaClass.simpleName}",
                e,
            )
        } ?: throw HardwareKeyStoreException.keyNotFound(keyId)

        return canonicalizeECDSAP256SignatureDER(rawDer)
    }

    /**
     * Computes a 32-byte raw NIST P-256 ECDH shared secret (X coordinate)
     * against [peerUncompressedPub65] (`0x04 || X(32) || Y(32)`).
     */
    override fun ecdhHardwareKey(keyId: String, peerUncompressedPub65: ByteArray): ByteArray {
        val alias = keystoreAlias(keyId)
        val currentBackend = backend
        requireSupportedApi(currentBackend)

        val peerPublicKey = uncompressed65ToJcaPublicKey(peerUncompressedPub65)

        val stored = try {
            currentBackend.loadPublicKey(alias)
        } catch (e: HardwareKeyStoreException) {
            throw e
        } catch (e: Throwable) {
            throw HardwareKeyStoreException.keystoreError(
                "Failed to inspect Android Keystore key: ${e.message ?: e.javaClass.simpleName}",
                e,
            )
        } ?: throw HardwareKeyStoreException.keyNotFound(keyId)

        if (backingForSecurityLevel(stored.securityLevel) == null) {
            throw HardwareKeyStoreException.unsupported(
                "Refusing ECDH with non-hardware-backed key (securityLevel=${stored.securityLevel}).",
            )
        }

        val shared = try {
            currentBackend.agreeEcdh(alias, peerPublicKey)
        } catch (e: HardwareKeyStoreException) {
            throw e
        } catch (e: Throwable) {
            throw HardwareKeyStoreException.cryptoError(
                "Hardware P-256 ECDH failed: ${e.message ?: e.javaClass.simpleName}",
                e,
            )
        } ?: throw HardwareKeyStoreException.keyNotFound(keyId)

        if (shared.size != P256_SHARED_SECRET_BYTE_LENGTH || isAllZeroBytes(shared)) {
            shared.fill(0)
            throw HardwareKeyStoreException.cryptoError(
                "Unexpected P-256 ECDH shared secret (length=${shared.size}).",
            )
        }
        return shared
    }

    // MARK: - OpenSSH & Signature Encoding Helpers (Pure / Unit-Testable)

    /**
     * Validates [keyId] and returns its namespaced AndroidKeyStore alias.
     */
    fun keystoreAlias(keyId: String): String {
        if (keyId.isEmpty()) {
            throw HardwareKeyStoreException.invalidKeyId("Hardware keyId must not be empty.")
        }
        val utf8 = keyId.toByteArray(Charsets.UTF_8)
        if (utf8.size > MAX_KEY_ID_UTF8_BYTES) {
            throw HardwareKeyStoreException.invalidKeyId(
                "Hardware keyId exceeds $MAX_KEY_ID_UTF8_BYTES bytes.",
            )
        }
        if (utf8.any { it == 0.toByte() }) {
            throw HardwareKeyStoreException.invalidKeyId(
                "Hardware keyId must not contain NUL bytes.",
            )
        }
        return ALIAS_PREFIX + keyId
    }

    /**
     * Encodes an [ECPoint] on NIST P-256 as a validated 65-byte uncompressed
     * SEC1 point (`0x04 || X(32) || Y(32)`).
     */
    fun ecPointToUncompressed65(point: ECPoint): ByteArray {
        if (point == ECPoint.POINT_INFINITY) {
            throw HardwareKeyStoreException.invalidPublicKey(
                "Public key point must not be point at infinity.",
            )
        }
        val x = bigIntegerToFixed32(point.affineX)
        val y = bigIntegerToFixed32(point.affineY)
        val out = ByteArray(P256_UNCOMPRESSED_PUBLIC_KEY_BYTE_LENGTH)
        out[0] = 0x04
        System.arraycopy(x, 0, out, 1, P256_COORDINATE_BYTE_LENGTH)
        System.arraycopy(y, 0, out, 1 + P256_COORDINATE_BYTE_LENGTH, P256_COORDINATE_BYTE_LENGTH)
        validateUncompressedP256PublicKey(out)
        return out
    }

    /**
     * Validates a 65-byte uncompressed SEC1 NIST P-256 public key
     * (`0x04 || X(32) || Y(32)`) on the `secp256r1` curve.
     */
    fun validateUncompressedP256PublicKey(raw: ByteArray) {
        if (raw.size != P256_UNCOMPRESSED_PUBLIC_KEY_BYTE_LENGTH || raw[0] != 0x04.toByte()) {
            throw HardwareKeyStoreException.invalidPublicKey(
                "Expected 65-byte uncompressed SEC1 NIST P-256 public key (0x04 || X || Y).",
            )
        }
        val point = try {
            p256CurveParams.curve.decodePoint(raw)
        } catch (e: Throwable) {
            throw HardwareKeyStoreException.invalidPublicKey(
                "Public key point is not on NIST P-256 curve.",
                e,
            )
        }
        if (point == null || point.isInfinity || !point.isValid) {
            throw HardwareKeyStoreException.invalidPublicKey(
                "Public key point is not on NIST P-256 curve.",
            )
        }
    }

    /**
     * Converts a validated 65-byte uncompressed SEC1 NIST P-256 public key
     * into a JCA [ECPublicKey].
     */
    fun uncompressed65ToJcaPublicKey(raw: ByteArray): ECPublicKey {
        validateUncompressedP256PublicKey(raw)
        val x = BigInteger(1, raw.copyOfRange(1, 1 + P256_COORDINATE_BYTE_LENGTH))
        val y = BigInteger(
            1,
            raw.copyOfRange(1 + P256_COORDINATE_BYTE_LENGTH, P256_UNCOMPRESSED_PUBLIC_KEY_BYTE_LENGTH),
        )
        return try {
            val spec = ECPublicKeySpec(ECPoint(x, y), p256JcaParameterSpec)
            KeyFactory.getInstance("EC").generatePublic(spec) as ECPublicKey
        } catch (e: Throwable) {
            throw HardwareKeyStoreException.invalidPublicKey(
                "Failed to import peer NIST P-256 public key.",
                e,
            )
        }
    }

    /**
     * Formats a 65-byte uncompressed SEC1 NIST P-256 public key into canonical
     * OpenSSH `ecdsa-sha2-nistp256 <base64>` and `SHA256:<unpadded-base64>`
     * fingerprint (matching `golang.org/x/crypto/ssh` and RFC 5656).
     */
    fun formatOpenSSHP256PublicKey(uncompressedPub65: ByteArray): Pair<String, String> {
        validateUncompressedP256PublicKey(uncompressedPub65)

        val keyTypeBytes = SSH_KEY_TYPE_ECDSA_P256.toByteArray(Charsets.US_ASCII)
        val curveNameBytes = SSH_CURVE_NAME_P256.toByteArray(Charsets.US_ASCII)
        val blobOut = ByteArrayOutputStream(
            4 + keyTypeBytes.size + 4 + curveNameBytes.size + 4 + P256_UNCOMPRESSED_PUBLIC_KEY_BYTE_LENGTH,
        )
        appendSSHString(blobOut, keyTypeBytes)
        appendSSHString(blobOut, curveNameBytes)
        appendSSHString(blobOut, uncompressedPub65)
        val blob = blobOut.toByteArray()

        val publicKeyOpenSSH = "$SSH_KEY_TYPE_ECDSA_P256 ${Base64.toBase64String(blob)}"
        val digest = MessageDigest.getInstance("SHA-256").digest(blob)
        val fpB64 = Base64.toBase64String(digest).trimEnd('=')
        return publicKeyOpenSSH to "SHA256:$fpB64"
    }

    /**
     * Strictly decodes an ASN.1 DER X9.62 ECDSA-P256 signature
     * (`SEQUENCE { INTEGER r, INTEGER s }`), rejecting non-canonical DER,
     * trailing bytes, negative integers, or components outside `0 < r, s < N`.
     * Returns `(r, s)` as fixed 32-byte big-endian arrays.
     */
    fun parseECDSAP256SignatureDER(der: ByteArray): Pair<ByteArray, ByteArray> {
        if (der.isEmpty() || der.size > P256_MAX_DER_SIGNATURE_BYTE_LENGTH) {
            throw HardwareKeyStoreException.invalidSignature(
                "Invalid ASN.1 DER signature length: ${der.size}",
            )
        }
        val cursor = IntArray(1)
        if (der[cursor[0]] != 0x30.toByte()) {
            throw HardwareKeyStoreException.invalidSignature(
                "Expected ASN.1 SEQUENCE tag (0x30).",
            )
        }
        cursor[0] += 1
        val seqLen = readDERShortLength(der, cursor)
        if (cursor[0] + seqLen != der.size) {
            throw HardwareKeyStoreException.invalidSignature(
                "ASN.1 SEQUENCE length does not match input length.",
            )
        }

        val r = readDERPositiveP256Integer(der, cursor, der.size)
        val s = readDERPositiveP256Integer(der, cursor, der.size)
        if (cursor[0] != der.size) {
            throw HardwareKeyStoreException.invalidSignature(
                "Unexpected trailing bytes in ASN.1 DER signature.",
            )
        }
        return r to s
    }

    /**
     * Encodes fixed 32-byte big-endian `(r, s)` into canonical ASN.1 DER X9.62
     * (`SEQUENCE { INTEGER r, INTEGER s }`), enforcing `0 < r, s < N`.
     */
    fun encodeECDSAP256SignatureDER(r: ByteArray, s: ByteArray): ByteArray {
        if (r.size != P256_COORDINATE_BYTE_LENGTH || s.size != P256_COORDINATE_BYTE_LENGTH) {
            throw HardwareKeyStoreException.invalidSignature(
                "ECDSA P-256 r and s must each be 32 bytes.",
            )
        }
        if (!isValidP256Scalar(r) || !isValidP256Scalar(s)) {
            throw HardwareKeyStoreException.invalidSignature(
                "ECDSA P-256 signature component out of range (0, N).",
            )
        }

        val rEncoded = encodeDERUnsignedInteger(r)
        val sEncoded = encodeDERUnsignedInteger(s)
        val bodyLen = rEncoded.size + sEncoded.size
        if (bodyLen >= 0x80) {
            throw HardwareKeyStoreException.invalidSignature(
                "DER SEQUENCE body unexpectedly exceeded 127 bytes.",
            )
        }

        val out = ByteArray(2 + bodyLen)
        out[0] = 0x30
        out[1] = bodyLen.toByte()
        System.arraycopy(rEncoded, 0, out, 2, rEncoded.size)
        System.arraycopy(sEncoded, 0, out, 2 + rEncoded.size, sEncoded.size)
        return out
    }

    /**
     * Validates and canonicalizes an ASN.1 DER X9.62 ECDSA-P256 signature.
     */
    fun canonicalizeECDSAP256SignatureDER(der: ByteArray): ByteArray {
        val (r, s) = parseECDSAP256SignatureDER(der)
        return encodeECDSAP256SignatureDER(r, s)
    }

    /**
     * Converts an ASN.1 DER X9.62 ECDSA-P256 signature into raw 64-byte
     * big-endian `r(32) || s(32)` format.
     */
    fun derSignatureToRawRS(der: ByteArray): ByteArray {
        val (r, s) = parseECDSAP256SignatureDER(der)
        val raw = ByteArray(P256_RAW_SIGNATURE_BYTE_LENGTH)
        System.arraycopy(r, 0, raw, 0, P256_COORDINATE_BYTE_LENGTH)
        System.arraycopy(s, 0, raw, P256_COORDINATE_BYTE_LENGTH, P256_COORDINATE_BYTE_LENGTH)
        return raw
    }

    /**
     * Converts a raw 64-byte big-endian `r(32) || s(32)` ECDSA-P256 signature
     * into canonical ASN.1 DER X9.62 (`SEQUENCE { INTEGER r, INTEGER s }`).
     */
    fun rawRSToDERSignature(raw: ByteArray): ByteArray {
        if (raw.size != P256_RAW_SIGNATURE_BYTE_LENGTH) {
            throw HardwareKeyStoreException.invalidSignature(
                "Expected 64-byte raw ECDSA-P256 signature (r || s), got ${raw.size} bytes.",
            )
        }
        val r = raw.copyOfRange(0, P256_COORDINATE_BYTE_LENGTH)
        val s = raw.copyOfRange(P256_COORDINATE_BYTE_LENGTH, P256_RAW_SIGNATURE_BYTE_LENGTH)
        return encodeECDSAP256SignatureDER(r, s)
    }

    // MARK: - Private Helpers

    private fun requireSupportedApi(currentBackend: HardwareKeyStoreBackend) {
        val level = currentBackend.apiLevel()
        if (level < MIN_HARDWARE_KEY_API) {
            throw HardwareKeyStoreException.unsupported(
                "Android hardware P-256 keys require API $MIN_HARDWARE_KEY_API+ (device API $level).",
            )
        }
    }

    private fun generateStrongBoxOrTee(
        currentBackend: HardwareKeyStoreBackend,
        alias: String,
    ): HardwareKeyStoreBackend.GeneratedKey {
        try {
            return currentBackend.generateP256Key(alias = alias, strongBox = true)
        } catch (e: Throwable) {
            if (!isStrongBoxFallbackException(e)) {
                throw e
            }
            // Clear any partial entry before falling back to TEE.
            runCatching { currentBackend.deleteKey(alias) }
            return currentBackend.generateP256Key(alias = alias, strongBox = false)
        }
    }

    internal fun isStrongBoxFallbackException(error: Throwable): Boolean {
        var cur: Throwable? = error
        while (cur != null) {
            if (cur is ProviderException || cur is InvalidAlgorithmParameterException) {
                return true
            }
            // Check StrongBoxUnavailableException by class name too so JVM unit
            // tests work cleanly alongside Android API 28+ runtime.
            if (cur.javaClass.name == "android.security.keystore.StrongBoxUnavailableException") {
                return true
            }
            cur = cur.cause
        }
        return false
    }

    internal fun backingForSecurityLevel(securityLevel: Int): String? = when (securityLevel) {
        SECURITY_LEVEL_STRONGBOX -> BACKING_STRONGBOX
        SECURITY_LEVEL_TRUSTED_ENVIRONMENT -> BACKING_TEE
        else -> null
    }

    private fun bigIntegerToFixed32(value: BigInteger): ByteArray {
        if (value.signum() < 0) {
            throw HardwareKeyStoreException.invalidPublicKey("Negative EC point coordinate.")
        }
        val raw = value.toByteArray()
        val stripped = if (raw.size > 1 && raw[0] == 0.toByte()) {
            raw.copyOfRange(1, raw.size)
        } else {
            raw
        }
        if (stripped.size > P256_COORDINATE_BYTE_LENGTH) {
            throw HardwareKeyStoreException.invalidPublicKey(
                "EC point coordinate exceeds 32 bytes for NIST P-256.",
            )
        }
        val fixed = ByteArray(P256_COORDINATE_BYTE_LENGTH)
        System.arraycopy(stripped, 0, fixed, P256_COORDINATE_BYTE_LENGTH - stripped.size, stripped.size)
        return fixed
    }

    private fun appendSSHString(out: ByteArrayOutputStream, data: ByteArray) {
        val len = data.size
        out.write((len ushr 24) and 0xff)
        out.write((len ushr 16) and 0xff)
        out.write((len ushr 8) and 0xff)
        out.write(len and 0xff)
        out.write(data)
    }

    private fun readDERShortLength(bytes: ByteArray, cursor: IntArray): Int {
        val idx = cursor[0]
        if (idx >= bytes.size) {
            throw HardwareKeyStoreException.invalidSignature("Truncated ASN.1 DER length.")
        }
        val lenByte = bytes[idx].toInt() and 0xff
        cursor[0] = idx + 1
        // P-256 DER signatures are at most 72 bytes, so canonical DER always uses short-form length (< 0x80).
        if ((lenByte and 0x80) != 0) {
            throw HardwareKeyStoreException.invalidSignature(
                "Non-canonical long-form ASN.1 DER length.",
            )
        }
        return lenByte
    }

    private fun readDERPositiveP256Integer(
        bytes: ByteArray,
        cursor: IntArray,
        end: Int,
    ): ByteArray {
        val idx = cursor[0]
        if (idx >= end || bytes[idx] != 0x02.toByte()) {
            throw HardwareKeyStoreException.invalidSignature(
                "Expected ASN.1 INTEGER tag (0x02).",
            )
        }
        cursor[0] = idx + 1
        val len = readDERShortLength(bytes, cursor)
        val start = cursor[0]
        if (len <= 0 || start + len > end) {
            throw HardwareKeyStoreException.invalidSignature("Invalid ASN.1 INTEGER length.")
        }
        cursor[0] = start + len

        val first = bytes[start].toInt() and 0xff
        if ((first and 0x80) != 0) {
            throw HardwareKeyStoreException.invalidSignature(
                "Negative ASN.1 INTEGER in ECDSA signature.",
            )
        }

        // Enforce minimal DER integer encoding: a leading 0x00 is only valid if
        // length > 1 and the following byte has its high bit (0x80) set.
        val magStart: Int
        val magLen: Int
        if (first == 0x00) {
            if (len <= 1 || ((bytes[start + 1].toInt() and 0x80) == 0)) {
                throw HardwareKeyStoreException.invalidSignature(
                    "Non-canonical leading zero in ASN.1 INTEGER.",
                )
            }
            magStart = start + 1
            magLen = len - 1
        } else {
            magStart = start
            magLen = len
        }

        if (magLen > P256_COORDINATE_BYTE_LENGTH) {
            throw HardwareKeyStoreException.invalidSignature(
                "ASN.1 INTEGER exceeds 32 bytes for NIST P-256.",
            )
        }

        val fixed = ByteArray(P256_COORDINATE_BYTE_LENGTH)
        System.arraycopy(bytes, magStart, fixed, P256_COORDINATE_BYTE_LENGTH - magLen, magLen)
        if (!isValidP256Scalar(fixed)) {
            throw HardwareKeyStoreException.invalidSignature(
                "ECDSA P-256 signature component out of range (0, N).",
            )
        }
        return fixed
    }

    private fun encodeDERUnsignedInteger(fixed32: ByteArray): ByteArray {
        var start = 0
        while (start < fixed32.size - 1 && fixed32[start] == 0.toByte()) {
            start += 1
        }
        val magLen = fixed32.size - start
        val needsZeroPrefix = (fixed32[start].toInt() and 0x80) != 0
        val totalLen = magLen + if (needsZeroPrefix) 1 else 0
        val encoded = ByteArray(2 + totalLen)
        encoded[0] = 0x02
        encoded[1] = totalLen.toByte()
        var offset = 2
        if (needsZeroPrefix) {
            encoded[offset] = 0x00
            offset += 1
        }
        System.arraycopy(fixed32, start, encoded, offset, magLen)
        return encoded
    }

    private fun isValidP256Scalar(bytes: ByteArray): Boolean {
        if (bytes.size != P256_COORDINATE_BYTE_LENGTH) return false
        if (isAllZeroBytes(bytes)) return false
        for (i in 0 until P256_COORDINATE_BYTE_LENGTH) {
            val a = bytes[i].toInt() and 0xff
            val b = P256_GROUP_ORDER_BYTES[i].toInt() and 0xff
            if (a < b) return true
            if (a > b) return false
        }
        // Equal to N is invalid.
        return false
    }

    private fun isAllZeroBytes(bytes: ByteArray): Boolean {
        var acc = 0
        for (b in bytes) {
            acc = acc or (b.toInt() and 0xff)
        }
        return acc == 0
    }
}

/**
 * Production [HardwareKeyStoreBackend] backed by Android's `AndroidKeyStore`.
 * All API 31+ keystore calls are isolated inside [Api31KeyStore] so pre-API 31
 * runtimes never resolve API 31+ symbols.
 */
private object AndroidKeyStoreBackend : HardwareKeyStoreBackend {
    override fun apiLevel(): Int = Build.VERSION.SDK_INT

    override fun generateP256Key(
        alias: String,
        strongBox: Boolean,
    ): HardwareKeyStoreBackend.GeneratedKey {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.S) {
            throw HardwareKeyStoreException.unsupported(
                "Android hardware P-256 keys require API 31+.",
            )
        }
        return Api31KeyStore.generateP256Key(alias, strongBox)
    }

    override fun loadPublicKey(alias: String): HardwareKeyStoreBackend.StoredPublicKey? {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.S) return null
        return Api31KeyStore.loadPublicKey(alias)
    }

    override fun signSha256Ecdsa(alias: String, payload: ByteArray): ByteArray? {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.S) {
            throw HardwareKeyStoreException.unsupported(
                "Android hardware P-256 keys require API 31+.",
            )
        }
        return Api31KeyStore.signSha256Ecdsa(alias, payload)
    }

    override fun agreeEcdh(alias: String, peerPublicKey: ECPublicKey): ByteArray? {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.S) {
            throw HardwareKeyStoreException.unsupported(
                "Android hardware P-256 keys require API 31+.",
            )
        }
        return Api31KeyStore.agreeEcdh(alias, peerPublicKey)
    }

    override fun deleteKey(alias: String) {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.S) return
        Api31KeyStore.deleteKey(alias)
    }

    @RequiresApi(Build.VERSION_CODES.S)
    private object Api31KeyStore {
        private const val ANDROID_KEYSTORE = "AndroidKeyStore"

        private fun openKeyStore(): KeyStore =
            KeyStore.getInstance(ANDROID_KEYSTORE).apply { load(null) }

        fun generateP256Key(
            alias: String,
            strongBox: Boolean,
        ): HardwareKeyStoreBackend.GeneratedKey {
            val generator = KeyPairGenerator.getInstance(
                KeyProperties.KEY_ALGORITHM_EC,
                ANDROID_KEYSTORE,
            )
            val purposes = KeyProperties.PURPOSE_SIGN or KeyProperties.PURPOSE_AGREE_KEY
            val spec = KeyGenParameterSpec.Builder(alias, purposes)
                .setAlgorithmParameterSpec(ECGenParameterSpec("secp256r1"))
                .setDigests(KeyProperties.DIGEST_SHA256)
                .setUserAuthenticationRequired(false)
                .setIsStrongBoxBacked(strongBox)
                .build()

            val keyPair = try {
                generator.initialize(spec)
                generator.generateKeyPair()
            } catch (e: StrongBoxUnavailableException) {
                throw e
            }

            val ecPublic = keyPair.public as? ECPublicKey
                ?: throw HardwareKeyStoreException.cryptoError(
                    "Generated Android Keystore key is not an ECPublicKey.",
                )
            val uncompressed = HardwareKeyStore.ecPointToUncompressed65(ecPublic.w)
            val securityLevel = readSecurityLevel(keyPair.private)
            return HardwareKeyStoreBackend.GeneratedKey(
                publicKeyUncompressed = uncompressed,
                securityLevel = securityLevel,
            )
        }

        fun loadPublicKey(alias: String): HardwareKeyStoreBackend.StoredPublicKey? {
            val ks = openKeyStore()
            if (!ks.containsAlias(alias)) return null
            val entry = ks.getEntry(alias, null) as? KeyStore.PrivateKeyEntry ?: return null
            val ecPublic = entry.certificate?.publicKey as? ECPublicKey
                ?: throw HardwareKeyStoreException.cryptoError(
                    "Stored Android Keystore key is not an ECPublicKey.",
                )
            val uncompressed = HardwareKeyStore.ecPointToUncompressed65(ecPublic.w)
            val securityLevel = readSecurityLevel(entry.privateKey)
            return HardwareKeyStoreBackend.StoredPublicKey(
                publicKeyUncompressed = uncompressed,
                securityLevel = securityLevel,
            )
        }

        fun signSha256Ecdsa(alias: String, payload: ByteArray): ByteArray? {
            val privateKey = loadPrivateKey(alias) ?: return null
            val signer = Signature.getInstance("SHA256withECDSA")
            signer.initSign(privateKey)
            signer.update(payload)
            return signer.sign()
        }

        fun agreeEcdh(alias: String, peerPublicKey: ECPublicKey): ByteArray? {
            val privateKey = loadPrivateKey(alias) ?: return null
            val agreement = KeyAgreement.getInstance("ECDH", ANDROID_KEYSTORE)
            agreement.init(privateKey)
            agreement.doPhase(peerPublicKey, true)
            return agreement.generateSecret()
        }

        fun deleteKey(alias: String) {
            val ks = openKeyStore()
            if (ks.containsAlias(alias)) {
                ks.deleteEntry(alias)
            }
        }

        private fun loadPrivateKey(alias: String): PrivateKey? {
            val ks = openKeyStore()
            if (!ks.containsAlias(alias)) return null
            val entry = ks.getEntry(alias, null) as? KeyStore.PrivateKeyEntry ?: return null
            return entry.privateKey
        }

        private fun readSecurityLevel(privateKey: PrivateKey): Int {
            val factory = KeyFactory.getInstance(privateKey.algorithm, ANDROID_KEYSTORE)
            val keyInfo = factory.getKeySpec(privateKey, KeyInfo::class.java)
            return keyInfo.securityLevel
        }
    }
}
