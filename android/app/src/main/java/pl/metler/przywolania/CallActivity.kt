package pl.metler.przywolania

import android.app.Activity
import android.graphics.Color
import android.os.Build
import android.os.Bundle
import android.view.Gravity
import android.view.WindowManager
import android.widget.LinearLayout

/** Ekran wezwania: duży napis ze stanowiskiem (albo brygadzistą), powód i przycisk "IDĘ".
 *  Terminal: wezwanie ze stołu lub z panelu brygadzisty. Tablet: brygadzista wzywa osobę przy stole. */
class CallActivity : Activity() {
    private lateinit var root: LinearLayout
    private val listener: () -> Unit = { render() }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        if (Build.VERSION.SDK_INT >= 27) { setShowWhenLocked(true); setTurnScreenOn(true) }
        else @Suppress("DEPRECATION") window.addFlags(WindowManager.LayoutParams.FLAG_SHOW_WHEN_LOCKED or WindowManager.LayoutParams.FLAG_TURN_SCREEN_ON)
        window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        root = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER
            setBackgroundColor(C.ORANGE)
            setPadding(dp(24), dp(24), dp(24), dp(24))
        }
        setContentView(root)
    }

    override fun onStart() { super.onStart(); AppState.listen(listener); render() }
    override fun onStop() { AppState.unlisten(listener); super.onStop() }

    private fun render() {
        val c = AppState.activeCall
        val tc = AppState.tableCall
        if (c == null && tc == null) { finish(); return }
        val target = c?.station ?: tc!!.from
        val reason = c?.reason ?: tc!!.reason
        root.removeAllViews()
        root.addView(text("PODEJDŹ DO", 28f, true, Color.WHITE).apply { gravity = Gravity.CENTER })
        root.addView(text(target, 44f, true, Color.WHITE).apply { gravity = Gravity.CENTER; setPadding(0, dp(12), 0, if (reason.isEmpty()) dp(40) else dp(12)) })
        if (reason.isNotEmpty()) {
            root.addView(text(reason, 26f, true, C.TEXT).apply {
                gravity = Gravity.CENTER
                background = rounded(Color.WHITE, dp(10).toFloat())
                setPadding(dp(12), dp(14), dp(12), dp(14))
            }, lp().apply { bottomMargin = dp(32) })
        }
        root.addView(bigButton("IDĘ", Color.WHITE, C.ORANGE) {
            LinkService.instance?.ack() ?: LinkService.start(this, LinkService.ACTION_ACK)
            finish()
        }.apply { textSize = 32f; minHeight = dp(120) }, lp())
    }

    @Deprecated("Deprecated in Java")
    override fun onBackPressed() { /* wezwanie zamyka tylko "IDĘ" albo anulowanie ze stanowiska */ }
}
