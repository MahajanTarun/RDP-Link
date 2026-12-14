package io.github.mahajantarun.rdplink

import android.Manifest
import android.app.Activity
import android.app.AlertDialog
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.view.accessibility.AccessibilityManager
import android.accessibilityservice.AccessibilityServiceInfo
import android.content.pm.PackageManager
import android.graphics.Color
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.provider.Settings
import android.view.View
import android.view.WindowInsets
import android.view.WindowInsetsController
import android.widget.ArrayAdapter
import android.widget.Button
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.ListView
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import java.net.HttpURLConnection
import java.net.URL
import java.security.SecureRandom
import kotlin.concurrent.thread
import org.json.JSONObject

class MainActivity : Activity() {
    private val REQUEST_CODE = 1001
    private val NOTIFICATION_REQUEST = 1002
    private lateinit var projectionManager: MediaProjectionManager
    private lateinit var peerIdView: TextView
    private lateinit var passwordView: EditText
    private lateinit var portView: EditText
    private lateinit var rendezvousView: EditText
    private lateinit var statusView: TextView
    private lateinit var urlView: EditText
    private lateinit var recentView: ListView
    private lateinit var lanView: TextView
    private var tab = "share"
    private lateinit var headerView: View
    private lateinit var actionBarView: View
    private lateinit var scrollContentView: View
    private var headerBasePadding = IntArray(4)
    private var actionBarBasePadding = IntArray(4)
    private var scrollBasePadding = IntArray(4)

    private val prefs by lazy { getSharedPreferences("officerdp", Context.MODE_PRIVATE) }

    private var sharing = false
    private val ui = Handler(Looper.getMainLooper())
    private val statusTick = object : Runnable {
        override fun run() {
            sharing = isHostRunning()
            showState()
            ui.postDelayed(this, 2000)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_main)
        configureEdgeToEdge()
        projectionManager = getSystemService(MEDIA_PROJECTION_SERVICE) as MediaProjectionManager

        peerIdView = findViewById(R.id.peerId)
        passwordView = findViewById(R.id.password)
        if (Build.VERSION.SDK_INT >= 35) {
            // Android 15+ blacks out a shared app that contains a password box.
            // The dots stay hidden, and a viewer has already used this password.
            passwordView.setContentSensitivity(View.CONTENT_SENSITIVITY_NOT_SENSITIVE)
        }
        portView = findViewById(R.id.port)
        rendezvousView = findViewById(R.id.rendezvous)
        statusView = findViewById(R.id.status)
        urlView = findViewById(R.id.url)
        recentView = findViewById(R.id.recentList)
        lanView = findViewById(R.id.lanAddress)
        headerView = findViewById(R.id.header)
        actionBarView = findViewById(R.id.actionBar)
        scrollContentView = findViewById(R.id.scrollContent)
        installSystemBarInsets()
        peerIdView.text = PeerIdentity.get(this)
        passwordView.setText(prefs.getString("password", "") ?: "")
        portView.setText(prefs.getInt("port", HostService.DEFAULT_PORT).toString())
        rendezvousView.setText(prefs.getString("rendezvous", "") ?: "")
        urlView.setText(savedInstanceState?.getString("url") ?: "")

        findViewById<Button>(R.id.copyId).setOnClickListener {
            copy(peerIdView.text.toString(), "Remote Setu ID")
        }
        findViewById<Button>(R.id.copyLan).setOnClickListener {
            copy(lanView.text.toString(), "Address")
        }
        findViewById<Button>(R.id.copyPassword).setOnClickListener {
            copy(passwordView.text.toString(), "Password", secret = true)
        }
        findViewById<Button>(R.id.showPassword).setOnClickListener {
            val show = passwordView.transformationMethod != null
            passwordView.transformationMethod =
                if (show) null else android.text.method.PasswordTransformationMethod.getInstance()
            (it as Button).text = if (show) "Hide" else "Show"
            passwordView.setSelection(passwordView.text.length)
        }
        findViewById<Button>(R.id.genPassword).setOnClickListener {
            passwordView.setText(randomPassword())
            saveSettings()
        }
        findViewById<Button>(R.id.startHost).setOnClickListener {
            saveSettings()
            requestNotificationPermission()
            startActivityForResult(projectionManager.createScreenCaptureIntent(), REQUEST_CODE)
        }
        findViewById<Button>(R.id.stopHost).setOnClickListener {
            sharing = false
            prefs.edit().putBoolean("sharing", false).remove("host_heartbeat").apply()
            stopService(Intent(this, HostService::class.java))
            showState()
        }
        findViewById<Button>(R.id.enableA11y).setOnClickListener {
            startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
            toast("Turn on Remote Setu in this list")
        }
        findViewById<Button>(R.id.setupBtn).setOnClickListener { showSetup() }
        findViewById<Button>(R.id.inboxClear).setOnClickListener {
            android.app.AlertDialog.Builder(this)
                .setTitle("Clear received files?")
                .setMessage("Files sent to this device by connected devices are deleted. This cannot be undone.")
                .setPositiveButton("Clear") { _, _ ->
                    HostService.clearInbox(this)
                    showInbox()
                }
                .setNegativeButton("Cancel", null)
                .show()
        }

        val appearance = findViewById<Button>(R.id.appearanceBtn)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            val names = listOf("Automatic", "Light", "Dark")
            val modes = listOf(
                android.app.UiModeManager.MODE_NIGHT_AUTO,
                android.app.UiModeManager.MODE_NIGHT_NO,
                android.app.UiModeManager.MODE_NIGHT_YES
            )
            val now = prefs.getInt("appearance", 0).coerceIn(0, 2)
            appearance.text = "Appearance: ${names[now]}"
            appearance.setOnClickListener {
                val next = (prefs.getInt("appearance", 0) + 1) % 3
                prefs.edit().putInt("appearance", next).apply()
                appearance.text = "Appearance: ${names[next]}"
                getSystemService(android.app.UiModeManager::class.java)
                    .setApplicationNightMode(modes[next])
            }
        } else {
            // Older Android versions follow the system setting.
            appearance.visibility = View.GONE
        }

        findViewById<Button>(R.id.go).setOnClickListener {
            openViewer(urlView.text.toString().trim())
        }

        recentView.setOnItemClickListener { _, _, position, _ ->
            val target = recentItems().getOrNull(position) ?: return@setOnItemClickListener
            urlView.setText(target)
            openViewer(target)
        }
        recentView.setOnItemLongClickListener { _, _, position, _ ->
            val items = recentItems().toMutableList()
            if (position in items.indices) {
                val removed = items.removeAt(position)
                saveRecent(items)
                refreshRecent()
                toast("Removed $removed")
            }
            true
        }
        refreshRecent()

        // -- bottom navigation / tabs ---------------------------------------
        // The landscape and tablet layouts show everything at once: no tabs.
        tab = savedInstanceState?.getString("tab") ?: "share"
        for (name in listOf("share", "connect", "settings")) {
            findViewById<View?>(navId(name))?.setOnClickListener { showTab(name) }
        }
        showTab(tab)

        if (savedInstanceState == null) {
            intent?.getStringExtra("rendezvous")?.let { relay ->
                rendezvousView.setText(relay)
                saveSettings()
            }

            // Test/deployment helper: adb ... --es seed "host1:8088,host2:8088"
            intent?.getStringExtra("seed")?.let { seed ->
                val items = recentItems().toMutableList()
                seed.split(',').map { it.trim() }.filter { it.isNotEmpty() }.forEach { entry ->
                    items.remove(entry)
                    items.add(0, entry)
                }
                saveRecent(items)
                refreshRecent()
            }
        }

        sharing = isHostRunning()
        showState()

        if (prefs.getString("password", "").isNullOrEmpty()) {
            passwordView.setText(randomPassword())
            saveSettings()
        }
    }

    private fun navId(name: String) = when (name) {
        "connect" -> R.id.navConnect
        "settings" -> R.id.navSettings
        else -> R.id.navShare
    }

    private fun showTab(name: String) {
        tab = name
        // The landscape and tablet layouts show everything at once: no tabs.
        if (findViewById<View?>(R.id.bottomNav) != null) {
            for ((key, page) in listOf("share" to R.id.tabShare, "connect" to R.id.tabConnect,
                                       "settings" to R.id.tabSettings)) {
                findViewById<View>(page).visibility = if (key == name) View.VISIBLE else View.GONE
                findViewById<TextView>(navId(key)).setTextColor(resources.getColor(
                    if (key == name) R.color.antd_primary else R.color.antd_text_secondary, theme))
            }
        }
        showActions()
    }

    /** Show only the actions that apply now. */
    private fun showActions() {
        val tabs = findViewById<View?>(R.id.bottomNav) != null
        fun show(id: Int, on: Boolean) {
            findViewById<View>(id).visibility = if (on) View.VISIBLE else View.GONE
        }
        val share = !tabs || tab == "share"
        show(R.id.startHost, share && !sharing)
        show(R.id.stopHost, share && sharing)
        show(R.id.go, !tabs || tab == "connect")
        show(R.id.actionBar, !tabs || tab != "settings")
        show(R.id.enableA11y, !accessibilityServiceEnabled())
        // The password and port are fixed while sharing is using them.
        passwordView.isEnabled = !sharing
        portView.isEnabled = !sharing
        findViewById<View>(R.id.genPassword).isEnabled = !sharing
    }

    /** One status line, worded the same way as the desktop app. */
    private fun showState() {
        val error = prefs.getString("host_error", "").orEmpty()
        val ready = prefs.getBoolean("host_ready", false)
        val control = InputAccessibilityService.instance != null
        lanView.text = if (sharing && ready) lanAddress() else "Not sharing"
        findViewById<View>(R.id.copyLan).isEnabled = sharing && ready
        when {
            sharing && !ready -> setStatus("Starting…")
            sharing && control -> setStatus("Sharing this screen", "success")
            sharing -> setStatus("Sharing, view only")
            error.isNotEmpty() -> setStatus(error, "error")
            else -> setStatus("Not sharing")
        }
    }

    private fun lanAddress(): String {
        val port = prefs.getInt("port", HostService.DEFAULT_PORT)
        val ip = try {
            java.net.NetworkInterface.getNetworkInterfaces().toList()
                .filter { it.isUp && !it.isLoopback }
                .sortedByDescending { it.name.startsWith("wlan") }
                .flatMap { it.inetAddresses.toList() }
                .firstOrNull { it is java.net.Inet4Address && it.isSiteLocalAddress }
                ?.hostAddress
        } catch (_: Exception) {
            null
        }
        return if (ip == null) "Not on a local network" else "https://$ip:$port"
    }

    private fun copy(value: String, label: String, secret: Boolean = false) {
        val clip = ClipData.newPlainText("Remote Setu", value)
        if (secret && Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            // Keeps the password out of Android's clipboard preview.
            clip.description.extras = android.os.PersistableBundle().apply {
                putBoolean(android.content.ClipDescription.EXTRA_IS_SENSITIVE, true)
            }
        }
        getSystemService(ClipboardManager::class.java).setPrimaryClip(clip)
        toast("$label copied")
    }

    // -- setup ---------------------------------------------------------------
    private fun showSetup() {
        val density = resources.displayMetrics.density
        fun dp(v: Int) = (v * density).toInt()
        val dialog = AlertDialog.Builder(this)
            .setTitle("Permissions")
            .setNegativeButton("Close", null)
            .create()

        val scroll = ScrollView(this)
        val col = LinearLayout(this)
        col.orientation = LinearLayout.VERTICAL
        col.setPadding(dp(20), dp(12), dp(20), dp(12))
        scroll.addView(col)

        fun addRow(title: String, detail: String, ok: Boolean, action: String,
                   onClick: (() -> Unit)?) {
            val card = LinearLayout(this)
            card.orientation = LinearLayout.VERTICAL
            card.setPadding(dp(4), dp(12), dp(4), dp(12))
            val head = LinearLayout(this)
            head.orientation = LinearLayout.HORIZONTAL
            head.gravity = android.view.Gravity.CENTER_VERTICAL
            val name = TextView(this)
            name.text = title
            name.textSize = 15f
            name.setTextColor(resources.getColor(R.color.antd_text, theme))
            name.setTypeface(null, android.graphics.Typeface.BOLD)
            name.layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f)
            val tag = TextView(this)
            tag.text = if (ok) "Ready" else "Action needed"
            tag.textSize = 12f
            tag.setTextColor(resources.getColor(
                if (ok) R.color.antd_success_text else R.color.antd_warning_text, theme))
            tag.setBackgroundResource(
                if (ok) R.drawable.bg_tag_success else R.drawable.bg_tag_neutral)
            tag.setPadding(dp(8), dp(2), dp(8), dp(2))
            head.addView(name)
            head.addView(tag)
            card.addView(head)
            val sub = TextView(this)
            sub.text = detail
            sub.textSize = 12f
            sub.setTextColor(resources.getColor(R.color.antd_text_secondary, theme))
            sub.setPadding(0, dp(4), 0, 0)
            card.addView(sub)
            if (onClick != null) {
                val button = Button(this, null, 0, R.style.OfficeButton)
                button.text = action
                button.layoutParams = LinearLayout.LayoutParams(
                    LinearLayout.LayoutParams.WRAP_CONTENT,
                    LinearLayout.LayoutParams.WRAP_CONTENT)
                button.setPadding(dp(14), dp(4), dp(14), dp(4))
                val wrap = LinearLayout(this)
                wrap.setPadding(0, dp(8), 0, 0)
                wrap.addView(button)
                button.setOnClickListener { dialog.dismiss(); onClick() }
                card.addView(wrap)
            }
            val divider = View(this)
            divider.layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, dp(1))
            divider.setBackgroundColor(resources.getColor(R.color.antd_border_secondary, theme))
            col.addView(card)
            col.addView(divider)
        }

        val a11y = InputAccessibilityService.instance != null || accessibilityServiceEnabled()
        addRow("Control (Accessibility)",
            if (a11y) "Allowed"
            else "Lets the connected device tap and type here",
            a11y, "Open settings") {
            startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
        }

        val notif = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) ==
                PackageManager.PERMISSION_GRANTED
        } else true
        addRow("Notifications",
            if (notif) "Allowed"
            else "Shows when this screen is being shared",
            notif, "Allow") {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
                requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS),
                    NOTIFICATION_REQUEST)
            }
        }

        val pm = getSystemService(POWER_SERVICE) as android.os.PowerManager
        val battery = pm.isIgnoringBatteryOptimizations(packageName)
        addRow("Battery",
            if (battery) "Long sessions keep running"
            else "Stops Android pausing long sessions",
            battery, "Open settings") {
            startActivity(Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS))
        }

        addRow("Screen sharing",
            "Android asks every time you start sharing.",
            true, "", null)

        dialog.setView(scroll)
        dialog.show()
    }

    // -- recents -------------------------------------------------------------
    private fun recentItems(): List<String> =
        prefs.getString("recent", "")
            ?.split('\n')
            ?.filter { it.isNotBlank() }
            ?: emptyList()

    private fun saveRecent(items: List<String>) {
        prefs.edit().putString("recent", items.take(8).joinToString("\n")).apply()
    }

    private fun remember(target: String) {
        val items = recentItems().toMutableList()
        items.remove(target)
        items.add(0, target)
        saveRecent(items)
        refreshRecent()
    }

    private fun refreshRecent() {
        val adapter = ArrayAdapter(
            this, android.R.layout.simple_list_item_1, recentItems()
        )
        recentView.adapter = adapter
    }

    private fun openViewer(raw: String) {
        if (raw.isBlank()) {
            toast("Enter an address or Remote Setu ID")
            return
        }
        var target = raw
        if (!target.startsWith("http")) {
            val digits = target.replace(" ", "")
            if (digits.length == 9 && digits.all { it.isDigit() }) {
                resolvePeer(digits)
                return
            }
            target = "http://$target"
        }
        val checked = checkedAddress(target)
        if (checked == null) {
            toast("That is not a valid address. Use host:port or a 9-digit Remote Setu ID.")
            return
        }
        remember(checked)
        startActivity(
            Intent(this, ViewerActivity::class.java).putExtra(ViewerActivity.EXTRA_URL, checked)
        )
    }

    /**
     * Returns the address in a form the viewer can open, or null when it is
     * not one (two addresses run together, a port out of range, spaces…).
     * A host without a port gets the Remote Setu port.
     */
    private fun checkedAddress(target: String): String? {
        if (target.any { it.isWhitespace() }) return null
        val uri = try { java.net.URI(target) } catch (_: Exception) { return null }
        val host = uri.host ?: return null
        if (uri.scheme != "http" && uri.scheme != "https") return null
        if (uri.userInfo != null) return null
        // host:port:more parses as a registry authority with no host; a host
        // such as 127.0.0.1:18090127.0.0.1 is caught by the checks below.
        if (!Regex("^[A-Za-z0-9.-]+$|^\\[[0-9A-Fa-f:.]+]$").matches(host)) return null
        if (Regex("^[0-9.]+$").matches(host) &&
            !Regex("^(\\d{1,3})(\\.\\d{1,3}){3}$").matches(host)) return null
        if (uri.port > 65535) return null
        if (uri.port == -1) {
            if (uri.authority != host) return null // a malformed port
            if (uri.scheme == "http") {
                return target.replaceFirst(host, "$host:${HostService.DEFAULT_PORT}")
            }
        }
        return target
    }

    /** Resolve a 9-digit ID through the configured rendezvous/relay. */
    private fun resolvePeer(digits: String) {
        val base = rendezvousView.text.toString().trim().trimEnd('/')
        if (base.isEmpty()) {
            toast("Set a relay address in Settings first")
            return
        }
        toast("Finding $digits…")
        thread {
            val resolved = try {
                val url = URL("$base/resolve?peerId=$digits")
                val conn = url.openConnection() as HttpURLConnection
                conn.connectTimeout = 6000
                conn.readTimeout = 6000
                val body = conn.inputStream.bufferedReader().use { it.readText() }
                val json = JSONObject(body)
                json.optString("url").ifEmpty { json.optString("addr") }
            } catch (_: Exception) {
                ""
            }
            runOnUiThread {
                if (resolved.isEmpty()) {
                    toast("Could not find $digits")
                } else {
                    var target = resolved
                    if (!target.startsWith("http")) target = "http://$target"
                    val checked = checkedAddress(target)
                    if (checked == null) {
                        toast("The relay returned an address that cannot be opened")
                        return@runOnUiThread
                    }
                    remember(checked)
                    startActivity(
                        Intent(this, ViewerActivity::class.java)
                            .putExtra(ViewerActivity.EXTRA_URL, checked)
                    )
                }
            }
        }
    }

    /**
     * Draw edge-to-edge, then apply the status/navigation/cutout insets to the
     * header and action bar. This keeps the bottom buttons above the 3-button
     * navigation bar and above the keyboard on every Android version.
     */
    private fun configureEdgeToEdge() {
        window.statusBarColor = Color.TRANSPARENT
        window.navigationBarColor = Color.TRANSPARENT
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            window.setDecorFitsSystemWindows(false)
        }
        window.decorView?.let { decor ->
            @Suppress("DEPRECATION")
            val night = resources.configuration.uiMode and
                android.content.res.Configuration.UI_MODE_NIGHT_MASK ==
                android.content.res.Configuration.UI_MODE_NIGHT_YES
            val lightBars = if (night) 0 else
                View.SYSTEM_UI_FLAG_LIGHT_STATUS_BAR or View.SYSTEM_UI_FLAG_LIGHT_NAVIGATION_BAR
            @Suppress("DEPRECATION")
            decor.systemUiVisibility = (
                View.SYSTEM_UI_FLAG_LAYOUT_STABLE or
                    View.SYSTEM_UI_FLAG_LAYOUT_FULLSCREEN or
                    View.SYSTEM_UI_FLAG_LAYOUT_HIDE_NAVIGATION or
                    lightBars
                )
        }
    }

    private fun installSystemBarInsets() {
        headerBasePadding = intArrayOf(
            headerView.paddingLeft, headerView.paddingTop,
            headerView.paddingRight, headerView.paddingBottom
        )
        actionBarBasePadding = intArrayOf(
            actionBarView.paddingLeft, actionBarView.paddingTop,
            actionBarView.paddingRight, actionBarView.paddingBottom
        )
        scrollBasePadding = intArrayOf(
            scrollContentView.paddingLeft, scrollContentView.paddingTop,
            scrollContentView.paddingRight, scrollContentView.paddingBottom
        )
        val nav = findViewById<View?>(R.id.bottomNav)
        val navBasePadding = intArrayOf(
            nav?.paddingLeft ?: 0, nav?.paddingTop ?: 0,
            nav?.paddingRight ?: 0, nav?.paddingBottom ?: 0
        )
        val root = findViewById<View>(R.id.root)
        root.setOnApplyWindowInsetsListener { _, insets ->
            val left: Int
            val top: Int
            val right: Int
            val bottom: Int
            val imeBottom: Int
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
                val bars = insets.getInsets(
                    WindowInsets.Type.systemBars() or WindowInsets.Type.displayCutout()
                )
                left = bars.left
                top = bars.top
                right = bars.right
                bottom = bars.bottom
                imeBottom = insets.getInsets(WindowInsets.Type.ime()).bottom
            } else {
                @Suppress("DEPRECATION")
                left = insets.systemWindowInsetLeft
                @Suppress("DEPRECATION")
                top = insets.systemWindowInsetTop
                @Suppress("DEPRECATION")
                right = insets.systemWindowInsetRight
                @Suppress("DEPRECATION")
                bottom = insets.systemWindowInsetBottom
                imeBottom = 0
            }
            headerView.setPadding(
                headerBasePadding[0] + left,
                headerBasePadding[1] + top,
                headerBasePadding[2] + right,
                headerBasePadding[3]
            )
            actionBarView.setPadding(
                actionBarBasePadding[0] + left,
                actionBarBasePadding[1],
                actionBarBasePadding[2] + right,
                actionBarBasePadding[3] + if (nav == null) maxOf(bottom, imeBottom)
                    else maxOf(0, imeBottom - nav.height)
            )
            // The tabs are the lowest row, so they carry the system inset.
            nav?.setPadding(
                navBasePadding[0] + left, navBasePadding[1],
                navBasePadding[2] + right, navBasePadding[3] + bottom
            )
            scrollContentView.setPadding(
                scrollBasePadding[0] + left,
                scrollBasePadding[1],
                scrollBasePadding[2] + right,
                scrollBasePadding[3]
            )
            insets
        }
        root.requestApplyInsets()
    }

    /** A host service writes a heartbeat every few seconds; a stale value
     *  means the service was killed, so the UI must not pretend it is live. */
    private fun isHostRunning(): Boolean {
        if (!prefs.getBoolean("sharing", false)) return false
        val heartbeat = prefs.getLong("host_heartbeat", 0L)
        return heartbeat > 0L &&
            System.currentTimeMillis() - heartbeat < 20_000L
    }

    override fun onSaveInstanceState(outState: Bundle) {
        super.onSaveInstanceState(outState)
        outState.putString("url", urlView.text.toString())
        outState.putString("tab", tab)
    }

    override fun onPause() {
        ui.removeCallbacks(statusTick)
        saveSettings()
        super.onPause()
    }

    /** Settings row: how much the guests' uploads use, of the allowed total. */
    private fun showInbox() {
        val used = HostService.inboxSize(this)
        val limit = HostService.INBOX_MAX_BYTES
        findViewById<TextView>(R.id.inboxInfo).text =
            if (used == 0L) "None. Up to ${android.text.format.Formatter.formatShortFileSize(this, limit)} is kept; the oldest files are removed first."
            else "${android.text.format.Formatter.formatShortFileSize(this, used)} of " +
                "${android.text.format.Formatter.formatShortFileSize(this, limit)} used"
        findViewById<Button>(R.id.inboxClear).isEnabled = used > 0L
    }

    override fun onResume() {
        super.onResume()
        showInbox()
        sharing = isHostRunning()
        showState()
        // The accessibility service can bind a moment after the activity
        // resumes; keep the tag in sync while the screen is visible.
        ui.removeCallbacks(statusTick)
        ui.postDelayed(statusTick, 800)
    }

    /** Ant Design "Tag" styling for the status line. */
    private fun setStatus(text: String, kind: String = "neutral") {
        showActions()
        statusView.text = text
        val (background, foreground) = when (kind) {
            "success" -> R.drawable.bg_tag_success to R.color.antd_success_text
            "error" -> R.drawable.bg_tag_error to R.color.antd_error_text
            else -> R.drawable.bg_tag_neutral to R.color.antd_text_secondary
        }
        statusView.setBackgroundResource(background)
        statusView.setTextColor(resources.getColor(foreground, theme))
    }

    private fun accessibilityServiceEnabled(): Boolean {
        val manager = getSystemService(AccessibilityManager::class.java)
        val viaManager = manager
            ?.getEnabledAccessibilityServiceList(AccessibilityServiceInfo.FEEDBACK_ALL_MASK)
            ?.any { it.resolveInfo.serviceInfo.packageName == packageName }
            ?: false
        if (viaManager) return true
        // Fall back to the secure setting, which is readable without a
        // permission and survives before the manager refreshes its cache.
        val enabled = Settings.Secure.getString(
            contentResolver, Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES
        ) ?: return false
        val component = "$packageName/${InputAccessibilityService::class.java.name}"
        return enabled.split(':').any { it.equals(component, ignoreCase = true) }
    }

    private fun saveSettings() {
        val port = portView.text.toString().toIntOrNull() ?: HostService.DEFAULT_PORT
        prefs.edit()
            .putString("password", passwordView.text.toString())
            .putInt("port", port)
            .putString("rendezvous", rendezvousView.text.toString().trim())
            .apply()
    }

    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        if (requestCode == REQUEST_CODE && resultCode == RESULT_OK && data != null) {
            val intent = Intent(this, HostService::class.java)
            intent.putExtra("resultCode", resultCode)
            intent.putExtra("data", data)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
                startForegroundService(intent)
            } else {
                startService(intent)
            }
            sharing = true
            prefs.edit()
                .putBoolean("sharing", true)
                .putBoolean("host_ready", false)
                .remove("host_error")
                .putLong("host_heartbeat", System.currentTimeMillis())
                .apply()
            showState()
        } else if (requestCode == REQUEST_CODE) {
            sharing = false
            prefs.edit().putBoolean("sharing", false).remove("host_heartbeat")
                .putString("host_error", "Screen sharing was not approved. Try again.").apply()
            showState()
        }
    }

    private fun requestNotificationPermission() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), NOTIFICATION_REQUEST)
        }
    }

    private fun randomPassword(): String {
        // Same format as the desktop app: XXXX-XXXX-XXXX, no look-alikes.
        val alphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
        val r = SecureRandom()
        return (1..12).map { alphabet[r.nextInt(alphabet.length)] }
            .chunked(4).joinToString("-") { it.joinToString("") }
    }

    private fun toast(message: String) {
        Toast.makeText(this, message, Toast.LENGTH_SHORT).show()
    }
}
