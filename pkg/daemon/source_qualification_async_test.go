package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clock"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clockmgr"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/plugin"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	"github.com/stretchr/testify/require"
)

const sourceTestConfig = "ptp4l.0.config"

// newSourceTestProcess connects a parser and a T-BC clock without real hardware.
func newSourceTestProcess(t *testing.T) (*ptpProcess, *clockmgr.ClockManager) {
	t.Helper()
	InitializeOffsetMaps()
	t.Cleanup(InitializeOffsetMaps)
	profile := &ptpv1.PtpProfile{Name: utils.ToPtr("source-test"), PtpSettings: map[string]string{
		"clockType": TBC, "leadingInterface": "eno5", "clockId[eno5]": "123456789", "inSyncConditionThreshold": "100",
	}, PtpClockThreshold: &ptpv1.PtpClockThreshold{PtpSourceQualifiedSamples: utils.ToPtr(int64(1))}}
	events := make(chan event.Event, 100)
	cm := clockmgr.Init("test", events, nil, nil, nil, nil)
	clk, err := clock.NewTBC(sourceTestConfig, cm.GetUtcOffset, &pmc.MockClient{}, "ptp4l.1.config")
	require.NoError(t, err)
	clk.SetConfiguredLeadingInterface("eno5")
	require.NoError(t, cm.AddClock(clk))
	p := &ptpProcess{
		ExecProcess: ExecProcess{name: event.Ptp4lProcessName, configName: sourceTestConfig, messageTag: "[ptp4l.0.config:{level}]", eventCh: events},
		nodeProfile: profile, clockType: event.TBC, logParser: parser.NewPTP4LExtractor(), ptpClockThreshold: getPTPThreshold(profile),
		ifaces:        config.IFaces{{Name: "tr0"}, {Name: "tr1"}},
		tBCAttributes: tBCProcessAttributes{trPortsConfigFile: sourceTestConfig, trIfaceNames: []string{"tr0", "tr1"}, offsetEventWindow: utils.NewWindow(1)},
		dn:            &Daemon{processManager: &ProcessManager{clockMgr: cm}},
		pm:            &plugin.PluginManager{},
	}
	policy, err := resolveSourceQualificationPolicy(profile)
	require.NoError(t, err)
	require.NoError(t, p.configureSourceQualification(policy))
	startQualificationClock(t, cm, p)
	return p, cm
}

func sourceLine(message string) string {
	return fmt.Sprintf("ptp4l[1.123]: [%s:5] %s", sourceTestConfig, message)
}

func TestSourceObservationDoesNotWaitForProfileApply(t *testing.T) {
	// A selected-port role must be evaluated during apply without blocking the scanner.
	p, cm := newSourceTestProcess(t)
	cm.SetApplying(true)
	t.Cleanup(func() { cm.SetApplying(false) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.processOutput(sourceLine("port 1: UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED"))
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scanner waited for profile apply")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := waitForQualificationSnapshot(ctx, p, cm)
	require.NoError(t, err)
	result, _ := cm.SourceQualification(sourceTestConfig)
	require.Equal(t, "tr0", result.IFace, "the selected role must be evaluated during apply")
}

func TestSourceForwardingUsesConfiguredClockID(t *testing.T) {
	// The clock needs the local identity in source observations for announcements.
	p, _ := newSourceTestProcess(t)
	p.eventCh = make(chan event.Event, 1)
	p.forwardSourceData(nil, &parser.PTPEvent{Iface: "tr0", Role: parserconstants.PortRoleSlave})
	require.Len(t, p.eventCh, 1, "missing source observation")
	observation := (<-p.eventCh).Data.(*event.PTPSourceObservation)
	clockID, err := p.getPTPClockID()
	require.NoError(t, err)
	require.Equal(t, clockID, observation.ClockID)
}

func TestScannerReadsWhileSourceInputActionIsBlocked(t *testing.T) {
	// A real pipe verifies that stdout is still drained while hardware is blocked.
	p, _ := newSourceTestProcess(t)
	started := make(chan struct{})
	release := make(chan struct{})
	stop := make(chan struct{})
	var releaseOnce sync.Once
	var startOnce sync.Once
	finish := func() { releaseOnce.Do(func() { close(release) }) }
	p.pm = sourceInputPlugin(func(bool) error {
		startOnce.Do(func() { close(started); <-release })
		return nil
	})
	reader, writer := io.Pipe()
	p.wg.Go(func() { p.scanOutput(reader) })
	written := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		if _, err := fmt.Fprintln(writer, sourceLine("port 1: UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED")); err != nil {
			return
		}
		select {
		case <-started:
		case <-stop:
			return
		}
		if _, err := fmt.Fprintln(writer, sourceLine("unrelated diagnostic")); err == nil {
			close(written)
		}
		_ = writer.Close()
	}()
	t.Cleanup(func() {
		close(stop)
		finish()
		_ = reader.Close()
		_ = writer.Close()
		<-writerDone
		p.wg.Wait()
	})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("input action did not start")
	}
	select {
	case <-written:
	case <-time.After(time.Second):
		t.Fatal("scanner stopped reading while hardware was blocked")
	}
}

func TestSourceLossReachesClockWhileHardwareIsBlocked(t *testing.T) {
	// A blocked enable must not delay a subsequent source-loss decision.
	p, cm := newSourceTestProcess(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	var startOnce sync.Once
	finish := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(finish)
	p.pm = sourceInputPlugin(func(qualified bool) error {
		if qualified {
			startOnce.Do(func() { close(started); <-release })
		}
		return nil
	})
	p.processOutput(sourceLine("port 1: UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED"))
	p.processOutput(sourceLine("master offset 5 s2 freq 0 path delay 100"))
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("input enable did not start")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.processOutput(sourceLine("selected local clock b4e9b8.fffe.5ec390 as best master"))
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scanner waited for the hardware action")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stats, err := waitForQualificationSnapshot(ctx, p, cm)
	require.NoError(t, err)
	require.False(t, stats.SourceQualified[sourceTestConfig])
}

func TestAggregateRecoveryFollowsDPLLNotHardwareResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Even after a failed enable and 16 seconds of virtual time, aggregate
		// recovery requires the DPLL to report LOCKED and the offsets to converge.
		p, cm := newSourceTestProcess(t)
		pushDPLL := func(state event.PTPState) {
			cm.ProcessEvent(event.Event{Source: event.DPLL, CfgName: sourceTestConfig, IFace: "eno5", ClockType: event.TBC, Time: time.Now().UnixMilli(), Data: &event.DPLLData{
				State: state, LeadingSource: true, Offset: utils.ToPtr(int64(5)), InSyncConditionThreshold: 100,
				InSyncConditionTimes: 1, ToFreeRunThreshold: 1500, MaxInSpecOffset: 500,
			}})
		}
		pushDPLL(event.PTP_HOLDOVER)
		p.pm = sourceInputPlugin(func(qualified bool) error {
			if qualified {
				return errors.New("simulated partial enable failure")
			}
			return nil
		})
		p.processOutput(sourceLine("port 1: UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED"))
		p.processOutput(sourceLine("master offset 5 s2 freq 0 path delay 100"))
		require.NotEqual(t, event.PTP_LOCKED, qualificationSnapshot(t, p, cm).ClockStates[sourceTestConfig])
		time.Sleep(16 * time.Second)
		for i := 0; i <= event.WindowSize; i++ {
			cm.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: sourceTestConfig, IFace: "tr0", ClockType: event.TBC,
				Time: time.Now().UnixMilli(), Data: &event.OffsetData{State: event.PTP_LOCKED, Offset: 5}})
			pushDPLL(event.PTP_HOLDOVER)
		}
		require.NotEqual(t, event.PTP_LOCKED, qualificationSnapshot(t, p, cm).ClockStates[sourceTestConfig])
		pushDPLL(event.PTP_LOCKED)
		require.Equal(t, event.PTP_LOCKED, qualificationSnapshot(t, p, cm).ClockStates[sourceTestConfig])
	})
}

func TestLocalClockSelectionImmediatelyUpdatesAggregate(t *testing.T) {
	// A port change alone is hitless; local-clock selection immediately queues loss.
	p, cm := newSourceTestProcess(t)
	var mu sync.Mutex
	var actions []bool
	p.pm = sourceInputPlugin(func(qualified bool) error {
		mu.Lock()
		defer mu.Unlock()
		actions = append(actions, qualified)
		return nil
	})
	p.processOutput(sourceLine("port 1: UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED"))
	p.processOutput(sourceLine("master offset 5 s2 freq 0 path delay 100"))
	require.True(t, qualificationSnapshot(t, p, cm).SourceQualified[sourceTestConfig])
	for i := 0; i <= event.WindowSize; i++ {
		now := time.Now().UnixMilli()
		cm.ProcessEvent(event.Event{Source: event.DPLL, CfgName: sourceTestConfig, IFace: "eno5", Time: now, Data: &event.DPLLData{
			State: event.PTP_LOCKED, LeadingSource: true, Offset: utils.ToPtr(int64(5)),
			InSyncConditionThreshold: 100, InSyncConditionTimes: 1, ToFreeRunThreshold: 1500, MaxInSpecOffset: 500,
		}})
		cm.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: sourceTestConfig, IFace: "tr0", Time: now,
			Data: &event.OffsetData{Offset: 5}})
	}
	require.Equal(t, event.PTP_LOCKED, qualificationSnapshot(t, p, cm).ClockStates[sourceTestConfig])
	p.processOutput(sourceLine("port 1: SLAVE to MASTER on ANNOUNCE_RECEIPT_TIMEOUT_EXPIRES"))
	stats := qualificationSnapshot(t, p, cm)
	require.True(t, stats.SourceQualified[sourceTestConfig])
	require.Equal(t, event.PTP_LOCKED, stats.ClockStates[sourceTestConfig])
	p.processOutput(sourceLine("selected local clock b4e9b8.fffe.5ec390 as best master"))
	stats = qualificationSnapshot(t, p, cm)
	require.False(t, stats.SourceQualified[sourceTestConfig])
	require.Equal(t, event.PTP_HOLDOVER, stats.ClockStates[sourceTestConfig], "local selection must not wait for another offset")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []bool{false, true, false}, actions)
}

func TestPtp4lExitDrainsSourceActionsBeforePinReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, cm := newSourceTestProcess(t)
		ctx := context.Background()
		other, err := clock.NewTBC("ptp4l.1.config", cm.GetUtcOffset, &pmc.MockClient{}, "")
		require.NoError(t, err)
		require.NoError(t, cm.AddClock(other))
		otherGeneration, err := cm.ConfigureSourceQualification(other.ConfigName(), []string{"tr1"}, utils.QualificationConfig{
			QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 1, DisqualifiedSamples: 1}, nil)
		require.NoError(t, err)
		calls := make(chan string, 10)
		release := make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		p.pm = &plugin.PluginManager{Plugins: map[string]*plugin.Plugin{
			"pins": {AfterRunPTPCommand: func(_ *interface{}, _ *ptpv1.PtpProfile, command string) error {
				calls <- command
				if command == tbcHoldoverExitHook {
					<-release
				}
				return nil
			}},
		}}
		p.cmd = NewMockCmd()
		require.NoError(t, p.Start(ctx))
		cmd := p.cmd.(*MockCmd)
		defer cmd.Signal(syscall.SIGKILL)
		qualify := func() {
			cmd.SendLine(sourceLine("port 1: UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED"))
			cmd.SendLine(sourceLine("master offset 5 s2 freq 0 path delay 100"))
			synctest.Wait()
		}
		qualify()
		require.Len(t, calls, 2)
		require.Equal(t, tbcHoldoverEntryHook, <-calls)
		require.Equal(t, tbcHoldoverExitHook, <-calls)

		cmd.SendLine(sourceLine("selected local clock b4e9b8.fffe.5ec390 as best master"))
		qualify() // Queue a loss and another enable behind the blocked enable.
		old, ok := cm.SourceQualification(p.configName)
		require.True(t, ok && old.Qualified)
		require.NoError(t, cmd.Signal(syscall.SIGKILL)) // Exit without retiring the profile generation.
		synctest.Wait()
		require.Empty(t, calls, "pin reset must wait for the in-flight enable")
		cm.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: other.ConfigName(), IFace: "tr1",
			Data: &event.PTPSourceObservation{Generation: otherGeneration, PortRole: utils.ToPtr(parserconstants.PortRoleSlave)}})
		state, ok := cm.SourceQualification(other.ConfigName())
		require.True(t, ok)
		require.Equal(t, "tr1", state.IFace, "a blocked terminal loss must not stall another clock")
		finish()
		<-p.runDone
		require.Len(t, calls, 3)
		require.Equal(t, []string{tbcHoldoverEntryHook, tbcHoldoverEntryHook, "reset-to-default"}, []string{<-calls, <-calls, <-calls})
		current, ok := cm.SourceQualification(p.configName)
		require.True(t, ok)
		require.False(t, current.Qualified)
		require.NotEqual(t, old.Generation, current.Generation)

		require.NoError(t, p.Start(ctx))
		cmd = p.cmd.(*MockCmd)
		defer cmd.Signal(syscall.SIGKILL)
		cm.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: p.configName, Data: &event.PTPSourceObservation{Generation: old.Generation, SourceLost: true}})
		synctest.Wait()
		require.Empty(t, calls, "the restarted process must reject old observations")
		qualify()
		require.Len(t, calls, 2, "the restarted process still applies current decisions")
		require.Equal(t, tbcHoldoverEntryHook, <-calls)
		require.Equal(t, tbcHoldoverExitHook, <-calls)
	})
}
