package io.github.mahajantarun.rdplink

import android.accessibilityservice.AccessibilityService
import android.accessibilityservice.GestureDescription
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Intent
import android.graphics.Path
import android.graphics.PixelFormat
import android.graphics.PointF
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.PersistableBundle
import android.view.Gravity
import android.view.View
import android.view.WindowManager
import android.view.accessibility.AccessibilityEvent
import android.view.accessibility.AccessibilityNodeInfo
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

/**
 * Accessibility service used by the host to inject taps and keyboard input
 * from a remote guest. It performs gestures and text edits; to edit at the
 * cursor it reads the text of the focused field, which stays on the device.
 */
class InputAccessibilityService : AccessibilityService() {
    companion object {
        @Volatile
        var instance: InputAccessibilityService? = null
            private set
    }

    override fun onServiceConnected() {
        super.onServiceConnected()
        instance = this
        // Record the bind so the host UI can distinguish "enabled but the
        // system has not re-bound it yet" from "not enabled at all".
        getSharedPreferences("officerdp", MODE_PRIVATE).edit()
            .putBoolean("a11y_bound", true)
            .putLong("a11y_bound_at", System.currentTimeMillis())
            .apply()
    }

    override fun onUnbind(intent: Intent?): Boolean {
        if (instance === this) instance = null
        getSharedPreferences("officerdp", MODE_PRIVATE).edit()
            .putBoolean("a11y_bound", false)
            .apply()
        return super.onUnbind(intent)
    }

    override fun onDestroy() {
        if (instance === this) instance = null
        getSharedPreferences("officerdp", MODE_PRIVATE).edit()
            .putBoolean("a11y_bound", false)
            .apply()
        super.onDestroy()
    }

    /**
     * The clipboard of the host device.
     *
     * From Android 10 on, only the app whose window has focus (or the
     * keyboard) may read the clipboard; an accessibility service gets no
     * exemption. So on request the service shows an invisible 1x1 overlay
     * window of its own, reads the clipboard the moment that window gains
     * focus, and removes it again. Nothing is read unless a guest asks.
     */
    @Volatile
    private var cachedClipboard: String = ""

    /** Blocks for under a second. Must not be called on the main thread. */
    fun readClipboard(): String {
        val latch = CountDownLatch(1)
        val result = arrayOfNulls<String>(1)
        val main = Handler(Looper.getMainLooper())
        main.post {
            var view: View? = null
            var finished = false
            fun finish(read: Boolean) {
                if (finished) return
                finished = true
                if (read) result[0] = clipboardNow()
                try {
                    view?.let { getSystemService(WindowManager::class.java).removeViewImmediate(it) }
                } catch (_: Exception) {
                }
                latch.countDown()
            }
            try {
                view = object : View(this) {
                    override fun onWindowFocusChanged(hasWindowFocus: Boolean) {
                        super.onWindowFocusChanged(hasWindowFocus)
                        if (hasWindowFocus) finish(true)
                    }
                }
                val params = WindowManager.LayoutParams(
                    1, 1,
                    WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
                    // Focusable, but it takes no touches and leaves the
                    // on-screen keyboard of the app underneath alone.
                    WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE or
                        WindowManager.LayoutParams.FLAG_NOT_TOUCH_MODAL or
                        WindowManager.LayoutParams.FLAG_ALT_FOCUSABLE_IM,
                    PixelFormat.TRANSLUCENT
                )
                params.gravity = Gravity.TOP or Gravity.START
                getSystemService(WindowManager::class.java).addView(view, params)
                main.postDelayed({ finish(false) }, 600)
            } catch (_: Exception) {
                finish(false)
            }
        }
        latch.await(900, TimeUnit.MILLISECONDS)
        val text = result[0]
        if (text != null) {
            cachedClipboard = text
            return text
        }
        // Focus was refused (lock screen, another overlay): the last value
        // that could be read is the best answer left.
        return cachedClipboard
    }

    /** Null when the system refused the read, "" when the clipboard is empty. */
    private fun clipboardNow(): String? = try {
        val manager = getSystemService(ClipboardManager::class.java)
        val clip = manager?.primaryClip
        if (clip == null || clip.itemCount == 0) {
            if (manager?.hasPrimaryClip() == true) null else ""
        } else {
            clip.getItemAt(0).coerceToText(this)?.toString().orEmpty()
        }
    } catch (_: Exception) {
        null
    }

    override fun onAccessibilityEvent(event: AccessibilityEvent?) {}

    override fun onInterrupt() {}

    fun tap(x: Float, y: Float) {
        val path = Path().apply { moveTo(x, y) }
        val stroke = GestureDescription.StrokeDescription(path, 0, 50)
        val gesture = GestureDescription.Builder().addStroke(stroke).build()
        dispatchGesture(gesture, null, null)
    }

    @Volatile
    private var dragStart: PointF? = null

    @Volatile
    private var dragCurrent: PointF? = null

    /** Begin a press. The matching [pointerUp] decides tap versus drag. */
    fun pointerDown(x: Float, y: Float) {
        dragStart = PointF(x, y)
        dragCurrent = PointF(x, y)
    }

    /** Track the pointer while the button is held. */
    fun pointerMove(x: Float, y: Float) {
        if (dragStart != null) dragCurrent = PointF(x, y)
    }

    /** Finish a press: a small movement is a tap, a larger one is a swipe. */
    fun pointerUp(x: Float, y: Float) {
        val start = dragStart ?: return
        dragStart = null
        val end = dragCurrent ?: PointF(x, y)
        dragCurrent = null
        val dx = end.x - start.x
        val dy = end.y - start.y
        if (dx * dx + dy * dy < 64f) {
            tap(x, y)
            return
        }
        val path = Path().apply {
            moveTo(start.x, start.y)
            lineTo(end.x, end.y)
        }
        val stroke = GestureDescription.StrokeDescription(path, 0, 200)
        dispatchGesture(GestureDescription.Builder().addStroke(stroke).build(), null, null)
    }

    fun scroll(direction: Int) {
        val metrics = resources.displayMetrics
        val cx = metrics.widthPixels / 2f
        // Positive means scroll up, as on the desktop: the finger moves down.
        val upper = metrics.heightPixels * 0.35f
        val lower = metrics.heightPixels * 0.65f
        val startY = if (direction > 0) upper else lower
        val endY = if (direction > 0) lower else upper
        val path = Path().apply {
            moveTo(cx, startY)
            lineTo(cx, endY)
        }
        val stroke = GestureDescription.StrokeDescription(path, 0, 220)
        val gesture = GestureDescription.Builder().addStroke(stroke).build()
        dispatchGesture(gesture, null, null)
    }

    /**
     * A named key from the guest, optionally with modifiers ("ctrl", "alt",
     * "shift", "meta"). An accessibility service cannot send raw key events,
     * so each key is turned into the matching edit or navigation action.
     */
    fun key(name: String, mods: Set<String> = emptySet()) {
        val lower = name.lowercase()
        val shift = "shift" in mods
        if ("ctrl" in mods || "control" in mods || "meta" in mods || "alt" in mods) {
            // Only shortcuts with an accessibility equivalent are honoured;
            // the letter of any other shortcut must never be typed.
            if ("alt" !in mods) when (lower) {
                "a" -> selectAll()
                "c" -> clipAction(AccessibilityNodeInfo.ACTION_COPY)
                "x" -> clipAction(AccessibilityNodeInfo.ACTION_CUT)
                "v" -> clipAction(AccessibilityNodeInfo.ACTION_PASTE)
            }
            return
        }
        when (lower) {
            "enter", "return" -> enter()
            "backspace" -> backspace()
            "delete", "del" -> deleteForward()
            "space" -> insertText(" ")
            "tab" -> tab(backward = shift)
            "left" -> moveCursor(-1)
            "right" -> moveCursor(1)
            "up" -> moveLine(forward = false)
            "down" -> moveLine(forward = true)
            // Home/End are the keyboard keys: they move within the line. The
            // launcher is reached with "androidhome", so a guest editing text
            // is never thrown out of the shared app.
            "home" -> lineEdge(end = false)
            "end" -> lineEdge(end = true)
            "pageup" -> scroll(1)
            "pagedown" -> scroll(-1)
            "back", "escape", "esc" -> performGlobalAction(GLOBAL_ACTION_BACK)
            "androidhome" -> performGlobalAction(GLOBAL_ACTION_HOME)
            "recents", "appswitch" -> performGlobalAction(GLOBAL_ACTION_RECENTS)
            "notifications" -> performGlobalAction(GLOBAL_ACTION_NOTIFICATIONS)
            "" -> Unit
            // One character is typed; an unknown key name (f5, insert, ...)
            // is dropped rather than typed out as a word.
            else -> if (name.codePointCount(0, name.length) == 1) insertText(name)
        }
    }

    /** The focused text field as the user sees it. */
    private class Field(
        val node: AccessibilityNodeInfo,
        /** The real text, or null when it is masked and not known. */
        val content: String?,
        val length: Int,
        val start: Int,
        val end: Int
    )

    // What this service typed into the password field it last edited. A
    // password field reports bullets instead of its text, so the text cannot
    // be read back to edit it.
    private var shadowNode: AccessibilityNodeInfo? = null
    private var shadow = ""

    private fun field(): Field? {
        val node = focusedInput() ?: return null
        val editable = node.isEditable ||
            node.actionList.any { it.id == AccessibilityNodeInfo.ACTION_SET_TEXT }
        if (!editable) return null
        // An empty field reports its hint as text: that is not content.
        val shown = if (node.isShowingHintText) "" else node.text?.toString().orEmpty()
        val length = shown.length
        var start = node.textSelectionStart
        var end = node.textSelectionEnd
        if (start < 0 || end < 0) {
            start = length
            end = length
        }
        start = start.coerceIn(0, length)
        end = end.coerceIn(0, length)
        if (start > end) start = end.also { end = start }
        val content = when {
            !node.isPassword -> shown
            length == 0 -> {
                shadowNode = node
                shadow = ""
                ""
            }
            // Still the text typed from here (nobody edited it on the device).
            node == shadowNode && shadow.length == length -> shadow
            else -> null
        }
        return Field(node, content, length, start, end)
    }

    private fun replace(field: Field, text: String, cursor: Int) {
        setText(field.node, text)
        if (field.node.isPassword) {
            shadowNode = field.node
            shadow = text
        }
        // Setting the text leaves the cursor at the end.
        if (cursor != text.length) setSelection(field.node, cursor, cursor)
    }

    /** Types [text] at the cursor, replacing the selection. */
    fun insertText(text: String) {
        if (text.isEmpty()) return
        val field = field() ?: return
        val content = field.content
        if (content == null) {
            pasteInto(field.node, text)
            return
        }
        replace(
            field,
            content.substring(0, field.start) + text + content.substring(field.end),
            field.start + text.length
        )
    }

    /**
     * A password field whose text is unknown (typed on the device itself):
     * the only way to add to it without reading it is to paste. This
     * replaces the device clipboard, which is cleared again afterwards.
     */
    private fun pasteInto(node: AccessibilityNodeInfo, text: String) {
        shadowNode = null
        try {
            val manager = getSystemService(ClipboardManager::class.java) ?: return
            val clip = ClipData.newPlainText("Remote Setu", text)
            clip.description.extras = PersistableBundle().apply {
                putBoolean("android.content.extra.IS_SENSITIVE", true)
            }
            manager.setPrimaryClip(clip)
            node.performAction(AccessibilityNodeInfo.ACTION_PASTE)
            Handler(Looper.getMainLooper()).postDelayed({
                try {
                    manager.clearPrimaryClip()
                } catch (_: Exception) {
                }
            }, 500)
        } catch (_: Exception) {
            // The clipboard was refused: the text cannot be typed.
        }
    }

    private fun backspace() {
        val field = field() ?: return
        if (field.length == 0) return
        val content = field.content
        if (content == null) {
            // Masked text that cannot be read cannot be edited in place:
            // clear it, as password fields commonly do on the first delete.
            replace(field, "", 0)
            return
        }
        val s = field.start
        if (s != field.end) {
            replace(field, content.removeRange(s, field.end), s)
        } else if (s > 0) {
            val n = if (s >= 2 && content[s - 1].isLowSurrogate() && content[s - 2].isHighSurrogate()) 2 else 1
            replace(field, content.removeRange(s - n, s), s - n)
        }
    }

    private fun deleteForward() {
        val field = field() ?: return
        if (field.length == 0) return
        val content = field.content
        if (content == null) {
            replace(field, "", 0)
            return
        }
        val s = field.start
        if (s != field.end) {
            replace(field, content.removeRange(s, field.end), s)
        } else if (s < content.length) {
            val n = if (s + 1 < content.length && content[s].isHighSurrogate() && content[s + 1].isLowSurrogate()) 2 else 1
            replace(field, content.removeRange(s, s + n), s)
        }
    }

    private fun enter() {
        val field = field() ?: return
        if (!field.node.isMultiLine && Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            // Search, Go, Send, Next: whatever the field's Enter key does.
            if (field.node.performAction(AccessibilityNodeInfo.AccessibilityAction.ACTION_IME_ENTER.id)) return
        }
        insertText("\n")
    }

    private fun tab(backward: Boolean) {
        val node = focusedInput() ?: return
        val next = node.focusSearch(if (backward) View.FOCUS_BACKWARD else View.FOCUS_FORWARD)
        if (next != null && next.performAction(AccessibilityNodeInfo.ACTION_FOCUS)) return
        if (!backward && node.isMultiLine) insertText("\t")
    }

    private fun moveCursor(delta: Int) {
        val field = field() ?: return
        val to = if (field.start != field.end) {
            if (delta < 0) field.start else field.end
        } else {
            var p = field.start + delta
            // Step over both halves of an emoji when the text is known.
            val c = field.content
            if (c != null && p in 1 until c.length && c[p].isLowSurrogate() && c[p - 1].isHighSurrogate()) p += delta
            p.coerceIn(0, field.length)
        }
        setSelection(field.node, to, to)
    }

    private fun moveLine(forward: Boolean) {
        val field = field() ?: return
        val args = Bundle().apply {
            putInt(
                AccessibilityNodeInfo.ACTION_ARGUMENT_MOVEMENT_GRANULARITY_INT,
                AccessibilityNodeInfo.MOVEMENT_GRANULARITY_LINE
            )
            putBoolean(AccessibilityNodeInfo.ACTION_ARGUMENT_EXTEND_SELECTION_BOOLEAN, false)
        }
        field.node.performAction(
            if (forward) AccessibilityNodeInfo.ACTION_NEXT_AT_MOVEMENT_GRANULARITY
            else AccessibilityNodeInfo.ACTION_PREVIOUS_AT_MOVEMENT_GRANULARITY,
            args
        )
    }

    private fun lineEdge(end: Boolean) {
        val field = field() ?: return
        val content = field.content
        val to = when {
            content == null -> if (end) field.length else 0
            end -> content.indexOf('\n', field.end).let { if (it < 0) content.length else it }
            else -> if (field.start == 0) 0 else content.lastIndexOf('\n', field.start - 1) + 1
        }
        setSelection(field.node, to, to)
    }

    private fun selectAll() {
        val field = field() ?: return
        if (field.length > 0) setSelection(field.node, 0, field.length)
    }

    private fun clipAction(action: Int) {
        val field = field() ?: return
        // Cut and paste change the text behind the shadow copy's back.
        if (action != AccessibilityNodeInfo.ACTION_COPY) shadowNode = null
        field.node.performAction(action)
    }

    private fun focusedInput(): AccessibilityNodeInfo? {
        val root = rootInActiveWindow ?: return null
        return root.findFocus(AccessibilityNodeInfo.FOCUS_INPUT)
    }

    private fun setText(node: AccessibilityNodeInfo, text: String) {
        val args = Bundle().apply {
            putCharSequence(AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE, text)
        }
        node.performAction(AccessibilityNodeInfo.ACTION_SET_TEXT, args)
    }

    private fun setSelection(node: AccessibilityNodeInfo, start: Int, end: Int) {
        val args = Bundle().apply {
            putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_START_INT, start)
            putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_END_INT, end)
        }
        node.performAction(AccessibilityNodeInfo.ACTION_SET_SELECTION, args)
    }
}
