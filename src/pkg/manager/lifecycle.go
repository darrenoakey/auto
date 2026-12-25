package manager

import (
	"fmt"
	"os"
	"os/user"
	"strings"
	"syscall"
	"time"
)

// afterPortCheckHook, when non-nil, runs after StartProcess confirms a
// configured port is free and before it spawns the new process. It exists
// only so tests can deterministically occupy the TOCTOU window between that
// check and the child's own bind() call; production code never sets it.
var afterPortCheckHook func(port int)

// StartProcess launches a configured process, refusing first if its port is
// occupied by another process (auto never kills unmanaged port holders), and
// records its pid and start time for identity verification. If the new
// process still loses the race for its port (something re-grabs it between
// this check and its own bind), spawnWithRetry detects the bind failure and
// refuses within this same call, naming the port holder policy, rather than
// killing the interloper.
//
// The actual fork/exec is only ever performed by the watch daemon's own
// process (see spawnDirect / delegateSpawnToDaemon below): a child spawned
// directly by an arbitrary CLI caller (an agent session, an editor, a
// terminal) inherits THAT caller's macOS "responsible process" identity and
// XNU resource coalition instead of Auto.app's signed one, which is invisible
// to `ps`/`footprint` but corrupts coalition-aggregated system UI such as
// Force Quit Applications / memory-pressure dialogs (observed: two tiny,
// healthy ~100MB managed services both reporting several GB, identically,
// because they and the agent session that had run `auto restart` on them all
// shared one coalition). If the daemon is running and this call is not it,
// StartProcess delegates; otherwise (daemon down, or this call IS the
// daemon) it spawns directly as before.
func (m *Manager) StartProcess(name string) (int, error) {
	if err := m.checkStartsAllowed(); err != nil {
		return 0, err
	}
	def, ok := m.definition(name)
	if !ok {
		return 0, fmt.Errorf("process %s not found in config", name)
	}
	if def.Isolate {
		return m.isolateStart(name, def.Command, def.Workdir)
	}
	if pid, alive := m.processStatus(name); alive {
		return 0, fmt.Errorf("process %s is already running with pid %d", name, pid)
	}
	if err := ensurePortFree(def.Port, name); err != nil {
		return 0, err
	}
	if afterPortCheckHook != nil && def.Port != nil {
		afterPortCheckHook(*def.Port)
	}
	if daemonPid := m.liveDaemon(); daemonPid != 0 && daemonPid != os.Getpid() {
		return m.delegateSpawnToDaemon(name)
	}
	pid, err := m.spawnDirect(name, def)
	if err == nil && isProtected(name) {
		m.RecordLifecycleAttribution(name, lifecycleActor(), "start")
	}
	return pid, err
}

// spawnDirect performs the actual fork/exec in the calling process. Callers
// must only use this when the calling process IS the watch daemon (its own
// spawns are correctly owned by Auto.app) or when no live daemon heartbeat is
// recorded to delegate to (e.g. before the daemon has ticked for the first
// time, or in an isolated test Manager whose state file no watch loop ticks).
func (m *Manager) spawnDirect(name string, def *Process) (int, error) {
	return m.spawnDirectWith(name, def, m.spawnWithRetry)
}

// spawnDirectOverlap is spawnDirect for a REPLACEMENT instance that must bind
// beside a still-running one: it uses the overlap spawn variant, which skips
// the pre-spawn port-free guard and treats address-in-use as a deterministic
// failure rather than a retryable race.
func (m *Manager) spawnDirectOverlap(name string, def *Process) (int, error) {
	return m.spawnDirectWith(name, def, m.spawnWithRetryOverlap)
}

// spawnDirectWith claims the start, performs the spawn via the given spawn
// function, and records the resulting pid. The claim is what keeps a
// concurrent WatchTick from starting a competing copy while the entry still
// reads as dead or while the overlap request has not landed yet.
func (m *Manager) spawnDirectWith(
	name string,
	def *Process,
	spawn func(name, command, workdir string, port *int) (int, string, error),
) (int, error) {
	if err := m.enterStart(); err != nil {
		return 0, err
	}
	defer m.startMu.RUnlock()
	// Claim the start before spawning: for the whole spawn window the entry
	// still has Pid=nil, and a concurrent WatchTick reading that would start a
	// competing copy (observed: `auto add` and the watch loop each spawning one
	// canary, orphaning the CLI's). Both read state only through the lock, so
	// once this write lands the loop can never see an unclaimed dead entry.
	if !m.claimStart(name) {
		return 0, fmt.Errorf("process %s is already starting", name)
	}
	pid, logPath, err := spawn(name, def.Command, def.Workdir, def.Port)
	if err != nil {
		m.clearStartClaim(name)
		return 0, err
	}
	m.registerChild(name, pid, logPath)
	m.recordStarted(name, pid, logPath)
	return pid, nil
}

// DaemonHeartbeatTTL bounds how stale a recorded daemon heartbeat may be
// before it is treated as gone. The daemon writes a fresh one at the top of
// every ~1s WatchTick (see recordHeartbeat in watch.go), so 3x that
// comfortably tolerates one slow tick without flapping between delegated and
// direct spawning.
const DaemonHeartbeatTTL = 3 * time.Second

// liveDaemon returns the pid of the process currently watching THIS state
// file, or 0 if none has ticked recently. Scoped to this Manager's own state
// file rather than a system-wide `launchctl` query, so an isolated test
// Manager — whose temp state file no watch loop ever ticks — never mistakes
// an unrelated production daemon elsewhere on the machine for its own.
func (m *Manager) liveDaemon() int {
	data := m.loadStateFile()
	if data.DaemonHeartbeat == nil || data.DaemonPid == nil {
		return 0
	}
	if nowUnix()-*data.DaemonHeartbeat > DaemonHeartbeatTTL.Seconds() {
		return 0
	}
	return *data.DaemonPid
}

// SpawnRequestTTL bounds how long a delegated spawn request waits for the
// watch daemon to fulfill it before the requester gives up, and how long the
// daemon itself will still honor a request it did not reach immediately. Sized
// above the daemon's 1s tick period plus the worst-case spawn budget
// (SpawnRetryAttempts retries at up to SpawnRetryBaseDelay*attempt apart, plus
// SpawnVerifyDelay each) so a slow-but-legitimate spawn is never mistaken for
// an abandoned request.
const SpawnRequestTTL = 20 * time.Second

// delegateSpawnToDaemon asks the already-running watch daemon to perform the
// fork/exec for name, then blocks until the daemon reports the process alive
// or SpawnRequestTTL elapses. See StartProcess for why this indirection
// exists: only the daemon's own process may fork/exec a managed service.
func (m *Manager) delegateSpawnToDaemon(name string) (int, error) {
	m.mutateProcess(name, func(p *Process) {
		now := nowUnix()
		p.SpawnRequestedAt = &now
	})
	deadline := time.Now().Add(SpawnRequestTTL)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		if pid, alive := m.processStatus(name); alive {
			return pid, nil
		}
	}
	return 0, fmt.Errorf(
		"watch daemon did not spawn %s within %s; check `auto log %s` and that `auto watch` is running",
		name, SpawnRequestTTL, name)
}

// StartInFlightTTL bounds how long a start claim suppresses supervision. A
// claim is normally cleared within a second, but the claiming process can die
// mid-spawn (a CLI killed, or the daemon torn down by `auto install`), and a
// stale claim must never wedge a service out of supervision permanently. The
// TTL sits comfortably above the worst-case spawn budget
// (SpawnRetryAttempts * SpawnRetryBaseDelay * attempts + SpawnVerifyDelay).
const StartInFlightTTL = 60 * time.Second

// claimStart records that a start is in flight, returning false if another
// start already holds a live claim.
func (m *Manager) claimStart(name string) bool {
	claimed := false
	m.withState(func(data *stateFile) bool {
		p, ok := data.Processes[name]
		if !ok || startClaimIsLive(p) {
			return false
		}
		now := nowUnix()
		p.StartingSince = &now
		claimed = true
		return true
	})
	return claimed
}

// clearStartClaim releases an in-flight start claim.
func (m *Manager) clearStartClaim(name string) {
	m.mutateProcess(name, func(p *Process) { p.StartingSince = nil })
}

// startClaimIsLive reports whether a start claim is present and still within
// StartInFlightTTL. An expired claim is ignored so a claimant that died
// mid-spawn cannot suppress supervision forever.
func startClaimIsLive(p *Process) bool {
	if p == nil || p.StartingSince == nil {
		return false
	}
	return nowUnix()-*p.StartingSince < StartInFlightTTL.Seconds()
}

// clearSpawnRequest releases a delegated spawn request, whether fulfilled,
// found already satisfied by a race, or discovered stale/abandoned.
func (m *Manager) clearSpawnRequest(name string) {
	m.mutateProcess(name, func(p *Process) { p.SpawnRequestedAt = nil })
}

// isSpawnRequestLive reports whether a delegated spawn request is present and
// still within SpawnRequestTTL. Mirrors startClaimIsLive: an expired request
// means the requesting CLI invocation gave up (or died) before the daemon
// reached it, so the daemon must not spawn a delayed, unwanted copy long
// after the caller stopped waiting.
func isSpawnRequestLive(p *Process) bool {
	if p == nil || p.SpawnRequestedAt == nil {
		return false
	}
	return nowUnix()-*p.SpawnRequestedAt < SpawnRequestTTL.Seconds()
}

// recordStarted writes the runtime fields of a freshly started process,
// preserving its restart bookkeeping. If the definition vanished mid-start
// (concurrently removed) it records nothing rather than recreating a stub.
func (m *Manager) recordStarted(name string, pid int, logPath string) {
	st := processStartTime(pid)
	m.mutateProcess(name, func(p *Process) {
		p.Pid = &pid
		p.StartTime = &st
		p.ExplicitlyStopped = false
		// A recorded start ends the maintenance stop it resolves. Keeping a live
		// lease here would refuse the next authorized stop until it expired.
		p.Maintenance = nil
		p.LogPath = logPath
		p.StartingSince = nil // the pid is recorded; supervision may resume
		// A newly recorded instance resolves any term-only hold: a successful
		// replacement start ends an in-flight request, and for a timed-out hold
		// this new start IS the operator's chosen recovery, so supervision of
		// the new instance resumes with it. The epoch bump also invalidates any
		// concurrent term-stop request aimed at the previous instance.
		p.TermStopGeneration++
		p.TermStopRequestedAt = nil
		p.TermStopOriginalPid = nil
		p.TermStopOriginalStartTime = nil
		p.TermStopTimedOut = false
	})
}

// definition returns the configured definition for a process.
func (m *Manager) definition(name string) (*Process, bool) {
	data := m.loadStateFile()
	p, ok := data.Processes[name]
	if !ok || p.Command == "" {
		return nil, false
	}
	return p, true
}

// waitForProcessDeath polls until a pid is gone or the timeout elapses.
func waitForProcessDeath(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !isProcessAlive(pid) {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return !isProcessAlive(pid)
}

// StopProcess terminates a running process group (SIGTERM then SIGKILL) and, by
// default, marks it explicitly stopped so the watch loop will not restart it.
// When markExplicit is set, the flag is written BEFORE the kill signal is even
// sent, not after the process is confirmed dead: a concurrent WatchTick in the
// daemon's watch loop reads state only through the lock, so once this write
// lands it can never observe the process as "dead and not explicitly
// stopped" and race a competing respawn into the gap while this call is still
// tearing the old instance down.
func (m *Manager) StopProcess(name string, markExplicit bool) error {
	def, ok := m.definition(name)
	if !ok {
		return fmt.Errorf("process %s not found in config", name)
	}
	if def.Isolate {
		if err := m.isolateStop(name); err != nil {
			return err
		}
		if markExplicit {
			m.markExplicitlyStopped(name)
		}
		return nil
	}
	pid, alive := m.processStatus(name)
	if !alive {
		return m.stopDeadProcess(name, markExplicit)
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		return fmt.Errorf("failed to stop process %s with pid %d: %w", name, pid, err)
	}
	if markExplicit {
		m.markExplicitlyStopped(name)
	}
	if err := m.terminateProcessGroup(name, pid, pgid); err != nil {
		return err
	}
	m.clearRuntimeIdentity(name)
	m.freePortAfterStop(name)
	return nil
}

// stopDeadProcess makes an explicit stop durable when process death won the
// race with the user's stop request.
func (m *Manager) stopDeadProcess(name string, markExplicit bool) error {
	if !markExplicit {
		return fmt.Errorf("process %s is not running", name)
	}
	m.persistStoppedRuntime(name)
	return nil
}

// terminateProcessGroup signals a live process group and verifies its death.
func (m *Manager) terminateProcessGroup(name string, pid, pgid int) error {
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		return fmt.Errorf("failed to stop process %s with pid %d: %w", name, pid, err)
	}
	return m.escalateKill(name, pid, pgid)
}

// escalateKill waits for SIGTERM to take effect, escalating to SIGKILL and
// erroring only if the process survives both.
func (m *Manager) escalateKill(name string, pid, pgid int) error {
	if waitForProcessDeath(pid, SigtermTimeout) {
		return nil
	}
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
		return fmt.Errorf("failed to SIGKILL process %s with pid %d: %w", name, pid, err)
	}
	if !waitForProcessDeath(pid, SigkillTimeout) {
		return fmt.Errorf("process %s with pid %d survived both SIGTERM and SIGKILL", name, pid)
	}
	return nil
}

// freePortAfterStop gives a configured port a brief window to return to a
// free state after an owned stop. It never signals anything: once the owned
// process group is confirmed dead the kernel has already closed its sockets,
// so a port that stays occupied is held by an unmanaged process that must be
// left alone; the next start refuses to run rather than killing it.
func (m *Manager) freePortAfterStop(name string) {
	if def, ok := m.definition(name); ok && def.Port != nil && !isPortFree(*def.Port) {
		waitForPortFree(*def.Port, PortReleaseWait)
	}
}

// markExplicitlyStopped sets the explicitly-stopped flag.
func (m *Manager) markExplicitlyStopped(name string) {
	m.mutateProcess(name, func(p *Process) { p.ExplicitlyStopped = true })
}

// persistStoppedRuntime records an explicit stop and removes stale ownership
// fields when no live owned process remains.
func (m *Manager) persistStoppedRuntime(name string) {
	m.mutateProcess(name, func(p *Process) {
		p.ExplicitlyStopped = true
		resetRuntimeIdentity(p)
	})
}

// clearRuntimeIdentity removes ownership fields after process death.
func (m *Manager) clearRuntimeIdentity(name string) {
	m.mutateProcess(name, resetRuntimeIdentity)
}

// resetRuntimeIdentity removes runtime ownership from one process entry.
func resetRuntimeIdentity(process *Process) {
	// The ownership epoch bumps first: the next instance is a different one,
	// and any stale term-stop request carrying the old epoch must not match it.
	process.TermStopGeneration++
	process.Pid = nil
	process.StartTime = nil
	process.StartingSince = nil
	// A completed stop resolves any term-only hold: the hold exists to protect
	// a live process from force kills, and there is no longer a live process
	// recorded for this entry.
	process.TermStopRequestedAt = nil
	process.TermStopOriginalPid = nil
	process.TermStopOriginalStartTime = nil
	process.TermStopTimedOut = false
}

// clearExplicitStop clears the explicitly-stopped flag so the watch loop may
// manage the process again.
func (m *Manager) clearExplicitStop(name string) {
	m.mutateProcess(name, func(p *Process) { p.ExplicitlyStopped = false })
}

func lifecycleActor() string {
	if current, err := user.Current(); err == nil && current.Username != "" {
		return current.Username
	}
	if name := os.Getenv("USER"); strings.TrimSpace(name) != "" {
		return name
	}
	return fmt.Sprintf("pid-%d", os.Getpid())
}

// obliterateProcess kills a process with escalating force and verifies death.
func (m *Manager) obliterateProcess(name string, pid int, markExplicit bool) error {
	if err := m.StopProcess(name, markExplicit); err != nil {
		return err
	}
	if !isProcessAlive(pid) {
		return nil
	}
	killProcessGroup(pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
	if !waitForProcessDeath(pid, SigkillTimeout) {
		return fmt.Errorf("process %s (pid %d) cannot be killed", name, pid)
	}
	return nil
}

// ensurePortFree verifies a configured port is free, waiting briefly for a
// just-released socket to clear, and errors without signalling anything if it
// is still occupied: auto never kills unmanaged port holders.
func ensurePortFree(port *int, name string) error {
	if port == nil || isPortFree(*port) {
		return nil
	}
	if !waitForPortFree(*port, PortReleaseWait) {
		return fmt.Errorf(
			"cannot start %s: port %d is held by another process; auto never kills unmanaged port holders",
			name, *port)
	}
	return nil
}

// RestartProcess stops, obliterates, frees the port, and starts a process. It
// marks the process explicitly stopped during the operation to block the watch
// loop, clearing the flag if the start fails so the loop can recover.
func (m *Manager) RestartProcess(name string) (int, error) {
	if err := m.checkStartsAllowed(); err != nil {
		return 0, err
	}
	if isProtected(name) {
		m.RecordLifecycleAttribution(name, lifecycleActor(), "restart")
	}
	def, ok := m.definition(name)
	if !ok {
		return 0, fmt.Errorf("process %s not found in config", name)
	}
	if def.Isolate {
		pid, err := m.isolateRestart(name, def.Command, def.Workdir)
		if err != nil {
			return 0, err
		}
		m.clearExplicitStop(name)
		return pid, nil
	}
	if pid, alive := m.processStatus(name); alive {
		if err := m.obliterateProcess(name, pid, true); err != nil {
			m.clearExplicitStop(name)
			return 0, err
		}
	}
	if err := ensurePortFree(def.Port, name); err != nil {
		m.clearExplicitStop(name)
		return 0, err
	}
	pid, err := m.StartProcess(name)
	if err != nil {
		m.clearExplicitStop(name)
		return 0, err
	}
	m.resetRestartAttempt(name)
	return pid, nil
}

// OverlapSpawnRequestTTL bounds how long a delegated overlap spawn request
// waits for the watch daemon to fulfill it. It must exceed the worst-case
// overlap spawn budget (SpawnRetryAttempts attempts including backoff plus
// SpawnVerifyDelay each, roughly 7s) plus one slow watch tick, so a
// slow-but-legitimate spawn is never mistaken for an abandoned request and
// never races the caller's serial-restart fallback.
const OverlapSpawnRequestTTL = 15 * time.Second

// isOverlapSpawnRequestLive reports whether an overlap spawn request is
// present and still within OverlapSpawnRequestTTL. Mirrors isSpawnRequestLive:
// an expired request is stale and discarded rather than fulfilled.
func isOverlapSpawnRequestLive(p *Process) bool {
	if p == nil || p.OverlapSpawnRequestedAt == nil {
		return false
	}
	return nowUnix()-*p.OverlapSpawnRequestedAt < OverlapSpawnRequestTTL.Seconds()
}

// clearOverlapSpawnRequest releases a delegated overlap spawn request, whether
// fulfilled, refused, or discarded as stale.
func (m *Manager) clearOverlapSpawnRequest(name string) {
	m.mutateProcess(name, func(p *Process) { p.OverlapSpawnRequestedAt = nil })
}

// delegateOverlapSpawnToDaemon asks the watch daemon to spawn a replacement
// instance beside the running one (same state-file handshake as
// delegateSpawnToDaemon) and waits until the recorded pid CHANGES — the
// daemon-side half (fulfillOverlapSpawnRequest) records the replacement via
// recordStarted while the original instance keeps serving. If the replacement
// cannot bind beside the old instance (its listener does not allow port
// reuse), the daemon refuses the spawn and the pid never changes; the TTL then
// expires and the caller falls back to the serial restart.
func (m *Manager) delegateOverlapSpawnToDaemon(name string) (int, error) {
	previousPid, _ := m.processStatus(name)
	m.mutateProcess(name, func(p *Process) {
		now := nowUnix()
		p.OverlapSpawnRequestedAt = &now
	})
	deadline := time.Now().Add(OverlapSpawnRequestTTL)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		if pid, alive := m.processStatus(name); alive && pid != previousPid {
			return pid, nil
		}
	}
	// Retract the request so a late daemon tick cannot spawn a duplicate after
	// the caller has already converged via the serial path. A tick that read
	// the request before this clear may still spawn once; the start claim and
	// the caller's subsequent port conflict surface that as a visible error
	// rather than a silent duplicate.
	m.clearOverlapSpawnRequest(name)
	return 0, fmt.Errorf(
		"watch daemon did not overlap-spawn %s within %s; falling back to serial restart",
		name, OverlapSpawnRequestTTL)
}

// spawnReplacement spawns one replacement instance of name beside its recorded
// live instance. Unlike StartProcess it skips the port-free guard (the running
// instance deliberately keeps holding the port while the replacement binds
// beside it) and refuses to treat the alive entry as "already running".
// Delegation to the watch daemon matches StartProcess: only the daemon's own
// fork/exec produces a child owned by the signed Auto.app identity.
func (m *Manager) spawnReplacement(name string) (int, error) {
	def, ok := m.definition(name)
	if !ok {
		return 0, fmt.Errorf("process %s not found in config", name)
	}
	if daemonPid := m.liveDaemon(); daemonPid != 0 && daemonPid != os.Getpid() {
		return m.delegateOverlapSpawnToDaemon(name)
	}
	return m.spawnDirectOverlap(name, def)
}

// RestartProcessOverlap replaces a LIVE process without a connection-refused
// window on its configured port. The replacement spawns FIRST and binds beside
// the running instance — which must hold its listener with SO_REUSEPORT (the
// availability contract of port-forwarding services like postgres-tunnel) —
// and only then is the old instance terminated. Clients that connect during
// the swap are served by one instance or the other, so a deploy of the
// service's own binary no longer pauses the port.
//
// Fallbacks keep the operation total: a dead or stopped process takes the
// classic serial RestartProcess path (nothing to overlap), and a replacement
// that cannot bind beside the old instance (the running binary predates port
// reuse, or a foreign process holds the port) fails fast and falls back to the
// serial path, which converges as soon as the port is genuinely free.
// Launchd-isolated processes have their own restart path and reject overlap.
func (m *Manager) RestartProcessOverlap(name string) (int, error) {
	if err := m.checkStartsAllowed(); err != nil {
		return 0, err
	}
	if isProtected(name) {
		m.RecordLifecycleAttribution(name, lifecycleActor(), "restart --overlap")
	}
	def, ok := m.definition(name)
	if !ok {
		return 0, fmt.Errorf("process %s not found in config", name)
	}
	if def.Isolate {
		return 0, fmt.Errorf("overlap restart is not supported for launchd-isolated process %s", name)
	}
	oldPid, alive := m.processStatus(name)
	if !alive {
		return m.RestartProcess(name)
	}
	newPid, err := m.spawnReplacement(name)
	if err != nil {
		// The replacement could not take the port beside the running instance.
		// Converge the classic way: stop, wait for port release, start.
		return m.RestartProcess(name)
	}
	// The replacement is recorded and serving; the entry pid already points at
	// it, so the watch loop supervises the replacement from here and nothing
	// references the old pid except this teardown. No explicit-stop is set:
	// killing the old instance must not (and cannot) trip the watch loop into
	// a respawn, because the watched pid is the replacement's.
	if pgid, pgidErr := syscall.Getpgid(oldPid); pgidErr == nil {
		if err := m.terminateProcessGroup(name, oldPid, pgid); err != nil {
			return 0, err
		}
	}
	// A Getpgid failure means the old instance already exited on its own;
	// the replacement is serving either way.
	return newPid, nil
}
