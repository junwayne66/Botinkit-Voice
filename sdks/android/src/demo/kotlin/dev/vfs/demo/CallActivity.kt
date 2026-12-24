package dev.vfs.demo

import android.Manifest.permission.RECORD_AUDIO
import android.app.Activity
import android.content.Context
import android.content.pm.PackageManager.PERMISSION_GRANTED
import android.graphics.*
import android.graphics.drawable.GradientDrawable
import android.graphics.drawable.RippleDrawable
import android.os.Bundle
import android.os.SystemClock
import android.view.Gravity
import android.view.View
import android.view.WindowInsets
import android.widget.*
import android.widget.LinearLayout.LayoutParams
import kotlin.math.roundToInt

private val navy = 0xff081122.toInt()
private val textMain = 0xfff5f8ff.toInt()
private val secondary = 0xffacbfdc.toInt()
private val cyan = 0xff81dafa.toInt()
private val mint = 0xff4ae5b5.toInt()
private val red = 0xffef4f60.toInt()

class CallActivity : Activity() {
    private var resumed = false
    private var pendingStart = false
    private val observer: (DemoState) -> Unit = { render(it) }
    private lateinit var signal: Glyph
    private lateinit var wave: Wave
    private lateinit var clock: Chronometer
    private lateinit var status: TextView
    private lateinit var who: TextView
    private lateinit var user: TextView
    private lateinit var assistant: TextView
    private lateinit var answer: TextView
    private lateinit var board: TextView
    private lateinit var green: Glyph
    private lateinit var mic: Glyph
    private lateinit var end: Glyph

    private fun dp(v: Int) = (v * resources.displayMetrics.density).roundToInt()
    private fun column() = LinearLayout(this).apply {
        orientation = LinearLayout.VERTICAL
        gravity = Gravity.CENTER
    }

    private fun LinearLayout.label(size: Int, tint: Int, gap: Int, left: Boolean = false) =
        TextView(context).apply {
            textSize = size.toFloat()
            setTextColor(tint)
            gravity = if (left) Gravity.START else Gravity.CENTER
            setLineSpacing(dp(3).toFloat(), 1f)
            this@label.addView(this, LayoutParams(-1, -2).also { it.topMargin = dp(gap) })
        }

    private fun LinearLayout.action(symbol: String, color: Int, click: () -> Unit) =
        Glyph(context, symbol).apply {
            disk(color)
            isFocusable = true
            setOnClickListener { click() }
            this@action.addView(this, LayoutParams(dp(72), dp(72)).also {
                it.setMargins(dp(18), 0, dp(18), 0)
            })
        }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        window.setDecorFitsSystemWindows(false)
        val root = column().apply {
            setBackgroundColor(navy)
            setOnApplyWindowInsetsListener { view, insets ->
                val bars = insets.getInsets(WindowInsets.Type.systemBars() or WindowInsets.Type.displayCutout())
                view.setPadding(bars.left + dp(24), bars.top + dp(16), bars.right + dp(24), bars.bottom + dp(24))
                insets
            }
        }
        val top = LinearLayout(this).apply { gravity = Gravity.CENTER_VERTICAL }
        top.addView(Glyph(this, "Botinkit-Voice"), dp(34), dp(34))
        clock = Chronometer(this).apply {
            gravity = Gravity.CENTER
            typeface = Typeface.MONOSPACE
            setTextColor(secondary)
            base = savedInstanceState?.getLong("base", SystemClock.elapsedRealtime()) ?: SystemClock.elapsedRealtime()
            visibility = View.INVISIBLE
        }
        top.addView(clock, LayoutParams(0, -2, 1f))
        signal = Glyph(this, "未连接")
        top.addView(signal, dp(34), dp(34))
        root.addView(top, -1, -2)

        val content = column().apply { setPadding(0, dp(12), 0, dp(24)) }
        val scroll = ScrollView(this).apply {
            isFillViewport = true
            addView(content)
        }
        root.addView(scroll, LayoutParams(-1, 0, 1f))
        wave = Wave(this)
        content.addView(wave, -1, dp(if (resources.configuration.screenHeightDp < 640) 132 else 206))
        status = content.label(24, textMain, 4).apply { typeface = Typeface.DEFAULT_BOLD }
        who = content.label(13, cyan, 28, true)
        user = content.label(19, textMain, 4, true)
        assistant = content.label(13, mint, 18, true)
        answer = content.label(19, textMain, 4, true)
        board = content.label(17, textMain, 20, true).apply {
            setPadding(dp(16), dp(14), dp(16), dp(14))
            background = GradientDrawable().apply {
                setColor(0xff142642.toInt())
                cornerRadius = dp(16).toFloat()
            }
        }
        val controls = LinearLayout(this).apply { gravity = Gravity.CENTER }
        green = controls.action("接听", mint) {
            pendingStart = true
            if (checkSelfPermission(RECORD_AUDIO) == PERMISSION_GRANTED) startIfVisible()
            else requestPermissions(arrayOf(RECORD_AUDIO), 1)
        }
        mic = controls.action("闭麦", 0xff293957.toInt()) { DemoCall.mute(!DemoCall.state.muted) }
        end = controls.action("挂断", red) { DemoCall.hangup() }
        root.addView(controls, -1, dp(88))
        setContentView(root)
    }

    override fun onStart() {
        super.onStart()
        DemoCall.observer = observer
        render(DemoCall.state)
        if (DemoCall.state.active) clock.start()
    }

    override fun onResume() {
        super.onResume()
        resumed = true
        startIfVisible()
    }

    override fun onWindowFocusChanged(hasFocus: Boolean) {
        super.onWindowFocusChanged(hasFocus)
        if (hasFocus) startIfVisible()
    }

    override fun onRequestPermissionsResult(requestCode: Int, permissions: Array<out String>, grantResults: IntArray) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
        if (requestCode != 1) return
        if (grantResults.firstOrNull() == PERMISSION_GRANTED) startIfVisible()
        else {
            pendingStart = false
            status.show("未获麦克风权限")
        }
    }

    private fun startIfVisible() {
        if (!pendingStart || !resumed || !hasWindowFocus() || checkSelfPermission(RECORD_AUDIO) != PERMISSION_GRANTED) return
        pendingStart = false
        if (!DemoCall.state.active) {
            clock.base = SystemClock.elapsedRealtime()
            DemoCall.start(this)
        }
    }

    override fun onPause() {
        resumed = false
        super.onPause()
    }

    override fun onStop() {
        pendingStart = false
        if (DemoCall.observer === observer) DemoCall.observer = null
        clock.stop()
        super.onStop()
    }

    override fun onSaveInstanceState(outState: Bundle) {
        if (DemoCall.state.active) outState.putLong("base", clock.base)
        super.onSaveInstanceState(outState)
    }

    private fun TextView.show(value: String) {
        visibility = if (value.isBlank()) View.GONE else View.VISIBLE
        if (text.toString() != value) text = value
    }

    private fun render(s: DemoState) {
        signal.symbol = when {
            s.connected -> "已连接"
            s.active -> "连接中"
            else -> "未连接"
        }
        val visible = if (s.active) View.VISIBLE else View.GONE
        if (s.active && clock.visibility != View.VISIBLE) {
            clock.visibility = View.VISIBLE
            clock.start()
        } else if (!s.active && clock.visibility == View.VISIBLE) {
            clock.stop()
            clock.visibility = View.INVISIBLE
        }
        wave.level = if (s.active && s.connected && !s.muted) s.level.coerceIn(0, 100) else 0
        status.show(when {
            s.error.isNotEmpty() -> s.error
            !s.active -> ""
            !s.connected -> "正在连接"
            s.muted -> "已闭麦"
            s.listeningOnly -> "只听模式"
            s.playing -> "正在播放"
            else -> ""
        })
        who.show(if (s.user.isBlank()) "" else if (s.final) "你" else "你 · 识别中")
        user.show(s.user)
        assistant.show(if (s.answer.isBlank()) "" else "助手")
        answer.show(s.answer)
        board.show(if (s.board.isBlank()) "" else "聊天板\n\n${s.board}")
        green.visibility = if (s.active) View.GONE else View.VISIBLE
        end.visibility = visible
        mic.visibility = visible
        val label = if (s.muted) "开麦" else "闭麦"
        if (mic.symbol != label) {
            mic.symbol = label
            mic.disk(if (s.muted) textMain else 0xff293957.toInt())
        }
    }
}

private class Glyph(context: Context, name: String) : View(context) {
    private val paint = Paint(Paint.ANTI_ALIAS_FLAG).apply { strokeCap = Paint.Cap.ROUND }
    var symbol = name
        set(value) {
            if (field == value) return
            field = value
            contentDescription = value
            invalidate()
        }
    init { contentDescription = name }

    fun disk(tint: Int) {
        background = RippleDrawable(android.content.res.ColorStateList.valueOf(0x44ffffff),
            GradientDrawable().apply { shape = GradientDrawable.OVAL; setColor(tint) }, null)
    }

    override fun getAccessibilityClassName(): CharSequence =
        if (isClickable) Button::class.java.name else ImageView::class.java.name

    override fun onDraw(c: Canvas) {
        c.scale(width / 36f, height / 36f)
        paint.style = Paint.Style.FILL
        paint.color = textMain
        when (symbol) {
            "Botinkit-Voice" -> {
                paint.color = 0xff296bed.toInt()
                c.drawRoundRect(1f, 1f, 35f, 35f, 11f, 11f, paint)
                paint.color = Color.WHITE
                paint.strokeWidth = 2.2f
                listOf(3f, 7f, 10f, 6f, 3f).forEachIndexed { i, h ->
                    val x = 8f + 5f * i
                    c.drawLine(x, 18 - h, x, 18 + h, paint)
                }
            }
            "接听", "挂断" -> {
                if (symbol == "接听") {
                    paint.color = navy
                    c.rotate(-135f, 18f, 18f)
                }
                val phone = Path().apply {
                    moveTo(8f, 18f)
                    cubicTo(10f, 12f, 26f, 12f, 28f, 18f)
                    quadTo(29f, 21f, 26f, 21.5f)
                    lineTo(23.5f, 21f)
                    quadTo(22f, 21f, 22f, 18f)
                    quadTo(18f, 16f, 14f, 18f)
                    quadTo(14f, 21f, 12.5f, 21f)
                    lineTo(10f, 21.5f)
                    quadTo(7f, 21f, 8f, 18f)
                }
                c.drawPath(phone, paint)
            }
            "闭麦", "开麦" -> {
                if (symbol == "开麦") paint.color = navy
                c.drawRoundRect(15.4f, 10f, 20.6f, 20.5f, 3f, 3f, paint)
                paint.strokeWidth = 1.4f
                paint.style = Paint.Style.STROKE
                c.drawArc(12.5f, 12f, 23.5f, 23.5f, 0f, 180f, false, paint)
                c.drawLine(18f, 23.5f, 18f, 26f, paint)
                if (symbol == "开麦") c.drawLine(11f, 11f, 25f, 25f, paint)
            }
            else -> {
                paint.color = when (symbol) {
                    "已连接" -> mint
                    "连接中" -> 0xfff5c36e.toInt()
                    else -> secondary
                }
                paint.style = Paint.Style.STROKE
                paint.strokeWidth = 2.6f
                for (r in 4..16 step 6)
                    c.drawArc(18f-r, 27f-r, 18f+r, 27f+r, 228f, 84f, false, paint)
            }
        }
    }
}

private class Wave(context: Context) : View(context) {
    private val paint = Paint(Paint.ANTI_ALIAS_FLAG).apply { strokeCap = Paint.Cap.ROUND }
    private val sphere = RadialGradient(73f, 50f, 140f, intArrayOf(0xff78eaff.toInt(),
        0xff3488ff.toInt(), 0xff3c50dc.toInt()), null, Shader.TileMode.CLAMP)
    private val bars = intArrayOf(2, 4, 7, 5, 11, 19, 9, 14, 23, 12, 26, 17, 11, 20, 10, 6, 12, 8, 5, 4, 2)
    var level = 0
        set(value) {
            if (field == value) return
            field = value
            invalidate()
        }

    override fun onDraw(c: Canvas) {
        val size = minOf(width, height).toFloat()
        c.translate((width - size) / 2, (height - size) / 2)
        c.scale(size / 200, size / 200)
        paint.color = 0x102f8eff
        c.drawCircle(100f, 100f, 99f, paint)
        paint.color = 0x262f8eff
        c.drawCircle(100f, 100f, 87f, paint)
        paint.color = Color.WHITE
        paint.shader = sphere
        c.drawCircle(100f, 100f, 74f, paint)
        paint.shader = null
        paint.strokeWidth = 3f
        bars.forEachIndexed { index, value ->
            val h = 0.25f + value * level / 100f
            val x = 50f + 5f * index
            c.drawLine(x, 100 - h, x, 100 + h, paint)
        }
    }
}
