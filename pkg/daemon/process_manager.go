package daemon

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clockmgr"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
)

const waitingProcessReconcileInterval = 10 * time.Second

// ProcessManager manages a set of ptpProcess
// which could be ptp4l, phc2sys or timemaster.
// Processes in ProcessManager will be started
// or stopped simultaneously.
type ProcessManager struct {
	eventMu           sync.Mutex // event loop and retirement share the installed graph and starts
	profileGeneration *event.ProfileGeneration
	starting          map[process.Process]*startAttempt // guarded by eventMu
	hookMu            sync.Mutex
	startWG           sync.WaitGroup

	process     []process.Process
	eventsIn    chan event.Event
	eventsOut   chan event.Event
	statsIn     <-chan process.EventStats
	latestStats process.EventStats // updated only from the processed-snapshot channel
	eventsDone  chan struct{}
	clockMgr    *clockmgr.ClockManager
	daemon      *Daemon
}

type startAttempt struct {
	stop bool // protected by eventMu
}

// findProcessesByName returns a list of processes with the given name
func (pm *ProcessManager) findProcessesByName(name string) []process.Process {
	var procs []process.Process
	for _, proc := range pm.process {
		if proc.Name() == name {
			procs = append(procs, proc)
		}
	}
	return procs
}

func (pm *ProcessManager) forEachProcess(fn func(process.Process)) {
	for _, p := range pm.process {
		for _, d := range p.DependentProcesses() {
			fn(d)
		}
		fn(p)
	}
}

// runStart makes one attempt and leaves recovery to reconciliation.
func (pm *ProcessManager) runStart(ctx context.Context, p process.Process) {
	if ctx.Err() != nil {
		return
	}
	if err := p.Start(ctx); err != nil {
		if ctx.Err() == nil {
			p.MarkDead()
			glog.Errorf("start %s[%s]: %v", p.Name(), p.ConfigName(), err)
		}
		return
	}
	pm.hookMu.Lock()
	defer pm.hookMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if pm.daemon != nil {
		if profile := p.Profile(); profile != nil {
			pm.daemon.pluginManager.AfterRunPTPCommand(profile, p.Name())
		}
	}
	p.SyncInitialState()
}

// startAsync keeps conditional starts and restarts off the event loop.
// The caller holds eventMu; retirement joins the event loop before waiting.
func (pm *ProcessManager) startAsync(ctx context.Context, p process.Process, cancelStop bool) {
	if ctx.Err() != nil {
		return
	}
	if attempt := pm.starting[p]; attempt != nil {
		if cancelStop {
			attempt.stop = false
		}
		return
	}
	if pm.starting == nil {
		pm.starting = make(map[process.Process]*startAttempt)
	}
	attempt := &startAttempt{}
	pm.starting[p] = attempt
	pm.startWG.Go(func() {
		pm.runStart(ctx, p)
		pm.eventMu.Lock()
		if attempt.stop && ctx.Err() == nil {
			p.Stop()
		}
		delete(pm.starting, p)
		pm.eventMu.Unlock()
	})
}

// StartProcesses makes one blocking attempt per eligible Immediate process using the generation context.
func (pm *ProcessManager) StartProcesses(ctx context.Context) error {
	pm.forEachProcess(func(p process.Process) {
		if ctx.Err() != nil {
			return
		}
		if st := p.State(); st != process.Created && st != process.Stopped {
			return
		}
		cond := process.GetCondition(p, process.ActionStart, process.Immediate{})
		if _, immediate := cond.(process.Immediate); !immediate {
			glog.Infof("ProcessManager: waiting to start %s until %s", p.Name(), cond)
			return
		}
		pm.runStart(ctx, p)
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	pm.startEvents(ctx)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-pm.eventsDone:
		return errors.New("process event loop exited during startup")
	default:
		return nil
	}
}

// drainEvents discards events from the fully retired generation.
func (pm *ProcessManager) drainEvents() {
	for {
		select {
		case _, ok := <-pm.eventsIn:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

// startEvents starts the event loop for the installed profile generation.
func (pm *ProcessManager) startEvents(ctx context.Context) {
	pm.eventMu.Lock()
	defer pm.eventMu.Unlock()
	if pm.eventsDone != nil {
		return
	}
	done := make(chan struct{})
	pm.eventsDone = done
	go func() {
		defer close(done)
		pm.processEvents(ctx)
	}()
}

func (pm *ProcessManager) processEvents(ctx context.Context) {
	reconcileTicker := time.NewTicker(waitingProcessReconcileInterval)
	defer reconcileTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			glog.V(20).Info("ProcessManager: event forwarder stopped (context cancelled)")
			return
		case ev, ok := <-pm.eventsIn:
			if !ok {
				glog.V(20).Info("ProcessManager: event forwarder stopped (inbound closed)")
				return
			}
			pm.withActiveGeneration(ctx, func() { pm.dispatchEvent(ctx, ev) })
		case stats, ok := <-pm.statsIn:
			if !ok {
				pm.statsIn = nil
				pm.withActiveGeneration(ctx, func() { pm.latestStats = process.EventStats{} })
				continue
			}
			pm.withActiveGeneration(ctx, func() {
				if pm.profileGeneration.Accepts(stats.ProfileGenerationID) {
					pm.latestStats = stats
					pm.reconcileWaiting(ctx, false)
				}
			})
		case <-reconcileTicker.C:
			pm.withActiveGeneration(ctx, func() {
				pm.reconcileWaiting(ctx, true)
			})
		}
	}
}

func (pm *ProcessManager) withActiveGeneration(ctx context.Context, handle func()) {
	// Event effects must finish before retirement can touch the graph.
	pm.eventMu.Lock()
	defer pm.eventMu.Unlock()
	if ctx.Err() == nil {
		handle()
	}
}

func (pm *ProcessManager) dispatchEvent(ctx context.Context, ev event.Event) {
	if !pm.profileGeneration.Accepts(ev.ProfileGenerationID) {
		return
	}
	ps, isPS := ev.Data.(*event.ProcessStatusData)
	if isPS {
		if p := pm.findProcess(ev); p != nil {
			UpdateProcessStatusMetrics(p.Name(), p.ConfigName(), ps.Status)
		}
	}
	if !isPS || ps.Status == PtpProcessDown {
		select {
		case pm.eventsOut <- ev:
		case <-ctx.Done():
			return
		}
	}
	pm.evalActions(ctx, ev)
}

// installProfileGeneration publishes the generation of the installed process graph.
func (pm *ProcessManager) installProfileGeneration(generation *event.ProfileGeneration) {
	pm.eventMu.Lock()
	defer pm.eventMu.Unlock()
	pm.profileGeneration = generation
	pm.latestStats = process.EventStats{}
}

// retireProfileGeneration joins the canceled event loop and its admitted starts.
func (pm *ProcessManager) retireProfileGeneration() {
	pm.eventMu.Lock()
	done := pm.eventsDone
	pm.eventMu.Unlock()
	if done != nil {
		<-done
	}
	pm.startWG.Wait()
	pm.eventMu.Lock()
	pm.eventsDone = nil
	pm.latestStats = process.EventStats{}
	pm.eventMu.Unlock()
}

// nextCondition accounts for pending transitions before the process state changes.
func (pm *ProcessManager) nextCondition(p process.Process) (process.Action, process.Condition) {
	var st process.State
	if s := pm.starting[p]; s != nil {
		if s.stop {
			st = process.Stopped
		} else {
			st = process.Running // Stop conditions can revoke a start before it completes.
		}
	} else {
		st = p.State()
	}
	switch st {
	case process.Created:
		return process.ActionStart, process.GetCondition(p, process.ActionStart, nil)
	case process.Stopped:
		return process.ActionRestart, process.GetCondition(p, process.ActionRestart, nil)
	case process.Dead:
		return process.ActionRecover, process.GetCondition(p, process.ActionRecover, process.Immediate{})
	case process.Starting, process.Running:
		return process.ActionStop, process.GetCondition(p, process.ActionStop, nil)
	}
	return 0, nil
}

// stopForCondition lets an in-flight start finish before Stop.
func (pm *ProcessManager) stopForCondition(p process.Process) {
	if attempt := pm.starting[p]; attempt != nil {
		attempt.stop = true
		return
	}
	p.Stop()
}

// sourceProcessUp reports whether the process with the given name and config
// is currently starting or running. Dependent processes are considered too.
func (pm *ProcessManager) sourceProcessUp(name, cfg string) bool {
	found := false
	pm.forEachProcess(func(p process.Process) {
		if found || p.Name() != name {
			return
		}
		if cfg != "" && p.ConfigName() != cfg {
			return
		}
		switch p.State() {
		case process.Starting, process.Running:
			found = true
		}
	})
	return found
}

// readLatestStats reports whether it accepted a queued snapshot for the current generation.
func (pm *ProcessManager) readLatestStats() bool {
	// A plugin/process event may be selected while a newer snapshot is already
	// queued. Use that pushed value rather than evaluating an older cached state.
	select {
	case stats, ok := <-pm.statsIn:
		if ok && pm.profileGeneration.Accepts(stats.ProfileGenerationID) {
			pm.latestStats = stats
			return true
		} else if !ok {
			pm.statsIn = nil
			pm.latestStats = process.EventStats{}
		}
	default:
	}
	return false
}

// reconcileWaiting retries dead processes on the ticker and evaluates persistent conditions.
func (pm *ProcessManager) reconcileWaiting(ctx context.Context, retryDead bool) {
	if ctx.Err() != nil {
		return
	}
	pm.readLatestStats()
	pm.forEachProcess(func(p process.Process) {
		if ctx.Err() != nil {
			return
		}
		action, cond := pm.nextCondition(p)
		if action == process.ActionRecover && !retryDead {
			return
		}
		sc, ok := cond.(process.StateAwareCondition)
		if ok {
			if !sc.MetByCurrentState(p, pm.sourceProcessUp, pm.latestStats) {
				return
			}
		} else if action != process.ActionRecover {
			// Only a crash retry can reuse a transient start condition without replaying it.
			return
		}
		switch action {
		case process.ActionStop:
			glog.Infof("ProcessManager: %s stop condition %s satisfied by current state", p.Name(), cond)
			pm.stopForCondition(p)
		case process.ActionStart, process.ActionRestart, process.ActionRecover:
			pm.startAsync(ctx, p, false)
		}
	})
}

func (pm *ProcessManager) evalActions(ctx context.Context, ev event.Event) {
	if ctx.Err() != nil {
		return
	}
	// This path observes transient process/plugin events (and resets composite
	// event history). Clock readiness is evaluated only during reconciliation,
	// using snapshots pushed after clock processing.
	stats := process.EventStats{}

	// Running and in-flight processes can have stop conditions too.
	pm.forEachProcess(func(p process.Process) {
		if ctx.Err() != nil {
			return
		}
		action, cond := pm.nextCondition(p)
		if action == process.ActionRecover {
			// Only the ticker retries a dead process, but a stop event can still revoke that retry.
			action, cond = process.ActionStop, process.GetCondition(p, process.ActionStop, nil)
		}
		if cond == nil || !cond.Met(p, ev, stats) {
			if cond != nil && action != process.ActionStop {
				glog.Infof("ProcessManager: waiting to (re)start %s until %s", p.Name(), cond)
			}
			return
		}
		switch action {
		case process.ActionStop:
			glog.V(2).Infof("ProcessManager: stop condition met for %s (%s) on source=%s", p.Name(), cond, ev.Source)
			pm.stopForCondition(p)
		case process.ActionStart, process.ActionRestart:
			pm.startAsync(ctx, p, true)
		}
	})
}

func (pm *ProcessManager) findProcess(ev event.Event) process.Process {
	for _, p := range pm.process {
		if p.Name() == string(ev.Source) && p.ConfigName() == ev.CfgName {
			return p
		}
		for _, d := range p.DependentProcesses() {
			if d.Name() == string(ev.Source) && d.ConfigName() == ev.CfgName {
				return d
			}
		}
	}
	return nil
}

func sendProcessStatusEvent(generation *event.ProfileGeneration, ch chan<- event.Event, source event.EventSource, cfgName string, clockType event.ClockType, iface string, status int64) {
	generation.Send(ch, event.ProcessStatusEvent(source, cfgName, clockType, iface, status))
}

// stopAllProcesses stops the graph concurrently and cleans up after all stops finish.
func (pm *ProcessManager) stopAllProcesses() {
	var stops sync.WaitGroup
	pm.forEachProcess(func(p process.Process) {
		stops.Go(func() {
			glog.Infof("Stopping %s", p.Name())
			stopAndWait(p)
			glog.Infof("Stopped %s", p.Name())
		})
	})
	stops.Wait()

	for _, p := range pm.process {
		if ptp, ok := p.(*ptpProcess); ok {
			for _, d := range ptp.depProcess {
				deleteProcessStatusMetrics(d.ConfigName(), d.Name())
			}
			ptp.depProcess = nil
			ptp.hasCollectedMetrics = false

			// Cleanup metrics
			deleteMetrics(ptp.ifaces, ptp.haProfile, ptp.name, ptp.configName, ptp.messageTag)

			if ptp.name == event.Synce4lProcessName && ptp.syncERelations != nil {
				deleteSyncEMetrics(ptp.name, ptp.configName, ptp.syncERelations)
			}
		} else {
			deleteProcessStatusMetrics(p.ConfigName(), p.Name())
		}
	}
}

// Called after start admission has closed, so Wait cannot race a new start.
func stopAndWait(p process.Process) {
	if err := p.Stop(); err != nil {
		glog.Errorf("stopping %s[%s]: %v", p.Name(), p.ConfigName(), err)
	}
	switch p := p.(type) {
	case *GPSD:
		p.wg.Wait()
	case *GpsPipe:
		p.wg.Wait()
	case *PMCProcess:
		p.wg.Wait()
	case interface{ Wait() }:
		p.Wait()
	}
}
