package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

// Czasy działania wezwań.
var (
	ackTimeout     = 60 * time.Second // po tym czasie bez potwierdzenia: status "brak odpowiedzi"
	callExpire     = 5 * time.Minute  // po tym czasie niepotwierdzone wezwanie wygasa
	comingDuration = 3 * time.Minute  // jak długo po potwierdzeniu tablet pokazuje "idzie"
	offlineGrace   = 10 * time.Minute // jak długo po utracie połączenia pracownik zostaje na liście (szary)
)

type Call struct {
	ID      string    `json:"id"`
	Station string    `json:"station"`
	At      time.Time `json:"at"`
	AckAt   time.Time `json:"ackAt,omitempty"`
	// Escalated: minęło ackTimeout bez potwierdzenia, brygadziści dostali alert
	Escalated bool `json:"escalated,omitempty"`
	// From: ID brygadzisty, gdy wzywa z panelu (Station = jego nazwa); puste = wezwanie ze stołu
	From   string `json:"from,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// callMsg: wiadomość "call" dla terminala. Starsze aplikacje pomijają "reason" i pokazują samo
// "PODEJDŹ DO <station>", więc wezwanie od brygadzisty działa też na nich.
func callMsg(c *Call) map[string]any {
	m := map[string]any{"t": "call", "id": c.ID, "station": c.Station, "at": c.At.UnixMilli()}
	if c.Reason != "" {
		m["reason"] = c.Reason
	}
	if c.From != "" {
		m["from"] = "brygadzista"
	}
	return m
}

// alertInfo to alert wysłany brygadzistom (wezwanie bez odpowiedzi).
type alertInfo struct {
	ID       string `json:"id"`
	Station  string `json:"station"`
	WorkerID string `json:"workerId"`
	Worker   string `json:"worker"`
	At       int64  `json:"at"` // początek wezwania, unix ms
}

// Session to stan pracownika zalogowanego na terminalu.
type Session struct {
	WorkerID     string
	TerminalID   string
	Client       *Client // nil, gdy terminal nie ma połączenia
	LoginAt      time.Time
	DisconnectAt time.Time
	Call         *Call
	// BreakAt: początek przerwy (zero = pracownik nie ma przerwy). Zgłasza i kończy
	// tylko pracownik na terminalu.
	BreakAt time.Time
	// BreakAlerted: zapisano w dzienniku, że przerwa przekroczyła próg alertu
	BreakAlerted bool
	// ShiftEnd: minęła godzina końca zmiany ("HH:MM"), wylogowanie po zakończeniu wezwania
	ShiftEnd string
}

var (
	pinLimiter = NewLimiter(5, 10*time.Minute, 5*time.Minute)
	ipLimiter  = NewLimiter(20, 10*time.Minute, 5*time.Minute)
)

type Hub struct {
	mu       sync.Mutex
	store    *Store
	clients  map[*Client]bool
	sessions map[string]*Session // klucz: workerID
	calls    *CallLog
	alerts   map[string]alertInfo // aktywne alerty brygadzistów, klucz: ID wezwania
	// wezwania osoby przy stole z panelu brygadzisty, klucz: nazwa stołu
	tableCalls map[string]*TableCall
	// prośby ze stołów do brygadzistów (jedna na stół), klucz: nazwa stołu
	requests map[string]*Request
	labels   *Labels
	// shiftChecked: ostatnie sprawdzenie godzin końca zmiany (shift.go)
	shiftChecked time.Time
	// now: zegar pętli co 5 s (w testach podmieniany pod h.mu)
	now func() time.Time
}

func NewHub(store *Store, calls *CallLog) *Hub {
	h := &Hub{store: store, clients: map[*Client]bool{}, sessions: map[string]*Session{}, calls: calls, alerts: map[string]alertInfo{},
		tableCalls: map[string]*TableCall{}, requests: map[string]*Request{}, now: time.Now}
	h.labels = NewLabels(store, calls)
	go h.ticker()
	return h
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (h *Hub) ticker() {
	t := time.NewTicker(5 * time.Second)
	for range t.C {
		h.mu.Lock()
		changed := h.expireLocked(h.now())
		if changed {
			h.broadcastStateLocked()
		}
		h.mu.Unlock()
	}
}

func (h *Hub) expireLocked(now time.Time) bool {
	changed := h.expireMessagesLocked(now)
	if h.shiftLogoutLocked(now) {
		changed = true
	}
	for id, s := range h.sessions {
		if s.Client == nil && !s.DisconnectAt.IsZero() && now.Sub(s.DisconnectAt) > offlineGrace {
			h.endBreakLocked(id, s, " (auto_wylogowanie)")
			h.calls.Write("auto_wylogowanie", id, h.store.WorkerName(id), "", "brak połączenia")
			delete(h.sessions, id)
			changed = true
			continue
		}
		if lim := h.store.BreakAlertMin(); lim > 0 && !s.BreakAt.IsZero() && !s.BreakAlerted && now.Sub(s.BreakAt) > time.Duration(lim)*time.Minute {
			s.BreakAlerted = true
			h.calls.Write("przerwa_dluga", id, h.store.WorkerName(id), "", fmt.Sprintf("ponad %d min", lim))
		}
		if c := s.Call; c != nil {
			if c.AckAt.IsZero() {
				if now.Sub(c.At) > callExpire {
					h.calls.Write("wygasle", id, h.store.WorkerName(id), c.Station, "")
					h.sendTo(s.Client, map[string]any{"t": "call_cancel", "id": c.ID})
					s.Call = nil
					changed = true
				} else if now.Sub(c.At) > ackTimeout && !c.Escalated {
					c.Escalated = true // przejście w "brak odpowiedzi" + alert dla brygadzistów
					changed = true
				}
			} else if now.Sub(c.AckAt) > comingDuration {
				s.Call = nil
				changed = true
			}
		}
	}
	return changed
}

func (h *Hub) sendTo(c *Client, msg any) {
	if c == nil {
		return
	}
	c.Send(msg)
}

// ---- stan dla tabletów ----

type WorkerState struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Status  string `json:"status"` // dostepny | brak_polaczenia | wezwany | brak_odpowiedzi | idzie | przerwa
	Station string `json:"station,omitempty"`
	Since   int64  `json:"since,omitempty"` // unix ms
	Online  bool   `json:"online"`          // terminal ma połączenie
	Foreman bool   `json:"foreman,omitempty"`
	// Escalated: brygadziści dostali alert o tym wezwaniu
	Escalated bool `json:"escalated,omitempty"`
}

func (h *Hub) stateLocked() []WorkerState {
	now := time.Now()
	out := []WorkerState{}
	for id, s := range h.sessions {
		ws := WorkerState{ID: id, Name: h.store.WorkerName(id), Status: "dostepny", Online: s.Client != nil, Foreman: h.store.IsForeman(id)}
		if s.Client == nil {
			ws.Status = "brak_polaczenia"
			ws.Since = s.DisconnectAt.UnixMilli()
		}
		if !s.BreakAt.IsZero() {
			ws.Status = "przerwa"
			ws.Since = s.BreakAt.UnixMilli()
		}
		if c := s.Call; c != nil {
			ws.Station = c.Station
			if c.AckAt.IsZero() {
				ws.Status = "wezwany"
				if now.Sub(c.At) > ackTimeout {
					ws.Status = "brak_odpowiedzi"
				}
				ws.Escalated = c.Escalated
				ws.Since = c.At.UnixMilli()
			} else {
				ws.Status = "idzie"
				ws.Since = c.AckAt.UnixMilli()
			}
		}
		out = append(out, ws)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (h *Hub) broadcastStateLocked() {
	h.syncAlertsLocked()
	all := h.stateLocked()
	now := time.Now().UnixMilli()
	msg := map[string]any{"t": "state", "workers": all, "now": now}
	var old map[string]any // dla tabletów bez obsługi przerwy (lazy)
	for c := range h.clients {
		if c.Role != "tablet" {
			continue
		}
		if tabletKnowsBreak(c) {
			c.Send(msg)
			continue
		}
		if old == nil {
			old = map[string]any{"t": "state", "workers": withoutBreaks(all), "now": now}
		}
		c.Send(old)
	}
}

// tabletKnowsBreak: aplikacja tabletu od 1.4.0 pokazuje status "przerwa". Starsza
// pokazałaby nieznany status jako "Dostępny", więc nie dostaje osób na przerwie.
func tabletKnowsBreak(c *Client) bool { return versionAtLeast(c.Version, 1, 4) }

func withoutBreaks(list []WorkerState) []WorkerState {
	out := make([]WorkerState, 0, len(list))
	for _, w := range list {
		if w.Status != "przerwa" {
			out = append(out, w)
		}
	}
	return out
}

// versionAtLeast porównuje wersję aplikacji "X.Y[.Z]" z X.Y; pusta lub błędna = stara.
func versionAtLeast(v string, major, minor int) bool {
	var a, b int
	if n, _ := fmt.Sscanf(v, "%d.%d", &a, &b); n < 2 {
		return false
	}
	return a > major || (a == major && b >= minor)
}

// startBreakLocked / endBreakLocked: początek i koniec przerwy z zapisem w dzienniku.
func (h *Hub) startBreakLocked(id string, s *Session, at time.Time, info string) {
	s.BreakAt = at
	s.BreakAlerted = false
	h.calls.Write("przerwa_start", id, h.store.WorkerName(id), "", info)
}

func (h *Hub) endBreakLocked(id string, s *Session, info string) {
	if s.BreakAt.IsZero() {
		return
	}
	secs := time.Since(s.BreakAt).Seconds()
	h.calls.Write("przerwa_koniec", id, h.store.WorkerName(id), "", fmt.Sprintf("%.0f s%s", secs, info))
	s.BreakAt = time.Time{}
	s.BreakAlerted = false
}

func (h *Hub) sendBreakLocked(s *Session) {
	at := int64(0)
	if !s.BreakAt.IsZero() {
		at = s.BreakAt.UnixMilli()
	}
	h.sendTo(s.Client, map[string]any{"t": "break", "at": at})
}

// syncAlertsLocked porównuje wezwania z wysłanymi alertami: nowe eskalacje idą do
// zalogowanych brygadzistów, zakończone wezwania (potwierdzone, anulowane, wygasłe,
// wylogowanie) odwołują alert.
func (h *Hub) syncAlertsLocked() {
	want := map[string]alertInfo{}
	for id, s := range h.sessions {
		if c := s.Call; c != nil && c.AckAt.IsZero() && c.Escalated {
			want[c.ID] = alertInfo{ID: c.ID, Station: c.Station, WorkerID: id, Worker: h.store.WorkerName(id), At: c.At.UnixMilli()}
		}
	}
	for id := range h.alerts {
		if _, ok := want[id]; !ok {
			delete(h.alerts, id)
			for c := range h.clients {
				if c.Role == "terminal" {
					c.Send(map[string]any{"t": "alert_cancel", "id": id})
				}
			}
		}
	}
	for id, a := range want {
		if _, ok := h.alerts[id]; ok {
			continue
		}
		h.alerts[id] = a
		n := 0
		for fid, fs := range h.sessions {
			if fid == a.WorkerID || fs.Client == nil || !h.store.IsForeman(fid) {
				continue
			}
			fs.Client.Send(alertMsg(a))
			n++
		}
		info := fmt.Sprintf("powiadomiono brygadzistów: %d", n)
		if n == 0 {
			info = "brak zalogowanych brygadzistów"
		}
		h.calls.Write("eskalacja", a.WorkerID, a.Worker, a.Station, info)
	}
}

func alertMsg(a alertInfo) map[string]any {
	return map[string]any{"t": "alert", "id": a.ID, "station": a.Station, "worker": a.Worker, "at": a.At}
}

type breakAlert struct {
	Worker string `json:"worker"`
	At     int64  `json:"at"` // początek przerwy, unix ms
}

// BreakAlerts: przerwy dłuższe niż próg z panelu admina (pusta lista, gdy wyłączony).
// Tylko do paneli WWW – terminale brygadzistów nie dostają alarmu o przerwie.
func (h *Hub) BreakAlerts() []breakAlert {
	lim := h.store.BreakAlertMin()
	out := []breakAlert{}
	if lim <= 0 {
		return out
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, s := range h.sessions {
		if !s.BreakAt.IsZero() && time.Since(s.BreakAt) > time.Duration(lim)*time.Minute {
			out = append(out, breakAlert{Worker: h.store.WorkerName(id), At: s.BreakAt.UnixMilli()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At < out[j].At })
	return out
}

// Alerts zwraca aktywne alerty (wezwania bez odpowiedzi po ackTimeout).
func (h *Hub) Alerts() []alertInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]alertInfo, 0, len(h.alerts))
	for _, a := range h.alerts {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At < out[j].At })
	return out
}

func (h *Hub) State() []WorkerState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stateLocked()
}

// ---- obsługa klientów ----

func (h *Hub) Register(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clients[c] = true
	if c.Role == "tablet" {
		c.Send(map[string]any{"t": "station", "name": c.Station, "device": c.Device})
		list := h.stateLocked()
		if !tabletKnowsBreak(c) {
			list = withoutBreaks(list)
		}
		c.Send(map[string]any{"t": "state", "workers": list, "now": time.Now().UnixMilli()})
		h.sendStationMessagesLocked(c)
	} else {
		c.Send(map[string]any{"t": "workers", "list": h.store.PublicWorkers()})
	}
}

func (h *Hub) Unregister(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.clients, c)
	for _, s := range h.sessions {
		if s.Client == c {
			s.Client = nil
			s.DisconnectAt = time.Now()
		}
	}
	h.broadcastStateLocked()
}

// WorkersChanged wysyła terminalom nową listę pracowników i usuwa sesje usuniętych osób.
func (h *Hub) WorkersChanged() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, s := range h.sessions {
		if !h.store.Exists(id) {
			h.endBreakLocked(id, s, " (usunięty z listy)")
			h.sendTo(s.Client, map[string]any{"t": "logged_out", "reason": "Pracownik usunięty z listy"})
			delete(h.sessions, id)
		}
	}
	list := h.store.PublicWorkers()
	for c := range h.clients {
		if c.Role == "terminal" {
			c.Send(map[string]any{"t": "workers", "list": list})
		}
	}
	h.broadcastStateLocked()
}

type inMsg struct {
	T        string `json:"t"`
	Worker   string `json:"worker"`
	Pin      string `json:"pin"`
	ID       string `json:"id"`
	Battery  *int   `json:"battery"`
	Charging bool   `json:"charging"`
	On       bool   `json:"on"`      // "break": true = początek, false = koniec
	BreakAt  int64  `json:"breakAt"` // "login": przerwa trwająca przed ponownym połączeniem (unix ms)
	Reason   string `json:"reason"`  // "request": gotowy powód
	Text     string `json:"text"`    // "request": tekst wpisany na tablecie (zamiast powodu)
	Labels   int    `json:"labels"`  // "request" (1.5.1): potrzebna etykieta – ile sztuk
	Order    string `json:"order"`   // "request" (1.5.1): nr zamówienia Base
}

func (h *Hub) Handle(c *Client, raw []byte) {
	var m inMsg
	if err := json.Unmarshal(raw, &m); err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if m.T == "status" {
		// stan urządzenia (bateria) – obie role
		if m.Battery != nil && *m.Battery >= 0 && *m.Battery <= 100 {
			c.Battery = *m.Battery
			c.Charging = m.Charging
		}
		return
	}
	switch c.Role {
	case "terminal":
		h.handleTerminal(c, m)
	case "tablet":
		h.handleTablet(c, m)
	}
}

func (h *Hub) sessionOf(c *Client) (string, *Session) {
	for id, s := range h.sessions {
		if s.Client == c {
			return id, s
		}
	}
	return "", nil
}

func (h *Hub) handleTerminal(c *Client, m inMsg) {
	switch m.T {
	case "login":
		// limit prób: 5 błędnych PIN-ów na pracownika albo 20 z jednego adresu w 10 min = blokada 5 min
		wKey, ipKey := "w:"+m.Worker, "ip:"+hostOf(c.Remote)
		if d := max(pinLimiter.Blocked(wKey), ipLimiter.Blocked(ipKey)); d > 0 {
			c.Send(map[string]any{"t": "login_err", "reason": fmt.Sprintf("Za dużo błędnych prób. Spróbuj za %d min", int(d.Minutes())+1)})
			return
		}
		if !h.store.CheckPin(m.Worker, m.Pin) {
			pinLimiter.Fail(wKey)
			if ipLimiter.Fail(ipKey) {
				log.Printf("blokada logowania z adresu %s (za dużo błędnych PIN-ów)", hostOf(c.Remote))
			}
			c.Send(map[string]any{"t": "login_err", "reason": "Nieprawidłowy pracownik lub PIN"})
			return
		}
		pinLimiter.Success(wKey)
		// ten terminal mógł mieć zalogowaną inną osobę
		if oldID, old := h.sessionOf(c); old != nil && oldID != m.Worker {
			h.endBreakLocked(oldID, old, " (inne logowanie)")
			delete(h.sessions, oldID)
		}
		s := h.sessions[m.Worker]
		if s != nil && s.Client != nil && s.Client != c {
			// osoba zalogowana na innym terminalu: przenosimy na nowy
			s.Client.Send(map[string]any{"t": "logged_out", "reason": "Zalogowano na innym terminalu"})
		}
		if s == nil {
			s = &Session{WorkerID: m.Worker, LoginAt: time.Now()}
			h.sessions[m.Worker] = s
			h.calls.Write("logowanie", m.Worker, h.store.WorkerName(m.Worker), "", c.Device)
		}
		s.Client = c
		s.TerminalID = c.Device
		s.DisconnectAt = time.Time{}
		// terminal pamięta przerwę: po auto-wylogowaniu (brak połączenia > 10 min) ją wznawia
		if s.BreakAt.IsZero() && m.BreakAt > 0 && s.Call == nil {
			at := time.UnixMilli(m.BreakAt)
			if at.After(time.Now()) || time.Since(at) > 24*time.Hour {
				at = time.Now()
			}
			h.startBreakLocked(m.Worker, s, at, "wznowiona po połączeniu")
		}
		c.Send(map[string]any{"t": "login_ok", "worker": map[string]string{"id": m.Worker, "name": h.store.WorkerName(m.Worker)}})
		h.sendBreakLocked(s)
		if s.Call != nil && s.Call.AckAt.IsZero() {
			c.Send(callMsg(s.Call))
		}
		h.broadcastStateLocked()
		// brygadzista logujący się w trakcie: dostaje trwające alerty
		if h.store.IsForeman(m.Worker) {
			for _, a := range h.alerts {
				if a.WorkerID != m.Worker {
					c.Send(alertMsg(a))
				}
			}
			h.sendOpenRequestsLocked(m.Worker, s)
		}
	case "logout":
		if id, s := h.sessionOf(c); s != nil {
			h.endBreakLocked(id, s, " (wylogowanie)")
			h.calls.Write("wylogowanie", id, h.store.WorkerName(id), "", c.Device)
			delete(h.sessions, id)
			c.Send(map[string]any{"t": "logged_out", "reason": ""})
			h.broadcastStateLocked()
		}
	case "ack":
		if id, s := h.sessionOf(c); s != nil && s.Call != nil && s.Call.ID == m.ID && s.Call.AckAt.IsZero() {
			s.Call.AckAt = time.Now()
			secs := s.Call.AckAt.Sub(s.Call.At).Seconds()
			h.calls.Write("potwierdzenie", id, h.store.WorkerName(id), s.Call.Station, fmt.Sprintf("%.0f s", secs))
			h.broadcastStateLocked()
		}
	case "break":
		id, s := h.sessionOf(c)
		if s == nil {
			return
		}
		if m.On {
			if s.Call != nil && s.Call.AckAt.IsZero() {
				c.Send(map[string]any{"t": "break_err", "reason": "Najpierw odpowiedz na wezwanie z " + s.Call.Station})
				h.sendBreakLocked(s)
				return
			}
			if s.BreakAt.IsZero() {
				s.Call = nil // "idzie" po potwierdzeniu nie ma sensu w trakcie przerwy
				h.startBreakLocked(id, s, time.Now(), "")
				// brygadzista na przerwie: prośby ze stołów znikają z jego terminala
				for _, r := range h.requests {
					if r.TakenAt.IsZero() {
						c.Send(map[string]any{"t": "req_cancel", "id": r.ID})
					}
				}
			}
		} else {
			h.endBreakLocked(id, s, "")
			h.sendOpenRequestsLocked(id, s)
		}
		h.sendBreakLocked(s)
		h.broadcastStateLocked()
	case "req_take":
		if id, s := h.sessionOf(c); s != nil && h.store.IsForeman(id) {
			if err := h.takeRequestLocked(m.ID, id); err != nil {
				c.Send(map[string]any{"t": "req_err", "reason": err.Error()})
			}
		}
	case "alert_ack":
		// brygadzista przyjął alert do wiadomości (wezwanie nadal czeka na pracownika)
		if id, s := h.sessionOf(c); s != nil {
			if a, ok := h.alerts[m.ID]; ok {
				h.calls.Write("eskalacja_ok", id, h.store.WorkerName(id), a.Station, a.Worker)
			}
		}
	}
}

func (h *Hub) handleTablet(c *Client, m inMsg) {
	switch m.T {
	case "call":
		if c.Station == "" {
			c.Send(map[string]any{"t": "call_result", "ok": false, "worker": m.Worker, "reason": "Tablet nie ma przypisanego stołu (panel serwera)"})
			return
		}
		s := h.sessions[m.Worker]
		if s == nil {
			c.Send(map[string]any{"t": "call_result", "ok": false, "worker": m.Worker, "reason": "Pracownik nie jest zalogowany"})
			return
		}
		if !s.BreakAt.IsZero() {
			c.Send(map[string]any{"t": "call_result", "ok": false, "worker": m.Worker, "reason": h.store.WorkerName(m.Worker) + " ma przerwę od " + s.BreakAt.Format("15:04")})
			return
		}
		if s.Call != nil && s.Call.AckAt.IsZero() && s.Call.Station != c.Station {
			c.Send(map[string]any{"t": "call_result", "ok": false, "worker": m.Worker, "reason": "Już wezwany przez: " + s.Call.Station})
			return
		}
		// ponowne dotknięcie w ciągu 5 s (np. podwójne kliknięcie) nie tworzy nowego wezwania
		if s.Call != nil && s.Call.AckAt.IsZero() && s.Call.Station == c.Station && time.Since(s.Call.At) < 5*time.Second {
			c.Send(map[string]any{"t": "call_result", "ok": true, "worker": m.Worker, "warning": ""})
			return
		}
		s.Call = &Call{ID: newID(), Station: c.Station, At: time.Now()}
		h.calls.Write("wezwanie", m.Worker, h.store.WorkerName(m.Worker), c.Station, "")
		h.sendTo(s.Client, callMsg(s.Call))
		ok := s.Client != nil
		reason := ""
		if !ok {
			reason = "Terminal bez połączenia – wezwanie dotrze po połączeniu"
		}
		c.Send(map[string]any{"t": "call_result", "ok": true, "worker": m.Worker, "warning": reason})
		h.broadcastStateLocked()
	case "tack":
		h.tableAckLocked(c, m.ID)
	case "request":
		if err := h.newRequestLocked(c, m.Reason, m.Text, m.Labels, m.Order); err != nil {
			c.Send(map[string]any{"t": "req_state", "error": err.Error()})
		}
	case "request_cancel":
		h.cancelRequestLocked(c, m.ID)
	case "request_done": // 1.5.2: stół potwierdza „Załatwione”
		if c.Station != "" {
			h.requestDoneLocked(c.Station, m.ID, "", "stół")
		}
	case "cancel":
		s := h.sessions[m.Worker]
		if s != nil && s.Call != nil && s.Call.Station == c.Station {
			h.calls.Write("anulowanie", m.Worker, h.store.WorkerName(m.Worker), c.Station, "")
			h.sendTo(s.Client, map[string]any{"t": "call_cancel", "id": s.Call.ID})
			s.Call = nil
			h.broadcastStateLocked()
		}
	}
}

func init() { log.SetFlags(log.LstdFlags) }

// StationChanged ustawia nową nazwę stołu połączonym tabletom o danym ID.
func (h *Hub) StationChanged(device, name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		if c.Role == "tablet" && c.Device == device {
			c.Station = name
			c.Send(map[string]any{"t": "station", "name": name, "device": device})
		}
	}
}

type TabletInfo struct {
	Device  string `json:"device"`
	Station string `json:"station"`
	IP      string `json:"ip"`
	Online  bool   `json:"online"`
	Version string `json:"version,omitempty"`
}

// Tablets: wszystkie znane tablety (przypisane i połączone).
func (h *Hub) Tablets() []TabletInfo {
	assigned := h.store.Stations()
	h.mu.Lock()
	defer h.mu.Unlock()
	byDev := map[string]*TabletInfo{}
	for d, n := range assigned {
		byDev[d] = &TabletInfo{Device: d, Station: n}
	}
	for c := range h.clients {
		if c.Role != "tablet" {
			continue
		}
		t := byDev[c.Device]
		if t == nil {
			t = &TabletInfo{Device: c.Device}
			byDev[c.Device] = t
		}
		t.Online = true
		t.IP = c.Remote
		if host, _, err := net.SplitHostPort(c.Remote); err == nil {
			t.IP = host
		}
		t.Station = c.Station
		t.Version = c.Version
	}
	out := make([]TabletInfo, 0, len(byDev))
	for _, t := range byDev {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Station != out[j].Station {
			return naturalLess(out[i].Station, out[j].Station)
		}
		return out[i].Device < out[j].Device
	})
	return out
}

type TerminalInfo struct {
	Device   string `json:"device"`
	Worker   string `json:"worker"`
	Foreman  bool   `json:"foreman,omitempty"`
	IP       string `json:"ip"`
	Version  string `json:"version"`
	Battery  int    `json:"battery"` // -1 = nieznany
	Charging bool   `json:"charging"`
	Online   bool   `json:"online"`
	Since    int64  `json:"since"` // połączony od / rozłączony od, unix ms
}

// Terminals: połączone terminale oraz terminale zalogowanych osób bez połączenia.
func (h *Hub) Terminals() []TerminalInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []TerminalInfo{}
	for c := range h.clients {
		if c.Role != "terminal" {
			continue
		}
		t := TerminalInfo{Device: c.Device, IP: hostOf(c.Remote), Version: c.Version, Battery: c.Battery, Charging: c.Charging, Online: true, Since: c.Since.UnixMilli()}
		if id, s := h.sessionOf(c); s != nil {
			t.Worker = h.store.WorkerName(id)
			t.Foreman = h.store.IsForeman(id)
		}
		out = append(out, t)
	}
	for id, s := range h.sessions {
		if s.Client == nil {
			out = append(out, TerminalInfo{Device: s.TerminalID, Worker: h.store.WorkerName(id), Foreman: h.store.IsForeman(id), Battery: -1, Since: s.DisconnectAt.UnixMilli()})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Worker == "") != (out[j].Worker == "") {
			return out[i].Worker != ""
		}
		if out[i].Worker != out[j].Worker {
			return out[i].Worker < out[j].Worker
		}
		return out[i].Device < out[j].Device
	})
	return out
}

// naturalLess sortuje KONTR_2 przed KONTR_10; puste nazwy na końcu.
func naturalLess(a, b string) bool {
	if a == "" || b == "" {
		return b == "" && a != ""
	}
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		ca, cb := a[i], b[j]
		if ca >= '0' && ca <= '9' && cb >= '0' && cb <= '9' {
			si := i
			for i < len(a) && a[i] >= '0' && a[i] <= '9' {
				i++
			}
			sj := j
			for j < len(b) && b[j] >= '0' && b[j] <= '9' {
				j++
			}
			na, nb := strings.TrimLeft(a[si:i], "0"), strings.TrimLeft(b[sj:j], "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			continue
		}
		if ca != cb {
			return ca < cb
		}
		i++
		j++
	}
	return len(a)-i < len(b)-j
}
