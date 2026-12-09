package pl.metler.przywolania

import android.app.Activity
import android.app.AlertDialog
import android.graphics.Color
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.view.Gravity
import android.view.WindowManager
import android.widget.GridLayout
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import org.json.JSONObject

/** Tablet na stanowisku: zalogowani pracownicy jako przyciski. */
class TabletActivity : Activity() {
    private lateinit var prefs: Prefs
    private lateinit var status: TextView
    private lateinit var grid: GridLayout
    private lateinit var empty: TextView
    private lateinit var title: TextView
    private lateinit var perms: LinearLayout
    private lateinit var reqBar: LinearLayout
    private val ticker = Handler(Looper.getMainLooper())
    private val listener: () -> Unit = { render() }
    private val tick = object : Runnable {
        override fun run() {
            // odświeżanie licznika czasu tylko, gdy ktoś czeka na potwierdzenie
            if (AppState.tabletWorkers.any { it.status == "wezwany" || it.status == "brak_odpowiedzi" } ||
                AppState.myRequest?.takenBy == "") render()
            ticker.postDelayed(this, 1000)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        prefs = Prefs(this)
        window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        val root = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        val (bar, st) = header(prefs.station) { openSettingsProtected() }
        status = st
        title = (bar.getChildAt(0) as LinearLayout).getChildAt(0) as TextView
        root.addView(bar)
        perms = vbox(0).apply { setPadding(dp(16), 0, dp(16), 0) }
        root.addView(perms)
        reqBar = vbox(0).apply { setPadding(dp(16), dp(10), dp(16), 0) }
        root.addView(reqBar)
        val hint = text("Dotknij osobę, aby wezwać ją do stanowiska. Dotknij ponownie, aby anulować.", 14f, color = C.MUTED)
        hint.setPadding(dp(16), dp(10), dp(16), 0)
        root.addView(hint)
        empty = text("Nikt nie jest zalogowany na terminalu.", 18f, color = C.MUTED).apply {
            gravity = Gravity.CENTER; setPadding(dp(16), dp(48), dp(16), dp(16))
        }
        root.addView(empty)
        grid = GridLayout(this).apply { setPadding(dp(10), dp(10), dp(10), dp(10)) }
        root.addView(ScrollView(this).apply { addView(grid) }, LinearLayout.LayoutParams(-1, 0, 1f))
        setContentView(root)
    }

    override fun onResume() { super.onResume(); render() }

    override fun onStart() {
        super.onStart()
        LinkService.start(this)
        AppState.listen(listener)
        render()
        ticker.post(tick)
    }

    override fun onStop() {
        AppState.unlisten(listener)
        ticker.removeCallbacks(tick)
        super.onStop()
    }

    private fun columns(): Int {
        val wDp = resources.displayMetrics.widthPixels / resources.displayMetrics.density
        return (wDp / 220).toInt().coerceIn(2, 6)
    }

    private fun mmss(ms: Long): String {
        val s = (ms / 1000).coerceAtLeast(0)
        return "%d:%02d".format(s / 60, s % 60)
    }

    private fun render() {
        val t = AppState.takeToast()
        if (t.isNotEmpty()) Toast.makeText(this, t, Toast.LENGTH_LONG).show()
        perms.removeAllViews()
        for (p in permIssues(terminal = false)) {
            perms.addView(bigButton("⚠ Włącz: ${p.label}", C.ORANGE) { p.fix(this) }, lp(top = dp(8)))
        }
        val noStation = prefs.station.isEmpty()
        title.text = if (noStation) "Tablet bez stołu" else prefs.station
        status.text = if (!AppState.connected) "⚠ " + AppState.connectError.ifEmpty { "Łączenie…" }
            else if (noStation) "Przypisz stół w panelu serwera · ID tabletu ${prefs.deviceId}"
            else "Połączono z serwerem"
        renderRequest(noStation)
        val list = AppState.tabletWorkers
        empty.gone(list.isNotEmpty() || !AppState.connected)
        val cols = columns()
        grid.removeAllViews()
        grid.columnCount = cols
        val now = System.currentTimeMillis() + AppState.serverTimeOffset
        val cell = (resources.displayMetrics.widthPixels - dp(20)) / cols - dp(12)
        for (w in list) {
            val mine = w.station == prefs.station
            val (bg, line2) = when (w.status) {
                "wezwany" -> C.YELLOW_BG to (if (mine) "Wezwany · ${mmss(now - w.since)}" else "Wezwany: ${w.station}")
                "brak_odpowiedzi" -> C.RED_BG to (if (mine) "Brak odpowiedzi · ${mmss(now - w.since)}" +
                        (if (w.escalated) "\nBrygadzista powiadomiony" else "") else "Brak odp.: ${w.station}")
                "idzie" -> C.BLUE_BG to (if (mine) "Idzie do Ciebie ✓" else "Idzie do: ${w.station}")
                "brak_polaczenia" -> C.GREY_BG to "Terminal bez połączenia"
                "przerwa" -> C.PURPLE_BG to "Przerwa od ${hhmm(w.since - AppState.serverTimeOffset)}"
                else -> C.GREEN_BG to "Dostępny"
            }
            val box = LinearLayout(this).apply {
                orientation = LinearLayout.VERTICAL
                gravity = Gravity.CENTER
                background = rounded(bg, dp(12).toFloat(), if (mine && w.status != "dostepny") dp(3) else dp(1),
                    if (mine && w.status != "dostepny") C.ORANGE else Color.parseColor("#CED4DA"))
                setPadding(dp(8), dp(12), dp(8), dp(12))
                minimumHeight = dp(110)
                isClickable = true
                setOnClickListener { onWorker(w) }
            }
            box.addView(text(w.name, 20f, true).apply { gravity = Gravity.CENTER })
            box.addView(text(line2, 15f, color = C.TEXT).apply { gravity = Gravity.CENTER; setPadding(0, dp(6), 0, 0) })
            if (!w.online && w.status != "brak_polaczenia" && w.status != "przerwa") {
                box.addView(text("terminal bez połączenia", 12f, color = C.MUTED).apply { gravity = Gravity.CENTER })
            }
            val params = GridLayout.LayoutParams().apply {
                width = cell; height = GridLayout.LayoutParams.WRAP_CONTENT
                setMargins(dp(6), dp(6), dp(6), dp(6))
            }
            grid.addView(box, params)
        }
    }

    // ---------- prośba do brygadzisty ----------

    private fun renderRequest(noStation: Boolean) {
        reqBar.removeAllViews()
        if (noStation || !AppState.connected) return
        val r = AppState.myRequest
        val now = System.currentTimeMillis() + AppState.serverTimeOffset
        if (r == null) {
            reqBar.addView(bigButton("Prośba do brygadzisty", C.AMBER, C.TEXT) { pickRequest() }, lp())
            return
        }
        val row = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            background = rounded(if (r.takenBy.isEmpty()) C.YELLOW_BG else C.BLUE_BG, dp(10).toFloat())
            setPadding(dp(14), dp(10), dp(8), dp(10))
        }
        val msg = if (r.takenBy.isEmpty()) "Prośba wysłana: ${r.reason} · czeka ${mmss(now - r.at)}"
            else "Przyjęte: ${r.takenBy} ✓ (${r.reason})"
        row.addView(text(msg, 18f, true), LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f))
        if (r.takenBy.isEmpty()) {
            row.addView(bigButton("Anuluj", C.NAVY) {
                LinkService.send(JSONObject().put("t", "request_cancel").put("id", r.id))
            })
        } else {
            // 1.5.2: stół zamyka przyjętą prośbę sam (inaczej znika po 3 min albo po wydruku etykiety)
            row.addView(bigButton("Załatwione", C.NAVY) {
                LinkService.send(JSONObject().put("t", "request_done").put("id", r.id))
            })
        }
        reqBar.addView(row, lp())
    }

    private fun pickRequest() {
        val box = vbox(16)
        var dlg: AlertDialog? = null
        for (rt in AppState.requestReasons) {
            box.addView(bigButton(rt.name, C.AMBER, C.TEXT) {
                dlg?.dismiss()
                if (rt.count || rt.order) fieldsRequest(rt) else sendRequest(rt.name, "")
            }, lp(top = dp(8)))
        }
        box.addView(bigButton("Wpisz tekst…", C.GREY_BG, C.TEXT) { dlg?.dismiss(); typeRequest() }, lp(top = dp(16)))
        dlg = AlertDialog.Builder(this)
            .setTitle("Brygadzista, podejdź do ${prefs.station}:")
            .setView(ScrollView(this).apply { addView(box) })
            .setNegativeButton("Zamknij", null)
            .show()
    }

    // Prośba z polami (1.5.1), np. „Potrzebna etykieta”: ilość 1–10 i/lub nr zamówienia Base (opcjonalny)
    private fun fieldsRequest(rt: ReqType) {
        val box = vbox(16)
        var count = 0
        val buttons = mutableListOf<android.widget.Button>()
        fun mark() = buttons.forEachIndexed { i, b ->
            b.background = rounded(if (i + 1 == count) C.NAVY else C.GREY_BG, dp(10).toFloat())
            b.setTextColor(if (i + 1 == count) android.graphics.Color.WHITE else C.TEXT)
        }
        box.addView(text(rt.name, 22f, true))
        if (rt.count) {
            box.addView(text("Ile?", 20f, true), lp(top = dp(12)))
            for (row in 0 until 2) {
                val line = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
                for (k in 1..5) {
                    val n = row * 5 + k
                    val b = bigButton(n.toString(), C.GREY_BG, C.TEXT) { count = n; mark() }
                    buttons += b
                    line.addView(b, LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f).apply { setMargins(dp(4), dp(4), dp(4), dp(4)) })
                }
                box.addView(line, lp(top = dp(4)))
            }
            mark()
        }
        val order = android.widget.EditText(this).apply {
            hint = "nr zamówienia (opcjonalnie)"; textSize = 24f
            inputType = android.text.InputType.TYPE_CLASS_NUMBER
            filters = arrayOf(android.text.InputFilter.LengthFilter(12))
        }
        if (rt.order) {
            box.addView(text("Numer zamówienia Base", 20f, true), lp(top = dp(16)))
            box.addView(order, lp())
        }
        val dlg = AlertDialog.Builder(this)
            .setTitle("Brygadzista, podejdź do ${prefs.station}:")
            .setView(ScrollView(this).apply { addView(box) })
            .setPositiveButton("Wyślij", null)
            .setNegativeButton("Anuluj", null)
            .show()
        // własna obsługa „Wyślij”, żeby okno nie znikało przy brakach
        dlg.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener {
            val o = order.text.toString().filter { it.isDigit() }
            if (rt.count && count == 0) {
                Toast.makeText(this, "Wybierz ilość", Toast.LENGTH_LONG).show()
                return@setOnClickListener
            }
            val msg = JSONObject().put("t", "request").put("reason", rt.name)
            if (rt.count) msg.put("labels", count)
            if (o.isNotEmpty()) msg.put("order", o)
            if (!LinkService.send(msg)) Toast.makeText(this, "Brak połączenia z serwerem", Toast.LENGTH_LONG).show()
            dlg.dismiss()
        }
    }

    private fun typeRequest() {
        val input = android.widget.EditText(this).apply {
            hint = "Czego potrzebujesz?"; textSize = 20f
            filters = arrayOf(android.text.InputFilter.LengthFilter(80))
        }
        AlertDialog.Builder(this)
            .setTitle("Brygadzista, podejdź do ${prefs.station}:")
            .setView(input)
            .setPositiveButton("Wyślij") { _, _ ->
                val t = input.text.toString().trim()
                if (t.isNotEmpty()) sendRequest("", t)
            }
            .setNegativeButton("Anuluj", null)
            .show()
    }

    private fun sendRequest(reason: String, typed: String) {
        if (!LinkService.send(JSONObject().put("t", "request").put("reason", reason).put("text", typed))) {
            Toast.makeText(this, "Brak połączenia z serwerem", Toast.LENGTH_LONG).show()
        }
    }

    private fun onWorker(w: WorkerState) {
        if (w.status == "przerwa") {
            Toast.makeText(this, "${w.name} ma przerwę od ${hhmm(w.since - AppState.serverTimeOffset)}", Toast.LENGTH_LONG).show()
            return
        }
        val mine = w.station == prefs.station
        if (mine && (w.status == "wezwany" || w.status == "brak_odpowiedzi")) {
            AlertDialog.Builder(this)
                .setTitle(w.name)
                .setPositiveButton("Wezwij ponownie") { _, _ -> call(w) }
                .setNegativeButton("Anuluj wezwanie") { _, _ ->
                    LinkService.send(JSONObject().put("t", "cancel").put("worker", w.id))
                }
                .setNeutralButton("Zamknij", null)
                .show()
            return
        }
        call(w)
    }

    private fun call(w: WorkerState) {
        if (!LinkService.send(JSONObject().put("t", "call").put("worker", w.id))) {
            Toast.makeText(this, "Brak połączenia z serwerem", Toast.LENGTH_LONG).show()
        }
    }
}
