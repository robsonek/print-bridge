package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/robsonek/print-bridge/internal/apierr"
	"github.com/robsonek/print-bridge/internal/printer"
	"github.com/robsonek/print-bridge/internal/update"
)

// StoreRecord mirrors idempotency.Record without importing it (decoupling for tests).
type StoreRecord struct {
	ResponseJSON string
	CUPSJobID    string
	Terminal     bool
	Fault        string // kod apierr faultu sprzętowego przy pending ("" = brak)
}

type Store interface {
	Get(key string) (StoreRecord, bool, error)
	CheckWritable() error
	SavePending(key, cupsJobID, fault string) error
	SaveTerminal(key, responseJSON string) error
}

type PrintService interface {
	Print(ctx context.Context, data []byte, copies int, onSubmitted func(printer.Result)) (printer.Result, *apierr.Error)
	ResumeJob(ctx context.Context, jobID int) (printer.Result, *apierr.Error)
}

type Handlers struct {
	Printer PrintService
	Store   Store
	KeyLock *KeyLock
	unsaved unsavedRecords
	// UnsavedTTL = idempotency_ttl_days; 0 = bez wygasania.
	UnsavedTTL time.Duration
	Health     func(context.Context) (int, any)
	Updater    func(tag string) error
	// Resetter wykonuje recovery print-servera (function.cgi?func=reset z
	// guardem "nie w trakcie druku") — patrz printer.PrinterResetter.
	Resetter func(context.Context) (printer.ResetOutcome, *apierr.Error)

	// ConfirmTimeout (#27) is the server-side upper bound for the WHOLE print
	// operation (exec lp + every JobState IPP round-trip + verify), not just the
	// poll loop's iteration count. Without it, exec lp and each JobState inherit
	// only r.Context() (canceled solely on client disconnect/handler return), so a
	// hung cupsd `lp` held open by a non-timing-out client has no upper bound. We
	// derive a child context with this deadline before calling Print/ResumeJob.
	// It MUST exceed the healthy poll loop's real worst case
	// (~ConfirmTimeoutPolls × (ippTimeout + PollInterval)) so a slow-but-healthy
	// print is never cut off into a false PRINT_TIMEOUT; main sizes it accordingly.
	ConfirmTimeout time.Duration

	// ResetTimeout (U3, od v0.8.0): budżet całego resetu drukarki. Musi być
	// mniejszy niż WriteTimeout serwera (z zapasem na dokończenie sondy ~HS),
	// inaczej odpowiedź nie da się już zapisać, klient dostaje zerwane
	// połączenie i — przy retry na ConnectionException — wysyła func=reset
	// ponownie. Po budżecie Resetter zwraca 503 PRINT_TIMEOUT z
	// details.reset_sent. 0 = bez budżetu (tylko kontekst żądania).
	ResetTimeout time.Duration
}

// printContext derives a child of the request context bounded by ConfirmTimeout
// (#27). When ConfirmTimeout is 0 (unset) it falls back to the request context so
// behavior is unchanged. The caller MUST invoke the returned cancel func.
func (h *Handlers) printContext(r *http.Request) (context.Context, context.CancelFunc) {
	if h.ConfirmTimeout <= 0 {
		return context.WithCancel(r.Context())
	}
	return context.WithTimeout(r.Context(), h.ConfirmTimeout)
}

// maxBodyBytes caps the request body for body-reading handlers (#17). A thermal
// label is tens of KB; a merged multi-parcel PDF is a few MB. 20 MB leaves ample
// headroom while preventing a base64-amplification DoS (decoded payload then
// expanded again by poppler -> ZPL) from exhausting a small warehouse VM's RAM.
const maxBodyBytes = 20 << 20 // 20 MB

// maxCopies: kopie to powielony strumień ZPL w pamięci (buildSubmitPayload), więc
// pomyłka klienta zużywałaby RAM i rolkę etykiet, a skrajna wartość kończyła się
// paniką bytes.Repeat.
const maxCopies = 10

type printJobRequest struct {
	LabelBase64 string `json:"label_base64"`
	PDFBase64   string `json:"pdf_base64"`
	Copies      int    `json:"copies"`
}

func (h *Handlers) PrintJobs(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		writeError(w, apierr.New(apierr.CodeInvalidRequest, "Idempotency-Key header required", http.StatusBadRequest))
		return
	}

	// Per-key lock (#3,#5): serialize the whole Get -> resume/print -> persist
	// flow for concurrent requests sharing this Idempotency-Key, so two parallel
	// requests cannot both fall through to a fresh Submit and double-print.
	//
	// Jeden budżet od wejścia do handlera: WriteTimeout też biegnie od początku
	// żądania, więc czekanie na blokadę i odczyt body muszą się w nim mieścić.
	ctx, cancel := h.printContext(r)
	defer cancel()
	unlock, ok := h.KeyLock.Lock(ctx, key)
	if !ok {
		writeError(w, apierr.New(apierr.CodePrintTimeout, "another request with this Idempotency-Key is still in progress; retry", http.StatusServiceUnavailable))
		return
	}
	defer unlock()

	// Resume-by-key. Distinguish store-error (#13: must NOT print, refuse and let
	// the caller retry) from a genuine miss (safe to do a fresh print).
	rec, found, err := h.lookup(key)
	if err != nil {
		log.Printf("idempotency Get failed for key %q: %v", key, err)
		// Pending row may already carry a submitted job; a fresh print could
		// duplicate it. Retryable so Laravel re-tries instead of resubmitting.
		writeError(w, apierr.New(apierr.CodeBridgeRestarting, "idempotency store unavailable, retry", http.StatusServiceUnavailable))
		return
	}
	if found {
		if rec.Terminal {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(rec.ResponseJSON))
			return
		}
		// Resume-po-faulcie sprzętowym: fizyczny wynik joba jest
		// NIEOBSERWOWALNY (dowód na sprzęcie 2026-06-07: po paper-out
		// print-server ODRZUCIŁ zbuforowany format przy załadowaniu medium —
		// flaga batcha 1->0 bez druku; w innych gałęziach recovery ten sam
		// sygnał oznacza wydrukowanie). Zwykły resume zwróciłby fałszywe
		// "printed" (zdrowa, niedrenująca drukarka). Jedyną wyrocznią jest
		// człowiek: zwróć NIE-retryable PRINT_UNCONFIRMED — UI każe
		// potwierdzić wydruk albo dodrukować NOWYM kluczem.
		if rec.Fault != "" {
			writeError(w, apierr.New(apierr.CodePrintUnconfirmed,
				"job przerwany faultem sprzętowym — fizyczny wynik niepotwierdzalny; potwierdź wydruk albo dodrukuj nowym Idempotency-Key", http.StatusConflict).
				WithDetail("original_fault", rec.Fault).
				WithDetail("cups_job_id", rec.CUPSJobID))
			return
		}
		// Pending: a job was already submitted to CUPS for this key. Resume it
		// instead of resubmitting. If the stored job id is missing/unparsable
		// (corruption — unreachable in normal flow), refuse with a retryable
		// error rather than risk a duplicate print (#13).
		jobID, cerr := strconv.Atoi(rec.CUPSJobID)
		if rec.CUPSJobID == "" || cerr != nil {
			log.Printf("pending record with unusable cups_job_id for key %q: %q", key, rec.CUPSJobID)
			writeError(w, apierr.New(apierr.CodeBridgeRestarting, "pending job has no resumable cups_job_id", http.StatusServiceUnavailable))
			return
		}
		res, perr := h.Printer.ResumeJob(ctx, jobID)
		h.persistPending(key, res, perr)
		h.finish(w, key, res, perr)
		return
	}

	// #17: cap the body BEFORE decoding (only reached on the fresh-print path; the
	// resume-by-key branch above never reads the body). MaxBytesReader makes Decode
	// fail once the limit is exceeded, which the existing error branch maps to 400.
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var req printJobRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, apierr.New(apierr.CodeInvalidRequest, "invalid JSON body", http.StatusBadRequest))
		return
	}
	b64 := req.LabelBase64
	if b64 == "" {
		b64 = req.PDFBase64
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(data) == 0 {
		writeError(w, apierr.New(apierr.CodeInvalidRequest, "label_base64/pdf_base64 missing or not base64", http.StatusBadRequest))
		return
	}
	copies := req.Copies
	if copies < 1 {
		copies = 1
	}
	if copies > maxCopies {
		writeError(w, apierr.New(apierr.CodeInvalidRequest, "copies exceeds the limit of "+strconv.Itoa(maxCopies), http.StatusBadRequest))
		return
	}

	// Bez działającego zapisu nie drukujemy: po restarcie nic nie chroniłoby
	// przed duplikatem.
	if err := h.Store.CheckWritable(); err != nil {
		log.Printf("idempotency store not writable, refusing to print key=%q: %v", key, err)
		writeError(w, apierr.New(apierr.CodeBridgeRestarting, "idempotency store not writable, nothing was printed; retry", http.StatusServiceUnavailable))
		return
	}
	res, perr := h.Printer.Print(ctx, data, copies, func(submitted printer.Result) {
		h.persistPending(key, submitted, nil)
	})
	// Drugi zapis po druku: dopisuje fault (persistPending) i ponawia zapis, gdyby
	// ten po Submit padł. Retry z tym kluczem WZNAWIA job (ResumeJob wyżej), także
	// po błędzie po wysłaniu (#4,#11).
	//
	// ACCEPTED RESIDUAL: a sub-second crash window remains between the lp Submit
	// inside Print() and the onSubmitted SavePending. It cannot be closed without a
	// pre-submit marker (a much larger change).
	h.persistPending(key, res, perr)
	h.finish(w, key, res, perr)
}

// persistPending records the CUPS job id for resume-by-key when present. A
// hardware fault that interrupts the job (proven: OUT_OF_PAPER) or a job aborted
// by CUPS (res.Aborted) poisons the record — resume must not claim "printed" for
// it (see the rec.Fault branch).
func (h *Handlers) persistPending(key string, res printer.Result, perr *apierr.Error) {
	if res.CUPSJobID == "" {
		return
	}
	fault := ""
	if perr != nil && (perr.Code == apierr.CodeOutOfPaper || res.Aborted) {
		fault = string(perr.Code)
	}
	if err := h.Store.SavePending(key, res.CUPSJobID, fault); err != nil {
		log.Printf("idempotency SavePending key=%q job=%q failed, kept in memory: %v", key, res.CUPSJobID, err)
		h.unsaved.put(key, StoreRecord{CUPSJobID: res.CUPSJobID, Fault: fault})
		return
	}
	h.unsaved.drop(key)
}

// lookup: rekord z pamięci (zapis do bazy padł) wygrywa z bazą, bo jest nowszy.
// Przy okazji ponawia jego zapis.
func (h *Handlers) lookup(key string) (StoreRecord, bool, error) {
	rec, ok := h.unsaved.get(key, h.UnsavedTTL)
	if !ok {
		return h.Store.Get(key)
	}
	if err := h.Store.SavePending(key, rec.CUPSJobID, rec.Fault); err == nil {
		h.unsaved.drop(key)
	}
	return rec, true, nil
}

// unsavedRecords trzyma rekordy, których baza nie przyjęła, do udanego zapisu.
// Bez nich retry nie znałby wysłanego joba (duplikat) albo faultu (fałszywe printed).
type unsavedRecords struct {
	mu sync.Mutex
	m  map[string]unsavedRecord
}

type unsavedRecord struct {
	StoreRecord
	at time.Time // pierwszy nieudany zapis
}

func (u *unsavedRecords) get(key string, ttl time.Duration) (StoreRecord, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	r, ok := u.m[key]
	if ok && ttl > 0 && time.Since(r.at) > ttl {
		delete(u.m, key)
		return StoreRecord{}, false
	}
	return r.StoreRecord, ok
}

func (u *unsavedRecords) put(key string, r StoreRecord) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.m == nil {
		u.m = map[string]unsavedRecord{}
	}
	at := time.Now()
	if old, ok := u.m[key]; ok {
		at = old.at
	}
	u.m[key] = unsavedRecord{StoreRecord: r, at: at}
}

func (u *unsavedRecords) drop(key string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.m, key)
}

func (h *Handlers) finish(w http.ResponseWriter, key string, res printer.Result, perr *apierr.Error) {
	if perr != nil {
		writeError(w, perr)
		return
	}
	body, _ := json.Marshal(res)
	// Log (don't fail) a SaveTerminal error (#25): the physical print already
	// succeeded; a retry will resume the (completed) job and replay rather than
	// reprint, so returning success here is correct.
	if err := h.Store.SaveTerminal(key, string(body)); err != nil {
		log.Printf("idempotency SaveTerminal key=%q failed: %v", key, err)
	} else {
		h.unsaved.drop(key)
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handlers) HealthHandler(w http.ResponseWriter, r *http.Request) {
	status, body := h.Health(r.Context())
	writeJSON(w, status, body)
}

type updateRequest struct {
	Tag string `json:"tag"`
}

// AdminPrinterReset is the explicit "wymieniłem papier — wznów" action for
// the Laravel UI / support: clears latched faults (Paper Jam) and a wedged
// 9100 responder; a buffered pending job resumes after the reset.
func (h *Handlers) AdminPrinterReset(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithCancel(r.Context())
	if h.ResetTimeout > 0 {
		ctx, cancel = context.WithTimeout(r.Context(), h.ResetTimeout)
	}
	defer cancel()
	out, e := h.Resetter(ctx)
	if e != nil {
		writeError(w, e)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":       "reset_ok",
		"panel_before": out.PanelBefore,
		"panel_after":  out.PanelAfter,
		"hs_ok":        out.HSOk,
	})
}

func (h *Handlers) AdminUpdate(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes) // #17: DoS guard
	var req updateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, apierr.New(apierr.CodeInvalidRequest, "invalid JSON", http.StatusBadRequest))
		return
	}
	if err := h.Updater(req.Tag); err != nil {
		writeError(w, updateError(err))
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "updating", "tag": req.Tag})
}

// updateFailedMessages: stałe teksty UPDATE_FAILED per details.reason. Do
// v0.7.0 błąd agenta szedł jako 422 INVALID_REQUEST z err.Error() — z lokalną
// ścieżką instalacji w message. Szczegół trafia teraz tylko do logu agenta.
var updateFailedMessages = map[string]string{
	update.ReasonLogUnavailable:  "nie można otworzyć logu aktualizatora — aktualizacja nie wystartowała (szczegóły w logu agenta)",
	update.ReasonLockUnavailable: "nie można sprawdzić blokady aktualizacji — aktualizacja nie wystartowała (szczegóły w logu agenta)",
	update.ReasonSpawnFailed:     "nie można uruchomić aktualizatora — aktualizacja nie wystartowała (szczegóły w logu agenta)",
}

// updateError mapuje błąd Updatera na kopertę (U1/U2/U5, od v0.8.0): błąd
// wejścia → 422 INVALID_REQUEST, aktualizacja w toku → 409 UPDATE_IN_PROGRESS,
// wszystko inne (także nieznany błąd) → 500 UPDATE_FAILED z details.reason.
func updateError(err error) *apierr.Error {
	switch {
	// Od v0.9.0 message to tekst SENTINELA, nie err — opakowanie mogłoby
	// nieść tekst spoza stałych (szczegół tylko w logu agenta).
	case errors.Is(err, update.ErrInvalidTag):
		log.Printf("admin/update: rejected: %v", err)
		return apierr.New(apierr.CodeInvalidRequest, update.ErrInvalidTag.Error(), http.StatusUnprocessableEntity)
	case errors.Is(err, update.ErrInvalidInstance):
		log.Printf("admin/update: rejected: %v", err)
		return apierr.New(apierr.CodeInvalidRequest, update.ErrInvalidInstance.Error(), http.StatusUnprocessableEntity)
	case errors.Is(err, update.ErrInProgress):
		return apierr.New(apierr.CodeUpdateInProgress,
			"aktualizacja agenta już trwa (albo właśnie startuje) — poczekaj na jej koniec (health.version) i ponów ręcznie, jeśli trzeba",
			http.StatusConflict)
	}
	reason := update.ReasonSpawnFailed
	var se *update.StartError
	if errors.As(err, &se) {
		if _, known := updateFailedMessages[se.Reason]; known {
			reason = se.Reason
		}
	}
	log.Printf("admin/update: updater not started (reason=%s): %v", reason, err)
	return apierr.New(apierr.CodeUpdateFailed, updateFailedMessages[reason], http.StatusInternalServerError).
		WithDetail("reason", reason)
}
