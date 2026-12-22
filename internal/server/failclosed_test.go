package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/print-bridge/internal/printer"
)

const zplBody = `{"label_base64":"XlhBREFUQV5YWg=="}`

// brokenStore: odczyt działa, zapis pada (pełny dysk) od failFrom-tego wywołania.
type brokenStore struct {
	*memStore
	calls, failFrom int
}

func (s *brokenStore) SavePending(k, job, fault string) error {
	if s.calls++; s.failFrom > 0 && s.calls >= s.failFrom {
		return errors.New("disk full")
	}
	return s.memStore.SavePending(k, job, fault)
}

// Job poszedł do CUPS, a zapis padł: retry musi go wznowić, nie wysłać drugi raz.
func TestRetryAfterFailedSaveDoesNotResubmit(t *testing.T) {
	p := &pollHookPrinter{state: printer.JobProcessing}
	h := newHandlers(p.service(), &brokenStore{memStore: newMemStore(), failFrom: 1})
	for i := 0; i < 2; i++ {
		if w := postPrint(h, zplBody); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("próba %d: %d %s", i+1, w.Code, w.Body)
		}
	}
	if p.submits != 1 {
		t.Errorf("submits = %d, want 1 (duplikat)", p.submits)
	}
}

// Pierwszy zapis się udał, dopisanie faultu już nie: retry nie może uznać joba
// za zwykły pending. Gdy zapis znów działa, fault trafia do bazy.
func TestFaultSurvivesFailedSave(t *testing.T) {
	p := &pollHookPrinter{state: printer.JobAborted}
	s := &brokenStore{memStore: newMemStore(), failFrom: 2}
	h := newHandlers(p.service(), s)
	postPrint(h, zplBody)
	if w := postPrint(h, zplBody); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "PRINT_UNCONFIRMED") {
		t.Fatalf("retry = %d %s, want 409 PRINT_UNCONFIRMED", w.Code, w.Body)
	}
	s.failFrom = 0
	postPrint(h, zplBody)
	if r, _, _ := s.memStore.Get("pj:1"); r.Fault == "" {
		t.Error("po powrocie zapisu fault nie trafił do bazy")
	}
}

// Czekanie na żądanie z tym samym kluczem mieści się w budżecie odpowiedzi.
func TestKeyLockWaitIsBounded(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	p := &pollHookPrinter{onPoll: func() { close(entered); <-release }}
	h := newHandlers(p.service(), newMemStore())
	h.ConfirmTimeout = 100 * time.Millisecond
	first := make(chan struct{})
	go func() { defer close(first); postPrint(h, zplBody) }()
	<-entered
	got := make(chan int, 1)
	go func() { got <- postPrint(h, zplBody).Code }()
	select {
	case code := <-got:
		if code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", code)
		}
	case <-time.After(2 * time.Second):
		t.Error("drugie żądanie wisi na blokadzie klucza mimo budżetu 100 ms")
	}
	close(release)
	<-first
}

// Zapis pending padł, ale końcowy się udał: powtórka oddaje zapisany wynik,
// a nie stary rekord z pamięci.
func TestTerminalSaveClearsUnsavedRecord(t *testing.T) {
	p := &pollHookPrinter{state: printer.JobCompleted}
	s := &brokenStore{memStore: newMemStore(), failFrom: 1}
	h := newHandlers(p.service(), s)
	postPrint(h, zplBody)
	s.failFrom = 0
	p.state = printer.JobAborted // powtórka nie może już pytać CUPS
	if w := postPrint(h, zplBody); w.Code != http.StatusOK {
		t.Errorf("powtórka = %d %s, want 200 z zapisanym wynikiem", w.Code, w.Body)
	}
	if p.submits != 1 {
		t.Errorf("submits = %d, want 1", p.submits)
	}
}

type readOnlyStore struct{ *memStore }

func (readOnlyStore) CheckWritable() error { return errors.New("readonly database") }

func TestNoPrintWhenStoreNotWritable(t *testing.T) {
	p := &pollHookPrinter{state: printer.JobCompleted}
	w := postPrint(newHandlers(p.service(), readOnlyStore{newMemStore()}), zplBody)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "BRIDGE_RESTARTING") || p.submits != 0 {
		t.Errorf("%d %s submits=%d, want 503 BRIDGE_RESTARTING bez druku", w.Code, w.Body, p.submits)
	}
}

// Rekord w pamięci wygasa po tym samym czasie co wiersz w bazie.
func TestUnsavedRecordExpires(t *testing.T) {
	h := newHandlers((&pollHookPrinter{}).service(), &brokenStore{memStore: newMemStore(), failFrom: 1})
	h.UnsavedTTL = time.Hour
	h.unsaved.put("k", StoreRecord{CUPSJobID: "7"})
	if _, ok, _ := h.lookup("k"); !ok {
		t.Fatal("świeży rekord zniknął")
	}
	e := h.unsaved.m["k"]
	e.at = e.at.Add(-2 * time.Hour)
	h.unsaved.m["k"] = e
	h.unsaved.put("k", StoreRecord{CUPSJobID: "7", Fault: "X"}) // dopisanie faultu nie odmładza
	if _, ok, _ := h.lookup("k"); ok {
		t.Error("rekord starszy niż TTL nadal obowiązuje")
	}
}
