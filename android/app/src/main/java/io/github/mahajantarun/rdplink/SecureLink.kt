package io.github.mahajantarun.rdplink

import android.os.ParcelFileDescriptor
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.system.Os
import android.system.OsConstants
import android.system.StructPollfd
import java.io.IOException
import java.io.InputStream
import java.io.OutputStream
import java.math.BigInteger
import java.net.ServerSocket
import java.net.Socket
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.MessageDigest
import java.security.Principal
import java.security.PrivateKey
import java.security.cert.X509Certificate
import java.util.Calendar
import javax.net.ssl.SSLContext
import javax.net.ssl.SSLEngine
import javax.net.ssl.SSLSocket
import javax.net.ssl.SSLSocketFactory
import javax.net.ssl.X509ExtendedKeyManager
import javax.security.auth.x500.X500Principal

/**
 * HTTPS for the host. The private key is made in the phone's key store and
 * cannot leave it. One port takes both kinds of connection: the first byte
 * tells them apart, and [HostService] turns plain requests from other devices
 * away (the relay client on this phone may use them).
 */
object SecureLink {
    private const val ALIAS = "rdplink-host-tls"
    private const val TLS_HANDSHAKE = 0x16

    class Identity(val sockets: SSLSocketFactory, val fingerprint: String)

    /** Whether the connection served by the current thread is encrypted. */
    private val encrypted = ThreadLocal<Boolean>()
    fun isEncrypted(): Boolean = encrypted.get() == true

    fun sha256Hex(data: ByteArray): String =
        MessageDigest.getInstance("SHA-256").digest(data).joinToString("") { "%02x".format(it) }

    @Synchronized
    fun identity(): Identity {
        val store = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        if (!store.containsAlias(ALIAS)) createKey()
        val keys = HostKeys(
            store.getKey(ALIAS, null) as PrivateKey,
            store.getCertificateChain(ALIAS).map { it as X509Certificate }.toTypedArray()
        )
        val context = SSLContext.getInstance("TLS").apply { init(arrayOf(keys), null, null) }
        return Identity(context.socketFactory, sha256Hex(store.getCertificate(ALIAS).encoded))
    }

    /** Offers the one key of this phone; the app's key store may hold others. */
    private class HostKeys(
        private val key: PrivateKey,
        private val chain: Array<X509Certificate>
    ) : X509ExtendedKeyManager() {
        private fun fits(type: String?) = type?.startsWith("EC") == true
        override fun chooseServerAlias(
            type: String?, issuers: Array<out Principal>?, socket: Socket?
        ): String? = ALIAS.takeIf { fits(type) }
        override fun chooseEngineServerAlias(
            type: String?, issuers: Array<out Principal>?, engine: SSLEngine?
        ): String? = ALIAS.takeIf { fits(type) }
        override fun getServerAliases(type: String?, issuers: Array<out Principal>?) =
            if (fits(type)) arrayOf(ALIAS) else null
        override fun getPrivateKey(alias: String?): PrivateKey = key
        override fun getCertificateChain(alias: String?): Array<X509Certificate> = chain
        override fun chooseClientAlias(
            types: Array<out String>?, issuers: Array<out Principal>?, socket: Socket?
        ): String? = null
        override fun getClientAliases(type: String?, issuers: Array<out Principal>?) = null
    }

    private fun createKey() {
        val from = Calendar.getInstance().apply { add(Calendar.DAY_OF_YEAR, -1) }
        val until = Calendar.getInstance().apply { add(Calendar.YEAR, 10) }
        val spec = KeyGenParameterSpec.Builder(ALIAS, KeyProperties.PURPOSE_SIGN)
            .setAlgorithmParameterSpec(java.security.spec.ECGenParameterSpec("secp256r1"))
            .setDigests(
                KeyProperties.DIGEST_NONE, KeyProperties.DIGEST_SHA256,
                KeyProperties.DIGEST_SHA384, KeyProperties.DIGEST_SHA512
            )
            .setCertificateSubject(X500Principal("CN=Remote Setu host"))
            .setCertificateSerialNumber(BigInteger(64, java.security.SecureRandom()).setBit(0))
            .setCertificateNotBefore(from.time)
            .setCertificateNotAfter(until.time)
            .build()
        KeyPairGenerator.getInstance(KeyProperties.KEY_ALGORITHM_EC, "AndroidKeyStore").run {
            initialize(spec)
            generateKeyPair()
        }
    }

    /** Server socket whose connections start TLS when the guest does. */
    class Listener(private val identity: Identity) : ServerSocket() {
        override fun accept(): Socket =
            // Send small packets at once; waiting to fill them adds a delay.
            Connection(super.accept().apply { tcpNoDelay = true }, identity)
    }

    /**
     * Looks at the connection on first use, which happens on its own thread,
     * so a silent guest never holds up the others.
     */
    private class Connection(
        private val raw: Socket,
        private val identity: Identity
    ) : Socket() {
        private val link: Socket by lazy {
            if (firstByte() != TLS_HANDSHAKE) raw
            else (identity.sockets.createSocket(raw, null, raw.port, true) as SSLSocket).apply {
                useClientMode = false
                startHandshake()
            }
        }

        private fun firstByte(): Int = ParcelFileDescriptor.fromSocket(raw).use { copy ->
            val poll = StructPollfd().apply {
                fd = copy.fileDescriptor
                events = OsConstants.POLLIN.toShort()
            }
            val one = ByteArray(1)
            // recvfrom with MSG_PEEK leaves the byte for the real reader.
            if (Os.poll(arrayOf(poll), raw.soTimeout.takeIf { it > 0 } ?: 10_000) < 1 ||
                Os.recvfrom(copy.fileDescriptor, one, 0, 1, OsConstants.MSG_PEEK, null) < 1
            ) throw IOException("nothing received")
            one[0].toInt() and 0xff
        }

        private fun open(): Socket {
            try {
                return link.also { encrypted.set(it is SSLSocket) }
            } catch (e: IOException) {
                raw.close()
                throw e
            } catch (e: android.system.ErrnoException) {
                raw.close()
                throw IOException(e)
            }
        }

        override fun getInputStream(): InputStream = object : InputStream() {
            private val inner by lazy { open().getInputStream() }
            override fun read(): Int = inner.read()
            override fun read(b: ByteArray, off: Int, len: Int): Int = inner.read(b, off, len)
            override fun available(): Int = inner.available()
            override fun close() = this@Connection.close()
        }

        override fun getOutputStream(): OutputStream = open().getOutputStream()
        override fun getInetAddress(): java.net.InetAddress = raw.inetAddress
        override fun getPort(): Int = raw.port
        override fun setSoTimeout(timeout: Int) { raw.soTimeout = timeout }
        override fun getSoTimeout(): Int = raw.soTimeout
        override fun isClosed(): Boolean = raw.isClosed
        override fun isConnected(): Boolean = raw.isConnected
        override fun close() = raw.close()
    }
}
