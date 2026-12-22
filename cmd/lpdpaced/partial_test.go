package main

import (
	"bufio"
	"io"
	"net"
	"strings"
	"testing"
)

// dropAfterData: print-server LPD, który potwierdza nagłówki, odbiera n bajtów
// danych i zrywa połączenie bez końcowego ACK.
func dropAfterData(t *testing.T, n int) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		for _, delim := range []byte{'\n', '\n', 0, '\n'} { // kolejka, nagłówek cf, cf, nagłówek df
			if _, err := r.ReadBytes(delim); err != nil {
				return
			}
			_, _ = c.Write([]byte{0})
		}
		_, _ = io.CopyN(io.Discard, r, int64(n))
	}()
	return ln.Addr().String()
}

// Silnik drukuje w trakcie odbioru, więc po zerwaniu wolno ponowić cały job tylko
// wtedy, gdy nie wyszła jeszcze żadna kompletna etykieta (^XZ).
func TestInterruptedTransferExitCode(t *testing.T) {
	label := "^XA" + strings.Repeat("A", 494) + "^XZ" // 500 B
	long := "^XA" + strings.Repeat("A", 20000) + "^XZ"
	for name, c := range map[string]struct {
		data string
		drop int
		want int
	}{
		"przed końcem pierwszej etykiety: ponów": {long, 1000, exitRetry},
		"po pierwszej etykiecie: nie ponawiaj":   {strings.Repeat(label, 40), 2000, exitCancel},
		"całość wysłana, brak ACK: nie ponawiaj": {label, len(label) + 1, exitCancel},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DEVICE_URI", "lpdpaced://"+dropAfterData(t, c.drop)+"/lp?rate=100000&chunk=250&timeout=5")
			var stderr strings.Builder
			got := runWith([]string{"lpdpaced", "7", "u", "t", "1", ""}, strings.NewReader(c.data), &stderr)
			if got != c.want {
				t.Errorf("exit = %d, want %d; stderr: %s", got, c.want, stderr.String())
			}
		})
	}
}
