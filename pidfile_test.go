package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestChildPIDFileReapsOrphan(t *testing.T) {
	t.Setenv("LUNARPROXY_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not available")
	}
	pidfile := childPIDPath("test-sleep", "127.0.0.1:1")
	child, err := startChildWithPIDFile("sleep", []string{sleep, "30"}, os.Environ(), "", pidfile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pidfile); err != nil {
		t.Fatalf("pidfile not written: %v", err)
	}
	if err := reapChildPIDFile(pidfile, sleep); err != nil {
		t.Fatal(err)
	}
	if err := child.wait(); err == nil {
		t.Fatal("reaped child exited successfully, want signal")
	}
	if _, err := os.Stat(pidfile); !os.IsNotExist(err) {
		t.Fatalf("pidfile survived reap: %v", err)
	}
}

func TestChildPIDFileDoesNotKillReusedPID(t *testing.T) {
	t.Setenv("LUNARPROXY_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	pidfile := childPIDPath("test-reuse", "127.0.0.1:1")
	// Record our own PID with an unrelated executable. Reaping must remove
	// the stale record without signaling this process.
	if err := writeChildPIDFile(pidfile, os.Getpid(), os.Getpid(), "/bin/false"); err != nil {
		t.Fatal(err)
	}
	if err := reapChildPIDFile(pidfile, "/bin/false"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pidfile); !os.IsNotExist(err) {
		t.Fatalf("pidfile survived: %v", err)
	}
}

func TestInstanceLockIsExclusive(t *testing.T) {
	t.Setenv("LUNARPROXY_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	cfg := &Config{Listen: "127.0.0.1:18790"}
	first, err := acquireInstanceLock(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := acquireInstanceLock(cfg)
	if err == nil {
		second.Close()
		t.Fatal("second instance lock succeeded")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	third, err := acquireInstanceLock(cfg)
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	third.Close()
}

func TestRestartDelayCaps(t *testing.T) {
	if restartDelay(1) != time.Second || restartDelay(2) != 2*time.Second {
		t.Fatalf("unexpected backoff: %v %v", restartDelay(1), restartDelay(2))
	}
	if restartDelay(99) != 30*time.Second {
		t.Fatalf("backoff did not cap: %v", restartDelay(99))
	}
}
