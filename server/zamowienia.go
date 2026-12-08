package main

import (
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Bieżące zamówienie stołu (1.5.1): WMS po spakowaniu wpisuje do „Pole dodatkowe 2” w Base
// tekst „PI 1194860/MAG/2026|Kontr_G”, a zaraz potem zmienia status zamówienia.
// Serwer czyta dziennik Base (getJournalList, zmiany statusu), dla nowych zdarzeń pobiera
// zamówienie (getOrders) i zapamiętuje ostatnie zamówienie każdego stołu. Tylko odczyt.

const (
	journalEvery  = 15 * time.Second
	journalFirst  = 2 * time.Hour // przy starcie: zdarzenia z ostatnich 2 h
	orderFresh    = 4 * time.Hour // starsze zamówienie nie jest już „bieżące”
	maxOrdersPoll = 60            // limit pobrań zamówień na jeden obieg
	logStatusType = 18            // getJournalList: zmiana statusu zamówienia
)

type tableOrder struct {
	Order string    `json:"order"`
	At    time.Time `json:"at"`
}

type TableOrders struct {
	l       *Labels
	mu      sync.Mutex
	last    map[string]tableOrder // stół → ostatnie spakowane zamówienie
	logID   int64
	state   string // do panelu admina: stan odczytu dziennika
	stateAt time.Time
}

func NewTableOrders(l *Labels) *TableOrders {
	return &TableOrders{l: l, last: map[string]tableOrder{}}
}

// Start: pętla w tle; bez tokenu Base nic nie robi. NIE uruchamiana w 1.5.1 – czeka na decyzję
// (dziennik API Base na koncie wyłączony; 30.11 zakaz ponawiania getJournalList).
func (t *TableOrders) Start() {
	go func() {
		for {
			if t.l.store.BaseToken() != "" {
				t.Poll(time.Now())
			}
			time.Sleep(journalEvery)
		}
	}()
}

// Current: bieżące zamówienie stołu ("" = brak albo starsze niż orderFresh).
func (t *TableOrders) Current(station string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	o, ok := t.last[NormalizeStation(station)]
	if !ok || time.Since(o.At) > orderFresh {
		return ""
	}
	return o.Order
}

func (t *TableOrders) Snapshot() (map[string]tableOrder, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]tableOrder, len(t.last))
	for k, v := range t.last {
		out[k] = v
	}
	st := t.state
	if !t.stateAt.IsZero() {
		st += " (" + t.stateAt.Format("15:04:05") + ")"
	}
	return out, st
}

func (t *TableOrders) setState(s string) {
	t.mu.Lock()
	if s != t.state {
		log.Printf("dziennik Base: %s", s)
	}
	t.state, t.stateAt = s, time.Now()
	t.mu.Unlock()
}

// StationFromField: „PI 1194860/MAG/2026|Kontr_G” → „KONTR_G”. Po „|” może być kilka części
// (np. „…|Kontr_X|GAB_A”) albo żadnej; liczy się pierwsza zaczynająca się od „Kontr”.
func StationFromField(v string) string {
	parts := strings.Split(v, "|")
	for _, p := range parts[1:] {
		if s := NormalizeStation(p); strings.HasPrefix(s, "KONTR") {
			return s
		}
	}
	return ""
}

// Poll: jeden obieg dziennika.
func (t *TableOrders) Poll(now time.Time) {
	t.mu.Lock()
	from := t.logID
	t.mu.Unlock()
	params := map[string]any{"logs_types": []int{logStatusType}}
	if from > 0 {
		params["last_log_id"] = from
	}
	var r struct {
		Logs []struct {
			ID      flexInt `json:"id"`
			LogID   flexInt `json:"log_id"`
			OrderID flexInt `json:"order_id"`
			Date    flexInt `json:"date"`
		} `json:"logs"`
	}
	if err := t.l.base("getJournalList", params, &r); err != nil {
		t.setState("błąd: " + err.Error())
		return
	}
	maxID := from
	orders := map[int64]time.Time{}
	var order []int64
	for _, e := range r.Logs {
		id := int64(e.LogID)
		if id == 0 {
			id = int64(e.ID)
		}
		if id > maxID {
			maxID = id
		}
		if from > 0 && id <= from {
			continue
		}
		at := time.Unix(int64(e.Date), 0)
		if from == 0 && now.Sub(at) > journalFirst {
			continue
		}
		oid := int64(e.OrderID)
		if oid == 0 {
			continue
		}
		if _, seen := orders[oid]; !seen {
			order = append(order, oid)
		}
		if at.After(orders[oid]) {
			orders[oid] = at
		}
	}
	if len(order) > maxOrdersPoll { // zaległość: najnowsze zdarzenia są na końcu
		order = order[len(order)-maxOrdersPoll:]
	}
	found := 0
	for _, oid := range order {
		var o struct {
			Orders []struct {
				ExtraField2 string `json:"extra_field_2"`
			} `json:"orders"`
		}
		if err := t.l.base("getOrders", map[string]any{"order_id": oid, "get_unconfirmed_orders": true}, &o); err != nil {
			t.setState("błąd getOrders: " + err.Error())
			return // logID bez zmian: następny obieg powtórzy
		}
		if len(o.Orders) == 0 {
			continue
		}
		st := StationFromField(o.Orders[0].ExtraField2)
		if st == "" {
			continue
		}
		at := orders[oid]
		t.mu.Lock()
		if cur, ok := t.last[st]; !ok || !at.Before(cur.At) {
			t.last[st] = tableOrder{Order: strconv.FormatInt(oid, 10), At: at}
			found++
		}
		t.mu.Unlock()
	}
	t.mu.Lock()
	t.logID = maxID
	t.mu.Unlock()
	if len(r.Logs) == 0 && from == 0 {
		t.setState("dziennik pusty – sprawdź, czy dziennik API (getJournalList) jest włączony w Base")
		return
	}
	t.setState("działa, zdarzeń " + strconv.Itoa(len(r.Logs)) + ", zamówień stołów " + strconv.Itoa(found))
}
