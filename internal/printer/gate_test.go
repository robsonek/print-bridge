package printer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/robsonek/print-bridge/internal/apierr"
)

// Druk wszedł, ale silnik jeszcze nie ruszył: panel mówi Ready, reset i tak odmawia.
func TestResetRefusesWhilePrintIsActive(t *testing.T) {
	g := &ActivityGate{}
	g.beginPrint(context.Background())
	p := &fakePanel{states: []PanelState{ready}}
	r := newResetter(p, &fakeBackend{hsOK: true})
	r.Gate = g
	if _, e := r.Reset(context.Background()); e == nil || !isCode(e, apierr.CodePrinterBusy) || p.resets != 0 {
		t.Fatalf("err=%v resets=%d, want PRINTER_BUSY bez resetu", e, p.resets)
	}
	g.endPrint()
	if _, e := r.Reset(context.Background()); e != nil || p.resets != 1 {
		t.Errorf("po druku: err=%v resets=%d", e, p.resets)
	}
}

// Druk czekający na zaciętym papierze nie może zablokować resetu, który go uwalnia.
func TestResetAllowedWhenActivePrintIsStuckOnFault(t *testing.T) {
	g := &ActivityGate{}
	g.beginPrint(context.Background())
	p := &fakePanel{states: []PanelState{paperJam, ready}}
	r := newResetter(p, &fakeBackend{hsOK: true})
	r.Gate = g
	if _, e := r.Reset(context.Background()); e != nil || p.resets != 1 {
		t.Errorf("err=%v resets=%d, want reset", e, p.resets)
	}
}

func TestPrintWaitsForReset(t *testing.T) {
	be := &fakeBackend{reachable: true, states: []int{JobCompleted}, hsOK: true}
	p := newPrinter(be)
	p.Gate = &ActivityGate{}
	_, end := p.Gate.beginReset()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	res, e := p.Print(ctx, []byte("^XA^XZ"), 1, nil)
	if e == nil || !isCode(e, apierr.CodePrintTimeout) || res.CUPSJobID != "" {
		t.Fatalf("w trakcie resetu: res=%+v err=%v, want PRINT_TIMEOUT bez joba", res, e)
	}

	done := make(chan *apierr.Error, 1)
	go func() { _, e := p.Print(context.Background(), []byte("^XA^XZ"), 1, nil); done <- e }()
	end()
	if e := <-done; e != nil {
		t.Errorf("po resecie: %v", e)
	}
}

// Odmowa z powodu druku nie wysłała nic do drukarki, więc nie zużywa MinGap.
func TestWatchdogRetriesAfterBusyReset(t *testing.T) {
	hs := &fakeBackend{reachable: true, hsErr: errors.New("timeout")}
	w := newWatchdog(hs, &fakePanel{states: []PanelState{ready}}, &fakeResetFn{})
	calls := 0
	w.ResetFn = func(context.Context) (ResetOutcome, error) {
		calls++
		return ResetOutcome{}, apierr.New(apierr.CodePrinterBusy, "busy", 409)
	}
	for i := 0; i < w.FailThreshold+1; i++ {
		w.Tick(context.Background())
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2", calls)
	}
}

func isCode(err error, code apierr.Code) bool {
	var ae *apierr.Error
	return errors.As(err, &ae) && ae.Code == code
}
