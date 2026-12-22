# print-bridge

Agent druku etykiet termicznych (Go) dla Xprinter XP-423B przez CUPS. Companion
dla `the marketplace orchestrator`. Przyjmuje ZPL (passthrough) lub PDF
(render→ZPL `^GFA` z kompresją RLE; guard MediaBox odrzuca PDF-y szersze niż
rolka — sprawdzana KAŻDA strona, nie tylko pierwsza), drukuje przez raw queue
CUPS z własnym backendem `lpdpaced`, potwierdza FIZYCZNE zakończenie druku
przez ZPL `~HS`.

## Endpointy
- `POST /api/v1/print-jobs` — `X-Print-Token` + `Idempotency-Key`; body
  `{label_base64|pdf_base64, copies, format?, external_reference?}`.
  `copies` najwyżej 10 (od v0.9.1); `format` i `external_reference` są przyjmowane, ale ignorowane (format agent rozpoznaje sam).
  `status:"printed"` = ostatnia etykieta fizycznie wyszła (drain-poll `~HS`;
  drukarka bez zrozumiałego `~HS` — best-effort po samym CUPS,
  `docs/error-contract.md` §4);
  retry z tym samym kluczem wznawia istniejący job (zero duplikatów).
  **Wyjątek:** po faulcie sprzętowym (np. brak papieru) albo zadaniu
  przerwanym przez CUPS (od v0.9.2) fizyczny wynik joba
  jest nieobserwowalny — retry zwraca `PRINT_UNCONFIRMED` (409, nie-retryable)
  i wymaga decyzji człowieka: potwierdź albo dodrukuj NOWYM kluczem
  (`docs/error-contract.md` §4; pełny kontrakt HTTP: kody, `details`, kształty
  sukcesu — tamże).
- `GET  /api/v1/health` — drukarka/CUPS/`~HS`: m.in. `head_open`, `paper_out`,
  `paused`, `queued_formats`, `batch_remaining`, `host_status`/`host_status_2`,
  `watchdog_auto_resets` (200 ok / 503 degraded; pola: `docs/error-contract.md`
  §1.2).
- `POST /api/v1/admin/printer-reset` — „wymieniłem papier — wznów": odwiesza
  latched `Paper Jam` i zawieszony responder 9100 (`function.cgi?func=reset`),
  zbuforowany job dokańcza się; 409 `PRINTER_BUSY` gdy trwa druk —
  `Retryable()` w Go, ale klient ponawia RĘCZNIE, po zakończeniu batcha
  (reset ma skutek fizyczny; `docs/error-contract.md` §3). Od v0.8.0 reset ma
  budżet czasu (domyślnie 80 s, poniżej `WriteTimeout`): po nim 503
  `PRINT_TIMEOUT` z `details.reset_sent` zamiast zerwanego połączenia.
- `POST /api/v1/admin/update` — self-update do tagu release (sudo → transient
  unit systemd; log: `data/update.log`). Od v0.5.3 fail-safe: backup binarki
  przed stopem + trap EXIT przywracający ją i restartujący serwis przy KAŻDEJ
  porażce po stopie (nieudany install, binarka padająca na starcie — fast-fail
  na `systemctl is-failed` — albo timeout weryfikacji); od v0.5.4 weryfikacja
  `/health` czyta pole `"version"` także przy 503 degraded (drukarka offline
  w oknie update'u nie cofa dobrej binarki). Od v0.8.0: tag tylko z `v`
  (`0.7.0` → 422), jedna aktualizacja instancji naraz (lock
  `data/update.lock` trzymany przez updater → 409 `UPDATE_IN_PROGRESS`, także
  po restarcie agenta; update innej instancji czeka na lock hosta), a błąd
  startu updatera po stronie agenta → 500 `UPDATE_FAILED` z `details.reason`
  (`docs/error-contract.md` §1.4, §2.3).

## Specyfika sprzętu (XP-423B, zmierzone na żywo)
- Print-server (10/100, Ethernut) gubi pakiety przy wysyłce >40-60 KB/s z GbE
  Linuxa — backend `lpdpaced` sączy dane ~20 KB/s
  (device-uri `lpdpaced://<ip>/lp?rate=20000`); bez tego multi-label job
  wlecze się 30-50 s („druga etykieta po minucie"). Błędy sieciowe przed
  końcem pierwszej etykiety → `CUPS_BACKEND_RETRY`; później (od v0.9.2) →
  `CUPS_BACKEND_CANCEL`, bo silnik drukuje w trakcie odbioru i ponowienie dałoby
  duplikat (retry w API: `PRINT_UNCONFIRMED`); błędy trwałe (pusty/nieczytelny spool) → `CUPS_BACKEND_CANCEL`,
  żeby error-policy nie zatrzymała kolejki ani nie zapętliła joba.
- Pole [8] linii 2 `~HS`: w trakcie druku flaga batcha (0/1, sygnał „ostatnia
  etykieta wyszła"), po boocie/cyklu głowicy wyciek licznika mediów z NVRAM —
  stąd guard wiarygodności `<10000`.
- Watchdog (tick 60 s) auto-resetuje zawieszony responder `~HS` (3 kolejne
  erry transportu + TCP żywe + panel `Ready`; rate-limit 15 min).
- Gałki ciemności (`^MD`, `~SD`, panelowa density — także po power-cycle) są
  MARTWE na tym firmware; działa za to `^PR` (prędkość → ciepło na punkt):
  produkcyjnie `^PR2` dla pełnego krycia kodów kreskowych. Część ramek w PDF-ach
  przewoźników jest rysowana jaśniejszą szarością (luma 166/183) — `render_threshold`
  domyślnie **190** (kod + `config.json.template`), żeby się drukowały; niżej
  (np. 160) gubi te kreski.

Pełne wyniki pomiarów: `docs/hardware-spike-findings.md`.

## Build
`CGO_ENABLED=0 go build ./cmd/print-bridge ./cmd/lpdpaced`

## Deploy (Debian 13)
`sudo ./install-debian.sh <printer_ip> <queue> <egress_cidr>` — instaluje
agenta (`/opt/print-bridge`, systemd), backend CUPS
(`/usr/lib/cups/backend/lpdpaced`), updater (`/usr/local/sbin/update-bridge.sh`
+ sudoers drop-in dla self-update) i kolejkę `lpdpaced://`. Przy świeżej
instalacji `config.json` jest seedowany automatycznie: `printer_ip` i
`cups_queue` z argumentów + wygenerowany `print_token` (wypisany na końcu —
przekaż go orchestratorowi); ponowna instalacja NIE rusza istniejącego
configu. Config jest walidowany na starcie (m.in. `render_threshold` 0-255 —
wartość spoza zakresu owijała się przez uint8 i drukowała PUSTE etykiety;
`listen_port` 1-65535; od v0.9.1 także `idempotency_ttl_days` i
`confirm_timeout_sec` ≥ 1 oraz `print_token` inny niż placeholder z szablonu). Przed produkcją `ufw allow ssh && ufw enable`.
Aktualizacja ręczna: `sudo update-bridge.sh <tag>`. Patrz `deploy/`.

Uprawnienia (od v0.9.2): `/opt/print-bridge`, binarka i `config.json` należą do roota (`config.json` czyta grupa `print-bridge`), agent pisze tylko do `data/`. **Istniejąca instalacja dostaje te uprawnienia dopiero, gdy uruchomi się nowy skrypt aktualizatora:** pierwszą aktualizację do v0.9.2 wykonuje jeszcze stary, więc po niej uruchom raz jeszcze `sudo update-bridge.sh v0.9.2` (albo tę samą aktualizację z panelu). Baza i certyfikaty muszą leżeć w `data/` albo poza katalogiem instalacji; inaczej aktualizator odmówi przed wprowadzeniem zmian.

## Druga drukarka na tej samej VM

Każda instancja agenta obsługuje jedną drukarkę. Drugą stawiasz osobną instancją
na tym samym Debianie — nie potrzeba nowej VM:

```bash
sudo ./install-debian.sh <ip_drukarki_2> <kolejka_cups_2> <egress_cidr> 2 9444
```

Slug `2` (4. arg) daje katalog `/opt/print-bridge-2`, usługę
`print-bridge-2.service` i config z `"instance": "2"`. Argumenty muszą być
**rozłączne** względem instancji podstawowej:
- **`listen_port`** (5. arg) — wymagany dla nazwanej instancji i **≠ 9443**
  (installer odrzuci kolizję); otwierany w ufw zamiast 9443.
- **`<kolejka_cups_2>`** (2. arg) — osobna kolejka CUPS; installer tworzy ją
  `lpdpaced://<ip_drukarki_2>/lp`, więc IP drugiej drukarki jest w niej zaszyte.
- **`print_token`** — generowany świeżo i wypisany na końcu instalacji (osobny
  od tokenu instancji 1) — przekaż go orchestratorowi.

Współdzielone (bez duplikacji): root-owny `update-bridge.sh` + drop-in sudoers
+ użytkownik `print-bridge`. Self-update przez API
(`POST /api/v1/admin/update`) trafia w tę instancję — wspólny updater wylicza
cel (katalog/usługę/port) ze slugu z config.json. Ręczna aktualizacja nazwanej
instancji: `sudo update-bridge.sh <tag> 2` (slug jako 2. arg; bez niego
aktualizuje się instancja podstawowa). Instancja podstawowa (bez slugu) działa
jak dotąd: `/opt/print-bridge`, `print-bridge.service`, 9443.

Znane środowiskowe: na minimalnym Debianie (bez `colord`) `cups-browsed`
potrafi ZAWIESIĆ cupsd — synchroniczne wywołania D-Bus `CreateProfile`/
`CreateDevice` blokują scheduler po 25 s każde i IPP na :631 przestaje
odpowiadać (`cups_reachable:false` w `/health` mimo `systemctl` „active").
Kolejka agenta jest statyczna, discovery zbędne:
`systemctl disable --now cups-browsed && systemctl restart cups`.

## Wymagania runtime
- CUPS + `cups-client` (raw queue przez backend `lpdpaced`)
- `poppler-utils` (`pdftoppm`/`pdfinfo`) — ścieżka PDF (preferowana dla rynku
  PL: wbudowany font emulacji ZPL nie ma polskich glifów)
- drukarka w emulacji ZPL (CEZD zatrzaskuje język po pierwszym `^XA`)

## Licencja

[MIT](LICENSE)
