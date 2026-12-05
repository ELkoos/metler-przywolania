#!/bin/bash
# Przywołania – jednorazowa konfiguracja komputera przy stole (z pendrive'a).
# Użycie (w folderze pakietu): sudo bash instaluj.sh A      (A–Z albo numer stołu)
# Robi: nazwa komputera kontr-x, SSH tylko na klucz z ograniczeniem adresów (ufw),
# automatyczne aktualizacje aplikacji z serwera na NAS, wyłączenie usypiania Waydroid,
# przygotowanie pod obraz Clonezilli. Można uruchomić ponownie – nic się nie zdubluje.
set -euo pipefail
cd "$(dirname "$0")"
[ "$(id -u)" -eq 0 ] || { echo "Uruchom przez sudo: sudo bash instaluj.sh <stół>"; exit 1; }
for f in ustawienia.conf serwer.crt klucz-ssh.pub przywolania-aktualizuj przywolania-ustaw-stol przywolania-przygotuj-dawce przywolania-pierwszy-start przywolania-aktualizuj.service przywolania-aktualizuj.timer przywolania-pierwszy-start.service; do
	[ -f "$f" ] || { echo "Brak pliku $f w pakiecie"; exit 1; }
done
# shellcheck source=/dev/null
. ./ustawienia.conf
[ -n "${KLUCZ:-}" ] || { echo "Uzupełnij KLUCZ w ustawienia.conf"; exit 1; }
id "$UZYTKOWNIK" >/dev/null 2>&1 || { echo "Brak użytkownika $UZYTKOWNIK"; exit 1; }
grep -qE '^(ssh-ed25519|ssh-rsa|ecdsa-sha2-)' klucz-ssh.pub || { echo "klucz-ssh.pub nie wygląda na klucz publiczny SSH"; exit 1; }
uid=$(id -u "$UZYTKOWNIK"); dom=$(getent passwd "$UZYTKOWNIK" | cut -d: -f6)

echo "== 1/6 Pliki"
install -d -m 755 /etc/przywolania
install -m 644 ustawienia.conf /etc/przywolania/stol.conf
install -m 644 serwer.crt /etc/przywolania/serwer.crt
install -m 755 przywolania-aktualizuj /usr/local/bin/
install -m 755 przywolania-ustaw-stol przywolania-przygotuj-dawce przywolania-pierwszy-start /usr/local/sbin/
install -m 644 przywolania-aktualizuj.service przywolania-aktualizuj.timer /etc/systemd/user/
install -m 644 przywolania-pierwszy-start.service /etc/systemd/system/
systemctl daemon-reload
systemctl enable przywolania-pierwszy-start.service

echo "== 2/6 Nazwa komputera"
/usr/local/sbin/przywolania-ustaw-stol "${1:-}"

echo "== 3/6 SSH (tylko klucz, bez haseł, bez roota)"
if ! command -v sshd >/dev/null; then
	apt-get install -y openssh-server || { echo "Nie udało się zainstalować openssh-server (brak internetu?). Zainstaluj i uruchom ponownie skrypt."; exit 1; }
fi
install -d -m 755 /etc/ssh/sshd_config.d
cat > /etc/ssh/sshd_config.d/10-przywolania.conf <<KONF
# Przywołania (stół): tylko klucz, tylko użytkownik $UZYTKOWNIK
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin no
PubkeyAuthentication yes
AllowUsers $UZYTKOWNIK
KONF
grep -q '^Include /etc/ssh/sshd_config.d/\*\.conf' /etc/ssh/sshd_config || sed -i '1i Include /etc/ssh/sshd_config.d/*.conf' /etc/ssh/sshd_config
install -d -m 700 -o "$UZYTKOWNIK" -g "$UZYTKOWNIK" "$dom/.ssh"
touch "$dom/.ssh/authorized_keys"
klucz=$(head -n1 klucz-ssh.pub)
grep -qxF "$klucz" "$dom/.ssh/authorized_keys" || echo "$klucz" >> "$dom/.ssh/authorized_keys"
chown "$UZYTKOWNIK:$UZYTKOWNIK" "$dom/.ssh/authorized_keys"; chmod 600 "$dom/.ssh/authorized_keys"
mkdir -p /run/sshd
sshd -t
systemctl enable ssh >/dev/null 2>&1 || true
systemctl restart ssh

echo "== 4/6 Zapora (ufw)"
command -v ufw >/dev/null || apt-get install -y ufw
ufw default deny incoming >/dev/null
ufw default allow outgoing >/dev/null
ufw allow from "$SSH_Z" to any port 22 proto tcp comment 'SSH przywolania' >/dev/null
ufw allow from "$SSH_Z" to any port 5353 proto udp comment 'mDNS: nazwa kontr-x.local' >/dev/null
# Waydroid: kontener dostaje adres (DHCP/DNS) z hosta przez most waydroid0 i wychodzi przez NAT
ufw allow in on waydroid0 comment 'Waydroid' >/dev/null
ufw route allow in on waydroid0 comment 'Waydroid' >/dev/null
ufw route allow out on waydroid0 comment 'Waydroid' >/dev/null
ufw --force enable >/dev/null
ufw status verbose | sed -n '1,30p'

echo "== 5/6 Aktualizacje aplikacji (timer użytkownika $UZYTKOWNIK)"
systemctl --global enable przywolania-aktualizuj.timer
if [ -S "/run/user/$uid/bus" ]; then
	sudo -u "$UZYTKOWNIK" XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" \
		bash -c 'systemctl --user daemon-reload && systemctl --user start przywolania-aktualizuj.timer && systemctl --user start przywolania-aktualizuj.service' \
		|| echo "UWAGA: pierwsza aktualizacja się nie udała – sprawdź: journalctl --user -u przywolania-aktualizuj (jako $UZYTKOWNIK)"
else
	echo "Użytkownik $UZYTKOWNIK nie jest zalogowany – timer ruszy po jego zalogowaniu."
fi

echo "== 6/6 Gotowe"
echo "Sprawdź z komputera admina: ssh $UZYTKOWNIK@$(hostname).local  (albo po adresie IP)"
echo "Usypianie Waydroid wyłączy się przy pierwszej aktualizacji; zadziała po restarcie komputera."
