package manager

import (
	"path/filepath"
	"strings"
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
	// Log-writer helpers are detached processes that can outlive a test by
	// the milliseconds they need to drain; wait briefly for them (registered
	// after WaitForLogArchive so this runs first) before TempDir cleanup.
	// The wait is bounded: a test that deliberately leaves a service running
	// leaves its helper running too, by design, and must not hang cleanup.
	t.Cleanup(func() {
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
