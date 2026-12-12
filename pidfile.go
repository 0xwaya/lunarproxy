package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// childPIDFile identifies a managed child across lunarproxy restarts. The
// start time guards against PID reuse; the host and executable guard against
// signaling an unrelated process.
type childPIDFile struct {
	PID        int    `json:"pid"`
	PGID       int    `json:"pgid"`
	Host       string `json:"host"`
	Exe        string `json:"exe"`
	StartTicks uint64 `json:"start_ticks"`
}

// runtimeDir holds lunarproxy's own pidfiles. It lives next to the config in
// the user's home, not in the shared project tree, so a sandbox and host
// never try to reap each other's processes.
func runtimeDir() string {
	return filepath.Join(filepath.Dir(defaultConfigPath()), "run")
}

func childPIDPath(name, addr string) string {
	safe := strings.NewReplacer(":", "-", "/", "-", "\x00", "-").Replace(addr)
	return filepath.Join(runtimeDir(), name+"-"+safe+".pid")
}

// processIdentity returns the executable and Linux start-time tick for pid.
// On other systems identity is unavailable and stale reaping is skipped.
func processIdentity(pid int) (exe string, startTicks uint64, ok bool) {
	if runtime.GOOS != "linux" || pid <= 0 {
		return "", 0, false
	}
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return "", 0, false
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", 0, false
	}
	// The command name is parenthesized and may contain spaces or ')'.
	end := strings.LastIndex(string(raw), ")")
	if end < 0 {
		return "", 0, false
	}
	fields := strings.Fields(string(raw)[end+1:])
	// fields[0] is field 3 (state); starttime is field 22.
	if len(fields) <= 19 {
		return "", 0, false
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return exe, ticks, true
}

func writeChildPIDFile(path string, pid, pgid int, exe string) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	host, _ := os.Hostname()
	_, ticks, _ := processIdentity(pid)
	record := childPIDFile{PID: pid, PGID: pgid, Host: host, Exe: exe, StartTicks: ticks}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".pid-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func removeChildPIDFile(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}

// processArgs returns a process's NUL-separated command line.
func processArgs(pid int) ([]string, bool) {
	if runtime.GOOS != "linux" || pid <= 0 {
		return nil, false
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, false
	}
	parts := bytes.Split(raw, []byte{0})
	args := make([]string, 0, len(parts))
	for _, part := range parts {
		if len(part) > 0 {
			args = append(args, string(part))
		}
	}
	return args, true
}

func sameUser(pid int) bool {
	info, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
	if err != nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Getuid()
}

func hasAllArgs(args, required []string) bool {
	for _, want := range required {
		found := false
		for _, arg := range args {
			if arg == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// reapMatchingProcesses terminates orphaned children from older versions
// that predate pidfiles. It only signals processes owned by this user whose
// executable and full command line match the expected child, so an
// unrelated process is never touched. Required args must be non-empty.
func reapMatchingProcesses(expectedExe string, requiredArgs ...string) error {
	if runtime.GOOS != "linux" || len(requiredArgs) == 0 {
		return nil
	}
	wantExe := expectedExe
	if resolved, err := filepath.EvalSymlinks(wantExe); err == nil {
		wantExe = resolved
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var victims []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == os.Getpid() || !sameUser(pid) {
			continue
		}
		exe, _, ok := processIdentity(pid)
		if !ok || exe != wantExe {
			continue
		}
		args, ok := processArgs(pid)
		if !ok || !hasAllArgs(args, requiredArgs) {
			continue
		}
		victims = append(victims, pid)
	}
	for _, pid := range victims {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		alive := false
		for _, pid := range victims {
			if _, _, ok := processIdentity(pid); ok {
				alive = true
				break
			}
		}
		if !alive {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, pid := range victims {
		if _, _, ok := processIdentity(pid); ok {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	return nil
}

// acquireInstanceLock prevents two lunarproxy processes from managing the
// same listen address (and therefore the same child pidfiles). The lock is
// released automatically if the process dies.
func acquireInstanceLock(cfg *Config) (*os.File, error) {
	path := strings.TrimSuffix(childPIDPath("lunarproxy", cfg.Listen), ".pid") + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, fmt.Errorf("another lunarproxy is already managing %s", cfg.Listen)
	}
	return file, nil
}

// reapChildPIDFile terminates a previous managed child that outlived its
// parent (for example after SIGKILL or a panic). It never signals a process
// whose identity does not match the recorded executable and start time, and
// it never signals another host's processes.
func reapChildPIDFile(path, expectedExe string) error {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var record childPIDFile
	if json.Unmarshal(raw, &record) != nil || record.PID <= 0 {
		removeChildPIDFile(path)
		return nil
	}
	host, _ := os.Hostname()
	if record.Host != "" && record.Host != host {
		return nil
	}
	exe, ticks, ok := processIdentity(record.PID)
	if !ok {
		removeChildPIDFile(path)
		return nil
	}
	if record.StartTicks != 0 && ticks != record.StartTicks {
		removeChildPIDFile(path)
		return nil
	}
	if expectedExe != "" {
		want := expectedExe
		if resolved, err := filepath.EvalSymlinks(want); err == nil {
			want = resolved
		}
		if exe != want {
			// The PID was reused by an unrelated process.
			removeChildPIDFile(path)
			return nil
		}
	}
	pgid := record.PGID
	if pgid <= 1 {
		pgid = record.PID
	}
	if pgid == os.Getpid() || pgid == syscall.Getpgrp() || pgid == 1 {
		removeChildPIDFile(path)
		return nil
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, alive := processIdentity(record.PID); !alive {
			removeChildPIDFile(path)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	removeChildPIDFile(path)
	return nil
}
