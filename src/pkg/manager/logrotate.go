package manager

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// DefaultLogRotateMaxBytes is the production size at which a managed log
	// rolls to a new segment: exactly one decimal gigabyte.
	DefaultLogRotateMaxBytes int64 = 1_000_000_000

	// MaxLogCompressions bounds simultaneous log compressions across every
	// writer helper and the watch daemon (see acquireCompressionSlot).
	MaxLogCompressions = 2

	// segmentRetryInterval spaces retries of a closed segment that could not
	// be compressed yet: still open elsewhere, or a disk error.
	segmentRetryInterval = time.Minute

	// rotateRetryInterval spaces retries of a failed rollover. The log keeps
	// growing meanwhile; no output is dropped for a failed rename.
	rotateRetryInterval = 10 * time.Second

	logWriterChunkBytes = 32 * 1024
)

// errLogBusy means a log is still in use and must stay raw for now.
var errLogBusy = errors.New("log is still in use")

// segmentName matches the closed-segment names produced by segmentPath.
var segmentName = regexp.MustCompile(`\.\d{8}T\d{6}\.\d{9}Z-\d+\.log$`)

// compressClosedSegment is indirected only so tests can simulate compression
// failure and prove the raw segment is retained.
var compressClosedSegment = archiveSegment

// logRotateMaxBytes returns the configured rollover threshold for this manager.
func (m *Manager) logRotateMaxBytes() int64 {
	if m.logRotateMaxBytesOverride > 0 {
		return m.logRotateMaxBytesOverride
	}
	return DefaultLogRotateMaxBytes
}

// segmentPath returns an unused closed-segment path beside basePath, whose
// name sorts by close time and is unique across writer processes:
// svc_2026-01-02.log -> svc_2026-01-02.20260102T030405.000000000Z-<pid>.log
func segmentPath(basePath string) string {
	stem := strings.TrimSuffix(basePath, ".log")
	for {
		stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
		candidate := fmt.Sprintf("%s.%s-%d.log", stem, stamp, os.Getpid())
		_, rawErr := os.Lstat(candidate)
		_, zipErr := os.Lstat(candidate + ".zip")
		if rawErr != nil && zipErr != nil {
			return candidate
		}
	}
}

// closedSegmentPaths lists the raw closed segments of basePath, oldest first.
func closedSegmentPaths(basePath string) []string {
	matches, _ := filepath.Glob(strings.TrimSuffix(basePath, ".log") + ".*.log")
	var out []string
	for _, match := range matches {
		if segmentName.MatchString(match) {
			out = append(out, match)
		}
	}
	return out
}

// rotatingLogWriter writes one service's combined stdout/stderr stream to
// base, rolling to a fresh file whenever it reaches maxBytes.
//
// Several writers can share one base: an overlap restart runs two instances of
// a service at once, and a restarted service can start before its previous
// writer has drained. So every write happens under an flock on the file's
// inode, after confirming base still names that inode. A writer whose file was
// rolled by another writer reopens base instead of writing into a segment that
// is about to be compressed and removed.
type rotatingLogWriter struct {
	base        string
	maxBytes    int64
	file        *os.File
	rotateAfter time.Time // no rollover attempt before this, after a failure
	lost        int64     // bytes dropped since the last successful write
	wake        chan struct{}
	done        chan struct{}
}

// RunLogWriter copies r to basePath with size-based rollover until EOF, then
// finishes pending compressions and returns. It is the entry point for the
// detached _logwriter helper process (see startLogWriter).
//
// It never stops reading because of a log file error: the read end of the
// service's stdout lives here, so returning early would kill the service with
// SIGPIPE. Output that cannot be written is counted, and reported in the log
// once writing works again.
func RunLogWriter(r io.Reader, basePath string, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = DefaultLogRotateMaxBytes
	}
	w := &rotatingLogWriter{
		base:     basePath,
		maxBytes: maxBytes,
		wake:     make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
	// A log that is already oversized is rolled whole, never cut.
	if err := w.acquire(); err == nil {
		if w.size() >= w.maxBytes {
			w.rotateLocked()
		}
		w.release()
	}
	go w.compressLoop()
	err := w.copyFrom(r)
	if w.file != nil {
		_ = w.file.Close()
	}
	close(w.wake)
	<-w.done
	return err
}

// compressLoop compresses closed segments, starting with any left behind by an
// earlier writer. The segments on disk are the queue, so a slow compression
// never blocks the service's output.
func (w *rotatingLogWriter) compressLoop() {
	defer close(w.done)
	for {
		var retry <-chan time.Time
		if !w.compressPending() {
			retry = time.After(segmentRetryInterval)
		}
		select {
		case _, open := <-w.wake:
			if !open {
				w.compressPending()
				return
			}
		case <-retry:
		}
	}
}

// compressPending tries every closed segment once and reports whether none is
// left. A segment that fails stays raw for a later writer or the daily pass.
func (w *rotatingLogWriter) compressPending() bool {
	clean := true
	for _, segment := range closedSegmentPaths(w.base) {
		if err := compressClosedSegment(segment); err != nil && !os.IsNotExist(err) {
			clean = false
		}
	}
	return clean
}

// acquire leaves w.file open on the inode base currently names, with its lock
// held.
func (w *rotatingLogWriter) acquire() error {
	for {
		if w.file == nil {
			if err := os.MkdirAll(filepath.Dir(w.base), 0o755); err != nil {
				return err
			}
			file, err := os.OpenFile(w.base, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			w.file = file
		}
		// Check the name first: once base has moved on, the old inode may be
		// locked for as long as its compression takes.
		if !fileIsAt(w.file, w.base) {
			w.drop()
			continue
		}
		err := syscall.Flock(int(w.file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
			time.Sleep(time.Millisecond)
			continue
		}
		if err != nil {
			return err
		}
		if fileIsAt(w.file, w.base) {
			return nil
		}
		w.drop()
	}
}

// release unlocks the current file, keeping it open for the next write.
func (w *rotatingLogWriter) release() {
	if w.file != nil {
		_ = syscall.Flock(int(w.file.Fd()), syscall.LOCK_UN)
	}
}

// drop closes the current file, which also releases its lock.
func (w *rotatingLogWriter) drop() {
	_ = w.file.Close()
	w.file = nil
}

// size returns the current file's size, including other writers' output.
func (w *rotatingLogWriter) size() int64 {
	info, err := w.file.Stat()
	if err != nil {
		return 0
	}
	return info.Size()
}

// fileIsAt reports whether path still names the open file.
func fileIsAt(file *os.File, path string) bool {
	opened, err := file.Stat()
	if err != nil {
		return false
	}
	named, err := os.Stat(path)
	return err == nil && os.SameFile(opened, named)
}

// rotateLocked renames the locked current file to a closed segment, wakes the
// compressor and leaves the lock held on a fresh file. If the rename fails the file stays current and grows past
// the threshold until a later attempt succeeds.
func (w *rotatingLogWriter) rotateLocked() bool {
	if time.Now().Before(w.rotateAfter) {
		return false
	}
	if err := os.Rename(w.base, segmentPath(w.base)); err != nil {
		w.rotateAfter = time.Now().Add(rotateRetryInterval)
		return false
	}
	w.drop()
	_ = w.acquire() // recreate base now so readers always find it; a failure is retried by the next write
	select {
	case w.wake <- struct{}{}:
	default:
	}
	return true
}

// write appends p, splitting it at the threshold so one large write cannot
// push a segment past maxBytes.
func (w *rotatingLogWriter) write(p []byte) {
	fresh := int64(len(p))
	if w.lost > 0 {
		note := fmt.Sprintf("[auto: %d bytes of log output were lost to log write errors]\n", w.lost)
		p = append([]byte(note), p...)
	}
	for len(p) > 0 {
		n, err := w.writeSome(p)
		p = p[n:]
		if err != nil {
			w.lost += min(int64(len(p)), fresh)
			return
		}
	}
	w.lost = 0
}

// writeSome writes as much of p as fits in the current segment, rolling as
// soon as the threshold is reached.
func (w *rotatingLogWriter) writeSome(p []byte) (int, error) {
	if err := w.acquire(); err != nil {
		return 0, err
	}
	defer w.release()
	room := w.maxBytes - w.size()
	if room <= 0 {
		if w.rotateLocked() {
			return 0, nil
		}
		room = int64(len(p))
	}
	n, err := w.file.Write(p[:min(int64(len(p)), room)])
	if err == nil && w.size() >= w.maxBytes {
		w.rotateLocked()
	}
	return n, err
}

// copyFrom pumps the service stream into the log until EOF.
func (w *rotatingLogWriter) copyFrom(r io.Reader) error {
	buf := make([]byte, logWriterChunkBytes)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			w.write(buf[:n])
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// acquireCompressionSlot blocks until this process holds one of the
// MaxLogCompressions slots shared by all of this user's writers. The kernel
// frees a slot if its holder dies.
func acquireCompressionSlot() (func(), error) {
	for {
		for i := range MaxLogCompressions {
			path := filepath.Join(os.TempDir(), fmt.Sprintf("auto-log-compress-%d.%d.lock", os.Getuid(), i))
			slot, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				return nil, err
			}
			if syscall.Flock(int(slot.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
				return func() { _ = slot.Close() }, nil
			}
			_ = slot.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// notOpenElsewhere returns the paths no other process has open. A service
// started before rotation existed holds its log file directly and knows nothing
// of the writers' lock, so its file must not be removed. Any doubt counts as
// open. All paths share one lsof run, which costs about as much as one path.
func notOpenElsewhere(paths ...string) []string {
	if len(paths) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", append([]string{"-F", "pi", "--"}, paths...)...)
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1 || len(exit.Stderr) > 0) {
		return nil // lsof exits 1 silently when any of the files is not open
	}
	open, pid := map[string]bool{}, ""
	for _, field := range strings.Fields(string(out)) {
		switch {
		case field[0] == 'p':
			pid = field[1:]
		case field[0] == 'i' && pid != strconv.Itoa(os.Getpid()):
			open[field[1:]] = true
		}
	}
	var free []string
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && !open[strconv.FormatUint(stat.Ino, 10)] {
			free = append(free, path)
		}
	}
	return free
}

// zipHoldsLog reports whether zipPath is a readable archive of exactly the
// bytes in logPath.
func zipHoldsLog(zipPath, logPath string) (bool, error) {
	source, info, err := openLogSource(logPath)
	if err != nil {
		return false, err
	}
	defer func() { _ = source.Close() }()
	sum := crc32.NewIEEE()
	if _, err := io.Copy(sum, source); err != nil {
		return false, err
	}
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return false, nil
	}
	defer func() { _ = reader.Close() }()
	return len(reader.File) == 1 && reader.File[0].CRC32 == sum.Sum32() &&
		validateLogZip(zipPath, filepath.Base(logPath), info.Size()) == nil, nil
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

// syncPath fsyncs a file or directory.
func syncPath(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return file.Sync()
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
// returns the pipe write end the service (or daemon) should write to, plus a
// channel closed when the helper has finished and exited. The
// helper lives in its own session, so it survives the spawning process — a
// service keeps logging, rotating and compressing across a watch-daemon
// restart, and finishes draining its pipe when the service exits.
func (m *Manager) startLogWriter(logPath string) (*os.File, <-chan struct{}, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, nil, err
	}
	// Create the base file up front so log readers and spawn-failure scans
	// see it even before the helper's first write lands.
	pre, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, nil, err
	}
	_ = pre.Close()
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	cmd, err := logWriterHelperCommand(logPath, m.logRotateMaxBytes())
	if err != nil {
		_ = readEnd.Close()
		_ = writeEnd.Close()
		return nil, nil, err
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		_ = readEnd.Close()
		_ = writeEnd.Close()
		return nil, nil, err
	}
	defer func() { _ = devNull.Close() }()
	// Services inherit this pipe: a non-blocking one would fail their writes
	// with EAGAIN whenever the writer falls behind.
	if err := syscall.SetNonblock(int(writeEnd.Fd()), false); err != nil {
		_ = readEnd.Close()
		_ = writeEnd.Close()
		return nil, nil, err
	}
	cmd.Stdin = readEnd
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	if err := cmd.Start(); err != nil {
		_ = readEnd.Close()
		_ = writeEnd.Close()
		return nil, nil, err
	}
	_ = readEnd.Close()
	// Reap the helper when it exits (after its service's pipe reaches EOF and
	// compression has drained) so it never lingers as a zombie.
	exited := make(chan struct{})
	m.logWriters.Add(1)
	go func() {
		defer m.logWriters.Done()
		defer close(exited)
		_ = cmd.Wait()
	}()
	return writeEnd, exited, nil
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
	writeEnd, _, err := m.startLogWriter(m.daemonLogPath())
	if err != nil {
		return err
	}
	for _, fd := range []int{1, 2} {
		if err := syscall.Dup2(int(writeEnd.Fd()), fd); err != nil {
			_ = writeEnd.Close()
			return err
		}
	}
	// os.Stdout and os.Stderr keep using fds 1 and 2. Do not replace them:
	// collecting the old handles would close the descriptors.
	return writeEnd.Close()
}
