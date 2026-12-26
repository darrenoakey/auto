package manager

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// legacyService starts a service the way auto did before rotation: it holds
// logPath directly, with no writer. The log starts out over the threshold. The
// service and any replacement print "<their pid>-<n>" lines while serving port.
func legacyService(t *testing.T, m *Manager, port int, logPath, prefill string) int {
	t.Helper()
	command := fmt.Sprintf("/bin/sh -c 'i=0; while :; do i=$((i+1)); echo $$-$i; sleep 0.05; done & exec %s'", holderCommand(port, true))
	mustAdd(t, m, "legacy", command, intPtr(port))
	if err := os.WriteFile(logPath, []byte(prefill), 0o644); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	service := exec.Command("/bin/sh", "-c", "exec "+command)
	service.Stdout, service.Stderr = file, file
	service.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	pid := service.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
	go func() { _ = service.Wait() }()
	m.recordStarted("legacy", pid, logPath)
	waitForServing(t, port)
	return pid
}

// countRefusals dials port until stopped and returns how many dials were refused.
func countRefusals(port int) func() int {
	stop, result := make(chan struct{}), make(chan int)
	go func() {
		refused := 0
		for {
			select {
			case <-stop:
				result <- refused
				return
			case <-time.After(5 * time.Millisecond):
			}
			connection, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
			if err == nil {
				_ = connection.Close()
			} else if errors.Is(err, syscall.ECONNREFUSED) {
				refused++
			}
		}
	}()
	return func() int { close(stop); return <-result }
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

// waitForGrowth proves something is still writing to path.
func waitForGrowth(t *testing.T, path string) {
	t.Helper()
	before, deadline := fileSize(path), time.Now().Add(10*time.Second)
	for fileSize(path) <= before {
		if time.Now().After(deadline) {
			t.Fatalf("nothing is writing to %s any more", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func readZip(t *testing.T, path string) string {
	t.Helper()
	reader, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	entry, err := reader.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(entry)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// assertUnbroken requires text to be prefill, then pid's lines 1, 2, 3 ... with
// none missing. The last line may be cut short by the kill.
func assertUnbroken(t *testing.T, text, prefill string, pid int) {
	t.Helper()
	rest, ok := strings.CutPrefix(text, prefill)
	if !ok {
		t.Fatal("the output from before the replacement is missing")
	}
	rest = strings.Replace(rest, "READY\n", "", 1) // printed once by porthelper
	lines := strings.Split(rest, "\n")
	if len(lines) < 4 {
		t.Fatalf("only %d lines", len(lines))
	}
	for i, line := range lines[:len(lines)-1] {
		if line != fmt.Sprintf("%d-%d", pid, i+1) {
			t.Fatalf("line %d = %q", i+1, line)
		}
	}
}

// stopOld ends the replaced instance, as the last step of an overlap restart.
func stopOld(t *testing.T, m *Manager, pid int) {
	t.Helper()
	if err := m.terminateProcessGroup("legacy", pid, pid); err != nil {
		t.Fatal(err)
	}
}

// Most running services were started on an earlier day, so a replacement gets a
// new file and leaves the oversized one to the archive pass. That pass must not
// remove it while the old instance is still writing, although the service's
// record already names the new log.
func TestLegacyLogFromAnEarlierDayOutlivesItsReplacement(t *testing.T) {
	m := newTestManager(t)
	m.logRotateMaxBytesOverride = 200
	prefill := strings.Repeat("before\n", 60)
	today := time.Now().Format("2006-01-02")
	old := strings.Replace(m.dailyLogPath("legacy"), today, "2026-01-02", 1)
	port := freePort(t)
	oldPid := legacyService(t, m, port, old, prefill)
	original, refusals := inode(t, old), countRefusals(port)

	newPid, err := m.spawnReplacement("legacy")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.StopProcess("legacy", true) })
	for range 5 {
		m.archiveOldLogs(0)
		if inode(t, old) != original {
			t.Fatal("the live log was replaced")
		}
	}
	waitForGrowth(t, old)

	stopOld(t, m, oldPid)
	if got := m.archiveOldLogs(0); got != 1 {
		t.Fatalf("archived %d logs after the old instance ended, want 1", got)
	}
	if refused := refusals(); refused != 0 {
		t.Fatalf("%d connections were refused", refused)
	}
	assertUnbroken(t, readZip(t, old+".zip"), prefill, oldPid)
	if pid, alive := m.Status("legacy"); !alive || pid != newPid {
		t.Fatalf("Status = (%d, %v), want %d", pid, alive, newPid)
	}
	waitForRotation(t, m, 2)
}

// A replacement on the same day shares the file name. Its writer renames the
// oversized file whole; the old instance keeps writing to it until it ends.
func TestLegacyLogFromTheSameDayIsRenamedNotCopied(t *testing.T) {
	m := newTestManager(t)
	m.logRotateMaxBytesOverride = 200
	prefill := strings.Repeat("before\n", 60)
	base := m.dailyLogPath("legacy")
	port := freePort(t)
	oldPid := legacyService(t, m, port, base, prefill)
	original, refusals := inode(t, base), countRefusals(port)

	if _, err := m.spawnReplacement("legacy"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.StopProcess("legacy", true) })
	held := closedSegmentPaths(base)
	if len(held) == 0 || inode(t, held[0]) != original {
		t.Fatalf("oversized log was not renamed whole: %v", held)
	}
	waitForRotation(t, m, 2)
	waitForGrowth(t, held[0])

	stopOld(t, m, oldPid)
	deadline := time.Now().Add(20 * time.Second)
	for fileSize(held[0]+".zip") == 0 || fileSize(held[0]) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the old instance's segment was never compressed")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if refused := refusals(); refused != 0 {
		t.Fatalf("%d connections were refused", refused)
	}
	assertUnbroken(t, readZip(t, held[0]+".zip"), prefill, oldPid)
}

// waitForRotation waits until the running service has count compressed segments.
func waitForRotation(t *testing.T, m *Manager, count int) {
	t.Helper()
	base, deadline := m.latestLogPath("legacy"), time.Now().Add(20*time.Second)
	for len(segmentZips(t, base)) < count {
		if time.Now().After(deadline) {
			t.Fatalf("replacement has %d compressed segments, want %d", len(segmentZips(t, base)), count)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A process can outlive its service's registration. Its log is still in use even
// though no service in the state file names it.
func TestArchiveKeepsALogHeldByAnUnregisteredProcess(t *testing.T) {
	m := newTestManager(t)
	path := writeNamedLog(t, m, "removed", "2026-01-02", "line\n")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	holder := exec.Command("/bin/sleep", "60")
	holder.Stdout = file
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	free := writeNamedLog(t, m, "finished", "2026-01-02", "done\n")
	if got := m.archiveOldLogs(0); got != 1 || fileSize(path) == 0 || fileSize(free) != 0 {
		t.Fatalf("archived %d logs, held log size %d; want only the unused log archived", got, fileSize(path))
	}
	_ = holder.Process.Kill()
	_ = holder.Wait()
	if got := m.archiveOldLogs(0); got != 1 {
		t.Fatalf("archived %d logs after release, want 1", got)
	}
}
