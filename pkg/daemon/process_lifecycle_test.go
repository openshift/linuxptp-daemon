package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/plugin"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type blockingStartCmd struct {
	*MockCmd
	startCalled  chan struct{}
	startRelease chan struct{}
	started      atomic.Bool
	calledEarly  atomic.Bool
}

func newBlockingStartCmd() *blockingStartCmd {
	return &blockingStartCmd{
		MockCmd:      NewMockCmd(),
		startCalled:  make(chan struct{}),
		startRelease: make(chan struct{}),
	}
}

func (c *blockingStartCmd) Start() error {
	close(c.startCalled)
	<-c.startRelease
	c.started.Store(true)
	return nil
}

func (c *blockingStartCmd) Pid() int {
	if !c.started.Load() {
		c.calledEarly.Store(true)
	}
	return c.MockCmd.Pid()
}

func (c *blockingStartCmd) Signal(sig os.Signal) error {
	if !c.started.Load() {
		c.calledEarly.Store(true)
	}
	return c.MockCmd.Signal(sig)
}

func (c *blockingStartCmd) Clone() ProcessCmd { return c }

type stopSignalCmd struct {
	*MockCmd
	ignoreTerm bool
	signals    chan os.Signal
}

func (c *stopSignalCmd) Clone() ProcessCmd { return c }

func (c *stopSignalCmd) Signal(sig os.Signal) error {
	select {
	case <-c.waitCh:
		return os.ErrProcessDone
	default:
	}
	c.signals <- sig
	if c.ignoreTerm && sig == syscall.SIGTERM {
		return nil
	}
	return c.MockCmd.Signal(sig)
}

func TestPtpProcessStopEscalation(t *testing.T) {
	for name, ignoreTerm := range map[string]bool{"graceful": false, "stubborn": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cmd := &stopSignalCmd{MockCmd: NewMockCmd(), ignoreTerm: ignoreTerm, signals: make(chan os.Signal, 2)}
				defer cmd.MockCmd.Signal(syscall.SIGKILL)
				events := make(chan event.Event, 2)
				p := newTestPtpProcess(cmd, events)
				require.NoError(t, p.Start(context.Background()))
				waitProcessStatus(t, events, PtpProcessUp)

				start := time.Now()
				stopped := make(chan struct{})
				go func() { stopAndWait(p); close(stopped) }()
				require.Equal(t, syscall.SIGTERM, <-cmd.signals)
				if ignoreTerm {
					select {
					case sig := <-cmd.signals:
						require.Equal(t, syscall.SIGKILL, sig)
					case <-time.After(3 * time.Second):
						t.Fatal("child still running after stop grace period")
					}
				}
				<-stopped
				require.Equal(t, process.Stopped, p.State())
				if ignoreTerm {
					require.Equal(t, 2*time.Second, time.Since(start))
				} else {
					require.Zero(t, time.Since(start), "graceful exit should not wait for the timer")
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				require.Empty(t, cmd.signals)
			})
		})
	}
}

const (
	ptp4lConfig = "ptp4l.0.config"
)

func waitProcessState(t *testing.T, p process.Process, want process.State) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if p.State() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for state %v, got %v", want, p.State())
}

func waitProcessStatus(t *testing.T, ch <-chan event.Event, want int64) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ps, ok := ev.Data.(*event.ProcessStatusData); ok && ps.Status == want {
				return
			}
		case <-deadline:
			t.Fatalf("timeout waiting for PROCESS_STATUS %d", want)
		}
	}
}

func newTestPtpProcess(cmd ProcessCmd, ch chan event.Event) *ptpProcess {
	return &ptpProcess{
		ExecProcess: ExecProcess{
			name:       event.Ptp4lProcessName,
			configName: ptp4lConfig,
			eventCh:    ch,
		},
		cmd: cmd,
		dn:  &Daemon{},
	}
}

func TestPtpProcessStartGates(t *testing.T) {
	p := newTestPtpProcess(NewMockCmd(), nil)
	p.state = process.Starting
	require.NoError(t, p.Start(context.Background()))
	assert.Equal(t, process.Starting, p.State())

	p.state = process.Running
	require.NoError(t, p.Start(context.Background()))
	assert.Equal(t, process.Running, p.State())

	p.state = process.Stopping
	err := p.Start(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is stopping")
}

func TestPtpProcessRetirementJoinsBlockedFooter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		events := make(chan event.Event, 1)
		p := newTestPtpProcess(NewMockCmd(), events)
		p.profileGeneration = &event.ProfileGeneration{GenerationID: 5, Context: ctx}
		require.NoError(t, p.Start(ctx))
		require.Equal(t, p.profileGeneration.ID(), (<-events).ProfileGenerationID)
		events <- event.Event{} // full when the footer tries to send its down event
		require.NoError(t, p.Stop())
		synctest.Wait()
		select {
		case <-p.runDone:
			t.Fatal("completion did not include the blocked footer")
		default:
		}
		cancel()
		<-p.runDone
	})
}

// TestStopAndWaitJoinsChronyd covers a stop already in progress on the embedded ptpProcess.
func TestStopAndWaitJoinsChronyd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exited := make(chan struct{})
		p := &chronydProcess{ptpProcess: &ptpProcess{ExecProcess: ExecProcess{
			name: event.ChronydProcessName, state: process.Stopping, runDone: exited,
		}}}
		done := make(chan struct{})
		go func() { stopAndWait(p); close(done) }()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("chronyd's run has not finished")
		default:
		}
		close(exited)
		<-done
	})
}

// TestParallelPtpStopsSerializePinReset protects shared hardware hooks during retirement.
func TestParallelPtpStopsSerializePinReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		generation := &event.ProfileGeneration{GenerationID: 1, Context: ctx}
		calls, release := make(chan bool, 2), make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		plugins := &plugin.PluginManager{Plugins: map[string]*plugin.Plugin{
			"pins": {AfterRunPTPCommand: func(_ *interface{}, _ *ptpv1.PtpProfile, _ string) error {
				acquired := tbcPinResetMu.TryLock()
				if acquired {
					tbcPinResetMu.Unlock()
				}
				calls <- !acquired
				<-release
				return nil
			}},
		}}
		events := make(chan event.Event, 4)
		makeProcess := func(cfg string) (*ptpProcess, *stopSignalCmd) {
			cmd := &stopSignalCmd{MockCmd: NewMockCmd(), signals: make(chan os.Signal, 2)}
			p := newTestPtpProcess(cmd, events)
			p.configName, p.profileGeneration, p.pm = cfg, generation, plugins
			p.nodeProfile = &ptpv1.PtpProfile{PtpSettings: map[string]string{"clockType": TBC}}
			require.NoError(t, p.Start(ctx))
			return p, cmd
		}
		first, cmd1 := makeProcess("ptp4l.0.config")
		second, cmd2 := makeProcess("ptp4l.1.config")
		waitProcessStatus(t, events, PtpProcessUp)
		waitProcessStatus(t, events, PtpProcessUp)
		cancel()
		pm := &ProcessManager{process: []process.Process{first, second}}
		done := make(chan struct{})
		go func() { pm.stopAllProcesses(); close(done) }()
		require.Equal(t, syscall.SIGTERM, <-cmd1.signals)
		require.Equal(t, syscall.SIGTERM, <-cmd2.signals, "both children must receive stop before either reset finishes")
		require.True(t, <-calls, "the shared pin reset must hold the lock")
		finish()
		<-done
		require.True(t, <-calls, "the second reset must also hold the lock")
	})
}

func TestPtpProcessStartStopRestart(t *testing.T) {
	ch := make(chan event.Event, 8)
	p := newTestPtpProcess(NewMockCmd(), ch)

	require.NoError(t, p.Start(context.Background()))
	waitProcessState(t, p, process.Running)
	waitProcessStatus(t, ch, PtpProcessUp)
	require.NoError(t, p.Start(context.Background()))
	assert.Equal(t, process.Running, p.State())

	firstStopCh := p.stopCh
	firstCmd := p.cmd
	require.NoError(t, p.Stop())
	waitProcessState(t, p, process.Stopped)
	waitProcessStatus(t, ch, PtpProcessDown)

	require.NoError(t, p.Stop())
	assert.Equal(t, process.Stopped, p.State())

	require.NoError(t, p.Start(context.Background()))
	waitProcessState(t, p, process.Running)
	waitProcessStatus(t, ch, PtpProcessUp)
	assert.NotEqual(t, firstStopCh, p.stopCh)
	assert.NotEqual(t, firstCmd, p.cmd)
	select {
	case <-p.stopCh:
		t.Fatal("stopCh should be open after Start")
	default:
	}

	require.NoError(t, p.Stop())
	waitProcessState(t, p, process.Stopped)
}

func TestPtpProcessStopWaitsForStart(t *testing.T) {
	cmd := newBlockingStartCmd()
	p := newTestPtpProcess(cmd, make(chan event.Event, 4))

	require.NoError(t, p.Start(context.Background()))
	<-cmd.startCalled

	stopDone := make(chan error, 1)
	go func() { stopDone <- p.Stop() }()
	select {
	case err := <-stopDone:
		require.NoError(t, err)
		t.Fatal("Stop returned before Start completed")
	case <-time.After(100 * time.Millisecond):
	}
	require.False(t, cmd.calledEarly.Load())

	close(cmd.startRelease)
	require.NoError(t, <-stopDone)
	waitProcessState(t, p, process.Stopped)
	require.False(t, cmd.calledEarly.Load())
}

func TestPtpProcessStopBeforeCmdStart(t *testing.T) {
	cmd := newBlockingStartCmd()
	p := newTestPtpProcess(cmd, nil)
	p.state = process.Starting
	p.stopCh = make(chan struct{})

	require.NoError(t, p.Stop())
	require.Equal(t, process.Stopping, p.State())
	require.False(t, cmd.calledEarly.Load())
	select {
	case <-p.stopCh:
	default:
		t.Fatal("stopCh should be closed")
	}
}

func TestPtpProcessCrashDead(t *testing.T) {
	ch := make(chan event.Event, 8)
	p := newTestPtpProcess(NewDeadMockCmd(), ch)

	require.NoError(t, p.Start(context.Background()))
	waitProcessState(t, p, process.Dead)
	waitProcessStatus(t, ch, PtpProcessDown)
}

func TestPtpProcessNilCmdDead(t *testing.T) {
	ch := make(chan event.Event, 8)
	p := newTestPtpProcess(nil, ch)

	require.NoError(t, p.Start(context.Background()))
	waitProcessState(t, p, process.Dead)
	waitProcessStatus(t, ch, PtpProcessDown)
}

type startErrorCmd struct{ *MockCmd }

func (c *startErrorCmd) Start() error      { return errors.New("exec failed") }
func (c *startErrorCmd) Clone() ProcessCmd { return c }

func TestPtpProcessCountsOnlySuccessfulCrashRecovery(t *testing.T) {
	ch := make(chan event.Event, 8)
	p := newTestPtpProcess(nil, ch)
	p.configName = "ptp4l.restart-test.config"
	counter := processRestartCounter(p.Name(), p.ConfigName())
	t.Cleanup(func() {
		stopAndWait(p)
		ProcessRestartCount.DeleteLabelValues(p.Name(), NodeName, p.ConfigName())
	})
	start := func(cmd ProcessCmd, status int64) {
		t.Helper()
		p.Wait()
		p.cmd = cmd
		require.NoError(t, p.Start(t.Context()))
		waitProcessStatus(t, ch, status)
	}
	failed := &startErrorCmd{NewMockCmd()}

	start(failed, PtpProcessDown)
	start(NewMockCmd(), PtpProcessUp)
	assert.Zero(t, testutil.ToFloat64(counter), "first successful launch is not a restart")

	require.NoError(t, p.Stop())
	waitProcessStatus(t, ch, PtpProcessDown)
	start(failed, PtpProcessDown)
	start(NewMockCmd(), PtpProcessUp)
	assert.Zero(t, testutil.ToFloat64(counter), "planned stop/start is not a crash recovery")

	require.NoError(t, p.cmd.Signal(syscall.SIGTERM))
	waitProcessStatus(t, ch, PtpProcessDown)
	start(failed, PtpProcessDown)
	assert.Zero(t, testutil.ToFloat64(counter), "failed recovery does not count")
	start(NewMockCmd(), PtpProcessUp)
	assert.Equal(t, float64(1), testutil.ToFloat64(counter))
}

func TestPtpProcessRetiredRecoveryDoesNotCount(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan event.Event, 4)
	p := newTestPtpProcess(NewMockCmd(), events)
	p.configName = "ptp4l.retired-recovery.config"
	p.profileGeneration = &event.ProfileGeneration{GenerationID: 1, Context: ctx}
	counter := processRestartCounter(p.Name(), p.ConfigName())
	t.Cleanup(func() { ProcessRestartCount.DeleteLabelValues(p.Name(), NodeName, p.ConfigName()) })

	require.NoError(t, p.Start(ctx))
	waitProcessStatus(t, events, PtpProcessUp)
	require.NoError(t, p.cmd.Signal(syscall.SIGTERM))
	waitProcessStatus(t, events, PtpProcessDown)
	p.Wait()

	cmd := newBlockingStartCmd()
	p.cmd = cmd
	require.NoError(t, p.Start(ctx))
	<-cmd.startCalled
	cancel()
	close(cmd.startRelease)
	stopAndWait(p)
	assert.Zero(t, testutil.ToFloat64(counter))
}

// TestPtpProcessStopDeadPreservesStop ensures cleanup cannot undo an explicit stop.
func TestPtpProcessStopDeadPreservesStop(t *testing.T) {
	p := newTestPtpProcess(NewMockCmd(), nil)
	p.state = process.Dead
	require.NoError(t, p.Stop())
	p.runCleanup()
	require.Equal(t, process.Stopped, p.State())
}

func TestMarkDeadPreservesActiveProcesses(t *testing.T) {
	for _, state := range []process.State{process.Created, process.Starting, process.Stopped, process.Dead, process.Running, process.Stopping} {
		t.Run(state.String(), func(t *testing.T) {
			procs := []process.Process{
				&ptpProcess{ExecProcess: ExecProcess{state: state}},
				&GPSD{state: state},
				&GpsPipe{state: state},
				&PMCProcess{processState: state},
			}
			want := process.Dead
			if state == process.Running || state == process.Stopping {
				want = state
			}
			for _, p := range procs {
				p.MarkDead()
				require.Equal(t, want, p.State())
			}
		})
	}
}

func TestPtpProcessStopCreatedNoop(t *testing.T) {
	p := newTestPtpProcess(NewMockCmd(), nil)
	require.NoError(t, p.Stop())
	assert.Equal(t, process.Created, p.State())
}

func TestGpsdStartStopRestart(t *testing.T) {
	ch := make(chan event.Event, 8)
	const cfgName = "ts2phc.gpsd-test.config"
	g := NewTestGpsdProcess("", "", "["+cfgName+"]", ch, NewMockCmd())
	g.processConfig.ConfigName = cfgName
	counter := processRestartCounter(g.Name(), g.ConfigName())
	t.Cleanup(func() {
		stopAndWait(g)
		ProcessRestartCount.DeleteLabelValues(g.Name(), NodeName, g.ConfigName())
	})
	g.setState(process.Dead)

	require.NoError(t, g.Start(context.Background()))
	waitProcessState(t, g, process.Running)
	waitProcessStatus(t, ch, PtpProcessUp)
	assert.Zero(t, testutil.ToFloat64(counter))
	require.NoError(t, g.cmd.Signal(syscall.SIGTERM))
	waitProcessStatus(t, ch, PtpProcessDown)
	require.NoError(t, g.Start(context.Background()))
	waitProcessStatus(t, ch, PtpProcessUp)
	assert.Equal(t, float64(1), testutil.ToFloat64(counter))

	firstStopCh := g.stopCh
	require.NoError(t, g.Stop())
	waitProcessState(t, g, process.Stopped)
	waitProcessStatus(t, ch, PtpProcessDown)

	require.NoError(t, g.Start(context.Background()))
	waitProcessState(t, g, process.Running)
	waitProcessStatus(t, ch, PtpProcessUp)
	assert.Equal(t, float64(1), testutil.ToFloat64(counter), "planned stop/start is not a crash recovery")
	assert.NotEqual(t, firstStopCh, g.stopCh)
	select {
	case <-g.stopCh:
		t.Fatal("stopCh should be open after Start")
	default:
	}
	require.NoError(t, g.Stop())
	waitProcessState(t, g, process.Stopped)
}

func TestGpspipeCountsCrashRecovery(t *testing.T) {
	const cfgName = "ts2phc.gpspipe-test.config"
	ch := make(chan event.Event, 8)
	gp := NewTestGpsPipeProcess("["+cfgName+"]", ch, NewMockCmd(), filepath.Join(t.TempDir(), "gpspipe"), cfgName)
	counter := processRestartCounter(gp.Name(), gp.ConfigName())
	t.Cleanup(func() {
		stopAndWait(gp)
		ProcessRestartCount.DeleteLabelValues(gp.Name(), NodeName, gp.ConfigName())
	})

	require.NoError(t, gp.Start(t.Context()))
	waitProcessStatus(t, ch, PtpProcessUp)
	assert.Zero(t, testutil.ToFloat64(counter))
	require.NoError(t, gp.cmd.Signal(syscall.SIGTERM))
	waitProcessStatus(t, ch, PtpProcessDown)
	require.NoError(t, gp.Start(t.Context()))
	waitProcessStatus(t, ch, PtpProcessUp)
	assert.Equal(t, float64(1), testutil.ToFloat64(counter))

	require.NoError(t, gp.cmd.Signal(syscall.SIGTERM))
	waitProcessStatus(t, ch, PtpProcessDown)
	require.NoError(t, gp.Stop())
	require.NoError(t, gp.Start(t.Context()))
	waitProcessStatus(t, ch, PtpProcessUp)
	assert.Equal(t, float64(1), testutil.ToFloat64(counter), "stop after a crash makes the next start intentional")
}

func TestGpsdStopBlocksRestartUntilMonitorExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, releaseMonitor := context.WithCancel(context.Background())
		defer releaseMonitor()
		events := make(chan event.Event, 2)
		g := NewTestGpsdProcess("", "", "", events, NewMockCmd())
		g.setState(process.Dead)         // Restart the child while reusing the existing monitor.
		g.wg.Go(func() { <-ctx.Done() }) // Hold the monitor in cleanup.
		require.NoError(t, g.Start(context.Background()))
		waitProcessStatus(t, events, PtpProcessUp)

		stopped := make(chan error, 1)
		go func() { stopped <- g.Stop() }()
		waitProcessStatus(t, events, PtpProcessDown)
		synctest.Wait()
		require.Equal(t, process.Stopping, g.State())
		require.ErrorContains(t, g.Start(context.Background()), "is stopping")

		releaseMonitor()
		require.NoError(t, <-stopped)
		require.Equal(t, process.Stopped, g.State())
	})
}

func TestGpsdStartGates(t *testing.T) {
	g := NewTestGpsdProcess("", "", "", nil, nil)
	g.setState(process.Starting)
	require.NoError(t, g.Start(context.Background()))
	assert.Equal(t, process.Starting, g.State())

	g.setState(process.Running)
	require.NoError(t, g.Start(context.Background()))
	assert.Equal(t, process.Running, g.State())

	g.setState(process.Stopping)
	err := g.Start(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is stopping")
}

func TestGpsdCrashDead(t *testing.T) {
	ch := make(chan event.Event, 8)
	g := NewTestGpsdProcess("", "", "", ch, NewDeadMockCmd())
	g.setState(process.Dead)
	require.NoError(t, g.Start(context.Background()))
	waitProcessState(t, g, process.Dead)
	waitProcessStatus(t, ch, PtpProcessDown)
}

func TestGpspipeNilCmdNoPanic(t *testing.T) {
	ch := make(chan event.Event, 8)
	gp := NewTestGpsPipeProcess("", ch, nil, "", "")
	require.NotPanics(t, func() {
		require.NoError(t, gp.Start(context.Background()))
	})
	waitProcessState(t, gp, process.Dead)
	waitProcessStatus(t, ch, PtpProcessDown)
}

func TestGpspipeStartGates(t *testing.T) {
	gp := NewTestGpsPipeProcess("", nil, nil, "", "")
	gp.setState(process.Starting)
	require.NoError(t, gp.Start(context.Background()))
	assert.Equal(t, process.Starting, gp.State())

	gp.setState(process.Running)
	require.NoError(t, gp.Start(context.Background()))
	assert.Equal(t, process.Running, gp.State())

	gp.setState(process.Stopping)
	err := gp.Start(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is stopping")
}

func TestPMCStartGates(t *testing.T) {
	p := &PMCProcess{}
	p.processState = process.Starting
	require.NoError(t, p.Start(context.Background()))
	assert.Equal(t, process.Starting, p.State())

	p.processState = process.Running
	require.NoError(t, p.Start(context.Background()))
	assert.Equal(t, process.Running, p.State())

	p.processState = process.Stopping
	err := p.Start(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is stopping")
}

func TestPMCStopCreatedIsStopped(t *testing.T) {
	p := &PMCProcess{}
	require.NoError(t, p.Stop())
	assert.True(t, p.Stopped())
	assert.Equal(t, process.Created, p.State())
}

func TestPMCProcess_Profile(t *testing.T) {
	prof := &ptpv1.PtpProfile{}
	p := NewPMCProcess(0, nil, event.OC, prof, -1)
	assert.Equal(t, prof, p.Profile())
}
