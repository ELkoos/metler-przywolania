package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCallLogOrderAndFlush(t *testing.T) {
	dir := t.TempDir()
	l := NewCallLog(dir)
	defer l.Close()
	for i := 0; i < 2000; i++ { // więcej niż kolejka: Write czeka na miejsce
		l.Write("wezwanie", "id", "Jan", "KONTR_01", string(rune('a'+i%26)))
	}
	l.Write("koniec", "", "", "", "")
	l.Flush()
	b, err := os.ReadFile(filepath.Join(dir, "zdarzenia-"+time.Now().Format("2006-01")+".csv"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2002 || !strings.Contains(lines[len(lines)-1], ";koniec;") {
		t.Fatalf("linii %d, ostatnia %q", len(lines), lines[len(lines)-1])
	}
	for i, ln := range lines[1:2001] { // kolejność zachowana
		if want := ";" + string(rune('a'+i%26)); !strings.HasSuffix(strings.TrimSpace(ln), want) {
			t.Fatalf("linia %d: %q", i, ln)
		}
	}
}

func TestCallLogErrorIsLogged(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	l := NewCallLog(filepath.Join(t.TempDir(), "nie-ma-katalogu"))
	l.Write("wezwanie", "id", "Jan", "KONTR_01", "")
	l.Write("wezwanie", "id", "Jan", "KONTR_02", "")
	l.Close()
	if n := strings.Count(buf.String(), "BŁĄD zapisu dziennika"); n != 1 {
		t.Fatalf("wpisów o błędzie: %d (%s)", n, buf.String())
	}
}
