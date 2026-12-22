package main

import (
	"net"
	"os"
	"slices"
	"testing"
)

// Certyfikat musi pasować do adresów, pod którymi klient łączy się z agentem, a
// nie do adresu drukarki.
func TestCertHostsAreTheAgentsOwn(t *testing.T) {
	got := certHosts()
	want := []string{"localhost", "127.0.0.1"}
	if h, err := os.Hostname(); err == nil {
		want = append(want, h)
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.IsGlobalUnicast() {
			want = append(want, n.IP.String())
		}
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("certHosts = %v, brak %s", got, w)
		}
	}
}
