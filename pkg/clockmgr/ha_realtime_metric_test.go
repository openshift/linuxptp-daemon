package clockmgr

import (
	"testing"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clock"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ipc"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// realTimeGauge returns a fresh clock_state gauge with the production label set.
func realTimeGauge() *prometheus.GaugeVec {
	return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_ha_clock_state"},
		[]string{processLabel, nodeLabel, ifaceLabel})
}

// realTimeLabels are the labels of the CLOCK_REALTIME/phc2sys clock_state series.
func realTimeLabels() prometheus.Labels {
	return prometheus.Labels{
		processLabel: event.Phc2SysProcessName,
		nodeLabel:    "testnode",
		ifaceLabel:   parserconstants.ClockRealTime,
	}
}

// osClockStates drains the os_clock_state IPC messages currently buffered.
func osClockStates(cache *ipc.Cache) []event.PTPState {
	var states []event.PTPState
	for {
		select {
		case msg := <-cache.Out():
			if msg.Type == ipc.TypeOSClockState {
				states = append(states, ipcState(msg))
			}
		default:
			return states
		}
	}
}

func ipcState(msg ipc.Message) event.PTPState {
	switch msg.Values.(ipc.StateValue).State {
	case event.PtpStateToIPCState(event.PTP_LOCKED):
		return event.PTP_LOCKED
	case event.PtpStateToIPCState(event.PTP_HOLDOVER):
		return event.PTP_HOLDOVER
	default:
		return event.PTP_FREERUN
	}
}

// haFixture is a ClockManager driven to a steady HA LOCKED state, with handles
// to the gauge, IPC cache, and the two member clocks.
type haFixture struct {
	m      *ClockManager
	gauge  *prometheus.GaugeVec
	cache  *ipc.Cache
	first  *clock.BCClock
	second *clock.BCClock
}

// newHAManager builds a ClockManager with a real clock_state gauge, an HA
// composite of two BC members, and a configured OS-clock filter. The HA profile
// is driven to steady LOCKED (both members locked, phc2sys disciplining) so the
// CLOCK_REALTIME/phc2sys gauge starts at LOCKED, as it would in the field.
func newHAManager(t *testing.T) haFixture {
	t.Helper()
	cache := ipc.NewCache(100)
	gauge := realTimeGauge()
	// Buffer the loopback channel so a member's holdover timer (if any) cannot
	// block its goroutine; the test never drives ProcessEvents.
	m := Init("testnode", make(chan event.Event, 10), nil, gauge, nil, cache)
	m.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 100, OutOfSyncThreshold: 100, Samples: 1})

	th := event.PtpClockThreshold{MinOffsetThreshold: -100, MaxOffsetThreshold: 100, HoldOverTimeout: 3600}
	first, err := clock.NewBC("ptp4l.0.config", false, th)
	require.NoError(t, err)
	second, err := clock.NewBC("ptp4l.1.config", false, th)
	require.NoError(t, err)
	ha, err := clock.NewHA("phc2sys.2.config", clock.HAMember{Profile: "first", Clock: first}, clock.HAMember{Profile: "second", Clock: second})
	require.NoError(t, err)
	require.NoError(t, m.AddClock(ha))

	lockMember(m, first, "eth0")
	lockMember(m, second, "eth1")
	// phc2sys disciplines CLOCK_REALTIME: E3 becomes LOCKED and the gauge is set.
	m.ProcessEvent(event.Event{Source: event.PHC2SYS, CfgName: ha.ConfigName(), IFace: parserconstants.ClockRealTime,
		Data: &event.OffsetData{State: event.PTP_LOCKED, Offset: 10}})
	requireGaugeValue(t, gauge, realTimeLabels(), event.ClockStateLocked)
	osClockStates(cache) // drain the setup transitions
	return haFixture{m: m, gauge: gauge, cache: cache, first: first, second: second}
}

func lockMember(m *ClockManager, member *clock.BCClock, iface string) {
	m.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: member.ConfigName(), IFace: iface,
		Data: &event.OffsetData{State: event.PTP_LOCKED, Offset: 10}})
}

func freerunMember(m *ClockManager, member *clock.BCClock, iface string) {
	m.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: member.ConfigName(), IFace: iface,
		Data: &event.OffsetData{State: event.PTP_FREERUN, Offset: 200}})
}

// TestHARealTimeGauge_DualDownFreerun reproduces OCPBUGS-149648: when both HA
// client sources go down, the composite/E3 state goes FREERUN and clockmgr must
// drive the CLOCK_REALTIME/phc2sys gauge to FREERUN even though phc2sys has gone
// silent (no further log samples).
func TestHARealTimeGauge_DualDownFreerun(t *testing.T) {
	f := newHAManager(t)

	freerunMember(f.m, f.first, "eth0")  // first source down; composite still LOCKED on second
	freerunMember(f.m, f.second, "eth1") // both down: composite/E3 FREERUN

	requireGaugeValue(t, f.gauge, realTimeLabels(), event.ClockStateFreerun)
	assert.Contains(t, osClockStates(f.cache), event.PTP_FREERUN, "os_clock_state IPC must still report FREERUN")
}

// TestHARealTimeGauge_SingleDownStaysLocked guards OCP-73093: with one HA source
// down the composite stays LOCKED (best-of members), so the gauge must remain
// LOCKED.
func TestHARealTimeGauge_SingleDownStaysLocked(t *testing.T) {
	f := newHAManager(t)

	freerunMember(f.m, f.first, "eth0") // only one source down

	requireGaugeValue(t, f.gauge, realTimeLabels(), event.ClockStateLocked)
}

// TestHARealTimeGauge_FollowsComposite confirms the gauge tracks the composite/E3
// state through HOLDOVER and recovery, not phc2sys's (stale) disciplining state.
func TestHARealTimeGauge_FollowsComposite(t *testing.T) {
	f := newHAManager(t)

	// Both members lose their source while LOCKED: each coasts in HOLDOVER, so the
	// best-of composite is HOLDOVER and E3 follows.
	sourceLost(f.m, f.first, "eth0")
	sourceLost(f.m, f.second, "eth1")
	requireGaugeValue(t, f.gauge, realTimeLabels(), event.ClockStateHoldover)

	// A source returns in range: the composite recovers to LOCKED and so does the gauge.
	lockMember(f.m, f.first, "eth0")
	requireGaugeValue(t, f.gauge, realTimeLabels(), event.ClockStateLocked)
}

func sourceLost(m *ClockManager, member *clock.BCClock, iface string) {
	m.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: member.ConfigName(), IFace: iface,
		Data: &event.OffsetData{SourceLost: true}})
}

// TestHARealTimeGauge_OwnershipLifecycle covers the ownership transfer from the
// log parser to clockmgr: tearing the clocks down retires the series, and
// reapplying a fresh HA profile re-creates it and drives dual-down to FREERUN
// again. This guards against the series silently disappearing after a reload.
func TestHARealTimeGauge_OwnershipLifecycle(t *testing.T) {
	f := newHAManager(t)
	m, gauge := f.m, f.gauge

	// Teardown: emulate the daemon deleting the series on profile delete, then
	// clear clockmgr state. The series must not be re-created by stale samples.
	gauge.Delete(realTimeLabels())
	m.RemoveAllClocks()
	require.False(t, gauge.Delete(realTimeLabels()), "the CLOCK_REALTIME series must be gone after teardown")

	// Reapply a fresh HA profile: clockmgr re-creates the series and still owns it.
	th := event.PtpClockThreshold{MinOffsetThreshold: -100, MaxOffsetThreshold: 100, HoldOverTimeout: 3600}
	first, err := clock.NewBC("ptp4l.0.config", false, th)
	require.NoError(t, err)
	second, err := clock.NewBC("ptp4l.1.config", false, th)
	require.NoError(t, err)
	ha, err := clock.NewHA("phc2sys.2.config", clock.HAMember{Profile: "first", Clock: first}, clock.HAMember{Profile: "second", Clock: second})
	require.NoError(t, err)
	require.NoError(t, m.AddClock(ha))

	lockMember(m, first, "eth0")
	lockMember(m, second, "eth1")
	m.ProcessEvent(event.Event{Source: event.PHC2SYS, CfgName: ha.ConfigName(), IFace: parserconstants.ClockRealTime,
		Data: &event.OffsetData{State: event.PTP_LOCKED, Offset: 10}})
	requireGaugeValue(t, gauge, realTimeLabels(), event.ClockStateLocked)

	freerunMember(m, first, "eth0")
	freerunMember(m, second, "eth1")
	requireGaugeValue(t, gauge, realTimeLabels(), event.ClockStateFreerun)
}

// TestHARealTimeGauge_OwnedOnlyUnderHA confirms the bridge is HA-scoped: without
// an HA clock, clockmgr does not write the CLOCK_REALTIME/phc2sys gauge (the log
// parser remains its owner for GM/T-BC). This also documents the single-owner
// assumption: when an HA clock is present clockmgr owns the series unconditionally.
func TestHARealTimeGauge_OwnedOnlyUnderHA(t *testing.T) {
	cache := ipc.NewCache(100)
	gauge := realTimeGauge()
	m := Init("testnode", make(chan event.Event, 10), nil, gauge, nil, cache)
	m.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 100, OutOfSyncThreshold: 100, Samples: 1})

	// A non-HA BC clock plus phc2sys disciplining: E3 transitions, but clockmgr
	// must not write the CLOCK_REALTIME/phc2sys gauge (no HA clock registered).
	bc, err := clock.NewBC("ptp4l.0.config", false, event.PtpClockThreshold{MinOffsetThreshold: -100, MaxOffsetThreshold: 100})
	require.NoError(t, err)
	require.NoError(t, m.AddClock(bc))
	lockMember(m, bc, "eth0")
	m.ProcessEvent(event.Event{Source: event.PHC2SYS, CfgName: "phc2sys.0.config", IFace: parserconstants.ClockRealTime,
		Data: &event.OffsetData{State: event.PTP_LOCKED, Offset: 10}})
	require.False(t, gauge.Delete(realTimeLabels()), "non-HA profiles must not have clockmgr write the CLOCK_REALTIME gauge")
}
