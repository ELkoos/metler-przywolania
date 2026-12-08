package pl.metler.przywolania

import android.os.Handler
import android.os.Looper

data class PublicWorker(val id: String, val name: String, val hasPin: Boolean)
data class WorkerState(
    val id: String, val name: String, val status: String,
    val station: String, val since: Long, val online: Boolean,
    val escalated: Boolean = false
)
data class CallInfo(val id: String, val station: String, val at: Long, val reason: String = "")
/** Tablet: brygadzista wzywa osobę przy stole do siebie. */
data class TableCallInfo(val id: String, val from: String, val reason: String, val at: Long)
/** Terminal brygadzisty: prośba ze stołu. */
data class ReqInfo(val id: String, val station: String, val reason: String, val at: Long)
/** Tablet: prośba wysłana z tego stołu (takenBy pusty = czeka). */
data class MyRequest(val id: String, val reason: String, val at: Long, val takenBy: String)
/** Alert dla brygadzisty: wezwany pracownik nie odpowiada. */
data class AlertInfo(val id: String, val station: String, val worker: String, val at: Long)

/** Wspólny stan aplikacji, obserwowany przez ekrany. Zmiany tylko w wątku głównym. */
object AppState {
    var connected = false
    var connectError: String = ""
    var workers: List<PublicWorker> = emptyList()       // terminal: lista do logowania
    var loggedInName: String = ""                        // terminal: zalogowany pracownik
    var loginError: String = ""
    var tabletWorkers: List<WorkerState> = emptyList()   // tablet: zalogowani pracownicy
    var serverTimeOffset: Long = 0                       // serwer - lokalnie, ms
    var activeCall: CallInfo? = null                     // terminal: bieżące wezwanie
    var breakAt: Long = 0                                // terminal: początek przerwy (czas serwera, ms), 0 = brak
    var alerts: List<AlertInfo> = emptyList()            // terminal brygadzisty: wezwania bez odpowiedzi
    var goingTo: String = ""                             // terminal: stół, do którego pracownik idzie (po "IDĘ")
    var goingUntil: Long = 0                             // do kiedy pokazywać "Idziesz do" (czas lokalny, ms)
    var tableCall: TableCallInfo? = null                 // tablet: wezwanie osoby przy stole
    var requestReasons: List<ReqType> = emptyList()       // tablet: gotowe prośby (z panelu admina)
    var myRequest: MyRequest? = null                     // tablet: prośba wysłana z tego stołu
    var requests: List<ReqInfo> = emptyList()            // terminal brygadzisty: prośby ze stołów
    var toast: String = ""

    private val main = Handler(Looper.getMainLooper())
    private val listeners = mutableSetOf<() -> Unit>()

    fun listen(l: () -> Unit) { listeners.add(l) }
    fun unlisten(l: () -> Unit) { listeners.remove(l) }

    fun update(block: AppState.() -> Unit) {
        main.post {
            block()
            listeners.toList().forEach { it() }
        }
    }

    fun takeToast(): String { val t = toast; toast = ""; return t }
}

/** Prośba ze stołu z listy w panelu; count = przyciski ilości, order = pole nr zamówienia Base. */
data class ReqType(val name: String, val count: Boolean, val order: Boolean)
