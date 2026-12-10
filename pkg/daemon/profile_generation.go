package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/golang/glog"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/debug"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/leap"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
)

const profileShutdownGrace = 30 * time.Second

func (dn *Daemon) shutdownRequested() bool {
	select {
	case <-dn.stopCh:
		return true
	default:
		return false
	}
}

// Each published manager owns its processes, event handler, and CEP replay gate.
func (dn *Daemon) newProfileGeneration() (*ProcessManager, error) {
	dn.generationMu.Lock()
	defer dn.generationMu.Unlock()
	if dn.shutdownRequested() || dn.hardwareUpdatesPending != 0 {
		return nil, context.Canceled
	}
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan event.Event, 100)
	pm := &ProcessManager{
		ctx: ctx, cancel: cancel, liveGate: &liveGate{}, eventChannel: events,
		ptpEventHandler: event.Init(dn.nodeName, dn.stdoutToSocket, eventSocket, events, ctx.Done(), Offset, ClockState, ClockClassMetrics),
	}
	pm.liveGate.Reset()
	dn.processManager = pm
	return pm, nil
}

func (pm *ProcessManager) admit() bool {
	pm.workMu.Lock()
	defer pm.workMu.Unlock()
	if pm.ctx == nil || pm.ctx.Err() != nil {
		return false
	}
	pm.work.Add(1)
	return true
}

func (pm *ProcessManager) done() <-chan struct{} {
	if pm.ctx == nil {
		return nil
	}
	return pm.ctx.Done()
}

func (pm *ProcessManager) startWork(fn func()) bool {
	if !pm.admit() {
		return false
	}
	go func() {
		defer pm.work.Done()
		if pm.ctx.Err() == nil {
			fn()
		}
	}()
	return true
}

func (dn *Daemon) cancelGeneration() {
	dn.generationMu.Lock()
	defer dn.generationMu.Unlock()
	if pm := dn.processManager; pm != nil && pm.cancel != nil {
		pm.cancel()
	}
}

// Caller holds applyMu. A deadline limits the caller, not the old generation's ownership.
func (dn *Daemon) retireProfile() error {
	if dn.retiring == nil {
		pm := dn.processManager
		if pm == nil || pm.cancel == nil {
			return nil
		}
		dn.readyTracker.setConfig(false)
		pm.cancel()
		done := make(chan struct{})
		dn.retiring = done
		go func() {
			defer close(done)
			pm.retire()
		}()
	}
	timer := time.NewTimer(profileShutdownGrace)
	defer timer.Stop()
	select {
	case <-dn.retiring:
		dn.retiring = nil
		dn.generationMu.Lock()
		dn.processManager = nil
		dn.generationMu.Unlock()
		dn.readyTracker.setProcessManager(nil)
		return nil
	case <-timer.C:
		return errors.New("timed out retiring PTP profile; old work still owns its resources")
	}
}

func (pm *ProcessManager) retire() {
	// A successful admission must precede the wait, even when cancel races it.
	pm.workMu.Lock()
	pm.workMu.Unlock()
	for _, p := range pm.process {
		for i := len(p.depProcess) - 1; i >= 0; i-- {
			p.depProcess[i].CmdStop()
		}
	}
	pm.work.Wait()
	if pm.waitPlugins != nil {
		pm.waitPlugins()
	}
	for _, p := range pm.process {
		for _, d := range p.depProcess {
			if waiter, ok := d.(interface{ Wait() }); ok {
				waiter.Wait()
			}
		}
		deleteMetrics(p.ifaces, p.haProfile, p.name, p.configName)
		if p.name == syncEProcessName && p.syncERelations != nil {
			deleteSyncEMetrics(p.name, p.configName, p.syncERelations)
		}
	}
	if lm := leap.LeapMgr; lm != nil {
		lm.RetireProfile()
	}
	pm.ptpEventHandler.Retire()
	debug.ClearState()
}

func (dn *Daemon) shutdown() {
	dn.applyMu.Lock()
	defer dn.applyMu.Unlock()
	if err := dn.retireProfile(); err != nil {
		glog.Error(err)
		<-dn.retiring
	}
}

func (dn *Daemon) setHardwareProfileSnapshot(profiles []ptpv1.PtpProfile) {
	if err := dn.interfaceResolver.Refresh(); err != nil {
		glog.Warningf("Failed to refresh interface resolver, name resolution may use stale data: %v", err)
	}
	for i := range profiles {
		dn.interfaceResolver.ResolveProfileInterfaces(&profiles[i])
	}
	dn.hardwareConfigManager.SetPtpConfig(&ptpv1.PtpConfig{Spec: ptpv1.PtpConfigSpec{Profile: profiles}})
}
