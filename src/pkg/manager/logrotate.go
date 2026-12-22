package manager

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// DefaultLogRotateMaxBytes is the production size at which a managed log
	// rolls to a new segment: exactly one decimal gigabyte.
	DefaultLogRotateMaxBytes int64 = 1_000_000_000

	// MaxLogCompressions bounds simultaneous segment compressions across every
	// log writer on the host, so rotation cannot saturate disk or CPU.
	MaxLogCompressions = 2

	// logCompressionQueueDepth bounds closed segments waiting for compression
	// per log. A full queue back-pressures the writer (and therefore the
	// service's pipe) instead of dropping records or piling up raw segments.
	logCompressionQueueDepth = 4

	logWriterChunkBytes = 32 * 1024
)

// logCompressionSlots is the host-wide compression semaphore.
var logCompressionSlots = make(chan struct{}, MaxLogCompressions)

// compressClosedSegment is indirected only so tests can simulate compression
// failure and prove the raw segment is retained.
var compressClosedSegment = archiveLogFile

// logRotateMaxBytes returns the configured rollover threshold for this manager.
func (m *Manager) logRotateMaxBytes() int64 {
	if m.logRotateMaxBytesOverride > 0 {
		return m.logRotateMaxBytesOverride
	}
	return DefaultLogRotateMaxBytes
}

// segmentPath returns a unique closed-segment path beside basePath. The base
// daily name is preserved as a prefix so segments sort and read naturally:
// svc_2026-01-02.log -> svc_2026-01-02.20260102T030405.000000000Z-1.log
func segmentPath(basePath string, seq int) string {
	stem := strings.TrimSuffix(basePath, ".log")
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	candidate := fmt.Sprintf("%s.%s-%d.log", stem, stamp, seq)
	for {
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			return candidate
		}
		if _, err := os.Stat(candidate + ".zip"); os.IsNotExist(err) {
			return candidate
		}
		seq++
		candidate = fmt.Sprintf("%s.%s-%d.log", stem, stamp, seq)
	}
}

// closedSegmentPaths lists leftover closed segments for basePath, excluding the
// live base file itself.
func closedSegmentPaths(basePath string) []string {
	stem := strings.TrimSuffix(basePath, ".log")
	matches, _ := filepath.Glob(stem + ".*.log")
	out := matches[:0]
	for _, match := range matches {
		if match != basePath {
			out = append(out, match)
		}
	}
	return out
}

// removeStaleZipTemps deletes incomplete zip temp files for basePath and its
// segments. A temp is only renamed to its final .zip name after validation, so
// any temp present when a writer (re)starts belongs to a dead writer and can
// never become a valid archive; the raw segment beside it is retained and
// recompressed by recoverClosedSegments.
func removeStaleZipTemps(basePath string) {
	dir := filepath.Dir(basePath)
	base := filepath.Base(basePath)
	stem := strings.TrimSuffix(base, ".log")
	patterns := []string{
		filepath.Join(dir, base+".zip.*.tmp"),
		filepath.Join(dir, stem+".*.log.zip.*.tmp"),
	}
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(pattern)
		for _, match := range matches {
			_ = os.Remove(match)
		}
	}
}

// rotatingLogWriter writes one service's combined stdout/stderr stream to
// basePath, rolling to a fresh base file whenever the current segment reaches
// maxBytes. Writes are split at the threshold, so a segment never grows past
// maxBytes because of a single large write (a pre-existing oversized base
// adopted at startup is the one exception: it is rolled whole, never cut).
type rotatingLogWriter struct {
	base     string
	maxBytes int64
	file     *os.File
	size     int64
	seq      int
	queue    chan string
	done     chan struct{}
}

// RunLogWriter copies r to basePath with size-based rollover until EOF, then
// closes the final segment, drains pending compressions, and returns. It is
// the entry point for the detached _logwriter helper process (see spawn.go)
// and for the watch daemon's own log (see RedirectDaemonLog).
func RunLogWriter(r io.Reader, basePath string, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = DefaultLogRotateMaxBytes
	}
	if err := os.MkdirAll(filepath.Dir(basePath), 0o755); err != nil {
		return err
	}
	removeStaleZipTemps(basePath)
	w := &rotatingLogWriter{
		base:     basePath,
		maxBytes: maxBytes,
		queue:    make(chan string, logCompressionQueueDepth),
		done:     make(chan struct{}),
	}
	go w.compressLoop()
	// Recover segments a previous (crashed/killed) writer left behind before
	// accepting new output, so they are compressed rather than forgotten.
	for _, segment := range closedSegmentPaths(basePath) {
		w.queue <- segment
	}
	if err := w.open(); err != nil {
		close(w.queue)
		<-w.done
		return err
	}
	// An already-oversized log (e.g. one written before rotation existed, or
	// by a service that has run since before this change) enters the new path
	// whole at writer startup: it is closed, renamed and compressed as one
	// segment, and the service continues into a fresh file. Nothing is
	// truncated or unlinked from under a live writer, because the only writer
	// of this file is this process and it has not accepted output yet.
	if w.size >= w.maxBytes && w.size > 0 {
		_ = w.rotate()
	}
	err := w.copyFrom(r)
	closeErr := w.closeCurrent()
	close(w.queue)
	<-w.done
	if err != nil {
		return err
	}
	return closeErr
}

// compressLoop is the per-log compression worker: one at a time per log, and
// bounded host-wide by logCompressionSlots.
func (w *rotatingLogWriter) compressLoop() {
	defer close(w.done)
	for segment := range w.queue {
		logCompressionSlots <- struct{}{}
		// On failure the raw segment is left in place (archiveLogFile only
		// removes it after a validated zip is published); the next writer
		// startup or the daily archive pass retries it.
		_ = compressClosedSegment(segment)
		<-logCompressionSlots
	}
}

// open opens (or reopens) the base file for appending and adopts its size.
func (w *rotatingLogWriter) open() error {
	file, err := os.OpenFile(w.base, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	w.file = file
	w.size = info.Size()
	return nil
}

// closeCurrent flushes and closes the current segment file.
func (w *rotatingLogWriter) closeCurrent() error {
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// rotate closes the current segment first, renames it to its closed-segment
// name, opens a fresh base file, and only then hands the closed segment to the
// compression queue. The service's stream is never written to a file that is
// being compressed, and no live file is unlinked or copy-truncated.
func (w *rotatingLogWriter) rotate() error {
	if err := w.closeCurrent(); err != nil {
		return err
	}
	w.seq++
	segment := segmentPath(w.base, w.seq)
	if w.size > 0 {
		if err := os.Rename(w.base, segment); err != nil {
			// Reopen the original file and keep writing: overshooting the
			// threshold is recoverable on the next write, losing the stream
			// is not.
			if openErr := w.open(); openErr != nil {
				return openErr
			}
			return err
		}
	} else {
		segment = ""
	}
	if err := w.open(); err != nil {
		return err
	}
	if segment != "" {
		w.queue <- segment // bounded queue: back-pressure, never a drop
	}
	return nil
}

// writeAll writes p, splitting at the rollover threshold so no segment exceeds
// maxBytes (given the segment started at or below it).
func (w *rotatingLogWriter) writeAll(p []byte) error {
	for len(p) > 0 {
		if w.size >= w.maxBytes {
			if err := w.rotate(); err != nil {
				return err
			}
		}
		room := w.maxBytes - w.size
		chunk := p
		if int64(len(chunk)) > room {
			chunk = chunk[:room]
		}
		n, err := w.file.Write(chunk)
		w.size += int64(n)
		p = p[n:]
		if err != nil {
			return err
		}
		// Roll promptly at the threshold, not on some later write: a
		// service that goes quiet exactly at the limit must still have
		// its full segment closed and compressed now.
		if w.size >= w.maxBytes {
			if err := w.rotate(); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyFrom pumps the service stream into the rotating file until EOF.
func (w *rotatingLogWriter) copyFrom(r io.Reader) error {
	buf := make([]byte, logWriterChunkBytes)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if writeErr := w.writeAll(buf[:n]); writeErr != nil {
				return writeErr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// validateLogZip proves an archive is readable end to end: exactly the
// expected entry, fully decompressible (which checks its CRC), and byte-count
// identical to the raw log it replaces.
func validateLogZip(zipPath, entryName string, wantBytes int64) error {
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer func() { _ = reader.Close() }()
	if len(reader.File) != 1 {
		return fmt.Errorf("zip %s holds %d entries, want 1", zipPath, len(reader.File))
	}
	entry := reader.File[0]
	if entry.Name != entryName {
		return fmt.Errorf("zip %s entry %q, want %q", zipPath, entry.Name, entryName)
	}
	rc, err := entry.Open()
	if err != nil {
		return err
	}
	got, copyErr := io.Copy(io.Discard, rc)
	_ = rc.Close()
	if copyErr != nil {
		return copyErr
	}
	if got != wantBytes {
		return fmt.Errorf("zip %s entry holds %d bytes, want %d", zipPath, got, wantBytes)
	}
	return nil
}

// syncFileAndDir fsyncs a published file and its directory so the final zip
// name is durable, not merely visible.
func syncFileAndDir(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

// internalLogWriterEnv marks a re-executed auto/test binary as a log-writer
// helper rather than a CLI/test run.
const internalLogWriterEnv = "AUTO_INTERNAL_LOGWRITER"

// logWriterHelperCommand builds the detached helper invocation for logPath.
// The helper is this same executable re-run with the _logwriter command; in
// manager tests the test binary's TestMain recognises the marker env var and
// runs the same RunLogWriter before any test starts.
func logWriterHelperCommand(logPath string, maxBytes int64) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "_logwriter", logPath, strconv.FormatInt(maxBytes, 10))
	cmd.Env = append(os.Environ(), internalLogWriterEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd, nil
}

// startLogWriter launches a detached log-writer helper for logPath and
// returns the pipe write end the service (or daemon) should write to. The
// helper lives in its own session, so it survives the spawning process — a
// service keeps logging, rotating and compressing across a watch-daemon
// restart, and finishes draining its pipe when the service exits.
func (m *Manager) startLogWriter(logPath string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, err
	}
	// Create the base file up front so log readers and spawn-failure scans
	// see it even before the helper's first write lands.
	pre, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	_ = pre.Close()
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd, err := logWriterHelperCommand(logPath, m.logRotateMaxBytes())
	if err != nil {
		_ = readEnd.Close()
		_ = writeEnd.Close()
		return nil, err
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		_ = readEnd.Close()
		_ = writeEnd.Close()
		return nil, err
	}
	defer func() { _ = devNull.Close() }()
	cmd.Stdin = readEnd
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	if err := cmd.Start(); err != nil {
		_ = readEnd.Close()
		_ = writeEnd.Close()
		return nil, err
	}
	_ = readEnd.Close()
	// Reap the helper when it exits (after its service's pipe reaches EOF and
	// compression has drained) so it never lingers as a zombie.
	m.logWriters.Add(1)
	go func() {
		defer m.logWriters.Done()
		_ = cmd.Wait()
	}()
	return writeEnd, nil
}

// WaitForLogWriters waits for every detached log-writer helper this Manager
// launched to finish draining and exit. Helpers exit when their service's
// pipe reaches EOF, so callers must stop the services first; useful before
// releasing an ephemeral manager root.
func (m *Manager) WaitForLogWriters() {
	m.logWriters.Wait()
}

// RedirectDaemonLog routes this process's own stdout/stderr (fds 1 and 2,
// which launchd opened onto the daemon log) through the same rotating writer
// used for managed services, replacing the launchd file descriptor in place.
// The watcher therefore rotates and compresses its own output at the same
// threshold instead of growing one auto.log forever. Call once, before any
// watch output, in the watch process only.
func (m *Manager) RedirectDaemonLog() error {
	writeEnd, err := m.startLogWriter(m.daemonLogPath())
	if err != nil {
		return err
	}
	for _, fd := range []int{1, 2} {
		if err := syscall.Dup2(int(writeEnd.Fd()), fd); err != nil {
			_ = writeEnd.Close()
			return err
		}
	}
	// Refresh the Go-level handles so fmt/os writes use the replaced fds.
	os.Stdout = os.NewFile(uintptr(1), "stdout")
	os.Stderr = os.NewFile(uintptr(2), "stderr")
	// writeEnd stays open for the life of the daemon: it is the write side
	// keeping the helper's pipe fed (now also fds 1 and 2).
	return nil
}
