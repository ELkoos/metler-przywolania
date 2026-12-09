package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Panel brygadzisty: logowanie imieniem i nazwiskiem + PIN-em z terminala.
// Wpuszcza tylko pracowników z zaznaczonym "Brygadzista" i ustawionym PIN-em.
// Sesja w ciasteczku podpisanym kluczem losowanym przy starcie serwera (restart = ponowne logowanie);
// podpis obejmuje PIN, więc zmiana PIN-u albo odznaczenie brygadzisty kończy sesję od razu.

const foremanCookie = "przyw_bryg"
const foremanSession = 12 * time.Hour

var sessionKey = func() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}()

//go:embed brygadzista-logowanie.html
var foremanLoginHTML string

var foremanLoginTpl = template.Must(template.New("logowanie").Parse(foremanLoginHTML))

func signForeman(id, pin string, exp int64) string {
	m := hmac.New(sha256.New, sessionKey)
	fmt.Fprintf(m, "%s|%d|%s", id, exp, pin)
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// foremanFromRequest zwraca nazwę zalogowanego brygadzisty (pusta = brak ważnej sesji).
func foremanFromRequest(store *Store, r *http.Request) (id, name string) {
	c, err := r.Cookie(foremanCookie)
	if err != nil {
		return "", ""
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 {
		return "", ""
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return "", ""
	}
	n, pin, ok := store.foremanSecret(parts[0])
	if !ok || !hmac.Equal([]byte(parts[2]), []byte(signForeman(parts[0], pin, exp))) {
		return "", ""
	}
	return parts[0], n
}

func isAdminRequest(store *Store, r *http.Request) bool {
	_, pass, ok := r.BasicAuth()
	return ok && passOK(pass, []string{store.Config.AdminPassword})
}

func securityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
}

// requireForeman: ważna sesja brygadzisty albo hasło administratora (przeglądarka z otwartym /admin).
func requireForeman(store *Store, next func(w http.ResponseWriter, r *http.Request, who string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		securityHeaders(w)
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "Tylko podgląd", http.StatusMethodNotAllowed)
			return
		}
		if _, name := foremanFromRequest(store, r); name != "" {
			next(w, r, name)
			return
		}
		if isAdminRequest(store, r) {
			next(w, r, "administrator")
			return
		}
		if r.URL.Path == "/brygadzista" {
			http.Redirect(w, r, "/brygadzista/logowanie", http.StatusSeeOther)
			return
		}
		http.Error(w, "Wymagane logowanie", http.StatusUnauthorized)
	}
}

// foremanAction: POST z panelu brygadzisty, tylko z ważną sesją brygadzisty (nie hasłem admina).
func foremanAction(store *Store, next func(w http.ResponseWriter, r *http.Request, id string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		securityHeaders(w)
		if r.Method != http.MethodPost {
			http.Error(w, "Tylko POST", http.StatusMethodNotAllowed)
			return
		}
		if !sameOrigin(r) {
			http.Error(w, "Odrzucono żądanie spoza panelu", http.StatusForbidden)
			return
		}
		id, _ := foremanFromRequest(store, r)
		if id == "" {
			http.Error(w, "Wymagane logowanie kontem brygadzisty", http.StatusUnauthorized)
			return
		}
		_ = r.ParseForm()
		next(w, r, id)
	}
}

func foremanRoutes(mux *http.ServeMux, h *Hub, store *Store) {
	mux.HandleFunc("/brygadzista", requireForeman(store, func(w http.ResponseWriter, r *http.Request, who string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = foremanTpl.Execute(w, map[string]any{"Version": version, "Who": who})
	}))
	// zakładka Raporty jest w tej samej stronie (bez przeładowania); stary adres przekierowuje
	mux.HandleFunc("/brygadzista/raporty", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/brygadzista#raporty", http.StatusSeeOther)
	})
	mux.HandleFunc("/brygadzista/stan", requireForeman(store, func(w http.ResponseWriter, r *http.Request, _ string) {
		d := liveData(h)
		// akcje (wezwania, prośby) tylko z kontem brygadzisty; hasło administratora = sam podgląd
		if id, name := foremanFromRequest(store, r); id != "" {
			d["me"], d["meName"] = id, name
			d["callReasons"], _ = store.Reasons()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(d)
	}))
	mux.HandleFunc("/brygadzista/akcja", foremanAction(store, func(w http.ResponseWriter, r *http.Request, id string) {
		var warn string
		var err error
		switch r.FormValue("a") {
		case "wezwij":
			if st := r.FormValue("station"); st != "" {
				err = h.ForemanCallTable(id, st, r.FormValue("reason"))
			} else {
				warn, err = h.ForemanCallWorker(id, r.FormValue("worker"), r.FormValue("reason"))
			}
		case "odwolaj":
			if st := r.FormValue("station"); st != "" {
				h.ForemanCancelTable(id, st)
			} else {
				h.ForemanCancelWorker(id, r.FormValue("worker"))
			}
		case "biore":
			err = h.TakeRequest(r.FormValue("id"), id)
		case "zalatwione":
			err = h.RequestDoneID(r.FormValue("id"), id)
		case "przesylki", "drukuj":
			order, perr := strconv.ParseInt(strings.TrimSpace(r.FormValue("zamowienie")), 10, 64)
			if perr != nil || order <= 0 {
				err = errors.New("Podaj numer zamówienia Base (same cyfry)")
				break
			}
			if r.FormValue("a") == "przesylki" {
				pk, e := h.labels.Packages(order)
				if e == nil {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "packages": pk, "hasPrinter": store.Printer(NormalizeStation(r.FormValue("station"))) != ""})
					return
				}
				err = e
				break
			}
			var ids []int64
			for _, v := range r.Form["pkg"] {
				if n, e := strconv.ParseInt(v, 10, 64); e == nil {
					ids = append(ids, n)
				}
			}
			if len(ids) == 0 {
				err = errors.New("Zaznacz przesyłki do wydruku")
				break
			}
			var n int
			if n, err = h.labels.Print(order, ids, NormalizeStation(r.FormValue("station")), store.WorkerName(id)); err == nil {
				warn = fmt.Sprintf("Wysłano na drukarkę %s: %d", NormalizeStation(r.FormValue("station")), n)
				if h.RequestDone(NormalizeStation(r.FormValue("station")), id, "wydruk etykiety") {
					warn += " · prośba stołu zamknięta"
				}
			}
		default:
			err = errors.New("Nieznana akcja")
		}
		w.Header().Set("Content-Type", "application/json")
		res := map[string]any{"ok": err == nil, "warning": warn}
		if err != nil {
			res["error"] = err.Error()
		}
		_ = json.NewEncoder(w).Encode(res)
	}))
	mux.HandleFunc("/brygadzista/statystyki", requireForeman(store, func(w http.ResponseWriter, r *http.Request, _ string) { statsHandler(h)(w, r) }))

	mux.HandleFunc("/brygadzista/logowanie", func(w http.ResponseWriter, r *http.Request) {
		securityHeaders(w)
		msg := ""
		sel := ""
		if r.Method == http.MethodPost {
			if !sameOrigin(r) {
				http.Error(w, "Odrzucono żądanie spoza panelu", http.StatusForbidden)
				return
			}
			_ = r.ParseForm()
			id, pin := r.FormValue("id"), r.FormValue("pin")
			sel = id
			ip := hostOf(r.RemoteAddr)
			wKey := "w:" + id
			if d := max(adminLimiter.Blocked(ip), pinLimiter.Blocked(wKey)); d > 0 {
				msg = fmt.Sprintf("Za dużo błędnych prób. Spróbuj za %d min.", int(d.Minutes())+1)
			} else if !store.ForemanLogin(id, pin) {
				pinLimiter.Fail(wKey)
				if adminLimiter.Fail(ip) {
					log.Printf("blokada panelu brygadzisty dla adresu %s (za dużo błędnych PIN-ów)", ip)
				}
				msg = "Nieprawidłowy PIN albo osoba nie jest brygadzistą."
			} else {
				pinLimiter.Success(wKey)
				_, p, _ := store.foremanSecret(id)
				exp := time.Now().Add(foremanSession).Unix()
				http.SetCookie(w, &http.Cookie{
					Name: foremanCookie, Value: id + "." + strconv.FormatInt(exp, 10) + "." + signForeman(id, p, exp),
					Path: "/brygadzista", MaxAge: int(foremanSession.Seconds()), HttpOnly: true,
					Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode,
				})
				log.Printf("panel brygadzisty: zalogowano %s z %s", store.WorkerName(id), ip)
				http.Redirect(w, r, "/brygadzista", http.StatusSeeOther)
				return
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = foremanLoginTpl.Execute(w, map[string]any{"Foremen": store.Foremen(), "Msg": msg, "Sel": sel})
	})

	mux.HandleFunc("/brygadzista/wyloguj", func(w http.ResponseWriter, r *http.Request) {
		securityHeaders(w)
		http.SetCookie(w, &http.Cookie{Name: foremanCookie, Value: "", Path: "/brygadzista", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
		http.Redirect(w, r, "/brygadzista/logowanie", http.StatusSeeOther)
	})
}
