//go:build !windows

package daemon

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestPidFilePath_UsesCustomEnv(t *testing.T) {
	t.Setenv("PID_FILE", "/tmp/custom-pgarachne.pid")

	got := pidFilePath()
	if got != "/tmp/custom-pgarachne.pid" {
		t.Fatalf("pidFilePath() = %q, want %q", got, "/tmp/custom-pgarachne.pid")
	}
}

func TestPidFilePath_Default(t *testing.T) {
	t.Setenv("PID_FILE", "")

	got := pidFilePath()
	if filepath.Base(got) != "pgarachne.pid" {
		t.Fatalf("pidFilePath() = %q, expected filename pgarachne.pid", got)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("pidFilePath() = %q, expected absolute path", got)
	}
}

func TestIsRunning(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pgarachne.pid")
	t.Setenv("PID_FILE", pidFile)

	if isRunning() {
		t.Error("isRunning() = true with no PID file; want false")
	}

	if err := os.WriteFile(pidFile, []byte("not-a-pid"), 0600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}
	if isRunning() {
		t.Error("isRunning() = true with garbage PID file content; want false")
	}

	// Our own PID is guaranteed to be alive and signalable.
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}
	if !isRunning() {
		t.Error("isRunning() = false for the test's own live PID; want true")
	}

	// A PID far above any real pid_max: FindProcess succeeds on Unix, but
	// signal 0 fails because the process does not exist.
	if err := os.WriteFile(pidFile, []byte("999999999"), 0600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}
	if isRunning() {
		t.Error("isRunning() = true for a nonexistent PID; want false")
	}
}

func TestWritePIDFileReplacesSymlink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep me"), 0600); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(dir, "pgarachne.pid")
	if err := os.Symlink(victim, pidFile); err != nil {
		t.Fatal(err)
	}

	if err := writePIDFile(pidFile, 4242); err != nil {
		t.Fatalf("writePIDFile: %v", err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "keep me" {
		t.Errorf("symlink target was overwritten: %q", got)
	}
	pid, err := readPID(pidFile)
	if err != nil || pid != 4242 {
		t.Errorf("readPID = %d, %v; want 4242, nil", pid, err)
	}
}

func TestReadPIDRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "pgarachne.pid")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readPID(link); err == nil {
		t.Error("readPID followed a symlink; want an error")
	}
}
