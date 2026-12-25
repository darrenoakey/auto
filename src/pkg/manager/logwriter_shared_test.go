package manager

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// allLogText reassembles every segment archive, raw segment and live file.
func allLogText(t *testing.T, base string) string {
	t.Helper()
	segments, live := segmentContents(t, base)
	text := string(joined(segments, live))
	for _, raw := range closedSegmentPaths(base) {
		data, err := os.ReadFile(raw)
		if err != nil {
			t.Fatal(err)
		}
		text += string(data)
	}
	return text
}

// Overlap restart runs two writers on one daily log. Output from the older
// instance after the newer one rolls the file must not be deleted with it.
func TestTwoWritersOnOneLogLoseNothing(t *testing.T) {
	base := filepath.Join(t.TempDir(), "svc_2026-01-02.log")
	oldR, oldW := io.Pipe()
	newR, newW := io.Pipe()
	done := make(chan error, 2)
	go func() { done <- RunLogWriter(oldR, base, 100) }()
	_, _ = io.WriteString(oldW, "old-before\n")
	time.Sleep(100 * time.Millisecond)
	go func() { done <- RunLogWriter(newR, base, 100) }()
	_, _ = io.WriteString(newW, strings.Repeat("n", 120))
	time.Sleep(300 * time.Millisecond)
	_, _ = io.WriteString(oldW, "old-after\n")
	_ = oldW.Close()
	_ = newW.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	text := allLogText(t, base)
	for _, want := range []string{"old-before", "old-after"} {
		if !strings.Contains(text, want) {
			t.Errorf("lost %q", want)
		}
	}
	if got := strings.Count(text, "n"); got != 120 {
		t.Errorf("new writer bytes = %d, want 120", got)
	}
}

// A service started before rotation existed holds the file directly. Its
// segment must stay raw until it lets go.
func TestSegmentHeldByLegacyProcessIsNotRemoved(t *testing.T) {
	base := filepath.Join(t.TempDir(), "svc_2026-01-02.log")
	if err := os.WriteFile(base, []byte(strings.Repeat("o", 150)), 0o644); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(base, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	holder := exec.Command("/bin/sh", "-c", "read x; echo legacy-tail")
	stdin, _ := holder.StdinPipe()
	holder.Stdout = file
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	if err := RunLogWriter(strings.NewReader("fresh\n"), base, 100); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(stdin, "go\n")
	_ = holder.Wait()
	if !strings.Contains(allLogText(t, base), "legacy-tail") {
		t.Fatal("output of the still-running legacy process was deleted")
	}
	if held := closedSegmentPaths(base); len(held) != 1 {
		t.Fatalf("raw segments while held = %v, want 1", held)
	}
	if err := RunLogWriter(strings.NewReader("later\n"), base, 100); err != nil {
		t.Fatal(err)
	}
	if raw := closedSegmentPaths(base); len(raw) != 0 {
		t.Fatalf("released segment was not compressed: %v", raw)
	}
}

// A log file error must not end the writer: that breaks the service's pipe.
func TestWriterKeepsDrainingWhenLogCannotBeWritten(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(dir, "svc_2026-01-02.log")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { err := RunLogWriter(r, base, 100); _ = r.Close(); done <- err }()
	_, _ = io.WriteString(w, "a\n")
	time.Sleep(100 * time.Millisecond)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o755) }()
	for i := 0; i < 5; i++ {
		if _, err := io.WriteString(w, strings.Repeat("b", 60)); err != nil {
			t.Fatalf("service write %d failed: %v", i, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = w.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(allLogText(t, base), "b"); got != 300 {
		t.Fatalf("log holds %d of 300 bytes written while rollover was failing", got)
	}
}

// The watcher's fd 1 must survive garbage collection after the redirect.
func TestDaemonRedirectSurvivesGC(t *testing.T) {
	if root := os.Getenv("AUTO_TEST_REDIRECT_ROOT"); root != "" {
		if err := New(root).RedirectDaemonLog(); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 5; i++ {
			runtime.GC()
			time.Sleep(20 * time.Millisecond)
		}
		_, err := os.NewFile(1, "fd1").WriteString("after-gc\n")
		if err != nil {
			os.Exit(7)
		}
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDaemonRedirectSurvivesGC$")
	cmd.Env = append(os.Environ(), "AUTO_TEST_REDIRECT_ROOT="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fd 1 unusable after GC: %v %s", err, out)
	}
	time.Sleep(200 * time.Millisecond)
}

// Output that cannot be written is reported once the log is writable again.
func TestWriterReportsLostOutput(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "logs")
	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(blocked, "svc_2026-01-02.log")
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- RunLogWriter(r, base, 1000) }()
	_, _ = io.WriteString(w, "12345")
	_, _ = io.WriteString(w, "") // returns once the first write was handled
	time.Sleep(50 * time.Millisecond)
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, "back\n")
	_ = w.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if text := allLogText(t, base); !strings.Contains(text, "5 bytes of log output were lost") || !strings.HasSuffix(text, "back\n") {
		t.Fatalf("log = %q", text)
	}
}

// Archiving a log whose name already has an archive of other output keeps both.
func TestArchiveKeepsAnExistingDifferentArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "svc_2026-01-02.log")
	for _, body := range []string{"aaaa\n", "bbbb\n"} { // same size on purpose
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := archiveLogFile(path); err != nil {
			t.Fatal(err)
		}
	}
	assertZipContains(t, path+".zip", filepath.Base(path), "aaaa\n")
	others := segmentZips(t, path)
	if len(others) != 1 {
		t.Fatalf("second archive missing: %v", others)
	}
	assertZipContains(t, others[0], filepath.Base(path), "bbbb\n")
}

// A child that dies at once must have its last words in the log when the
// spawn returns, because the retry decision reads them; and its stdout must be
// blocking, or a slow writer turns into EAGAIN.
func TestSpawnedChildOutputIsDrainedAndStdoutBlocks(t *testing.T) {
	m := newTestManager(t)
	script := `exec /usr/bin/perl -e 'use Fcntl; print "nonblock=", (fcntl(STDOUT,F_GETFL,0) & O_NONBLOCK) ? 1 : 0, "\n"'`
	_, logPath, offset, err := m.spawnOnce("brief", script, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := logTailSince(logPath, offset); got != "nonblock=0\n" {
		t.Fatalf("log when spawn returned = %q", got)
	}
}
