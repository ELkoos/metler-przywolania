package pl.metler.przywolania

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.os.BatteryManager
import android.content.pm.ServiceInfo
import android.net.wifi.WifiManager
import android.os.Build
import android.os.Handler
import android.widget.Toast
import android.os.IBinder
import android.os.Looper
import android.os.PowerManager
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import org.json.JSONObject
import java.net.URLEncoder
import java.util.concurrent.TimeUnit

/**
 * Usługa pierwszoplanowa: trzyma stałe połączenie WebSocket z serwerem przywołań,
 * ponawia połączenie, odtwarza alarm przy wezwaniu (tryb Terminal).
 */
class LinkService : Service() {

    private lateinit var prefs: Prefs
    private lateinit var alarm: Alarm
    private val handler = Handler(Looper.getMainLooper())
    private val client by lazy { Tls.client(prefs.pin) }
    private var ws: WebSocket? = null
    private var generation = 0
    private var retryDelay = 1000L
    private var wakeLock: PowerManager.WakeLock? = null
    private var wifiLock: WifiManager.WifiLock? = null
    private var stopping = false
    private var ringingStation: String? = null // stanowisko bieżącego wezwania (wątek główny)
    private val ackedAlerts = mutableSetOf<String>() // alerty przyjęte przez brygadzistę (bez ponownego dzwonienia)
    private val silencedReqs = mutableSetOf<String>() // prośby wyciszone przez brygadzistę (dalej na liście)
    private val batteryTick = object : Runnable {
        override fun run() { sendBattery(); handler.postDelayed(this, 5 * 60_000L) }
    }

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        instance = this
        prefs = Prefs(this)
        prefs.seedDefaults() // np. po aktualizacji APK uruchomionej przez MDM, zanim ktoś otworzy aplikację
        AppState.breakAt = prefs.breakAt // przerwa widoczna od razu, także bez połączenia
        alarm = Alarm(this)
        createChannels()
        handler.postDelayed(batteryTick, 5 * 60_000L)
        val n = statusNotification("Łączenie z serwerem…")
        if (Build.VERSION.SDK_INT >= 34) {
            startForeground(NOTIF_STATUS, n, ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE)
        } else {
            startForeground(NOTIF_STATUS, n)
        }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_RECONNECT -> reconnect()
            ACTION_ACK -> ack()
            else -> if (ws == null) connect()
        }
        return START_STICKY
    }

    override fun onDestroy() {
        stopping = true
        handler.removeCallbacks(batteryTick)
        generation++
        ws?.close(1000, "stop")
        ws = null
        alarm.stop()
        releaseLocks()
        if (instance === this) instance = null
        AppState.update { connected = false; activeCall = null; alerts = emptyList(); tableCall = null; requests = emptyList() }
        super.onDestroy()
    }

    // ---------- połączenie ----------

    private fun url(): String {
        val raw = prefs.server.trim()
        val secure = raw.startsWith("https://") || raw.startsWith("wss://")
        var s = raw.substringAfter("://").trimEnd('/')
        if (!s.contains(":")) s += if (secure) ":8443" else ":8080"
        fun e(v: String) = URLEncoder.encode(v, "UTF-8")
        val q = "role=${e(prefs.mode)}&key=${e(prefs.key)}&device=${e(prefs.deviceId)}&ver=${e(BuildConfig.VERSION_NAME)}" +
                if (prefs.mode == Prefs.MODE_TABLET) "&station=${e(prefs.station)}" else ""
        return (if (secure) "wss" else "ws") + "://$s/ws?$q"
    }

    private fun reconnect() {
        generation++
        ws?.close(1000, "reconnect")
        ws = null
        retryDelay = 1000
        connect()
    }

    private fun connect() {
        if (stopping || !prefs.configured) return
        val gen = ++generation
        val req = try { Request.Builder().url(url()).build() } catch (e: Exception) {
            AppState.update { connected = false; connectError = "Błędny adres serwera" }
            return
        }
        ws = client.newWebSocket(req, object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                if (gen != generation) return
                retryDelay = 1000
                AppState.update { connected = true; connectError = "" }
                updateStatusNotification()
                handler.post { sendBattery() }
                if (prefs.mode == Prefs.MODE_TERMINAL && prefs.workerId.isNotEmpty()) {
                    // breakAt: serwer wznawia przerwę, jeśli w międzyczasie wylogował (brak połączenia > 10 min)
                    send(JSONObject().put("t", "login").put("worker", prefs.workerId).put("pin", prefs.workerPin).put("breakAt", prefs.breakAt))
                }
            }

            override fun onMessage(webSocket: WebSocket, text: String) {
                if (gen != generation) return
                handler.post { onServerMessage(text) }
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                if (gen == generation) lost("Rozłączono")
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                if (gen != generation) return
                val msg = when (response?.code) {
                    401 -> "Zły klucz urządzenia"
                    400 -> "Błędne ustawienia (rola/stanowisko)"
                    else -> if (t is javax.net.ssl.SSLException || t.cause is java.security.cert.CertificateException)
                        "Certyfikat serwera nie pasuje do ustawień (pin)" else "Brak połączenia z serwerem ${prefs.server}"
                }
                lost(msg)
            }
        })
    }

    private fun lost(msg: String) {
        AppState.update { connected = false; connectError = msg }
        updateStatusNotification()
        val gen = generation
        handler.postDelayed({ if (gen == generation && !stopping) connect() }, retryDelay)
        retryDelay = (retryDelay * 2).coerceAtMost(10_000)
    }

    fun send(o: JSONObject): Boolean = ws?.send(o.toString()) ?: false

    /** Poziom baterii do panelu serwera (przy połączeniu i co 5 min). */
    private fun sendBattery() {
        val b = try { registerReceiver(null, IntentFilter(Intent.ACTION_BATTERY_CHANGED)) } catch (_: Exception) { null } ?: return
        val level = b.getIntExtra(BatteryManager.EXTRA_LEVEL, -1)
        val scale = b.getIntExtra(BatteryManager.EXTRA_SCALE, 100)
        if (level < 0 || scale <= 0) return
        val plugged = b.getIntExtra(BatteryManager.EXTRA_PLUGGED, 0) != 0
        send(JSONObject().put("t", "status").put("battery", level * 100 / scale).put("charging", plugged))
    }

    // ---------- wiadomości z serwera ----------

    private fun onServerMessage(text: String) {
        val m = try { JSONObject(text) } catch (_: Exception) { return }
        when (m.optString("t")) {
            "workers" -> {
                val arr = m.optJSONArray("list")
                val list = mutableListOf<PublicWorker>()
                if (arr != null) for (i in 0 until arr.length()) {
                    val w = arr.getJSONObject(i)
                    list.add(PublicWorker(w.getString("id"), w.getString("name"), w.optBoolean("hasPin")))
                }
                AppState.update { workers = list }
            }
            "login_ok" -> {
                val name = m.optJSONObject("worker")?.optString("name") ?: ""
                AppState.update { loggedInName = name; loginError = "" }
                acquireLocks()
                updateStatusNotification()
            }
            "break" -> {
                val at = m.optLong("at")
                prefs.breakAt = at
                AppState.update { breakAt = at }
            }
            "break_err" -> AppState.update { toast = m.optString("reason") }
            "login_err" -> {
                prefs.workerId = ""; prefs.workerPin = ""; prefs.breakAt = 0
                AppState.update { loggedInName = ""; loginError = m.optString("reason") }
                releaseLocks()
            }
            "logged_out" -> {
                prefs.workerId = ""; prefs.workerPin = ""; prefs.breakAt = 0
                AppState.breakAt = 0
                stopCall()
                clearGoing()
                clearAlerts()
                clearRequests()
                val r = m.optString("reason")
                AppState.update { loggedInName = ""; if (r.isNotEmpty()) toast = r }
                releaseLocks()
                updateStatusNotification()
            }
            "call" -> {
                val c = CallInfo(m.getString("id"), m.optString("station"), m.optLong("at"), m.optString("reason"))
                val prevStation = ringingStation
                ringingStation = c.station
                clearGoing()
                AppState.update { activeCall = c }
                // to samo wezwanie (np. po ponownym połączeniu) albo kolejne ze stanowiska, gdy ekran już dzwoni:
                // tylko aktualizacja, bez ponownego otwierania ekranu
                if (prevStation != c.station) startCall(c)
            }
            "call_cancel" -> {
                if (AppState.activeCall?.id == m.optString("id")) stopCall()
            }
            "alert" -> {
                val a = AlertInfo(m.getString("id"), m.optString("station"), m.optString("worker"), m.optLong("at"))
                if (a.id in ackedAlerts || AppState.alerts.any { it.id == a.id }) return
                val list = AppState.alerts + a
                AppState.alerts = list // od razu, żeby kolejna wiadomość widziała aktualną listę
                AppState.update { alerts = list }
                startAlert(a)
            }
            "alert_cancel" -> {
                val id = m.optString("id")
                ackedAlerts.remove(id)
                if (AppState.alerts.none { it.id == id }) return
                val list = AppState.alerts.filter { it.id != id }
                AppState.alerts = list
                AppState.update { alerts = list }
                if (list.isEmpty()) stopAlertSignal()
            }
            "state" -> {
                val arr = m.optJSONArray("workers")
                val list = mutableListOf<WorkerState>()
                if (arr != null) for (i in 0 until arr.length()) {
                    val w = arr.getJSONObject(i)
                    list.add(WorkerState(w.getString("id"), w.getString("name"), w.getString("status"),
                        w.optString("station"), w.optLong("since"), w.optBoolean("online"), w.optBoolean("escalated")))
                }
                val offset = m.optLong("now", System.currentTimeMillis()) - System.currentTimeMillis()
                AppState.update { tabletWorkers = list; serverTimeOffset = offset }
            }
            "station" -> {
                // nazwa stołu nadana w panelu serwera
                val name = m.optString("name")
                if (name != prefs.station) prefs.station = name
                AppState.update { }
                updateStatusNotification()
            }
            "tcall" -> {
                val tc = TableCallInfo(m.getString("id"), m.optString("from"), m.optString("reason"), m.optLong("at"))
                val same = AppState.tableCall?.id == tc.id
                AppState.tableCall = tc
                AppState.update { tableCall = tc }
                if (!same) startTableCall(tc)
            }
            "tcall_cancel" -> if (AppState.tableCall?.id == m.optString("id")) stopTableCall()
            "reasons" -> {
                // ≥1.5.1: "types" z polami; starszy serwer: tylko "req"
                val list = mutableListOf<ReqType>()
                val types = m.optJSONArray("types")
                if (types != null) for (i in 0 until types.length()) {
                    val o = types.optJSONObject(i) ?: continue
                    list.add(ReqType(o.optString("name"), o.optBoolean("count"), o.optBoolean("order")))
                } else m.optJSONArray("req")?.let { a -> for (i in 0 until a.length()) list.add(ReqType(a.optString(i), false, false)) }
                AppState.update { requestReasons = list }
            }
            "req_state" -> {
                val err = m.optString("error")
                if (err.isNotEmpty()) { AppState.update { toast = err }; return }
                val id = m.optString("id")
                val r = if (id.isEmpty()) null else MyRequest(id, m.optString("reason"), m.optLong("at"), m.optString("takenBy"))
                AppState.update { myRequest = r }
            }
            "req" -> {
                val r = ReqInfo(m.getString("id"), m.optString("station"), m.optString("reason"), m.optLong("at"))
                if (AppState.requests.any { it.id == r.id }) return
                val list = AppState.requests + r
                AppState.requests = list
                AppState.update { requests = list }
                if (r.id !in silencedReqs) startRequestSignal(r)
            }
            "req_cancel" -> {
                val id = m.optString("id")
                silencedReqs.remove(id)
                if (AppState.requests.none { it.id == id }) return
                val list = AppState.requests.filter { it.id != id }
                AppState.requests = list
                AppState.update { requests = list }
                if (loudRequests().isEmpty()) nm().cancel(NOTIF_REQ)
                if (AppState.alerts.isEmpty() && loudRequests().isEmpty()) stopAlertSignal()
            }
            "req_err" -> AppState.update { toast = m.optString("reason") }
            "call_result" -> {
                val msg = if (!m.optBoolean("ok")) m.optString("reason") else m.optString("warning")
                if (msg.isNotEmpty()) AppState.update { toast = msg }
            }
        }
    }

    // ---------- wezwanie (terminal) ----------

    private fun startCall(c: CallInfo) {
        alarm.start()
        val open = Intent(this, CallActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        val pi = PendingIntent.getActivity(this, 1, open, PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        val ackPi = PendingIntent.getBroadcast(this, 2, Intent(this, AckReceiver::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        val n = Notification.Builder(this, CH_CALL)
            .setSmallIcon(R.drawable.ic_notif)
            .setContentTitle("PODEJDŹ DO ${c.station}")
            .setContentText(c.reason.ifEmpty { c.station })
            .setCategory(Notification.CATEGORY_ALARM)
            .setOngoing(true)
            .setFullScreenIntent(pi, true)
            .setContentIntent(pi)
            .addAction(Notification.Action.Builder(null, "IDĘ", ackPi).build())
            .build()
        nm().notify(NOTIF_CALL, n)
        // Pokaż ekran wezwania od razu (działa, gdy aplikacja ma zgodę "wyświetlanie nad innymi aplikacjami"
        // albo jest na pierwszym planie; w innym wypadku zadziała powiadomienie pełnoekranowe).
        try { startActivity(open) } catch (_: Exception) {}
    }

    // ---------- alert brygadzisty ----------

    private fun startAlert(a: AlertInfo) {
        if (AppState.activeCall == null) alarm.start() // przy własnym wezwaniu alarm już dzwoni
        val open = Intent(this, AlertActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        val pi = PendingIntent.getActivity(this, 3, open, PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        val n = Notification.Builder(this, CH_CALL)
            .setSmallIcon(R.drawable.ic_notif)
            .setContentTitle("BRAK ODPOWIEDZI: ${a.station}")
            .setContentText("${a.worker} nie odpowiada na wezwanie")
            .setCategory(Notification.CATEGORY_ALARM)
            .setOngoing(true)
            .setFullScreenIntent(pi, true)
            .setContentIntent(pi)
            .build()
        nm().notify(NOTIF_ALERT, n)
        if (AppState.activeCall == null) try { startActivity(open) } catch (_: Exception) {}
    }

    // ---------- wezwanie osoby przy stole (tablet) ----------

    private fun startTableCall(tc: TableCallInfo) {
        alarm.start()
        val open = Intent(this, CallActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        val pi = PendingIntent.getActivity(this, 5, open, PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        val n = Notification.Builder(this, CH_CALL)
            .setSmallIcon(R.drawable.ic_notif)
            .setContentTitle("PODEJDŹ DO ${tc.from}")
            .setContentText(tc.reason)
            .setCategory(Notification.CATEGORY_ALARM)
            .setOngoing(true)
            .setFullScreenIntent(pi, true)
            .setContentIntent(pi)
            .build()
        nm().notify(NOTIF_CALL, n)
        try { startActivity(open) } catch (_: Exception) {}
    }

    private fun stopTableCall() {
        alarm.stop()
        nm().cancel(NOTIF_CALL)
        AppState.tableCall = null
        AppState.update { tableCall = null }
    }

    // ---------- prośby ze stołów (terminal brygadzisty) ----------

    private fun loudRequests() = AppState.requests.filter { it.id !in silencedReqs }

    private fun startRequestSignal(r: ReqInfo) {
        if (AppState.activeCall == null) alarm.start()
        val open = Intent(this, AlertActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        val pi = PendingIntent.getActivity(this, 6, open, PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        val n = Notification.Builder(this, CH_CALL)
            .setSmallIcon(R.drawable.ic_notif)
            .setContentTitle("PROŚBA: ${r.station}")
            .setContentText(r.reason)
            .setCategory(Notification.CATEGORY_ALARM)
            .setOngoing(true)
            .setFullScreenIntent(pi, true)
            .setContentIntent(pi)
            .build()
        nm().notify(NOTIF_REQ, n)
        if (AppState.activeCall == null) try { startActivity(open) } catch (_: Exception) {}
    }

    /** Brygadzista przyjmuje prośbę: pierwszy wygrywa, serwer odwołuje ją u pozostałych. */
    fun takeRequest(id: String) {
        if (!send(JSONObject().put("t", "req_take").put("id", id))) {
            AppState.update { toast = "Brak połączenia z serwerem" }
        }
    }

    private fun clearRequests() {
        silencedReqs.clear()
        AppState.requests = emptyList()
        AppState.update { requests = emptyList() }
        nm().cancel(NOTIF_REQ)
    }

    /** Brygadzista przyjął alerty do wiadomości: cisza, serwer zapisuje to w dzienniku. */
    fun ackAlerts() {
        for (a in AppState.alerts) {
            ackedAlerts.add(a.id)
            send(JSONObject().put("t", "alert_ack").put("id", a.id))
        }
        AppState.alerts = emptyList()
        AppState.update { alerts = emptyList() }
        // prośby zostają na liście (ekran główny), tylko bez dźwięku
        silencedReqs.addAll(AppState.requests.map { it.id })
        nm().cancel(NOTIF_REQ)
        stopAlertSignal()
    }

    private fun clearAlerts() {
        ackedAlerts.clear()
        AppState.alerts = emptyList()
        AppState.update { alerts = emptyList() }
        stopAlertSignal()
    }

    private fun stopAlertSignal() {
        nm().cancel(NOTIF_ALERT)
        if (AppState.activeCall == null) alarm.stop()
    }

    private fun stopCall() {
        ringingStation = null
        alarm.stop()
        nm().cancel(NOTIF_CALL)
        AppState.activeCall = null
        AppState.update { activeCall = null }
        // brygadzista miał w trakcie własnego wezwania nieprzyjęty alert albo prośbę: teraz je pokazujemy
        if (AppState.alerts.isNotEmpty() || loudRequests().isNotEmpty()) {
            alarm.start()
            try { startActivity(Intent(this, AlertActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)) } catch (_: Exception) {}
        }
    }

    fun ack() {
        val tc = AppState.tableCall
        if (AppState.activeCall == null && tc != null) {
            send(JSONObject().put("t", "tack").put("id", tc.id))
            stopTableCall()
            try { Toast.makeText(this, "Idziesz do ${tc.from}", Toast.LENGTH_LONG).show() } catch (_: Exception) {}
            return
        }
        val c = AppState.activeCall ?: run { alarm.stop(); nm().cancel(NOTIF_CALL); return }
        send(JSONObject().put("t", "ack").put("id", c.id))
        stopCall()
        showGoing(c.station)
    }

    // ---------- "Idziesz do KONTR_XX" po potwierdzeniu (tylko informacja, nie zasłania innych aplikacji) ----------

    private val goingClear = Runnable { clearGoing() }

    private fun showGoing(station: String) {
        val until = System.currentTimeMillis() + GOING_MS
        AppState.goingTo = station; AppState.goingUntil = until
        AppState.update { goingTo = station; goingUntil = until }
        val pi = PendingIntent.getActivity(this, 4, Intent(this, StartActivity::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        val n = Notification.Builder(this, CH_GOING)
            .setSmallIcon(R.drawable.ic_notif)
            .setContentTitle("Idziesz do $station")
            .setContentText("Potwierdzone – stół wie, że idziesz")
            .setOngoing(true)
            .setTimeoutAfter(GOING_MS)
            .setContentIntent(pi)
            .build()
        nm().notify(NOTIF_GOING, n)
        try { Toast.makeText(this, "Idziesz do $station", Toast.LENGTH_LONG).show() } catch (_: Exception) {}
        handler.removeCallbacks(goingClear)
        handler.postDelayed(goingClear, GOING_MS)
    }

    private fun clearGoing() {
        handler.removeCallbacks(goingClear)
        nm().cancel(NOTIF_GOING)
        if (AppState.goingTo.isEmpty()) return
        AppState.goingTo = ""; AppState.goingUntil = 0
        AppState.update { goingTo = ""; goingUntil = 0 }
    }

    // ---------- blokady (terminal zalogowany) ----------

    private fun acquireLocks() {
        if (prefs.mode != Prefs.MODE_TERMINAL) return
        if (wakeLock == null) {
            wakeLock = (getSystemService(Context.POWER_SERVICE) as PowerManager)
                .newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "przywolania:polaczenie").apply {
                    setReferenceCounted(false); acquire()
                }
        }
        if (wifiLock == null) {
            @Suppress("DEPRECATION")
            wifiLock = (applicationContext.getSystemService(Context.WIFI_SERVICE) as WifiManager)
                .createWifiLock(WifiManager.WIFI_MODE_FULL_HIGH_PERF, "przywolania:wifi").apply {
                    setReferenceCounted(false); acquire()
                }
        }
    }

    private fun releaseLocks() {
        try { wakeLock?.release() } catch (_: Exception) {}
        try { wifiLock?.release() } catch (_: Exception) {}
        wakeLock = null; wifiLock = null
    }

    // ---------- powiadomienia ----------

    private fun nm() = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager

    private fun createChannels() {
        val status = NotificationChannel(CH_STATUS, "Połączenie z serwerem", NotificationManager.IMPORTANCE_LOW)
        val call = NotificationChannel(CH_CALL, "Wezwania", NotificationManager.IMPORTANCE_HIGH).apply {
            setSound(null, null) // dźwięk odtwarza aplikacja (pętla do potwierdzenia)
            enableVibration(false)
            lockscreenVisibility = Notification.VISIBILITY_PUBLIC
            setBypassDnd(true)
        }
        val going = NotificationChannel(CH_GOING, "Idziesz do stołu", NotificationManager.IMPORTANCE_LOW)
        nm().createNotificationChannel(status)
        nm().createNotificationChannel(call)
        nm().createNotificationChannel(going)
    }

    private fun statusNotification(text: String): Notification {
        val pi = PendingIntent.getActivity(this, 0, Intent(this, StartActivity::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        return Notification.Builder(this, CH_STATUS)
            .setSmallIcon(R.drawable.ic_notif)
            .setContentTitle(if (prefs.mode == Prefs.MODE_TABLET) "Przywołania – ${prefs.station.ifEmpty { "bez stołu" }}" else "Przywołania")
            .setContentText(text)
            .setOngoing(true)
            .setContentIntent(pi)
            .build()
    }

    private fun updateStatusNotification() {
        handler.post {
            val text = when {
                !AppState.connected -> AppState.connectError.ifEmpty { "Łączenie z serwerem…" }
                prefs.mode == Prefs.MODE_TERMINAL && AppState.loggedInName.isNotEmpty() -> "Zalogowany: ${AppState.loggedInName}"
                prefs.mode == Prefs.MODE_TERMINAL -> "Połączono – nikt nie jest zalogowany"
                else -> "Połączono"
            }
            nm().notify(NOTIF_STATUS, statusNotification(text))
        }
    }

    companion object {
        const val CH_STATUS = "status"
        const val CH_CALL = "wezwania"
        const val CH_GOING = "idziesz"
        const val GOING_MS = 3 * 60_000L // tyle samo, ile tablet pokazuje "idzie" (serwer: comingDuration)
        const val NOTIF_STATUS = 1
        const val NOTIF_CALL = 2
        const val NOTIF_ALERT = 3
        const val NOTIF_GOING = 4
        const val NOTIF_REQ = 5
        const val ACTION_RECONNECT = "reconnect"
        const val ACTION_ACK = "ack"

        @Volatile var instance: LinkService? = null

        fun start(ctx: Context, action: String? = null) {
            val i = Intent(ctx, LinkService::class.java)
            if (action != null) i.action = action
            ctx.startForegroundService(i)
        }

        fun stop(ctx: Context) { ctx.stopService(Intent(ctx, LinkService::class.java)) }

        fun send(o: JSONObject): Boolean = instance?.send(o) ?: false
    }
}
