package manager

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// transientSpawnErrnos are host fork/exec failures that are not the service's
// fault: the host momentarily cannot fork/exec under load. They are retried
// rather than counted against the restart backoff.
var transientSpawnErrnos = []error{syscall.EDEADLK, syscall.EAGAIN, syscall.ENOMEM}

// spawnWithRetry launches `exec <command>` via /bin/sh in a new session and
// returns the running process and its log path. It retries spawn failure
// shapes that are not the service's fault: the parent fork/exec raising a
// transient errno, the child shell's execve failing asynchronously (detected
// by a transient marker in the log after the child dies within the grace
// period), and the child losing a TOCTOU race for its port (detected by an
// address-in-use marker in the log). A lost port race is retried only while
// the configured port probes free; if another process still holds it, the
// spawn refuses immediately — auto never kills unmanaged port holders — so
// the restart converges the moment the holder is genuinely gone.
//
// An address-in-use child with NO configured port is refused, not retried:
// auto has nothing to probe, so it cannot distinguish a momentary race from a
// standing occupier, and guessing "momentary" turns a permanently unstartable
// service into a silent busy-loop — five spawns per supervision cycle, for as
// long as the occupier lives. Refusing keeps the outer restart backoff as the
// single retry ladder, so a genuinely momentary race still converges while a
// standing occupier is reported instead of hidden.
func (m *Manager) spawnWithRetry(name, command, workdir string, port *int) (int, string, error) {
	wrapped := "exec " + command
	var lastErr error
	for attempt := 0; attempt < SpawnRetryAttempts; attempt++ {
		if err := refuseOccupiedPort(port, name); err != nil {
			return 0, "", err
		}
		pid, logPath, offset, err := m.spawnOnce(name, wrapped, workdir)
		if err != nil {
			if !isTransientSpawnError(err) {
				return 0, "", err
			}
			lastErr = err
			sleepSpawnBackoff(name, attempt)
			continue
		}
		if childStillRunning(pid) {
			// The child survived the verify window, but it may still have
			// failed its bind and be slow to exit. Poll the log briefly for
			// a bind error before declaring success so a standing occupier
			// is never mistaken for a healthy service.
			logDeadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(logDeadline) {
				if logHasAddressInUse(logPath, offset) {
					break
				}
				if !childStillRunning(pid) {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if logHasAddressInUse(logPath, offset) {
				if port == nil {
					return 0, "", fmt.Errorf(
						"%s: bind failed with address already in use, but no port is configured for it, so auto cannot tell a momentary race from a standing occupier; refusing to retry. Register the service's port (auto update %s --port N) so the holder can be probed",
						name, name)
				}
				if !isPortFree(*port) {
					return 0, "", fmt.Errorf(
						"%s: lost a race for its port: port %d is held by another process; auto never kills unmanaged port holders",
						name, *port)
				}
				lastErr = fmt.Errorf("%s: lost a race for its port, retrying", name)
				sleepSpawnBackoff(name, attempt)
				continue
			}
			reapWhenDone(pid)
			return pid, logPath, nil
		}
		if logHasAddressInUse(logPath, offset) {
			if port == nil {
				return 0, "", fmt.Errorf(
					"%s: bind failed with address already in use, but no port is configured for it, so auto cannot tell a momentary race from a standing occupier; refusing to retry. Register the service's port (auto update %s --port N) so the holder can be probed",
					name, name)
			}
			if !isPortFree(*port) {
				return 0, "", fmt.Errorf(
					"%s: lost a race for its port: port %d is held by another process; auto never kills unmanaged port holders",
					name, *port)
			}
			lastErr = fmt.Errorf("%s: lost a race for its port, retrying", name)
			sleepSpawnBackoff(name, attempt)
			continue
		}
		if !logHasTransientExecError(logPath, offset) {
			return pid, logPath, nil // exited fast for a non-transient reason
		}
		lastErr = fmt.Errorf("%s: shell execve failed transiently", name)
		sleepSpawnBackoff(name, attempt)
	}
	if lastErr != nil {
		return 0, "", lastErr
	}
	return 0, "", fmt.Errorf("cannot start %s: no spawn attempts were made", name)
}

// spawnWithRetryOverlap is the spawn variant for a REPLACEMENT instance that
// must bind beside a still-running one (see RestartProcessOverlap). It skips
// the pre-spawn port-free guard — the old instance deliberately keeps holding
// the port — and treats an address-in-use death as the deterministic outcome
// it is: the running listener does not allow port reuse, so retrying cannot
// converge and the caller falls back to the serial restart. Transient host
// fork/exec failures are retried exactly as in spawnWithRetry.
func (m *Manager) spawnWithRetryOverlap(name, command, workdir string, port *int) (int, string, error) {
	wrapped := "exec " + command
	var lastErr error
	for attempt := 0; attempt < SpawnRetryAttempts; attempt++ {
		pid, logPath, offset, err := m.spawnOnce(name, wrapped, workdir)
		if err != nil {
			if !isTransientSpawnError(err) {
				return 0, "", err
			}
			lastErr = err
			sleepSpawnBackoff(name, attempt)
			continue
		}
		if childStillRunning(pid) {
			reapWhenDone(pid)
			return pid, logPath, nil
		}
		if logHasAddressInUse(logPath, offset) {
			if port != nil {
				return 0, "", fmt.Errorf(
					"%s: replacement bind failed with address already in use on port %d; the running instance's listener does not allow port reuse",
					name, *port)
			}
			return 0, "", fmt.Errorf(
				"%s: replacement bind failed with address already in use; the running instance's listener does not allow port reuse",
				name)
		}
		if !logHasTransientExecError(logPath, offset) {
			return 0, "", fmt.Errorf("%s: replacement exited fast for a non-transient reason", name)
		}
		lastErr = fmt.Errorf("%s: shell execve failed transiently", name)
		sleepSpawnBackoff(name, attempt)
	}
	if lastErr != nil {
		return 0, "", lastErr
	}
	return 0, "", fmt.Errorf("cannot start %s: no spawn attempts were made", name)
}

// spawnOnce performs a single fork/exec and waits the grace period implicitly via
// the caller's liveness check. It returns the child pid, its log path, and the
// byte offset at which this spawn's output begins (the file is appended to, so
// the caller only inspects content written from offset onward).
// refuseOccupiedPort ensures a pre-spawn port check never turns an unrelated
// listener into a target: callers receive a policy error without signalling it.
func refuseOccupiedPort(port *int, name string) error {
	if port == nil || isPortFree(*port) {
		return nil
	}
	return fmt.Errorf("%s: port %d is held by another process; auto never kills unmanaged port holders", name, *port)
}

func (m *Manager) spawnOnce(name, wrapped, workdir string) (int, string, int64, error) {
	if err := m.checkStartsAllowed(); err != nil {
		return 0, "", 0, err
	}
	logPath := m.dailyLogPath(name)
	offset := fileSize(logPath)
	// The service writes into a pipe drained by a detached rotating log
	// writer (see logrotate.go), so its log rolls at logRotateMaxBytes and
	// closed segments are compressed while the service keeps running. If the
	// writer cannot start, fall back to the pre-rotation direct file
	// descriptor rather than refuse the spawn: an unrotated log loses no
	// records, a refused start loses the service.
	var logFile *os.File
	writerEnd, writerExited, writerErr := m.startLogWriter(logPath)
	if writerErr == nil {
		logFile = writerEnd
	} else {
		direct, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return 0, "", 0, err
		}
		logFile = direct
	}
	defer func() { _ = logFile.Close() }()
	cmd := exec.Command("/bin/sh", "-c", wrapped)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// An unset workdir is pinned to the filesystem root rather than inherited
	// from whichever process invoked auto: inherited cwd once mislabeled
	// services in monitors that attribute processes by working directory.
	if workdir != "" {
		cmd.Dir = workdir
	} else {
		cmd.Dir = "/"
	}
	if err := m.checkStartsAllowed(); err != nil {
		return 0, "", 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, "", 0, err
	}
	pid := cmd.Process.Pid
	// Wait for the child to either exit (fast failure) or survive the verify
	// window. A single fixed sleep is racy: a slow interpreter may not have
	// written its bind failure yet, causing a false success.
	deadline := time.Now().Add(SpawnVerifyDelay)
	for time.Now().Before(deadline) {
		if !childStillRunning(pid) {
			// Callers read the log to learn why it died, so let the writer
			// finish first. Bounded: it may have an old segment to compress.
			_ = logFile.Close()
			if writerErr == nil {
				select {
				case <-writerExited:
				case <-time.After(LogDrainWait):
				}
			}
			return pid, logPath, offset, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return pid, logPath, offset, nil
}

// fileSize returns the current size of the file, or 0 if it does not exist.
func fileSize(path string) int64 {
	if info, err := os.Stat(path); err == nil {
		return info.Size()
	}
	return 0
}

// childStillRunning reports whether the child is alive, reaping it if it has
// already exited so it does not linger as a zombie.
func childStillRunning(pid int) bool {
	var ws syscall.WaitStatus
	wpid, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
	return err == nil && wpid == 0
}

// reapWhenDone blocks in a background goroutine until the child exits and reaps
// it, preventing zombie accumulation in the long-lived watch daemon.
func reapWhenDone(pid int) {
	go func() {
		var ws syscall.WaitStatus
		_, _ = syscall.Wait4(pid, &ws, 0, nil)
	}()
}

// sleepSpawnBackoff waits between spawn retries, jittered per-name so concurrent
// spawns do not retry in lockstep.
func sleepSpawnBackoff(name string, attempt int) {
	if attempt >= SpawnRetryAttempts-1 {
		return
	}
	delay := SpawnRetryBaseDelay*time.Duration(attempt+1) + time.Duration(restartJitter(name))*10*time.Millisecond
	time.Sleep(delay)
}

// isTransientSpawnError reports whether a spawn error is a transient host
// fork/exec failure worth retrying.
func isTransientSpawnError(err error) bool {
	for _, target := range transientSpawnErrnos {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// logTailSince returns the log content written from offset onward, or "" if
// the log cannot be read. Scoping to the spawn's own bytes avoids a stale
// marker from an earlier spawn the same day being read as this one's failure.
func logTailSince(logPath string, offset int64) string {
	raw, err := os.ReadFile(logPath)
	if err != nil {
		return ""
	}
	if offset < 0 || offset > int64(len(raw)) {
		offset = 0
	}
	return string(raw[offset:])
}

// logHasTransientExecError reports whether the portion of the log written by the
// current spawn (from offset onward) contains a marker of an asynchronous
// transient execve failure.
func logHasTransientExecError(logPath string, offset int64) bool {
	text := logTailSince(logPath, offset)
	for _, marker := range transientExecMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// logHasAddressInUse reports whether the portion of the log written by the
// current spawn (from offset onward) contains a marker of the child losing a
// bind() race for its port. Matched case-insensitively since runtimes phrase
// this differently (Go/BSD, Python's OSError, Node's EADDRINUSE, Rust's
// "os error 48").
func logHasAddressInUse(logPath string, offset int64) bool {
	text := strings.ToLower(logTailSince(logPath, offset))
	for _, marker := range addressInUseMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}
