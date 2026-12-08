//go:build !windows

package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func pidFilePath() string {
	if custom := strings.TrimSpace(os.Getenv("PID_FILE")); custom != "" {
		return custom
	}

	cacheDir, err := os.UserCacheDir()
	if err == nil && cacheDir != "" {
		return filepath.Join(cacheDir, "pgarachne", "pgarachne.pid")
	}

	// Shared temp directories (/tmp) are writable by every user: a fixed
	// name there could be pre-created or symlinked by someone else. Use a
	// per-user subdirectory; readPID additionally rejects a file that is not
	// a regular file owned by us.
	return filepath.Join(os.TempDir(), fmt.Sprintf("pgarachne-%d", os.Getuid()), "pgarachne.pid")
}

// writePIDFile atomically replaces path with pid. The value is written to a
// fresh temporary file (O_EXCL, mode 0600) and renamed over path, so an
// existing symlink at path is replaced rather than followed — os.WriteFile
// would follow it and truncate whatever file it points to.
func writePIDFile(path string, pid int) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".pgarachne-*.pid")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.WriteString(strconv.Itoa(pid))
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmpName, path)
	}
	if werr != nil {
		_ = os.Remove(tmpName)
	}
	return werr
}

// readPID reads the PID stored at path. It refuses anything but a regular
// file owned by the current user (checked without following symlinks), so a
// PID file planted by another user cannot make -stop signal a process of
// their choosing.
func readPID(path string) (int, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if !fi.Mode().IsRegular() {
		return 0, fmt.Errorf("PID file %s is not a regular file", path)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return 0, fmt.Errorf("PID file %s is not owned by the current user", path)
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: operator-controlled path, checked above
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, fmt.Errorf("invalid PID in file: %w", err)
	}
	if pid <= 0 {
		return 0, fmt.Errorf("invalid PID in file: %d", pid)
	}
	return pid, nil
}

// Start launches the current executable in the background.
// It removes the "-start" flag from arguments to prevent recursive spawning.
func Start() {
	pidFile := pidFilePath()

	if isRunning() {
		fmt.Println("PgArachne is already running.")
		os.Exit(1)
	}

	// Prepare arguments for the child process
	args := []string{}
	for _, arg := range os.Args[1:] {
		// The flag package also accepts the -start=true form; leaving it in
		// would make the child try to daemonise again.
		name, _, _ := strings.Cut(arg, "=")
		if name == "-start" || name == "--start" {
			continue
		}
		args = append(args, arg)
	}

	// Relaunching our own binary with the user's own arguments (minus -start)
	// is the point of daemon mode — there is no untrusted input here.
	cmd := exec.Command(os.Args[0], args...) //nolint:gosec // G204: re-exec of self
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true, // Detach from terminal
	}

	// Unlink stdio to ensure full detachment
	// If logging is configured to file, the child will re-open it.
	// We can't easily redirect stdout/stderr here without knowing the config,
	// but strictly speaking, a daemon shouldn't write to the parent's terminal.
	// For simplicity, we let them go to /dev/null by default (exec behavior if not set).
	// Actually, exec.Command inherits stdio by default if not set.
	// To truly detach, we should set them to nil or file.
	// Let's set them to nil so it doesn't hang on terminal I/O.
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil

	if err := cmd.Start(); err != nil {
		fmt.Printf("Failed to start background process: %v\n", err)
		os.Exit(1)
	}

	// Write PID file
	if err := writePIDFile(pidFile, cmd.Process.Pid); err != nil {
		fmt.Printf("Process started (PID %d), but failed to write PID file: %v\n", cmd.Process.Pid, err)
		// We don't exit here, the process is running.
	} else {
		fmt.Printf("PgArachne started in background with PID %d\n", cmd.Process.Pid)
	}

	os.Exit(0)
}

// Stop terminates the background process using the PID file.
func Stop() {
	pidFile := pidFilePath()
	// pidFile comes from pidFilePath(), which is either the operator's own
	// PID_FILE env var or an OS-provided cache/temp directory — not
	// attacker-controlled input.
	pid, err := readPID(pidFile)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Println("PgArachne is not running (PID file not found).")
			os.Exit(1)
		}
		fmt.Printf("Failed to read PID file: %v\n", err)
		os.Exit(1)
	}

	process, err := os.FindProcess(pid)
	if err != nil {
		fmt.Printf("Failed to find process: %v\n", err)
		// Best-effort cleanup on an already-failing path; nothing further
		// to do if this also fails.
		os.Remove(pidFile) //nolint:gosec,errcheck // G104: best-effort cleanup
		os.Exit(1)
	}

	// Send SIGTERM
	if err := process.Signal(syscall.SIGTERM); err != nil {
		fmt.Printf("Failed to stop process (PID %d): %v\n", pid, err)
		os.Exit(1)
	}

	// Poll until the process is gone or a 10-second deadline is exceeded.
	// PgArachne's graceful-shutdown timeout is 5 s, so 10 s is ample.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		if process.Signal(syscall.Signal(0)) != nil {
			break // process is gone
		}
	}

	if err := os.Remove(pidFile); err != nil && !os.IsNotExist(err) {
		fmt.Printf("Stopped process (PID %d), but failed to remove PID file: %v\n", pid, err)
	} else {
		fmt.Println("PgArachne stopped.")
	}

	os.Exit(0)
}

func isRunning() bool {
	pid, err := readPID(pidFilePath())
	if err != nil {
		return false
	}

	// On Unix, FindProcess always succeeds, we need to send signal 0 to check existence
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}

	return process.Signal(syscall.Signal(0)) == nil
}
