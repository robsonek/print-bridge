package update

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Zawieszony curl trzyma update.lock, więc każda kolejna aktualizacja dostaje
// 409 aż do ręcznej interwencji. Każde wywołanie musi mieć limit czasu.
func TestUpdaterCurlCallsAreTimeBounded(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy", "update-bridge.sh"))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for _, line := range strings.Split(string(raw), "\n") {
		code := strings.TrimSpace(line)
		if strings.HasPrefix(code, "#") || !strings.Contains(code, "curl -") {
			continue
		}
		calls++
		for _, opt := range []string{"--connect-timeout ", "--max-time "} {
			if !strings.Contains(code, opt) {
				t.Errorf("curl bez %s: %q", strings.TrimSpace(opt), code)
			}
		}
	}
	if calls != 3 {
		t.Errorf("znaleziono %d wywołań curl, want 3 (tarball, sha256, health)", calls)
	}
}
