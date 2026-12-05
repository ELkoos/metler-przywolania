# Stoły (Ubuntu + Waydroid): aktualizacje aplikacji, SSH, obraz Clonezilli

Pakiet na pendrive: te pliki + `ustawienia.conf` (z `ustawienia.conf.przyklad`), `serwer.crt`
(certyfikat serwera przywołań) i `klucz-ssh.pub` (klucz publiczny administratora).
Plików z prawdziwymi wartościami nie trzymamy w repozytorium.

| Plik | Co robi |
|---|---|
| `instaluj.sh` | jednorazowo na stole: `sudo bash instaluj.sh A` – nazwa `kontr-a`, SSH tylko na klucz, ufw, timer aktualizacji |
| `przywolania-aktualizuj` | co 10 min (timer użytkownika): pyta serwer o wersję, pobiera APK, sprawdza sumę, `waydroid app install`, otwiera aplikację; pilnuje `persist.waydroid.suspend=false` |
| `przywolania-ustaw-stol` | zmiana nazwy komputera: `sudo przywolania-ustaw-stol 7` → `kontr-7` |
| `przywolania-przygotuj-dawce` | przed obrazem Clonezillą: czyści dane aplikacji, klucze SSH, machine-id |
| `przywolania-pierwszy-start` | pierwszy start klonu: nowe klucze SSH, tymczasowa nazwa `kontr-nowy-xxxx` |

Serwer udostępnia APK z `dane/aplikacja/przywolania.apk` + `dane/aplikacja/wersja.txt` (versionCode)
pod `/aplikacja/wersja` i `/aplikacja/przywolania.apk`, tylko z nagłówkiem `X-Klucz` = klucz urządzeń.
Nowa wersja dla stołów = podmiana tych dwóch plików na NAS (bez restartu kontenera).

Nazwy: stół `KONTR_A` → komputer `kontr-a` (w nazwie komputera nie może być `_`).

Logi aktualizacji (jako użytkownik stołu): `journalctl --user -u przywolania-aktualizuj`.
