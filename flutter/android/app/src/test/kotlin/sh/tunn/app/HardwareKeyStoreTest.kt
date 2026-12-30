package sh.tunn.app

import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.runBlocking
import org.bouncycastle.asn1.sec.SECNamedCurves
import org.bouncycastle.util.encoders.Base64
import org.json.JSONObject
import org.junit.After
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import java.math.BigInteger
import java.security.AlgorithmParameters
import java.security.KeyFactory
import java.security.KeyPair
import java.security.KeyPairGenerator
import java.security.PrivateKey
import java.security.ProviderException
import java.security.Signature
import java.security.interfaces.ECPrivateKey
import java.security.interfaces.ECPublicKey
import java.security.spec.ECGenParameterSpec
import java.security.spec.ECParameterSpec
import java.security.spec.ECPrivateKeySpec
import java.security.spec.ECPublicKeySpec
import java.util.concurrent.atomic.AtomicInteger
import javax.crypto.KeyAgreement

class HardwareKeyStoreTest {

    @After
    fun tearDown() {
        HardwareKeyStore.resetForTesting()
    }

    private fun loadP256Vectors(): JSONObject =
        loadTestFixture("testdata/envelopes/p256_vectors.json")

    private fun p256ParamSpec(): ECParameterSpec =
        AlgorithmParameters.getInstance("EC").run {
            init(ECGenParameterSpec("secp256r1"))
            getParameterSpec(ECParameterSpec::class.java)
        }

    private fun jcaP256PrivateKeyFromScalarHex(scalarHex: String): ECPrivateKey {
        val scalar = BigInteger(1, hexDecode(scalarHex, expectedBytes = 32)!!)
        val spec = ECPrivateKeySpec(scalar, p256ParamSpec())
        return KeyFactory.getInstance("EC").generatePrivate(spec) as ECPrivateKey
    }

    private fun softwareP256Ecdh(privKey: PrivateKey, peerUncompressedPub65: ByteArray): ByteArray {
        val peerPub = HardwareKeyStore.uncompressed65ToJcaPublicKey(peerUncompressedPub65)
        val agreement = KeyAgreement.getInstance("ECDH")
        agreement.init(privKey)
        agreement.doPhase(peerPub, true)
        return agreement.generateSecret()
    }

    private class FakeHardwareKeyStoreBackend(
        var apiLevelValue: Int = HardwareKeyStore.MIN_HARDWARE_KEY_API,
        var strongBoxError: Throwable? = null,
        var strongBoxSecurityLevel: Int = HardwareKeyStore.SECURITY_LEVEL_STRONGBOX,
        var teeSecurityLevel: Int = HardwareKeyStore.SECURITY_LEVEL_TRUSTED_ENVIRONMENT,
    ) : HardwareKeyStoreBackend {
        data class Entry(
            val keyPair: KeyPair,
            val uncompressedPub65: ByteArray,
            val securityLevel: Int,
        )

        val entries = LinkedHashMap<String, Entry>()
        var strongBoxAttempts = 0
        var teeAttempts = 0
        var loadPublicKeyCalls = 0
        var signCryptoExecutions = 0
        var ecdhCryptoExecutions = 0
        var signError: Throwable? = null
        var ecdhError: Throwable? = null
        var ecdhSharedSecretOverride: ByteArray? = null

        fun putStoredKey(alias: String, securityLevel: Int): ByteArray {
            val kpg = KeyPairGenerator.getInstance("EC")
            kpg.initialize(ECGenParameterSpec("secp256r1"))
            val kp = kpg.generateKeyPair()
            val pub65 = HardwareKeyStore.ecPointToUncompressed65((kp.public as ECPublicKey).w)
            entries[alias] = Entry(kp, pub65, securityLevel)
            return pub65
        }

        override fun apiLevel(): Int = apiLevelValue

        override fun generateP256Key(
            alias: String,
            strongBox: Boolean,
        ): HardwareKeyStoreBackend.GeneratedKey {
            if (strongBox) {
                strongBoxAttempts += 1
                strongBoxError?.let { throw it }
            } else {
                teeAttempts += 1
            }
            val secLevel = if (strongBox) strongBoxSecurityLevel else teeSecurityLevel
            val pub65 = putStoredKey(alias, secLevel)
            return HardwareKeyStoreBackend.GeneratedKey(pub65, secLevel)
        }

        override fun loadPublicKey(alias: String): HardwareKeyStoreBackend.StoredPublicKey? {
            loadPublicKeyCalls += 1
            val entry = entries[alias] ?: return null
            return HardwareKeyStoreBackend.StoredPublicKey(
                publicKeyUncompressed = entry.uncompressedPub65.copyOf(),
                securityLevel = entry.securityLevel,
            )
        }

        override fun signSha256Ecdsa(
            alias: String,
            payload: ByteArray,
            validateSecurityLevel: (Int) -> Unit,
        ): ByteArray? {
            signError?.let { throw it }
            val entry = entries[alias] ?: return null
            validateSecurityLevel(entry.securityLevel)
            signCryptoExecutions += 1
            val sig = Signature.getInstance("SHA256withECDSA")
            sig.initSign(entry.keyPair.private)
            sig.update(payload)
            return sig.sign()
        }

        override fun agreeEcdh(
            alias: String,
            peerPublicKey: ECPublicKey,
            validateSecurityLevel: (Int) -> Unit,
        ): ByteArray? {
            ecdhError?.let { throw it }
            val entry = entries[alias] ?: return null
            validateSecurityLevel(entry.securityLevel)
            ecdhCryptoExecutions += 1
            ecdhSharedSecretOverride?.let { return it.copyOf() }
            val ka = KeyAgreement.getInstance("ECDH")
            ka.init(entry.keyPair.private)
            ka.doPhase(peerPublicKey, true)
            return ka.generateSecret()
        }

        override fun deleteKey(alias: String) {
            entries.remove(alias)
        }
    }

    // MARK: - OpenSSH P-256 Encoding & Validation

    @Test
    fun formatOpenSSHP256PublicKeyMatchesT123GoldenVectors() {
        val vectors = loadP256Vectors()
        val identities = vectors.getJSONObject("identities")

        for (name in listOf("recipient_p256", "other_recipient_p256")) {
            val id = identities.getJSONObject(name)
            val pub65 = hexDecode(id.getString("pub_uncompressed"), expectedBytes = 65)!!
            val (sshPub, fp) = HardwareKeyStore.formatOpenSSHP256PublicKey(pub65)
            assertEquals("OpenSSH public key mismatch for $name", id.getString("ssh_pub"), sshPub)
            assertEquals("SHA-256 fingerprint mismatch for $name", id.getString("fingerprint"), fp)
        }
    }

    @Test
    fun validateUncompressedP256PublicKeyRejectsInvalidPoints() {
        val vectors = loadP256Vectors()
        val validPub = hexDecode(
            vectors.getJSONObject("identities").getJSONObject("recipient_p256").getString("pub_uncompressed"),
            expectedBytes = 65,
        )!!
        HardwareKeyStore.validateUncompressedP256PublicKey(validPub)

        val invalidCases = listOf(
            ByteArray(0),
            ByteArray(64) { 0x04 },
            ByteArray(66) { 0x04 },
            validPub.copyOf().apply { this[0] = 0x02 }, // compressed prefix
            validPub.copyOf().apply { this[0] = 0x03 },
            ByteArray(65).apply { this[0] = 0x04 }, // (0, 0) off-curve
            validPub.copyOf().apply { this[64] = (this[64].toInt() xor 0x01).toByte() }, // off-curve y
        )
        for ((idx, candidate) in invalidCases.withIndex()) {
            try {
                HardwareKeyStore.validateUncompressedP256PublicKey(candidate)
                fail("Expected invalid_public_key for case $idx")
            } catch (e: HardwareKeyStoreException) {
                assertEquals("case $idx", HardwareKeyStoreException.CODE_INVALID_PUBLIC_KEY, e.code)
            }
        }
    }

    @Test
    fun keystoreAliasValidatesKeyId() {
        assertEquals("sh.tunn.hwkey.room-1", HardwareKeyStore.keystoreAlias("room-1"))

        for (bad in listOf("", "a\u0000b", "x".repeat(257))) {
            try {
                HardwareKeyStore.keystoreAlias(bad)
                fail("Expected invalid_key_id for '${bad.take(16)}'")
            } catch (e: HardwareKeyStoreException) {
                assertEquals(HardwareKeyStoreException.CODE_INVALID_KEY_ID, e.code)
            }
        }
    }

    // MARK: - ASN.1 DER ECDSA Signature Encoding & Validation

    @Test
    fun derSignatureEncodeParseAndCanonicalizeRoundTrip() {
        // High-bit set (needs 0x00 DER prefix) + leading zeros (trimmed in DER).
        val r = ByteArray(32) { 0x11 }.apply { this[0] = 0x80.toByte() }
        val s = ByteArray(32).apply {
            this[30] = 0x01
            this[31] = 0x23
        }

        val der = HardwareKeyStore.encodeECDSAP256SignatureDER(r, s)
        val (parsedR, parsedS) = HardwareKeyStore.parseECDSAP256SignatureDER(der)
        assertArrayEquals(r, parsedR)
        assertArrayEquals(s, parsedS)

        val canonical = HardwareKeyStore.canonicalizeECDSAP256SignatureDER(der)
        assertArrayEquals(der, canonical)
    }

    @Test
    fun derSignatureRejectsMalformedAndNonCanonicalInputs() {
        val validR = ByteArray(32).apply { this[31] = 0x01 }
        val validS = ByteArray(32).apply { this[31] = 0x02 }
        val validDer = HardwareKeyStore.encodeECDSAP256SignatureDER(validR, validS)

        val invalidDers = listOf(
            ByteArray(0), // empty
            ByteArray(129) { 0x30 }, // exceeds max
            validDer + byteArrayOf(0x00), // trailing byte
            byteArrayOf(0x31, 0x06, 0x02, 0x01, 0x01, 0x02, 0x01, 0x02), // wrong SEQUENCE tag
            byteArrayOf(0x30, 0x81.toByte(), 0x06, 0x02, 0x01, 0x01, 0x02, 0x01, 0x02), // long-form len
            byteArrayOf(0x30, 0x06, 0x02, 0x01, 0x80.toByte(), 0x02, 0x01, 0x02), // negative r
            byteArrayOf(0x30, 0x07, 0x02, 0x02, 0x00, 0x7f, 0x02, 0x01, 0x02), // non-minimal leading zero
            byteArrayOf(0x30, 0x06, 0x02, 0x01, 0x00, 0x02, 0x01, 0x02), // r == 0
            // r == N (curve order)
            byteArrayOf(0x30, 0x26, 0x02, 0x21, 0x00) +
                HardwareKeyStore.P256_GROUP_ORDER_BYTES +
                byteArrayOf(0x02, 0x01, 0x01),
        )

        for ((idx, bad) in invalidDers.withIndex()) {
            try {
                HardwareKeyStore.parseECDSAP256SignatureDER(bad)
                fail("Expected invalid_signature for DER case $idx")
            } catch (e: HardwareKeyStoreException) {
                assertEquals("case $idx", HardwareKeyStoreException.CODE_INVALID_SIGNATURE, e.code)
            }
        }
    }

    // MARK: - API < 31, StrongBox Preferred, TEE Fallback, Software-Only Fail-Closed

    @Test
    fun apiBelow31ReturnsUnsupportedCleanly() {
        val fake = FakeHardwareKeyStoreBackend(apiLevelValue = 30)
        HardwareKeyStore.backend = fake

        assertFalse(HardwareKeyStore.isHardwareKeySupported())
        assertNull(HardwareKeyStore.getHardwarePublicKey("device-key"))
        HardwareKeyStore.deleteHardwareKey("device-key") // safe no-op

        try {
            HardwareKeyStore.generateHardwareKey("device-key")
            fail("Expected hardware_unsupported on API 30")
        } catch (e: HardwareKeyStoreException) {
            assertEquals(HardwareKeyStoreException.CODE_UNSUPPORTED, e.code)
        }
        assertEquals(0, fake.strongBoxAttempts)
        assertEquals(0, fake.teeAttempts)
    }

    @Test
    fun strongBoxPreferredLifecycleSignAndEcdh() {
        val fake = FakeHardwareKeyStoreBackend(apiLevelValue = 33)
        HardwareKeyStore.backend = fake

        assertTrue(HardwareKeyStore.isHardwareKeySupported())
        assertTrue("probe key must be deleted after support check", fake.entries.isEmpty())

        val generated = HardwareKeyStore.generateHardwareKey("room-a")
        assertEquals("room-a", generated.keyId)
        assertEquals(HardwareKeyStore.BACKING_STRONGBOX, generated.backing)
        assertTrue(generated.publicKeyOpenSSH.startsWith("ecdsa-sha2-nistp256 "))
        assertTrue(generated.fingerprintSha256.startsWith("SHA256:"))
        assertEquals(65, generated.publicKeyUncompressed.size)
        assertEquals(0x04.toByte(), generated.publicKeyUncompressed[0])

        val fetched = HardwareKeyStore.getHardwarePublicKey("room-a")
        assertEquals(generated, fetched)

        // Sign and verify with JCA SHA256withECDSA using the exported public key.
        val payload = "ssh-userauth-challenge-bytes".toByteArray(Charsets.UTF_8)
        val derSig = HardwareKeyStore.signHardwareKey("room-a", payload)
        val verifier = Signature.getInstance("SHA256withECDSA")
        verifier.initVerify(HardwareKeyStore.uncompressed65ToJcaPublicKey(generated.publicKeyUncompressed))
        verifier.update(payload)
        assertTrue("JCA signature verification failed", verifier.verify(derSig))

        // ECDH with a peer P-256 keypair must match peer's ECDH result byte-for-byte.
        val peerKpg = KeyPairGenerator.getInstance("EC").apply {
            initialize(ECGenParameterSpec("secp256r1"))
        }
        val peerKp = peerKpg.generateKeyPair()
        val peerPub65 = HardwareKeyStore.ecPointToUncompressed65((peerKp.public as ECPublicKey).w)
        val hwSecret = HardwareKeyStore.ecdhHardwareKey("room-a", peerPub65)
        val peerSecret = softwareP256Ecdh(peerKp.private, generated.publicKeyUncompressed)
        assertEquals(32, hwSecret.size)
        assertArrayEquals(peerSecret, hwSecret)

        // Delete is idempotent.
        HardwareKeyStore.deleteHardwareKey("room-a")
        assertNull(HardwareKeyStore.getHardwarePublicKey("room-a"))
        HardwareKeyStore.deleteHardwareKey("room-a")

        try {
            HardwareKeyStore.signHardwareKey("room-a", payload)
            fail("Expected key_not_found after delete")
        } catch (e: HardwareKeyStoreException) {
            assertEquals(HardwareKeyStoreException.CODE_KEY_NOT_FOUND, e.code)
        }
    }

    @Test
    fun strongBoxUnavailableFallsBackToTee() {
        val fake = FakeHardwareKeyStoreBackend(
            apiLevelValue = 31,
            strongBoxError = ProviderException("StrongBox unavailable on device"),
            teeSecurityLevel = HardwareKeyStore.SECURITY_LEVEL_TRUSTED_ENVIRONMENT,
        )
        HardwareKeyStore.backend = fake

        assertTrue(HardwareKeyStore.isHardwareKeySupported())
        val record = HardwareKeyStore.generateHardwareKey("tee-key")
        assertEquals(HardwareKeyStore.BACKING_TEE, record.backing)
        assertTrue(fake.strongBoxAttempts >= 2)
        assertTrue(fake.teeAttempts >= 2)
        assertEquals(record, HardwareKeyStore.getHardwarePublicKey("tee-key"))
    }

    @Test
    fun softwareOnlyKeystoreFailsClosedAndDeletesKey() {
        val fake = FakeHardwareKeyStoreBackend(
            apiLevelValue = 33,
            strongBoxError = ProviderException("No StrongBox"),
            teeSecurityLevel = 0, // SECURITY_LEVEL_SOFTWARE
        )
        HardwareKeyStore.backend = fake

        assertFalse(HardwareKeyStore.isHardwareKeySupported())
        assertTrue(fake.entries.isEmpty())

        try {
            HardwareKeyStore.generateHardwareKey("soft-key")
            fail("Expected hardware_unsupported when keystore is software-only")
        } catch (e: HardwareKeyStoreException) {
            assertEquals(HardwareKeyStoreException.CODE_UNSUPPORTED, e.code)
        }
        assertTrue("software-only key must be deleted immediately", fake.entries.isEmpty())
    }

    @Test
    fun storedSoftwareOnlyKeyFailsClosedForPublicKeySignAndEcdh() {
        val fake = FakeHardwareKeyStoreBackend(apiLevelValue = 34)
        HardwareKeyStore.backend = fake

        val peerKpg = KeyPairGenerator.getInstance("EC").apply {
            initialize(ECGenParameterSpec("secp256r1"))
        }
        val peerPub65 = HardwareKeyStore.ecPointToUncompressed65(
            (peerKpg.generateKeyPair().public as ECPublicKey).w,
        )
        val payload = "reject-software-key".toByteArray(Charsets.UTF_8)

        for ((keyId, level) in listOf("soft-stored" to 0, "unknown-level" to 99)) {
            fake.putStoredKey(HardwareKeyStore.keystoreAlias(keyId), securityLevel = level)

            try {
                HardwareKeyStore.getHardwarePublicKey(keyId)
                fail("Expected hardware_unsupported on getHardwarePublicKey for level=$level")
            } catch (e: HardwareKeyStoreException) {
                assertEquals(HardwareKeyStoreException.CODE_UNSUPPORTED, e.code)
            }

            fake.loadPublicKeyCalls = 0
            try {
                HardwareKeyStore.signHardwareKey(keyId, payload)
                fail("Expected hardware_unsupported on signHardwareKey for level=$level")
            } catch (e: HardwareKeyStoreException) {
                assertEquals(HardwareKeyStoreException.CODE_UNSUPPORTED, e.code)
            }
            assertEquals("sign must not call loadPublicKey", 0, fake.loadPublicKeyCalls)
            assertEquals("sign must not execute crypto on software-only key", 0, fake.signCryptoExecutions)

            try {
                HardwareKeyStore.ecdhHardwareKey(keyId, peerPub65)
                fail("Expected hardware_unsupported on ecdhHardwareKey for level=$level")
            } catch (e: HardwareKeyStoreException) {
                assertEquals(HardwareKeyStoreException.CODE_UNSUPPORTED, e.code)
            }
            assertEquals("ecdh must not call loadPublicKey", 0, fake.loadPublicKeyCalls)
            assertEquals("ecdh must not execute crypto on software-only key", 0, fake.ecdhCryptoExecutions)

            assertNull(TunnHardwareLibtunnCallbacks.callback.sign(keyId, payload))
            assertNull(TunnHardwareLibtunnCallbacks.callback.ecdh(keyId, peerPub65))
            assertEquals(0, fake.signCryptoExecutions)
            assertEquals(0, fake.ecdhCryptoExecutions)
        }
    }

    @Test
    fun signAndEcdhUseSingleLoadAndPreserveErrorCodes() {
        val fake = FakeHardwareKeyStoreBackend(apiLevelValue = 34)
        HardwareKeyStore.backend = fake
        HardwareKeyStore.generateHardwareKey("single-load")

        val peerKpg = KeyPairGenerator.getInstance("EC").apply {
            initialize(ECGenParameterSpec("secp256r1"))
        }
        val peerPub65 = HardwareKeyStore.ecPointToUncompressed65(
            (peerKpg.generateKeyPair().public as ECPublicKey).w,
        )
        val payload = "single-load-payload".toByteArray(Charsets.UTF_8)

        fake.loadPublicKeyCalls = 0
        HardwareKeyStore.signHardwareKey("single-load", payload)
        HardwareKeyStore.ecdhHardwareKey("single-load", peerPub65)
        assertEquals("sign and ecdh must not call loadPublicKey", 0, fake.loadPublicKeyCalls)
        assertEquals(1, fake.signCryptoExecutions)
        assertEquals(1, fake.ecdhCryptoExecutions)

        // Keystore failures during loadVerifiedPrivateKey stay CODE_KEYSTORE_ERROR; crypto failures map to CODE_CRYPTO_ERROR.
        fake.signError = HardwareKeyStoreException.keystoreError("Simulated keystore inspection failure")
        try {
            HardwareKeyStore.signHardwareKey("single-load", payload)
            fail("Expected keystore_error")
        } catch (e: HardwareKeyStoreException) {
            assertEquals(HardwareKeyStoreException.CODE_KEYSTORE_ERROR, e.code)
        }
        fake.signError = RuntimeException("Simulated JCA signer failure")
        try {
            HardwareKeyStore.signHardwareKey("single-load", payload)
            fail("Expected crypto_error")
        } catch (e: HardwareKeyStoreException) {
            assertEquals(HardwareKeyStoreException.CODE_CRYPTO_ERROR, e.code)
        }
        fake.signError = null

        fake.ecdhError = HardwareKeyStoreException.keystoreError("Simulated keystore inspection failure")
        try {
            HardwareKeyStore.ecdhHardwareKey("single-load", peerPub65)
            fail("Expected keystore_error")
        } catch (e: HardwareKeyStoreException) {
            assertEquals(HardwareKeyStoreException.CODE_KEYSTORE_ERROR, e.code)
        }
        fake.ecdhError = RuntimeException("Simulated JCA ECDH failure")
        try {
            HardwareKeyStore.ecdhHardwareKey("single-load", peerPub65)
            fail("Expected crypto_error")
        } catch (e: HardwareKeyStoreException) {
            assertEquals(HardwareKeyStoreException.CODE_CRYPTO_ERROR, e.code)
        }
        fake.ecdhError = null

        // All-zero ECDH shared secret is rejected fail-closed in both HardwareKeyStore and JNI callback.
        fake.ecdhSharedSecretOverride = ByteArray(HardwareKeyStore.P256_SHARED_SECRET_BYTE_LENGTH)
        assertTrue(HardwareKeyStore.isAllZeroBytes(ByteArray(32)))
        assertFalse(HardwareKeyStore.isAllZeroBytes(ByteArray(32).apply { this[31] = 1 }))
        try {
            HardwareKeyStore.ecdhHardwareKey("single-load", peerPub65)
            fail("Expected crypto_error for all-zero shared secret")
        } catch (e: HardwareKeyStoreException) {
            assertEquals(HardwareKeyStoreException.CODE_CRYPTO_ERROR, e.code)
        }
        assertNull(TunnHardwareLibtunnCallbacks.callback.ecdh("single-load", peerPub65))
    }

    // MARK: - Pigeon TunnKeyBridge

    @Test
    fun tunnKeyBridgeMapsOperationsAndErrors() = runBlocking {
        val fake = FakeHardwareKeyStoreBackend(apiLevelValue = 34)
        HardwareKeyStore.backend = fake
        val bridge = TunnKeyBridge(store = HardwareKeyStore, ioDispatcher = Dispatchers.Unconfined)

        assertTrue(bridge.isHardwareKeySupported())
        val info = bridge.generateHardwareKey("bridge-key")
        assertEquals("bridge-key", info.keyId)
        assertEquals(HardwareKeyStore.BACKING_STRONGBOX, info.backing)
        assertEquals(info.publicKeyOpenSSH, HardwareKeyStore.getHardwarePublicKey("bridge-key")?.publicKeyOpenSSH)

        bridge.deleteHardwareKey("bridge-key")
        assertNull(HardwareKeyStore.getHardwarePublicKey("bridge-key"))

        try {
            bridge.generateHardwareKey("")
            fail("Expected KeyBridgeError")
        } catch (e: KeyBridgeError) {
            assertEquals(HardwareKeyStoreException.CODE_INVALID_KEY_ID, e.code)
        }
    }

    // MARK: - JNI Hardware Callback Bridge

    @Test
    fun libtunnCallbacksDelegateCanonicalDerAndValidateEcdh() {
        val fake = FakeHardwareKeyStoreBackend(apiLevelValue = 34)
        HardwareKeyStore.backend = fake
        val generated = HardwareKeyStore.generateHardwareKey("jni-key")

        val fakeNative = FakeTunnVpnNativeApi()
        assertTrue(TunnHardwareLibtunnCallbacks.register(fakeNative))
        val cb = fakeNative.registeredHardwareCallback
        assertNotNull(cb)
        cb!!

        val payload = "handshake-transcript".toByteArray(Charsets.UTF_8)
        val sig = cb.sign("jni-key", payload)
        assertNotNull(sig)
        val verifier = Signature.getInstance("SHA256withECDSA")
        verifier.initVerify(HardwareKeyStore.uncompressed65ToJcaPublicKey(generated.publicKeyUncompressed))
        verifier.update(payload)
        assertTrue(verifier.verify(sig!!))

        // Fail-closed cases for sign & ecdh callbacks.
        assertNull(cb.sign("", payload))
        assertNull(cb.sign("missing-key", payload))
        assertNull(cb.ecdh("", generated.publicKeyUncompressed))
        assertNull(cb.ecdh("jni-key", ByteArray(32))) // wrong length
        assertNull(cb.ecdh("jni-key", ByteArray(65).apply { this[0] = 0x04 })) // off-curve

        // Valid ECDH through callback.
        val vectors = loadP256Vectors()
        val peerPub = hexDecode(
            vectors.getJSONObject("identities").getJSONObject("recipient_p256").getString("pub_uncompressed"),
            expectedBytes = 65,
        )!!
        val shared = cb.ecdh("jni-key", peerPub)
        assertNotNull(shared)
        assertEquals(32, shared!!.size)
    }

    // MARK: - T-123 Cross-Stack P-256 ECDH Golden Vectors & PushAlertCrypto

    @Test
    fun unwrapDEKP256MatchesT123GoldenVectors() {
        val vectors = loadP256Vectors()
        val recipient = vectors.getJSONObject("identities").getJSONObject("recipient_p256")
        val recipPriv = jcaP256PrivateKeyFromScalarHex(recipient.getString("priv_scalar"))
        val recipPub65 = hexDecode(recipient.getString("pub_uncompressed"), expectedBytes = 65)!!

        val dekWraps = vectors.getJSONArray("dek_wrap_p256")
        assertTrue("expected at least 2 dek_wrap_p256 vectors", dekWraps.length() >= 2)

        for (i in 0 until dekWraps.length()) {
            val vec = dekWraps.getJSONObject(i)
            val name = vec.getString("name")
            val expectedDek = hexDecode(vec.getString("dek"), expectedBytes = 32)!!
            val expectedShared = hexDecode(vec.getString("shared_secret"), expectedBytes = 32)!!
            val wrapped = Base64.decode(vec.getString("wrapped_dek_b64"))
            assertEquals("wrapped DEK length for $name", 125, wrapped.size)

            var observedShared: ByteArray? = null
            val unwrapped = unwrapDEKP256(
                wrapped = wrapped,
                recipientPublicKeyUncompressed = recipPub65,
                ecdh = { ephPub ->
                    val s = softwareP256Ecdh(recipPriv, ephPub)
                    observedShared = s.copyOf()
                    s
                },
            )
            assertNotNull("unwrapDEKP256 returned null for $name", unwrapped)
            assertArrayEquals("shared secret mismatch for $name", expectedShared, observedShared)
            assertArrayEquals("unwrapped DEK mismatch for $name", expectedDek, unwrapped)
        }
    }

    @Test
    fun openAlertDecryptsT123P256ValidAndMixedGoldenVectors() {
        val vectors = loadP256Vectors()
        val identities = vectors.getJSONObject("identities")
        val host = identities.getJSONObject("host")
        val recipP256 = identities.getJSONObject("recipient_p256")
        val recipEd = identities.getJSONObject("recipient_ed25519")

        val recipPriv = jcaP256PrivateKeyFromScalarHex(recipP256.getString("priv_scalar"))
        val recipPub65 = hexDecode(recipP256.getString("pub_uncompressed"), expectedBytes = 65)!!
        val hwDecryptor = P256AlertDecryptor(
            recipientPublicKeyUncompressed = recipPub65,
            ecdh = { ephPub -> softwareP256Ecdh(recipPriv, ephPub) },
        )

        val valid = vectors.getJSONObject("alert_envelope").getJSONArray("valid")
        assertTrue("expected at least 2 valid P-256 alert vectors", valid.length() >= 2)

        for (i in 0 until valid.length()) {
            val vec = valid.getJSONObject(i)
            val name = vec.getString("name")
            val roomId = vec.getString("room_id")
            val nodeName = vec.getString("node_name")
            val keysObj = vec.getJSONObject("keys")
            val keyValues = ArrayList<String>()
            val iter = keysObj.keys()
            while (iter.hasNext()) {
                keyValues.add(keysObj.getString(iter.next()))
            }

            val envelope = PushAlertEnvelope(
                room = roomId,
                node = nodeName,
                id = vec.getString("id"),
                ct = vec.getString("ct"),
                sig = vec.getString("sig"),
                keys = keyValues,
            )

            // Hardware-key-only SharedPushKeychain (empty x25519Priv, non-empty hwKeyId).
            val hwKeychain = SharedPushKeychain(
                x25519Priv = "",
                roomId = roomId,
                nodes = mapOf(nodeName to host.getString("ed25519_pub")),
                hwKeyId = "device-p256",
            )
            val presentation = openAlert(
                envelope = envelope,
                keychain = hwKeychain,
                p256DecryptorProvider = { id -> if (id == "device-p256") hwDecryptor else null },
            )
            assertNotNull("openAlert failed for P-256 vector $name", presentation)
            presentation!!

            val expectedAgent = vec.getJSONObject("expected_agent")
            assertEquals(name, expectedAgent.getString("tab"), presentation.agent.tab)
            assertEquals(name, expectedAgent.getString("state"), presentation.agent.state)
            assertEquals(name, expectedAgent.getString("app"), presentation.agent.app)
            assertEquals(name, expectedAgent.getString("msg"), presentation.agent.msg)
            assertEquals(name, vec.getString("expected_snippet"), presentation.snippet)

            // For mixed-room vector, verify legacy 92-byte X25519 recipient ALSO still decrypts!
            if (name == "mixed_room_ed25519_and_p256") {
                val legacyKeychain = SharedPushKeychain(
                    x25519Priv = recipEd.getString("x25519_priv_unclamped"),
                    roomId = roomId,
                    nodes = mapOf(nodeName to host.getString("ed25519_pub")),
                    hwKeyId = null,
                )
                val legacyPres = openAlert(envelope, legacyKeychain)
                assertEquals("mixed room legacy X25519 presentation mismatch", presentation, legacyPres)
            }
        }
    }

    @Test
    fun openAlertRejectsAllT123P256InvalidGoldenVectors() {
        val vectors = loadP256Vectors()
        val identities = vectors.getJSONObject("identities")
        val host = identities.getJSONObject("host")
        val recipP256 = identities.getJSONObject("recipient_p256")

        val recipPriv = jcaP256PrivateKeyFromScalarHex(recipP256.getString("priv_scalar"))
        val recipPub65 = hexDecode(recipP256.getString("pub_uncompressed"), expectedBytes = 65)!!

        val invalid = vectors.getJSONObject("alert_envelope").getJSONArray("invalid")
        assertTrue("expected at least 8 invalid P-256 alert vectors", invalid.length() >= 8)

        for (i in 0 until invalid.length()) {
            val vec = invalid.getJSONObject(i)
            val name = vec.getString("name")
            val keysObj = vec.getJSONObject("keys")
            val keyValues = ArrayList<String>()
            val iter = keysObj.keys()
            while (iter.hasNext()) {
                keyValues.add(keysObj.getString(iter.next()))
            }

            val envelope = PushAlertEnvelope(
                room = vec.getString("room_id"),
                node = vec.getString("node_name"),
                id = vec.getString("id"),
                ct = vec.getString("ct"),
                sig = vec.getString("sig"),
                keys = keyValues,
            )

            val ecdhCalls = AtomicInteger(0)
            val hwDecryptor = P256AlertDecryptor(
                recipientPublicKeyUncompressed = recipPub65,
                ecdh = { ephPub ->
                    ecdhCalls.incrementAndGet()
                    softwareP256Ecdh(recipPriv, ephPub)
                },
            )
            val keychain = SharedPushKeychain(
                x25519Priv = "",
                roomId = "hazy-gecko-59",
                nodes = mapOf("workstation-a" to host.getString("ed25519_pub")),
                hwKeyId = "device-p256",
            )

            val res = openAlert(
                envelope = envelope,
                keychain = keychain,
                p256DecryptorProvider = { hwDecryptor },
            )
            assertNull("expected null for invalid P-256 vector $name", res)

            if (name in setOf("off_curve_ephemeral_point", "compressed_ephemeral_prefix", "truncated_wrapped_dek")) {
                assertEquals(
                    "ecdh must not be invoked for malformed ephemeral key in $name",
                    0,
                    ecdhCalls.get(),
                )
            }
        }
    }

    @Test
    fun sharedPushKeychainSupportsHwKeyIdOnlyAndMixedJsonRoundTrip() {
        val nodes = mapOf("workstation-a" to "03a107bff3ce10be1d70dd18e74bc09967e4d6309ba50d5f1ddc8664125531b8")

        val hwOnly = SharedPushKeychain(
            x25519Priv = "",
            roomId = "hazy-gecko-59",
            nodes = nodes,
            hwKeyId = "hw-room-key",
        )
        assertEquals(hwOnly, SharedPushKeychain.decode(hwOnly.encode()))
        // Also accept JSON where x25519_priv is omitted entirely.
        val omittedX25519Json = """{"room_id":"hazy-gecko-59","nodes":{"workstation-a":"03a107bff3ce10be1d70dd18e74bc09967e4d6309ba50d5f1ddc8664125531b8"},"hw_key_id":"hw-room-key"}"""
        assertEquals(hwOnly, SharedPushKeychain.decode(omittedX25519Json))

        // Reject when both x25519_priv and hw_key_id are empty/absent.
        assertNull(SharedPushKeychain.decode("""{"x25519_priv":"","room_id":"hazy-gecko-59","nodes":{}}"""))
        assertNull(SharedPushKeychain.decode("""{"room_id":"hazy-gecko-59","nodes":{}}"""))
    }

    @Test
    fun fcmServiceHandlesHardwareKeyP256AlertEndToEnd() {
        val vectors = loadP256Vectors()
        val identities = vectors.getJSONObject("identities")
        val host = identities.getJSONObject("host")
        val recipP256 = identities.getJSONObject("recipient_p256")
        val vec = vectors.getJSONObject("alert_envelope").getJSONArray("valid").getJSONObject(0)

        val recipPriv = jcaP256PrivateKeyFromScalarHex(recipP256.getString("priv_scalar"))
        val recipPub65 = hexDecode(recipP256.getString("pub_uncompressed"), expectedBytes = 65)!!
        val hwDecryptor = P256AlertDecryptor(
            recipientPublicKeyUncompressed = recipPub65,
            ecdh = { ephPub -> softwareP256Ecdh(recipPriv, ephPub) },
        )

        val store = inMemoryPushKeyStore()
        val keychain = SharedPushKeychain(
            x25519Priv = "",
            roomId = vec.getString("room_id"),
            nodes = mapOf(vec.getString("node_name") to host.getString("ed25519_pub")),
            hwKeyId = "fcm-hw-key",
        )
        assertTrue(store.writeKeychainData(keychain.encodeBytes()))

        val keysObj = vec.getJSONObject("keys")
        val singleWrappedKey = keysObj.getString(keysObj.keys().next())
        val fcmData = mapOf(
            "v" to "1",
            "id" to vec.getString("id"),
            "room" to vec.getString("room_id"),
            "node" to vec.getString("node_name"),
            "ct" to vec.getString("ct"),
            "sig" to vec.getString("sig"),
            "key" to singleWrappedKey,
        )

        var shownPresentation: PushAlertPresentation? = null
        val handled = TunnFirebaseMessagingService.handleAlertMessage(
            data = fcmData,
            store = store,
            isAppForeground = false,
            onDeliveredInForeground = { fail("unexpected foreground emit") },
            showNotification = { _, pres -> shownPresentation = pres },
            p256DecryptorProvider = { id -> if (id == "fcm-hw-key") hwDecryptor else null },
        )

        assertTrue(handled)
        assertNotNull(shownPresentation)
        assertEquals("workstation-a · claude", shownPresentation!!.title)
        assertEquals("Permission required", shownPresentation!!.subtitle)

        val drained = store.drainAll()
        assertEquals(1, drained.size)
        assertEquals(vec.getString("id"), drained[0].id)
        assertEquals("pane-1", drained[0].tab)
    }


    @Test
    fun vpnRuntimeRegistersHardwareCallbacksBeforeStartAndKeepsThemAliveOnStop() {
        withVpnRuntimeHarness {
            var hwRegisteredAtStart = false
            nativeApi.onStartJson = { _, _, configJSON ->
                hwRegisteredAtStart = nativeApi.registeredHardwareCallback != null
                val exitNode = org.json.JSONObject(configJSON).optString("exit_node", "")
                """{"ok":true,"id":"tun-hw-1","node":"$exitNode","status":"direct-wan","policy":""}"""
            }

            var startResult: Result<TunnVpnSnapshot>? = null
            TunnVpnRuntime.requestStart(context, defaultParams()) { startResult = it }
            TunnVpnRuntime.onServiceStart(service)

            assertNotNull(startResult)
            assertTrue(startResult!!.isSuccess)
            assertTrue(
                "TunnVpnRuntime must register hardware callbacks before nativeApi.start",
                hwRegisteredAtStart,
            )
            assertEquals(1, nativeApi.hardwareCallbackRegisterCalls)

            var stopped = false
            TunnVpnRuntime.requestStop(context) { stopped = true }
            assertTrue(stopped)
            assertEquals(
                "Stopping VPN must not clear process-wide hardware callbacks needed by MainActivity",
                0,
                nativeApi.clearHardwareCallbackCalls,
            )
            assertNotNull(nativeApi.registeredHardwareCallback)
        }
    }
}
