package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type tc struct {
	t    *testing.T
	conn *websocket.Conn
}

func dial(t *testing.T, base string, q url.Values) *tc {
	t.Helper()
	ctx, c := context.WithTimeout(context.Background(), 3*time.Second)
	defer c()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/ws?"+q.Encode(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return &tc{t, conn}
}

func (c *tc) send(m map[string]any) {
	b, _ := json.Marshal(m)
	if err := c.conn.Write(context.Background(), websocket.MessageText, b); err != nil {
		c.t.Fatal(err)
	}
}

// wait czyta wiadomości aż trafi na typ t spełniający warunek.
func (c *tc) wait(typ string, ok func(map[string]any) bool) map[string]any {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for {
		_, b, err := c.conn.Read(ctx)
		if err != nil {
			c.t.Fatalf("czekam na %s: %v", typ, err)
		}
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if m["t"] == typ && (ok == nil || ok(m)) {
			return m
		}
	}
}

func statusOf(m map[string]any, name string) string {
	for _, w := range m["workers"].([]any) {
		wm := w.(map[string]any)
		if wm["name"] == name {
			return wm["status"].(string)
		}
	}
	return ""
}

func TestFlow(t *testing.T) {
	store, _, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Upsert("", "Anna Nowak", "1234", false)
	_ = store.Upsert("", "Jan Kowalski", "", false)
	hub := NewHub(store, NewCallLog(store.dir))
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", wsHandler(hub, store))
	adminRoutes(mux, hub, store)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	key := store.Config.DeviceKey

	// zły klucz
	resp, _ := http.Get(srv.URL + "/ws?role=tablet&station=X&key=zly")
	if resp.StatusCode != 401 {
		t.Fatalf("zly klucz: %d", resp.StatusCode)
	}
	// panel bez hasła
	resp, _ = http.Get(srv.URL + "/admin")
	if resp.StatusCode != 401 {
		t.Fatalf("admin bez hasla: %d", resp.StatusCode)
	}

	term := dial(t, srv.URL, url.Values{"role": {"terminal"}, "key": {key}, "device": {"T1"}})
	wl := term.wait("workers", nil)
	var anna string
	for _, w := range wl["list"].([]any) {
		if w.(map[string]any)["name"] == "Anna Nowak" {
			anna = w.(map[string]any)["id"].(string)
		}
	}
	term.send(map[string]any{"t": "login", "worker": anna, "pin": "0000"})
	term.wait("login_err", nil)
	term.send(map[string]any{"t": "login", "worker": anna, "pin": "1234"})
	term.wait("login_ok", nil)

	tab1 := dial(t, srv.URL, url.Values{"role": {"tablet"}, "key": {key}, "station": {"Stanowisko 1"}, "device": {"A"}})
	tab1.wait("state", func(m map[string]any) bool { return statusOf(m, "Anna Nowak") == "dostepny" })
	tab2 := dial(t, srv.URL, url.Values{"role": {"tablet"}, "key": {key}, "station": {"Stanowisko 2"}, "device": {"B"}})
	tab2.wait("state", nil)

	tab1.send(map[string]any{"t": "call", "worker": anna})
	tab1.wait("call_result", func(m map[string]any) bool { return m["ok"] == true })
	call := term.wait("call", nil)
	if call["station"] != "STANOWISKO_1" {
		t.Fatalf("stanowisko: %v", call["station"])
	}
	tab2.wait("state", func(m map[string]any) bool { return statusOf(m, "Anna Nowak") == "wezwany" })

	// drugie stanowisko nie może przejąć niepotwierdzonego wezwania
	tab2.send(map[string]any{"t": "call", "worker": anna})
	tab2.wait("call_result", func(m map[string]any) bool { return m["ok"] == false })

	// rozłączenie i ponowne połączenie terminala: wezwanie wraca
	_ = term.conn.CloseNow()
	tab1.wait("state", func(m map[string]any) bool { return statusOf(m, "Anna Nowak") == "wezwany" })
	term = dial(t, srv.URL, url.Values{"role": {"terminal"}, "key": {key}, "device": {"T1"}})
	term.send(map[string]any{"t": "login", "worker": anna, "pin": "1234"})
	term.wait("login_ok", nil)
	call = term.wait("call", nil)

	term.send(map[string]any{"t": "ack", "id": call["id"]})
	tab1.wait("state", func(m map[string]any) bool { return statusOf(m, "Anna Nowak") == "idzie" })

	// anulowanie (+ podwójne dotknięcie nie tworzy drugiego wezwania)
	tab1.send(map[string]any{"t": "call", "worker": anna})
	c2 := term.wait("call", nil)
	tab1.send(map[string]any{"t": "call", "worker": anna})
	tab1.wait("call_result", nil)
	tab1.wait("call_result", nil)
	tab1.send(map[string]any{"t": "cancel", "worker": anna})
	term.wait("call_cancel", func(m map[string]any) bool { return m["id"] == c2["id"] })

	// wylogowanie: znika z tabletów
	term.send(map[string]any{"t": "logout"})
	tab2.wait("state", func(m map[string]any) bool { return statusOf(m, "Anna Nowak") == "" })
}

func TestStationAssignment(t *testing.T) {
	store, _, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Upsert("", "Anna Nowak", "", false)
	hub := NewHub(store, NewCallLog(store.dir))
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", wsHandler(hub, store))
	adminRoutes(mux, hub, store)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	key := store.Config.DeviceKey

	// tablet bez nazwy: łączy się, ale nie może wzywać
	tab := dial(t, srv.URL, url.Values{"role": {"tablet"}, "key": {key}, "device": {"T1"}})
	if m := tab.wait("station", nil); m["name"] != "" {
		t.Fatalf("oczekiwano pustego stołu: %v", m)
	}
	tab.send(map[string]any{"t": "call", "worker": store.Workers()[0].ID})
	tab.wait("call_result", func(m map[string]any) bool { return m["ok"] == false })

	// przypisanie w panelu dociera do połączonego tabletu
	form := url.Values{"action": {"station"}, "device": {"T1"}, "name": {"kontr 12"}}
	req, _ := http.NewRequest("POST", srv.URL+"/admin", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("x", store.Config.AdminPassword)
	// bez nagłówka Origin: odrzucone (CSRF)
	if resp, err := http.DefaultClient.Do(req.Clone(req.Context())); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("csrf: %v %v", err, resp)
	}
	req, _ = http.NewRequest("POST", srv.URL+"/admin", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("x", store.Config.AdminPassword)
	req.Header.Set("Origin", srv.URL)
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("panel: %v %v", err, resp)
	}
	tab.wait("station", func(m map[string]any) bool { return m["name"] == "KONTR_12" })

	// po ponownym połączeniu przypisanie z panelu wygrywa z nazwą wpisaną lokalnie
	tab2 := dial(t, srv.URL, url.Values{"role": {"tablet"}, "key": {key}, "device": {"T1"}, "station": {"INNY"}})
	tab2.wait("station", func(m map[string]any) bool { return m["name"] == "KONTR_12" })
	if got := store.Station("T1"); got != "KONTR_12" {
		t.Fatalf("zapis: %q", got)
	}
}

func TestLimiter(t *testing.T) {
	now := time.Now()
	l := NewLimiter(3, time.Minute, 5*time.Minute)
	l.now = func() time.Time { return now }
	l.Fail("a")
	l.Fail("a")
	if l.Blocked("a") > 0 {
		t.Fatal("za wcześnie zablokowany")
	}
	if !l.Fail("a") || l.Blocked("a") == 0 {
		t.Fatal("powinien być zablokowany po 3 próbach")
	}
	l.Success("a") // w trakcie blokady sukces jej nie zdejmuje
	if l.Blocked("a") == 0 {
		t.Fatal("blokada zdjęta za wcześnie")
	}
	now = now.Add(6 * time.Minute)
	if l.Blocked("a") > 0 {
		t.Fatal("blokada powinna wygasnąć")
	}
}

func TestPinLimit(t *testing.T) {
	store, _, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Upsert("", "Ewa Test", "4321", false)
	id := store.Workers()[0].ID
	hub := NewHub(store, NewCallLog(store.dir))
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", wsHandler(hub, store))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	term := dial(t, srv.URL, url.Values{"role": {"terminal"}, "key": {store.Config.DeviceKey}, "device": {"P1"}})
	for i := 0; i < 5; i++ {
		term.send(map[string]any{"t": "login", "worker": id, "pin": "0000"})
		term.wait("login_err", nil)
	}
	// po 5 błędach nawet dobry PIN jest odrzucony
	term.send(map[string]any{"t": "login", "worker": id, "pin": "4321"})
	m := term.wait("login_err", nil)
	if !strings.Contains(m["reason"].(string), "Za dużo") {
		t.Fatalf("oczekiwano blokady: %v", m)
	}
}

func TestCert(t *testing.T) {
	dir := t.TempDir()
	crt, _, err := ensureCert(dir)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.LoadX509KeyPair(crt, filepath.Join(dir, "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(pair.Certificate[0])
	if !strings.HasPrefix(SPKIPin(c), "sha256/") || c.NotAfter.Before(time.Now().AddDate(9, 0, 0)) {
		t.Fatalf("certyfikat: %v %s", c.NotAfter, SPKIPin(c))
	}
}

func TestAllowList(t *testing.T) {
	a, err := ParseAllowList("192.168.0.0/23")
	if err != nil {
		t.Fatal(err)
	}
	for addr, want := range map[string]bool{
		"192.168.0.244:5000": true, "192.168.1.255:1": true, "192.168.2.1:1": false,
		"10.0.0.5:1": false, "127.0.0.1:1": true, "[::1]:1": true, "172.17.0.1:1": false,
	} {
		if got := a.Allowed(addr); got != want {
			t.Errorf("%s: %v, oczekiwano %v", addr, got, want)
		}
	}
	none, _ := ParseAllowList("")
	if !none.Allowed("8.8.8.8:1") {
		t.Error("pusta lista powinna przepuszczać wszystko")
	}
	if _, err := ParseAllowList("192.168.0.0/99"); err == nil {
		t.Error("oczekiwano błędu")
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/zdrowie", nil)
	req.RemoteAddr = "203.0.113.9:4000"
	a.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("kod %d", rec.Code)
	}
}

func TestEscalation(t *testing.T) {
	store, _, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Upsert("", "Anna Nowak", "", false)
	_ = store.Upsert("", "Jan Brygadzista", "1111", true)
	_ = store.Upsert("", "Ola Brygadzista", "", true)
	ids := map[string]string{}
	for _, w := range store.Workers() {
		ids[w.Name] = w.ID
	}
	hub := NewHub(store, NewCallLog(store.dir))
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", wsHandler(hub, store))
	adminRoutes(mux, hub, store)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	key := store.Config.DeviceKey

	anna := dial(t, srv.URL, url.Values{"role": {"terminal"}, "key": {key}, "device": {"T1"}, "ver": {"1.3.0"}})
	anna.send(map[string]any{"t": "login", "worker": ids["Anna Nowak"]})
	anna.wait("login_ok", nil)
	jan := dial(t, srv.URL, url.Values{"role": {"terminal"}, "key": {key}, "device": {"T2"}, "ver": {"1.3.0"}})
	jan.send(map[string]any{"t": "login", "worker": ids["Jan Brygadzista"], "pin": "1111"})
	jan.wait("login_ok", nil)
	jan.send(map[string]any{"t": "status", "battery": 55, "charging": true})

	tab := dial(t, srv.URL, url.Values{"role": {"tablet"}, "key": {key}, "station": {"KONTR_01"}, "device": {"A"}, "ver": {"1.3.0"}})
	tab.wait("state", nil)
	tab.send(map[string]any{"t": "call", "worker": ids["Anna Nowak"]})
	call := anna.wait("call", nil)

	// 61 s bez odpowiedzi
	hub.mu.Lock()
	if hub.expireLocked(time.Now().Add(61 * time.Second)) {
		hub.broadcastStateLocked()
	}
	hub.mu.Unlock()
	a := jan.wait("alert", nil)
	if a["station"] != "KONTR_01" || a["worker"] != "Anna Nowak" || a["id"] != call["id"] {
		t.Fatalf("alert: %v", a)
	}
	tab.wait("state", func(m map[string]any) bool {
		for _, w := range m["workers"].([]any) {
			if wm := w.(map[string]any); wm["name"] == "Anna Nowak" {
				return wm["escalated"] == true
			}
		}
		return false
	})

	// brygadzista logujący się później też dostaje trwający alert
	ola := dial(t, srv.URL, url.Values{"role": {"terminal"}, "key": {key}, "device": {"T3"}})
	ola.send(map[string]any{"t": "login", "worker": ids["Ola Brygadzista"]})
	ola.wait("alert", func(m map[string]any) bool { return m["id"] == call["id"] })

	// panel brygadzisty: tylko z hasłem, tylko odczyt
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var cookie *http.Cookie
	get := func(path, pass string) *http.Response {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		if pass != "" {
			req.SetBasicAuth("", pass)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	login := func(id, pin string) *http.Response {
		req, _ := http.NewRequest("POST", srv.URL+"/brygadzista/logowanie", strings.NewReader(url.Values{"id": {id}, "pin": {pin}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", srv.URL)
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	// bez sesji: przekierowanie na logowanie, dane 401
	if r := get("/brygadzista", ""); r.StatusCode != 303 || r.Header.Get("Location") != "/brygadzista/logowanie" {
		t.Fatalf("brygadzista bez sesji: %d %s", r.StatusCode, r.Header.Get("Location"))
	}
	if r := get("/brygadzista/stan", ""); r.StatusCode != 401 {
		t.Fatalf("stan bez sesji: %d", r.StatusCode)
	}
	// strona logowania pokazuje tylko brygadzistów z PIN-em
	lp := get("/brygadzista/logowanie", "")
	body, _ := io.ReadAll(lp.Body)
	if !strings.Contains(string(body), "Jan Brygadzista") || strings.Contains(string(body), "Ola Brygadzista") || strings.Contains(string(body), "Anna Nowak") {
		t.Fatalf("lista na stronie logowania: %s", body)
	}
	// zły PIN, brygadzista bez PIN-u, zwykły pracownik: odmowa
	for _, c := range [][2]string{{ids["Jan Brygadzista"], "9999"}, {ids["Ola Brygadzista"], ""}, {ids["Anna Nowak"], ""}} {
		if r := login(c[0], c[1]); r.StatusCode != 200 || len(r.Cookies()) != 0 {
			t.Fatalf("logowanie %v powinno sie nie udac: %d", c, r.StatusCode)
		}
	}
	pinLimiter.Success("w:" + ids["Jan Brygadzista"])
	adminLimiter.Success("127.0.0.1")
	r := login(ids["Jan Brygadzista"], "1111")
	if r.StatusCode != 303 || len(r.Cookies()) != 1 {
		t.Fatalf("logowanie Jana: %d", r.StatusCode)
	}
	cookie = r.Cookies()[0]
	if r := get("/brygadzista", ""); r.StatusCode != 200 {
		t.Fatalf("brygadzista z sesja: %d", r.StatusCode)
	} else if b, _ := io.ReadAll(r.Body); !strings.Contains(string(b), `id="tablica"`) || !strings.Contains(string(b), `href="/panel.css"`) {
		t.Fatalf("brygadzista: brak podgladu na jednym ekranie")
	}
	if r := get("/brygadzista/raporty", ""); r.StatusCode != 303 || r.Header.Get("Location") != "/brygadzista#raporty" {
		t.Fatalf("raporty brygadzisty: %d", r.StatusCode)
	}
	r = get("/brygadzista/stan", "")

	var st struct {
		Alerts    []alertInfo    `json:"alerts"`
		Terminals []TerminalInfo `json:"terminals"`
		Tablets   []TabletInfo   `json:"tablets"`
	}
	_ = json.NewDecoder(r.Body).Decode(&st)
	if len(st.Alerts) != 1 || st.Alerts[0].Station != "KONTR_01" {
		t.Fatalf("alerty w panelu: %+v", st.Alerts)
	}
	foundJan := false
	for _, tm := range st.Terminals {
		if tm.Worker == "Jan Brygadzista" {
			foundJan = true
			if tm.Battery != 55 || !tm.Charging || tm.Version != "1.3.0" || !tm.Foreman || tm.IP == "" {
				t.Fatalf("terminal Jana: %+v", tm)
			}
		}
	}
	if !foundJan || len(st.Tablets) != 1 || st.Tablets[0].Version != "1.3.0" {
		t.Fatalf("terminale/tablety: %+v %+v", st.Terminals, st.Tablets)
	}
	req, _ := http.NewRequest("POST", srv.URL+"/brygadzista", nil)
	req.AddCookie(cookie)
	req.Header.Set("Origin", srv.URL)
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 405 {
		t.Fatalf("POST brygadzista: %d", resp.StatusCode)
	}
	// sesja nie otwiera panelu administratora
	if r := get("/admin", ""); r.StatusCode != 401 {
		t.Fatalf("admin z sesja brygadzisty: %d", r.StatusCode)
	}
	// zmiana PIN-u kończy sesję; hasło administratora otwiera panel brygadzisty
	_ = store.Upsert(ids["Jan Brygadzista"], "Jan Brygadzista", "2222", true)
	if r := get("/brygadzista/stan", ""); r.StatusCode != 401 {
		t.Fatalf("sesja po zmianie PIN-u: %d", r.StatusCode)
	}
	cookie = nil
	if r := get("/brygadzista/stan", store.Config.AdminPassword); r.StatusCode != 200 {
		t.Fatalf("brygadzista haslem admina: %d", r.StatusCode)
	}

	// brygadzista przyjmuje alert, pracownik potwierdza: alert odwołany u wszystkich
	jan.send(map[string]any{"t": "alert_ack", "id": call["id"]})
	anna.send(map[string]any{"t": "ack", "id": call["id"]})
	jan.wait("alert_cancel", func(m map[string]any) bool { return m["id"] == call["id"] })
	ola.wait("alert_cancel", func(m map[string]any) bool { return m["id"] == call["id"] })
	if len(hub.Alerts()) != 0 {
		t.Fatal("alert nie zniknal")
	}

	// statystyki z dziennika
	from, to := StatsPeriod("dzis", time.Now())
	hub.calls.Flush()
	s := ComputeStats(store.dir, from, to)
	if s.Total.Calls != 1 || s.Total.Acks != 1 || s.Total.Escalated != 1 || len(s.Stations) != 1 || s.Stations[0].Name != "KONTR_01" {
		t.Fatalf("statystyki: %+v", s)
	}
	r = get("/admin/statystyki?okres=7dni", store.Config.AdminPassword)
	if r.StatusCode != 200 {
		t.Fatalf("statystyki admin: %d", r.StatusCode)
	}
}

func TestStatsParse(t *testing.T) {
	dir := t.TempDir()
	loc := time.Local
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, loc)
	csv := "\xef\xbb\xbfczas;zdarzenie;pracownik_id;pracownik;stanowisko;info\n" +
		"2026-11-20 08:00:00;wezwanie;a;Anna;KONTR_02;\n" +
		"2026-11-20 08:00:10;potwierdzenie;a;Anna;KONTR_02;10 s\n" +
		"2026-11-20 09:00:00;wezwanie;a;Anna;KONTR_10;\n" +
		"2026-11-20 09:00:30;potwierdzenie;a;Anna;KONTR_10;30 s\n" +
		"2026-11-20 10:00:00;wezwanie;b;Bartek;KONTR_02;\n" +
		"2026-11-20 10:05:00;wygasle;b;Bartek;KONTR_02;\n" +
		"2026-11-14 10:00:00;wezwanie;b;Bartek;KONTR_02;\n"
	if err := os.WriteFile(filepath.Join(dir, "zdarzenia-2026-11.csv"), []byte(csv), 0o644); err != nil {
		t.Fatal(err)
	}
	from, to := StatsPeriod("dzis", now)
	s := ComputeStats(dir, from, to)
	if s.Total.Calls != 3 || s.Total.Acks != 2 || s.Total.Expired != 1 || s.Total.AvgSec != 20 || s.Total.MedianSec != 20 || s.Total.MaxSec != 30 {
		t.Fatalf("razem: %+v", s.Total)
	}
	if len(s.Stations) != 2 || s.Stations[0].Name != "KONTR_02" || s.Stations[1].Name != "KONTR_10" {
		t.Fatalf("stoly: %+v", s.Stations)
	}
	from, to = StatsPeriod("7dni", now)
	if s = ComputeStats(dir, from, to); s.Total.Calls != 4 {
		t.Fatalf("7 dni: %+v", s.Total)
	}
}

func TestPinStorage(t *testing.T) {
	dir := t.TempDir()
	// workers.json z wersji 1.3.0: PIN otwartym tekstem
	old := `[{"id":"a1","name":"Anna","pin":"1234","foreman":true},{"id":"b2","name":"Bartek","pin":""}]`
	if err := os.WriteFile(filepath.Join(dir, "workers.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	store, _, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "workers.json"))
	if strings.Contains(string(raw), `"1234"`) || !strings.Contains(string(raw), "pbkdf2-sha256$") {
		t.Fatalf("PIN nie zamieniony na skrot: %s", raw)
	}
	if !store.CheckPin("a1", "1234") || store.CheckPin("a1", "1235") || !store.CheckPin("b2", "") || store.CheckPin("b2", "x") {
		t.Fatal("CheckPin po migracji")
	}
	// hasło z literami i znakami (np. z WMS)
	if err := store.UpsertPin("a1", "Anna", "Wms#2026xY", false, true); err != nil {
		t.Fatal(err)
	}
	if !store.CheckPin("a1", "Wms#2026xY") || store.CheckPin("a1", "1234") || !store.ForemanLogin("a1", "Wms#2026xY") {
		t.Fatal("haslo alfanumeryczne")
	}
	// pusty PIN przy zapisie = bez zmian; "usuń" = bez PIN-u
	_ = store.UpsertPin("a1", "Anna", "", false, true)
	if !store.CheckPin("a1", "Wms#2026xY") {
		t.Fatal("pusty PIN zmienil haslo")
	}
	_ = store.UpsertPin("a1", "Anna", "", true, true)
	if !store.CheckPin("a1", "") || store.ForemanLogin("a1", "") {
		t.Fatal("usuniecie PIN-u")
	}
	if err := store.UpsertPin("a1", "Anna", "ma spacje", false, true); err == nil {
		t.Fatal("PIN ze spacja przyjety")
	}
}

func TestReports(t *testing.T) {
	store, _, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hub := NewHub(store, NewCallLog(store.dir))
	hub.calls.Write("wezwanie", "a", "Anna", "KONTR_01", "")
	_ = os.WriteFile(filepath.Join(store.dir, "inny.txt"), []byte("tajne"), 0o600)
	mux := http.NewServeMux()
	adminRoutes(mux, hub, store)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	get := func(path string) (int, string) {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.SetBasicAuth("", store.Config.AdminPassword)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	month := time.Now().Format("2006-01")
	code, body := get("/admin/raporty")
	if code != 200 || !strings.Contains(body, "zdarzenia-"+month+".csv") {
		t.Fatalf("raporty: %d", code)
	}
	if code, body = get("/admin/dziennik?plik=zdarzenia-" + month + ".csv"); code != 200 || !strings.Contains(body, "KONTR_01") {
		t.Fatalf("pobranie: %d %s", code, body)
	}
	for _, bad := range []string{"inny.txt", "../config.json", "config.json", "zdarzenia-2026-11.csv/../config.json"} {
		if code, _ = get("/admin/dziennik?plik=" + url.QueryEscape(bad)); code != 404 {
			t.Fatalf("%s: %d", bad, code)
		}
	}
	if code, body = get("/admin"); code != 200 || strings.Contains(body, `id="statystyki"`) || !strings.Contains(body, "/admin/raporty") {
		t.Fatalf("panel bez statystyk, z zakladka: %d", code)
	}
	if !strings.Contains(body, `href="/panel.css"`) || !strings.Contains(body, `data-tab="pracownicy"`) || !strings.Contains(body, `action="/admin#pracownicy"`) {
		t.Fatalf("menu panelu: brak arkusza, zakladek albo powrotu na zakladke")
	}
	if !strings.Contains(body, `id="tablica"`) || !strings.Contains(body, "renderBoard(d)") {
		t.Fatalf("podglad na jednym ekranie: brak tablicy")
	}
	if code, body = get("/panel.css"); code != 200 || !strings.Contains(body, "nav.menu") || !strings.Contains(body, ".tiles") {
		t.Fatalf("panel.css: %d", code)
	}
	if code, body = get("/panel.js"); code != 200 || !strings.Contains(body, "function renderBoard") {
		t.Fatalf("panel.js: %d", code)
	}
}

func TestIcons(t *testing.T) {
	mux := http.NewServeMux()
	iconRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for p, ct := range map[string]string{
		"/favicon.ico":                      "image/x-icon",
		"/apple-touch-icon.png":             "image/png",
		"/ikony/icon-192.png":               "image/png",
		"/ikony/icon-512.png":               "image/png",
		"/ikony/icon-maskable-512.png":      "image/png",
		"/ikony/icon.svg":                   "image/svg+xml",
		"/manifest-admin.webmanifest":       "application/manifest+json; charset=utf-8",
		"/manifest-brygadzista.webmanifest": "application/manifest+json; charset=utf-8",
	} {
		r, err := http.Get(srv.URL + p)
		if err != nil || r.StatusCode != 200 || r.Header.Get("Content-Type") != ct {
			t.Fatalf("%s: %v %v %s", p, err, r.StatusCode, r.Header.Get("Content-Type"))
		}
		if strings.HasSuffix(p, ".webmanifest") {
			var m struct {
				StartURL string `json:"start_url"`
				Icons    []struct{ Src string }
			}
			if err := json.NewDecoder(r.Body).Decode(&m); err != nil || len(m.Icons) != 4 || m.StartURL == "" {
				t.Fatalf("%s: zly manifest %v %+v", p, err, m)
			}
		}
		r.Body.Close()
	}
	for _, p := range []string{"/ikony/../config.json", "/ikony/brak.png", "/ikony/icon.txt"} {
		if r, _ := http.Get(srv.URL + p); r.StatusCode != 404 {
			t.Fatalf("%s: %d", p, r.StatusCode)
		}
	}
}

func TestBreak(t *testing.T) {
	store, _, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Upsert("", "Anna Nowak", "", false)
	id := store.Workers()[0].ID
	hub := NewHub(store, NewCallLog(store.dir))
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", wsHandler(hub, store))
	adminRoutes(mux, hub, store)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	key := store.Config.DeviceKey

	anna := dial(t, srv.URL, url.Values{"role": {"terminal"}, "key": {key}, "device": {"T1"}, "ver": {"1.4.0"}})
	anna.send(map[string]any{"t": "login", "worker": id})
	anna.wait("login_ok", nil)
	if m := anna.wait("break", nil); m["at"].(float64) != 0 {
		t.Fatalf("po zalogowaniu bez przerwy: %v", m)
	}
	nowy := dial(t, srv.URL, url.Values{"role": {"tablet"}, "key": {key}, "station": {"KONTR_01"}, "device": {"A"}, "ver": {"1.4.0"}})
	nowy.wait("state", nil)
	stary := dial(t, srv.URL, url.Values{"role": {"tablet"}, "key": {key}, "station": {"KONTR_02"}, "device": {"B"}, "ver": {"1.3.2"}})
	stary.wait("state", nil)

	// w trakcie niepotwierdzonego wezwania przerwy nie da się włączyć
	nowy.send(map[string]any{"t": "call", "worker": id})
	call := anna.wait("call", nil)
	anna.send(map[string]any{"t": "break", "on": true})
	anna.wait("break_err", nil)
	anna.send(map[string]any{"t": "ack", "id": call["id"]})
	nowy.wait("state", func(m map[string]any) bool { return statusOf(m, "Anna Nowak") == "idzie" })

	// przerwa: nowy tablet widzi "przerwa", stary nie widzi osoby wcale
	anna.send(map[string]any{"t": "break", "on": true})
	anna.wait("break", func(m map[string]any) bool { return m["at"].(float64) > 0 })
	nowy.wait("state", func(m map[string]any) bool { return statusOf(m, "Anna Nowak") == "przerwa" })
	stary.wait("state", func(m map[string]any) bool { return statusOf(m, "Anna Nowak") == "" })
	nowy.send(map[string]any{"t": "call", "worker": id})
	if r := nowy.wait("call_result", nil); r["ok"] != false || !strings.Contains(r["reason"].(string), "przerwę od") {
		t.Fatalf("wezwanie osoby na przerwie: %v", r)
	}

	// alert o długiej przerwie: domyślnie wyłączony, po włączeniu w panelu widoczny
	if len(hub.BreakAlerts()) != 0 {
		t.Fatal("alert o przerwie domyślnie powinien być wyłączony")
	}
	_ = store.SetBreakAlertMin(1)
	hub.mu.Lock()
	for _, s := range hub.sessions {
		s.BreakAt = s.BreakAt.Add(-2 * time.Minute)
	}
	hub.expireLocked(time.Now())
	hub.mu.Unlock()
	if b := hub.BreakAlerts(); len(b) != 1 || b[0].Worker != "Anna Nowak" {
		t.Fatalf("alert o długiej przerwie: %v", b)
	}

	// koniec przerwy
	anna.send(map[string]any{"t": "break", "on": false})
	anna.wait("break", func(m map[string]any) bool { return m["at"].(float64) == 0 })
	stary.wait("state", func(m map[string]any) bool { return statusOf(m, "Anna Nowak") == "dostepny" })

	// terminal wznawia przerwę po ponownym połączeniu (np. po auto-wylogowaniu)
	anna.send(map[string]any{"t": "logout"})
	anna.wait("logged_out", nil)
	at := time.Now().Add(-5 * time.Minute).UnixMilli()
	anna.send(map[string]any{"t": "login", "worker": id, "breakAt": at})
	if m := anna.wait("break", nil); int64(m["at"].(float64)) != at {
		t.Fatalf("wznowienie przerwy: %v", m)
	}
	nowy.wait("state", func(m map[string]any) bool { return statusOf(m, "Anna Nowak") == "przerwa" })

	hub.calls.Flush()
	st := ComputeStats(store.dir, time.Now().Add(-time.Hour), time.Now().Add(time.Minute))
	if len(st.Workers) != 1 || st.Workers[0].Breaks != 1 || st.Workers[0].BreakSec < 100 {
		t.Fatalf("statystyki przerw: %+v", st.Workers)
	}
}

func TestVersionAtLeast(t *testing.T) {
	for v, want := range map[string]bool{"1.4.0": true, "1.4": true, "1.10.1": true, "2.0.0": true, "1.3.2": false, "": false, "dev": false} {
		if versionAtLeast(v, 1, 4) != want {
			t.Fatalf("%q", v)
		}
	}
}

func TestAppDownload(t *testing.T) {
	dir := t.TempDir()
	store, _, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	appRoutes(mux, store, dir)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	get := func(path, key string) (int, string) {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		if key != "" {
			req.Header.Set("X-Klucz", key)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}
	key := store.Config.DeviceKey
	if c, _ := get("/aplikacja/wersja", ""); c != 401 {
		t.Fatalf("bez klucza: %d", c)
	}
	if c, _ := get("/aplikacja/przywolania.apk", "zly"); c != 401 {
		t.Fatalf("zly klucz: %d", c)
	}
	if c, _ := get("/aplikacja/wersja", key); c != 404 {
		t.Fatalf("bez APK: %d", c)
	}
	_ = os.MkdirAll(filepath.Join(dir, "aplikacja"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "aplikacja", "przywolania.apk"), []byte("APK"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "aplikacja", "wersja.txt"), []byte("14\r\n"), 0o644)
	// sha256("APK")
	if c, b := get("/aplikacja/wersja", key); c != 200 || b != "14 10afe906c21b884d05e639938df0779bf1bb5c0c68bcf34b1c2c1fc84e65bc85\n" {
		t.Fatalf("wersja: %d %q", c, b)
	}
	if c, b := get("/aplikacja/przywolania.apk", key); c != 200 || b != "APK" {
		t.Fatalf("apk: %d %q", c, b)
	}
}

func TestMessages(t *testing.T) {
	store, _, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Upsert("", "Anna Nowak", "", false)
	_ = store.Upsert("", "Jan Brygadzista", "1111", true)
	_ = store.Upsert("", "Ola Brygadzista", "", true)
	ids := map[string]string{}
	for _, w := range store.Workers() {
		ids[w.Name] = w.ID
	}
	hub := NewHub(store, NewCallLog(store.dir))
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", wsHandler(hub, store))
	adminRoutes(mux, hub, store)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	key := store.Config.DeviceKey
	term := func(dev, worker, pin, ver string) *tc {
		c := dial(t, srv.URL, url.Values{"role": {"terminal"}, "key": {key}, "device": {dev}, "ver": {ver}})
		c.send(map[string]any{"t": "login", "worker": ids[worker], "pin": pin})
		c.wait("login_ok", nil)
		return c
	}
	anna := term("T1", "Anna Nowak", "", "1.4.0")
	jan := term("T2", "Jan Brygadzista", "1111", "1.5.0")
	ola := term("T3", "Ola Brygadzista", "", "1.5.0")
	tab := dial(t, srv.URL, url.Values{"role": {"tablet"}, "key": {key}, "station": {"KONTR_C"}, "device": {"A"}, "ver": {"1.5.0"}})
	tab.wait("reasons", func(m map[string]any) bool { return len(m["req"].([]any)) == 3 && len(m["types"].([]any)) == 4 })
	tab.wait("req_state", func(m map[string]any) bool { return m["id"] == "" })
	old := dial(t, srv.URL, url.Values{"role": {"tablet"}, "key": {key}, "station": {"KONTR_D"}, "device": {"B"}, "ver": {"1.4.0"}})
	old.wait("state", nil)

	// panel: logowanie Jana
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("POST", srv.URL+"/brygadzista/logowanie", strings.NewReader(url.Values{"id": {ids["Jan Brygadzista"]}, "pin": {"1111"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	resp, err := noRedirect.Do(req)
	if err != nil || len(resp.Cookies()) != 1 {
		t.Fatalf("logowanie: %v", err)
	}
	cookie := resp.Cookies()[0]
	action := func(v url.Values, withCookie bool, origin string) (int, map[string]any) {
		r, _ := http.NewRequest("POST", srv.URL+"/brygadzista/akcja", strings.NewReader(v.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if withCookie {
			r.AddCookie(cookie)
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(res.Body).Decode(&m)
		return res.StatusCode, m
	}
	// bez sesji i spoza panelu: odrzucone
	if c, _ := action(url.Values{"a": {"wezwij"}}, false, srv.URL); c != 401 {
		t.Fatalf("bez sesji: %d", c)
	}
	if c, _ := action(url.Values{"a": {"wezwij"}}, true, "http://zly.example"); c != 403 {
		t.Fatalf("obcy origin: %d", c)
	}
	// powód spoza listy
	if _, m := action(url.Values{"a": {"wezwij"}, "worker": {ids["Anna Nowak"]}, "reason": {"cokolwiek"}}, true, srv.URL); m["ok"] != false {
		t.Fatalf("zly powod: %v", m)
	}
	// 1. wezwanie pracownika do brygadzisty: terminal 1.4 dostaje station = nazwa brygadzisty + powód
	if _, m := action(url.Values{"a": {"wezwij"}, "worker": {ids["Anna Nowak"]}, "reason": {"Rozmowa"}}, true, srv.URL); m["ok"] != true {
		t.Fatalf("wezwij: %v", m)
	}
	c := anna.wait("call", nil)
	if c["station"] != "Jan Brygadzista" || c["reason"] != "Rozmowa" || c["from"] != "brygadzista" {
		t.Fatalf("call: %v", c)
	}
	// stół nie może przejąć wezwanej osoby
	tab.send(map[string]any{"t": "call", "worker": ids["Anna Nowak"]})
	if r := tab.wait("call_result", nil); r["ok"] != false || !strings.Contains(r["reason"].(string), "Jan Brygadzista") {
		t.Fatalf("call_result: %v", r)
	}
	anna.send(map[string]any{"t": "ack", "id": c["id"]})
	tab.wait("state", func(m map[string]any) bool { return statusOf(m, "Anna Nowak") == "idzie" })

	// 2. wezwanie osoby przy stole: stary tablet odrzucony, nowy dostaje alarm
	if _, m := action(url.Values{"a": {"wezwij"}, "station": {"KONTR_D"}, "reason": {"Rozmowa"}}, true, srv.URL); m["ok"] != false || !strings.Contains(m["error"].(string), "1.5.0") {
		t.Fatalf("stary tablet: %v", m)
	}
	if _, m := action(url.Values{"a": {"wezwij"}, "station": {"KONTR_C"}, "reason": {"Zmiana stanowiska"}}, true, srv.URL); m["ok"] != true {
		t.Fatalf("wezwij stol: %v", m)
	}
	tcall := tab.wait("tcall", nil)
	if tcall["from"] != "Jan Brygadzista" || tcall["reason"] != "Zmiana stanowiska" {
		t.Fatalf("tcall: %v", tcall)
	}
	tab.send(map[string]any{"t": "tack", "id": tcall["id"]})
	tab.wait("tcall_cancel", nil)
	tcs, _ := hub.Messages()
	if len(tcs) != 1 || tcs[0].AckAt.IsZero() {
		t.Fatalf("tableCalls: %+v", tcs)
	}

	// 3. prośba ze stołu: oba brygadziści 1.5 dostają, Ola na przerwie nie
	ola.send(map[string]any{"t": "break", "on": true})
	ola.wait("break", func(m map[string]any) bool { return m["at"].(float64) > 0 })
	tab.send(map[string]any{"t": "request", "reason": "Nieznany"})
	if s := tab.wait("req_state", nil); s["error"] == nil {
		t.Fatalf("zly powod prosby: %v", s)
	}
	tab.send(map[string]any{"t": "request", "reason": "Awaria"})
	st := tab.wait("req_state", func(m map[string]any) bool { return m["id"] != "" })
	r := jan.wait("req", nil)
	if r["station"] != "KONTR_C" || r["reason"] != "Awaria" || r["id"] != st["id"] {
		t.Fatalf("req: %v", r)
	}
	// Ola kończy przerwę: dostaje otwartą prośbę
	ola.send(map[string]any{"t": "break", "on": false})
	ola.wait("req", func(m map[string]any) bool { return m["id"] == r["id"] })
	// Jan bierze z terminala, Ola dostaje odwołanie, tablet widzi kto
	jan.send(map[string]any{"t": "req_take", "id": r["id"]})
	ola.wait("req_cancel", func(m map[string]any) bool { return m["id"] == r["id"] })
	taken := tab.wait("req_state", func(m map[string]any) bool { return m["takenBy"] != nil })
	if taken["takenBy"] != "Jan Brygadzista" {
		t.Fatalf("takenBy: %v", taken)
	}
	// druga osoba nie może przyjąć
	if _, m := action(url.Values{"a": {"biore"}, "id": {r["id"].(string)}}, true, srv.URL); m["ok"] != false {
		t.Fatalf("podwojne przyjecie: %v", m)
	}
	// „Potrzebna etykieta [ilość] [zamówienie]” (1.5.1): walidacja i treść
	tab.send(map[string]any{"t": "request", "reason": "Potrzebna etykieta", "labels": 3, "order": "12a"})
	if s := tab.wait("req_state", nil); s["error"] == nil {
		t.Fatalf("zly nr zamowienia: %v", s)
	}
	tab.send(map[string]any{"t": "request", "reason": "Potrzebna etykieta", "order": "123"})
	if s := tab.wait("req_state", nil); s["error"] == nil {
		t.Fatalf("bez ilosci: %v", s)
	}
	tab.send(map[string]any{"t": "request", "reason": "Potrzebna etykieta", "labels": 2})
	tab.wait("req_state", func(m map[string]any) bool { return m["reason"] == "Potrzebna etykieta: 2 szt." })
	tab.send(map[string]any{"t": "request", "reason": "Potrzebna etykieta", "labels": 3, "order": " 987654 "})
	want := "Potrzebna etykieta: 3 szt., zam. 987654"
	tab.wait("req_state", func(m map[string]any) bool { return m["reason"] == want })
	jan.wait("req", func(m map[string]any) bool { return m["reason"] == want })
	if _, rq := hub.Messages(); len(rq) == 0 || rq[0].Order != "987654" || rq[0].Labels != 3 {
		t.Fatalf("prosba etykiety: %+v", rq)
	}
	// 1.5.2: „Załatwione” ze stołu i z panelu zamyka prośbę od razu
	tab.send(map[string]any{"t": "request", "reason": "Awaria"})
	d1 := tab.wait("req_state", func(m map[string]any) bool { return m["reason"] == "Awaria" })
	tab.send(map[string]any{"t": "request_done", "id": d1["id"]})
	tab.wait("req_state", func(m map[string]any) bool { return m["id"] == "" })
	jan.wait("req_cancel", func(m map[string]any) bool { return m["id"] == d1["id"] })
	tab.send(map[string]any{"t": "request", "reason": "Awaria"})
	d2 := tab.wait("req_state", func(m map[string]any) bool { return m["reason"] == "Awaria" })
	if _, m := action(url.Values{"a": {"zalatwione"}, "id": {d2["id"].(string)}}, true, srv.URL); m["ok"] != true {
		t.Fatalf("zalatwione z panelu: %v", m)
	}
	tab.wait("req_state", func(m map[string]any) bool { return m["id"] == "" })
	hub.calls.Flush()
	if ev, _ := os.ReadFile(filepath.Join(store.dir, "zdarzenia-"+time.Now().Format("2006-01")+".csv")); !strings.Contains(string(ev), "prosba_zalatwiona") {
		t.Fatal("brak zdarzenia prosba_zalatwiona")
	}
	// tekst wpisany + anulowanie
	tab.send(map[string]any{"t": "request", "text": "  skaner   nie czyta  "})
	st = tab.wait("req_state", func(m map[string]any) bool { return m["reason"] == "skaner nie czyta" })
	jan.wait("req", func(m map[string]any) bool { return m["reason"] == "skaner nie czyta" })
	tab.send(map[string]any{"t": "request_cancel", "id": st["id"]})
	jan.wait("req_cancel", func(m map[string]any) bool { return m["id"] == st["id"] })
	tab.wait("req_state", func(m map[string]any) bool { return m["id"] == "" })

	// wygasanie: wezwanie stołu bez odpowiedzi po 5 min
	if _, m := action(url.Values{"a": {"wezwij"}, "station": {"KONTR_C"}, "reason": {"Rozmowa"}}, true, srv.URL); m["ok"] != true {
		t.Fatalf("wezwij stol 2: %v", m)
	}
	tc2 := tab.wait("tcall", nil)
	hub.mu.Lock()
	hub.expireLocked(time.Now().Add(6 * time.Minute))
	hub.mu.Unlock()
	tab.wait("tcall_cancel", func(m map[string]any) bool { return m["id"] == tc2["id"] })

	// lista powodów z panelu admina trafia od razu na tablet
	call, req2 := []string{"A"}, []string{"X", "Y"}
	if err := store.SetReasons(call, req2); err != nil {
		t.Fatal(err)
	}
	hub.ReasonsChanged()
	tab.wait("reasons", func(m map[string]any) bool { return len(m["req"].([]any)) == 2 })
	if _, err := ParseReasons(strings.Repeat("x", 41)); err == nil {
		t.Fatal("za dlugi powod")
	}
	_ = old
}

func TestLabels(t *testing.T) {
	store, _, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pr, err := ParsePrinters("kontr_c 192.168.0.161\n\n")
	if err != nil || pr["KONTR_C"] != "192.168.0.161" {
		t.Fatalf("drukarki: %v %v", pr, err)
	}
	if _, err := ParsePrinters("KONTR_C drukarka"); err == nil {
		t.Fatal("zly adres przyjety")
	}
	if err := store.SetLabels("tok", false, pr, true); err != nil {
		t.Fatal(err)
	}
	var calls []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Header.Get("X-BLToken") != "tok" {
			t.Errorf("token: %q", r.Header.Get("X-BLToken"))
		}
		calls = append(calls, r.FormValue("method")+" "+r.FormValue("parameters"))
		switch r.FormValue("method") {
		case "getOrderPackages":
			io.WriteString(w, `{"status":"SUCCESS","packages":[{"package_id":11,"courier_package_nr":"620A","courier_code":"paczkomaty","courier_other_name":"inpost_smart"},{"package_id":"12","courier_package_nr":"620B","courier_code":"paczkomaty","tracking_status":"1"}]}`)
		case "getLabel":
			io.WriteString(w, `{"status":"SUCCESS","extension":"pdf","label":"`+base64.StdEncoding.EncodeToString([]byte("%PDF"))+`"}`)
		default:
			io.WriteString(w, `{"status":"ERROR","error_code":"X","error_message":"nieznana"}`)
		}
	}))
	defer fake.Close()
	baseAPI = fake.URL
	l := NewLabels(store, NewCallLog(store.dir))
	l.render = func(data []byte, ext string) (image.Image, error) {
		if ext != "pdf" || string(data) != "%PDF" {
			t.Errorf("render: %s %q", ext, data)
		}
		img := image.NewGray(image.Rect(0, 0, 297, 420)) // czarna strona A6 w punktach
		return img, nil
	}
	var sentTo string
	var sent []byte
	l.sendRaw = func(addr string, data []byte) error { sentTo, sent = addr, data; return nil }

	pk, err := l.Packages(5)
	if err != nil || len(pk) != 2 || pk[0].Number != "620A" || pk[0].Printed != "" {
		t.Fatalf("przesylki: %+v %v", pk, err)
	}
	if _, err := l.Print(5, []int64{99}, "KONTR_C", "Jan"); err == nil {
		t.Fatal("obca przesylka przyjeta")
	}
	if _, err := l.Print(5, []int64{11}, "KONTR_Z", "Jan"); err == nil || !strings.Contains(err.Error(), "drukarki") {
		t.Fatalf("stol bez drukarki: %v", err)
	}
	n, err := l.Print(5, []int64{11, 12}, "KONTR_C", "Jan")
	if err != nil || n != 2 || sentTo != "192.168.0.161:9100" {
		t.Fatalf("druk: %d %v %s", n, err, sentTo)
	}
	head := "CLS\r\nBITMAP 0,0,100,1200,0,"
	one := len(head) + 100*1200 + len("\r\nPRINT 1\r\n")
	if len(sent) != 2*one || !strings.HasPrefix(string(sent), head) {
		t.Fatalf("zadanie TSPL: %d bajtow", len(sent))
	}
	// czarna strona 297x420 -> 800x1131, wyśrodkowana; po obrocie 180° czarne są ostatnie wiersze
	bits := sent[len(head) : len(head)+100*1200]
	if bits[0] != 0xFF || bits[len(bits)-50] != 0x00 {
		t.Fatalf("obrot: pierwszy %x, koncowy %x", bits[0], bits[len(bits)-50])
	}
	pk, _ = l.Packages(5)
	if !strings.Contains(pk[0].Printed, "KONTR_C (Jan)") {
		t.Fatalf("znacznik wydruku: %+v", pk[0])
	}
	// zapamiętane po restarcie
	if l2 := NewLabels(store, NewCallLog(store.dir)); len(l2.done) != 2 {
		t.Fatalf("plik wydrukow: %v", l2.done)
	}
	if !strings.Contains(strings.Join(calls, "|"), `getLabel {"courier_code":"paczkomaty","package_id":12}`) {
		t.Fatalf("getLabel: %v", calls)
	}
}

func TestTableOrders(t *testing.T) {
	for in, want := range map[string]string{
		"PI 1194860/MAG/2026|Kontr_G":          "KONTR_G",
		"PI 1192762/MAG/2026|Kontr_X|GAB_A":    "KONTR_X",
		"FWSTO-OSS 193277/MAG/2026|K_MASZYNA1": "",
		"PI 1192765/MAG/2026":                  "",
	} {
		if got := StationFromField(in); got != want {
			t.Errorf("%q: %q, chce %q", in, got, want)
		}
	}
	store, _, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetLabels("tok", false, map[string]string{}, true)
	now := time.Now()
	type ord struct {
		id        int64
		conf, ins time.Time
		f         string
	}
	var orders []ord
	// 250 zamówień maszyny w ciągu 3 dni (strony po 100), plus zamówienia stołów
	for i := 0; i < 250; i++ {
		orders = append(orders, ord{int64(1000 + i), now.Add(-72*time.Hour + time.Duration(i)*15*time.Minute), now.Add(-time.Hour), "PI x|K_MASZYNA1"})
	}
	orders = append(orders,
		ord{501, now.Add(-80 * time.Hour), now.Add(-10 * time.Minute), "PI 1/MAG|Kontr_G"},      // stare potwierdzenie, świeże spakowanie
		ord{502, now.Add(-5 * time.Hour), now.Add(-30 * time.Minute), "PI 2/MAG|Kontr_G|GAB_A"}, // wcześniej spakowane
		ord{503, now.Add(-2 * time.Hour), now.Add(-3 * time.Hour), "PI 3/MAG|Kontr_A"},          // za stare spakowanie
	)
	sort.Slice(orders, func(i, j int) bool { return orders[i].conf.Before(orders[j].conf) })
	var mu sync.Mutex
	calls := 0
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		var p struct {
			StatusID int64 `json:"status_id"`
			From     int64 `json:"date_confirmed_from"`
		}
		_ = json.Unmarshal([]byte(r.FormValue("parameters")), &p)
		mu.Lock()
		calls++
		mu.Unlock()
		if r.FormValue("method") != "getOrders" {
			t.Errorf("zapytanie: %s %s", r.FormValue("method"), r.FormValue("parameters"))
		}
		if p.StatusID == 341657 { // Błąd Etykiety: najświeższe zamówienie KONTR_G
			fmt.Fprintf(w, `{"status":"SUCCESS","orders":[{"order_id":777,"date_confirmed":%d,"date_in_status":%d,"extra_field_2":"PI 7/MAG|Kontr_G"}]}`, now.Add(-20*time.Hour).Unix(), now.Add(-2*time.Minute).Unix())
			return
		}
		if p.StatusID != packedStatusID {
			fmt.Fprint(w, `{"status":"SUCCESS","orders":[]}`)
			return
		}
		var out []string
		for _, o := range orders {
			if o.conf.Unix() >= p.From && len(out) < 100 {
				out = append(out, fmt.Sprintf(`{"order_id":%d,"date_confirmed":%d,"date_in_status":%d,"extra_field_2":%q}`, o.id, o.conf.Unix(), o.ins.Unix(), o.f))
			}
		}
		fmt.Fprintf(w, `{"status":"SUCCESS","orders":[%s]}`, strings.Join(out, ","))
	}))
	defer fake.Close()
	baseAPI = fake.URL
	l := NewLabels(store, NewCallLog(store.dir))
	if got, err := l.Orders.Lookup("kontr_g", now); err != nil || got != "777" {
		t.Fatalf("KONTR_G: %q %v", got, err)
	}
	if got, _ := l.Orders.Lookup("KONTR_A", now); got != "" {
		t.Fatalf("KONTR_A za stare: %q", got)
	}
	if got := l.Orders.last["KONTR_G"]; got.Order != "777" {
		t.Fatalf("ostatnie: %+v", got)
	}
	if calls > 14 {
		t.Fatalf("za duzo zapytan: %d", calls)
	}
}

func TestLabelTestPrint(t *testing.T) {
	store, _, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetLabels("", false, map[string]string{"KONTR_G": "192.168.0.156"}, true)
	l := NewLabels(store, NewCallLog(store.dir))
	var addr string
	var job []byte
	l.sendRaw = func(a string, d []byte) error { addr, job = a, d; return nil }
	if err := l.TestPrint("kontr_x", "admin"); err == nil {
		t.Fatal("stol bez drukarki")
	}
	if err := l.TestPrint("kontr_g", "admin"); err != nil {
		t.Fatal(err)
	}
	if addr != "192.168.0.156:9100" || !bytes.HasPrefix(job, []byte("CLS\r\nBITMAP 0,0,100,1200,0,")) || !bytes.HasSuffix(job, []byte("PRINT 1\r\n")) {
		t.Fatalf("zadanie: %s %q", addr, job[:40])
	}
	img := testLabelImage([]string{"TEST ETYKIETY", "KONTR_G"})
	black := 0
	for y := 0; y < labelH; y += 4 {
		for x := 0; x < labelW; x += 4 {
			if img.(*image.Gray).GrayAt(x, y).Y < 128 {
				black++
			}
		}
	}
	if black < 2000 {
		t.Fatalf("pusta etykieta testowa: %d", black)
	}
}
