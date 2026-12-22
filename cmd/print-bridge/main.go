package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/robsonek/print-bridge/internal/config"
	"github.com/robsonek/print-bridge/internal/idempotency"
	"github.com/robsonek/print-bridge/internal/printer"
	"github.com/robsonek/print-bridge/internal/server"
	"github.com/robsonek/print-bridge/internal/tlsgen"
	"github.com/robsonek/print-bridge/internal/update"
	"github.com/robsonek/print-bridge/internal/version"
)

func main() {
	exeDir := executableDir()
	cfgPath := filepath.Join(exeDir, "config.json")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("config load: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		log.Fatalf("config invalid: %v", err)
	}

	certPath := absUnder(exeDir, cfg.TLSCertPath)
	keyPath := absUnder(exeDir, cfg.TLSKeyPath)
	if err := tlsgen.EnsureCert(certPath, keyPath, certHosts()); err != nil {
		log.Fatalf("tls: %v", err)
	}

	store, err := idempotency.Open(absUnder(exeDir, cfg.IdempotencyDB), cfg.IdempotencyTTLDays)
	if err != nil {
		log.Fatalf("idempotency: %v", err)
	}
	// NOTE: store.Close() is NOT deferred — a deferred close never runs under the
	// SIGTERM the agent actually receives (systemctl stop / self-update). It is
	// called explicitly after graceful shutdown below so the WAL is checkpointed
	// cleanly on the routine restart path (#8).
	go cleanupLoop(store)

	printerAddr := fmt.Sprintf("%s:9100", cfg.PrinterIP)
	cups := printer.NewCUPSClient(cfg.CUPSQueue)
	reach := &printer.SocketReachability{Addr: printerAddr, Timeout: 5 * time.Second, Reasons: cups.PrinterReasons}
	probe := &printer.HSProbe{Addr: printerAddr, Timeout: 5 * time.Second}
	render := printer.NewPDFRenderer(printer.RenderOptions{
		WidthMM:         cfg.LabelWidthMM,
		Threshold:       uint8(cfg.RenderThreshold),
		RenderWidthDots: cfg.RenderWidthDots,
		PrintWidthDots:  cfg.PrintWidthDots,
		Darkness:        cfg.LabelDarkness,
		PrintRate:       cfg.PrintSpeedIPS,
		MarginX:         cfg.MarginXDots,
		MarginY:         cfg.MarginYDots,
	})

	gate := &printer.ActivityGate{} // reset nie wejdzie w druk ani druk w reset
	p := &printer.Printer{
		Gate:  gate,
		Reach: reach, Sub: cups, Poll: cups, Probe: probe, Render: render,
		PollInterval: time.Second, ConfirmTimeoutPolls: cfg.ConfirmTimeoutSec,
	}

	// Recovery print-servera: panel HTTP (status.cgi / function.cgi) jest
	// niezależny od respondera 9100 i działa w każdym trybie języka.
	panel := &printer.WebPanel{BaseURL: fmt.Sprintf("http://%s", cfg.PrinterIP)}
	resetter := &printer.PrinterResetter{Gate: gate, Panel: panel, Probe: probe, PollInterval: 2 * time.Second, MaxPolls: 15}
	// Watchdog: samonaprawa zawieszonego ~HS (sygnatura: transport-erry przy
	// żywym TCP; guardy: Ready-not-Printing, rate-limit) — zaobserwowane i
	// zweryfikowane na sprzęcie 2026-06-07.
	watchdog := &printer.Watchdog{
		Probe: probe, Reach: reach, Panel: panel,
		ResetFn: func(ctx context.Context) (printer.ResetOutcome, error) {
			out, e := resetter.Reset(ctx)
			if e != nil {
				return out, e
			}
			return out, nil
		},
		Interval: time.Minute, FailThreshold: 3, MinGap: 15 * time.Minute,
	}

	// U2 (od v0.8.0): lock i znacznik startu w katalogu danych TEJ instancji —
	// update-bridge.sh używa tych samych ścieżek (update.LockFile/PendingFile).
	updater := &update.Spawner{
		Script:      updaterScript(exeDir),
		LogPath:     absUnder(exeDir, "data/update.log"),
		LockPath:    absUnder(exeDir, update.LockFile),
		PendingPath: absUnder(exeDir, update.PendingFile),
		Instance:    cfg.Instance,
	}

	h := &server.Handlers{
		Printer:  p,
		Store:    server.NewStoreAdapter(store),
		KeyLock:  server.NewKeyLock(),
		Health:   makeHealth(reach, probe, cups, watchdog.Stats),
		Resetter: resetter.Reset,
		Updater: func(tag string) error {
			log.Printf("admin/update: spawning updater tag=%s instance=%q script=%s log=%s", tag, cfg.Instance, updater.Script, updater.LogPath)
			return updater.Start(tag)
		},
		// #27: server-side upper bound for the whole print op (exec lp + every
		// JobState IPP round-trip + verify), so a hung cupsd `lp` held open by a
		// non-timing-out client cannot pin the handler forever. Sized to sit just
		// UNDER the HTTP WriteTimeout (ConfirmTimeoutSec+60) so the handler returns
		// its own clean retryable error before the raw connection is guillotined,
		// while still exceeding the healthy poll loop's nominal ConfirmTimeoutSec
		// (×1s PollInterval) budget so a slow-but-healthy print is never cut off.
		ConfirmTimeout: printBudget(cfg.ConfirmTimeoutSec),
		UnsavedTTL:     time.Duration(cfg.IdempotencyTTLDays) * 24 * time.Hour,
		// U3 (od v0.8.0): reset bez budżetu potrafił trwać ~176 s, dłużej niż
		// WriteTimeout — patrz resetBudget.
		ResetTimeout: resetBudget(cfg.ConfirmTimeoutSec),
	}

	srv := &http.Server{
		Addr:    fmt.Sprintf("0.0.0.0:%d", cfg.ListenPort),
		Handler: server.Router(h, cfg.PrintToken),
		// #18: bounded HTTP timeouts (defense-in-depth on top of the ufw egress-CIDR
		// restriction). ReadHeaderTimeout kills slowloris BEFORE auth/handler runs.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,  // whole request incl. base64 PDF body
		IdleTimeout:       120 * time.Second, // keep-alive reaping
		// WriteTimeout MUST exceed the print confirm budget: PrintJobs long-polls up
		// to ConfirmTimeoutSec (x 1s PollInterval). +60s slack covers render/submit/
		// verify around the loop so a legitimate long print is never cut off.
		WriteTimeout: writeTimeout(cfg.ConfirmTimeoutSec),
	}

	// #8: graceful shutdown. The agent is restarted via SIGTERM (systemctl stop /
	// self-update); without a handler Go exits immediately, no defers run, and a
	// SIGTERM mid-poll leaves no persisted state. Run the server in a goroutine and
	// drain on SIGINT/SIGTERM, then close the store explicitly.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go watchdog.Run(ctx)

	srvErr := make(chan error, 1)
	go func() {
		log.Printf("print-bridge %s listening on %s (queue=%s printer=%s)", version.Version, srv.Addr, cfg.CUPSQueue, printerAddr)
		if err := srv.ListenAndServeTLS(certPath, keyPath); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErr <- err
		}
	}()

	select {
	case err := <-srvErr:
		// Startup/listen failure: close the store before exiting.
		_ = store.Close()
		log.Fatalf("server: %v", err)
	case <-ctx.Done():
		stop() // restore default signal handling so a second signal force-quits
		log.Printf("shutdown signal received, draining in-flight requests...")
	}

	// Give in-flight prints (up to printBudget) time to reach SaveTerminal
	// before the DB closes. srv.Shutdown waits for active handlers without
	// cancelling their contexts, so a confirming print finishes cleanly.
	shutCtx, cancel := context.WithTimeout(context.Background(), shutdownBudget(cfg.ConfirmTimeoutSec))
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		log.Printf("graceful shutdown timed out: %v", err)
	}
	if err := store.Close(); err != nil {
		log.Printf("store close: %v", err)
	}
	log.Printf("print-bridge stopped")
}

// Small interfaces over the concrete probes so makeHealth is unit-testable (#20).
type reachabilityProbe interface {
	Reachable(context.Context) (bool, error)
}

// writeTimeout serwera HTTP — uzasadnienie przy http.Server w main().
func writeTimeout(confirmTimeoutSec int) time.Duration {
	return time.Duration(confirmTimeoutSec+60) * time.Second
}

// resetBudget (U3, od v0.8.0): budżet resetu drukarki = min(WriteTimeout − 10 s,
// 100 s). Najdłuższe przekroczenie budżetu to dokończenie sondy ~HS po Ready
// (ctx działa tylko przy dial, odczyt ≤ ~5,3 s), więc margines 10 s wystarcza,
// by koperta wyszła przed WriteTimeout. Sufit 100 s trzyma reset poniżej
// domyślnego client_timeout klienta (120 s).
func resetBudget(confirmTimeoutSec int) time.Duration {
	return min(writeTimeout(confirmTimeoutSec)-10*time.Second, 100*time.Second)
}

// certHosts: nazwy i adresy tej maszyny, pod którymi klient łączy się z agentem.
// Certyfikat powstaje tylko przy pierwszym starcie; istniejący zostaje bez zmian.
func certHosts() []string {
	hosts := []string{"localhost", "127.0.0.1"}
	if h, err := os.Hostname(); err == nil && h != "" {
		hosts = append(hosts, h)
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		log.Printf("tls: interface addresses unavailable: %v", err)
		return hosts
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.IsGlobalUnicast() {
			hosts = append(hosts, n.IP.String())
		}
	}
	return hosts
}

// printBudget: górny limit całego druku — uzasadnienie przy ConfirmTimeout w main().
func printBudget(confirmTimeoutSec int) time.Duration {
	return time.Duration(confirmTimeoutSec+55) * time.Second
}

// shutdownBudget: druk w toku dostaje cały swój budżet + 2 s na zapis wyniku.
// Sufit 87 s zostawia zapas przed SIGKILL-em systemd (TimeoutStopSec domyślnie
// 90 s), żeby baza zamknęła się czysto; ucięty druk ma już zapisany job id.
func shutdownBudget(confirmTimeoutSec int) time.Duration {
	return min(printBudget(confirmTimeoutSec)+2*time.Second, 87*time.Second)
}

type hostStatusProbe interface {
	HostStatus(context.Context) (printer.HostStatus, bool, error)
}
type cupsReasonsProbe interface {
	PrinterReasons(context.Context) ([]string, error)
}

func makeHealth(reach reachabilityProbe, probe hostStatusProbe, cups cupsReasonsProbe, wdStats func() printer.WatchdogStats) func(context.Context) (int, any) {
	return func(ctx context.Context) (int, any) {
		body := map[string]any{"version": version.Version}
		if wdStats != nil {
			st := wdStats()
			body["watchdog_auto_resets"] = st.AutoResets
			if st.LastAutoReset != "" {
				body["watchdog_last_reset"] = st.LastAutoReset
			}
		}

		online, reachErr := reach.Reachable(ctx)
		body["printer_online"] = online
		if reachErr != nil {
			body["reach_error"] = reachErr.Error()
		}

		hs, ok, hsErr := probe.HostStatus(ctx)
		if ok {
			body["paper_out"] = hs.PaperOut
			body["paused"] = hs.Paused
			// MED #10: head-open żyje w linii 2 ~HS (potwierdzone na sprzęcie);
			// queued_formats pokazuje, czy silnik ma jeszcze formaty w buforze.
			body["head_open"] = hs.HeadOpen
			body["queued_formats"] = hs.QueuedFormats
			// surowa wartość pola [8] linii 2 (odliczanie batcha LUB licznik
			// mediów po cyklu głowicy — patrz hoststatus.go)
			body["batch_remaining"] = hs.BatchRemaining
			body["host_status"] = hs.Raw
			body["host_status_2"] = hs.Raw2
		} else if hsErr != nil {
			// Distinguish a probe transport failure/timeout from "printer doesn't
			// speak ~HS" (alive but unparseable).
			body["host_status"] = "unavailable"
			body["host_status_error"] = hsErr.Error()
		} else {
			body["host_status"] = "unsupported"
		}

		// #20: an IPP TRANSPORT error means cupsd is unreachable -> the real print
		// path (lp -> cupsd) will fail with CUPS_UNAVAILABLE. That is a hard signal
		// (unlike the CONTENT of printer-state-reasons, which is unreliable over a
		// socket:9100 backend), so degrade health on it. Previously a CUPS error was
		// silently ignored and health could report "ok" with cupsd down.
		cupsReachable := true
		if reasons, err := cups.PrinterReasons(ctx); err == nil {
			body["cups_reasons"] = reasons
		} else {
			cupsReachable = false
			body["cups_error"] = err.Error()
		}
		body["cups_reachable"] = cupsReachable

		status := http.StatusOK
		if !online || !cupsReachable || (ok && !hs.Healthy()) {
			status = http.StatusServiceUnavailable
			body["status"] = "degraded"
		} else {
			body["status"] = "ok"
		}
		return status, body
	}
}

type cleaner interface {
	Cleanup(time.Time) (int64, error)
}

func cleanupLoop(store *idempotency.Store) {
	t := time.NewTicker(6 * time.Hour)
	defer t.Stop()
	for range t.C {
		cleanupOnce(store, time.Now())
	}
}

// cleanupOnce logs failures too: a silently failing Cleanup lets the
// idempotency DB grow for years with no trace in the logs.
func cleanupOnce(s cleaner, now time.Time) {
	n, err := s.Cleanup(now)
	switch {
	case err != nil:
		log.Printf("idempotency cleanup error: %v", err)
	case n > 0:
		log.Printf("idempotency cleanup: removed %d expired rows", n)
	}
}

// updaterScript prefers the root-owned system copy (sudoers entry points at
// it; outside /opt so the print-bridge user cannot rewrite a script it can
// sudo). Falls back to a copy next to the binary for dev/manual runs.
func updaterScript(exeDir string) string {
	const system = "/usr/local/sbin/update-bridge.sh"
	if _, err := os.Stat(system); err == nil {
		return system
	}
	return absUnder(exeDir, "update-bridge.sh")
}

func executableDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

func absUnder(base, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(base, p)
}
