package manager

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArchiveOldLogsZipsPreviousDayAndLeavesToday(t *testing.T) {
	m := newTestManager(t)
	today := time.Now().Format("2006-01-02")
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	todayPath := writeNamedLog(t, m, "svc", today, "today-body\n")
	oldPath := writeNamedLog(t, m, "svc", yesterday, "old-body\n")

	if got := m.archiveOldLogs(0); got != 1 {
		t.Fatalf("archiveOldLogs = %d, want 1", got)
	}
	if _, err := os.Stat(todayPath); err != nil {
		t.Fatalf("today's log must remain: %v", err)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("yesterday's plain log should be removed, stat err=%v", err)
	}
	zipPath := oldPath + ".zip"
	assertZipContains(t, zipPath, filepath.Base(oldPath), "old-body\n")
}

func TestArchiveOldLogsIsIdempotentWhenZipExists(t *testing.T) {
	m := newTestManager(t)
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	oldPath := writeNamedLog(t, m, "svc", yesterday, "payload\n")
	if got := m.archiveOldLogs(0); got != 1 {
		t.Fatalf("first archiveOldLogs = %d, want 1", got)
	}
	if got := m.archiveOldLogs(0); got != 0 {
		t.Fatalf("second archiveOldLogs = %d, want 0", got)
	}
	assertZipContains(t, oldPath+".zip", filepath.Base(oldPath), "payload\n")
}

func TestArchiveOldLogsRespectsBudget(t *testing.T) {
	m := newTestManager(t)
	dayA := time.Now().AddDate(0, 0, -2).Format("2006-01-02")
	dayB := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	pathA := writeNamedLog(t, m, "svc", dayA, "a\n")
	pathB := writeNamedLog(t, m, "svc", dayB, "b\n")

	if got := m.archiveOldLogs(1); got != 1 {
		t.Fatalf("budgeted archiveOldLogs = %d, want 1", got)
	}
	plainLeft := 0
	for _, path := range []string{pathA, pathB} {
		if _, err := os.Stat(path); err == nil {
			plainLeft++
		}
	}
	if plainLeft != 1 {
		t.Fatalf("exactly one plain log should remain after budget 1, left=%d", plainLeft)
	}
	if got := m.archiveOldLogs(1); got != 1 {
		t.Fatalf("second budgeted pass = %d, want 1", got)
	}
	for _, path := range []string{pathA, pathB} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed after draining budget, err=%v", path, err)
		}
		assertZipContains(t, path+".zip", filepath.Base(path), "")
	}
}

func TestArchiveOldLogsZipsLegacyTimestampedLogs(t *testing.T) {
	m := newTestManager(t)
	dir := filepath.Join(m.logDir(), "legacy", "2026", "03")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(dir, "legacy_260325_222244.log")
	if err := os.WriteFile(path, []byte("legacy\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	if got := m.archiveOldLogs(0); got != 1 {
		t.Fatalf("archiveOldLogs = %d, want 1", got)
	}
	assertZipContains(t, path+".zip", filepath.Base(path), "legacy\n")
}

func TestParseDailyLogDate(t *testing.T) {
	day, ok := parseDailyLogDate("svc_2026-07-25.log")
	if !ok {
		t.Fatal("expected parse ok")
	}
	want := time.Date(2026, 7, 25, 0, 0, 0, 0, time.Local)
	if !day.Equal(want) {
		t.Fatalf("day = %v, want %v", day, want)
	}
	if _, ok := parseDailyLogDate("legacy_260325_222244.log"); ok {
		t.Fatal("legacy timestamped name must not parse as daily date")
	}
}

func TestArchiveLogFileRecoversFromExistingZip(t *testing.T) {
	m := newTestManager(t)
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	path := writeNamedLog(t, m, "svc", yesterday, "body\n")
	zipPath := path + ".zip"
	if err := writeLogZipAtomic(path, zipPath); err != nil {
		t.Fatalf("seed zip: %v", err)
	}
	// Leave the plain log in place to simulate a crash between zip and remove.
	if err := os.WriteFile(path, []byte("body\n"), 0o644); err != nil {
		t.Fatalf("rewrite plain: %v", err)
	}
	if err := archiveLogFile(path); err != nil {
		t.Fatalf("archiveLogFile recovery: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("plain log should be gone after recovery, err=%v", err)
	}
	assertZipContains(t, zipPath, filepath.Base(path), "body\n")
}

func TestWatchTickArchivesOldLogs(t *testing.T) {
	m := newTestManager(t)
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	oldPath := writeNamedLog(t, m, "svc", yesterday, "tick-body\n")
	m.WatchTick()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(oldPath); os.IsNotExist(err) {
			assertZipContains(t, oldPath+".zip", filepath.Base(oldPath), "tick-body\n")
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("watch archive pass did not zip %s in time", oldPath)
}

// TestWatchTickDoesNotRewalkIdleLogTree pins the CPU fix: a pass that finds no
// backlog must not be repeated on the very next one-second tick. Walking the
// log tree costs a full filepath.WalkDir (~76k files on a live box), so an
// unconditional per-tick pass burned ~28% of a core to discover nothing to do.
func TestWatchTickDoesNotRewalkIdleLogTree(t *testing.T) {
	m := newTestManager(t)
	// An idle tree: only today's live log, which is never archivable.
	writeNamedLog(t, m, "svc", time.Now().Format("2006-01-02"), "live\n")

	m.WatchTick()
	waitForArchivePass(t, m)
	first := m.logArchiveLastForTest()
	if first.IsZero() {
		t.Fatal("first watch tick must run an archive pass")
	}

	for i := 0; i < 5; i++ {
		m.WatchTick()
	}
	waitForArchivePass(t, m)
	if got := m.logArchiveLastForTest(); !got.Equal(first) {
		t.Fatalf("idle log tree was re-walked by a later tick: last pass moved %v -> %v", first, got)
	}
}

// TestLogArchiveDueRunsAgainOnBacklogDayRollAndInterval pins the three
// conditions that must still trigger a pass, so rate-limiting cannot strand a
// backlog or miss the day boundary where new logs become archivable.
func TestLogArchiveDueRunsAgainOnBacklogDayRollAndInterval(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name     string
		last     time.Time
		backlog  bool
		wantDue  bool
		checkNow time.Time
	}{
		{"never run", time.Time{}, false, true, now},
		{"just ran, idle", now, false, false, now},
		{"budget exhausted", now, true, true, now},
		{"day rolled", now.AddDate(0, 0, -1), false, true, now},
		{"interval elapsed", now.Add(-LogArchiveInterval), false, true, now},
		{"inside interval", now.Add(-LogArchiveInterval / 2), false, false, now},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestManager(t)
			m.logArchiveLast = tc.last
			m.logArchiveBacklog = tc.backlog
			if got := m.logArchiveDueLocked(tc.checkNow); got != tc.wantDue {
				t.Fatalf("logArchiveDueLocked = %v, want %v", got, tc.wantDue)
			}
		})
	}
}

// TestLogArchiveBacklogDrainsAcrossTicks pins that a budget-exhausting pass
// keeps running on subsequent ticks until the backlog is gone, and only then
// settles into the rate-limited idle state.
func TestLogArchiveBacklogDrainsAcrossTicks(t *testing.T) {
	m := newTestManager(t)
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	total := MaxLogArchivesPerWatchTick + 5
	for i := 0; i < total; i++ {
		writeNamedLog(t, m, fmt.Sprintf("svc%03d", i), yesterday, "body\n")
	}

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		m.WatchTick()
		waitForArchivePass(t, m)
		if countPlainLogs(t, m.logDir()) == 0 {
			break
		}
	}
	if n := countPlainLogs(t, m.logDir()); n != 0 {
		t.Fatalf("backlog did not drain across ticks: %d plain logs left", n)
	}

	m.logArchiveMu.Lock()
	backlog := m.logArchiveBacklog
	m.logArchiveMu.Unlock()
	if backlog {
		t.Fatal("drained backlog must clear logArchiveBacklog so the tree stops being re-walked")
	}
}

// logArchiveLastForTest returns when the last archive pass completed.
func (m *Manager) logArchiveLastForTest() time.Time {
	m.logArchiveMu.Lock()
	defer m.logArchiveMu.Unlock()
	return m.logArchiveLast
}

// waitForArchivePass blocks until no archive pass is in flight.
func waitForArchivePass(t *testing.T, m *Manager) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		m.logArchiveMu.Lock()
		busy := m.logArchiveBusy
		m.logArchiveMu.Unlock()
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("archive pass did not finish in time")
}

// countPlainLogs returns how many unarchived *.log files remain under dir.
func countPlainLogs(t *testing.T, dir string) int {
	t.Helper()
	count := 0
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return nil //nolint:nilerr // a partially built tree is not a test failure
		}
		if isPlainLogFile(path, entry) {
			count++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return count
}

// writeNamedLog creates a daily-named log with the given date suffix and body.
func writeNamedLog(t *testing.T, m *Manager, name, day, body string) string {
	t.Helper()
	parts := strings.Split(day, "-")
	if len(parts) != 3 {
		t.Fatalf("bad day %q", day)
	}
	dir := filepath.Join(m.logDir(), name, parts[0], parts[1])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%s_%s.log", name, day))
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	// A log from an earlier day was last written that day, not just now.
	if date, err := time.ParseInLocation("2006-01-02", day, time.Local); err == nil && date.Before(startOfLocalDay(time.Now())) {
		if err := os.Chtimes(path, date.Add(12*time.Hour), date.Add(12*time.Hour)); err != nil {
			t.Fatalf("set log time: %v", err)
		}
	}
	return path
}

// A service that started long ago and has only now ended leaves a log with an
// old date and recent lines. Those lines are not a week old and must be kept
// until they are.
func TestRetentionCountsFromTheLastLineNotTheStartDate(t *testing.T) {
	m := newTestManager(t)
	started := time.Now().AddDate(0, 0, -30).Format("2006-01-02")
	path := writeNamedLog(t, m, "longlived", started, "written today\n")
	set := func(days int) {
		when := time.Now().AddDate(0, 0, -days)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	set(6)
	m.archiveOldLogs(0)
	assertZipContains(t, path+".zip", filepath.Base(path), "written today\n")
	m.archiveOldLogs(0)
	assertZipContains(t, path+".zip", filepath.Base(path), "written today\n")

	if err := os.Remove(path + ".zip"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("written last week\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	set(8)
	m.archiveOldLogs(0)
	if fileSize(path) != 0 || fileSize(path+".zip") != 0 {
		t.Fatal("a log whose last line is 8 days old should be gone")
	}
}

func TestAnUnreadableOldArchiveIsKept(t *testing.T) {
	m := newTestManager(t)
	path := writeNamedLog(t, m, "svc", "2026-01-02", "x\n")
	if err := os.Rename(path, path+".zip"); err != nil {
		t.Fatal(err)
	}
	m.archiveOldLogs(0)
	if fileSize(path+".zip") == 0 {
		t.Fatal("an archive of unknown age was deleted")
	}
}

// assertZipContains checks that zipPath is a readable zip with entryName.
// When wantBody is non-empty the entry bytes must match exactly.
func assertZipContains(t *testing.T, zipPath, entryName, wantBody string) {
	t.Helper()
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("open zip %s: %v", zipPath, err)
	}
	defer func() { _ = reader.Close() }()
	if len(reader.File) != 1 {
		t.Fatalf("zip %s has %d entries, want 1", zipPath, len(reader.File))
	}
	file := reader.File[0]
	if file.Name != entryName {
		t.Fatalf("zip entry name = %q, want %q", file.Name, entryName)
	}
	if wantBody == "" {
		return
	}
	rc, err := file.Open()
	if err != nil {
		t.Fatalf("open entry: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read entry: %v", err)
	}
	if !bytes.Equal(got, []byte(wantBody)) {
		t.Fatalf("zip body = %q, want %q", got, wantBody)
	}
}

// TestArchiveSkipsDaemonOwnLog pins the evidence-preservation fix with a real
// open file descriptor, the way launchd holds the daemon's stdout: the
// archiver must leave <logs>/auto/auto.log alone even though it carries no
// date and was last written before today, because unlinking it sends every
// later supervision message to a deleted inode. Sibling dateless logs are
// still archived, so the skip is targeted rather than a blanket exemption.
func TestArchiveSkipsDaemonOwnLog(t *testing.T) {
	m := newTestManager(t)
	yesterday := time.Now().Add(-26 * time.Hour)

	daemonLog := filepath.Join(m.logDir(), "auto", "auto.log")
	if err := os.MkdirAll(filepath.Dir(daemonLog), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(daemonLog, []byte("Restarted svc with pid 1 after 2s backoff\n"), 0o644); err != nil {
		t.Fatalf("write daemon log: %v", err)
	}
	if err := os.Chtimes(daemonLog, yesterday, yesterday); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	// A dateless log belonging to a managed service, same shape, same age.
	otherLog := filepath.Join(m.logDir(), "svc", "svc.log")
	if err := os.MkdirAll(filepath.Dir(otherLog), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(otherLog, []byte("service output\n"), 0o644); err != nil {
		t.Fatalf("write service log: %v", err)
	}
	if err := os.Chtimes(otherLog, yesterday, yesterday); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	// Hold the daemon log open for append exactly as launchd does, then
	// archive, then keep writing through the same descriptor.
	handle, err := os.OpenFile(daemonLog, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open daemon log: %v", err)
	}
	defer func() { _ = handle.Close() }()

	m.archiveOldLogs(0)

	if _, err := handle.WriteString("Restarted svc with pid 2 after 4s backoff\n"); err != nil {
		t.Fatalf("write through held descriptor: %v", err)
	}

	if _, err := os.Stat(daemonLog + ".zip"); err == nil {
		t.Fatal("the daemon's own log must never be archived")
	}
	data, err := os.ReadFile(daemonLog)
	if err != nil {
		t.Fatalf("daemon log must still exist at its path: %v", err)
	}
	if !strings.Contains(string(data), "pid 2 after 4s backoff") {
		t.Fatalf("messages written after the archive pass must still reach the daemon log, got:\n%s", data)
	}

	if _, err := os.Stat(otherLog + ".zip"); err != nil {
		t.Fatalf("an ordinary dateless service log should still be archived: %v", err)
	}
	if _, err := os.Stat(otherLog); !os.IsNotExist(err) {
		t.Fatalf("an archived service log should be removed, stat err = %v", err)
	}
}

// TestArchiveOldLogsKeepsALogALiveServiceIsStillWriting is the midnight
// regression: a long-lived service writes through the daily log it was handed
// at spawn. Archiving that file unlinked it under the running process, so every
// later line went to a deleted inode and the service stopped logging until its
// next restart. The held log must survive while the process lives, keep
// receiving output, and be archived once the process is gone.
func TestArchiveOldLogsKeepsALogALiveServiceIsStillWriting(t *testing.T) {
	m := newTestManager(t)
	mustAdd(t, m, "longlived", "/bin/sh -c 'while true; do echo tick; sleep 0.1; done'", nil)
	if _, err := m.StartProcess("longlived"); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = m.StopProcess("longlived", true) })
	held := m.loadStateFile().Processes["longlived"].LogPath
	if held == "" {
		t.Fatal("started service recorded no log path")
	}
	// The service was spawned "yesterday": its held log carries that date, as
	// it does on a real host after midnight.
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	dated := strings.Replace(held, time.Now().Format("2006-01-02"), yesterday, 1)
	if err := os.MkdirAll(filepath.Dir(dated), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(held, dated); err != nil {
		t.Fatal(err)
	}
	m.mutateProcess("longlived", func(p *Process) { p.LogPath = dated })
	other := writeNamedLog(t, m, "finished", yesterday, "done\n")

	if got := m.archiveOldLogs(0); got != 1 {
		t.Fatalf("archiveOldLogs = %d, want only the finished service's log", got)
	}
	if _, err := os.Stat(other + ".zip"); err != nil {
		t.Fatalf("finished service's old log not archived: %v", err)
	}
	before := fileSize(dated)
	deadline := time.Now().Add(5 * time.Second)
	for fileSize(dated) <= before {
		if time.Now().After(deadline) {
			t.Fatalf("live service stopped writing to its held log %s", dated)
		}
		time.Sleep(50 * time.Millisecond)
	}

	if err := m.StopProcess("longlived", true); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got := m.archiveOldLogs(0); got != 1 {
		t.Fatalf("archiveOldLogs after exit = %d, want the released log archived", got)
	}
	if _, err := os.Stat(dated); !os.IsNotExist(err) {
		t.Fatalf("released log should be archived, stat err=%v", err)
	}
}

// TestLogArchiveRetentionIsExactlySevenDays pins the owner-directed retention
// window (2026-12-28: "any logs older than 1 week can go").
func TestLogArchiveRetentionIsExactlySevenDays(t *testing.T) {
	if LogArchiveRetention != 7*24*time.Hour {
		t.Fatalf("LogArchiveRetention = %s, want exactly 7 days", LogArchiveRetention)
	}
}

// TestArchiveOldLogsExpiresArchivesOlderThanSevenDays proves the exact boundary
// with synthetic fixtures: a 7d+1 archive is deleted, a 7d-1 archive survives,
// and recent archives (yesterday) are untouched. Archives are produced by the
// real archive pass from dated logs, so the test exercises the real path.
func TestArchiveOldLogsExpiresArchivesOlderThanSevenDays(t *testing.T) {
	m := newTestManager(t)
	day := func(n int) string { return time.Now().AddDate(0, 0, -n).Format("2006-01-02") }
	// Plain dated logs the pass will zip into archives on the first run.
	expirePath := writeNamedLog(t, m, "svc", day(8), "gone\n")
	keepPath := writeNamedLog(t, m, "svc", day(6), "kept\n")
	recentPath := writeNamedLog(t, m, "svc", day(1), "recent\n")

	// First pass archives all three; none is older than 7 days AS AN ARCHIVE
	// yet only by date, so the 8-day-old one must already be expired in the
	// same walk, while the 6-day and 1-day ones remain as .zip.
	m.archiveOldLogs(0)
	if _, err := os.Stat(expirePath + ".zip"); !os.IsNotExist(err) {
		t.Fatalf("8-day-old archive should be expired, stat err=%v", err)
	}
	for _, p := range []string{keepPath + ".zip", recentPath + ".zip"} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("archive within the window must remain: %s: %v", p, err)
		}
	}
	// Idempotent: a second pass changes nothing and does not fail.
	m.archiveOldLogs(0)
	if _, err := os.Stat(keepPath + ".zip"); err != nil {
		t.Fatalf("second pass removed a within-window archive: %v", err)
	}
}

// TestArchiveOldLogsNeverExpiresAnUndatedArchive proves unknown age is kept,
// not guessed: a .log.zip with no parseable date survives every pass.
func TestArchiveOldLogsNeverExpiresAnUndatedArchive(t *testing.T) {
	m := newTestManager(t)
	dir := filepath.Join(m.root, "output", "logs", "svc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	undated := filepath.Join(dir, "notes.log.zip")
	if err := os.WriteFile(undated, []byte("zip"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Backdate it far past the window so an mtime-based guess would remove it.
	old := time.Now().AddDate(0, 0, -400)
	if err := os.Chtimes(undated, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	m.archiveOldLogs(0)
	if _, err := os.Stat(undated); err != nil {
		t.Fatalf("undated archive must be kept regardless of mtime: %v", err)
	}
}

// TestArchiveOldLogsKeepsLiveWriterLog proves the live-writer guard still holds
// when expiry is active: a dated log a live managed process is writing through
// is neither archived nor expired.
func TestArchiveOldLogsKeepsLiveWriterLog(t *testing.T) {
	m := newTestManager(t)
	old := time.Now().AddDate(0, 0, -10).Format("2006-01-02")
	livePath := writeNamedLog(t, m, "svc", old, "still writing\n")
	// Register it as the log of a live managed process (our own PID), so
	// liveLogPaths must treat it as held open and never archive or expire it.
	started := processStartTime(os.Getpid())
	m.saveStateFile(&stateFile{Processes: map[string]*Process{
		"svc": {LogPath: livePath, Pid: intPtr(os.Getpid()), StartTime: &started},
	}})
	m.archiveOldLogs(0)
	if _, err := os.Stat(livePath); err != nil {
		t.Fatalf("live writer's log was removed: %v", err)
	}
	if _, err := os.Stat(livePath + ".zip"); !os.IsNotExist(err) {
		t.Fatalf("live writer's log must not be archived either")
	}
}
