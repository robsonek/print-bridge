package main

import (
	"testing"
	"time"
)

// Zamykanie czeka na druk w toku dłużej niż jego budżet, ale kończy się przed
// SIGKILL-em systemd (TimeoutStopSec, domyślnie 90 s), żeby baza została zamknięta.
func TestShutdownBudget(t *testing.T) {
	for _, c := range []struct {
		confirmSec int
		want       time.Duration
	}{
		{30, 87 * time.Second}, // domyślnie: druk ≤ 85 s
		{5, 62 * time.Second},
		{300, 87 * time.Second}, // sufit
	} {
		if got := shutdownBudget(c.confirmSec); got != c.want {
			t.Errorf("shutdownBudget(%d) = %v, want %v", c.confirmSec, got, c.want)
		}
	}
	if s, p := shutdownBudget(30), printBudget(30); s <= p {
		t.Errorf("shutdownBudget %v <= printBudget %v: restart ucina druk w toku", s, p)
	}
}
