package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	stdraw "image/draw"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
)

// Etykiety przesyłek (1.5.0): odczyt istniejących przesyłek zamówienia z Base
// (getOrderPackages + getLabel), zamiana etykiety na obraz 203 dpi i wydruk poleceniem
// TSPL BITMAP na drukarce stołu (port 9100). Nic nie jest tworzone ani zmieniane w Base.

var baseAPI = "https://api.baselinker.com/connector.php"

const (
	labelW   = 800  // 100 mm przy 203 dpi (8 punktów/mm)
	labelH   = 1200 // 150 mm
	labelDPI = 203
)

type Package struct {
	ID       int64  `json:"id"`
	Number   string `json:"number"`
	Courier  string `json:"courier"`
	Printed  string `json:"printed,omitempty"` // "07.12 15:22 KONTR_C (Jan)" – ostatni wydruk z przywołań
	Tracking int    `json:"-"`
}

type printRecord struct {
	At      time.Time `json:"at"`
	Station string    `json:"station"`
	By      string    `json:"by"`
}

type Labels struct {
	store *Store
	calls *CallLog
	mu    sync.Mutex
	path  string
	done  map[string]printRecord // klucz: package_id
	// do testów
	client  *http.Client
	render  func(data []byte, ext string) (image.Image, error)
	sendRaw func(addr string, data []byte) error
	Orders  *TableOrders // bieżące zamówienie stołu z dziennika Base
}

func NewLabels(store *Store, calls *CallLog) *Labels {
	l := &Labels{store: store, calls: calls, path: filepath.Join(store.dir, "wydrukowane-etykiety.json"), done: map[string]printRecord{},
		client: &http.Client{Timeout: 30 * time.Second}}
	l.Orders = NewTableOrders(l)
	l.render = renderLabel
	l.sendRaw = sendRaw
	if b, err := os.ReadFile(l.path); err == nil {
		if err := json.Unmarshal(b, &l.done); err != nil {
			log.Printf("BŁĄD odczytu %s: %v – lista wydrukowanych paczek zaczyna się od zera", l.path, err)
		}
	}
	return l
}

func (l *Labels) base(method string, params any, out any) error {
	tok := l.store.BaseToken()
	if tok == "" {
		return errors.New("Brak tokenu Base (panel admina → Etykiety)")
	}
	p, _ := json.Marshal(params)
	form := url.Values{"method": {method}, "parameters": {string(p)}}
	req, _ := http.NewRequest("POST", baseAPI, strings.NewReader(form.Encode()))
	req.Header.Set("X-BLToken", tok)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := l.client.Do(req)
	if err != nil {
		return errors.New("Base nie odpowiada: " + err.Error())
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	var st struct {
		Status       string `json:"status"`
		ErrorCode    string `json:"error_code"`
		ErrorMessage string `json:"error_message"`
	}
	if err := json.Unmarshal(body, &st); err != nil {
		return fmt.Errorf("Base: błędna odpowiedź (HTTP %d)", resp.StatusCode)
	}
	if st.Status != "SUCCESS" {
		return fmt.Errorf("Base: %s %s", st.ErrorCode, st.ErrorMessage)
	}
	return json.Unmarshal(body, out)
}

// flexInt: liczba z Base, która przychodzi jako liczba albo jako tekst ("123"); pusty tekst lub null = 0.
type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	t := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if t == "" || t == "null" {
		*f = 0
		return nil
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil {
		return fmt.Errorf("Base: niepoprawna liczba %s", b)
	}
	*f = flexInt(n)
	return nil
}

// Packages: przesyłki zamówienia z Base (tylko odczyt).
func (l *Labels) Packages(orderID int64) ([]Package, error) {
	var r struct {
		Packages []struct {
			PackageID        flexInt `json:"package_id"`
			CourierPackageNr string  `json:"courier_package_nr"`
			CourierCode      string  `json:"courier_code"`
			CourierOtherName string  `json:"courier_other_name"`
			TrackingStatus   flexInt `json:"tracking_status"`
		} `json:"packages"`
	}
	if err := l.base("getOrderPackages", map[string]any{"order_id": orderID}, &r); err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []Package{}
	for _, p := range r.Packages {
		name := p.CourierCode
		if p.CourierOtherName != "" {
			name += " " + p.CourierOtherName
		}
		pk := Package{ID: int64(p.PackageID), Number: p.CourierPackageNr, Courier: name, Tracking: int(p.TrackingStatus)}
		if rec, ok := l.done[strconv.FormatInt(int64(p.PackageID), 10)]; ok {
			pk.Printed = rec.At.Format("02.01 15:04") + " " + rec.Station + " (" + rec.By + ")"
		}
		out = append(out, pk)
	}
	return out, nil
}

// Print: pobiera etykiety wskazanych przesyłek zamówienia i drukuje je na drukarce stołu.
func (l *Labels) Print(orderID int64, ids []int64, station, by string) (int, error) {
	ip := l.store.Printer(station)
	if ip == "" {
		return 0, errors.New("Stół " + station + " nie ma przypisanej drukarki (panel admina → Etykiety)")
	}
	pk, err := l.Packages(orderID) // przesyłki muszą należeć do tego zamówienia
	if err != nil {
		return 0, err
	}
	byID := map[int64]Package{}
	for _, p := range pk {
		byID[p.ID] = p
	}
	var job bytes.Buffer
	for _, id := range ids {
		p, ok := byID[id]
		if !ok {
			return 0, fmt.Errorf("Przesyłka %d nie należy do zamówienia %d", id, orderID)
		}
		code := strings.Fields(p.Courier)[0]
		var r struct {
			Extension string `json:"extension"`
			Label     string `json:"label"`
		}
		if err := l.base("getLabel", map[string]any{"courier_code": code, "package_id": id}, &r); err != nil {
			return 0, err
		}
		data, err := base64.StdEncoding.DecodeString(r.Label)
		if err != nil {
			return 0, errors.New("Base: etykieta w nieznanym kodowaniu")
		}
		img, err := l.render(data, strings.ToLower(r.Extension))
		if err != nil {
			return 0, fmt.Errorf("Etykieta %s: %v", p.Number, err)
		}
		job.Write(tsplBitmap(img, l.store.LabelRotate()))
	}
	if err := l.sendRaw(net.JoinHostPort(ip, "9100"), job.Bytes()); err != nil {
		return 0, errors.New("Drukarka " + ip + ": " + err.Error())
	}
	l.mu.Lock()
	for _, id := range ids {
		l.done[strconv.FormatInt(id, 10)] = printRecord{At: time.Now(), Station: station, By: by}
		l.calls.Write("etykieta", "", by, station, fmt.Sprintf("zamówienie %d, przesyłka %s", orderID, byID[id].Number))
	}
	l.pruneLocked()
	err = writeJSON(l.path, l.done)
	l.mu.Unlock()
	if err != nil {
		// wydruk poszedł, ale lista wydrukowanych paczek nie zapisała się (po restarcie panel pokaże je jako niewydrukowane)
		log.Printf("BŁĄD zapisu listy wydrukowanych paczek %s: %v", l.path, err)
	}
	return len(ids), nil
}

// pruneLocked: pamiętamy wydruki z ostatnich 60 dni.
func (l *Labels) pruneLocked() {
	for k, v := range l.done {
		if time.Since(v.At) > 60*24*time.Hour {
			delete(l.done, k)
		}
	}
}

// renderLabel: PDF przez pdftoppm (poppler-utils w obrazie Dockera), obrazy wprost.
func renderLabel(data []byte, ext string) (image.Image, error) {
	switch ext {
	case "png", "gif", "jpg", "jpeg":
		img, _, err := image.Decode(bytes.NewReader(data))
		return img, err
	case "pdf":
		// pdftoppm (poppler-utils) nie we wszystkich wersjach pisze na stdout: pliki tymczasowe
		dir, err := os.MkdirTemp("", "etykieta-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		in := filepath.Join(dir, "e.pdf")
		if err := os.WriteFile(in, data, 0o600); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "pdftoppm", "-png", "-gray", "-r", "300", "-f", "1", "-l", "1", "-singlefile", in, filepath.Join(dir, "e"))
		var errb bytes.Buffer
		cmd.Stderr = &errb
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("zamiana PDF nie powiodła się: %v %s", err, strings.TrimSpace(errb.String()))
		}
		f, err := os.Open(filepath.Join(dir, "e.png"))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		img, _, err := image.Decode(f)
		return img, err
	}
	return nil, errors.New("format " + ext + " nieobsługiwany (obsługiwane: pdf, png, gif, jpg)")
}

// tsplBitmap: obraz dopasowany do 100×150 mm (203 dpi), progowany na czerń/biel,
// opcjonalnie obrócony o 180°, jako polecenie TSPL BITMAP (bit 1 = biały, 0 = czarny).
func tsplBitmap(src image.Image, rotate bool) []byte {
	b := src.Bounds()
	sc := min(float64(labelW)/float64(b.Dx()), float64(labelH)/float64(b.Dy()))
	w, h := int(float64(b.Dx())*sc+0.5), int(float64(b.Dy())*sc+0.5)
	g := image.NewGray(image.Rect(0, 0, w, h))
	draw.CatmullRom.Scale(g, g.Bounds(), src, b, draw.Src, nil)
	ox := (labelW - w) / 2
	row := labelW / 8
	bits := bytes.Repeat([]byte{0xFF}, row*labelH)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if g.GrayAt(x, y).Y >= 160 {
				continue
			}
			X, Y := x+ox, y
			if rotate {
				X, Y = labelW-1-X, labelH-1-Y
			}
			bits[Y*row+X/8] &^= 0x80 >> (X % 8)
		}
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "CLS\r\nBITMAP 0,0,%d,%d,0,", row, labelH)
	buf.Write(bits)
	buf.WriteString("\r\nPRINT 1\r\n")
	return buf.Bytes()
}

func sendRaw(addr string, data []byte) error {
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetWriteDeadline(time.Now().Add(30 * time.Second))
	_, err = c.Write(data)
	return err
}

// ---- ustawienia ----

// ParsePrinters: wiersze "KONTR_C 192.168.1.50".
func ParsePrinters(text string) (map[string]string, error) {
	out := map[string]string{}
	for _, l := range strings.Split(text, "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		if len(f) != 2 || net.ParseIP(f[1]) == nil || net.ParseIP(f[1]).To4() == nil {
			return nil, errors.New("Błędny wiersz drukarki: „" + strings.TrimSpace(l) + "” (format: KONTR_C 192.168.1.50)")
		}
		out[NormalizeStation(f[0])] = f[1]
	}
	return out, nil
}

func PrintersText(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return naturalLess(keys[i], keys[j]) })
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + " " + m[k] + "\n")
	}
	return b.String()
}

// TestPrint: próbna etykieta 100×150 mm na drukarce stołu – ta sama droga co etykiety z Base
// (obraz → obrót wg ustawienia → TSPL BITMAP → port 9100). Strzałka „GORA” pokazuje górę
// etykiety: jeśli wyjdzie do góry nogami, przełącz „Obracaj etykietę o 180°”.
func (l *Labels) TestPrint(station, by string) error {
	station = NormalizeStation(station)
	ip := l.store.Printer(station)
	if ip == "" {
		return errors.New("Stół " + station + " nie ma przypisanej drukarki")
	}
	img := testLabelImage([]string{"TEST ETYKIETY", station, ip, time.Now().Format("02.01.2006 15:04"), "PRZYWOLANIA " + version})
	if err := l.sendRaw(net.JoinHostPort(ip, "9100"), tsplBitmap(img, l.store.LabelRotate())); err != nil {
		return errors.New("Drukarka " + ip + ": " + err.Error())
	}
	l.calls.Write("etykieta", "", by, station, "test etykiety")
	return nil
}

// testLabelImage: ramka, strzałka w górę z napisem GORA, linie tekstu (ASCII, czcionka 7×13 powiększona).
func testLabelImage(lines []string) image.Image {
	img := image.NewGray(image.Rect(0, 0, labelW, labelH))
	white, black := color.Gray{255}, color.Gray{0}
	stdraw.Draw(img, img.Bounds(), image.NewUniform(white), image.Point{}, stdraw.Src)
	fill := func(x0, y0, x1, y1 int) {
		stdraw.Draw(img, image.Rect(x0, y0, x1, y1), image.NewUniform(black), image.Point{}, stdraw.Src)
	}
	// ramka 8 punktów (1 mm) od krawędzi
	fill(8, 8, labelW-8, 20)
	fill(8, labelH-20, labelW-8, labelH-8)
	fill(8, 8, 20, labelH-8)
	fill(labelW-20, 8, labelW-8, labelH-8)
	// strzałka w górę
	cx := labelW / 2
	for y := 60; y < 200; y++ {
		half := (y - 60) / 2
		fill(cx-half, y, cx+half, y+1)
	}
	fill(cx-30, 200, cx+30, 300)
	text := func(s string, y, scale int) {
		w := len(s) * 7 * scale
		small := image.NewGray(image.Rect(0, 0, len(s)*7, 13))
		stdraw.Draw(small, small.Bounds(), image.NewUniform(white), image.Point{}, stdraw.Src)
		d := font.Drawer{Dst: small, Src: image.NewUniform(black), Face: basicfont.Face7x13, Dot: fixed.P(0, 10)}
		d.DrawString(s)
		x0 := (labelW - w) / 2
		draw.NearestNeighbor.Scale(img, image.Rect(x0, y, x0+w, y+13*scale), small, small.Bounds(), draw.Over, nil)
	}
	text("GORA", 320, 8)
	y := 500
	for i, s := range lines {
		sc := 5
		if i == 0 {
			sc = 7
		}
		if len(s)*7*sc > labelW-60 {
			sc = (labelW - 60) / (len(s) * 7)
		}
		text(s, y, sc)
		y += 13*sc + 40
	}
	return img
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return naturalLess(keys[i], keys[j]) })
	return keys
}
