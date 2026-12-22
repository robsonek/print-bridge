#!/usr/bin/env bash
# Test end-to-end deploy/update-bridge.sh. Działa jako root i podmienia narzędzia
# systemowe, dlatego tylko w jednorazowym kontenerze:
#   docker run --rm -e PB_E2E=1 -v "$PWD":/src:ro debian:trixie-slim bash /src/deploy/test-update-bridge.sh
set -uo pipefail
if [ "${PB_E2E:-}" != 1 ] || [ "$(id -u)" != 0 ] || [ -e /opt/print-bridge ]; then
  echo "Tylko w jednorazowym kontenerze: root, PB_E2E=1, bez /opt/print-bridge" >&2
  exit 2
fi
SRC="$(cd "$(dirname "$0")" && pwd)"
DIR=/opt/print-bridge
BACKEND=/usr/lib/cups/backend/lpdpaced
FAILS=0
W="$(mktemp -d)"
export W

check() { # check <opis> <komenda...>
  local name="$1"; shift
  if "$@"; then echo "  ok   $name"; else echo "  FAIL $name"; FAILS=$((FAILS + 1)); fi
}
owner_is() { [ "$(stat -c '%U:%G %a' "$1")" = "$2" ] || { stat -c '    %n %U:%G %a' "$1"; false; }; }
content_is() { [ "$(cat "$1")" = "$2" ]; }
as_agent_fails() { ! runuser -u print-bridge -- "$@" 2>/dev/null; }

mkdir -p "$(dirname "$BACKEND")" /etc/sudoers.d
useradd --system --user-group --shell /usr/sbin/nologin print-bridge
stub() { cat > "/usr/local/bin/$1"; chmod 755 "/usr/local/bin/$1"; }
stub systemctl <<'S'
#!/bin/sh
echo "$*" >> "$W/systemctl.log"
[ "$1" = is-failed ] && exit 1
exit 0
S
stub sleep <<'S'
#!/bin/sh
S
stub visudo <<'S'
#!/bin/sh
S
stub curl <<'S'
#!/bin/bash
url=""; out=""
while [ $# -gt 0 ]; do case "$1" in -o) out="$2"; shift;; http*) url="$1";; esac; shift; done
case "$url" in */api/v1/health) printf '{"version":"%s"}' "$(cat "$W/health")";; *) cp "$W/$(basename "$url")" "$out";; esac
S

ASSET="print-bridge-9.9.9-linux-$(dpkg --print-architecture).tar.gz"
mkdir "$W/pkg"
echo NOWA-BINARKA > "$W/pkg/print-bridge"
echo NOWY-BACKEND > "$W/pkg/lpdpaced"
cp "$SRC/update-bridge.sh" "$W/pkg/"
tar -czf "$W/$ASSET" -C "$W/pkg" .
(cd "$W" && sha256sum "$ASSET" > "$ASSET.sha256")

# Instalacja sprzed v0.9.2: cały katalog należy do print-bridge.
legacy() {
  rm -rf "$DIR" /victim; : > "$W/systemctl.log"
  mkdir -p "$DIR/data"
  echo STARA-BINARKA > "$DIR/print-bridge"
  echo '{"listen_port": 9443, "idempotency_db": "data/idempotency.db"}' > "$DIR/config.json"
  chmod 600 "$DIR/config.json"
  echo baza > "$DIR/data/idempotency.db"
  chown -R print-bridge:print-bridge "$DIR"
  echo STARY-BACKEND > "$BACKEND"
  echo PLIK-ROOTA > /victim; chmod 600 /victim
  echo 9.9.9 > "$W/health"
}
update() { bash "$SRC/update-bridge.sh" v9.9.9 > "$W/out" 2>&1; RC=$?; }
untouched() { content_is "$DIR/print-bridge" STARA-BINARKA && ! grep -q '^stop' "$W/systemctl.log"; }
hardened() {
  check "katalog roota" owner_is "$DIR" "root:root 755"
  check "binarka roota" owner_is "$DIR/print-bridge" "root:root 755"
  check "config: czyta grupa agenta" owner_is "$DIR/config.json" "root:print-bridge 640"
  check "data/ agenta" owner_is "$DIR/data/idempotency.db" "print-bridge:print-bridge 644"
  check "agent czyta config" runuser -u print-bridge -- test -r "$DIR/config.json"
  check "agent pisze do data/" runuser -u print-bridge -- touch "$DIR/data/x"
  check "agent nie podmieni binarki" as_agent_fails mv "$DIR/print-bridge" "$DIR/y"
  check "agent nie podstawi .bak" as_agent_fails ln -s /victim "$DIR/print-bridge.bak"
}

echo "== udana aktualizacja"
legacy; update
check "exit 0" [ "$RC" = 0 ]
check "nowa binarka" content_is "$DIR/print-bridge" NOWA-BINARKA
check "nowy backend" content_is "$BACKEND" NOWY-BACKEND
check "bez kopii zapasowych" [ -z "$(ls "$DIR"/*.bak 2>/dev/null)" ]
hardened

echo "== podstawiony print-bridge.bak"
legacy; runuser -u print-bridge -- ln -s /victim "$DIR/print-bridge.bak"; update
check "exit 0" [ "$RC" = 0 ]
check "plik roota nietknięty" content_is /victim PLIK-ROOTA

for f in print-bridge config.json data data/update.log; do
  echo "== $f jako symlink: odmowa przed zmianami"
  legacy
  [ -e "$DIR/$f" ] && mv "$DIR/$f" "$DIR/orig"
  ln -s /victim "$DIR/$f"; update
  check "exit != 0" [ "$RC" != 0 ]
  check "plik roota nietknięty" owner_is /victim "root:root 600"
  check "serwis nie zatrzymany" [ -z "$(grep '^stop' "$W/systemctl.log")" ]
done

echo "== nieudana weryfikacja: rollback"
legacy; echo 0.0.1 > "$W/health"; update
check "exit != 0" [ "$RC" != 0 ]
check "stara binarka" content_is "$DIR/print-bridge" STARA-BINARKA
check "stary backend" content_is "$BACKEND" STARY-BACKEND
check "backend roota" owner_is "$BACKEND" "root:root 755"
check "serwis wznowiony" grep -q '^restart' "$W/systemctl.log"
hardened

echo "== baza poza data/: odmowa przed zmianami"
for path in idempotency.db data/../idempotency.db "$DIR/idempotency.db"; do
  legacy; echo "{\"listen_port\": 9443, \"idempotency_db\": \"$path\"}" > "$DIR/config.json"; update
  check "$path: exit != 0" [ "$RC" != 0 ]
  check "$path: nic nie zmienione" untouched
  check "$path: katalog nadal agenta" owner_is "$DIR" "print-bridge:print-bridge 755"
done

echo "== instalator: ponowna instalacja z bazą poza data/ albo dowiązaniem"
install_again() { (cd "$SRC" && bash ./install-debian.sh 10.0.0.9 q 10.0.0.0/8) > "$W/out" 2>&1; RC=$?; }
for f in apt-get lpadmin; do stub "$f" <<'S'
#!/bin/sh
echo "zmiana: $0" >> "$W/systemctl.log"
S
done
legacy; echo '{"idempotency_db": "idempotency.db"}' > "$DIR/config.json"; install_again
check "zła ścieżka: exit != 0" [ "$RC" != 0 ]
check "zła ścieżka: nic nie uruchomione" [ ! -s "$W/systemctl.log" ]
check "zła ścieżka: katalog nadal agenta" owner_is "$DIR" "print-bridge:print-bridge 755"
legacy; mv "$DIR/config.json" "$DIR/orig"; ln -s /victim "$DIR/config.json"; install_again
check "dowiązanie: exit != 0" [ "$RC" != 0 ]
check "dowiązanie: nic nie uruchomione" [ ! -s "$W/systemctl.log" ]
check "dowiązanie: plik roota nietknięty" owner_is /victim "root:root 600"

echo "== instalator: dowiązanie podstawione w trakcie apt-get"
cp "$SRC/install-debian.sh" "$SRC/print-bridge.service" "$SRC/config.json.template" "$W/pkg/"
for f in lpadmin cupsenable cupsaccept ufw; do stub "$f" <<'S'
#!/bin/sh
S
done
stub apt-get <<'S'
#!/bin/sh
[ "$1" = install ] || exit 0
cd /opt/print-bridge && runuser -u print-bridge -- sh -c "mv $PLANT orig && ln -s $TARGET $PLANT"
S
mkdir -p /etc/systemd/system # brak w minimalnym obrazie; bez tego instalator pada wcześniej
mkdir -m 700 /victim-dir
for f in config.json data; do
  export PLANT="$f" TARGET=/victim
  [ "$f" = data ] && TARGET=/victim-dir
  legacy; (cd "$W/pkg" && bash ./install-debian.sh 10.0.0.9 q 10.0.0.0/8) > "$W/out" 2>&1; RC=$?
  check "$f: podstawione" [ -L "$DIR/$f" ]
  check "$f: odmowa z powodu dowiązania" grep -q "$DIR/$f jest dowiązaniem" "$W/out"
  check "$f: exit != 0" [ "$RC" != 0 ]
  check "$f: plik roota nietknięty" owner_is /victim "root:root 600"
  check "$f: katalog roota nietknięty" owner_is /victim-dir "root:root 700"
done

echo; [ "$FAILS" = 0 ] && echo "OK" || { echo "FAILS=$FAILS; ostatnie wyjście:"; tail -5 "$W/out"; exit 1; }
