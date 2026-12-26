package manager

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// longLineChildren forks two children that write numbered lines of ARGV[0]
// bytes to the inherited stdout, one write per line, in bursts so they collide.
// When ARGV[1]/stop appears, each records its line count there and exits.
const longLineChildren = `
my ($size, $dir) = @ARGV;
for my $tag ("a", "b") {
  next if fork;
  my $n = 0;
  until (-e "$dir/stop") {
    for (1 .. 10) {
      my $head = "$tag " . ++$n . " ";
      my $line = $head . $tag x ($size - 1 - length $head) . "\n";
      syswrite(STDOUT, $line) == $size or exit 3;
    }
    select(undef, undef, undef, 0.02);
  }
  open(my $f, ">", "$dir/$tag.part") or exit 4;
  print $f $n;
  close $f;
  rename("$dir/$tag.part", "$dir/$tag");
  exit 0;
}
sleep 60;
`

func until(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

func logInode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("the log in use is gone: %v", err)
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

// A service's main process has ended, but two of its children still write long
// lines straight to its log from an earlier day. No live service names that log.
// It must stay until both children let go, then be archived whole.
func TestArchiveWaitsForOrphanedChildrenWritingLongLines(t *testing.T) {
	for _, size := range []int{3000, 20000} {
		t.Run(fmt.Sprintf("%d-byte lines", size), func(t *testing.T) {
			m, dir := newTestManager(t), t.TempDir()
			path := writeNamedLog(t, m, "svc", "2026-01-02", "before\n")
			free := writeNamedLog(t, m, "finished", "2026-01-02", "done\n")
			original := logInode(t, path)
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			service := exec.Command("/usr/bin/perl", "-e", longLineChildren, fmt.Sprint(size), dir)
			service.Stdout, service.Stderr = file, file
			service.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := service.Start(); err != nil {
				t.Fatal(err)
			}
			_ = file.Close()
			pid := service.Process.Pid
			t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
			mustAdd(t, m, "svc", "sleep 1", nil)
			m.recordStarted("svc", pid, path)
			until(t, "both children writing", func() bool {
				data, _ := os.ReadFile(path)
				return strings.Contains(string(data), "\na 1 ") && strings.Contains(string(data), "\nb 1 ")
			})
			_ = service.Process.Kill()
			_ = service.Wait()

			if got := m.archiveOldLogs(0); got != 1 || fileSize(free+".zip") == 0 {
				t.Fatalf("archived %d logs, want only the finished service's", got)
			}
			for range 2 {
				before := fileSize(path)
				until(t, "children still writing to the log", func() bool { return fileSize(path) > before })
				if got := m.archiveOldLogs(0); got != 0 || logInode(t, path) != original || fileSize(path+".zip") != 0 {
					t.Fatalf("archived %d logs while the children were writing", got)
				}
			}

			if err := os.WriteFile(filepath.Join(dir, "stop"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			until(t, "the released log archived", func() bool { return m.archiveOldLogs(0) == 1 })
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("raw log still present: %v", err)
			}
			assertWholeLines(t, path+".zip", size, dir)
		})
	}
}

// assertWholeLines requires the archive to hold "before", then every line each
// child wrote: full length, unmixed, in order, up to its recorded count.
func assertWholeLines(t *testing.T, zipPath string, size int, dir string) {
	t.Helper()
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	entry, err := reader.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(entry) // reading to the end checks the CRC
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if lines[0] != "before" {
		t.Fatalf("first line = %.40q", lines[0])
	}
	last := map[string]int{}
	for _, line := range lines[1:] {
		tag := line[:1]
		head := fmt.Sprintf("%s %d ", tag, last[tag]+1)
		if len(line) != size-1 || line != head+strings.Repeat(tag, size-1-len(head)) {
			t.Fatalf("after %v: broken line of %d bytes: %.40q", last, len(line), line)
		}
		last[tag]++
	}
	for _, tag := range []string{"a", "b"} {
		if count, err := os.ReadFile(filepath.Join(dir, tag)); err != nil || string(count) != fmt.Sprint(last[tag]) {
			t.Fatalf("child %s wrote %s lines, archive has %d (%v)", tag, count, last[tag], err)
		}
	}
	t.Logf("%d and %d whole lines", last["a"], last["b"])
}

// A log renamed to a rolled segment has no date of its own, so the pass goes by
// its last write. A quiet process can still hold it open.
func TestArchiveKeepsARenamedLogUntilItIsClosed(t *testing.T) {
	m := newTestManager(t)
	base := writeNamedLog(t, m, "svc", "2026-01-02", "line\n")
	path := strings.TrimSuffix(base, ".log") + ".20260102T030405.000000000Z-1.log"
	if err := os.Rename(base, path); err != nil {
		t.Fatal(err)
	}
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
	t.Cleanup(func() { _ = holder.Process.Kill() })
	old := time.Now().AddDate(0, 0, -3)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if got := m.archiveOldLogs(0); got != 0 || fileSize(path) == 0 {
		t.Fatalf("archived %d logs, want the open one kept", got)
	}
	_ = holder.Process.Kill()
	_ = holder.Wait()
	if got := m.archiveOldLogs(0); got != 1 {
		t.Fatalf("archived %d logs after release, want 1", got)
	}
	assertZipContains(t, path+".zip", filepath.Base(path), "line\n")
}

// If lsof reports a problem its answer is incomplete, so nothing may be archived.
func TestClosedLogsFailsRatherThanGuess(t *testing.T) {
	m := newTestManager(t)
	path := writeNamedLog(t, m, "svc", "2026-01-02", "line\n")
	if closed, err := closedLogs([]string{path, path + ".missing"}); err == nil || closed != nil {
		t.Fatalf("closedLogs = %v, %v; want an error", closed, err)
	}
}
