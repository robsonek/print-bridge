#!/usr/bin/env bash
set -euo pipefail

# Detached updater, runs as ROOT. Invoked by the agent (>= v0.8.0) as:
#   sudo -n /usr/local/sbin/update-bridge.sh <tag> <instance|""> <token>
# (sudoers drop-in provisioned by install-debian.sh and self-healed below), or
# manually: sudo update-bridge.sh <tag> [instance] (bez tokenu).
# Replaces the binary + CUPS backend, preserves config.json + data/, restarts,
# verifies /health. The agent appends this script's output to data/update.log.
TAG="${1:?tag required}"

# Defense-in-depth: the agent validates the tag, but the sudoers entry also
# allows DIRECT invocation by the print-bridge user — and the tag is
# interpolated into the download URL, so it must never contain '/' or '..'.
# U5 (od v0.8.0): wymagany wiodący v — tagi wydań to v*, a URL niżej używa ${TAG}.
if ! [[ "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z]+)*$ ]]; then
  echo "ERROR: invalid tag ${TAG@Q} (expected v-prefixed semver like v1.2.3)" >&2
  exit 1
fi

INSTANCE="${2:-}"
# Slug instancji leci do ścieżek i nazwy unitu systemd — ściśle ograniczony
# (bez '/', '..', spacji), inaczej ucieczka ścieżki / wstrzyknięcie do systemctl.
# Pusty = instancja podstawowa (zachowanie sprzed wieloinstancyjności).
if [ -n "$INSTANCE" ] && ! [[ "$INSTANCE" =~ ^[a-z0-9][a-z0-9-]*$ ]]; then
  echo "ERROR: invalid instance ${INSTANCE@Q} (expected slug [a-z0-9-])" >&2
  exit 1
fi

# Token właściciela znacznika startu (U2, od v0.8.0) — podaje go agent; przy
# ręcznym uruchomieniu (i od agenta < v0.8.0) pusty.
TOKEN="${3:-}"
if [ -n "$TOKEN" ] && ! [[ "$TOKEN" =~ ^[0-9a-f]{32}$ ]]; then
  echo "ERROR: invalid token (expected 32 hex chars)" >&2
  exit 1
fi

REPO="robsonek/print-bridge"
if [ -n "$INSTANCE" ]; then
  INSTALL_DIR="/opt/print-bridge-${INSTANCE}"
  SERVICE="print-bridge-${INSTANCE}"
else
  INSTALL_DIR=/opt/print-bridge
  SERVICE=print-bridge
fi
SELF=/usr/local/sbin/update-bridge.sh
SUDOERS=/etc/sudoers.d/print-bridge
LOGFILE="$INSTALL_DIR/data/update.log"
ARCH="$(dpkg --print-architecture)" # amd64 / arm64
ASSET="print-bridge-${TAG#v}-linux-${ARCH}.tar.gz"
URL="https://github.com/${REPO}/releases/download/${TAG}/${ASSET}"

# Port health-checka z config.json TEJ instancji (nie sztywne 9443). Bez jq —
# nie ma go w zależnościach installera; grep wyłuskuje liczbę, fallback 9443.
PORT=9443
if cfg_port="$(grep -oE '"listen_port"[[:space:]]*:[[:space:]]*[0-9]+' "$INSTALL_DIR/config.json" 2>/dev/null | grep -oE '[0-9]+' | head -n1)" && [ -n "$cfg_port" ]; then
  PORT="$cfg_port"
fi

# Skrypt działa jako root w katalogu, do którego agent mógł pisać (całym do
# v0.9.1, nadal w data/). Dowiązanie w tych miejscach kazałoby rootowi czytać
# albo nadpisywać dowolny plik systemu, dlatego odmowa.
reject_symlinks() {
  local p
  for p in "$INSTALL_DIR" "$INSTALL_DIR/print-bridge" "$INSTALL_DIR/config.json" "$INSTALL_DIR/data" "$LOGFILE"; do
    if [ -L "$p" ]; then
      echo "=== $(date -Is) ERROR: ${p} jest dowiązaniem symbolicznym — przerywam bez zmian" >&2
      exit 1
    fi
  done
}
reject_symlinks

# Od v0.9.2 agent pisze tylko do data/. Baza albo certyfikat w innym miejscu
# katalogu instalacji przestałyby działać po zmianie właściciela — odmowa przed
# jakąkolwiek zmianą, operator przenosi plik i poprawia config.
while IFS= read -r p; do
  case "$p" in
    *..*) ;;
    data/* | "$INSTALL_DIR"/data/*) continue ;;
    "$INSTALL_DIR"/*) ;;
    /*) continue ;;
  esac
  echo "=== $(date -Is) ERROR: config.json: ścieżka ${p@Q} poza data/ — przenieś plik do data/ i popraw config; przerywam bez zmian" >&2
  exit 1
done < <(grep -oE '"(idempotency_db|tls_cert_path|tls_key_path)"[[:space:]]*:[[:space:]]*"[^"]*"' "$INSTALL_DIR/config.json" 2>/dev/null | sed -E 's/.*"([^"]*)"$/\1/')

# Ucieczka z cgroupy serwisu: gdy spawnuje nas agent (sudo z wnętrza
# print-bridge.service), `systemctl stop print-bridge` niżej zabiłoby TEN
# proces razem z całą cgroupą — Setpgid odłącza od grupy procesów, ale NIE od
# cgroupy systemd (updater umierał w połowie roboty, zaobserwowane na sprzęcie
# 2026-06-07: log urwany po sha256, serwis zostawał inactive). Re-exec do
# transient unitu (osobna cgroupa) z dopisywaniem wyjścia do LOGFILE.
# Ręczne `sudo update-bridge.sh` (spoza cgroupy serwisu) zostaje inline i
# pisze na terminal operatora.
if [ -z "${PB_UPDATE_DETACHED:-}" ] && grep -qsF "${SERVICE}.service" /proc/self/cgroup; then
  if command -v systemd-run >/dev/null; then
    echo "re-exec do transient unitu (poza cgroupą ${SERVICE}.service)"
    exec systemd-run --collect --quiet \
      --unit="${SERVICE}-update-$(date +%s)" \
      --property=StandardOutput="append:${LOGFILE}" \
      --property=StandardError="append:${LOGFILE}" \
      --setenv=PB_UPDATE_DETACHED=1 \
      "$SELF" "$TAG" "$INSTANCE" ${TOKEN:+"$TOKEN"}
  fi
  echo "WARNING: brak systemd-run — kontynuuję w cgroupie serwisu (systemctl stop może zabić updater)" >&2
fi

# U2 (od v0.8.0): jedna aktualizacja instancji naraz. flock na data/update.lock
# trzymamy przez CAŁY przebieg (FD 9 żyje do exit, także w rollbacku z trapa),
# więc agent — także po restarcie w trakcie update'u — odpowiada 409
# UPDATE_IN_PROGRESS. Bierze go dopiero ten etap (re-exec wyżej NIE: systemd-run
# nie przekazuje FD do transient unitu). Czekamy -w 10, bo agent trzyma ten lock
# przez sprawdzenie, rezerwację znacznika i spawn (milisekundy). Każda operacja
# na znaczniku data/update.pending dzieje się pod tym lockiem — tu i w agencie.
LOCK="$INSTALL_DIR/data/update.lock"
PENDING="$INSTALL_DIR/data/update.pending"
# Root otwiera plik w katalogu należącym do print-bridge: symlink albo FIFO
# (open by zawisł) = odmowa. >> tworzy plik i nigdy go nie obcina.
if [ -e "$LOCK" ] || [ -L "$LOCK" ]; then
  if [ -L "$LOCK" ] || [ ! -f "$LOCK" ]; then
    echo "=== $(date -Is) ERROR: ${LOCK} nie jest zwykłym plikiem — przerywam" >&2
    exit 1
  fi
fi
exec 9>>"$LOCK"
if ! flock -w 10 9; then
  echo "=== $(date -Is) ERROR: inna aktualizacja tej instancji w toku — przerywam" >&2
  exit 1
fi
# Zlecenie od agenta: znacznik musi nadal nieść NASZ token. Skrypt opóźniony
# ponad TTL znacznika, którego start przejął nowszy update, kończy się bez zmian
# (i nie kasuje cudzego znacznika).
if [ -n "$TOKEN" ]; then
  if [ -L "$PENDING" ] || [ ! -f "$PENDING" ] || [ "$(cat "$PENDING")" != "$TOKEN" ]; then
    echo "=== $(date -Is) ERROR: zlecenie nieaktualne (znacznik startu wygasł albo przejął go nowszy update) — przerywam" >&2
    exit 1
  fi
  rm -f "$PENDING"
fi
# Host-wide: instancje dzielą ten skrypt, sudoers i backend lpdpaced — update
# innej instancji czeka na koniec bieżącego zamiast się z nim ścigać. /run jest
# roota (0755), lock zawsze brany PO locku instancji (bez zakleszczeń).
exec 8>>/run/print-bridge-update.lock
if ! flock -n 8; then
  echo "=== $(date -Is) czekam na aktualizację innej instancji (do 600 s)"
  if ! flock -w 600 8; then
    echo "=== $(date -Is) ERROR: aktualizacja innej instancji trwa ponad 600 s — przerywam bez zmian" >&2
    exit 1
  fi
fi

echo "=== $(date -Is) update-bridge.sh start tag=${TAG} instance=${INSTANCE:-<primary>} arch=${ARCH}"
sleep 3
TMP="$(mktemp -d)"
BIN="$INSTALL_DIR/print-bridge"
BAK="$INSTALL_DIR/print-bridge.bak"
BACKEND=/usr/lib/cups/backend/lpdpaced
BACKEND_BAK="$INSTALL_DIR/lpdpaced.bak"
STOPPED=0
UPDATE_OK=0

# Rollback: KAŻDA porażka po `systemctl stop` (nieudany install, nowa binarka
# padająca na starcie, timeout health-checka) bez tego trapa zostawiała serwis
# trwale wyłączony ze starą binarką już nadpisaną — zdalny self-update potrafił
# zaciemnić maszynę do ręcznego ssh. Przed stopem binarka idzie do $BAK; trap
# przywraca ją i restartuje serwis, o ile update nie zdążył się powieść.
rollback_on_failure() {
  rm -rf "$TMP"
  if [ "$UPDATE_OK" = 1 ] || [ "$STOPPED" = 0 ]; then
    return
  fi
  echo "=== $(date -Is) ERROR: update nieudany — rollback do poprzedniej binarki" >&2
  install -m 0755 "$BAK" "$BIN"
  if [ -f "$BACKEND_BAK" ]; then
    install -o root -g root -m 0755 "$BACKEND_BAK" "$BACKEND"
  fi
  if ! systemctl restart "$SERVICE"; then
    echo "=== $(date -Is) ERROR: serwis nie wstał po rollbacku — wymagana ręczna interwencja" >&2
  fi
}
trap rollback_on_failure EXIT

# Download under the REAL asset name. release.yml builds the .sha256 with
# `sha256sum "$TARBALL"` where TARBALL == $ASSET, so the checksum file embeds that
# exact filename. `sha256sum -c` re-opens the filename it reads FROM the checksum
# file, so the local file MUST be named $ASSET (not agent.tar.gz) or the check
# fails to find the file. (Bug #24-regression: downloading as agent.tar.gz made
# every legitimate update abort at the checksum step.)
# Limity czasu: zawieszony curl trzymałby update.lock, a agent odpowiadałby 409
# na każdą kolejną aktualizację.
curl -fsSL --connect-timeout 10 --max-time 300 "$URL" -o "$TMP/$ASSET"
# #24: sha256 verification is MANDATORY, fail-closed. A missing/failed checksum
# download (no `|| true`) or a mismatch aborts the update via `set -e` BEFORE the
# binary is ever installed. The .sha256 is co-located with the tarball on the same
# HTTPS host, so this guards against a corrupted/truncated download (NOT active
# tampering — that would need an out-of-band signature, a separate larger change).
curl -fsSL --connect-timeout 10 --max-time 60 "${URL}.sha256" -o "$TMP/${ASSET}.sha256"
(cd "$TMP" && sha256sum -c "${ASSET}.sha256")

tar -xzf "$TMP/$ASSET" -C "$TMP"
# Od v0.9.2 agent nie może podmienić własnej binarki ani niczego, co czyta albo
# uruchamia root: katalog i pliki należą do roota, agent pisze tylko do data/.
# Najpierw katalog (agent nie podstawi już nic nowego), potem ponowne sprawdzenie
# dowiązań i usunięcie pozostawionych kopii (rm nie podąża za dowiązaniem).
chown root:root "$INSTALL_DIR"
chmod 0755 "$INSTALL_DIR"
reject_symlinks
rm -f "$BAK" "$BACKEND_BAK"
chown root:print-bridge "$INSTALL_DIR/config.json"
chmod 0640 "$INSTALL_DIR/config.json"
chown -R print-bridge:print-bridge "$INSTALL_DIR/data"

# Backup PRZED stopem: między stopem a backupem nie może być okna, w którym
# porażka gubi ostatnią działającą binarkę.
cp -f "$BIN" "$BAK"
[ ! -f "$BACKEND" ] || cp -f "$BACKEND" "$BACKEND_BAK"
systemctl stop "$SERVICE"
STOPPED=1
install -o root -g root -m 0755 "$TMP/print-bridge" "$INSTALL_DIR/print-bridge"
# CUPS backend lives outside INSTALL_DIR and must stay root-owned (cupsd runs
# backends only from /usr/lib/cups/backend; see install-debian.sh).
[ -f "$TMP/lpdpaced" ] && install -o root -g root -m 0755 "$TMP/lpdpaced" "$BACKEND"

# Self-update + self-heal of the privilege chain (idempotent). The updater is
# ROOT-OWNED and OUTSIDE /opt: /opt is chowned to print-bridge, and a user must
# never be able to rewrite a script it can sudo (root escalation). The sudoers
# entry is validated with visudo before activation; a broken file is discarded
# rather than bricking sudo. Legacy /opt copy removed (pre-sudoers location).
if [ -f "$TMP/update-bridge.sh" ]; then
  install -o root -g root -m 0755 "$TMP/update-bridge.sh" "$SELF"
fi
rm -f "$INSTALL_DIR/update-bridge.sh"
printf 'print-bridge ALL=(root) NOPASSWD: %s *\n' "$SELF" > "${SUDOERS}.tmp"
chmod 0440 "${SUDOERS}.tmp"
if visudo -cf "${SUDOERS}.tmp" >/dev/null; then
  mv "${SUDOERS}.tmp" "$SUDOERS"
else
  echo "ERROR: wygenerowany sudoers nie przechodzi visudo -c; pomijam" >&2
  rm -f "${SUDOERS}.tmp"
fi

systemctl start "$SERVICE"

for _ in $(seq 1 15); do
  sleep 2
  # -F + pełne pole JSON: niezakotwiczony `grep 1.0.0` traktuje kropki jak
  # wildcardy i łapie podciągi (np. adresy IP) — fałszywy sukces update'u.
  # BEZ -f: /health zwraca 503 przy degraded (drukarka off, cupsd down), ale
  # body wciąż niesie wersję — z -f curl wyrzuca body i trap cofałby DOBRĄ
  # binarkę tylko dlatego, że drukarka była offline w oknie update'u.
  # Najpierw całe body, potem grep: w potoku z pipefail grep -q kończy się
  # pierwszy i curl z SIGPIPE dawałby fałszywą porażkę.
  health="$(curl -sk --connect-timeout 5 --max-time 30 "https://localhost:${PORT}/api/v1/health")" || health=""
  if grep -qF "\"version\":\"${TAG#v}\"" <<<"$health"; then
    UPDATE_OK=1
    rm -f "$BAK" "$BACKEND_BAK"
    echo "=== $(date -Is) update to ${TAG} verified"
    exit 0
  fi
  # Nowa binarka już martwa (systemd: failed) — nie ma na co czekać 30 s,
  # exit 1 odpala rollback z trapa.
  if systemctl is-failed --quiet "$SERVICE"; then
    echo "=== $(date -Is) ERROR: serwis w stanie failed po starcie ${TAG}" >&2
    exit 1
  fi
done
echo "=== $(date -Is) ERROR: /health nie raportuje wersji ${TAG#v} po restarcie — rollback" >&2
exit 1
