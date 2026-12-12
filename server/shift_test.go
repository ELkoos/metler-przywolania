package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseShiftEnds(t *testing.T) {
	got, err := ParseShiftEnds(" 23:00, 7:05\n15:00;15:00 ")
	if err != nil || strings.Join(got, ",") != "07:05,15:00,23:00" {
		t.Fatalf("%v %v", got, err)
	}
	if got, err := ParseShiftEnds(""); err != nil || len(got) != 0 {
		t.Fatalf("puste: %v %v", got, err)
	}
	for _, bad := range []string{"24:00", "15", "15:60", "ab:cd", "1:2:3", "1:00,2:00,3:00,4:00,5:00,6:00,7:00"} {
		if _, err := ParseShiftEnds(bad); err == nil {
			t.Fatalf("przyjęto %q", bad)
		}
	}
}

func TestShiftCrossed(t *testing.T) {
	loc := time.Local
	at := func(h, m, s int) time.Time { return time.Date(2026, 12, 14, h, m, s, 0, loc) }
	ends := []string{"15:00", "23:00"} // 14.12.2026 = poniedziałek
	if e := shiftCrossed(ends, nil, at(14, 59, 58), at(15, 0, 3)); e != "15:00" {
		t.Fatalf("15:00: %q", e)
	}
	if e := shiftCrossed(ends, nil, at(15, 0, 0), at(15, 0, 5)); e != "" {
		t.Fatalf("drugi raz o 15:00: %q", e)
	}
	if e := shiftCrossed(ends, nil, at(16, 0, 0), at(16, 0, 5)); e != "" {
		t.Fatalf("bez godziny: %q", e)
	}
	// przez północ: 13.12 = niedziela (lista weekendowa), 14.12 = poniedziałek
	if e := shiftCrossed(nil, []string{"23:59"}, time.Date(2026, 12, 13, 23, 58, 58, 0, loc), at(0, 0, 3)); e != "23:59" {
		t.Fatalf("północ: %q", e)
	}
	if e := shiftCrossed([]string{"23:59"}, nil, time.Date(2026, 12, 13, 23, 58, 58, 0, loc), at(0, 0, 3)); e != "" {
		t.Fatalf("niedziela wg listy pn–pt: %q", e)
	}
	if e := shiftCrossed([]string{"00:00"}, nil, time.Date(2026, 12, 13, 23, 59, 58, 0, loc), at(0, 0, 3)); e != "00:00" {
		t.Fatalf("00:00: %q", e)
	}
	// weekend osobno: sobota 12.12 o 14:00 tylko z listy weekendowej
	sat := func(h, m, s int) time.Time { return time.Date(2026, 12, 12, h, m, s, 0, loc) }
	if e := shiftCrossed([]string{"14:00"}, nil, sat(13, 59, 58), sat(14, 0, 3)); e != "" {
		t.Fatalf("sobota wg pn–pt: %q", e)
	}
	if e := shiftCrossed([]string{"15:00"}, []string{"14:00"}, sat(13, 59, 58), sat(14, 0, 3)); e != "14:00" {
		t.Fatalf("sobota weekend: %q", e)
	}
	if e := shiftCrossed([]string{"15:00"}, []string{"14:00"}, at(13, 59, 58), at(14, 0, 3)); e != "" {
		t.Fatalf("poniedziałek wg weekendu: %q", e)
	}
}

func TestShiftLogout(t *testing.T) {
	store, _, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Upsert("", "Anna Nowak", "", false)
	_ = store.Upsert("", "Jan Kowalski", "", false)
	if err := store.SetShiftEnds([]string{"15:00"}, []string{"15:00"}); err != nil {
		t.Fatal(err)
	}
	hub := NewHub(store, NewCallLog(store.dir))
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", wsHandler(hub, store))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	key := store.Config.DeviceKey

	ids := map[string]string{}
	for _, w := range store.Workers() {
		ids[w.Name] = w.ID
	}
	anna := dial(t, srv.URL, url.Values{"role": {"terminal"}, "key": {key}, "device": {"T1"}})
	anna.send(map[string]any{"t": "login", "worker": ids["Anna Nowak"]})
	anna.wait("login_ok", nil)
	jan := dial(t, srv.URL, url.Values{"role": {"terminal"}, "key": {key}, "device": {"T2"}})
	jan.send(map[string]any{"t": "login", "worker": ids["Jan Kowalski"]})
	jan.wait("login_ok", nil)
	tab := dial(t, srv.URL, url.Values{"role": {"tablet"}, "key": {key}, "station": {"KONTR_A"}, "device": {"A"}})
	tab.wait("state", func(m map[string]any) bool { return statusOf(m, "Jan Kowalski") == "dostepny" })
	// Jan ma niepotwierdzone wezwanie w chwili końca zmiany
	tab.send(map[string]any{"t": "call", "worker": ids["Jan Kowalski"]})
	call := jan.wait("call", nil)

	day := time.Now()
	t1 := time.Date(day.Year(), day.Month(), day.Day(), 14, 59, 58, 0, time.Local)
	hub.mu.Lock()
	hub.now = func() time.Time { return t1 } // pętla co 5 s nie przesuwa czasu testu
	hub.shiftChecked = t1
	hub.expireLocked(t1.Add(5 * time.Second))
	_, annaIn := hub.sessions[ids["Anna Nowak"]]
	_, janIn := hub.sessions[ids["Jan Kowalski"]]
	hub.mu.Unlock()
	if annaIn || !janIn {
		t.Fatalf("po 15:00: anna %v (ma być wylogowana), jan %v (ma zostać do końca wezwania)", annaIn, janIn)
	}
	m := anna.wait("logged_out", nil)
	if !strings.Contains(m["reason"].(string), "Koniec zmiany (15:00)") {
		t.Fatalf("powód: %v", m)
	}

	// Jan potwierdza: wezwanie trwa ("idzie"), nadal zalogowany; po jego końcu wylogowanie
	jan.send(map[string]any{"t": "ack", "id": call["id"]})
	tab.wait("state", func(m map[string]any) bool { return statusOf(m, "Jan Kowalski") == "idzie" })
	hub.mu.Lock()
	hub.expireLocked(t1.Add(10 * time.Second))
	_, janIn = hub.sessions[ids["Jan Kowalski"]]
	hub.mu.Unlock()
	if !janIn {
		t.Fatal("Jan wylogowany w trakcie wezwania")
	}
	hub.mu.Lock()
	hub.sessions[ids["Jan Kowalski"]].Call = nil // koniec "idzie"
	hub.expireLocked(t1.Add(15 * time.Second))
	_, janIn = hub.sessions[ids["Jan Kowalski"]]
	hub.mu.Unlock()
	if janIn {
		t.Fatal("Jan nie wylogowany po końcu wezwania")
	}
	jan.wait("logged_out", nil)

	// ponowne logowanie po końcu zmiany działa i nie jest od razu wylogowane
	anna.send(map[string]any{"t": "login", "worker": ids["Anna Nowak"]})
	anna.wait("login_ok", nil)
	hub.mu.Lock()
	hub.expireLocked(t1.Add(20 * time.Second))
	_, annaIn = hub.sessions[ids["Anna Nowak"]]
	hub.mu.Unlock()
	if !annaIn {
		t.Fatal("ponowne logowanie wylogowane")
	}
	hub.calls.Flush()
	b, _ := os.ReadFile(filepath.Join(store.dir, "zdarzenia-"+time.Now().Format("2006-01")+".csv"))
	if ev := string(b); strings.Count(ev, "koniec_zmiany") != 2 {
		t.Fatalf("zdarzenia koniec_zmiany: %s", b)
	}
}

func TestShiftAdminForm(t *testing.T) {
	store, _, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hub := NewHub(store, NewCallLog(store.dir))
	mux := http.NewServeMux()
	adminRoutes(mux, hub, store)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	post := func(ends string, weekend ...string) (int, string) {
		form := url.Values{"action": {"shift_end"}, "ends": {ends}, "weekend": weekend}
		req, _ := http.NewRequest("POST", srv.URL+"/admin", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth("x", store.Config.AdminPassword)
		req.Header.Set("Origin", srv.URL)
		c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b := new(strings.Builder)
		_, _ = io.Copy(b, resp.Body)
		return resp.StatusCode, b.String()
	}
	both := func(s *Store) string {
		w, we := s.ShiftEnds()
		return strings.Join(w, ",") + "|" + strings.Join(we, ",")
	}
	if code, _ := post("23:00, 15:00", "14:00"); code != http.StatusSeeOther || both(store) != "15:00,23:00|14:00" {
		t.Fatalf("zapis: %d %v", code, both(store))
	}
	if code, body := post("15:00", "25:00"); code != 200 || !strings.Contains(body, "Zła godzina końca zmiany") || both(store) != "15:00,23:00|14:00" {
		t.Fatalf("błędna godzina: %d %v", code, both(store))
	}
	// po ponownym otwarciu konfiguracji wartości zostają
	s2, _, err := OpenStore(store.dir)
	if err != nil || both(s2) != "15:00,23:00|14:00" {
		t.Fatalf("po odczycie: %v %v", both(s2), err)
	}
	if code, body := post("", ""); code != http.StatusSeeOther || both(store) != "|" {
		t.Fatalf("wyłączenie: %d %v %s", code, both(store), body)
	}
}
