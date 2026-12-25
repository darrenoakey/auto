package manager

import (
	"testing"
	"time"
)

// Fixture times sit an hour from the boundary, so no vector sleeps or depends
// on machine load. The exact boundary is covered by the pure predicate.
const farFromBoundary = 3600.0

func leaseUntil(offset float64) *Maintenance {
	now := nowUnix()
	return &Maintenance{Actor: "tester", Reason: "planned maintenance", Command: "stop", Until: now + offset, StoppedAt: now - 2*farFromBoundary}
}

func addStopped(t *testing.T, m *Manager, name string, lease *Maintenance) {
	t.Helper()
	mustAdd(t, m, name, "sleep 300", nil)
	m.mutateProcess(name, func(p *Process) {
		p.ExplicitlyStopped = true
		p.Maintenance = lease
	})
}

// successor models the replacement watcher: a new Manager on the same state.
func successor(t *testing.T, m *Manager) *Manager {
	t.Helper()
	next := New(m.Root())
	t.Cleanup(next.WaitForLogArchive)
	t.Cleanup(next.WaitForLogWriters)
	return next
}

func TestMaintenanceLeaseBoundary(t *testing.T) {
	const now = 1000.0
	for _, c := range []struct {
		name  string
		lease *Maintenance
		live  bool
	}{
		{"no lease", nil, false},
		{"before expiry", &Maintenance{Until: now + 0.5}, true},
		{"at expiry", &Maintenance{Until: now}, false},
		{"after expiry", &Maintenance{Until: now - 0.5}, false},
	} {
		if got := maintenanceLive(c.lease, now); got != c.live {
			t.Errorf("%s: live = %v, want %v", c.name, got, c.live)
		}
	}
}

func TestShouldRestartTimedVersusIndefiniteStop(t *testing.T) {
	recent := nowUnix()
	for _, c := range []struct {
		name    string
		service string
		lease   *Maintenance
		adjust  func(*Process)
		want    bool
	}{
		{"timed stop, live", ProtectedService, leaseUntil(farFromBoundary), nil, false},
		{"timed stop, expired", ProtectedService, leaseUntil(-farFromBoundary), nil, true},
		{"indefinite stop", ProtectedService, nil, nil, false},
		{"unprotected with expired lease", "other", leaseUntil(-farFromBoundary), nil, false},
		{"expired, start already claimed", ProtectedService, leaseUntil(-farFromBoundary),
			func(p *Process) { p.StartingSince = &recent }, false},
		{"expired, inside crash backoff", ProtectedService, leaseUntil(-farFromBoundary),
			func(p *Process) { p.RestartAttempt = maxBackoffExp; p.LastRestartTime = &recent }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newTestManager(t)
			addStopped(t, m, c.service, c.lease)
			if c.adjust != nil {
				m.mutateProcess(c.service, c.adjust)
			}
			if got := m.shouldRestart(c.service); got != c.want {
				t.Fatalf("shouldRestart = %v, want %v", got, c.want)
			}
		})
	}
}

func TestWatchTickResumesOnlyExpiredTimedStop(t *testing.T) {
	for _, c := range []struct {
		name  string
		lease *Maintenance
		want  bool
	}{
		{"live", leaseUntil(farFromBoundary), false},
		{"indefinite", nil, false},
		{"expired", leaseUntil(-farFromBoundary), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newTestManager(t)
			addStopped(t, m, ProtectedService, c.lease)
			t.Cleanup(func() { _ = m.StopProcess(ProtectedService, true) })
			m.WatchTick()
			first, alive := m.Status(ProtectedService)
			if alive != c.want {
				t.Fatalf("running = %v, want %v", alive, c.want)
			}
			state := m.loadStateFile().Processes[ProtectedService]
			if state.ExplicitlyStopped == c.want {
				t.Fatalf("explicit stop = %v after resume = %v", state.ExplicitlyStopped, c.want)
			}
			if !c.want {
				return
			}
			if state.Maintenance != nil {
				t.Fatal("resume must consume the lease")
			}
			m.WatchTick()
			if second, ok := m.Status(ProtectedService); !ok || second != first {
				t.Fatalf("second tick changed pid %d to %d (running %v)", first, second, ok)
			}
		})
	}
}

func TestFailedResumeKeepsLeaseAndOutage(t *testing.T) {
	m := newTestManager(t)
	addStopped(t, m, ProtectedService, leaseUntil(-farFromBoundary))
	m.mutateProcess(ProtectedService, func(p *Process) { p.Workdir = "/nonexistent/workdir/for/test" })
	m.WatchTick()
	state := m.loadStateFile().Processes[ProtectedService]
	if !state.ExplicitlyStopped || state.Maintenance == nil {
		t.Fatal("a failed resume must stay retryable as an expired timed stop")
	}
	if len(m.ProtectedOutages()) != 1 {
		t.Fatal("a failed resume must still be reported as an outage")
	}
}

func TestRetiringWatcherNeverResumesAndSuccessorDoesOnce(t *testing.T) {
	retiring := newTestManager(t)
	addStopped(t, retiring, ProtectedService, leaseUntil(-farFromBoundary))
	retiring.InhibitStarts() // what watchSignals does on SIGINT
	retiring.WatchTick()
	if _, alive := retiring.Status(ProtectedService); alive {
		t.Fatal("a retiring watcher acted on an expired lease")
	}
	state := retiring.loadStateFile().Processes[ProtectedService]
	if !state.ExplicitlyStopped || state.Maintenance == nil {
		t.Fatal("a retiring watcher changed the stop record")
	}
	next := successor(t, retiring)
	t.Cleanup(func() { _ = next.StopProcess(ProtectedService, true) })
	next.WatchTick()
	if _, alive := next.Status(ProtectedService); !alive {
		t.Fatal("the successor did not resume the expired stop")
	}
}

func TestGracefulCutoverLeavesRunningServiceAlone(t *testing.T) {
	retiring := newTestManager(t)
	mustAdd(t, retiring, ProtectedService, "sleep 300", nil)
	pid, err := retiring.StartProcess(ProtectedService)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = retiring.StopProcess(ProtectedService, true) })
	retiring.InhibitStarts()
	retiring.WatchTick()
	next := New(retiring.Root())
	t.Cleanup(next.WaitForLogArchive)
	next.WatchTick()
	if got, alive := next.Status(ProtectedService); !alive || got != pid {
		t.Fatalf("cutover changed pid %d to %d (running %v)", pid, got, alive)
	}
}

func TestEarlyStartEndsMaintenanceSoNextStopIsAccepted(t *testing.T) {
	m := newTestManager(t)
	mustAdd(t, m, ProtectedService, "sleep 300", nil)
	t.Cleanup(func() { _ = m.StopProcess(ProtectedService, true) })
	request := StopRequest{Actor: "tester", Reason: "planned maintenance", For: time.Hour, Command: "stop"}
	for range 2 {
		if _, err := m.StartProcess(ProtectedService); err != nil {
			t.Fatal(err)
		}
		if m.loadStateFile().Processes[ProtectedService].Maintenance != nil {
			t.Fatal("start left a maintenance lease behind")
		}
		if err := m.StopProcessMaintenance(ProtectedService, request); err != nil {
			t.Fatalf("authorized stop refused: %v", err)
		}
	}
}
