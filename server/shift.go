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

// ShiftEnds zwraca godziny końca zmiany ("HH:MM"), pusta lista = wyłączone.
func (s *Store) ShiftEnds() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string(nil), s.Config.ShiftEnds...)
}

// SetShiftEnds zapisuje godziny końca zmiany (lista z ParseShiftEnds).
func (s *Store) SetShiftEnds(ends []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.Config
	cfg.ShiftEnds = ends
	if err := writeJSON(filepath.Join(s.dir, "config.json"), cfg); err != nil {
		return err
	}
	s.Config = cfg
	return nil
}

// shiftCrossed: która godzina końca zmiany wypadła w przedziale (from, to].
// Sprawdza dzień "to" i dzień wcześniej (przejście przez północ). Pusty wynik = żadna.
func shiftCrossed(ends []string, from, to time.Time) string {
	if !from.Before(to) {
		return ""
	}
	for _, e := range ends {
		h, _ := strconv.Atoi(e[:2])
		m, _ := strconv.Atoi(e[3:])
		for _, d := range []int{0, -1} {
			y, mo, dd := to.AddDate(0, 0, d).Date()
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
	if end := shiftCrossed(h.store.ShiftEnds(), last, now); end != "" {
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
