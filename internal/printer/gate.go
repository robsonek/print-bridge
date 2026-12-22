package printer

import (
	"context"
	"sync"
)

// ActivityGate rozdziela druk i reset print-servera. Panel pokazuje Printing
// dopiero, gdy silnik ruszy, więc samo status.cgi nie widzi joba, który właśnie
// wchodzi. Druki biegną równolegle; reset wstrzymuje nowe do swojego końca.
// Metody działają na nil (testy bez bramki).
type ActivityGate struct {
	mu     sync.Mutex
	prints int
	reset  chan struct{} // != nil: reset trwa; zamykany na jego końcu
}

// beginPrint czeka na koniec resetu; false = ctx skończył się wcześniej.
func (g *ActivityGate) beginPrint(ctx context.Context) bool {
	if g == nil {
		return true
	}
	for {
		g.mu.Lock()
		wait := g.reset
		if wait == nil {
			g.prints++
			g.mu.Unlock()
			return true
		}
		g.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return false
		}
	}
}

func (g *ActivityGate) endPrint() {
	if g != nil {
		g.mu.Lock()
		g.prints--
		g.mu.Unlock()
	}
}

// beginReset wstrzymuje nowe druki i mówi, czy jakiś jest w toku. Resety są
// serializowane przez PrinterResetter.
func (g *ActivityGate) beginReset() (printing bool, end func()) {
	if g == nil {
		return false, func() {}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	done := make(chan struct{})
	g.reset = done
	return g.prints > 0, func() {
		g.mu.Lock()
		g.reset = nil
		g.mu.Unlock()
		close(done)
	}
}
