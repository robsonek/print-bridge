package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/robsonek/print-bridge/internal/printer"
)

// pollHookPrinter: CUPS i drukarka dla prawdziwego printer.Printer. onPoll
// biegnie przy każdym odpytaniu joba, czyli w oknie między Submit a wynikiem.
type pollHookPrinter struct {
	submits int
	onPoll  func()
	state   int // stan joba; 0 = JobCompleted
}

func (p *pollHookPrinter) Reachable(context.Context) (bool, error)   { return true, nil }
func (p *pollHookPrinter) QueuePaused(context.Context) (bool, error) { return false, nil }
func (p *pollHookPrinter) Submit(context.Context, []byte, int) (int, error) {
	p.submits++
	return 41 + p.submits, nil
}
func (p *pollHookPrinter) JobState(context.Context, int) (int, error) {
	if p.onPoll != nil {
		p.onPoll()
	}
	if p.state != 0 {
		return p.state, nil
	}
	return printer.JobCompleted, nil
}
func (p *pollHookPrinter) HostStatus(context.Context) (printer.HostStatus, bool, error) {
	return printer.HostStatus{}, true, nil
}

func (p *pollHookPrinter) service() *printer.Printer {
	return &printer.Printer{Reach: p, Sub: p, Poll: p, Probe: p, ConfirmTimeoutPolls: 1}
}

func postPrint(h *Handlers, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/print-jobs", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", "pj:1")
	w := httptest.NewRecorder()
	h.PrintJobs(w, req)
	return w
}

// Agent zabity w trakcie potwierdzania (restart, self-update, awaria) musi po
// starcie znać job: bez rekordu retry tym samym kluczem drukuje duplikat.
func TestPrintJobsPersistsJobIDBeforePolling(t *testing.T) {
	store := newMemStore()
	p := &pollHookPrinter{}
	var job string
	var found bool
	p.onPoll = func() { job, found = store.getPending("pj:1") }

	w := postPrint(newHandlers(p.service(), store), `{"label_base64":"XlhBREFUQV5YWg=="}`)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body)
	}
	if !found || job != "42" {
		t.Errorf("rekord w trakcie odpytywania CUPS: job=%q found=%v, want 42/true", job, found)
	}
}

type failingFirstSave struct {
	*memStore
	calls int
}

func (s *failingFirstSave) SavePending(k, job, fault string) error {
	s.calls++
	if s.calls == 1 {
		return errors.New("disk full")
	}
	return s.memStore.SavePending(k, job, fault)
}

// Nieudany wczesny zapis nie przerywa druku (etykieta już poszła do CUPS), a
// zapis po druku próbuje jeszcze raz.
func TestPrintJobsRetriesPendingSaveAfterPrint(t *testing.T) {
	store := &failingFirstSave{memStore: newMemStore()}
	w := postPrint(newHandlers((&pollHookPrinter{}).service(), store), `{"label_base64":"XlhBREFUQV5YWg=="}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body)
	}
	if job, ok := store.getPending("pj:1"); !ok || job != "42" {
		t.Errorf("po druku: job=%q ok=%v, want 42/true", job, ok)
	}
}

func TestPrintJobsLimitsCopies(t *testing.T) {
	for _, c := range []struct{ copies, status, submits int }{
		{10, http.StatusOK, 1},
		{11, http.StatusBadRequest, 0},
		{1 << 60, http.StatusBadRequest, 0}, // bez limitu: panika bytes.Repeat
	} {
		p := &pollHookPrinter{}
		w := postPrint(newHandlers(p.service(), newMemStore()),
			`{"label_base64":"XlhBREFUQV5YWg==","copies":`+strconv.Itoa(c.copies)+`}`)
		if w.Code != c.status || p.submits != c.submits {
			t.Errorf("copies=%d: status=%d submits=%d, want %d/%d; body %s", c.copies, w.Code, p.submits, c.status, c.submits, w.Body)
		}
		if c.status == http.StatusBadRequest && !strings.Contains(w.Body.String(), `"INVALID_REQUEST"`) {
			t.Errorf("copies=%d: body %s, want INVALID_REQUEST", c.copies, w.Body)
		}
	}
}
