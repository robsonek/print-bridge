package printer

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robsonek/print-bridge/internal/apierr"
)

const (
	hsLine1OK       = "\x02150,0,0,1219,000,0,0,0,000,0,0,0\x03\r\n"
	hsLine2HeadOpen = "\x02000,0,1,0,0,2,0,0,00000000,1,000\x03\r\n"
)

// hsServer odpowiada na n-te (od 1) połączenie funkcją reply.
func hsServer(t *testing.T, reply func(n int32, c net.Conn)) *HSProbe {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var n atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = c.Read(make([]byte, 8))
				reply(n.Add(1), c)
			}()
		}
	}()
	return &HSProbe{Addr: ln.Addr().String(), Timeout: 5 * time.Second}
}

func printerWithProbe(pr Prober) *Printer {
	p := newPrinter(&fakeBackend{reachable: true, states: []int{JobCompleted}, hsOK: true})
	p.Probe = pr
	p.PollInterval = time.Millisecond
	p.ConfirmTimeoutPolls = 10
	return p
}

// Print-server gubi segmenty, a retransmisja trwa 200 ms i dłużej. Linia 2 (głowica,
// flaga batcha) spóźniona o 400 ms nie może zniknąć z odpowiedzi.
func TestQueryHostStatusWaitsForLateSecondLine(t *testing.T) {
	pr := hsServer(t, func(_ int32, c net.Conn) {
		_, _ = c.Write([]byte(hsLine1OK))
		time.Sleep(400 * time.Millisecond)
		_, _ = c.Write([]byte(hsLine2HeadOpen))
	})
	hs, ok, err := pr.HostStatus(context.Background())
	if err != nil || !ok || !hs.HeadOpen {
		t.Errorf("hs=%+v ok=%v err=%v, want HeadOpen", hs, ok, err)
	}
}

// Sama linia 1 nie mówi nic o głowicy ani batchu: verify pyta ponownie zamiast
// ogłaszać printed.
func TestVerifyRetriesPartialHostStatus(t *testing.T) {
	pr := hsServer(t, func(n int32, c net.Conn) {
		_, _ = c.Write([]byte(hsLine1OK))
		if n > 1 {
			_, _ = c.Write([]byte(hsLine2HeadOpen))
		}
	})
	res, e := printerWithProbe(pr).Print(context.Background(), []byte("^XA^XZ"), 1, nil)
	if e == nil || e.Code != apierr.CodePrinterOffline {
		t.Errorf("res=%+v err=%v, want PRINTER_OFFLINE (głowica otwarta)", res, e)
	}
}

// Dialekt, który zawsze wysyła tylko linię 1, zostaje przy best-effort printed.
func TestVerifyAcceptsSingleLineDialect(t *testing.T) {
	pr := hsServer(t, func(_ int32, c net.Conn) { _, _ = c.Write([]byte(hsLine1OK)) })
	res, e := printerWithProbe(pr).Print(context.Background(), []byte("^XA^XZ"), 1, nil)
	if e != nil || res.Status != "printed" {
		t.Errorf("res=%+v err=%v, want printed", res, e)
	}
}

// Budżet weryfikacji krótszy niż trzy odpowiedzi (mały confirm_timeout_sec albo job
// zakończony tuż przed końcem odpytywania) nie może blokować potwierdzenia na zawsze.
func TestVerifySingleLineDialectWithShortBudget(t *testing.T) {
	pr := hsServer(t, func(_ int32, c net.Conn) { _, _ = c.Write([]byte(hsLine1OK)) })
	p := printerWithProbe(pr)
	p.ConfirmTimeoutPolls = 1
	res, e := p.Print(context.Background(), []byte("^XA^XZ"), 1, nil)
	if e != nil || res.Status != "printed" {
		t.Errorf("res=%+v err=%v, want printed", res, e)
	}
}
