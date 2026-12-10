package main

import (
	"encoding/csv"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// CallLog zapisuje zdarzenia do pliku CSV (jeden plik na miesiąc), np. zdarzenia-2026-11.csv.
//
// Write tylko wkłada zdarzenie do kolejki, a zapis robi osobna gorutyna. Dzięki temu
// zapis na dysk nie dzieje się pod głównym zamkiem serwera (Hub.mu). Kolejność zdarzeń
// jest zachowana. Kto czyta pliki dziennika, wywołuje najpierw Flush.
type CallLog struct {
	mu      sync.Mutex // chroni pliki: zapis gorutyny i odczyt w /admin/dziennik
	dir     string
	queue   chan logItem
	closed  chan struct{}
	once    sync.Once
	errMu   sync.Mutex
	lastErr time.Time // ostatni wpis o błędzie w serwer.log (najwyżej raz na minutę)
}

type logItem struct {
	at   time.Time
	rec  []string      // event, workerID, workerName, station, info
	done chan struct{} // tylko Flush: zamykany, gdy wszystko wcześniejsze jest zapisane
}

const logQueueSize = 1024

func NewCallLog(dir string) *CallLog {
	l := &CallLog{dir: dir, queue: make(chan logItem, logQueueSize), closed: make(chan struct{})}
	go l.run()
	return l
}

func (l *CallLog) Write(event, workerID, workerName, station, info string) {
	it := logItem{at: time.Now(), rec: []string{event, workerID, workerName, station, info}}
	select {
	case l.queue <- it:
	case <-l.closed:
		// serwer się zamyka: zapis od razu
		l.mu.Lock()
		l.writeLocked(it)
		l.mu.Unlock()
	}
	// Pełna kolejka (1024 zdarzenia, dysk bardzo wolny) czeka jak dawny zapis synchroniczny:
	// żadne zdarzenie nie ginie i kolejność zostaje.
}

// Flush czeka, aż zdarzenia przekazane wcześniej do Write będą w pliku.
func (l *CallLog) Flush() {
	done := make(chan struct{})
	select {
	case l.queue <- logItem{done: done}:
		<-done
	case <-l.closed:
	}
}

// Close zapisuje zaległe zdarzenia i kończy gorutynę zapisu (zamknięcie serwera).
func (l *CallLog) Close() {
	l.once.Do(func() {
		l.Flush()
		close(l.closed)
	})
}

func (l *CallLog) run() {
	for {
		select {
		case it := <-l.queue:
			if it.done != nil {
				close(it.done)
				continue
			}
			l.mu.Lock()
			l.writeLocked(it)
			l.mu.Unlock()
		case <-l.closed:
			return
		}
	}
}

func (l *CallLog) writeLocked(it logItem) {
	path := filepath.Join(l.dir, "zdarzenia-"+it.at.Format("2006-01")+".csv")
	_, statErr := os.Stat(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		l.fail(it, err)
		return
	}
	w := csv.NewWriter(f)
	w.Comma = ';'
	if os.IsNotExist(statErr) {
		if _, err := f.Write([]byte{0xEF, 0xBB, 0xBF}); err != nil { // BOM dla Excela
			l.fail(it, err)
		}
		_ = w.Write([]string{"czas", "zdarzenie", "pracownik_id", "pracownik", "stanowisko", "info"})
	}
	_ = w.Write(append([]string{it.at.Format("2006-01-02 15:04:05")}, it.rec...))
	w.Flush()
	if err := w.Error(); err != nil {
		l.fail(it, err)
	}
	if err := f.Close(); err != nil {
		l.fail(it, err)
	}
}

// fail: zdarzenie nie trafiło do dziennika. Wpis w serwer.log, najwyżej raz na minutę
// (przy pełnym dysku każde zdarzenie dawałoby błąd).
func (l *CallLog) fail(it logItem, err error) {
	l.errMu.Lock()
	defer l.errMu.Unlock()
	if time.Since(l.lastErr) < time.Minute {
		return
	}
	l.lastErr = time.Now()
	log.Printf("BŁĄD zapisu dziennika zdarzeń (%s %s): %v – zdarzenia mogą nie trafić do raportów", it.rec[0], it.rec[3], err)
}
