package pl.metler.przywolania

import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.IOException
import javax.net.ssl.SSLHandshakeException

class ProtocolTest {
    @Test fun adresSzyfrowanyZDomyslnymPortem() {
        assertEquals("wss://192.168.0.244:8443/ws?role=tablet&key=k%2B1&device=d&ver=1.5.2&station=KONTR_A",
            Protocol.wsUrl(" https://192.168.0.244/ ", "tablet", "k+1", "d", "1.5.2", "KONTR_A"))
    }

    @Test fun adresBezSchematuIZPortem() {
        assertEquals("ws://nas:9000/ws?role=terminal&key=k&device=d&ver=1",
            Protocol.wsUrl("nas:9000", "terminal", "k", "d", "1", null))
        assertEquals("ws://nas:8080/ws?role=terminal&key=k&device=d&ver=1",
            Protocol.wsUrl("http://nas", "terminal", "k", "d", "1", null))
    }

    @Test fun odstepLaczeniaPodwajanyDo10s() {
        var d = Protocol.RETRY_START_MS
        val seen = mutableListOf<Long>()
        repeat(6) { seen.add(d); d = Protocol.nextRetry(d) }
        assertEquals(listOf(1000L, 2000L, 4000L, 8000L, 10_000L, 10_000L), seen)
    }

    @Test fun pracownicyBezIdSaPomijani() {
        val arr = JSONArray("""[{"id":"a","name":"Anna","hasPin":true},{"name":"bez id"},"zly",{"id":"b","name":"Bartek"}]""")
        assertEquals(listOf(PublicWorker("a", "Anna", true), PublicWorker("b", "Bartek", false)), Protocol.workers(arr))
        assertTrue(Protocol.workers(null).isEmpty())
    }

    @Test fun stanPracownikow() {
        val arr = JSONArray("""[{"id":"a","name":"Anna","status":"wezwany","station":"KONTR_A","since":5,"online":true,"escalated":true},{"status":"x"}]""")
        assertEquals(listOf(WorkerState("a", "Anna", "wezwany", "KONTR_A", 5, true, true)), Protocol.workerStates(arr))
    }

    @Test fun prosbyNowyIStarySerwer() {
        val nowy = JSONObject("""{"types":[{"name":"Potrzebna etykieta","count":true,"order":true},{"name":""},{"name":"Awaria"}],"req":["inne"]}""")
        assertEquals(listOf(ReqType("Potrzebna etykieta", true, true), ReqType("Awaria", false, false)), Protocol.reqTypes(nowy))
        val stary = JSONObject("""{"req":["Awaria","","Wyjaśnienie"]}""")
        assertEquals(listOf(ReqType("Awaria", false, false), ReqType("Wyjaśnienie", false, false)), Protocol.reqTypes(stary))
    }

    @Test fun tekstyBledowPolaczenia() {
        assertEquals("Zły klucz urządzenia", Protocol.connectError(401, IOException(), "s"))
        assertEquals("Certyfikat serwera nie pasuje do ustawień (pin)", Protocol.connectError(null, SSLHandshakeException("x"), "s"))
        assertEquals("Brak połączenia z serwerem https://nas", Protocol.connectError(null, IOException(), "https://nas"))
    }
}
