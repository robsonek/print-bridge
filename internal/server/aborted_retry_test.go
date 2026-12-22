package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/robsonek/print-bridge/internal/printer"
)

// Job przerwany przez CUPS jest zakończony: wznawianie go w kółko dawało 503 bez
// końca. Nie wiadomo, ile etykiet wyszło, więc po pierwszym 503 decyduje człowiek.
func TestRetryAfterAbortedJobIsUnconfirmed(t *testing.T) {
	p := &pollHookPrinter{state: printer.JobAborted}
	h := newHandlers(p.service(), newMemStore())
	body := `{"label_base64":"XlhBREFUQV5YWg=="}`

	if w := postPrint(h, body); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"CUPS_UNAVAILABLE"`) {
		t.Fatalf("pierwsza odpowiedź = %d %s, want 503 CUPS_UNAVAILABLE", w.Code, w.Body)
	}
	w := postPrint(h, body)
	if w.Code != http.StatusConflict {
		t.Fatalf("retry = %d %s, want 409", w.Code, w.Body)
	}
	for _, want := range []string{`"PRINT_UNCONFIRMED"`, `"original_fault":"CUPS_UNAVAILABLE"`, `"cups_job_id":"42"`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("retry body %s, brak %s", w.Body, want)
		}
	}
	if p.submits != 1 {
		t.Errorf("submits = %d, want 1", p.submits)
	}
}
