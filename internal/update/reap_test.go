package update

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Zakończony aktualizator nie może zostać procesem zombie agenta (kill 0 na zombie
// się udaje, na zebranym procesie daje ESRCH).
func TestStartReapsUpdater(t *testing.T) {
	dir := t.TempDir()
	pidFile, sudo := filepath.Join(dir, "pid"), filepath.Join(dir, "sudo")
	if err := os.WriteFile(sudo, []byte("#!/bin/sh\necho $$ > "+pidFile+".tmp\nmv "+pidFile+".tmp "+pidFile+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &Spawner{Script: "x", LogPath: filepath.Join(dir, "log"), LockPath: filepath.Join(dir, "lock"), PendingPath: filepath.Join(dir, "pending"), Sudo: sudo}
	if err := s.Start("v1.2.3"); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			continue
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
	}
	t.Error("proces aktualizatora nie został zebrany (zombie)")
}

func TestInstallerInstallsUpdaterTools(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy", "install-debian.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "apt-get install ") {
			for _, pkg := range []string{"sudo", "curl"} {
				if !strings.Contains(line+" ", " "+pkg+" ") {
					t.Errorf("instalator nie instaluje %s: %q", pkg, line)
				}
			}
			return
		}
	}
	t.Error("brak apt-get install w instalatorze")
}
