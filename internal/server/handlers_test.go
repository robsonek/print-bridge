package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/print-bridge/internal/apierr"
	"github.com/robsonek/print-bridge/internal/printer"
)

type fakePrinter struct {
	res printer.Result
	err *apierr.Error

	// Counters for idempotency regression tests.
	submitCalls atomic.Int32
	resumeCalls atomic.Int32

	// #27: capture whether the context handed to Print/ResumeJob carries an
	// upper-bound deadline (server-side time budget), so a hung lp/JobState can
	// never pin the operation past the configured budget.
	mu             sync.Mutex
	printHadDDL    bool
	resumeHadDDL   bool
	printDeadline  time.Time
	resumeDeadline time.Time
}

func (f *fakePrinter) Print(ctx context.Context, _ []byte, _ int, _ func(printer.Result)) (printer.Result, *apierr.Error) {
	f.submitCalls.Add(1)
	dl, ok := ctx.Deadline()
	f.mu.Lock()
	f.printHadDDL = ok
	f.printDeadline = dl
	f.mu.Unlock()
	return f.res, f.err
}
func (f *fakePrinter) ResumeJob(ctx context.Context, _ int) (printer.Result, *apierr.Error) {
	f.resumeCalls.Add(1)
	dl, ok := ctx.Deadline()
	f.mu.Lock()
	f.resumeHadDDL = ok
	f.resumeDeadline = dl
	f.mu.Unlock()
	return f.res, f.err
}

type pendingRec struct {
	job   string
	fault string
}

type memStore struct {
	mu       sync.Mutex
	terminal map[string]string
	pending  map[string]pendingRec
	getErr   error // when set, Get returns this error
}

func newMemStore() *memStore {
	return &memStore{terminal: map[string]string{}, pending: map[string]pendingRec{}}
}
func (m *memStore) Get(k string) (StoreRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getErr != nil {
		return StoreRecord{}, false, m.getErr
	}
	if r, ok := m.terminal[k]; ok {
		return StoreRecord{ResponseJSON: r, Terminal: true}, true, nil
	}
	if r, ok := m.pending[k]; ok {
		return StoreRecord{CUPSJobID: r.job, Fault: r.fault, Terminal: false}, true, nil
	}
	return StoreRecord{}, false, nil
}
func (m *memStore) CheckWritable() error { return nil }
func (m *memStore) SavePending(k, job, fault string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending[k] = pendingRec{job: job, fault: fault}
	return nil
}
func (m *memStore) SaveTerminal(k, body string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.terminal[k] = body
	return nil
}
func (m *memStore) getPending(k string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.pending[k]
	return v.job, ok
}

func newHandlers(p PrintService, s Store) *Handlers {
	return &Handlers{
		Printer:        p,
		Store:          s,
		KeyLock:        NewKeyLock(),
		ConfirmTimeout: 90 * time.Second, // #27: server-side upper bound for the print op
		Health:         func(context.Context) (int, any) { return 200, map[string]string{"status": "ok"} },
	}
}

func TestPrintJobNewSuccess(t *testing.T) {
	h := newHandlers(&fakePrinter{res: printer.Result{Status: "printed", CUPSJobID: "7"}}, newMemStore())
	body := `{"label_base64":"XlhBREFUQV5YWg==","copies":1}` // base64("^XADATA^XZ")? not exact, decode-tolerant test
	req := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", "pj:1")
	rec := httptest.NewRecorder()
	h.PrintJobs(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"printed"`) {
		t.Errorf("body = %s", rec.Body.String())
	}
}

func TestPrintJobMissingIdempotencyKey(t *testing.T) {
	h := newHandlers(&fakePrinter{}, newMemStore())
	req := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(`{"label_base64":"QQ=="}`))
	rec := httptest.NewRecorder()
	h.PrintJobs(rec, req)
	if rec.Code != 400 {
		t.Errorf("missing Idempotency-Key => 400, got %d", rec.Code)
	}
}

func TestPrintJobReplaysTerminal(t *testing.T) {
	store := newMemStore()
	store.terminal["pj:9"] = `{"status":"printed","cups_job_id":"42"}`
	called := false
	h := newHandlers(&fakePrinter{res: printer.Result{Status: "SHOULD-NOT-RUN"}}, store)
	_ = called
	req := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(`{"label_base64":"QQ=="}`))
	req.Header.Set("Idempotency-Key", "pj:9")
	rec := httptest.NewRecorder()
	h.PrintJobs(rec, req)
	if !strings.Contains(rec.Body.String(), `"42"`) {
		t.Errorf("must replay stored terminal body, got %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "SHOULD-NOT-RUN") {
		t.Error("terminal key must NOT re-run Print")
	}
}

// Regression (#3,#5): two concurrent requests with the same Idempotency-Key
// must result in exactly ONE Submit (per-key lock + persist-then-resume).
func TestPrintJobConcurrentSameKeySubmitsOnce(t *testing.T) {
	store := newMemStore()
	fp := &fakePrinter{res: printer.Result{Status: "printed", CUPSJobID: "7"}}
	h := newHandlers(fp, store)
	body := `{"label_base64":"XlhBREFUQV5YWg==","copies":1}`

	const n = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			req := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
			req.Header.Set("Idempotency-Key", "pj:race")
			rec := httptest.NewRecorder()
			h.PrintJobs(rec, req)
		}()
	}
	close(start)
	wg.Wait()

	if got := fp.submitCalls.Load(); got != 1 {
		t.Errorf("Submit must run exactly once for one key, got %d (resumes=%d)", got, fp.resumeCalls.Load())
	}
}

// Regression (#4,#11): a post-submit error (e.g. PRINT_TIMEOUT) must still
// persist the cups_job_id so a retry resumes instead of resubmitting.
func TestPrintJobErrorPathSavesPending(t *testing.T) {
	store := newMemStore()
	fp := &fakePrinter{
		res: printer.Result{CUPSJobID: "7"},
		err: apierr.New(apierr.CodePrintTimeout, "did not complete", 503),
	}
	h := newHandlers(fp, store)
	body := `{"label_base64":"XlhBREFUQV5YWg==","copies":1}`
	req := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", "pj:timeout")
	rec := httptest.NewRecorder()
	h.PrintJobs(rec, req)

	if rec.Code != 503 {
		t.Fatalf("PRINT_TIMEOUT must surface as 503, got %d", rec.Code)
	}
	if job, ok := store.getPending("pj:timeout"); !ok || job != "7" {
		t.Errorf("error path must SavePending(key, cups_job_id); pending=%q ok=%v", job, ok)
	}
}

// Regression (#13): Store.Get returning an error must NOT trigger a fresh print;
// return a retryable error so Laravel retries instead of risking a duplicate.
func TestPrintJobGetErrorIsSafeRefusal(t *testing.T) {
	store := newMemStore()
	store.getErr = errors.New("database is locked")
	fp := &fakePrinter{res: printer.Result{Status: "printed", CUPSJobID: "7"}}
	h := newHandlers(fp, store)
	body := `{"label_base64":"XlhBREFUQV5YWg==","copies":1}`
	req := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", "pj:storeerr")
	rec := httptest.NewRecorder()
	h.PrintJobs(rec, req)

	if rec.Code != 503 {
		t.Fatalf("store Get error must yield retryable 503, got %d body=%s", rec.Code, rec.Body.String())
	}
	if fp.submitCalls.Load() != 0 || fp.resumeCalls.Load() != 0 {
		t.Errorf("store error must NOT print: submits=%d resumes=%d", fp.submitCalls.Load(), fp.resumeCalls.Load())
	}
}

// Regression (#13): a pending record with an unusable cups_job_id must refuse
// (retryable) rather than resubmit.
func TestPrintJobPendingUnparsableJobIDRefuses(t *testing.T) {
	store := newMemStore()
	store.pending["pj:corrupt"] = pendingRec{job: "not-a-number"}
	fp := &fakePrinter{res: printer.Result{Status: "printed", CUPSJobID: "7"}}
	h := newHandlers(fp, store)
	body := `{"label_base64":"XlhBREFUQV5YWg==","copies":1}`
	req := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", "pj:corrupt")
	rec := httptest.NewRecorder()
	h.PrintJobs(rec, req)

	if rec.Code != 503 {
		t.Fatalf("unparsable pending cups_job_id must yield retryable 503, got %d", rec.Code)
	}
	if fp.submitCalls.Load() != 0 {
		t.Errorf("must NOT resubmit on corrupt pending record, submits=%d", fp.submitCalls.Load())
	}
}

// Regression: a pending record with a valid cups_job_id resumes (no new Submit).
func TestPrintJobPendingResumes(t *testing.T) {
	store := newMemStore()
	store.pending["pj:resume"] = pendingRec{job: "42"}
	fp := &fakePrinter{res: printer.Result{Status: "printed", CUPSJobID: "42"}}
	h := newHandlers(fp, store)
	body := `{"label_base64":"XlhBREFUQV5YWg==","copies":1}`
	req := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", "pj:resume")
	rec := httptest.NewRecorder()
	h.PrintJobs(rec, req)

	if fp.resumeCalls.Load() != 1 {
		t.Errorf("pending record must ResumeJob once, resumes=%d", fp.resumeCalls.Load())
	}
	if fp.submitCalls.Load() != 0 {
		t.Errorf("pending record must NOT Submit, submits=%d", fp.submitCalls.Load())
	}
}

// Regression (#17): a body exceeding maxBodyBytes must be rejected (400) and must
// NOT reach Print (no Submit). MaxBytesReader makes the JSON decode fail.
func TestPrintJobRejectsOversizedBody(t *testing.T) {
	store := newMemStore()
	fp := &fakePrinter{res: printer.Result{Status: "printed", CUPSJobID: "7"}}
	h := newHandlers(fp, store)

	// Build a JSON body larger than maxBodyBytes (valid JSON shape, huge field).
	big := strings.Repeat("A", maxBodyBytes+1024)
	body := `{"label_base64":"` + big + `"}`
	req := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", "pj:big")
	rec := httptest.NewRecorder()
	h.PrintJobs(rec, req)

	if rec.Code != 400 {
		t.Fatalf("oversized body must yield 400, got %d", rec.Code)
	}
	if fp.submitCalls.Load() != 0 {
		t.Errorf("oversized body must NOT submit, submits=%d", fp.submitCalls.Load())
	}
}

// A body within the limit must still print normally (limit does not break happy path).
func TestPrintJobAcceptsBodyWithinLimit(t *testing.T) {
	store := newMemStore()
	fp := &fakePrinter{res: printer.Result{Status: "printed", CUPSJobID: "7"}}
	h := newHandlers(fp, store)
	body := `{"label_base64":"XlhBREFUQV5YWg==","copies":1}`
	req := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", "pj:small")
	rec := httptest.NewRecorder()
	h.PrintJobs(rec, req)

	if rec.Code != 200 {
		t.Fatalf("in-limit body must succeed, got %d body=%s", rec.Code, rec.Body.String())
	}
}

// Regression (#27): PrintJobs must hand Print a context carrying a server-side
// deadline (ConfirmTimeout budget) so a hung lp/JobState cannot pin the operation
// forever — not merely r.Context() (canceled only on client disconnect).
func TestPrintJobAppliesServerSideDeadline(t *testing.T) {
	store := newMemStore()
	fp := &fakePrinter{res: printer.Result{Status: "printed", CUPSJobID: "7"}}
	h := newHandlers(fp, store)
	body := `{"label_base64":"XlhBREFUQV5YWg==","copies":1}`
	req := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", "pj:deadline")
	rec := httptest.NewRecorder()
	h.PrintJobs(rec, req)

	fp.mu.Lock()
	defer fp.mu.Unlock()
	if !fp.printHadDDL {
		t.Fatal("Print must receive a ctx with a deadline (#27 server-side time budget)")
	}
	// The deadline must be in the future and bounded by ~ConfirmTimeout.
	until := time.Until(fp.printDeadline)
	if until <= 0 {
		t.Errorf("deadline must be in the future, got %v from now", until)
	}
	if until > h.ConfirmTimeout+time.Second {
		t.Errorf("deadline %v exceeds ConfirmTimeout budget %v", until, h.ConfirmTimeout)
	}
}

// Regression (#27): the resume-by-key path must also bound ResumeJob with the
// server-side deadline.
func TestResumeJobAppliesServerSideDeadline(t *testing.T) {
	store := newMemStore()
	store.pending["pj:resumeddl"] = pendingRec{job: "42"}
	fp := &fakePrinter{res: printer.Result{Status: "printed", CUPSJobID: "42"}}
	h := newHandlers(fp, store)
	body := `{"label_base64":"XlhBREFUQV5YWg==","copies":1}`
	req := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", "pj:resumeddl")
	rec := httptest.NewRecorder()
	h.PrintJobs(rec, req)

	fp.mu.Lock()
	defer fp.mu.Unlock()
	if !fp.resumeHadDDL {
		t.Fatal("ResumeJob must receive a ctx with a deadline (#27 server-side time budget)")
	}
}

func TestHealthEndpoint(t *testing.T) {
	h := newHandlers(&fakePrinter{}, newMemStore())
	req := httptest.NewRequest("GET", "/api/v1/health", nil)
	rec := httptest.NewRecorder()
	h.HealthHandler(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "ok") {
		t.Errorf("health = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminPrinterResetHappyPath(t *testing.T) {
	h := &Handlers{
		Resetter: func(ctx context.Context) (printer.ResetOutcome, *apierr.Error) {
			return printer.ResetOutcome{PanelBefore: "Paper Jam", PanelAfter: "Ready", HSOk: true}, nil
		},
	}
	req := httptest.NewRequest("POST", "/api/v1/admin/printer-reset", nil)
	rec := httptest.NewRecorder()
	h.AdminPrinterReset(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"status":"reset_ok"`, `"panel_after":"Ready"`, `"hs_ok":true`, `"panel_before":"Paper Jam"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body %q bez %q", body, want)
		}
	}
}

func TestAdminPrinterResetBusyPropagatesError(t *testing.T) {
	h := &Handlers{
		Resetter: func(ctx context.Context) (printer.ResetOutcome, *apierr.Error) {
			return printer.ResetOutcome{}, apierr.New(apierr.CodePrinterBusy, "druk w toku", 409)
		},
	}
	req := httptest.NewRequest("POST", "/api/v1/admin/printer-reset", nil)
	rec := httptest.NewRecorder()
	h.AdminPrinterReset(rec, req)
	if rec.Code != 409 {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "PRINTER_BUSY") {
		t.Errorf("body %q bez PRINTER_BUSY", rec.Body.String())
	}
}

// Dowód sprzętowy 2026-06-07: po OUT_OF_PAPER print-server ODRZUCIŁ
// zbuforowany format przy załadowaniu medium, a resume zwracał fałszywe
// "printed" (job CUPS completed + drukarka zdrowa). Po faulcie sprzętowym
// retry MUSI zwrócić NIE-retryable PRINT_UNCONFIRMED i NIE wolno mu nawet
// dotykać ResumeJob (zdrowy stan drukarki niczego tu nie dowodzi).
func TestRetryAfterPaperFaultIsUnconfirmedNotPrinted(t *testing.T) {
	fp := &fakePrinter{
		res: printer.Result{CUPSJobID: "3"},
		err: apierr.New(apierr.CodeOutOfPaper, "printer reports media-empty (~HS)", 503),
	}
	st := newMemStore()
	h := newHandlers(fp, st)

	body := `{"label_base64":"XlhBXlha"}` // ^XA^XZ
	req1 := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req1.Header.Set("Idempotency-Key", "jam-1")
	rec1 := httptest.NewRecorder()
	h.PrintJobs(rec1, req1)
	if rec1.Code != 503 || !strings.Contains(rec1.Body.String(), "PRINTER_OUT_OF_PAPER") {
		t.Fatalf("pierwsza odpowiedź = %d %s, want 503 OUT_OF_PAPER", rec1.Code, rec1.Body.String())
	}

	// Retry: nawet gdyby drukarka była teraz zdrowa (fake zwróciłby printed),
	// odpowiedź musi być PRINT_UNCONFIRMED bez wywołania ResumeJob.
	fp.err = nil
	fp.res = printer.Result{Status: "printed", CUPSJobID: "3"}
	req2 := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req2.Header.Set("Idempotency-Key", "jam-1")
	rec2 := httptest.NewRecorder()
	h.PrintJobs(rec2, req2)

	if rec2.Code != http.StatusConflict {
		t.Fatalf("retry po faulcie = %d %s, want 409", rec2.Code, rec2.Body.String())
	}
	for _, want := range []string{"PRINT_UNCONFIRMED", `"original_fault":"PRINTER_OUT_OF_PAPER"`, `"cups_job_id":"3"`} {
		if !strings.Contains(rec2.Body.String(), want) {
			t.Errorf("body %q bez %q", rec2.Body.String(), want)
		}
	}
	if fp.resumeCalls.Load() != 0 {
		t.Errorf("ResumeJob wywołany %d razy — po faulcie nie wolno (fałszywe printed)", fp.resumeCalls.Load())
	}
	if fp.submitCalls.Load() != 1 {
		t.Errorf("Print wywołany %d razy — retry nie może resubmitować (duplikat)", fp.submitCalls.Load())
	}
}

// PRINT_TIMEOUT to NIE fault sprzętowy (etykieta drukuje się dalej) — pending
// bez znacznika, resume działa jak dotąd i może uczciwie potwierdzić printed.
func TestRetryAfterTimeoutStillResumesNormally(t *testing.T) {
	fp := &fakePrinter{
		res: printer.Result{CUPSJobID: "4"},
		err: apierr.New(apierr.CodePrintTimeout, "still draining", 503),
	}
	st := newMemStore()
	h := newHandlers(fp, st)

	body := `{"label_base64":"XlhBXlha"}`
	req1 := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req1.Header.Set("Idempotency-Key", "slow-1")
	rec1 := httptest.NewRecorder()
	h.PrintJobs(rec1, req1)
	if rec1.Code != 503 {
		t.Fatalf("pierwsza odpowiedź = %d, want 503", rec1.Code)
	}

	fp.err = nil
	fp.res = printer.Result{Status: "printed", CUPSJobID: "4"}
	req2 := httptest.NewRequest("POST", "/api/v1/print-jobs", strings.NewReader(body))
	req2.Header.Set("Idempotency-Key", "slow-1")
	rec2 := httptest.NewRecorder()
	h.PrintJobs(rec2, req2)

	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `"printed"`) {
		t.Fatalf("retry po timeout = %d %s, want 200 printed", rec2.Code, rec2.Body.String())
	}
	if fp.resumeCalls.Load() != 1 {
		t.Errorf("ResumeJob = %d wywołań, want 1 (normalny resume)", fp.resumeCalls.Load())
	}
}

// U3 (od v0.8.0): reset dostaje kontekst z budżetem ResetTimeout — inaczej
// patologiczny reset przekraczał WriteTimeout, a klient (PHP retry na
// ConnectionException) wysyłał func=reset ponownie.
func TestAdminPrinterResetAppliesBudget(t *testing.T) {
	var deadline time.Time
	var hasDeadline bool
	h := &Handlers{
		ResetTimeout: 80 * time.Second,
		Resetter: func(ctx context.Context) (printer.ResetOutcome, *apierr.Error) {
			deadline, hasDeadline = ctx.Deadline()
			return printer.ResetOutcome{PanelAfter: "Ready"}, nil
		},
	}
	h.AdminPrinterReset(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/v1/admin/printer-reset", nil))
	if !hasDeadline {
		t.Fatal("Resetter musi dostać ctx z deadline'em (budżet resetu)")
	}
	if until := time.Until(deadline); until <= 0 || until > h.ResetTimeout+time.Second {
		t.Errorf("deadline za %v, want ≤ %v", until, h.ResetTimeout)
	}
}
