package dev.vfs.android

import java.net.URI
import java.security.KeyStore
import java.security.cert.CertificateFactory
import java.security.cert.X509Certificate
import javax.net.ssl.SSLContext
import javax.net.ssl.TrustManagerFactory
import javax.net.ssl.X509TrustManager
import okhttp3.OkHttpClient
import okhttp3.Request

/** Only the VFS device credential belongs here. Supply the exact DER/PEM leaf for a private self-signed VFS. */
class VoiceConfig(
    val url: String, val deviceId: String, private val token: String,
    certificate: ByteArray? = null,
    val allowWithoutAec: Boolean = false,
    /** Obtain a new single-use ticket bound to this device and call, on the worker thread. */
    val recoveryTicket: (() -> String)? = null
) {
    private val cert = certificate?.clone()
    init {
        val uri = URI(url)
        require(uri.scheme == "wss" && !uri.host.isNullOrBlank() && uri.rawPath=="/vfs")
        require(uri.userInfo==null && uri.query==null && uri.fragment==null)
        require(deviceId.isNotBlank() && token.isNotBlank())
    }
    internal fun request(ticket: String = token) = Request.Builder().url(url)
        .header("Authorization","Bearer "+ticket)
        .header("Device-Id",deviceId)
        .header("Sec-WebSocket-Protocol","vfs.v1")
        .build()

    internal fun client(): OkHttpClient {
        val builder=OkHttpClient.Builder().followRedirects(false).followSslRedirects(false)
            .retryOnConnectionFailure(false)
        if (cert!=null) {
            val leaf = CertificateFactory.getInstance("X.509")
                .generateCertificate(cert.inputStream()) as X509Certificate
            leaf.checkValidity()
            val store=KeyStore.getInstance(KeyStore.getDefaultType())
            store.load(null,null)
            store.setCertificateEntry("vfs",leaf)
            val factory=TrustManagerFactory.getInstance(TrustManagerFactory.getDefaultAlgorithm())
            factory.init(store)
            val trust=factory.trustManagers.filterIsInstance<X509TrustManager>().single()
            val tls=SSLContext.getInstance("TLS")
            tls.init(null,arrayOf(trust),null)
            builder.sslSocketFactory(tls.socketFactory,trust)
            // Keep OkHttp's default SAN verification and pin the provisioned key too.
            builder.certificatePinner(okhttp3.CertificatePinner.Builder()
                .add(URI(url).host,okhttp3.CertificatePinner.pin(leaf)).build())
        }
        return builder.build()
    }
}
