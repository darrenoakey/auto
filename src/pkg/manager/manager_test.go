package manager

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// newTestManager returns a Manager rooted at a fresh temporary directory.
func newTestManager(t *testing.T) *Manager {
	t.Helper()
	m := New(t.TempDir())
	// A WatchTick may have launched a background log-archive pass; do not let
	// it outlive the test and race t.TempDir()'s RemoveAll (live 2026-09-19:
	// TestWatchTickRecordsHeartbeat flaked "directory not empty" on a loaded
	// machine because the pass's goroutine ran after the test returned).
	t.Cleanup(m.WaitForLogArchive)
	// Stop whatever the test left running, then let the detached log writers
	// drain, before TempDir cleanup removes the logs under them. Bounded, so a
	// service that escaped its process group cannot hang the suite.
	t.Cleanup(func() {
		for _, p := range m.loadStateFile().Processes {
			if p.Pid != nil && isOurProcess(*p.Pid, p.StartTime) {
				_ = syscall.Kill(-*p.Pid, syscall.SIGKILL)
			}
		}
		done := make(chan struct{})
		go func() {
			m.WaitForLogWriters()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	return m
}

// mustAdd registers a process definition or fails the test.
func mustAdd(t *testing.T, m *Manager, name, command string, port *int) {
	t.Helper()
	if err := m.AddProcess(name, command, port, ""); err != nil {
		t.Fatalf("AddProcess(%q): %v", name, err)
	}
}

// intPtr returns a pointer to an int literal for table tests.
func intPtr(v int) *int { return &v }

func TestDefaultRootUnderHome(t *testing.T) {
	m := Default()
	if !strings.HasSuffix(m.Root(), filepath.Join("local", "auto")) {
		t.Fatalf("Default root = %q, want suffix local/auto", m.Root())
	}
}

func TestRootReturnsConfiguredPath(t *testing.T) {
	root := t.TempDir()
	if got := New(root).Root(); got != root {
		t.Fatalf("Root() = %q, want %q", got, root)
	}
}
