package main

import (
	"strconv"
	"strings"
	"sync"
	"time"
)

// Bieżące zamówienie stołu (1.5.2): WMS po spakowaniu wpisuje do „Pole dodatkowe 2” w Base
// tekst „PI 1194860/MAG/2026|Kontr_G[|GAB_A]” i ustawia status WMS END. Dziennik API Base
// (getJournalList) na koncie jest wyłączony, więc serwer szuka NA ŻĄDANIE (prośba stołu
// z polem [zamówienie] bez wpisanego numeru): czyta zamówienia w statusie WMS END
// potwierdzone w ostatnich 4 dniach (pomiar 08.12: 99% pakowanych zamówień) i bierze
// zamówienie stołu z najpóźniejszym wejściem w status. Tylko odczyt.

const (
	packedStatusID = 341659          // status Base „WMS END” (zamówienie spakowane)
	packedLookback = 4 * 24 * time.Hour
	packedFresh    = 2 * time.Hour   // starsze spakowanie nie jest „bieżącym zamówieniem”
	packedCacheTTL = 60 * time.Second
	packedWorkers  = 4               // równoległe okna dat (po 1 dniu)
	packedMaxPages = 40              // bezpiecznik na okno
)

type tableOrder struct {
	Order string    `json:"order"`
	At    time.Time `json:"at"`
}

type TableOrders struct {
	l      *Labels
	mu     sync.Mutex // jedno wyszukiwanie naraz
	last   map[string]tableOrder
	readAt time.Time
	calls  int // ostatnie wyszukiwanie: liczba zapytań do Base
}

func NewTableOrders(l *Labels) *TableOrders {
	return &TableOrders{l: l, last: map[string]tableOrder{}}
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

// Lookup: ostatnie spakowane zamówienie stołu ("" = nie znaleziono w ciągu packedFresh).
func (t *TableOrders) Lookup(station string, now time.Time) (string, error) {
	station = NormalizeStation(station)
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.Sub(t.readAt) > packedCacheTTL {
		m, n, err := t.scan(now)
		if err != nil {
			return "", err
		}
		t.last, t.readAt, t.calls = m, now, n
	}
	o, ok := t.last[station]
	if !ok || now.Sub(o.At) > packedFresh {
		return "", nil
	}
	return o.Order, nil
}

// scan: zamówienia w WMS END, potwierdzone w oknie packedLookback, w packedWorkers oknach równolegle.
func (t *TableOrders) scan(now time.Time) (map[string]tableOrder, int, error) {
	type res struct {
		m     map[string]tableOrder
		calls int
		err   error
	}
	day := packedLookback / packedWorkers
	start := now.Add(-packedLookback).Unix()
	out := make(chan res, packedWorkers)
	for w := 0; w < packedWorkers; w++ {
		from, to := start+int64(w)*int64(day.Seconds()), start+int64(w+1)*int64(day.Seconds())
		if w == packedWorkers-1 {
			to = now.Unix() + 1
		}
		go func(from, to int64) {
			r := res{m: map[string]tableOrder{}}
			for page := 0; page < packedMaxPages; page++ {
				var o struct {
					Orders []struct {
						OrderID       flexInt `json:"order_id"`
						DateConfirmed flexInt `json:"date_confirmed"`
						DateInStatus  flexInt `json:"date_in_status"`
						ExtraField2   string  `json:"extra_field_2"`
					} `json:"orders"`
				}
				r.calls++
				if err := t.l.base("getOrders", map[string]any{"status_id": packedStatusID, "date_confirmed_from": from}, &o); err != nil {
					r.err = err
					break
				}
				last := from
				done := len(o.Orders) < 100
				for _, x := range o.Orders {
					dc := int64(x.DateConfirmed)
					if dc > last {
						last = dc
					}
					if dc >= to {
						done = true
						continue
					}
					st := StationFromField(x.ExtraField2)
					if st == "" {
						continue
					}
					at := time.Unix(int64(x.DateInStatus), 0)
					if cur, ok := r.m[st]; !ok || at.After(cur.At) {
						r.m[st] = tableOrder{Order: strconv.FormatInt(int64(x.OrderID), 10), At: at}
					}
				}
				if done || last >= to {
					break
				}
				from = last + 1
			}
			out <- r
		}(from, to)
	}
	all := map[string]tableOrder{}
	calls := 0
	var firstErr error
	for w := 0; w < packedWorkers; w++ {
		r := <-out
		calls += r.calls
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
		for st, o := range r.m {
			if cur, ok := all[st]; !ok || o.At.After(cur.At) {
				all[st] = o
			}
		}
	}
	if firstErr != nil {
		return nil, calls, firstErr
	}
	return all, calls, nil
}
