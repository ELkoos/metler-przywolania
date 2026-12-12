package main

import (
	"errors"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Koniec zmiany: o podanych godzinach serwer wylogowuje wszystkie terminale.
// Osobne godziny od poniedziałku do piątku i w weekend (sobota, niedziela).
// Pracownik z wezwaniem w toku (niepotwierdzonym albo "idzie") jest wylogowany
// dopiero, gdy wezwanie się skończy. Ustawienie w /admin, zapis w config.json.

const maxShiftEnds = 6

var shiftRe = regexp.MustCompile(`^([01]?\d|2[0-3]):([0-5]\d)$`)

// ParseShiftEnds: godziny "HH:MM" oddzielone przecinkiem, spacją albo nową linią.
// Puste = wyłączone. Zwraca posortowaną listę bez powtórzeń.
func ParseShiftEnds(text string) ([]string, error) {
	seen := map[string]bool{}
	out := []string{}
	for _, f := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\r' || r == '\t' }) {
		m := shiftRe.FindStringSubmatch(f)
		if m == nil {
			return nil, errors.New("Zła godzina końca zmiany: " + f + " (wpisz np. 15:00, 23:00)")
		}
		h, _ := strconv.Atoi(m[1])
		v := strconv.Itoa(100 + h)[1:] + ":" + m[2]
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	if len(out) > maxShiftEnds {
		return nil, errors.New("Najwyżej " + strconv.Itoa(maxShiftEnds) + " godzin końca zmiany")
	}
	sort.Strings(out)
	return out, nil
}

// ShiftEnds zwraca godziny końca zmiany ("HH:MM"): pn–pt i weekend. Pusta lista = wyłączone.
func (s *Store) ShiftEnds() (week, weekend []string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string(nil), s.Config.ShiftEnds...), append([]string(nil), s.Config.ShiftEndsWeekend...)
}

// SetShiftEnds zapisuje godziny końca zmiany (listy z ParseShiftEnds): pn–pt i weekend.
func (s *Store) SetShiftEnds(week, weekend []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.Config
	cfg.ShiftEnds = week
	cfg.ShiftEndsWeekend = weekend
	if err := writeJSON(filepath.Join(s.dir, "config.json"), cfg); err != nil {
		return err
	}
	s.Config = cfg
	return nil
}

// shiftCrossed: która godzina końca zmiany wypadła w przedziale (from, to].
// Sprawdza dzień "to" i dzień wcześniej (przejście przez północ); dla każdego dnia
// bierze listę pn–pt albo weekendową. Pusty wynik = żadna.
func shiftCrossed(week, weekend []string, from, to time.Time) string {
	if !from.Before(to) {
		return ""
	}
	for _, d := range []int{0, -1} {
		day := to.AddDate(0, 0, d)
		ends := week
		if wd := day.Weekday(); wd == time.Saturday || wd == time.Sunday {
			ends = weekend
		}
		y, mo, dd := day.Date()
		for _, e := range ends {
			h, _ := strconv.Atoi(e[:2])
			m, _ := strconv.Atoi(e[3:])
			at := time.Date(y, mo, dd, h, m, 0, 0, to.Location())
			if at.After(from) && !at.After(to) {
				return e
			}
		}
	}
	return ""
}

// shiftLogoutLocked: wywoływane z pętli co 5 s. Po minięciu godziny końca zmiany
// oznacza wszystkie sesje do wylogowania i wylogowuje te bez wezwania w toku.
func (h *Hub) shiftLogoutLocked(now time.Time) bool {
	last := h.shiftChecked
	h.shiftChecked = now
	if last.IsZero() {
		return false // pierwszy przebieg po starcie: bez wylogowania wstecz
	}
	week, weekend := h.store.ShiftEnds()
	if end := shiftCrossed(week, weekend, last, now); end != "" {
		for _, s := range h.sessions {
			s.ShiftEnd = end
		}
	}
	changed := false
	for id, s := range h.sessions {
		if s.ShiftEnd == "" || s.Call != nil {
			continue
		}
		h.endBreakLocked(id, s, " (koniec zmiany)")
		h.calls.Write("koniec_zmiany", id, h.store.WorkerName(id), "", "wylogowanie o "+s.ShiftEnd)
		h.sendTo(s.Client, map[string]any{"t": "logged_out", "reason": "Koniec zmiany (" + s.ShiftEnd + ") – zaloguj się ponownie, jeśli pracujesz dalej"})
		delete(h.sessions, id)
		changed = true
	}
	return changed
}
