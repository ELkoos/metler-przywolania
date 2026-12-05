package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Aktualizacje aplikacji dla stołów (Ubuntu + Waydroid): skrypt na stole co kilka
// minut pyta o wersję i pobiera nowy APK. Pliki leżą w dane/aplikacja/:
//   przywolania.apk  – APK do rozesłania
//   wersja.txt       – versionCode tego APK (liczba, np. 14)
// Dostęp tylko z kluczem urządzeń (nagłówek X-Klucz), bo APK zawiera klucz i adres serwera.

func appRoutes(mux *http.ServeMux, store *Store, dir string) {
	appDir := filepath.Join(dir, "aplikacja")
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		k := r.Header.Get("X-Klucz")
		if k == "" || subtle.ConstantTimeCompare([]byte(k), []byte(store.Config.DeviceKey)) != 1 {
			http.Error(w, "brak dostępu", http.StatusUnauthorized)
			return false
		}
		return true
	}
	// /aplikacja/wersja -> "14 <sha256 APK>"; 404, gdy na serwerze nie ma APK
	mux.HandleFunc("/aplikacja/wersja", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		b, err := os.ReadFile(filepath.Join(appDir, "wersja.txt"))
		if err != nil {
			http.Error(w, "brak pliku dane/aplikacja/wersja.txt", http.StatusNotFound)
			return
		}
		v, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(string(b), "\ufeff")))
		if err != nil || v <= 0 {
			http.Error(w, "wersja.txt: oczekiwana liczba (versionCode)", http.StatusInternalServerError)
			return
		}
		f, err := os.Open(filepath.Join(appDir, "przywolania.apk"))
		if err != nil {
			http.Error(w, "brak pliku dane/aplikacja/przywolania.apk", http.StatusNotFound)
			return
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			http.Error(w, "błąd odczytu APK", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprintf(w, "%d %s\n", v, hex.EncodeToString(h.Sum(nil)))
	})
	mux.HandleFunc("/aplikacja/przywolania.apk", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/vnd.android.package-archive")
		w.Header().Set("Cache-Control", "no-store")
		http.ServeFile(w, r, filepath.Join(appDir, "przywolania.apk"))
	})
}
