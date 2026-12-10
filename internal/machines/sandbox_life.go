package machines

// The lifecycle of sandboxes at their providers (machines/engine.md): templates built in
// the background, sandboxes woken before a command, kept awake while commands run, and put to
// sleep once idle, and what a build or a create left at a provider found by its label.
//
// A sandbox sleeps when it is idle: it is stopped, and its disk is kept. Each has an idle time,
// and a moment that time runs out at, which is put off when a command starts, every half of
// the idle time while any command runs, and once more when the last one ends. Some providers
// stop a sandbox themselves when a timer of theirs runs out, and the engine sets that timer:
// such a sandbox stops even when the engine is not there. For the others the engine stops it.
// Before a command, a sandbox that has stopped is started again, and the command waits for its
// daemon to come back.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Labels a provider is given, to find what the engine made there by.
const (
	LabelMachine  = "acentric.machine"
	LabelAccount  = "acentric.account"
	LabelTemplate = "acentric.template"

	baseTemplateName = "base"
)

var (
	// ErrSandboxBusy is a provider's refusal of a sandbox that is still stopping: it is asked again.
	ErrSandboxBusy = errors.New("sandbox busy")
	// ErrSandboxGone is a provider's answer for a sandbox or snapshot it no longer has.
	ErrSandboxGone = errors.New("sandbox gone")
	// ErrSandboxCredential is a provider's refusal of the account's credential.
	ErrSandboxCredential = errors.New("sandbox credential refused")
)

// ProviderSandbox is a sandbox a provider has, as a list of it shows.
type ProviderSandbox struct {
	ID     string
	State  protocol.SandboxState
	Labels map[string]string
}

// SandboxTimes are how long the engine waits on sandboxes, and how often it looks at them.
type SandboxTimes struct {
	// Wake is how long a command waits for a sandbox being started again.
	Wake time.Duration
	// Margin is how close to running out a sandbox's idle time may be before a command has it put off first.
	Margin time.Duration
	// MinInterval and MaxInterval bound the time between two put-offs while commands run.
	MinInterval time.Duration
	MaxInterval time.Duration
	// Debounce is how soon after a command started its idle time is put off, at the earliest after the last time.
	Debounce time.Duration
	// Retry is how long after a provider could not be asked it is asked again.
	Retry time.Duration
	// Stopping is how long between two tries to start a sandbox that is still stopping.
	Stopping time.Duration
	// TemplateOutput is how often what a build printed is written down while it builds.
	TemplateOutput time.Duration
}

// DefaultSandboxTimes are the engine's own.
var DefaultSandboxTimes = SandboxTimes{
	Wake:           90 * time.Second,
	Margin:         60 * time.Second,
	MinInterval:    30 * time.Second,
	MaxInterval:    10 * time.Minute,
	Debounce:       30 * time.Second,
	Retry:          60 * time.Second,
	Stopping:       2 * time.Second,
	TemplateOutput: 2 * time.Second,
}

// keptSandbox is what the engine remembers of a sandbox between two looks at it. It is not
// kept across a restart: the first command after one asks the provider how the sandbox is.
type keptSandbox struct {
	// activity is when a command last started on it.
	activity time.Time
	// setAt is when its idle time was last put off, and ran whether commands ran then.
	setAt time.Time
	ran   bool
	// retryAt: after a provider could not be asked, not before this.
	retryAt time.Time
	// deadline is when its idle time runs out, as far as the engine knows. Zero when unknown.
	deadline time.Time
	// asleep: the engine stopped it, or found it gone; it is not stopped again.
	asleep bool
}

// templateBuild is a build under way, with what stops it.
type templateBuild struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type sandboxLife struct {
	mu       sync.Mutex
	kept     map[string]*keptSandbox
	busy     map[string]int
	building map[string]*templateBuild
	locks    map[string]*sync.Mutex
	times    SandboxTimes
	bg       context.Context
	stop     context.CancelFunc
	builds   sync.WaitGroup
}

func newSandboxLife() *sandboxLife {
	bg, stop := context.WithCancel(context.Background())
	return &sandboxLife{
		kept:     make(map[string]*keptSandbox),
		busy:     make(map[string]int),
		building: make(map[string]*templateBuild),
		locks:    make(map[string]*sync.Mutex),
		times:    DefaultSandboxTimes,
		bg:       bg,
		stop:     stop,
	}
}

// SetSandboxTimes changes how long the engine waits on sandboxes, for tests.
func (s *MachineService) SetSandboxTimes(t SandboxTimes) {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	s.life.times = t
}

func (s *MachineService) sandboxTimes() SandboxTimes {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	return s.life.times
}

// Close stops the template builds under way, and waits for them to end.
func (s *MachineService) Close() {
	s.life.stop()
	s.life.builds.Wait()
}

// exclusive runs work once everything asked of this sandbox's provider before it is done.
func (s *MachineService) exclusive(machineID string, work func() error) error {
	s.life.mu.Lock()
	l := s.life.locks[machineID]
	if l == nil {
		l = &sync.Mutex{}
		s.life.locks[machineID] = l
	}
	s.life.mu.Unlock()
	l.Lock()
	defer l.Unlock()
	return work()
}

func (s *MachineService) keptOf(machineID string) *keptSandbox {
	k := s.life.kept[machineID]
	if k == nil {
		k = &keptSandbox{}
		s.life.kept[machineID] = k
	}
	return k
}

func (s *MachineService) forgetSandbox(machineID string) {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	delete(s.life.kept, machineID)
	delete(s.life.locks, machineID)
}

// commandStarted and commandEnded count the commands running on a machine.
func (s *MachineService) commandStarted(machineID string) {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	s.life.busy[machineID]++
	s.keptOf(machineID).activity = s.now()
}

func (s *MachineService) commandEnded(machineID string) {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	if s.life.busy[machineID] <= 1 {
		delete(s.life.busy, machineID)
		return
	}
	s.life.busy[machineID]--
}

func (s *MachineService) running(machineID string) bool {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	return s.life.busy[machineID] > 0
}

// setDeadline writes down when a sandbox's idle time runs out.
func (s *MachineService) setDeadline(machineID string, deadline time.Time) {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	k := s.keptOf(machineID)
	k.deadline = deadline
	k.asleep = false
}

func (s *MachineService) setAsleep(machineID string) {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	k := s.keptOf(machineID)
	k.asleep = true
	k.deadline = time.Time{}
}

// sandboxAccount is the provider and opened key of a sandbox's account.
func (s *MachineService) sandboxAccount(ctx context.Context, accountID string) (SandboxProvider, *SandboxAccountRecord, protocol.Secret, error) {
	acc, err := s.store.GetSandboxAccount(ctx, accountID)
	if err != nil {
		return nil, nil, protocol.Secret{}, err
	}
	prov, ok := s.sandboxes.Get(acc.Provider)
	if !ok {
		return nil, nil, protocol.Secret{}, fmt.Errorf("%w: this server was not set up with the sandbox provider %s", kit.ErrUnavailable, acc.Provider)
	}
	return prov, acc, s.openSandboxKey(acc.SealedAPIKey), nil
}

// touchSandbox puts off the moment a sandbox's idle time runs out: at a provider that stops
// sandboxes itself, its timer is set again.
func (s *MachineService) touchSandbox(ctx context.Context, prov SandboxProvider, acc *SandboxAccountRecord, key protocol.Secret, rec *MachineRecord) error {
	asked := s.now()
	if prov.Describe().Idle == protocol.SandboxIdleProvider {
		if err := prov.KeepFor(ctx, key, acc.Config, *rec.Sandbox.ProviderSandboxID, rec.Sandbox.IdleTimeoutSeconds); err != nil {
			return err
		}
	}
	s.setDeadline(rec.ID, asked.Add(time.Duration(rec.Sandbox.IdleTimeoutSeconds)*time.Second))
	return nil
}

// --- Waking ---

// needsWake says whether a command on the machine has to ask its provider first: it is a
// sandbox that is not connected, or whose idle time is close to running out or unknown.
func (s *MachineService) needsWake(rec *MachineRecord) bool {
	if rec.Kind != protocol.MachineSandbox || rec.Sandbox == nil || rec.Sandbox.ProviderSandboxID == nil {
		return false
	}
	if s.transport == nil {
		return true
	}
	if _, online := s.transport.OnlineSince(rec.ID); !online {
		return true
	}
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	k := s.keptOf(rec.ID)
	return k.deadline.IsZero() || !s.now().Before(k.deadline.Add(-s.life.times.Margin))
}

// asleepError is what a command is refused with when its sandbox cannot be had.
func asleepError(name, why string) error {
	return fmt.Errorf("%w: your machine, %s, %s", kit.ErrMachineOffline, name, why)
}

// doWakeSandbox makes sure a sandbox is up, and will stay up: a running one has its idle time
// put off, a starting one is waited for, and a stopped one is started and waited for.
func (s *MachineService) doWakeSandbox(ctx context.Context, rec *MachineRecord) error {
	// As it is now: it may have been stopped, or removed, while this waited its turn.
	latest, err := s.store.GetMachine(ctx, rec.ID)
	if err != nil {
		return err
	}
	rec = latest
	if rec.Sandbox == nil || rec.Sandbox.ProviderSandboxID == nil {
		return asleepError(rec.Name, "is a sandbox that is still being made: nothing was run. Try again shortly.")
	}
	prov, acc, key, err := s.sandboxAccount(ctx, rec.Sandbox.Account)
	if err != nil {
		return err
	}
	times := s.sandboxTimes()
	sbID := *rec.Sandbox.ProviderSandboxID
	state, err := prov.State(ctx, key, acc.Config, sbID)
	if err != nil {
		return asleepError(rec.Name, fmt.Sprintf("is a sandbox, and its provider could not be asked about it: %v. Nothing was run.", err))
	}
	starting := asleepError(rec.Name, "is a sandbox that is still starting up: nothing was run. Try again shortly.")
	waitOnline := func(since time.Time) bool {
		if s.transport == nil {
			return false
		}
		waitCtx, cancel := context.WithTimeout(ctx, times.Wake)
		defer cancel()
		return s.transport.WaitOnline(waitCtx, rec.ID, since) == nil
	}
	switch state {
	case protocol.SandboxGone:
		s.setAsleep(rec.ID)
		s.recordSandboxState(ctx, rec.ID, protocol.SandboxGone)
		return asleepError(rec.Name, "was a sandbox, and it no longer exists: nothing was run.")
	case protocol.SandboxRunning:
		if err := s.touchSandbox(ctx, prov, acc, key, rec); err != nil {
			return asleepError(rec.Name, fmt.Sprintf("is a sandbox whose idle time could not be put off: %v. Nothing was run.", err))
		}
		s.recordSandboxState(ctx, rec.ID, protocol.SandboxRunning)
		if !waitOnline(time.Time{}) {
			return starting
		}
		return nil
	case protocol.SandboxStarting:
		if !waitOnline(time.Time{}) {
			return starting
		}
		if err := s.touchSandbox(ctx, prov, acc, key, rec); err != nil {
			return asleepError(rec.Name, fmt.Sprintf("is a sandbox whose idle time could not be put off: %v. Nothing was run.", err))
		}
		s.recordSandboxState(ctx, rec.ID, protocol.SandboxRunning)
		return nil
	}
	// Stopped, stopping or failed: it is started again. One that is still saving its disk holds
	// the machine for a moment, and its provider says to try again.
	began := time.Now()
	until := began.Add(times.Wake)
	for {
		asked := s.now()
		err := prov.Start(ctx, key, acc.Config, sbID, rec.Sandbox.IdleTimeoutSeconds)
		if err == nil {
			s.setDeadline(rec.ID, asked.Add(time.Duration(rec.Sandbox.IdleTimeoutSeconds)*time.Second))
			break
		}
		if !errors.Is(err, ErrSandboxBusy) || time.Now().After(until) {
			return asleepError(rec.Name, fmt.Sprintf("is a sandbox that could not be started: %v. Nothing was run.", err))
		}
		retryTimer := time.NewTimer(times.Stopping)
		select {
		case <-ctx.Done():
			retryTimer.Stop()
			return ctx.Err()
		case <-retryTimer.C:
		}
	}
	s.recordSandboxState(ctx, rec.ID, protocol.SandboxRunning)
	// A connection from before it stopped can look live for a while: only one made since counts.
	if !waitOnline(began) {
		return starting
	}
	return nil
}

// recordSandboxState writes down how a sandbox stands at its provider.
func (s *MachineService) recordSandboxState(ctx context.Context, machineID string, state protocol.SandboxState) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	latest, err := s.store.GetMachine(ctx, machineID)
	if err != nil || latest.Sandbox == nil || latest.Sandbox.State == state {
		return
	}
	latest.Sandbox.State = state
	_ = s.store.UpdateMachine(ctx, *latest)
}

// --- Keeping awake, and sleeping ---

// due is when a sandbox's idle time is next to be put off; false when it is not.
func (s *MachineService) due(idleSeconds int, k *keptSandbox, running bool, now time.Time, t SandboxTimes) (time.Time, bool) {
	interval := min(t.MaxInterval, max(t.MinInterval, time.Duration(idleSeconds)*time.Second/2))
	var due time.Time
	has := false
	// While any command runs: every half of the idle time. Once more when the last ends.
	if running {
		has = true
		due = now
		if !k.setAt.IsZero() {
			due = k.setAt.Add(interval)
		}
	} else if k.ran {
		has, due = true, now
	}
	// A command started since it was last put off: soon, and not at every command.
	if k.activity.After(k.setAt) {
		soon := k.activity
		if after := k.setAt.Add(t.Debounce); after.After(soon) {
			soon = after
		}
		if !has || soon.Before(due) {
			due = soon
		}
		has = true
	}
	if !has {
		return time.Time{}, false
	}
	if k.retryAt.After(due) {
		due = k.retryAt
	}
	return due, true
}

// SweepIdleSandboxes puts off the idle times that are due, of sandboxes commands run on or
// ran on, and puts the sandboxes whose idle time has run out to sleep, where that is the
// engine's to do (machines/engine.md). The server runs it every few seconds.
func (s *MachineService) SweepIdleSandboxes(ctx context.Context) error {
	machines, err := s.store.ListMachines(ctx, "", string(protocol.MachineSandbox), "")
	if err != nil {
		return err
	}
	for i := range machines {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m := &machines[i]
		if m.Sandbox == nil || m.Sandbox.ProviderSandboxID == nil {
			continue
		}
		prov, acc, key, err := s.sandboxAccount(ctx, m.Sandbox.Account)
		if err != nil {
			continue
		}
		running := s.running(m.ID)
		switch prov.Describe().Idle {
		case protocol.SandboxIdleProvider:
			// Its provider's timer is set again while commands run, and once more after.
			s.putOff(ctx, prov, acc, key, m, running)
		case protocol.SandboxIdleEngine:
			// Its idle time counts from when a command last started or ended.
			if !running {
				s.sleepIfIdle(ctx, prov, acc, key, m)
			}
		}
	}
	return nil
}

func (s *MachineService) putOff(ctx context.Context, prov SandboxProvider, acc *SandboxAccountRecord, key protocol.Secret, m *MachineRecord, running bool) {
	s.life.mu.Lock()
	k, known := s.life.kept[m.ID]
	t := s.life.times
	// One nothing was run on since the engine started, and that runs nothing, is left to sleep.
	if !known && !running {
		s.life.mu.Unlock()
		return
	}
	if k == nil {
		k = s.keptOf(m.ID)
	}
	now := s.now()
	due, has := s.due(m.Sandbox.IdleTimeoutSeconds, k, running, now, t)
	s.life.mu.Unlock()
	if !has || due.After(now) {
		return
	}
	err := s.touchSandbox(ctx, prov, acc, key, m)
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	if err == nil {
		k.setAt, k.ran, k.retryAt = now, running, time.Time{}
		return
	}
	// Its provider no longer has it: there is no idle time to put off.
	if errors.Is(err, ErrSandboxGone) {
		delete(s.life.kept, m.ID)
		return
	}
	slog.Warn("the idle time of a sandbox could not be put off: it is tried again", "machine", m.Name, "error", err)
	k.retryAt = s.now().Add(t.Retry)
}

// sleepIfIdle stops a sandbox whose idle time has run out with nothing running on it.
func (s *MachineService) sleepIfIdle(ctx context.Context, prov SandboxProvider, acc *SandboxAccountRecord, key protocol.Secret, m *MachineRecord) {
	if m.Sandbox.State != protocol.SandboxRunning {
		return
	}
	idle := time.Duration(m.Sandbox.IdleTimeoutSeconds) * time.Second
	if idle <= 0 {
		return
	}
	s.life.mu.Lock()
	k := s.life.kept[m.ID]
	deadline := time.UnixMilli(m.LastActivityAt).Add(idle)
	if k != nil && !k.deadline.IsZero() && k.deadline.After(deadline) {
		deadline = k.deadline
	}
	asleep := k != nil && (k.asleep || s.now().Before(k.retryAt))
	s.life.mu.Unlock()
	if asleep || s.now().Before(deadline) {
		return
	}
	_ = s.exclusive(m.ID, func() error {
		// As it is now: a command may have woken it while this waited its turn.
		if s.running(m.ID) {
			return nil
		}
		latest, err := s.store.GetMachine(ctx, m.ID)
		if err != nil || latest.Sandbox == nil || latest.Sandbox.State != protocol.SandboxRunning || s.now().Before(time.UnixMilli(latest.LastActivityAt).Add(idle)) {
			return nil
		}
		if err := s.stopSandboxLocked(ctx, prov, acc, key, latest); err != nil && !errors.Is(err, ErrSandboxGone) {
			slog.Warn("a sandbox could not be stopped: it is tried again", "machine", m.Name, "error", err)
			s.life.mu.Lock()
			s.keptOf(m.ID).retryAt = s.now().Add(s.life.times.Retry)
			s.life.mu.Unlock()
		}
		return nil
	})
}

// stopSandboxLocked stops a sandbox at its provider and writes down that it sleeps.
func (s *MachineService) stopSandboxLocked(ctx context.Context, prov SandboxProvider, acc *SandboxAccountRecord, key protocol.Secret, rec *MachineRecord) error {
	err := prov.Stop(ctx, key, acc.Config, *rec.Sandbox.ProviderSandboxID)
	if err != nil && !errors.Is(err, ErrSandboxGone) {
		return err
	}
	s.setAsleep(rec.ID)
	if s.transport != nil {
		s.transport.Disconnect(rec.ID)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	latest, gerr := s.store.GetMachine(ctx, rec.ID)
	if gerr != nil {
		return gerr
	}
	latest.Online = false
	if latest.Sandbox != nil {
		latest.Sandbox.State = protocol.SandboxStopped
		if err != nil {
			latest.Sandbox.State = protocol.SandboxGone
		}
	}
	if uerr := s.store.UpdateMachine(ctx, *latest); uerr != nil {
		return uerr
	}
	return err
}

// --- Templates ---

// hasLinuxBinary says whether there is a daemon for some Linux, which every template has put in:
// which one a builder needs is known once it is up.
func (s *MachineService) hasLinuxBinary() bool {
	if s.binaries == nil {
		return false
	}
	for _, arch := range []string{"amd64", "arm64"} {
		if data, _, err := s.binaries.GetBinary("linux", arch); err == nil && len(data) > 0 {
			return true
		}
	}
	return false
}

const noLinuxBinary = "this server hands out no machine program for Linux, which a template has put in"

// snapshotName is what a template's first build is saved as at its provider: a name of the
// server's own, so that a snapshot of the account's under one it chose is never replaced.
// Uses only lowercase letters, digits, and dashes within 61 chars (so rebuild's "-b" stays <= 63),
// matching Boat's saved-snapshot naming rules.
func snapshotName(_, templateID string) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		default:
			return '-'
		}
	}, templateID)
	name := "acentric-" + clean
	if len(name) > 61 {
		name = strings.TrimRight(name[:61], "-")
	}
	return name
}

// rebuildSnapshotName is what a rebuild saves its snapshot as: of the template's two names, the
// one it is not using. It is known without being written down, so that what a rebuild cut off
// by a stopped server saved is found, and deleted, as the server starts again.
func rebuildSnapshotName(first string, current *string) string {
	if current != nil && *current == first {
		return first + "-b"
	}
	return first
}

// startTemplateBuild stores a template as building, and builds it in the background. It is
// answered with the template as it is building.
func (s *MachineService) startTemplateBuild(ctx context.Context, prov SandboxProvider, acc SandboxAccountRecord, name string, base bool, script string) (SandboxTemplateRecord, error) {
	idHex, err := kit.RandomHex(13)
	if err != nil {
		return SandboxTemplateRecord{}, err
	}
	rec := SandboxTemplateRecord{
		ID:        "tpl_" + idHex,
		AccountID: acc.ID,
		Name:      name,
		Base:      base,
		Script:    script,
		Status:    "building",
		CreatedAt: s.now().UnixMilli(),
	}
	if err := s.store.CreateSandboxTemplate(ctx, rec); err != nil {
		return SandboxTemplateRecord{}, err
	}
	s.runBuildInBackground(prov, acc, rec, false)
	return rec, nil
}

// runBuildInBackground builds a template after the call that asked for it, and writes down
// how it ended. A rebuild keeps the template's snapshot until the new one is saved.
func (s *MachineService) runBuildInBackground(prov SandboxProvider, acc SandboxAccountRecord, rec SandboxTemplateRecord, rebuild bool) {
	buildCtx, cancel := context.WithCancel(s.life.bg)
	b := &templateBuild{cancel: cancel, done: make(chan struct{})}
	s.life.mu.Lock()
	s.life.building[rec.ID] = b
	s.life.mu.Unlock()
	s.life.builds.Add(1)
	go func() {
		defer s.life.builds.Done()
		defer close(b.done)
		defer cancel()
		defer func() {
			s.life.mu.Lock()
			if s.life.building[rec.ID] == b {
				delete(s.life.building, rec.ID)
			}
			s.life.mu.Unlock()
		}()
		s.buildTemplate(buildCtx, prov, acc, rec, rebuild)
	}()
}

func (s *MachineService) buildTemplate(ctx context.Context, prov SandboxProvider, acc SandboxAccountRecord, rec SandboxTemplateRecord, rebuild bool) {
	// Written in the order they are made, and only while it is still building: a template
	// deleted during its build is not written back.
	var writeMu sync.Mutex
	write := func(apply func(*SandboxTemplateRecord)) {
		writeMu.Lock()
		defer writeMu.Unlock()
		latest, err := s.store.GetSandboxTemplate(context.Background(), acc.ID, rec.ID)
		if err != nil || latest.Status != "building" {
			return
		}
		apply(latest)
		_ = s.store.UpdateSandboxTemplate(context.Background(), *latest)
	}
	interval := s.sandboxTimes().TemplateOutput
	var writtenAt time.Time
	onOutput := func(out string) {
		// Not at every change: often enough to be followed.
		if time.Since(writtenAt) < interval {
			return
		}
		writtenAt = time.Now()
		write(func(r *SandboxTemplateRecord) { r.Output = out })
	}
	oldProvID := rec.ProviderTemplateID
	snapName := snapshotName(acc.ID, rec.ID)
	key := s.openSandboxKey(acc.SealedAPIKey)
	cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if rebuild {
		snapName = rebuildSnapshotName(snapName, oldProvID)
		// Never the snapshot in use: what an earlier rebuild left under its name goes first.
		_ = prov.DeleteTemplate(cleanCtx, key, acc.Config, snapName)
	}
	provID, output, err := s.runTemplateBuild(ctx, prov, acc, rec, snapName, onOutput)
	// A builder the provider could not delete, or whose answer was lost, is found by its label.
	s.deleteLeftovers(cleanCtx, prov, acc, key, LabelTemplate, rec.ID)
	if err != nil && ctx.Err() == nil {
		slog.Warn("a sandbox template failed to build", "template", rec.Name, "account", acc.ID, "error", err)
	}
	if err != nil {
		// Its disk may have been being saved: it is not kept.
		_ = prov.DeleteTemplate(cleanCtx, key, acc.Config, snapName)
	}
	finished := s.now().UnixMilli()
	write(func(r *SandboxTemplateRecord) {
		r.Output = output
		r.FinishedAt = &finished
		switch {
		case err == nil:
			r.Status, r.Error = "ready", nil
			if provID != "" {
				r.ProviderTemplateID = &provID
			}
		case rebuild && oldProvID != nil:
			// The snapshot it had still works: it stays ready, and says why it was not replaced.
			msg := "the rebuild failed, and the template was kept as it was: " + err.Error()
			r.Status, r.Error = "ready", &msg
		default:
			msg := err.Error()
			if ctx.Err() != nil {
				msg = "the build was stopped"
			}
			r.Status, r.Error = "failed", &msg
		}
	})
	if err == nil && rebuild && oldProvID != nil && *oldProvID != "" && *oldProvID != provID {
		_ = prov.DeleteTemplate(cleanCtx, key, acc.Config, *oldProvID)
	}
}

// deleteLeftovers deletes what the engine made at a provider and lost track of: builders of a
// template, or a sandbox whose create was never answered, found by their label.
func (s *MachineService) deleteLeftovers(ctx context.Context, prov SandboxProvider, acc SandboxAccountRecord, key protocol.Secret, label, value string) {
	found, err := prov.List(ctx, key, acc.Config, label, value)
	if err != nil {
		slog.Warn("what the engine left at a sandbox provider could not be listed", "label", label, "value", value, "error", err)
		return
	}
	for _, sb := range found {
		if sb.Labels != nil && sb.Labels[label] != value {
			continue
		}
		if err := prov.Delete(ctx, key, acc.Config, sb.ID); err != nil {
			slog.Warn("what the engine left at a sandbox provider could not be deleted", "sandbox", sb.ID, "error", err)
		}
	}
}

// stopTemplateBuild stops a build under way, and waits for it to end.
func (s *MachineService) stopTemplateBuild(templateID string) {
	s.life.mu.Lock()
	b := s.life.building[templateID]
	s.life.mu.Unlock()
	if b == nil {
		return
	}
	b.cancel()
	<-b.done
}

// RecoverSandboxes ends the template builds that were under way when the server last stopped:
// each has failed, and what it left at its provider is deleted. The server runs it as it starts.
func (s *MachineService) RecoverSandboxes(ctx context.Context) error {
	accounts, err := s.store.ListSandboxAccounts(ctx, "")
	if err != nil {
		return err
	}
	for _, acc := range accounts {
		tpls, err := s.store.ListSandboxTemplates(ctx, acc.ID)
		if err != nil {
			return err
		}
		for _, tpl := range tpls {
			s.life.mu.Lock()
			_, under := s.life.building[tpl.ID]
			s.life.mu.Unlock()
			if tpl.Status != "building" || under {
				continue
			}
			finished := s.now().UnixMilli()
			msg := "the server stopped while it was being built"
			tpl.FinishedAt = &finished
			if tpl.ProviderTemplateID != nil {
				// A rebuild: the snapshot it had still works.
				msg = "the server stopped while it was being rebuilt, and the template was kept as it was"
				tpl.Status = "ready"
			} else {
				tpl.Status = "failed"
			}
			tpl.Error = &msg
			if err := s.store.UpdateSandboxTemplate(ctx, tpl); err != nil {
				return err
			}
			prov, ok := s.sandboxes.Get(acc.Provider)
			if !ok {
				continue
			}
			key := s.openSandboxKey(acc.SealedAPIKey)
			s.deleteLeftovers(ctx, prov, acc, key, LabelTemplate, tpl.ID)
			// What it was saving, which is never the snapshot a rebuild's template uses.
			_ = prov.DeleteTemplate(ctx, key, acc.Config, rebuildSnapshotName(snapshotName(acc.ID, tpl.ID), tpl.ProviderTemplateID))
		}
	}
	return nil
}

// baseTemplate is what a sandbox is made from when no template is chosen, at a provider the
// engine builds templates at: the account's base. While it is building, or when it is not
// there or failed, a sandbox cannot be made from it yet: one that is not there or failed is
// built again, and the call is refused with what to do.
func (s *MachineService) baseTemplate(ctx context.Context, prov SandboxProvider, acc SandboxAccountRecord) (*SandboxTemplateRecord, error) {
	tpls, err := s.store.ListSandboxTemplates(ctx, acc.ID)
	if err != nil {
		return nil, err
	}
	var found *SandboxTemplateRecord
	for i := range tpls {
		if tpls[i].Base {
			found = &tpls[i]
			break
		}
	}
	if found != nil && found.Status == "ready" && found.ProviderTemplateID != nil {
		return found, nil
	}
	if found == nil || found.Status != "building" {
		if !s.hasLinuxBinary() {
			return nil, fmt.Errorf("%w: %s", kit.ErrUnavailable, noLinuxBinary)
		}
		if found != nil {
			if err := s.removeTemplate(ctx, prov, acc, found); err != nil {
				return nil, err
			}
		}
		if _, err := s.startTemplateBuild(ctx, prov, acc, baseTemplateName, true, ""); err != nil && !errors.Is(err, kit.ErrNameTaken) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%w: the account's %s template is being built, which takes a few minutes: make the sandbox again once it is ready", kit.ErrConflict, baseTemplateName)
}

// removeTemplate stops a template's build, deletes its snapshot at its provider, and forgets
// it. When the provider cannot be asked it is kept, to be deleted again. One whose account's
// credential the provider refuses is forgotten, and left at the provider.
func (s *MachineService) removeTemplate(ctx context.Context, prov SandboxProvider, acc SandboxAccountRecord, tpl *SandboxTemplateRecord) error {
	s.stopTemplateBuild(tpl.ID)
	if latest, err := s.store.GetSandboxTemplate(ctx, acc.ID, tpl.ID); err == nil {
		tpl = latest
	}
	if tpl.ProviderTemplateID != nil && *tpl.ProviderTemplateID != "" {
		key := s.openSandboxKey(acc.SealedAPIKey)
		if err := prov.DeleteTemplate(ctx, key, acc.Config, *tpl.ProviderTemplateID); err != nil {
			if !errors.Is(err, ErrSandboxCredential) {
				return fmt.Errorf("%w: the template could not be deleted at %s, and was kept: try again (%v)", kit.ErrSandboxProviderError, prov.Describe().Name, err)
			}
			slog.Warn("a sandbox template was left at its provider: it refused the account's credential", "template", tpl.Name)
		}
	}
	return s.store.DeleteSandboxTemplate(ctx, acc.ID, tpl.ID)
}

// ListAccountSandboxes is an account's sandboxes, each with how it stands at its provider now
// (machines/engine.md): `starting` for one the provider has not answered the create of, `gone` for one
// it no longer has, and `unknown` for each when the provider could not be asked.
func (s *MachineService) ListAccountSandboxes(ctx context.Context, p protocol.Principal, accountIDOrName string) (protocol.MachineListResponse, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.MachineListResponse{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	acc, err := s.store.GetSandboxAccount(ctx, accountIDOrName)
	if err != nil {
		return protocol.MachineListResponse{}, err
	}
	recs, err := s.store.ListMachines(ctx, "", string(protocol.MachineSandbox), acc.ID)
	if err != nil {
		return protocol.MachineListResponse{}, err
	}
	var found map[string]protocol.SandboxState
	if len(recs) > 0 {
		found = s.sandboxStates(ctx, acc)
	}
	items := make([]protocol.Machine, 0, len(recs))
	for _, r := range recs {
		m := s.toMachineDTO(r)
		if m.Sandbox != nil {
			sb := *m.Sandbox
			switch {
			case found == nil:
				sb.State = protocol.SandboxUnknown
			case sb.ProviderSandboxID == nil:
				sb.State = protocol.SandboxStarting
			default:
				state, ok := found[*sb.ProviderSandboxID]
				if !ok {
					state = protocol.SandboxGone
				}
				sb.State = state
			}
			m.Sandbox = &sb
		}
		items = append(items, m)
	}
	return protocol.MachineListResponse{Items: items}, nil
}

// sandboxStates is how each sandbox of an account stands at its provider, by its ID there: nil
// when the provider could not be asked.
func (s *MachineService) sandboxStates(ctx context.Context, acc *SandboxAccountRecord) map[string]protocol.SandboxState {
	prov, ok := s.sandboxes.Get(acc.Provider)
	if !ok {
		return nil
	}
	found, err := prov.List(ctx, s.openSandboxKey(acc.SealedAPIKey), acc.Config, LabelAccount, acc.ID)
	if err != nil {
		return nil
	}
	states := make(map[string]protocol.SandboxState, len(found))
	for _, sb := range found {
		states[sb.ID] = sb.State
	}
	return states
}

// sizeOf is the size a sandbox is made in: the one asked for, by its ID, or the provider's
// default without one. Another is refused, with the provider's sizes.
func sizeOf(desc protocol.SandboxProvider, asked string) (string, error) {
	id := strings.TrimSpace(asked)
	if id == "" {
		id = desc.DefaultSize
	}
	if _, ok := desc.Size(id); ok {
		return id, nil
	}
	sizes := make([]string, len(desc.Sizes))
	for i, size := range desc.Sizes {
		sizes[i] = fmt.Sprintf("%s (%d vCPU, %d GB)", size.ID, size.VCPU, size.MemoryGB)
	}
	return "", fmt.Errorf("%w: %s has no size %q. Its sizes: %s", kit.ErrInvalidRequest, desc.Name, id, strings.Join(sizes, ", "))
}
