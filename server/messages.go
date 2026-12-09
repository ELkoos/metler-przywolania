package main

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
)

// Wiadomości (1.5.0):
//  - brygadzista wzywa z panelu pracownika z terminalem albo osobę przy stole (gotowy powód),
//  - stół wysyła prośbę do wszystkich dostępnych brygadzistów; obsługuje ten, kto pierwszy przyjmie.

// requestExpire: nieprzyjęta prośba znika po tym czasie.
var requestExpire = 30 * time.Minute

// TableCall: wezwanie osoby przy stole do brygadzisty.
type TableCall struct {
	ID       string    `json:"id"`
	Station  string    `json:"station"`
	From     string    `json:"-"` // ID brygadzisty
	FromName string    `json:"from"`
	Reason   string    `json:"reason"`
	At       time.Time `json:"at"`
	AckAt    time.Time `json:"ackAt,omitzero"`
}

// Request: prośba ze stołu do brygadzistów.
type Request struct {
	ID      string    `json:"id"`
	Station string    `json:"station"`
	Reason  string    `json:"reason"`
	Typed   bool      `json:"typed,omitempty"`  // tekst wpisany na tablecie
	Labels  int       `json:"labels,omitempty"` // "Potrzebna etykieta": ile sztuk
	Order   string    `json:"order,omitempty"`  // "Potrzebna etykieta": nr zamówienia Base
	At      time.Time `json:"at"`
	TakenBy string    `json:"takenBy,omitempty"` // nazwa brygadzisty
	TakenAt time.Time `json:"takenAt,omitzero"`
}

const maxLabels = 20 // górna granica „[ilość]” (tablet pokazuje 1–10)

// validOrder: nr zamówienia Base – same cyfry, 1–12 znaków.
func validOrder(s string) bool {
	if len(s) == 0 || len(s) > 12 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// tabletKnowsMessages: aplikacja tabletu/terminala od 1.5.0 obsługuje wezwania stołu i prośby.
func knowsMessages(c *Client) bool { return versionAtLeast(c.Version, 1, 5) }

func tableCallMsg(t *TableCall) map[string]any {
	return map[string]any{"t": "tcall", "id": t.ID, "from": t.FromName, "reason": t.Reason, "at": t.At.UnixMilli()}
}

func reqMsg(r *Request) map[string]any {
	return map[string]any{"t": "req", "id": r.ID, "station": r.Station, "reason": r.Reason, "at": r.At.UnixMilli()}
}

// reqStateMsg: stan prośby dla tabletu stołu (pusty id = brak prośby).
func reqStateMsg(r *Request) map[string]any {
	if r == nil {
		return map[string]any{"t": "req_state", "id": ""}
	}
	m := map[string]any{"t": "req_state", "id": r.ID, "reason": r.Reason, "at": r.At.UnixMilli()}
	if r.TakenBy != "" {
		m["takenBy"] = r.TakenBy
		m["takenAt"] = r.TakenAt.UnixMilli()
	}
	return m
}

func (h *Hub) tabletsOf(station string) []*Client {
	out := []*Client{}
	for c := range h.clients {
		if c.Role == "tablet" && c.Station == station && station != "" {
			out = append(out, c)
		}
	}
	return out
}

func (h *Hub) toStation(station string, msg any) {
	for _, c := range h.tabletsOf(station) {
		if knowsMessages(c) {
			c.Send(msg)
		}
	}
}

// availableForeman: zalogowany brygadzista z połączeniem, nie na przerwie, z aplikacją 1.5+.
func (h *Hub) availableForeman(id string, s *Session) bool {
	return s.Client != nil && s.BreakAt.IsZero() && h.store.IsForeman(id) && knowsMessages(s.Client)
}

func (h *Hub) toForemen(msg any) int {
	n := 0
	for id, s := range h.sessions {
		if h.availableForeman(id, s) {
			s.Client.Send(msg)
			n++
		}
	}
	return n
}

// sendStationMessagesLocked: tablet po połączeniu dostaje trwające wezwanie i stan prośby swojego stołu.
func (h *Hub) sendStationMessagesLocked(c *Client) {
	if !knowsMessages(c) {
		return
	}
	c.Send(h.reasonsMsg())
	if c.Station == "" {
		return
	}
	if t := h.tableCalls[c.Station]; t != nil && t.AckAt.IsZero() {
		c.Send(tableCallMsg(t))
	}
	c.Send(reqStateMsg(h.requests[c.Station]))
}

// sendOpenRequestsLocked: brygadzista (logowanie, koniec przerwy) dostaje nieprzyjęte prośby.
func (h *Hub) sendOpenRequestsLocked(id string, s *Session) {
	if !h.availableForeman(id, s) {
		return
	}
	for _, r := range h.requests {
		if r.TakenAt.IsZero() {
			s.Client.Send(reqMsg(r))
		}
	}
}

// ---- wezwania z panelu brygadzisty ----

// ForemanCallWorker: brygadzista wzywa pracownika z terminalem do siebie.
// warn: wezwanie wysłane, ale z uwagą (np. terminal bez połączenia).
func (h *Hub) ForemanCallWorker(foremanID, workerID, reason string) (warn string, err error) {
	call, _ := h.store.Reasons()
	if !hasReason(call, reason) {
		return "", errors.New("Wybierz powód z listy")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if workerID == foremanID {
		return "", errors.New("Nie możesz wezwać samego siebie")
	}
	s := h.sessions[workerID]
	if s == nil {
		return "", errors.New("Pracownik nie jest zalogowany")
	}
	name := h.store.WorkerName(workerID)
	if !s.BreakAt.IsZero() {
		return "", errors.New(name + " ma przerwę od " + s.BreakAt.Format("15:04"))
	}
	from := h.store.WorkerName(foremanID)
	if s.Call != nil && s.Call.AckAt.IsZero() && s.Call.From != foremanID {
		return "", errors.New("Już wezwany przez: " + s.Call.Station)
	}
	s.Call = &Call{ID: newID(), Station: from, At: time.Now(), From: foremanID, Reason: reason}
	h.calls.Write("wezwanie", workerID, name, from, reason)
	h.sendTo(s.Client, callMsg(s.Call))
	h.broadcastStateLocked()
	if s.Client == nil {
		return "Terminal bez połączenia – wezwanie dotrze po połączeniu", nil
	}
	return "", nil
}

// ForemanCancelWorker: brygadzista odwołuje swoje wezwanie pracownika.
func (h *Hub) ForemanCancelWorker(foremanID, workerID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[workerID]
	if s == nil || s.Call == nil || s.Call.From != foremanID {
		return
	}
	h.calls.Write("anulowanie", workerID, h.store.WorkerName(workerID), s.Call.Station, "")
	h.sendTo(s.Client, map[string]any{"t": "call_cancel", "id": s.Call.ID})
	s.Call = nil
	h.broadcastStateLocked()
}

// ForemanCallTable: brygadzista wzywa osobę przy stole (alarm na tablecie stołu).
func (h *Hub) ForemanCallTable(foremanID, station, reason string) error {
	call, _ := h.store.Reasons()
	if !hasReason(call, reason) {
		return errors.New("Wybierz powód z listy")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	tabs := h.tabletsOf(station)
	if len(tabs) == 0 {
		return errors.New("Tablet stołu " + station + " nie jest połączony")
	}
	ok := false
	for _, c := range tabs {
		ok = ok || knowsMessages(c)
	}
	if !ok {
		return errors.New("Tablet stołu " + station + " ma starą wersję aplikacji (potrzebna 1.5.0)")
	}
	from := h.store.WorkerName(foremanID)
	if t := h.tableCalls[station]; t != nil && t.AckAt.IsZero() && t.From != foremanID {
		return errors.New(station + " jest już wzywany przez: " + t.FromName)
	}
	t := &TableCall{ID: newID(), Station: station, From: foremanID, FromName: from, Reason: reason, At: time.Now()}
	h.tableCalls[station] = t
	h.calls.Write("wezwanie_stolu", foremanID, from, station, reason)
	h.toStation(station, tableCallMsg(t))
	return nil
}

// ForemanCancelTable: brygadzista odwołuje swoje wezwanie stołu.
func (h *Hub) ForemanCancelTable(foremanID, station string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.tableCalls[station]
	if t == nil || t.From != foremanID {
		return
	}
	h.calls.Write("anulowanie_stolu", foremanID, t.FromName, station, "")
	h.toStation(station, map[string]any{"t": "tcall_cancel", "id": t.ID})
	delete(h.tableCalls, station)
}

func (h *Hub) tableAckLocked(c *Client, id string) {
	t := h.tableCalls[c.Station]
	if t == nil || t.ID != id || !t.AckAt.IsZero() {
		return
	}
	t.AckAt = time.Now()
	h.calls.Write("potwierdzenie_stolu", t.From, t.FromName, t.Station, fmt.Sprintf("%.0f s", t.AckAt.Sub(t.At).Seconds()))
	h.toStation(t.Station, map[string]any{"t": "tcall_cancel", "id": t.ID}) // drugi tablet przy tym samym stole
}

// ---- prośby ze stołu ----

func (h *Hub) newRequestLocked(c *Client, reason, text string, labels int, order string) error {
	if c.Station == "" {
		return errors.New("Tablet nie ma przypisanego stołu (panel serwera)")
	}
	typed, findOrder := false, false
	order = strings.TrimSpace(order)
	if t := strings.Join(strings.Fields(text), " "); t != "" && reason == "" {
		if len([]rune(t)) > maxFreeText {
			return fmt.Errorf("Tekst za długi (max %d znaków)", maxFreeText)
		}
		reason, typed, labels, order = t, true, 0, ""
	} else {
		var rt *ReqType
		for _, x := range h.store.ReqTypes() {
			if x.Name == reason {
				rt = &x
				break
			}
		}
		if rt == nil {
			return errors.New("Nieznany powód prośby")
		}
		if !rt.Count {
			labels = 0
		} else if labels < 1 || labels > maxLabels {
			return fmt.Errorf("Wybierz ilość (od 1 do %d)", maxLabels)
		}
		if !rt.Order {
			order = ""
		} else if order != "" && !validOrder(order) {
			return errors.New("Numer zamówienia Base: same cyfry")
		} else if order == "" && h.labels != nil && h.store.BaseToken() != "" {
			findOrder = true // numer dopisze się sam, gdy serwer znajdzie zamówienie stołu w Base
		}
		if labels > 0 {
			reason += fmt.Sprintf(": %d szt.", labels)
		}
		if order != "" {
			reason += ", zam. " + order
		}
	}
	// nowa prośba zastępuje poprzednią z tego stołu
	if old := h.requests[c.Station]; old != nil && old.TakenAt.IsZero() {
		h.toForemen(map[string]any{"t": "req_cancel", "id": old.ID})
		h.calls.Write("prosba_anulowana", "", "", old.Station, "zastąpiona nową")
	}
	r := &Request{ID: newID(), Station: c.Station, Reason: reason, Typed: typed, Labels: labels, Order: order, At: time.Now()}
	h.requests[c.Station] = r
	n := h.toForemen(reqMsg(r))
	info := reason
	if typed {
		info = "tekst: " + reason
	}
	h.calls.Write("prosba", "", "", r.Station, fmt.Sprintf("%s (brygadziści: %d)", info, n))
	if findOrder {
		go h.fillOrder(r.ID, r.Station)
	}
	h.toStation(r.Station, reqStateMsg(r))
	return nil
}

func (h *Hub) cancelRequestLocked(c *Client, id string) {
	r := h.requests[c.Station]
	if r == nil || r.ID != id || !r.TakenAt.IsZero() {
		return
	}
	delete(h.requests, c.Station)
	h.toForemen(map[string]any{"t": "req_cancel", "id": r.ID})
	h.calls.Write("prosba_anulowana", "", "", r.Station, "")
	h.toStation(r.Station, reqStateMsg(nil))
}

// takeRequestLocked: brygadzista przyjmuje prośbę (terminal albo panel). Pierwszy wygrywa.
func (h *Hub) takeRequestLocked(id, foremanID string) error {
	var r *Request
	for _, x := range h.requests {
		if x.ID == id {
			r = x
		}
	}
	if r == nil {
		return errors.New("Prośba już nieaktualna")
	}
	if !r.TakenAt.IsZero() {
		return errors.New("Prośbę z " + r.Station + " już przyjął: " + r.TakenBy)
	}
	r.TakenBy, r.TakenAt = h.store.WorkerName(foremanID), time.Now()
	h.calls.Write("prosba_przyjeta", foremanID, r.TakenBy, r.Station, fmt.Sprintf("%.0f s", r.TakenAt.Sub(r.At).Seconds()))
	h.toForemen(map[string]any{"t": "req_cancel", "id": r.ID})
	h.toStation(r.Station, reqStateMsg(r))
	return nil
}

// TakeRequest: przyjęcie prośby z panelu brygadzisty.
func (h *Hub) TakeRequest(id, foremanID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.takeRequestLocked(id, foremanID)
}

// fillOrder: dopisuje do prośby ostatnie spakowane zamówienie stołu z Base (w tle; trwa kilka s).
// Panel i tablet widzą numer od razu; terminale brygadzistów pokazują prośbę bez numeru.
func (h *Hub) fillOrder(id, station string) {
	order, err := h.labels.Orders.Lookup(station, time.Now())
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.requests[station]
	if r == nil || r.ID != id || r.Order != "" {
		return
	}
	switch {
	case err != nil:
		log.Printf("prośba %s: szukanie zamówienia w Base: %v", station, err)
		return
	case order == "":
		r.Reason += ", zamówienie nieznalezione"
	default:
		r.Order = order
		r.Reason += ", zam. " + order
		h.calls.Write("prosba_zamowienie", "", "", station, order)
	}
	h.toStation(station, reqStateMsg(r))
}

// RequestDone: prośba stołu załatwiona (np. brygadzista wydrukował etykietę na ten stół) –
// znika z tabletu i z list brygadzistów od razu, bez czekania 3 min.
func (h *Hub) RequestDone(station, foremanID, how string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.requestDoneLocked(station, "", foremanID, how)
}

// RequestDoneID: „Załatwione” z panelu brygadzisty dla dowolnej prośby.
func (h *Hub) RequestDoneID(id, foremanID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for st, r := range h.requests {
		if r.ID == id {
			h.requestDoneLocked(st, id, foremanID, "panel")
			return nil
		}
	}
	return errors.New("Prośba już zamknięta")
}

// requestDoneLocked: id = "" – dowolna prośba stołu; foremanID = "" – zamknięcie ze stołu.
func (h *Hub) requestDoneLocked(station, id, foremanID, how string) bool {
	r := h.requests[station]
	if r == nil || (id != "" && r.ID != id) {
		return false
	}
	delete(h.requests, station)
	if r.TakenAt.IsZero() {
		h.toForemen(map[string]any{"t": "req_cancel", "id": r.ID})
	}
	name := ""
	if foremanID != "" {
		name = h.store.WorkerName(foremanID)
	}
	h.calls.Write("prosba_zalatwiona", foremanID, name, station, how)
	h.toStation(station, reqStateMsg(nil))
	return true
}

// expireMessagesLocked: wygasanie wezwań stołów i próśb (wywoływane co 5 s).
func (h *Hub) expireMessagesLocked(now time.Time) bool {
	for st, t := range h.tableCalls {
		if t.AckAt.IsZero() && now.Sub(t.At) > callExpire {
			h.calls.Write("wygasle_stolu", t.From, t.FromName, st, "")
			h.toStation(st, map[string]any{"t": "tcall_cancel", "id": t.ID})
			delete(h.tableCalls, st)
		} else if !t.AckAt.IsZero() && now.Sub(t.AckAt) > comingDuration {
			delete(h.tableCalls, st)
		}
	}
	for st, r := range h.requests {
		if r.TakenAt.IsZero() && now.Sub(r.At) > requestExpire {
			h.calls.Write("prosba_wygasla", "", "", st, r.Reason)
			h.toForemen(map[string]any{"t": "req_cancel", "id": r.ID})
			h.toStation(st, reqStateMsg(nil))
			delete(h.requests, st)
		} else if !r.TakenAt.IsZero() && now.Sub(r.TakenAt) > comingDuration {
			h.toStation(st, reqStateMsg(nil))
			delete(h.requests, st)
		}
	}
	return false // stan pracowników bez zmian
}

// Messages: wezwania stołów i prośby do paneli WWW.
func (h *Hub) Messages() (tcalls []TableCall, reqs []Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	tcalls, reqs = []TableCall{}, []Request{}
	for _, t := range h.tableCalls {
		tcalls = append(tcalls, *t)
	}
	for _, r := range h.requests {
		reqs = append(reqs, *r)
	}
	sort.Slice(tcalls, func(i, j int) bool { return tcalls[i].At.Before(tcalls[j].At) })
	sort.Slice(reqs, func(i, j int) bool { return reqs[i].At.Before(reqs[j].At) })
	return
}

func (h *Hub) reasonsMsg() map[string]any {
	// "req": same nazwy bez pól (tablety 1.5.0), "types": nazwy z polami (tablety ≥1.5.1)
	types := h.store.ReqTypes()
	plain := []string{}
	for _, t := range types {
		if !t.Count && !t.Order {
			plain = append(plain, t.Name)
		}
	}
	return map[string]any{"t": "reasons", "req": plain, "types": types}
}

// ReasonsChanged: nowa lista próśb trafia od razu na tablety.
func (h *Hub) ReasonsChanged() {
	h.mu.Lock()
	defer h.mu.Unlock()
	msg := h.reasonsMsg()
	for c := range h.clients {
		if c.Role == "tablet" && knowsMessages(c) {
			c.Send(msg)
		}
	}
}
