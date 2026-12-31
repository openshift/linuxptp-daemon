package daemon

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clock"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clockmgr"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/hardwareconfig"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/network"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/plugin"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	ptpv2alpha1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reconcileForTest joins starts when tests drive the handler without the event loop.
func (pm *ProcessManager) reconcileForTest(ctx context.Context) {
	pm.withActiveGeneration(ctx, func() { pm.reconcileWaiting(ctx, false) })
	pm.startWG.Wait()
}

func TestProfileGenerationDropsStaleWorkAndAdmitsStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		oldCtx, retire := context.WithCancel(ctx)
		defer retire()
		old := &event.ProfileGeneration{GenerationID: 1, Context: oldCtx}
		current := &event.ProfileGeneration{GenerationID: 2, Context: ctx}
		queue := make(chan event.Event, 4)
		cm := clockmgr.Init("test", queue, nil, nil, nil, nil)
		stats := make(chan process.EventStats, 1)
		pm := &ProcessManager{eventsIn: make(chan event.Event, 4), eventsOut: queue, statsIn: stats}
		pm.installProfileGeneration(old)
		pm.startEvents(oldCtx)
		pm.eventsIn <- old.Stamp(event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, Reset: true})
		delayedReset := <-queue // was admitted by ProcessManager before retirement
		retire()
		pm.retireProfileGeneration()

		waiter := &stubProcess{name: "waiter", conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnSourceQualified{ConfigName: ptp4lConfig},
		}}
		dead := &stubProcess{name: event.Ts2PhcProcessName, state: process.Dead, cfgName: "ts2phc.0.config"}
		pm.process = []process.Process{waiter, dead}
		cm.SetProfileGeneration(current)
		cm.SetApplying(true)
		clk, err := clock.NewTBC(ptp4lConfig, func() int { return 37 }, &pmc.MockClient{}, "")
		require.NoError(t, err)
		require.NoError(t, cm.AddClock(clk))
		qlf, err := cm.ConfigureSourceQualification(ptp4lConfig, []string{"tr0"}, utils.QualificationConfig{
			QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 1, DisqualifiedSamples: 1}, nil)
		require.NoError(t, err)
		pm.installProfileGeneration(current)
		pm.startEvents(ctx)
		stats <- process.EventStats{ProfileGenerationID: old.ID(), SourceQualified: map[string]bool{ptp4lConfig: true}}
		pm.eventsIn <- old.Stamp(event.ProcessStatusEvent(event.TS2PHC, dead.ConfigName(), event.TBC, "", PtpProcessDown))
		synctest.Wait()
		require.Zero(t, waiter.Starts())
		require.Zero(t, dead.Starts())
		require.Empty(t, queue)

		for _, observation := range []*event.PTPSourceObservation{
			{Generation: qlf, PortRole: utils.ToPtr(parserconstants.PortRoleSlave)},
			{Generation: qlf, ServoState: "s2", Offset: 5},
		} {
			pm.eventsIn <- current.Stamp(event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, IFace: "tr0", Data: observation})
			cm.ProcessEvent(<-queue)
		}
		cm.ProcessEvent(delayedReset)
		cm.ProcessEvent(old.Stamp(event.Event{Source: event.PTP4l, CfgName: ptp4lConfig,
			Data: &event.PTPSourceObservation{Generation: qlf, SourceLost: true}}))
		stats <- <-cm.StatsUpdatesCh()
		synctest.Wait()
		require.Equal(t, 1, waiter.Starts(), "startup evidence must be accepted without replay")
	})
}

func TestHardwareUpdateWaitsForSourceLossEvenAfterTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		generation := &event.ProfileGeneration{GenerationID: 1, Context: ctx}
		cm := clockmgr.Init("test", make(chan event.Event, 4), nil, nil, nil, nil)
		pm := &ProcessManager{clockMgr: cm}
		dn := &Daemon{profileGeneration: generation, cancelProfileGeneration: cancel, ctx: context.Background(), nextGenerationID: 1, processManager: pm,
			readyTracker: &ReadyTracker{}, hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
		cm.SetProfileGeneration(generation)
		pm.installProfileGeneration(generation)
		clk, err := clock.NewTBC(ptp4lConfig, func() int { return 37 }, &pmc.MockClient{}, "")
		require.NoError(t, err)
		require.NoError(t, cm.AddClock(clk))
		started, release := make(chan struct{}), make(chan struct{})
		releaseAction := sync.OnceFunc(func() { close(release) })
		defer releaseAction()
		calls := make(chan bool, 3)
		p := &ptpProcess{ExecProcess: ExecProcess{name: event.Ptp4lProcessName, configName: ptp4lConfig, profileGeneration: generation},
			dn: dn, sourceQualification: &sourceQualificationRuntime{ctx: ctx},
			pm: sourceInputPlugin(func(qualified bool) error {
				calls <- qualified
				select {
				case <-started:
				default:
					close(started)
					<-release
				}
				return nil
			}),
		}
		qlf, err := cm.ConfigureSourceQualification(ptp4lConfig, []string{"tr0"}, utils.QualificationConfig{
			QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 1, DisqualifiedSamples: 1}, p.applySourceCondition)
		require.NoError(t, err)
		p.sourceQualification.generation = qlf
		pm.process = []process.Process{p}
		send := func(observation *event.PTPSourceObservation) {
			observation.Generation = qlf
			cm.ProcessEvent(generation.Stamp(event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, IFace: "tr0", Data: observation}))
		}
		send(&event.PTPSourceObservation{PortRole: utils.ToPtr(parserconstants.PortRoleSlave)})
		<-started
		send(&event.PTPSourceObservation{ServoState: "s2", Offset: 5})
		send(&event.PTPSourceObservation{SourceLost: true})
		require.ErrorContains(t, dn.UpdateHardwareConfig(nil), "timed out retiring")
		require.False(t, dn.hardwareConfigManager.HasReadyHardwareConfigs())
		require.ErrorContains(t, dn.applyNodePTPProfiles(), "HardwareConfig update")
		releaseAction()
		require.NoError(t, dn.UpdateHardwareConfig(nil))
		require.Len(t, calls, 2)
		require.False(t, <-calls)
		require.False(t, <-calls, "pending source loss must finish, but the queued enable must not run")
		require.True(t, dn.hardwareConfigManager.HasReadyHardwareConfigs())
	})
}

func TestDaemonShutdownWaitsForRetirement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stop, retiring, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(retiring) })
		defer finish()
		dn := &Daemon{ctx: ctx, ptpUpdate: &LinuxPTPConfUpdate{}, stopCh: stop, cancel: cancel, retiring: retiring,
			processManager: &ProcessManager{clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}}
		go func() { defer close(done); dn.Run(ctx) }()
		close(stop)
		synctest.Wait()
		time.Sleep(profileShutdownGrace)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("final shutdown must outlast the reload timeout")
		default:
		}
		finish()
		<-done
		require.Nil(t, dn.retiring)
	})
}

// TestShutdownCancelsAnApplyBeforeWaitingForIt covers a shutdown during startup.
func TestShutdownCancelsAnApplyBeforeWaitingForIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	stopNow := sync.OnceFunc(func() { close(stop) })
	defer stopNow()
	updates := make(chan bool, 1)
	dn := &Daemon{ctx: ctx, cancel: cancel, stopCh: stop, hwUpdateFailed: true,
		ptpUpdate: &LinuxPTPConfUpdate{UpdateCh: updates}, readyTracker: &ReadyTracker{},
		processManager: &ProcessManager{clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}}
	// Keep Run inside applyNodePTPProfiles, as it would be during a blocking start.
	dn.applyMu.Lock()
	unlock := sync.OnceFunc(dn.applyMu.Unlock)
	defer unlock()
	done := make(chan struct{})
	go func() { defer close(done); dn.Run(ctx) }()
	updates <- true
	require.Eventually(t, func() bool { return len(updates) == 0 }, time.Second, time.Millisecond)
	stopNow()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Error("shutdown must cancel before the apply returns")
	}
	unlock()
	<-done
}

type blockingStopProcess struct {
	stubProcess
	entered chan struct{}
	release chan struct{}
}

type lateMetricStopProcess struct{ stubProcess }

func (p *lateMetricStopProcess) Stop() error {
	UpdateProcessStatusMetrics("late-writer", "old.config", PtpProcessDown)
	return p.stubProcess.Stop()
}

func TestRetirementClearsMetricsWrittenDuringStop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	generation := &event.ProfileGeneration{GenerationID: 1, Context: ctx}
	pm := &ProcessManager{process: []process.Process{&lateMetricStopProcess{stubProcess: stubProcess{name: "stopper"}}},
		clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
	pm.installProfileGeneration(generation)
	dn := &Daemon{profileGeneration: generation, cancelProfileGeneration: cancel, processManager: pm, readyTracker: &ReadyTracker{}}
	t.Cleanup(func() { ProcessStatus.DeleteLabelValues("late-writer", NodeName, "old.config") })

	require.NoError(t, dn.retireProfile())
	require.False(t, ProcessStatus.DeleteLabelValues("late-writer", NodeName, "old.config"))
}

// Stop simulates a process whose shutdown is stuck.
func (p *blockingStopProcess) Stop() error {
	close(p.entered)
	<-p.release
	return p.stubProcess.Stop()
}

// TestRetirementStopsAllProcessesBeforeWaiting covers blocked dependents and the reload barrier.
func TestRetirementStopsAllProcessesBeforeWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		generation := &event.ProfileGeneration{GenerationID: 1, Context: ctx}
		slow := &blockingStopProcess{stubProcess: stubProcess{name: "slow"}, entered: make(chan struct{}), release: make(chan struct{})}
		release := sync.OnceFunc(func() { close(slow.release) })
		defer release()
		dependent := &stubProcess{name: "dependent"}
		other := &stubProcess{name: "other"}
		pm := &ProcessManager{process: []process.Process{dependent, slow, other},
			clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
		pm.installProfileGeneration(generation)
		dn := &Daemon{profileGeneration: generation, cancelProfileGeneration: cancel, processManager: pm, readyTracker: &ReadyTracker{}}

		dn.applyMu.Lock()
		defer dn.applyMu.Unlock()
		require.ErrorContains(t, dn.retireProfile(), "timed out retiring")
		synctest.Wait()
		select {
		case <-slow.entered:
		default:
			t.Fatal("the slow stop was not called")
		}
		require.Equal(t, 1, dependent.Stops(), "another process must not wait for the stuck stop")
		require.Equal(t, 1, other.Stops(), "other processes must also be stopped")
		require.Len(t, pm.process, 3, "a timeout must not release the old graph")
		release()
		require.NoError(t, dn.retireProfile())
		require.Equal(t, 1, slow.Stops())
		require.Empty(t, pm.process)
	})
}

// TestStartFailureRetriesOnlyOnTicker also checks that recovery leaves healthy processes running.
func TestStartFailureRetriesOnlyOnTicker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		failed := &stubProcess{name: event.Ptp4lProcessName, cfgName: ptp4lConfig, startErr: assert.AnError}
		healthy := &stubProcess{name: event.Phc2SysProcessName}
		stats := make(chan process.EventStats, 1)
		in, out := make(chan event.Event, 1), make(chan event.Event, 1)
		pm := &ProcessManager{process: []process.Process{failed, healthy}, eventsIn: in, eventsOut: out, statsIn: stats}
		require.NoError(t, pm.StartProcesses(ctx))
		require.Equal(t, 1, failed.Starts())

		stats <- process.EventStats{}
		in <- event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, Data: &event.OffsetData{Offset: 5}}
		time.Sleep(waitingProcessReconcileInterval - time.Millisecond)
		synctest.Wait()
		require.Len(t, out, 1, "telemetry still reaches the clock")
		require.Equal(t, 1, failed.Starts(), "neither events nor snapshots may retry a failed start")

		time.Sleep(time.Millisecond)
		synctest.Wait()
		require.Equal(t, 2, failed.Starts(), "a failed retry stays pending for the next tick")
		failed.mu.Lock()
		failed.startErr = nil
		failed.mu.Unlock()
		time.Sleep(2 * waitingProcessReconcileInterval)
		synctest.Wait()
		require.Equal(t, process.Running, failed.State())
		require.Equal(t, 3, failed.Starts())
		require.Equal(t, 1, healthy.Starts(), "retry must not rebuild the profile")
		require.Zero(t, healthy.Stops())
	})
}

type syncCountingProcess struct {
	stubProcess
	syncs atomic.Int32
}

// SyncInitialState counts startup hooks across recoveries.
func (p *syncCountingProcess) SyncInitialState() { p.syncs.Add(1) }

// TestReconcileTreatsFailedAndCrashedEqually recovers both kinds of dead process.
func TestReconcileTreatsFailedAndCrashedEqually(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		failed := &syncCountingProcess{stubProcess: stubProcess{name: "failed", startErr: assert.AnError}}
		crashed := &syncCountingProcess{stubProcess: stubProcess{name: "crashed", state: process.Dead}}
		updates := make(chan process.EventStats, 1)
		pm := &ProcessManager{process: []process.Process{failed, crashed}, statsIn: updates}
		require.NoError(t, pm.StartProcesses(ctx))
		require.Equal(t, process.Dead, failed.State())
		failed.mu.Lock()
		failed.startErr = nil
		failed.mu.Unlock()
		updates <- process.EventStats{}
		synctest.Wait()
		require.Equal(t, 1, failed.Starts(), "snapshots must not trigger a restart")
		require.Zero(t, crashed.Starts())
		time.Sleep(waitingProcessReconcileInterval)
		synctest.Wait()
		require.Equal(t, 2, failed.Starts())
		require.Equal(t, 1, crashed.Starts())
		require.Equal(t, int32(1), failed.syncs.Load())
		require.Equal(t, int32(1), crashed.syncs.Load())
	})
}

// TestStopPreventsDeadProcessRecovery preserves the requested stop across reconciliation.
func TestStopPreventsDeadProcessRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &stubProcess{name: "waiter", state: process.Dead, conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: "start"},
			process.ActionStop:  process.OnPluginEvent{EventName: "stop"},
		}}
		in, out := make(chan event.Event, 1), make(chan event.Event, 2)
		pm := &ProcessManager{process: []process.Process{p}, eventsIn: in, eventsOut: out}
		pm.startEvents(ctx)
		in <- event.PluginEvent("plugin", "stop")
		synctest.Wait()
		require.Equal(t, process.Stopped, p.State())
		time.Sleep(2 * waitingProcessReconcileInterval)
		synctest.Wait()
		require.Zero(t, p.Starts())
		in <- event.PluginEvent("plugin", "start")
		synctest.Wait()
		require.Equal(t, 1, p.Starts())
	})
}

// TestReconcileDeadRespectsReadiness avoids restarting against a degraded source.
func TestReconcileDeadRespectsReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &stubProcess{name: "waiter", state: process.Dead, conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnSourceQualified{ConfigName: ptp4lConfig},
		}}
		updates := make(chan process.EventStats, 1)
		pm := &ProcessManager{process: []process.Process{p}, statsIn: updates}
		pm.startEvents(ctx)
		updates <- process.EventStats{SourceQualified: map[string]bool{ptp4lConfig: false}}
		time.Sleep(waitingProcessReconcileInterval)
		synctest.Wait()
		require.Zero(t, p.Starts())
		updates <- process.EventStats{SourceQualified: map[string]bool{ptp4lConfig: true}}
		synctest.Wait()
		require.Zero(t, p.Starts(), "snapshots do not restart dead processes")
		time.Sleep(waitingProcessReconcileInterval)
		synctest.Wait()
		require.Equal(t, 1, p.Starts())
	})
}

// TestHardwareUpdateWaitsForInitialStart prevents hardware updates from overlapping startup.
func TestHardwareUpdateWaitsForInitialStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		generationCtx, cancelGeneration := context.WithCancel(ctx)
		defer cancelGeneration()
		generation := &event.ProfileGeneration{GenerationID: 1, Context: generationCtx}
		failed := &stubProcess{name: event.Ptp4lProcessName, startErr: assert.AnError}
		active := &blockedSyncProcess{stubProcess: stubProcess{name: event.DpllProcessName},
			entered: make(chan struct{}), release: make(chan struct{})}
		queued := &stubProcess{name: "queued"}
		finish := sync.OnceFunc(func() { close(active.release) })
		defer finish()
		pm := &ProcessManager{process: []process.Process{failed, active, queued},
			clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
		pm.installProfileGeneration(generation)
		dn := &Daemon{ctx: ctx, profileGeneration: generation, cancelProfileGeneration: cancelGeneration,
			processManager: pm, readyTracker: &ReadyTracker{}, hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
		started := make(chan error, 1)
		go func() {
			dn.applyMu.Lock()
			defer dn.applyMu.Unlock()
			started <- pm.StartProcesses(generationCtx)
		}()
		<-active.entered
		updated := make(chan error, 1)
		go func() { updated <- dn.UpdateHardwareConfig(nil) }()
		<-generationCtx.Done()
		require.Zero(t, active.Stops(), "the hardware update waits for the startup hook")
		select {
		case err := <-updated:
			t.Fatalf("hardware update finished during startup: %v", err)
		default:
		}
		finish()
		require.ErrorIs(t, <-started, context.Canceled)
		require.NoError(t, <-updated)
		require.Equal(t, 1, active.Stops())
		require.Equal(t, 1, failed.Starts())
		require.Zero(t, queued.Starts(), "cancellation prevents later initial starts")
	})
}

// TestHardwareUpdateCancelsPendingApply covers an update before the new generation exists.
func TestHardwareUpdateCancelsPendingApply(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	oldCtx, cancelOld := context.WithCancel(ctx)
	defer cancelOld()
	old := &event.ProfileGeneration{GenerationID: 1, Context: oldCtx}
	retiring := make(chan struct{})
	finishRetirement := sync.OnceFunc(func() { close(retiring) })
	defer finishRetirement()
	pm := &ProcessManager{clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
	hwconfigs := []ptpv1.HwConfig{}
	refresh := false
	dn := &Daemon{ctx: ctx, profileGeneration: old, cancelProfileGeneration: cancelOld, retiring: retiring,
		processManager: pm, readyTracker: &ReadyTracker{}, ptpUpdate: &LinuxPTPConfUpdate{}, hwconfigs: &hwconfigs,
		refreshNodePtpDevice: &refresh, interfaceResolver: network.NewInterfaceResolverWithInterfaces(nil),
		hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
	originalPrefix := configPrefix
	configPrefix = t.TempDir()
	t.Cleanup(func() { configPrefix = originalPrefix })
	applied := make(chan error, 1)
	go func() { applied <- dn.applyNodePTPProfiles() }()
	require.Eventually(t, pm.clockMgr.IsApplying, time.Second, time.Millisecond)
	updated := make(chan error, 1)
	go func() { updated <- dn.UpdateHardwareConfig(nil) }()
	select {
	case <-oldCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("hardware update did not cancel the old generation")
	}
	finishRetirement()
	applyErr, updateErr := <-applied, <-updated
	require.ErrorIs(t, applyErr, context.Canceled)
	require.NoError(t, updateErr)
	require.False(t, refresh, "a superseded apply must not start a new generation")
}

func TestHardwareUpdateCancelsRemainingProfiles(t *testing.T) {
	for _, ha := range []bool{false, true} {
		t.Run(map[bool]string{false: "standalone", true: "HA members"}[ha], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			profiles := []ptpv1.PtpProfile{
				{Name: utils.ToPtr("a"), PtpSettings: map[string]string{clockTypeSetting: TGM}},
				{Name: utils.ToPtr("b"), PtpSettings: map[string]string{clockTypeSetting: TGM}},
			}
			if ha {
				profiles = append(profiles, ptpv1.PtpProfile{Name: utils.ToPtr("ha"),
					PtpSettings: map[string]string{PTP_HA_IDENTIFIER: "a,b"}, Phc2sysOpts: utils.ToPtr("-a -r")})
			}
			entered, release := make(chan struct{}), make(chan struct{})
			finish := sync.OnceFunc(func() { close(release) })
			defer finish()
			calls := make(chan string, len(profiles))
			pm := &ProcessManager{clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
			hwconfigs := []ptpv1.HwConfig{}
			refresh := false
			dn := &Daemon{ctx: ctx, processManager: pm, readyTracker: &ReadyTracker{},
				ptpUpdate: &LinuxPTPConfUpdate{NodeProfiles: profiles}, hwconfigs: &hwconfigs,
				refreshNodePtpDevice: &refresh, interfaceResolver: network.NewInterfaceResolverWithInterfaces(nil),
				hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil),
				pluginManager: plugin.PluginManager{Plugins: map[string]*plugin.Plugin{
					"test": {OnPTPConfigChange: func(_ *interface{}, p *ptpv1.PtpProfile) error {
						calls <- *p.Name
						if *p.Name == "a" {
							close(entered)
							<-release
						}
						return nil
					}},
				}}}
			originalPrefix := configPrefix
			configPrefix = t.TempDir()
			t.Cleanup(func() { configPrefix = originalPrefix })
			applied := make(chan error, 1)
			go func() { applied <- dn.applyNodePTPProfiles() }()
			<-entered
			dn.generationMu.Lock()
			generation := dn.profileGeneration
			dn.generationMu.Unlock()
			updated := make(chan error, 1)
			go func() { updated <- dn.UpdateHardwareConfig(nil) }()
			<-generation.Context.Done()
			select {
			case <-updated:
				t.Fatal("hardware update must wait for the active hook")
			default:
			}
			finish()
			applyErr, updateErr := <-applied, <-updated
			require.ErrorIs(t, applyErr, context.Canceled)
			require.NoError(t, updateErr)
			require.Equal(t, "a", <-calls)
			require.Empty(t, calls, "no later profile hook may run after cancellation")
		})
	}
}

type stopEventProcess struct {
	stubProcess
	events     chan<- event.Event
	generation *event.ProfileGeneration
}

// Stop emits one last event before the old process exits.
func (p *stopEventProcess) Stop() error {
	p.events <- p.generation.Stamp(event.Event{Source: event.PTP4l, Data: &event.OffsetData{Offset: 5}})
	return p.stubProcess.Stop()
}

// TestRetirementDrainsOldEvents checks that the next loop receives only its own events.
func TestRetirementDrainsOldEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		oldCtx, retire := context.WithCancel(ctx)
		defer retire()
		old := &event.ProfileGeneration{GenerationID: 1, Context: oldCtx}
		in, out := make(chan event.Event, 3), make(chan event.Event)
		producer := &stopEventProcess{stubProcess: stubProcess{name: "old"}, events: in, generation: old}
		pm := &ProcessManager{process: []process.Process{producer}, eventsIn: in, eventsOut: out,
			clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
		pm.installProfileGeneration(old)
		pm.startEvents(oldCtx)
		in <- old.Stamp(event.Event{Source: event.PTP4l, Data: &event.OffsetData{Offset: 1}})
		synctest.Wait()
		in <- old.Stamp(event.Event{Source: event.PTP4l, Data: &event.OffsetData{Offset: 2}})
		in <- old.Stamp(event.Event{Source: event.PTP4l, Data: &event.OffsetData{Offset: 3}})
		dn := &Daemon{profileGeneration: old, cancelProfileGeneration: retire, processManager: pm, readyTracker: &ReadyTracker{}}
		dn.applyMu.Lock()
		require.NoError(t, dn.retireProfile())
		dn.applyMu.Unlock()
		require.Empty(t, in)
		current := &event.ProfileGeneration{GenerationID: 2, Context: ctx}
		pm.installProfileGeneration(current)
		pm.startEvents(ctx)
		in <- current.Stamp(event.Event{Source: event.PTP4l, Data: &event.OffsetData{Offset: 4}})
		received := <-out
		require.Equal(t, current.ID(), received.ProfileGenerationID)
		require.Equal(t, int64(4), received.Data.(*event.OffsetData).Offset)
	})
}

// TestRetirementWaitsForEventLoop keeps the old graph until its loop exits.
func TestRetirementWaitsForEventLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		loopDone, release := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		go func() { <-release; close(loopDone) }()
		old := &event.ProfileGeneration{GenerationID: 1, Context: ctx}
		p := &stubProcess{name: "old"}
		pm := &ProcessManager{process: []process.Process{p}, eventsDone: loopDone,
			clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
		dn := &Daemon{profileGeneration: old, cancelProfileGeneration: cancel, processManager: pm, readyTracker: &ReadyTracker{}}
		dn.applyMu.Lock()
		defer dn.applyMu.Unlock()
		require.ErrorContains(t, dn.retireProfile(), "timed out retiring")
		require.Zero(t, p.Stops())
		finish()
		require.NoError(t, dn.retireProfile())
		require.Equal(t, 1, p.Stops())
	})
}

func TestFailedHardwareUpdateBlocksPTPApply(t *testing.T) {
	hardwareconfig.SetupMockDpllPinsForTestsWithError(assert.AnError)
	t.Cleanup(hardwareconfig.TeardownMockDpllPinsForTests)
	cm := clockmgr.Init("test", make(chan event.Event), nil, nil, nil, nil)
	dn := &Daemon{ctx: context.Background(), processManager: &ProcessManager{clockMgr: cm}, readyTracker: &ReadyTracker{},
		ptpUpdate: &LinuxPTPConfUpdate{}, interfaceResolver: network.NewInterfaceResolverWithInterfaces(nil),
		hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
	require.ErrorContains(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{{}}), "failed to get DPLL pins")
	require.ErrorContains(t, dn.applyNodePTPProfiles(), "HardwareConfig update")
	require.Equal(t, uint64(1), dn.nextGenerationID)
	require.NoError(t, dn.UpdateHardwareConfig(nil))
	require.False(t, dn.hwUpdateFailed)
}

func TestHardwareConfigResolvesDesiredProfileBeforeFirstApply(t *testing.T) {
	hardwareconfig.SetupMockDpllPinsForTestsWithData(nil)
	t.Cleanup(hardwareconfig.TeardownMockDpllPinsForTests)
	cm := clockmgr.Init("test", make(chan event.Event), nil, nil, nil, nil)
	resolver := network.NewInterfaceResolverWithInterfaces([]string{"lonp0"})
	stale, _ := resolver.Resolve("lo")
	require.Equal(t, "lonp0", stale)
	dn := &Daemon{ctx: context.Background(), processManager: &ProcessManager{clockMgr: cm}, readyTracker: &ReadyTracker{},
		ptpUpdate:         &LinuxPTPConfUpdate{NodeProfiles: []ptpv1.PtpProfile{{Name: utils.ToPtr("ptpconfig_test"), Interface: utils.ToPtr("lo")}}},
		interfaceResolver: resolver, hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
	hw := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{RelatedPtpProfileName: "test", Profile: ptpv2alpha1.HardwareProfile{
		ClockType: utils.ToPtr(hardwareconfig.ClockTypeTGM), ClockChain: &ptpv2alpha1.ClockChain{},
	}}}
	require.NoError(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw}))
	t.Run("refreshes stale interface cache", func(t *testing.T) {
		if _, err := os.Stat("/sys/class/net/lo"); err != nil {
			t.Skipf("requires Linux sysfs with a loopback interface: %v", err)
		}
		iface, _ := resolver.Resolve("lo")
		require.Equal(t, "lo", iface, "the manager's resolver is unset, so only the daemon can refresh this cache")
	})
}

type observedProcessStateCondition struct {
	process.OnProcessState
	observed chan event.PTPState
}

func (c observedProcessStateCondition) MetByCurrentState(p process.Process, sourceUp process.SourceStateQuery, stats process.EventStats) bool {
	state := stats.States[c.ConfigName][event.EventSource(c.Source)]
	select {
	case c.observed <- state:
	default:
	}
	return c.OnProcessState.MetByCurrentState(p, sourceUp, stats)
}

func waitForObservedState(t *testing.T, states <-chan event.PTPState, expected event.PTPState) {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case state := <-states:
			if state == expected {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for evaluated state %s", expected)
		}
	}
}

func TestStatsUpdatesWaitForClockConsumer(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	ct.cm.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 50, OutOfSyncThreshold: 100, Samples: 1})
	waiter := ct.AddProcess(&stubProcess{
		name: "waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
		},
	})
	ct.StartPM() // Deliberately leave the clock consumer stopped.
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, 10)
	require.Eventually(t, func() bool { return len(ct.pm.eventsOut) == 1 }, time.Second, time.Millisecond,
		"raw data must go through the clock-manager channel")
	assert.Zero(t, waiter.Starts(), "forwarding a sample is not the same as evaluating it")

	ct.StartCM()
	require.Eventually(t, func() bool { return waiter.Starts() == 1 }, time.Second, time.Millisecond,
		"the pushed snapshot must start the waiter without another input event or a periodic tick")
}

func TestStatsUpdatesReconcileAlreadyReadyClock(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	ct.cm.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 50, OutOfSyncThreshold: 100, Samples: 1})
	ct.cm.ProcessEvent(event.Event{Source: event.PHC2SYS, CfgName: ptp4lConfig, IFace: clockRealTime, Data: &event.OffsetData{State: event.PTP_LOCKED, Offset: 10}})
	waiter := ct.AddProcess(&stubProcess{
		name: "late-waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
		},
	})
	ct.StartPM()
	require.Eventually(t, func() bool { return waiter.Starts() == 1 }, time.Second, time.Millisecond,
		"the retained snapshot must recover already-satisfied prerequisites without a query")
}

func TestSourceQualificationStartupAndRestart(t *testing.T) {
	ct := NewCondiitonsTester(t, event.TBC, ptp4lConfig)
	ct.cm.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 50, OutOfSyncThreshold: 100, Samples: 1})
	generation, err := ct.cm.ConfigureSourceQualification(ptp4lConfig, []string{"tr0"}, utils.QualificationConfig{
		QualifiedThreshold: 100, DisqualifiedThreshold: 200, QualifiedSamples: 1, DisqualifiedSamples: 1}, nil)
	require.NoError(t, err)
	setQualified := func(qualified bool) {
		if qualified {
			ct.cm.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, IFace: "tr0", Data: &event.PTPSourceObservation{
				Generation: generation, PortRole: utils.ToPtr(parserconstants.PortRoleSlave)}})
		}
		ct.cm.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, IFace: "tr0", Data: &event.PTPSourceObservation{
			Generation: generation, ServoState: "s2", Offset: 10, SourceLost: !qualified}})
	}
	setQualified(true)
	setQualified(false) // no historical TRUE may release the pending process
	waiter := ct.AddProcess(&stubProcess{
		name: event.Ts2PhcProcessName, cfgName: "ts2phc.0.config", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: &process.All{Conditions: []process.Condition{
				process.OnSourceQualified{ConfigName: ptp4lConfig},
				process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
			}},
		},
	})
	ct.cm.ProcessEvent(event.Event{Source: event.PHC2SYS, CfgName: ptp4lConfig, IFace: clockRealTime, Data: &event.OffsetData{State: event.PTP_LOCKED, Offset: 10}})
	ct.pm.reconcileForTest(context.Background())
	require.Zero(t, waiter.Starts())
	setQualified(true)
	ct.pm.reconcileForTest(context.Background())
	require.Equal(t, 1, waiter.Starts())
	setQualified(false)
	ct.pm.reconcileForTest(context.Background())
	require.Zero(t, waiter.Stops(), "qualification is not a downstream kill policy")
	// A dead process waits for its source before restarting.
	waiter.mu.Lock()
	waiter.state = process.Dead
	waiter.mu.Unlock()
	ct.pm.reconcileForTest(ct.ctx)
	require.Equal(t, 1, waiter.Starts(), "an exit in the same tick waits before restarting")
	ct.pm.withActiveGeneration(ct.ctx, func() {
		ct.pm.reconcileWaiting(ct.ctx, true)
	})
	ct.pm.startWG.Wait()
	require.Equal(t, 1, waiter.Starts())
	setQualified(true)
	ct.pm.withActiveGeneration(ct.ctx, func() {
		ct.pm.reconcileWaiting(ct.ctx, true)
	})
	ct.pm.startWG.Wait()
	require.Equal(t, 2, waiter.Starts())
}

func TestStatsUpdatesDoNotLatchDegradedReadiness(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	ct.cm.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 50, OutOfSyncThreshold: 100, Samples: 1})
	observedStates := make(chan event.PTPState, 10)
	waiter := ct.AddProcess(&stubProcess{
		name: "mixed-waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: &process.All{Conditions: []process.Condition{
				observedProcessStateCondition{
					OnProcessState: process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
					observed:       observedStates,
				},
				process.OnPluginEvent{EventName: "ready"},
			}},
		},
	})
	ct.Start()
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, 10)
	waitForObservedState(t, observedStates, event.PTP_LOCKED)
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_FREERUN, 200)
	waitForObservedState(t, observedStates, event.PTP_FREERUN)
	ct.SendPluginEvent("plugin", "ready")
	assert.Zero(t, waiter.Starts(), "a previously ready clock cannot satisfy the conjunction after degradation")
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, 10)
	waitForObservedState(t, observedStates, event.PTP_LOCKED)
	require.Eventually(t, func() bool { return waiter.Starts() == 1 }, time.Second, time.Millisecond)
}

func TestStatsUpdatesCanStopOnEvaluatedClockState(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	ct.cm.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 50, OutOfSyncThreshold: 100, Samples: 1})
	running := ct.AddProcess(&stubProcess{
		name: "running", state: process.Running,
		conds: map[process.Action]process.Condition{
			process.ActionStop: process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_FREERUN},
		},
	})
	ct.Start()
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, 10)
	assert.Zero(t, running.Stops())
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_FREERUN, 200)
	require.Eventually(t, func() bool { return running.Stops() == 1 }, time.Second, time.Millisecond)
}

func TestStatsUpdatesDoNotReplayPluginActions(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	p := ct.AddProcess(&stubProcess{
		name: "plugin-waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: "ready"},
			process.ActionStop:  process.OnPluginEvent{EventName: "ready"},
		},
	})
	ct.Start()
	ct.SendPluginEvent("plugin", "ready")
	require.Eventually(t, func() bool { return p.Starts() == 1 }, time.Second, time.Millisecond)
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, 10)
	assert.Zero(t, p.Stops(), "a pushed snapshot cannot replay the earlier plugin event as a stop action")
	ct.SendPluginEvent("plugin", "ready")
	require.Eventually(t, func() bool { return p.Stops() == 1 }, time.Second, time.Millisecond)
}

func TestStatsUpdatesUsePushedStatesAndWindowsWithoutClockManager(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates := make(chan process.EventStats, 1)
	waiter := &stubProcess{
		name: "snapshot-waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: &process.All{Conditions: []process.Condition{
				process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
				process.OnStateAndOffsetForCount{ClockID: ptp4lConfig, ConfigName: ptp4lConfig, Source: event.PTP4l, State: event.PTP_LOCKED, MaxOffset: 100, Count: 1},
			}},
		},
	}
	pm := &ProcessManager{process: []process.Process{waiter}, eventsIn: make(chan event.Event), statsIn: updates}
	pm.startEvents(ctx)
	w := utils.NewWindow(3)
	w.Insert(10)
	w.Insert(20)
	updates <- process.EventStats{
		States:  map[string]map[event.EventSource]event.PTPState{ptp4lConfig: {event.PTP4l: event.PTP_LOCKED, event.PHC2SYS: event.PTP_LOCKED}},
		Windows: map[string]map[event.EventSource]utils.ROWindow{ptp4lConfig: {event.PTP4l: w.Snapshot()}},
	}
	require.Eventually(t, func() bool { return waiter.Starts() == 1 }, time.Second, time.Millisecond,
		"the process manager must use the delivered snapshot, without a ClockManager or a stats query")
}

// TestWaitingStartUsesLatestReadiness prevents a stale snapshot from starting a process.
func TestWaitingStartUsesLatestReadiness(t *testing.T) {
	updates := make(chan process.EventStats, 1)
	waiter := &stubProcess{name: "waiter", conds: map[process.Action]process.Condition{
		process.ActionStart: process.OnSourceQualified{ConfigName: ptp4lConfig},
	}}
	pm := &ProcessManager{process: []process.Process{waiter}, statsIn: updates,
		latestStats: process.EventStats{SourceQualified: map[string]bool{ptp4lConfig: true}}}
	updates <- process.EventStats{SourceQualified: map[string]bool{ptp4lConfig: false}}
	pm.reconcileForTest(context.Background())
	require.Zero(t, waiter.Starts())
	updates <- process.EventStats{SourceQualified: map[string]bool{ptp4lConfig: true}}
	pm.reconcileForTest(context.Background())
	require.Equal(t, 1, waiter.Starts())
}

func TestStatsUpdatesUseNewestQueuedStateForPluginReconciliation(t *testing.T) {
	ready := process.EventStats{States: map[string]map[event.EventSource]event.PTPState{ptp4lConfig: {event.PHC2SYS: event.PTP_LOCKED}}}
	degraded := process.EventStats{States: map[string]map[event.EventSource]event.PTPState{ptp4lConfig: {event.PHC2SYS: event.PTP_FREERUN}}}
	updates := make(chan process.EventStats, 1)
	waiter := &stubProcess{
		name: "mixed-snapshot-waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: &process.All{Conditions: []process.Condition{
				process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
				process.OnPluginEvent{EventName: "ready"},
			}},
		},
	}
	pm := &ProcessManager{process: []process.Process{waiter}, statsIn: updates, latestStats: ready}
	updates <- degraded
	pm.withActiveGeneration(t.Context(), func() {
		pm.evalActions(t.Context(), event.PluginEvent("plugin", "ready"))
	})
	pm.reconcileForTest(context.Background())
	assert.Zero(t, waiter.Starts(), "a newer pushed degradation must override the previously cached LOCKED state")
	updates <- ready
	pm.reconcileForTest(context.Background())
	assert.Equal(t, 1, waiter.Starts())
}

func TestStatsUpdatesClearCachedReadiness(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(map[bool]string{false: "cleared snapshot", true: "closed input"}[closed], func(t *testing.T) {
			updates := make(chan process.EventStats, 1)
			waiter := &stubProcess{
				name: "invalidated-waiter", state: process.Created,
				conds: map[process.Action]process.Condition{
					process.ActionStart: process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
				},
			}
			pm := &ProcessManager{
				process: []process.Process{waiter}, statsIn: updates,
				latestStats: process.EventStats{States: map[string]map[event.EventSource]event.PTPState{ptp4lConfig: {event.PHC2SYS: event.PTP_LOCKED}}},
			}
			if closed {
				close(updates)
			} else {
				updates <- process.EventStats{}
			}
			pm.reconcileForTest(context.Background())
			assert.Zero(t, waiter.Starts(), "invalidated clock data must not survive in the cached snapshot")
			assert.Empty(t, pm.latestStats.States)
			if closed {
				assert.Nil(t, pm.statsIn)
			}
		})
	}
}
