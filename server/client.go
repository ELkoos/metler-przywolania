package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

type Client struct {
	Role     string // tablet | terminal
	Station  string // nazwa stanowiska (tablet)
	Device   string // identyfikator urządzenia
	Remote   string
	Version  string // wersja aplikacji (z adresu połączenia)
	Battery  int    // poziom baterii w %, -1 = nieznany (wiadomość "status")
	Charging bool
	Since    time.Time // początek połączenia
	send     chan []byte
	dropped  atomic.Bool // wpis o pełnej kolejce już jest w serwer.log
}

func (c *Client) Send(msg any) {
	b, err := json.Marshal(msg)
	if err != nil {
		return
	}
	select {
	case c.send <- b:
	default:
		// kolejka pełna: klient nie odbiera, połączenie zostanie zamknięte przez ping.
		// Jeden wpis na połączenie, żeby było wiadomo, że wiadomości do urządzenia przepadły.
		if !c.dropped.Swap(true) {
			log.Printf("pełna kolejka wysyłki: %s %s %s – wiadomości do urządzenia pominięte (np. %s)", c.Role, c.Station, c.Device, msgType(b))
		}
	}
}

func wsHandler(h *Hub, store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		role := q.Get("role")
		key := q.Get("key")
		if subtle.ConstantTimeCompare([]byte(key), []byte(store.Config.DeviceKey)) != 1 {
			http.Error(w, "zly klucz urzadzenia", http.StatusUnauthorized)
			return
		}
		if role != "tablet" && role != "terminal" {
			http.Error(w, "zla rola", http.StatusBadRequest)
			return
		}
		device := strings.TrimSpace(q.Get("device"))
		station := NormalizeStation(q.Get("station"))
		if role == "tablet" {
			if device == "" {
				http.Error(w, "brak ID urzadzenia", http.StatusBadRequest)
				return
			}
			// przypisanie z panelu ma pierwszeństwo; nazwa wpisana na tablecie zostaje zapamiętana, gdy brak przypisania
			if assigned := store.Station(device); assigned != "" {
				station = assigned
			} else if station != "" {
				_ = store.SetStation(device, station)
			}
		}
		conn, err := websocket.Accept(w, r, nil) // domyślnie: odrzuca połączenia ze stron z innego adresu (Origin)
		if err != nil {
			return
		}
		ver := strings.TrimSpace(q.Get("ver"))
		if len(ver) > 32 {
			ver = ver[:32]
		}
		c := &Client{Role: role, Station: station, Device: device, Remote: r.RemoteAddr, Version: ver, Battery: -1, Since: time.Now(), send: make(chan []byte, 64)}
		log.Printf("polaczono: %s %s %s %s %s", role, station, c.Device, c.Remote, ver)
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		h.Register(c)
		defer func() {
			h.Unregister(c)
			log.Printf("rozlaczono: %s %s %s", role, station, c.Device)
		}()

		// zapis + ping
		go func() {
			ping := time.NewTicker(15 * time.Second)
			defer ping.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case b := <-c.send:
					wctx, wc := context.WithTimeout(ctx, 10*time.Second)
					err := conn.Write(wctx, websocket.MessageText, b)
					wc()
					if err != nil {
						cancel()
						return
					}
				case <-ping.C:
					pctx, pc := context.WithTimeout(ctx, 10*time.Second)
					err := conn.Ping(pctx)
					pc()
					if err != nil {
						cancel()
						_ = conn.CloseNow()
						return
					}
				}
			}
		}()

		conn.SetReadLimit(64 * 1024)
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				_ = conn.CloseNow()
				return
			}
			if string(data) == "ping" {
				c.Send(map[string]any{"t": "pong"})
				continue
			}
			h.Handle(c, data)
		}
	}
}

// msgType: pole "t" wiadomości JSON (do logu), np. "call".
func msgType(b []byte) string {
	var m struct {
		T string `json:"t"`
	}
	_ = json.Unmarshal(b, &m)
	return m.T
}
