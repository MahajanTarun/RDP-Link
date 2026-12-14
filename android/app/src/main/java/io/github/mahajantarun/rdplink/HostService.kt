package io.github.mahajantarun.rdplink

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.graphics.Bitmap
import android.graphics.PixelFormat
import android.hardware.display.DisplayManager
import android.hardware.display.VirtualDisplay
import android.media.ImageReader
import android.media.projection.MediaProjection
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.os.Handler
import android.os.HandlerThread
import android.os.IBinder
import fi.iki.elonen.NanoHTTPD
import org.json.JSONArray
import org.json.JSONObject
import android.os.Looper
import android.net.Uri
import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.io.File
import java.io.FileInputStream
import java.net.HttpURLConnection
import java.net.NetworkInterface
import java.net.URL
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicReference
import java.util.zip.CRC32

class HostService : Service() {
    companion object {
        const val ACTION_STOP = "io.github.mahajantarun.rdplink.STOP"
        const val EXTRA_PORT = "port"
        const val DEFAULT_PORT = 8088
        const val PASSWORD_ALPHABET = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
        const val VERSION = "0.3.0"
        const val SESSION_COOKIE = "rdplink_sid"
        // Its name over HTTPS; a plain page may not replace a Secure cookie.
        const val SECURE_COOKIE = "rdplink_ssid"
        // Ignored request bodies up to this size are skipped, larger ones end
        // the connection.
        const val MAX_SKIPPED_BODY = 64L * 1024
        const val SESSION_TTL_MS = 12L * 60 * 60 * 1000
        private const val AUTH_WINDOW_MS = 60_000L
        private const val AUTH_MAX_FAILS = 20
        private const val MAX_AUTH_IPS = 4096
        private const val MAX_SESSIONS = 64
        // Every forwarded (loopback) client together gets this many wrong
        // guesses per window, however the X-Forwarded-For header is varied.
        private const val AUTH_MAX_FORWARDED_FAILS = AUTH_MAX_FAILS * 5
        private const val FORWARDED_PREFIX = "fwd:"
        private const val FORWARDED_TOTAL = "fwd-total"
        // A clipboard is handed to the system over Binder, which refuses
        // transactions near 1 MiB (UTF-16), so larger text is rejected.
        private const val MAX_CLIPBOARD_BYTES = 256 * 1024
        private const val HEARTBEAT_MS = 5_000L

        /** Everything guests have uploaded together may use this much. */
        const val INBOX_MAX_BYTES = 1024L * 1024 * 1024
        private val inboxLock = Any()

        fun inboxDir(context: Context): File =
            File(context.filesDir, "inbox").apply { mkdirs() }

        private fun inboxFiles(context: Context): List<File> =
            inboxDir(context).listFiles()?.filter { it.isFile } ?: emptyList()

        fun inboxSize(context: Context): Long = inboxFiles(context).sumOf { it.length() }

        fun clearInbox(context: Context): Unit = synchronized(inboxLock) {
            inboxFiles(context).forEach { it.delete() }
        }

        /**
         * Frees space for [incoming] bytes about to be stored as [target] by
         * deleting the oldest uploads. False when it cannot fit at all.
         */
        fun makeInboxRoom(context: Context, incoming: Long, target: File): Boolean =
            synchronized(inboxLock) {
                if (incoming > INBOX_MAX_BYTES) return false
                // The file being replaced does not count against the cap.
                val others = inboxFiles(context).filter { it.name != target.name }
                    .sortedBy { it.lastModified() }
                var used = others.sumOf { it.length() }
                for (old in others) {
                    if (used + incoming <= INBOX_MAX_BYTES) break
                    val size = old.length()
                    if (old.delete()) used -= size
                }
                used + incoming <= INBOX_MAX_BYTES
            }
    }

    private val prefs by lazy { getSharedPreferences("officerdp", MODE_PRIVATE) }
    private val hostHeartbeat = Handler(Looper.getMainLooper())
    private val hostHeartbeatTick = object : Runnable {
        override fun run() {
            prefs.edit().putLong("host_heartbeat", System.currentTimeMillis()).apply()
            hostHeartbeat.postDelayed(this, HEARTBEAT_MS)
        }
    }

    private var projection: MediaProjection? = null
    @Volatile private var virtualDisplay: VirtualDisplay? = null
    @Volatile private var imageReader: ImageReader? = null
    private var captureThread: HandlerThread? = null
    private val latestFrame = AtomicReference<ByteArray?>(null)
    private val latestJpeg = AtomicReference<ByteArray?>(null)
    private val frameEtag = AtomicReference("")
    private val frameWidth = AtomicInteger(0)
    private val frameHeight = AtomicInteger(0)
    // The captured frame is kept as a bitmap and encoded on demand: encoding
    // a full screen PNG on every frame cost hundreds of milliseconds of CPU
    // and was never used by the viewers.
    private val frameBitmap = AtomicReference<android.graphics.Bitmap?>(null)
    private val frameLock = Any()
    private var paddedBitmap: Bitmap? = null
    private var croppedBitmap: Bitmap? = null
    private var cropCanvas: android.graphics.Canvas? = null
    private var server: HostServer? = null
    private var heartbeat: java.util.concurrent.ScheduledExecutorService? = null
    private var relayHandle: mobile.Relay? = null
    private var peerId: String = ""

    override fun onCreate() {
        super.onCreate()
        peerId = PeerIdentity.get(this)
        prefs.edit()
            .putBoolean("sharing", true)
            .putLong("host_heartbeat", System.currentTimeMillis())
            .apply()
        hostHeartbeat.postDelayed(hostHeartbeatTick, HEARTBEAT_MS)
        startForegroundCompat(notification())
        val port = prefs.getInt("port", DEFAULT_PORT)
        val link = try {
            SecureLink.identity()
        } catch (e: Exception) {
            audit("encryption setup failed: ${e.message}")
            prefs.edit().putString("host_error",
                "This phone could not prepare an encryption key, so sharing was not started.").apply()
            stopSelf()
            return
        }
        server = HostServer(this, latestFrame, latestJpeg, frameEtag,
            frameWidth, frameHeight, peerId, port, link)
        try {
            server?.start(NanoHTTPD.SOCKET_READ_TIMEOUT, false)
            prefs.edit().putBoolean("host_ready", true).apply()
        } catch (e: Exception) {
            audit("server start failed: ${e.message}")
            prefs.edit().putString("host_error",
                "Port $port is already in use. Choose another port in Settings.").apply()
            stopSelf()
        }
        startHeartbeat()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == ACTION_STOP) {
            stopSelf()
            return START_NOT_STICKY
        }
        val resultCode = intent?.getIntExtra("resultCode", 0) ?: 0
        val data = intent?.getParcelableExtra<Intent>("data")
        if (resultCode != 0 && data != null && projection == null) {
            val mpm = getSystemService(Context.MEDIA_PROJECTION_SERVICE) as MediaProjectionManager
            projection = mpm.getMediaProjection(resultCode, data)
            startCapture()
        }
        if (projection == null) {
            // Restarted by the system, or started without the user's consent
            // result: a screen-capture grant cannot be reused, so there is
            // nothing to share. Stop instead of advertising an empty session;
            // onDestroy clears the "sharing" state the UI reads.
            audit("started without a screen-capture grant; stopping")
            stopSelf()
        }
        return START_NOT_STICKY
    }

    private fun startCapture() {
        val metrics = screenMetrics()
        val width = metrics.widthPixels
        val height = metrics.heightPixels
        val density = metrics.densityDpi
        frameWidth.set(width)
        frameHeight.set(height)

        captureThread = HandlerThread("officerdp-capture").also { it.start() }
        val handler = Handler(captureThread!!.looper)

        // Required on Android 14+: the callback must be registered before
        // createVirtualDisplay, otherwise MediaProjection throws.
        projection?.registerCallback(object : MediaProjection.Callback() {
            override fun onStop() {
                audit("media projection stopped by system")
                stopSelf()
            }

            // Android 14+: reports what is really captured. With "share one
            // app" this is the app's window, not the whole screen.
            override fun onCapturedContentResize(width: Int, height: Int) {
                capturedWidth = width
                capturedHeight = height
            }

            override fun onCapturedContentVisibilityChanged(isVisible: Boolean) {
                capturedVisible = isVisible
            }
        }, handler)

        imageReader = newReader(width, height, handler)
        virtualDisplay = projection?.createVirtualDisplay(
            "OfficeRDP", width, height, density,
            DisplayManager.VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR,
            imageReader?.surface, null, handler
        )
        audit("capture started ${width}x${height}")
    }

    // What MediaProjection says it captures (0 until reported; never reported
    // before Android 14, where only the whole screen can be shared).
    @Volatile private var capturedWidth = 0
    @Volatile private var capturedHeight = 0
    @Volatile private var capturedVisible = true

    /**
     * Why pointer input cannot be mapped onto the real screen, or null when
     * it can. Gestures are injected in screen coordinates. With Android 14's
     * "share one app" the picture shows a single window; unless that window
     * covers the whole screen its position is unknown, so a tap would land
     * somewhere else. Refusing is better than tapping the wrong place.
     */
    fun pointerBlockReason(): String? {
        if (!capturedVisible) {
            return "the shared app is not on screen: open it on the device, or share the entire screen"
        }
        val cw = capturedWidth
        val ch = capturedHeight
        if (cw <= 0 || ch <= 0) return null
        val metrics = screenMetrics()
        val sw = metrics.widthPixels
        val sh = metrics.heightPixels
        // A full-screen app (or the whole screen) maps 1:1; a few pixels of
        // tolerance cover rounding. The swapped match covers the moment
        // between a rotation and the capture being resized.
        fun near(a: Int, b: Int) = kotlin.math.abs(a - b) <= 4
        if ((near(cw, sw) && near(ch, sh)) || (near(cw, sh) && near(ch, sw))) return null
        return "only part of the screen is shared (${cw}x${ch} of ${sw}x${sh}): " +
            "share the entire screen to allow control"
    }

    /** The whole screen, including the area behind the system bars. */
    private fun screenMetrics(): android.util.DisplayMetrics {
        val metrics = android.util.DisplayMetrics()
        @Suppress("DEPRECATION")
        (getSystemService(Context.DISPLAY_SERVICE) as DisplayManager)
            .getDisplay(android.view.Display.DEFAULT_DISPLAY).getRealMetrics(metrics)
        return metrics
    }

    override fun onConfigurationChanged(newConfig: android.content.res.Configuration) {
        super.onConfigurationChanged(newConfig)
        val looper = captureThread?.looper ?: return
        val handler = Handler(looper)
        handler.post {
            val display = virtualDisplay ?: return@post
            val metrics = screenMetrics()
            val width = metrics.widthPixels
            val height = metrics.heightPixels
            if (width == frameWidth.get() && height == frameHeight.get()) return@post
            // Turned sideways: capture at the new size, or the picture is
            // letterboxed and taps land in the wrong place.
            val old = imageReader
            synchronized(frameLock) {
                paddedBitmap = null
                croppedBitmap = null
                cropCanvas = null
                frameWidth.set(width)
                frameHeight.set(height)
            }
            val reader = newReader(width, height, handler)
            imageReader = reader
            try {
                display.resize(width, height, metrics.densityDpi)
                display.surface = reader.surface
            } catch (e: Exception) {
                audit("resize failed: ${e.message}")
            }
            old?.close()
        }
    }

    @Volatile private var lastWatched = 0L
    private var frameAt = 0L
    private var frameDirty = false

    private fun beingWatched() =
        android.os.SystemClock.elapsedRealtime() - lastWatched < 3000

    /** Compress the newest picture. frameLock is held. */
    private fun encodeLocked() {
        val bitmap = frameBitmap.get() ?: return
        frameDirty = false
        val jpeg = ByteArrayOutputStream(256 * 1024)
        bitmap.compress(Bitmap.CompressFormat.JPEG, 65, jpeg)
        val bytes = jpeg.toByteArray()
        val crc = CRC32()
        crc.update(bytes)
        val tag = "\"j${java.lang.Long.toHexString(crc.value)}\""
        if (tag == frameEtag.get()) return
        latestJpeg.set(bytes)
        frameEtag.set(tag)
        (frameLock as Object).notifyAll()
    }

    class Picture(val bytes: ByteArray, val tag: String, val age: Long)

    /**
     * The newest picture. With [wait], hold on until it differs from [have],
     * so a change is sent at once instead of at the next poll.
     */
    fun picture(have: String?, wait: Boolean): Picture? {
        lastWatched = android.os.SystemClock.elapsedRealtime()
        val deadline = lastWatched + 800
        synchronized(frameLock) {
            if (frameDirty) encodeLocked()
            while (wait && have != null && have == frameEtag.get()) {
                val left = deadline - android.os.SystemClock.elapsedRealtime()
                if (left <= 0) break
                (frameLock as Object).wait(left)
            }
            val bytes = latestJpeg.get() ?: return null
            return Picture(bytes, frameEtag.get(),
                android.os.SystemClock.elapsedRealtime() - frameAt)
        }
    }

    private fun newReader(width: Int, height: Int, handler: Handler): ImageReader {
        val created = ImageReader.newInstance(width, height, PixelFormat.RGBA_8888, 2)
        created.setOnImageAvailableListener({ reader ->
            val image = try {
                reader.acquireLatestImage()
            } catch (_: IllegalStateException) {
                null                       // closed while this call was queued
            } ?: return@setOnImageAvailableListener
            try {
                val plane = image.planes[0]
                val buffer = plane.buffer
                val pixelStride = plane.pixelStride
                val rowStride = plane.rowStride
                val rowPadding = rowStride - pixelStride * width
                val paddedWidth = width + rowPadding / pixelStride
                // The bitmaps are allocated once and reused, so a frame does
                // not allocate ten megabytes of garbage every 90 ms.
                synchronized(frameLock) {
                    // The bitmaps are allocated once and reused, so a frame
                    // does not allocate ten megabytes of garbage.
                    var padded = paddedBitmap
                    if (padded == null || padded.width != paddedWidth) {
                        padded = Bitmap.createBitmap(paddedWidth, height, Bitmap.Config.ARGB_8888)
                        paddedBitmap = padded
                        croppedBitmap = null
                        cropCanvas = null
                    }
                    var cropped = croppedBitmap
                    if (cropped == null) {
                        cropped = Bitmap.createBitmap(width, height, Bitmap.Config.ARGB_8888)
                        croppedBitmap = cropped
                        cropCanvas = android.graphics.Canvas(cropped)
                    }
                    padded.copyPixelsFromBuffer(buffer)
                    cropCanvas!!.drawBitmap(padded, 0f, 0f, null)
                    frameBitmap.set(cropped)
                    latestFrame.set(null)
                    frameAt = android.os.SystemClock.elapsedRealtime()
                    frameDirty = true
                    // Compressing is the slow part: skip it when nobody watches.
                    if (beingWatched()) encodeLocked()
                }
            } catch (e: Exception) {
                audit("frame encode failed: ${e.message}")
            } finally {
                image.close()
            }
        }, handler)
        return created
    }

    /**
     * Ends the capture on the capture thread.
     *
     * Closing the reader frees the picture's memory. Doing that here, on the
     * main thread, while the capture thread was still copying a picture
     * crashed the whole app. Posted to that thread it waits its turn;
     * quitSafely lets work that is already queued finish.
     */
    private fun stopCapture() {
        val release = Runnable {
            virtualDisplay?.release()
            virtualDisplay = null
            imageReader?.close()
            imageReader = null
        }
        val thread = captureThread
        captureThread = null
        val posted = thread != null && Handler(thread.looper).post(release)
        if (!posted) release.run()
        projection?.stop()
        thread?.quitSafely()
    }

    override fun onDestroy() {
        hostHeartbeat.removeCallbacks(hostHeartbeatTick)
        prefs.edit().putBoolean("sharing", false).putBoolean("host_ready", false)
            .remove("host_heartbeat").apply()
        heartbeat?.shutdownNow()
        heartbeat = null
        try {
            relayHandle?.stop()
        } catch (_: Throwable) {
        }
        relayHandle = null
        server?.stop()
        server = null
        stopCapture()
        super.onDestroy()
    }

    override fun onBind(intent: Intent?): IBinder? = null

    private fun startForegroundCompat(n: Notification) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            startForeground(1, n, ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION)
        } else {
            startForeground(1, n)
        }
    }

    private fun notification(): Notification {
        val channelId = "officerdp"
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        nm.createNotificationChannel(
            NotificationChannel(channelId, "Screen sharing", NotificationManager.IMPORTANCE_LOW)
        )
        val open = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        val stop = PendingIntent.getService(
            this, 1, Intent(this, HostService::class.java).setAction(ACTION_STOP),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        return Notification.Builder(this, channelId)
            .setContentTitle("Sharing this screen")
            .setContentText("Remote Setu ID $peerId")
            .setSmallIcon(android.R.drawable.ic_menu_share)
            .setContentIntent(open)
            .addAction(Notification.Action.Builder(null, "Stop sharing", stop).build())
            .setAutoCancel(false)
            .setOngoing(true)
            .setCategory(Notification.CATEGORY_SERVICE)
            .build()
    }

    private fun startHeartbeat() {
        val prefs = getSharedPreferences("officerdp", MODE_PRIVATE)
        val rendezvous = prefs.getString("rendezvous", "")?.trim().orEmpty()
        if (rendezvous.isEmpty()) return
        val port = prefs.getInt("port", DEFAULT_PORT)
        val alias = prefs.getString("alias", "Android") ?: "Android"
        heartbeat = Executors.newSingleThreadScheduledExecutor()
        val task = Runnable { register(rendezvous, alias, port) }
        heartbeat?.scheduleWithFixedDelay(task, 0, 60, TimeUnit.SECONDS)
        startRelay(rendezvous, port)
    }

    private fun startRelay(rendezvous: String, port: Int) {
        if (relayHandle != null) return
        try {
            // The Go relay client keeps an outbound WebSocket to the
            // rendezvous and forwards requests to the local host server, so
            // the Android host is reachable across NAT like the desktop
            // agents.
            relayHandle = mobile.Mobile.startRelay(
                rendezvous, filesDir.absolutePath, port.toLong(), false
            )
            audit("relay tunnel starting")
        } catch (e: Throwable) {
            audit("relay start failed: ${e.message}")
        }
    }

    private fun register(rendezvous: String, alias: String, port: Int) {
        try {
            val addr = localIp()?.let { "$it:$port" } ?: ":$port"
            val body = JSONObject()
                .put("peerId", peerId.replace(" ", ""))
                .put("alias", alias)
                .put("status", "online")
                .put("addr", addr)
                .put("caps", JSONObject().put("host", true).put("input", true).put("platform", "android"))
            val text = body.toString()
            val url = rendezvous.trimEnd('/') + "/register"
            val conn = URL(url).openConnection() as HttpURLConnection
            conn.requestMethod = "POST"
            conn.connectTimeout = 5000
            conn.readTimeout = 5000
            conn.doOutput = true
            conn.setRequestProperty("Content-Type", "application/json")
            // Signed with the device key: the rendezvous only accepts a
            // registration that proves ownership of the peer ID.
            try {
                val headers = JSONObject(
                    mobile.Mobile.signRequest(filesDir.absolutePath, "POST", url, text)
                )
                headers.keys().forEach { key ->
                    conn.setRequestProperty(key, headers.getString(key))
                }
            } catch (e: Throwable) {
                audit("sign failed: ${e.message}")
            }
            conn.outputStream.use { it.write(text.toByteArray()) }
            val code = conn.responseCode
            conn.disconnect()
            audit("rendezvous register: $code")
        } catch (e: Exception) {
            audit("rendezvous register failed: ${e.message}")
        }
    }

    private fun localIp(): String? {
        return try {
            NetworkInterface.getNetworkInterfaces().toList()
                .flatMap { it.inetAddresses.toList() }
                .firstOrNull { !it.isLoopbackAddress && it is java.net.Inet4Address }
                ?.hostAddress
        } catch (e: Exception) {
            null
        }
    }

    /** Encodes the current frame as PNG. Rarely used, so it is done on demand. */
    fun encodeFramePng(): ByteArray? {
        synchronized(frameLock) {
            val bitmap = frameBitmap.get() ?: return null
            return try {
                val out = ByteArrayOutputStream()
                bitmap.compress(Bitmap.CompressFormat.PNG, 100, out)
                out.toByteArray()
            } catch (e: Exception) {
                null
            }
        }
    }

    private fun audit(message: String) {
        android.util.Log.i("OfficeRDP", message)
        try {
            getSharedPreferences("officerdp", MODE_PRIVATE).edit()
                .putString("lastAudit", "${System.currentTimeMillis()} $message")
                .apply()
        } catch (_: Exception) {
        }
    }

    class HostServer(
        private val service: HostService,
        private val frameRef: AtomicReference<ByteArray?>,
        private val jpegRef: AtomicReference<ByteArray?>,
        private val etagRef: AtomicReference<String>,
        private val frameWidth: AtomicInteger,
        private val frameHeight: AtomicInteger,
        private val peerId: String,
        port: Int,
        private val link: SecureLink.Identity
    ) : NanoHTTPD(port) {
        init {
            setServerSocketFactory { SecureLink.Listener(link) }
        }

        private fun cookieName() =
            if (SecureLink.isEncrypted()) SECURE_COOKIE else SESSION_COOKIE

        private fun cookie(value: String, maxAge: Int) =
            "${cookieName()}=$value; Path=/; HttpOnly; SameSite=Strict; Max-Age=$maxAge" +
                if (SecureLink.isEncrypted()) "; Secure" else ""

        /**
         * Plain requests from another device: a page goes to its HTTPS
         * address, and programs are told to switch with status 426.
         */
        private fun refusePlain(session: IHTTPSession): Response? {
            if (SecureLink.isEncrypted() || session.remoteIpAddress == "127.0.0.1" ||
                session.remoteIpAddress == "::1") return null
            val host = session.headers["host"]
            val page = session.method == NanoHTTPD.Method.GET &&
                session.headers["accept"].orEmpty().contains("text/html")
            if (page && host != null && Regex("^[A-Za-z0-9.:\\[\\]-]+$").matches(host)) {
                return newFixedLengthResponse(
                    Response.Status.TEMPORARY_REDIRECT, "text/plain", ""
                ).apply { addHeader("Location", "https://$host/") }
            }
            return newFixedLengthResponse(
                object : Response.IStatus {
                    override fun getDescription() = "426 Upgrade Required"
                    override fun getRequestStatus() = 426
                }, "text/plain",
                "this host only accepts encrypted connections; use https://"
            ).apply { addHeader("Upgrade", "TLS/1.2, HTTP/1.1") }
        }

        private val sessions = ConcurrentHashMap<String, Long>()
        private val authFailures = LinkedHashMap<String, AuthFailure>()
        private val authLock = Any()
        private val password: String
            get() = service.getSharedPreferences("officerdp", MODE_PRIVATE)
                .getString("password", "") ?: ""

        /** XXXX-XXXX-XXXX may be typed without dashes and in either case. */
        private fun canonical(p: String): String {
            val bare = p.replace("-", "").replace(" ", "").uppercase(java.util.Locale.ROOT)
            return if (bare.length == 12 && bare.all { it in PASSWORD_ALPHABET }) {
                bare.chunked(4).joinToString("-")
            } else p
        }

        private fun constantEquals(a: String, b: String): Boolean {
            if (a.length != b.length) return false
            var diff = 0
            for (i in a.indices) diff = diff or (a[i].code xor b[i].code)
            return diff == 0
        }

        private fun sessionToken(session: IHTTPSession): String? {
            // Session tokens travel in the HttpOnly cookie or a header. A token in a
            // query string would leak through logs and referrers.
            session.headers["x-rdp-session"]?.let { return it }
            val cookie = session.headers["cookie"] ?: return null
            return cookie.split(";").map { it.trim() }
                .firstOrNull { it.startsWith("${cookieName()}=") }
                ?.substringAfter("=")
        }

        private fun isValidSession(token: String): Boolean {
            if (token.isEmpty()) return false
            val expiry = sessions[token] ?: return false
            if (expiry < System.currentTimeMillis()) {
                sessions.remove(token)
                return false
            }
            return true
        }

        private data class AuthFailure(var windowStart: Long, var count: Int)

        private fun checkOrigin(session: IHTTPSession): Boolean {
            val origin = session.headers["origin"] ?: return true // native clients
            val parsed = try { Uri.parse(origin) } catch (_: Exception) { return false }
            val requestHost = session.headers["host"] ?: return false
            return (parsed.scheme == "http" || parsed.scheme == "https") &&
                parsed.authority.equals(requestHost, ignoreCase = true)
        }

        private fun clientKey(session: IHTTPSession): String {
            val remote = session.remoteIpAddress.ifBlank { "unknown" }
            // The relay reaches the host over loopback and sets
            // X-Forwarded-For. Use it for throttling so one relay guest
            // cannot lock out every other guest. The header is not proof of
            // anything (any local app can send it), so forwarded keys are
            // marked and also count against one shared budget.
            if (remote == "127.0.0.1" || remote == "::1") {
                session.headers["x-forwarded-for"]
                    ?.substringBefore(',')
                    ?.trim()
                    ?.takeIf { it.isNotEmpty() }
                    ?.let { return FORWARDED_PREFIX + it.take(64) }
            }
            return remote
        }

        private fun isThrottled(ip: String, now: Long): Boolean = synchronized(authLock) {
            authFailures.entries.removeAll { now - it.value.windowStart >= AUTH_WINDOW_MS }
            if (ip.startsWith(FORWARDED_PREFIX)) {
                val total = authFailures[FORWARDED_TOTAL]
                if (total != null && total.count >= AUTH_MAX_FORWARDED_FAILS) return@synchronized true
            }
            authFailures[ip]?.let { now - it.windowStart < AUTH_WINDOW_MS && it.count >= AUTH_MAX_FAILS }
                ?: false
        }

        private fun recordFailure(ip: String, now: Long): Unit = synchronized(authLock) {
            if (ip.startsWith(FORWARDED_PREFIX)) bumpFailure(FORWARDED_TOTAL, now)
            bumpFailure(ip, now)
        }

        private fun bumpFailure(ip: String, now: Long) {
            val entry = authFailures[ip]
            if (entry == null || now - entry.windowStart >= AUTH_WINDOW_MS) {
                if (authFailures.size >= MAX_AUTH_IPS) {
                    val oldest = authFailures.filterKeys { it != FORWARDED_TOTAL }
                        .minByOrNull { it.value.windowStart }?.key
                    if (oldest != null) authFailures.remove(oldest)
                }
                authFailures[ip] = AuthFailure(now, 1)
            } else {
                entry.count++
            }
        }

        private fun clearFailures(ip: String) = synchronized(authLock) {
            authFailures.remove(ip)
        }

        // authorized accepts the access password as a header, or a session
        // token as an HttpOnly cookie. Neither the password nor the session
        // token is accepted from a URL.
        //
        // The credential is evaluated before the throttle is applied. A
        // client that knows the password must not stay locked out for a
        // minute because a different client on the same IP guessed wrong;
        // wrong attempts still receive 429 while the window is full.
        private fun authorize(session: IHTTPSession): Response? {
            if (!checkOrigin(session)) {
                return newFixedLengthResponse(
                    Response.Status.FORBIDDEN, "text/plain", "cross-origin request rejected"
                )
            }
            val ip = clientKey(session)
            val now = System.currentTimeMillis()
            val expected = password
            if (expected.isEmpty()) {
                return newFixedLengthResponse(
                    Response.Status.FORBIDDEN, "text/plain", "host password not configured"
                )
            }
            session.headers["x-office-password"]?.let { supplied ->
                // The limit comes first, so a blocked client learns nothing.
                if (isThrottled(ip, now)) return tooManyAttempts()
                if (constantEquals(canonical(expected), canonical(supplied))) {
                    clearFailures(ip)
                    return null
                }
                recordFailure(ip, now)
                return unauthorized()
            }
            // An existing session has already proved the password and is not
            // throttled by unrelated failures.
            val token = sessionToken(session)
            if (token != null && isValidSession(token)) {
                return null
            }
            // No password was tried, so this is not a failed attempt.
            return unauthorized()
        }

        // Single-use login challenges, so the password itself is never sent.
        private val nonces = LinkedHashMap<String, Long>()

        private fun handleChallenge(session: IHTTPSession): Response {
            if (!checkOrigin(session)) return unauthorized()
            val now = System.currentTimeMillis()
            if (isThrottled(clientKey(session), now)) return tooManyAttempts()
            val raw = ByteArray(24).also { java.security.SecureRandom().nextBytes(it) }
            val nonce = raw.joinToString("") { "%02x".format(it) }
            synchronized(nonces) {
                nonces.entries.removeAll { it.value < now }
                while (nonces.size >= 256) nonces.remove(nonces.keys.first())
                nonces[nonce] = now + 60_000L
            }
            val response = newFixedLengthResponse(
                Response.Status.OK, "application/json",
                JSONObject().put("nonce", nonce).toString()
            )
            response.addHeader("Cache-Control", "no-store")
            return response
        }

        private fun mac(key: String, text: String): String {
            val mac = javax.crypto.Mac.getInstance("HmacSHA256")
            mac.init(javax.crypto.spec.SecretKeySpec(key.toByteArray(), "HmacSHA256"))
            return mac.doFinal(text.toByteArray()).joinToString("") { "%02x".format(it) }
        }

        /** The form of the password the guest proved it knows, or null. */
        private fun proofKey(nonce: String, proof: String, secret: String): String? {
            val fresh = synchronized(nonces) { nonces.remove(nonce) } ?: return null
            if (fresh < System.currentTimeMillis()) return null
            val typed = constantEquals(mac(secret, nonce), proof)
            val tidy = constantEquals(mac(canonical(secret), nonce), proof)
            return if (typed) secret else if (tidy) canonical(secret) else null
        }

        private fun unauthorized(): Response =
            newFixedLengthResponse(Response.Status.UNAUTHORIZED, "text/plain", "unauthorized")

        private fun tooManyAttempts(): Response {
            val response = newFixedLengthResponse(
                Response.Status.TOO_MANY_REQUESTS, "text/plain", "too many attempts"
            )
            response.addHeader("Retry-After", (AUTH_WINDOW_MS / 1000).toString())
            return response
        }

        /** Ends the caller's session, so Disconnect in the viewer signs out. */
        private fun handleLogout(session: IHTTPSession): Response {
            if (session.method != NanoHTTPD.Method.POST) {
                return newFixedLengthResponse(
                    Response.Status.METHOD_NOT_ALLOWED, "text/plain", "method"
                )
            }
            if (!checkOrigin(session)) {
                return newFixedLengthResponse(
                    Response.Status.FORBIDDEN, "text/plain", "cross-origin request rejected"
                )
            }
            sessionToken(session)?.let { sessions.remove(it) }
            val response = newFixedLengthResponse(Response.Status.NO_CONTENT, "text/plain", "")
            response.addHeader(
                "Set-Cookie", cookie("", 0)
            )
            return response
        }

        private fun handleSession(session: IHTTPSession): Response {
            if (session.method != NanoHTTPD.Method.POST) {
                return newFixedLengthResponse(
                    Response.Status.METHOD_NOT_ALLOWED, "text/plain", "method"
                )
            }
            if (!checkOrigin(session)) {
                return newFixedLengthResponse(
                    Response.Status.FORBIDDEN, "text/plain", "cross-origin request rejected"
                )
            }
            val ip = clientKey(session)
            val now = System.currentTimeMillis()
            val expected = password
            if (expected.isEmpty()) {
                return newFixedLengthResponse(
                    Response.Status.FORBIDDEN, "text/plain", "host password not configured"
                )
            }
            if (isThrottled(ip, now)) return tooManyAttempts()
            val body = try {
                JSONObject(bodyText(session))
            } catch (_: Exception) {
                JSONObject()
            }
            val nonce = body.optString("nonce")
            val key = if (nonce.isEmpty()) null
                else proofKey(nonce, body.optString("proof"), expected)
            val accepted = if (nonce.isNotEmpty()) {
                key != null
            } else {
                constantEquals(
                    canonical(expected),
                    canonical(session.headers["x-office-password"] ?: body.optString("password"))
                )
            }
            if (!accepted) {
                recordFailure(ip, now)
                return unauthorized()
            }
            clearFailures(ip)
            val token = java.util.UUID.randomUUID().toString().replace("-", "")
            synchronized(sessions) {
                val createdAt = System.currentTimeMillis()
                sessions.entries.removeAll { it.value < createdAt }
                if (sessions.size >= MAX_SESSIONS) {
                    val oldest = sessions.minByOrNull { it.value }?.key
                    if (oldest != null) sessions.remove(oldest)
                }
                sessions[token] = createdAt + SESSION_TTL_MS
            }
            val response = newFixedLengthResponse(
                Response.Status.OK, "application/json",
                JSONObject().put("token", token)
                    .put("expiresIn", SESSION_TTL_MS / 1000)
                    // Names the certificate really in use, so a guest notices
                    // a machine in between (see core/host/login.go).
                    .putOpt("hostProof", key?.let {
                        mac(it, "rdplink-host|$nonce|${link.fingerprint}")
                    }).toString()
            )
            response.addHeader(
                "Set-Cookie", cookie(token, 43200)
            )
            return response
        }

        /** Remembers whether a handler read the request body. */
        private class BodyTracker(private val inner: IHTTPSession) : IHTTPSession by inner {
            var attempted = false
                private set
            var consumed = false
                private set

            override fun parseBody(files: MutableMap<String, String>?) {
                attempted = true
                inner.parseBody(files)
                consumed = true
            }
        }

        /**
         * True when nothing of this request is left on the connection.
         *
         * NanoHTTPD keeps the connection open but never skips a body that the
         * handler ignored, for example when the login is refused. The next
         * request would then start with those bytes and fail. Guests of the
         * relay share connections, so a stranger without the password could
         * break the requests of a signed-in guest that way.
         */
        private fun bodyIsGone(session: BodyTracker): Boolean {
            if (session.headers["transfer-encoding"] != null) return false
            if (session.consumed) return true
            val header = session.headers["content-length"] ?: return true
            var left = header.trim().toLongOrNull() ?: return false
            if (left == 0L) return true
            // A half-read body has an unknown rest; a large one is not worth
            // reading. Closing the connection is right for both.
            if (session.attempted || left < 0L || left > MAX_SKIPPED_BODY) return false
            return try {
                val buffer = ByteArray(8192)
                while (left > 0L) {
                    val n = session.inputStream.read(buffer, 0, minOf(left, 8192L).toInt())
                    if (n <= 0) return false
                    left -= n
                }
                true
            } catch (_: java.io.IOException) {
                false
            }
        }

        override fun serve(session: IHTTPSession): Response {
            val tracked = BodyTracker(session)
            val response = refusePlain(tracked) ?: route(tracked)
            if (!bodyIsGone(tracked)) response.closeConnection(true)
            // The same hardening headers as the desktop host.
            response.addHeader("X-Content-Type-Options", "nosniff")
            response.addHeader("Referrer-Policy", "no-referrer")
            response.addHeader("X-Frame-Options", "DENY")
            response.addHeader(
                "Content-Security-Policy",
                "default-src 'self'; script-src 'self' 'unsafe-inline'; " +
                    "style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; " +
                    "media-src 'self' blob:; connect-src 'self' ws: wss:; " +
                    "frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
            )
            return response
        }

        private fun route(session: IHTTPSession): Response {
            val uri = session.uri
            if (uri == "/session/challenge") return handleChallenge(session)
            if (uri == "/session/logout") return handleLogout(session)
            if (uri == "/session") return handleSession(session)
            if (uri == "/logo.png") {
                val asset = service.assets.open("logo.png")
                val bytes = asset.readBytes()
                asset.close()
                return newFixedLengthResponse(
                    Response.Status.OK, "image/png",
                    ByteArrayInputStream(bytes), bytes.size.toLong()
                )
            }
            if (uri == "/" || uri == "/index.html") return serveViewer()
            authorize(session)?.let { return it }
            if (uri == "/info") {
                val prefs = service.getSharedPreferences("officerdp", MODE_PRIVATE)
                val alias = prefs.getString("alias", "Android") ?: "Android"
                val port = prefs.getInt("port", DEFAULT_PORT)
                val body = JSONObject()
                    .put("peerId", peerId)
                    .put("alias", alias)
                    .put("status", "online")
                    .put("port", port)
                    .put("version", VERSION)
                    .put("platform", "android")
                    .put("input", InputAccessibilityService.instance != null)
                    // Key events may carry "mods" (ctrl/alt/shift).
                    .put("keys", JSONArray(listOf("mods")))
                return newFixedLengthResponse(
                    Response.Status.OK, "application/json", body.toString()
                )
            }
            return when (uri) {
                "/frame.png" -> {
                    // PNG is encoded on demand: most guests only need JPEG.
                    val bytes = frameRef.get() ?: encodePng()
                    if (bytes == null) noFrame()
                    else newFixedLengthResponse(
                        Response.Status.OK, "image/png",
                        ByteArrayInputStream(bytes), bytes.size.toLong()
                    )
                }
                "/frame.jpg" -> {
                    val have = session.headers["if-none-match"]
                    val shot = service.picture(have, session.parms.containsKey("wait"))
                    if (shot == null) noFrame()
                    else if (shot.tag.isNotEmpty() && have == shot.tag) {
                        newFixedLengthResponse(Response.Status.NOT_MODIFIED, "image/jpeg", "")
                    } else {
                        val response = newFixedLengthResponse(
                            Response.Status.OK, "image/jpeg",
                            ByteArrayInputStream(shot.bytes), shot.bytes.size.toLong()
                        )
                        response.addHeader("ETag", shot.tag)
                        response.addHeader("Cache-Control", "no-store")
                        response.addHeader("X-Frame-Age", shot.age.toString())
                        response
                    }
                }
                "/input" -> handleInput(session)
                "/clipboard" -> handleClipboard(session)
                "/files" -> handleFiles()
                "/download" -> handleDownload(session)
                "/upload" -> handleUpload(session)
                "/health" -> newFixedLengthResponse(
                    Response.Status.OK, "application/json", "{\"status\":\"ok\"}"
                )
                else -> newFixedLengthResponse(
                    Response.Status.NOT_FOUND, "text/plain", "not found"
                )
            }
        }

        private fun noFrame(): Response = newFixedLengthResponse(
            Response.Status.SERVICE_UNAVAILABLE, "text/plain", "no frame"
        )

        /** The guest UI is the same page the desktop host serves. */
        private fun serveViewer(): Response {
            return try {
                val asset = service.assets.open("viewer.html")
                val bytes = asset.readBytes()
                asset.close()
                newFixedLengthResponse(
                    Response.Status.OK, "text/html; charset=utf-8",
                    ByteArrayInputStream(bytes), bytes.size.toLong()
                )
            } catch (e: Exception) {
                newFixedLengthResponse(
                    Response.Status.NOT_FOUND, "text/plain", "no viewer"
                )
            }
        }

        private fun encodePng(): ByteArray? = service.encodeFramePng()


        // -- clipboard and file transfer (parity with the desktop host) ------
        private val inbox: File
            get() = inboxDir(service)

        private fun insufficientStorage(): Response = newFixedLengthResponse(
            object : Response.IStatus {
                override fun getDescription() = "507 Insufficient Storage"
                override fun getRequestStatus() = 507
            },
            "text/plain", "the shared inbox is full: clear it in Remote Setu settings on the device"
        )

        private fun bodyText(session: IHTTPSession): String {
            val map = HashMap<String, String>()
            try {
                session.parseBody(map)
            } catch (_: Exception) {
            }
            return map["postData"] ?: ""
        }

        private fun handleClipboard(session: IHTTPSession): Response {
            if (session.method == NanoHTTPD.Method.POST) {
                val tooLarge = newFixedLengthResponse(
                    Response.Status.PAYLOAD_TOO_LARGE, "text/plain", "clipboard text is too large"
                )
                val length = session.headers["content-length"]?.toLongOrNull() ?: 0L
                // JSON escaping can at most make the body six times larger.
                if (length > MAX_CLIPBOARD_BYTES * 6L) return tooLarge
                val text = try {
                    JSONObject(bodyText(session)).optString("text")
                } catch (_: Exception) {
                    return newFixedLengthResponse(
                        Response.Status.BAD_REQUEST, "text/plain", "bad request"
                    )
                }
                if (text.length * 2L > MAX_CLIPBOARD_BYTES) return tooLarge
                // The clipboard must be touched on the main thread. A failure
                // there must never take the whole host down.
                Handler(Looper.getMainLooper()).post {
                    try {
                        val cm = service.getSystemService(ClipboardManager::class.java)
                        cm.setPrimaryClip(ClipData.newPlainText("Remote Setu", text))
                    } catch (e: RuntimeException) {
                        android.util.Log.w("OfficeRDP", "clipboard write failed: ${e.javaClass.simpleName}")
                    }
                }
                return newFixedLengthResponse(Response.Status.NO_CONTENT, "text/plain", "")
            }
            // Android 10+ only lets the focused app (or the keyboard) read the
            // clipboard. A direct read works while Remote Setu is on screen;
            // otherwise the accessibility service takes focus for a moment
            // to read it. Without that service there is no way to read it.
            var text = readClipboard()
            val a11y = InputAccessibilityService.instance
            if (text.isEmpty() && a11y != null) text = a11y.readClipboard()
            val body = JSONObject().put("text", text)
            if (text.isEmpty()) {
                body.put("available", a11y != null)
                body.put("reason",
                    if (a11y == null) "accessibility permission required to read this device's clipboard"
                    else "clipboard is empty or could not be read")
            }
            return newFixedLengthResponse(
                Response.Status.OK, "application/json", body.toString()
            )
        }

        /** Reads the clipboard on the main thread and waits for the result. */
        private fun readClipboard(): String {
            val latch = java.util.concurrent.CountDownLatch(1)
            val holder = arrayOfNulls<String>(1)
            Handler(Looper.getMainLooper()).post {
                try {
                    val cm = service.getSystemService(ClipboardManager::class.java)
                    holder[0] = cm.primaryClip
                        ?.takeIf { it.itemCount > 0 }
                        ?.getItemAt(0)
                        ?.coerceToText(service)
                        ?.toString() ?: ""
                } catch (_: Exception) {
                    holder[0] = ""
                }
                latch.countDown()
            }
            latch.await(1, TimeUnit.SECONDS)
            return holder[0] ?: ""
        }

        private fun handleFiles(): Response {
            val names = inbox.listFiles()
                ?.filter { it.isFile }
                ?.map { it.name }
                ?.sorted()
                ?: emptyList()
            return newFixedLengthResponse(
                Response.Status.OK, "application/json", JSONArray(names).toString()
            )
        }

        private fun handleDownload(session: IHTTPSession): Response {
            val raw = session.parameters["name"]?.firstOrNull() ?: ""
            val file = File(inbox, File(raw).name)
            if (!file.isFile) {
                return newFixedLengthResponse(
                    Response.Status.NOT_FOUND, "text/plain", "not found"
                )
            }
            val response = newFixedLengthResponse(
                Response.Status.OK, "application/octet-stream",
                FileInputStream(file), file.length()
            )
            // Downloads must not render inline; strip quotes from the name so
            // the header stays valid.
            response.addHeader(
                "Content-Disposition",
                "attachment; filename=\"${file.name.replace("\"", "")}\""
            )
            return response
        }

        private fun handleUpload(session: IHTTPSession): Response {
            val length = session.headers["content-length"]?.toLongOrNull() ?: 0L
            if (length <= 0L) {
                return newFixedLengthResponse(
                    Response.Status.LENGTH_REQUIRED, "text/plain", "content-length required"
                )
            }
            if (length > 256L * 1024 * 1024) {
                return newFixedLengthResponse(
                    Response.Status.PAYLOAD_TOO_LARGE, "text/plain", "too large"
                )
            }
            val files = HashMap<String, String>()
            try {
                session.parseBody(files)
            } catch (e: Exception) {
                return newFixedLengthResponse(
                    Response.Status.BAD_REQUEST, "text/plain", "invalid upload"
                )
            }
            val part = files.entries.firstOrNull { it.key != "postData" && it.value.isNotEmpty() }
            val tmp = part?.value ?: files.values.firstOrNull { it.isNotEmpty() }
            // The guest may name the file explicitly (?name=). Otherwise the
            // multipart filename is used, as on the desktop host.
            val requested = session.parameters["name"]?.firstOrNull()
                ?.takeIf { it.isNotEmpty() }
                ?: part?.let { session.parameters[it.key]?.firstOrNull() }?.takeIf { it.isNotEmpty() }
                ?: "upload.bin"
            val safeName = File(requested.replace('\\', '/')).name.trimStart('.')
            if (safeName.isEmpty()) {
                return newFixedLengthResponse(
                    Response.Status.BAD_REQUEST, "text/plain", "invalid file name"
                )
            }
            val target = File(inbox, safeName)
            try {
                if (tmp != null && File(tmp).isFile) {
                    val temporary = File(tmp)
                    if (temporary.length() > 256L * 1024 * 1024) {
                        return newFixedLengthResponse(
                            Response.Status.PAYLOAD_TOO_LARGE, "text/plain", "too large"
                        )
                    }
                    if (!makeInboxRoom(service, temporary.length(), target)) return insufficientStorage()
                    temporary.copyTo(target, overwrite = true)
                } else {
                    val raw = files["postData"]
                        ?: return newFixedLengthResponse(
                            Response.Status.BAD_REQUEST, "text/plain", "missing file"
                        )
                    val bytes = raw.toByteArray()
                    if (bytes.size > 256L * 1024 * 1024) {
                        return newFixedLengthResponse(
                            Response.Status.PAYLOAD_TOO_LARGE, "text/plain", "too large"
                        )
                    }
                    if (!makeInboxRoom(service, bytes.size.toLong(), target)) return insufficientStorage()
                    target.writeBytes(bytes)
                }
            } catch (e: Exception) {
                return newFixedLengthResponse(
                    Response.Status.INTERNAL_ERROR, "text/plain", "could not store upload"
                )
            }
            return newFixedLengthResponse(Response.Status.NO_CONTENT, "text/plain", "")
        }

        private fun handleInput(session: IHTTPSession): Response {
            val body = HashMap<String, String>()
            try {
                session.parseBody(body)
            } catch (_: Exception) {
            }
            val raw = body["postData"] ?: ""
            val ev = try {
                JSONObject(raw)
            } catch (_: Exception) {
                JSONObject()
            }
            val a11y = InputAccessibilityService.instance
            if (a11y == null) {
                // Never report success for input that was not delivered: the
                // guest would believe the tap/keystroke worked.
                return newFixedLengthResponse(
                    Response.Status.FORBIDDEN, "text/plain",
                    "accessibility permission required: turn on Remote Setu under Accessibility"
                )
            }
            val type = ev.optString("type")
            val width = frameWidth.get().coerceAtLeast(1)
            val height = frameHeight.get().coerceAtLeast(1)
            val x = ev.optDouble("x", 0.0).toFloat().let { if (it <= 1f) it * width else it }
            val y = ev.optDouble("y", 0.0).toFloat().let { if (it <= 1f) it * height else it }
            if (type == "move" || type == "click" || type == "down" || type == "up" || type == "wheel") {
                service.pointerBlockReason()?.let {
                    return newFixedLengthResponse(Response.Status.CONFLICT, "text/plain", it)
                }
            }
            when (type) {
                "move" -> a11y.pointerMove(x, y)
                "click" -> a11y.tap(x, y)
                "down" -> a11y.pointerDown(x, y)
                "up" -> a11y.pointerUp(x, y)
                "key" -> {
                    val mods = ev.optJSONArray("mods")
                    val names = HashSet<String>()
                    if (mods != null) for (i in 0 until mods.length()) names.add(mods.optString(i).lowercase())
                    a11y.key(ev.optString("key"), names)
                }
                "text" -> a11y.insertText(ev.optString("text"))
                "wheel" -> a11y.scroll(ev.optInt("delta", 1))
                else -> return newFixedLengthResponse(
                    Response.Status.BAD_REQUEST, "text/plain", "unknown input type"
                )
            }
            return newFixedLengthResponse(Response.Status.NO_CONTENT, "text/plain", "")
        }
    }
}
