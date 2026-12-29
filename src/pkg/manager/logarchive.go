package manager

import (
	"archive/zip"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// MaxLogArchivesPerWatchTick bounds how many old .log files one watch tick
	// may zip, so a multi-gigabyte backlog cannot stall crash supervision.
	MaxLogArchivesPerWatchTick = 40

	// LogArchiveInterval bounds how often an idle log tree is re-walked. A pass
	// costs a full filepath.WalkDir of the log tree, which grows without bound
	// (one dir per service per month, one .log.zip per service per day: ~76k
	// files / 878 dirs on the author's box). New work only appears at a local
	// day boundary, but the watch loop ticks once per second, so walking on
	// every tick burned ~28% of a core forever to discover nothing to do. A
	// pass that finds a backlog is repeated immediately; an idle one waits for
	// the day to roll or this interval to elapse, whichever comes first.
	LogArchiveInterval = time.Hour

	// LogArchiveRetention is how long a zipped log archive (.log.zip) is kept
	// before it is deleted. Owner direction 2026-12-28: "any logs older than 1
	// week can go". Only dated archives are expired, never a plain .log a live
	// process may still be writing, and never an archive whose date cannot be
	// parsed (unknown age is kept, not guessed).
	LogArchiveRetention = 7 * 24 * time.Hour

	// MaxLogExpiryPerWalk bounds how many expired archives one pass may remove,
	// mirroring MaxLogArchivesPerWatchTick so a large backlog cannot stall the
	// watch loop.
	MaxLogExpiryPerWalk = 40
)

// maybeArchiveOldLogs zips previous-day (and older) process logs in the
// background at most once at a time, and only when a pass is actually due
// (see logArchiveDueLocked). Today's live daily log is never touched.
// After zipping, the same pass expires the zipped archives themselves once
// they are older than LogArchiveRetention, so the log tree holds at most a
// rolling week of history plus today.
func (m *Manager) maybeArchiveOldLogs() {
	m.logArchiveMu.Lock()
	if m.logArchiveBusy || !m.logArchiveDueLocked(time.Now()) {
		m.logArchiveMu.Unlock()
		return
	}
	m.logArchiveBusy = true
	m.logArchiveDone = make(chan struct{})
	done := m.logArchiveDone
	m.logArchiveMu.Unlock()
	go m.runLogArchivePass(done)
}

// logArchiveDueLocked reports whether a walk of the log tree is worth doing
// now. Callers must hold logArchiveMu.
//
// A pass is due when the daemon has not walked since boot, when the previous
// pass exhausted its budget (a backlog is still draining, so keep going), when
// the local calendar day has rolled since the last pass (today's logs just
// became archivable), or when LogArchiveInterval has elapsed as a backstop for
// logs that arrive by other means.
func (m *Manager) logArchiveDueLocked(now time.Time) bool {
	if m.logArchiveLast.IsZero() || m.logArchiveBacklog {
		return true
	}
	if !startOfLocalDay(now).Equal(startOfLocalDay(m.logArchiveLast)) {
		return true
	}
	return !now.Before(m.logArchiveLast.Add(LogArchiveInterval))
}

// runLogArchivePass drains a budgeted batch of old logs, then records when the
// pass ran and whether it hit its budget, and clears the busy flag so a later
// tick can continue the backlog.
func (m *Manager) runLogArchivePass(done chan struct{}) {
	defer close(done)
	archived := m.archiveOldLogs(MaxLogArchivesPerWatchTick)
	m.logArchiveMu.Lock()
	m.logArchiveLast = time.Now()
	m.logArchiveBacklog = archived >= MaxLogArchivesPerWatchTick
	m.logArchiveBusy = false
	m.logArchiveMu.Unlock()
	if archived > 0 {
		fmt.Printf("Archived %d old log file(s) to zip\n", archived)
	}
}

// WaitForLogArchive waits for the currently running background log-archive
// pass, if any. It is useful before releasing an ephemeral manager root.
func (m *Manager) WaitForLogArchive() {
	m.logArchiveMu.Lock()
	done := m.logArchiveDone
	m.logArchiveMu.Unlock()
	if done != nil {
		<-done
	}
}

// archiveOldLogs zips up to limit eligible .log files under the log tree.
// limit <= 0 means no budget (archive every eligible file). Returns how many
// files were archived. Safe to call concurrently with process supervision:
// today's active daily log is skipped by date, and a dated log that a live
// managed process is still writing through is never archived (see
// liveLogPaths).
func (m *Manager) archiveOldLogs(limit int) int {
	today := startOfLocalDay(time.Now())
	held := m.liveLogPaths()
	archived := 0
	expired := 0
	// Inspect the log tree WITHOUT creating it: logDir() is a creating getter
	// (spawn paths rely on that), but this pass runs in a background goroutine
	// that can easily outlive the test (or daemon shutdown) that triggered it,
	// and re-creating the tree mid-RemoveAll made ephemeral roots flakily
	// fail their cleanup with "directory not empty". A missing tree has
	// nothing to archive.
	logRoot := filepath.Join(m.root, "output", "logs")
	if _, err := os.Stat(logRoot); err != nil {
		return 0
	}
	_ = filepath.WalkDir(logRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return nil
		}
		if limit > 0 && archived >= limit {
			return fs.SkipAll
		}
		if !isPlainLogFile(path, entry) {
			// A zipped archive: expire it once it is older than the retention
			// window. Archives are only ever produced by this pass from an
			// already-closed dated log, so no live writer can hold one open.
			if expired < MaxLogExpiryPerWalk && isExpiredLogArchive(path, entry, today) {
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					fmt.Printf("Failed to expire log archive %s: %v\n", path, err)
				} else {
					expired++
				}
			}
			return nil
		}
		if path == m.daemonLogPath() || held[path] {
			return nil
		}
		if !shouldArchiveLog(path, today) {
			return nil
		}
		if err := archiveLogFile(path); err != nil {
			fmt.Printf("Failed to archive log %s: %v\n", path, err)
			return nil
		}
		archived++
		// A log that is already past the retention window when it is
		// archived has no useful life as an archive: expire it in the same
		// step rather than leaving a .log.zip the walk has already passed
		// for the next pass. This keeps the boundary exact.
		if expired < MaxLogExpiryPerWalk {
			if info, err := os.Stat(path + ".zip"); err == nil && isExpiredLogArchive(path+".zip", fileInfoDirEntry{info}, today) {
				if err := os.Remove(path + ".zip"); err != nil && !os.IsNotExist(err) {
					fmt.Printf("Failed to expire log archive %s: %v\n", path+".zip", err)
				} else {
					expired++
				}
			}
		}
		return nil
	})
	return archived
}

// liveLogPaths is the set of log files still open as the stdout/stderr of a
// live managed process. A service is handed its daily log file once, at spawn,
// and writes through that descriptor for as long as it runs. Archiving that
// file after midnight unlinked it under the running service: every later line
// went to a deleted inode and a long-lived service (the dazup updater, the
// desktop shell) silently stopped logging until its next restart. Such a log
// keeps its spawn date in its name and is archived after the process exits.
func (m *Manager) liveLogPaths() map[string]bool {
	held := map[string]bool{}
	for _, p := range m.loadStateFile().Processes {
		if p == nil || p.Isolate || p.LogPath == "" || p.Pid == nil {
			continue
		}
		if isOurProcess(*p.Pid, p.StartTime) {
			held[p.LogPath] = true
		}
	}
	return held
}

// daemonLogPath is the watch daemon's own stdout/stderr file, fixed by the
// LaunchAgent this project installs (see pkg/install). launchd opens it once
// at load and never reopens it, so archiving it unlinks the file the live
// daemon is still writing through: supervision output then goes to a deleted
// inode and the operator record of every restart silently disappears. It also
// has no date in its name, so the daily-log guard cannot protect it — the
// mtime branch archives it at the first pass after any midnight whose last
// message landed before the day rolled. Never archive it.
func (m *Manager) daemonLogPath() string {
	return filepath.Join(m.logDir(), "auto", "auto.log")
}

// isPlainLogFile reports whether entry is a regular *.log file (not a .log.zip).
func isPlainLogFile(path string, entry fs.DirEntry) bool {
	if !entry.Type().IsRegular() {
		return false
	}
	name := entry.Name()
	return strings.HasSuffix(name, ".log") && !strings.HasSuffix(name, ".log.zip")
}

// fileInfoDirEntry adapts an os.FileInfo to fs.DirEntry for the archive
// predicates, which only consult Type() and Name().
type fileInfoDirEntry struct{ info os.FileInfo }

func (d fileInfoDirEntry) Name() string               { return d.info.Name() }
func (d fileInfoDirEntry) IsDir() bool                { return d.info.IsDir() }
func (d fileInfoDirEntry) Type() fs.FileMode          { return d.info.Mode().Type() }
func (d fileInfoDirEntry) Info() (os.FileInfo, error) { return d.info, nil }

// isExpiredLogArchive reports whether entry is a dated .log.zip whose last line
// is older than the retention window measured from today. The date in the name is
// only the day the service started: a service that ran for weeks has recent lines
// under an old date. An archive with no parseable date, or whose last write
// cannot be read, is never expired: unknown age is kept, not guessed. The
// daemon's own log is a plain .log (not a zip) so it can never reach here.
func isExpiredLogArchive(path string, entry fs.DirEntry, today time.Time) bool {
	if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".log.zip") {
		return false
	}
	day, ok := parseDailyLogDate(strings.TrimSuffix(entry.Name(), ".zip"))
	if !ok {
		return false
	}
	cutoff := today.Add(-LogArchiveRetention)
	if !day.Before(cutoff) {
		return false
	}
	last, err := archivedLogLastWrite(path)
	return err == nil && startOfLocalDay(last).Before(cutoff)
}

// archivedLogLastWrite returns when the log inside an archive was last written,
// which copyLogIntoZip records from the raw file.
func archivedLogLastWrite(zipPath string) (time.Time, error) {
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = reader.Close() }()
	if len(reader.File) != 1 || reader.File[0].Modified.Year() < 2000 {
		return time.Time{}, fmt.Errorf("%s does not record when its log was last written", zipPath)
	}
	return reader.File[0].Modified, nil
}

// shouldArchiveLog reports whether path is safe to zip: daily-named logs whose
// date is before today, or legacy logs last written before today.
func shouldArchiveLog(path string, today time.Time) bool {
	if day, ok := parseDailyLogDate(filepath.Base(path)); ok {
		return day.Before(today)
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.ModTime().Before(today)
}

// parseDailyLogDate extracts the calendar day from <name>_YYYY-MM-DD.log.
func parseDailyLogDate(baseName string) (time.Time, bool) {
	if !strings.HasSuffix(baseName, ".log") {
		return time.Time{}, false
	}
	stem := strings.TrimSuffix(baseName, ".log")
	underscore := strings.LastIndex(stem, "_")
	if underscore < 0 || underscore+1 >= len(stem) {
		return time.Time{}, false
	}
	day, err := time.ParseInLocation("2006-01-02", stem[underscore+1:], time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return day, true
}

// startOfLocalDay returns local midnight for the calendar day of t.
func startOfLocalDay(t time.Time) time.Time {
	local := t.In(time.Local)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.Local)
}

// archiveLogFile writes path+".zip" containing the log, then removes the plain
// log. If a good zip already exists, only the plain log is removed (recovery
// from a previous partial run).
func archiveLogFile(path string) error {
	zipPath := path + ".zip"
	if zipReady(zipPath) {
		return os.Remove(path)
	}
	if err := writeLogZipAtomic(path, zipPath); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("removing archived log: %w", err)
	}
	return nil
}

// zipReady reports whether path is a non-empty zip file.
func zipReady(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0
}

// writeLogZipAtomic builds the zip beside the log via a unique temp file and
// renames into place so readers never see a truncated archive.
func writeLogZipAtomic(logPath, zipPath string) error {
	tempPath := fmt.Sprintf("%s.%d.tmp", zipPath, time.Now().UnixNano())
	if err := writeLogZip(logPath, tempPath); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, zipPath); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("publishing zip: %w", err)
	}
	return nil
}

// writeLogZip creates a single-entry zip at destPath holding the log's bytes
// under its base name.
func writeLogZip(logPath, destPath string) error {
	source, info, err := openLogSource(logPath)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	dest, err := os.OpenFile(destPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if err := copyLogIntoZip(dest, source, info, filepath.Base(logPath)); err != nil {
		_ = dest.Close()
		return err
	}
	return dest.Close()
}

// openLogSource opens a log file and returns its handle plus FileInfo.
func openLogSource(logPath string) (*os.File, os.FileInfo, error) {
	source, err := os.Open(logPath)
	if err != nil {
		return nil, nil, err
	}
	info, err := source.Stat()
	if err != nil {
		_ = source.Close()
		return nil, nil, err
	}
	return source, info, nil
}

// copyLogIntoZip writes one deflated zip entry named entryName from source.
func copyLogIntoZip(dest *os.File, source *os.File, info os.FileInfo, entryName string) error {
	zipWriter := zip.NewWriter(dest)
	header, err := zip.FileInfoHeader(info)
	if err != nil {
		_ = zipWriter.Close()
		return err
	}
	header.Name = entryName
	header.Method = zip.Deflate
	entry, err := zipWriter.CreateHeader(header)
	if err != nil {
		_ = zipWriter.Close()
		return err
	}
	if _, err := io.Copy(entry, source); err != nil {
		_ = zipWriter.Close()
		return err
	}
	return zipWriter.Close()
}
