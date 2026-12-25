// Package manager implements the auto daemon process manager: it stores process
// definitions and runtime state in a single state.json file, starts and stops
// managed processes, and supervises them with restart backoff.
package manager

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Timeouts and tuning constants for process supervision. These mirror the
// behaviour of the original Python implementation so existing state files and
// expectations carry over unchanged.
const (
	// SigtermTimeout is how long to wait after SIGTERM before escalating.
	SigtermTimeout = 5 * time.Second
	// SigkillTimeout is how long to wait after SIGKILL before giving up.
	SigkillTimeout = 5 * time.Second
	// SuccessfulStartThreshold is the uptime after which restart backoff resets.
	SuccessfulStartThreshold = 60 * time.Second
	// MaxRestartBackoff caps the exponential restart backoff. A transient host
	// spawn failure should not become a multi-hour outage, so the cap is minutes.
	MaxRestartBackoff = 300 * time.Second
	// RestartJitterWindow staggers services whose backoff elapses together so
	// they do not respawn in one synchronized burst.
	RestartJitterWindow = 30
	// StartAllSpawnStagger spaces successive spawns during a mass start.
	StartAllSpawnStagger = 200 * time.Millisecond
	// MaxRestartsPerWatchTick spreads a post-reboot mass start over a few ticks.
	MaxRestartsPerWatchTick = 5
	// PortReleaseWait is how long a configured port is waited on after an owned
	// stop, or before refusing a start, so the kernel's socket teardown for a
	// just-killed process group is never mistaken for a standing occupier.
	PortReleaseWait = 2 * time.Second
	// SpawnRetryAttempts is how many times a transient spawn failure is retried.
	SpawnRetryAttempts = 5
	// SpawnRetryBaseDelay is multiplied by the attempt number between retries.
	SpawnRetryBaseDelay = 500 * time.Millisecond
	// SpawnVerifyDelay is the grace period to confirm a child survived its exec.
	SpawnVerifyDelay = 400 * time.Millisecond
	// LogDrainWait bounds the wait for a dead child's output to reach its log.
	LogDrainWait = 5 * time.Second
)

// transientExecMarkers are substrings written to a child's log when its execve
// fails asynchronously under heavy host load. Popen-style spawning cannot report
// these, so the log is inspected to decide whether to retry.
var transientExecMarkers = []string{
	"Resource deadlock avoided",        // EDEADLK in the child's execve
	"Resource temporarily unavailable", // EAGAIN
	"Cannot allocate memory",           // ENOMEM
}

// addressInUseMarkers are substrings written to a child's log when its own
// bind() loses a TOCTOU race for its port: something else grabbed the port in
// the gap between the pre-start free-port check and the child's actual bind
// call. Matched case-insensitively against the log. Covers Go/BSD sockets,
// Python's OSError, Node's listen EADDRINUSE, and Rust's "os error 48".
var addressInUseMarkers = []string{
	"address already in use",
	"eaddrinuse",
}

// Manager owns a single auto project tree (state file + logs) rooted at root.
// All operations are methods so tests can run against a temporary root.
type Manager struct {
	root string

	// logRotateMaxBytes overrides DefaultLogRotateMaxBytes when positive.
	// Production never sets it; tests use it to exercise rollover at a few
	// hundred bytes instead of generating a gigabyte.
	logRotateMaxBytesOverride int64

	// logWriters tracks detached log-writer helpers this Manager launched,
	// so tests (and shutdown paths) can wait for their final drain instead
	// of racing a helper that is still publishing its last segment.
	logWriters sync.WaitGroup

	// stopping is set before signal delivery reaches the busy watch loop.
	// startMu drains already-started children through ownership recording.
	stopping atomic.Bool
	startMu  sync.RWMutex

	// logArchiveMu guards the log-archive pass scheduling state below.
	// logArchiveBusy prevents overlapping passes; logArchiveLast and
	// logArchiveBacklog rate-limit them, so an idle log tree is not re-walked
	// on every one-second watch tick (see logArchiveDueLocked).
	logArchiveMu      sync.Mutex
	logArchiveBusy    bool
	logArchiveDone    chan struct{}
	logArchiveLast    time.Time
	logArchiveBacklog bool

	// stateCache memoizes the parsed state file for read-only callers. The watch
	// loop issues many per-service reads per tick; without this cache each one
	// re-read and re-parsed the whole file (~200 os.ReadFile+json.Unmarshal
	// calls per second with ~50 services), which was the daemon's entire CPU
	// footprint. The cached *stateFile is shared read-only memory: every
	// mutation goes through withState -> loadStateFresh -> saveStateFile, and
	// saveStateFile bumps stateCacheGen to invalidate the snapshot. A write by a
	// concurrent CLI invocation (a separate process with its own Manager) is
	// detected by a stat mtime/size change, so the cache self-heals within one
	// tick.
	stateCacheMu       sync.Mutex
	stateCache         *stateFile
	stateCacheExists   bool
	stateCacheMtime    time.Time
	stateCacheSize     int64
	stateCacheGen      int64 // bumped on every saveStateFile (own write)
	stateCacheSavedGen int64 // gen of the disk content the cache reflects

	// children registers every service child this process spawned (see
	// children.go), so the watch daemon can recover one its record lost.
	childrenMu sync.Mutex
	children   map[int]ownChild
}

// New returns a Manager rooted at the given project directory.
func New(root string) *Manager {
	return &Manager{root: root}
}

// Default returns a Manager rooted at the canonical ~/local/auto project tree.
func Default() *Manager {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/Users/darrenoakey"
	}
	return New(filepath.Join(home, "local", "auto"))
}

// Root returns the project root directory.
func (m *Manager) Root() string {
	return m.root
}

// statePath returns the path to the single state file.
func (m *Manager) statePath() string {
	return filepath.Join(m.root, "local", "state.json")
}

// logDir returns the directory where process logs are stored, creating it.
func (m *Manager) logDir() string {
	dir := filepath.Join(m.root, "output", "logs")
	_ = os.MkdirAll(dir, 0o755)
	return dir
}
