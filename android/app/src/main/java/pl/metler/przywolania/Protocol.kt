package pl.metler.przywolania

import org.json.JSONArray
import org.json.JSONObject
import java.net.URLEncoder

/**
 * Czyste funkcje protokołu (bez Androida): adres połączenia, odstęp ponownego łączenia,
 * odczyt list z wiadomości serwera. Testowane w app/src/test.
 */
object Protocol {
    const val RETRY_START_MS = 1000L
    const val RETRY_MAX_MS = 10_000L

    /** Adres WebSocket: http(s)/ws(s) albo sam host; domyślny port 8443 (szyfrowane) lub 8080. */
    fun wsUrl(server: String, role: String, key: String, deviceId: String, version: String, station: String?): String {
        val raw = server.trim()
        val secure = raw.startsWith("https://") || raw.startsWith("wss://")
        var s = raw.substringAfter("://").trimEnd('/')
        if (!s.contains(":")) s += if (secure) ":8443" else ":8080"
        fun e(v: String) = URLEncoder.encode(v, "UTF-8")
        val q = "role=${e(role)}&key=${e(key)}&device=${e(deviceId)}&ver=${e(version)}" +
                if (station != null) "&station=${e(station)}" else ""
        return (if (secure) "wss" else "ws") + "://$s/ws?$q"
    }

    /** Kolejny odstęp ponownego łączenia: podwajany, najwyżej 10 s. */
    fun nextRetry(current: Long): Long = (current * 2).coerceAtMost(RETRY_MAX_MS)

    /** Terminal: lista pracowników do logowania. Wpis bez id albo nazwy jest pomijany. */
    fun workers(arr: JSONArray?): List<PublicWorker> {
        val out = mutableListOf<PublicWorker>()
        if (arr != null) for (i in 0 until arr.length()) {
            val w = arr.optJSONObject(i) ?: continue
            val id = w.optString("id"); val name = w.optString("name")
            if (id.isEmpty() || name.isEmpty()) continue
            out.add(PublicWorker(id, name, w.optBoolean("hasPin")))
        }
        return out
    }

    /** Tablet: stan zalogowanych pracowników. Wpis bez id jest pomijany. */
    fun workerStates(arr: JSONArray?): List<WorkerState> {
        val out = mutableListOf<WorkerState>()
        if (arr != null) for (i in 0 until arr.length()) {
            val w = arr.optJSONObject(i) ?: continue
            val id = w.optString("id")
            if (id.isEmpty()) continue
            out.add(WorkerState(id, w.optString("name"), w.optString("status"),
                w.optString("station"), w.optLong("since"), w.optBoolean("online"), w.optBoolean("escalated")))
        }
        return out
    }

    /** Tablet: gotowe prośby. Serwer ≥1.5.1 wysyła "types" z polami, starszy tylko "req" z nazwami. */
    fun reqTypes(m: JSONObject): List<ReqType> {
        val out = mutableListOf<ReqType>()
        val types = m.optJSONArray("types")
        if (types != null) {
            for (i in 0 until types.length()) {
                val o = types.optJSONObject(i) ?: continue
                val name = o.optString("name")
                if (name.isNotEmpty()) out.add(ReqType(name, o.optBoolean("count"), o.optBoolean("order")))
            }
        } else m.optJSONArray("req")?.let { a ->
            for (i in 0 until a.length()) a.optString(i).takeIf { it.isNotEmpty() }?.let { out.add(ReqType(it, false, false)) }
        }
        return out
    }

    /** Tekst błędu połączenia dla ekranu. */
    fun connectError(httpCode: Int?, t: Throwable, server: String): String = when (httpCode) {
        401 -> "Zły klucz urządzenia"
        400 -> "Błędne ustawienia (rola/stanowisko)"
        else -> if (t is javax.net.ssl.SSLException || t.cause is java.security.cert.CertificateException)
            "Certyfikat serwera nie pasuje do ustawień (pin)" else "Brak połączenia z serwerem $server"
    }
}
