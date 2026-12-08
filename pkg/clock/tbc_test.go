package clock

import (
	"math"
	"sync"
	"testing"
	"time"

	fbprotocol "github.com/facebook/time/ptp/protocol"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/alias"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ipc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/leap"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/protocol"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testControlledCfg = "ptp4l.1.config"
	testCfgName       = "ts2phc.0.config"
	testConfig        = "config"
	testIface         = "iface"
	testLeadingNIC    = "ens2f0"
	testEth0          = "eth0"
	testEth1          = "eth1"
	testEth2          = "eth2"
	testEth99         = "eth99"
	testIFace1        = "IFace1"
	testIface1Lower   = "iface1"
	testEno8703       = "eno8703"
	testEno8903       = "eno8903"
	testEns7f0        = "ens7f0"
	testPTP4lCfg      = "ptp4l.0.config"
	testTBCIface      = "ens1f0"
)

var leapOnce sync.Once

func TestSourceQualificationIndependentOfAggregateInSync(t *testing.T) {
	t.Parallel()
	for _, worstProcess := range []event.EventSource{event.PTP4l, event.DPLL, event.TS2PHC} {
		t.Run(string(worstProcess), func(t *testing.T) {
			t.Parallel()
			source, err := utils.NewQualificationState(utils.QualificationConfig{QualifiedThreshold: 100, DisqualifiedThreshold: 200, QualifiedSamples: 2, DisqualifiedSamples: 1})
			require.NoError(t, err)
			sample := utils.QualificationSample{Source: PTPPortSource{Port: "tr0"}, SourceAvailable: true, Offset: 50}
			source.Evaluate(sample)
			require.True(t, source.Evaluate(sample).Qualified)
			bc := newPMCTestTBCClock(nil)
			bc.leadingClockData.inSyncConditionThreshold = 100
			bc.leadingClockData.inSyncConditionTimes = 3
			bc.leadingClockData.initInSyncFilter()
			bc.syncState.LeadingIFace = "tr0"
			for _, processName := range []event.EventSource{event.PTP4l, event.DPLL, event.TS2PHC} {
				offset := int64(10)
				if processName == worstProcess {
					offset = 500
				}
				window := utils.NewWindow(1)
				window.Insert(float64(offset))
				bc.data = append(bc.data, &event.Data{ProcessName: processName, Window: window, Details: []*event.DataDetails{{IFace: "tr0", Offset: offset, Time: time.Now().UnixMilli()}}})
			}
			require.False(t, bc.inSyncCondition(), "worst-case offset still gates aggregate InSync")
			require.True(t, source.Qualified(), "aggregate failure cannot change upstream qualification")
			for _, data := range bc.data {
				data.Details[0].Offset = 10
			}
			fillBCDataWindows(bc, 10)
			require.False(t, bc.inSyncCondition())
			require.False(t, bc.inSyncCondition())
			require.True(t, bc.inSyncCondition(), "aggregate retains its own three-sample window")
			sample.Offset = 201
			require.False(t, source.Evaluate(sample).Qualified, "source has its own one-sample disqualification window")
		})
	}
}

func ensureLeapMocked(t *testing.T) {
	t.Helper()
	leapOnce.Do(func() {
		if err := leap.MockLeapFile(); err != nil {
			t.Fatalf("failed to mock leap file: %v", err)
		}
	})
}

// eventRecorder captures events posted via TBC.sendEvent for assertions.
type eventRecorder struct {
	mu     sync.Mutex
	events []event.Event
}

func (r *eventRecorder) send(ev event.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *eventRecorder) snapshot() []event.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]event.Event(nil), r.events...)
}

func newPMCTestTBCClock(pmcClient pmc.Client) *TBC {
	rec := &ipcRecorder{}
	return &TBC{
		BaseClock: BaseClock{
			sendIPC:          rec.send,
			overallSyncState: event.PTP_NOTSET,
			osClock:          &OsClock{State: event.PTP_NOTSET},
		},
		sendEvent:        func(event.Event) {},
		getUtcOffset:     stubUtcOffset,
		pmcClient:        pmcClient,
		leadingClockData: newLeadingClockParams(),
		syncState: SyncState{
			State:         event.PTP_FREERUN,
			ClockClass:    protocol.ClockClassUninitialized,
			ClockAccuracy: fbprotocol.ClockAccuracyUnknown,
		},
	}
}

func filterSetCalls(calls []pmc.SetCall, method string) []pmc.SetCall {
	var out []pmc.SetCall
	for _, c := range calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func TestNewTBCProfileMode(t *testing.T) {
	for _, tc := range []struct {
		name              string
		controlledProfile string
		wantClass         fbprotocol.ClockClass
	}{
		{"standalone", "", fbprotocol.ClockClassSlaveOnly},
		{"controller", testControlledCfg, protocol.ClockClassFreerun},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bc, err := NewTBC(testPTP4lCfg, stubUtcOffset, &pmc.MockClient{}, tc.controlledProfile)
			require.NoError(t, err)
			bc.SetConfiguredLeadingInterface(testLeadingNIC)
			bc.syncState.State = event.PTP_LOCKED
			bc.data = []*event.Data{{ProcessName: event.DPLL}}
			bc.updateState(nil)
			assert.Equal(t, tc.wantClass, bc.ClockClass())
		})
	}
}

func TestUpdateStateWithoutDataSetsFaultyOffset(t *testing.T) {
	bc, err := NewTBC(testPTP4lCfg, stubUtcOffset, &pmc.MockClient{}, "")
	require.NoError(t, err)
	bc.SetIPC(func(ipc.Message) {})
	bc.SetOsClock(&OsClock{State: event.PTP_FREERUN})
	bc.SetConfiguredLeadingInterface(testLeadingNIC)

	state := bc.AddEvent(event.Event{Source: event.PMC, Data: &event.ParentDSData{}})

	assert.Equal(t, event.PTP_FREERUN, state.State)
	assert.Equal(t, FaultyPhaseOffset, state.ClockOffset)
	sample, ok := bc.ClockOffsetMetric()
	assert.True(t, ok)
	assert.Equal(t, OffsetSample{IFace: testLeadingNIC, Offset: FaultyPhaseOffset}, sample)
}

func TestClockOffsetMetricUsesLargestOffset(t *testing.T) {
	bc := newPMCTestTBCClock(nil)
	bc.syncState.State = event.PTP_LOCKED
	bc.syncState.ClockOffset = 999 // The metric must use getLargestOffset, not this state field.
	bc.syncState.LeadingIFace = testLeadingNIC

	window := utils.NewWindow(event.WindowSize)
	for i := 0; i < event.WindowSize; i++ {
		window.Insert(123)
	}
	bc.data = []*event.Data{{
		ProcessName: event.DPLL,
		Window:      window,
		Details: []*event.DataDetails{{
			IFace: testEth0, Offset: 123, Time: time.Now().UnixMilli(),
		}},
	}}

	sample, ok := bc.ClockOffsetMetric()
	require.True(t, ok)
	assert.Equal(t, testLeadingNIC, sample.IFace)
	assert.Equal(t, int64(123), sample.Offset)
}

func TestUpdateTSCState(t *testing.T) {
	newClock := func(t *testing.T) *TBC {
		t.Helper()
		mock := &pmc.MockClient{}
		t.Cleanup(func() {
			assert.Empty(t, mock.SnapshotGetCalls(), "T-TSC must not read downstream PMC data")
			assert.Empty(t, mock.SnapshotSetCalls(), "T-TSC must not update downstream PMC data")
		})
		bc, err := NewTBC(testPTP4lCfg, stubUtcOffset, mock, "")
		require.NoError(t, err)
		bc.SetIPC(func(ipc.Message) {})
		bc.SetEventLoopbackFunc(func(event.Event) {})
		bc.SetOsClock(&OsClock{State: event.PTP_NOTSET})
		bc.leadingClockData = tbcLeadingClockParams()
		bc.syncState.State = event.PTP_FREERUN
		bc.syncState.ClockClass = protocol.ClockClassFreerun
		return bc
	}
	lock := func(t *testing.T, bc *TBC) SyncState {
		lockTBCClock(t, bc)
		return bc.AddEvent(event.Event{Source: event.PMC, Data: &event.ParentDSData{ParentDataSet: protocol.ParentDataSet{GrandmasterClockClass: 6}}})
	}

	t.Run("FREERUN", func(t *testing.T) {
		bc := newClock(t)
		state := bc.AddEvent(makeTBCEvent(event.DPLL, event.PTP_LOCKED, 10, false))
		assert.Equal(t, event.PTP_FREERUN, state.State)
		assert.Equal(t, fbprotocol.ClockClassSlaveOnly, state.ClockClass)
	})
	t.Run("FREERUN to LOCKED", func(t *testing.T) {
		state := lock(t, newClock(t))
		assert.Equal(t, event.PTP_LOCKED, state.State)
		assert.Equal(t, fbprotocol.ClockClassSlaveOnly, state.ClockClass)
	})
	t.Run("LOCKED to HOLDOVER", func(t *testing.T) {
		bc := newClock(t)
		require.Equal(t, event.PTP_LOCKED, lock(t, bc).State)
		state := observeTBCSource(bc, event.PTPSourceObservation{SourceLost: true})
		assert.Equal(t, event.PTP_HOLDOVER, state.State)
		assert.Equal(t, fbprotocol.ClockClassSlaveOnly, state.ClockClass)
	})
	t.Run("HOLDOVER in-spec to out-of-spec", func(t *testing.T) {
		bc := newClock(t)
		require.Equal(t, event.PTP_LOCKED, lock(t, bc).State)
		holdover := observeTBCSource(bc, event.PTPSourceObservation{SourceLost: true})
		require.Equal(t, event.PTP_HOLDOVER, holdover.State)
		require.Equal(t, fbprotocol.ClockClassSlaveOnly, holdover.ClockClass)
		fillBCDataWindows(bc, 600)
		state := bc.AddEvent(makeTBCEvent(event.DPLL, event.PTP_HOLDOVER, 600, false))
		assert.Equal(t, event.PTP_HOLDOVER, state.State)
		assert.Equal(t, fbprotocol.ClockClassSlaveOnly, state.ClockClass)
	})
}

// --- announceLocalData ---

func TestAnnounceLocalData_Freerun_SetsGMSettingsAndEGP(t *testing.T) {
	ensureLeapMocked(t)
	mock := &pmc.MockClient{}
	cfgName := testCfgName
	bc, err := NewTBC(cfgName, stubUtcOffset, mock, testControlledCfg)
	require.NoError(t, err)
	bc.leadingClockData.clockID = "001122.fffe.334455"
	bc.syncState = SyncState{
		State:      event.PTP_FREERUN,
		ClockClass: protocol.ClockClassFreerun,
	}

	bc.announceLocalData()

	bc.WaitPMC()

	egpCalls := filterSetCalls(mock.SnapshotSetCalls(), "SetExternalGMPropertiesNP")
	if !assert.Len(t, egpCalls, 1) {
		return
	}
	assert.Equal(t, testControlledCfg, egpCalls[0].CfgName)
	assert.Equal(t, "001122.fffe.334455", egpCalls[0].ExternalGMPropertiesNP.GrandmasterIdentity)
	assert.Equal(t, uint16(0), egpCalls[0].ExternalGMPropertiesNP.StepsRemoved)

	gmCalls := filterSetCalls(mock.SnapshotSetCalls(), "SetGMSettings")
	require.Len(t, gmCalls, 1)
	assert.Equal(t, testControlledCfg, gmCalls[0].CfgName)

	for _, call := range gmCalls {
		gs := call.GMSettings
		if !assert.NotNil(t, gs) {
			continue
		}
		assert.Equal(t, protocol.ClockClassFreerun, gs.ClockQuality.ClockClass)
		assert.Equal(t, fbprotocol.ClockAccuracyUnknown, gs.ClockQuality.ClockAccuracy)
		assert.True(t, gs.TimePropertiesDS.PtpTimescale)
		assert.False(t, gs.TimePropertiesDS.TimeTraceable)
		assert.False(t, gs.TimePropertiesDS.FrequencyTraceable)
	}
}

func TestAnnounceLocalData_Holdover135_SetsTimeProperties(t *testing.T) {
	mock := &pmc.MockClient{}
	bc := newPMCTestTBCClock(mock)
	bc.leadingClockData.clockID = "aabbcc.fffe.ddeeff"
	bc.controlledPortsConfig = testControlledCfg
	bc.leadingClockData.downstreamTimeProperties = &protocol.TimePropertiesDS{
		CurrentUtcOffset:      37,
		CurrentUtcOffsetValid: true,
		Leap61:                true,
	}
	bc.syncState = SyncState{
		State:      event.PTP_HOLDOVER,
		ClockClass: fbprotocol.ClockClass(135),
	}

	bc.announceLocalData()

	bc.WaitPMC()

	gmCalls := filterSetCalls(mock.SnapshotSetCalls(), "SetGMSettings")
	require.Len(t, gmCalls, 1)
	assert.Equal(t, testControlledCfg, gmCalls[0].CfgName)

	for _, call := range gmCalls {
		gs := call.GMSettings
		if !assert.NotNil(t, gs) {
			continue
		}
		assert.Equal(t, fbprotocol.ClockClass(135), gs.ClockQuality.ClockClass)
		assert.True(t, gs.TimePropertiesDS.PtpTimescale)
		assert.True(t, gs.TimePropertiesDS.TimeTraceable, "class 135 should be time traceable")
		assert.True(t, gs.TimePropertiesDS.CurrentUtcOffsetValid)
		assert.Equal(t, int32(37), gs.TimePropertiesDS.CurrentUtcOffset)
		assert.True(t, gs.TimePropertiesDS.Leap61)
	}
}

func TestAnnounceLocalData_Holdover165_NotTimeTraceable(t *testing.T) {
	mock := &pmc.MockClient{}
	bc := newPMCTestTBCClock(mock)
	bc.leadingClockData.clockID = "aabbcc.fffe.ddeeff"
	bc.controlledPortsConfig = testControlledCfg
	bc.leadingClockData.downstreamTimeProperties = &protocol.TimePropertiesDS{
		CurrentUtcOffset: 37,
	}
	bc.syncState = SyncState{
		State:      event.PTP_HOLDOVER,
		ClockClass: fbprotocol.ClockClass(165),
	}

	bc.announceLocalData()

	bc.WaitPMC()

	gmCalls := filterSetCalls(mock.SnapshotSetCalls(), "SetGMSettings")
	require.Len(t, gmCalls, 1)
	assert.Equal(t, testControlledCfg, gmCalls[0].CfgName)

	for _, call := range gmCalls {
		gs := call.GMSettings
		if !assert.NotNil(t, gs) {
			continue
		}
		assert.Equal(t, fbprotocol.ClockClass(165), gs.ClockQuality.ClockClass)
		assert.False(t, gs.TimePropertiesDS.TimeTraceable, "class 165 should NOT be time traceable")
	}
}

func TestAnnounceLocalData_NilDownstreamTimeProperties_SkipsGMSettings(t *testing.T) {
	mock := &pmc.MockClient{}
	bc := newPMCTestTBCClock(mock)

	bc.leadingClockData.clockID = "aabbcc.fffe.ddeeff"
	bc.controlledPortsConfig = testControlledCfg
	bc.leadingClockData.downstreamTimeProperties = nil
	bc.syncState = SyncState{
		State:      event.PTP_HOLDOVER,
		ClockClass: fbprotocol.ClockClass(135),
	}

	bc.announceLocalData()

	// EGP runs in a goroutine; GM settings should be skipped
	if !assert.Eventually(t, func() bool {
		return len(filterSetCalls(mock.SnapshotSetCalls(), "SetExternalGMPropertiesNP")) >= 1
	}, 1*time.Second, 10*time.Millisecond) {
		return
	}

	egpCalls := filterSetCalls(mock.SnapshotSetCalls(), "SetExternalGMPropertiesNP")
	assert.Len(t, egpCalls, 1)

	gmCalls := filterSetCalls(mock.SnapshotSetCalls(), "SetGMSettings")
	assert.Empty(t, gmCalls)
}

// --- downstreamAnnounceIWF (fetch + emit only) ---

func TestDownstreamAnnounceIWF_Fetches_EmitsPMCEvent(t *testing.T) {
	cfgName := testCfgName
	want := pmc.ParentTimeCurrentDS{
		ParentDataSet: protocol.ParentDataSet{
			GrandmasterClockClass:              6,
			GrandmasterClockAccuracy:           0x21,
			GrandmasterOffsetScaledLogVariance: 0x4e5d,
			GrandmasterIdentity:                "aabb.ccdd.eeff",
		},
		TimePropertiesDS: protocol.TimePropertiesDS{
			CurrentUtcOffset:      37,
			CurrentUtcOffsetValid: true,
			PtpTimescale:          true,
			TimeTraceable:         true,
		},
		CurrentDS: protocol.CurrentDS{StepsRemoved: 1},
	}
	mock := &pmc.MockClient{ParentTimeCurrentDSResult: want}

	bc := newPMCTestTBCClock(mock)
	rec := &eventRecorder{}
	bc.sendEvent = rec.send
	bc.syncState = SyncState{State: event.PTP_LOCKED}

	bc.announceToken = 7
	// runs on-loop in production (from a goroutine), here called synchronously.
	bc.downstreamAnnounceIWF(cfgName, bc.announceToken)

	getCalls := mock.SnapshotGetCalls()
	if !assert.Len(t, getCalls, 1) {
		return
	}
	assert.Equal(t, "GetParentTimeAndCurrentDS", getCalls[0].Method)
	assert.Equal(t, cfgName, getCalls[0].CfgName)

	// It must not touch PMC writes or clock state directly.
	assert.Empty(t, mock.SnapshotSetCalls())

	events := rec.snapshot()
	if !assert.Len(t, events, 1) {
		return
	}
	assert.Equal(t, event.PMC, events[0].Source)
	assert.Equal(t, cfgName, events[0].CfgName)
	assert.Equal(t, event.TBC, events[0].ClockType)
	payload, ok := events[0].Data.(*event.ParentTimeCurrentDS)
	if !assert.True(t, ok) {
		return
	}
	assert.Equal(t, want, payload.ParentTimeCurrentDS)
	// The captured epoch is stamped on the result so a stale fetch can be dropped.
	assert.Equal(t, uint64(7), payload.Generation)
}

func TestDownstreamAnnounceIWF_FetchError_NoEvent(t *testing.T) {
	mock := &pmc.MockClient{ParentTimeCurrentDSErr: assert.AnError}
	bc := newPMCTestTBCClock(mock)
	rec := &eventRecorder{}
	bc.sendEvent = rec.send
	bc.syncState = SyncState{State: event.PTP_LOCKED}

	bc.downstreamAnnounceIWF(testCfgName, bc.announceToken)

	assert.Len(t, mock.SnapshotGetCalls(), 1)
	assert.Empty(t, mock.SnapshotSetCalls())
	assert.Empty(t, rec.snapshot(), "no event should be emitted on fetch error")
}

// --- handleDownstreamAnnounceIWF (on-loop apply + write) ---

func TestHandleDownstreamAnnounceIWF_Locked_AppliesAndSets(t *testing.T) {
	mock := &pmc.MockClient{}
	bc := newPMCTestTBCClock(mock)
	bc.controlledPortsConfig = testControlledCfg
	bc.syncState = SyncState{State: event.PTP_LOCKED}

	upstream := &event.ParentTimeCurrentDS{
		Generation: bc.announceToken,
		ParentTimeCurrentDS: pmc.ParentTimeCurrentDS{
			ParentDataSet: protocol.ParentDataSet{
				GrandmasterClockClass:              6,
				GrandmasterClockAccuracy:           0x21,
				GrandmasterOffsetScaledLogVariance: 0x4e5d,
				GrandmasterIdentity:                "aabb.ccdd.eeff",
			},
			TimePropertiesDS: protocol.TimePropertiesDS{PtpTimescale: true, TimeTraceable: true},
			CurrentDS:        protocol.CurrentDS{StepsRemoved: 1},
		},
	}

	bc.handleDownstreamAnnounceIWF(upstream)

	// State updates happen synchronously on the loop.
	assert.Equal(t, uint8(6), bc.leadingClockData.upstreamParentDataSet.GrandmasterClockClass)
	assert.Equal(t, uint8(6), bc.leadingClockData.downstreamParentDataSet.GrandmasterClockClass)
	assert.Equal(t, uint16(1), bc.leadingClockData.upstreamCurrentDSStepsRemoved)

	// PMC writes are dispatched off-loop.
	if !assert.Eventually(t, func() bool {
		return len(filterSetCalls(mock.SnapshotSetCalls(), "SetGMSettings")) >= 1
	}, 1*time.Second, 10*time.Millisecond) {
		return
	}
	egpCalls := filterSetCalls(mock.SnapshotSetCalls(), "SetExternalGMPropertiesNP")
	if assert.Len(t, egpCalls, 1) {
		assert.Equal(t, testControlledCfg, egpCalls[0].CfgName)
		assert.Equal(t, "aabb.ccdd.eeff", egpCalls[0].ExternalGMPropertiesNP.GrandmasterIdentity)
		assert.Equal(t, uint16(1), egpCalls[0].ExternalGMPropertiesNP.StepsRemoved)
	}
	gmCalls := filterSetCalls(mock.SnapshotSetCalls(), "SetGMSettings")
	if assert.Len(t, gmCalls, 1) {
		assert.Equal(t, testControlledCfg, gmCalls[0].CfgName)
		assert.Equal(t, fbprotocol.ClockClass6, gmCalls[0].GMSettings.ClockQuality.ClockClass)
		assert.Equal(t, uint16(0x4e5d), gmCalls[0].GMSettings.ClockQuality.OffsetScaledLogVariance)
	}
}

func TestHandleDownstreamAnnounceIWF_NotLocked_Aborts(t *testing.T) {
	mock := &pmc.MockClient{}
	bc := newPMCTestTBCClock(mock)
	bc.syncState = SyncState{State: event.PTP_FREERUN}

	bc.handleDownstreamAnnounceIWF(&event.ParentTimeCurrentDS{
		Generation:          bc.announceToken,
		ParentTimeCurrentDS: pmc.ParentTimeCurrentDS{ParentDataSet: protocol.ParentDataSet{GrandmasterClockClass: 6}},
	})

	// The aborted handle must not apply the upstream data to the baseline...
	assert.Equal(t, uint8(0), bc.leadingClockData.downstreamParentDataSet.GrandmasterClockClass)
	assert.Equal(t, uint8(0), bc.leadingClockData.upstreamParentDataSet.GrandmasterClockClass)
	// ...nor propagate anything to the controlled ports.
	assert.Empty(t, mock.SnapshotSetCalls())
}

func TestHandleDownstreamAnnounceIWF_StaleGeneration_Drops(t *testing.T) {
	mock := &pmc.MockClient{}
	bc := newPMCTestTBCClock(mock)
	bc.controlledPortsConfig = testControlledCfg
	bc.syncState = SyncState{State: event.PTP_LOCKED}
	bc.announceToken = 5

	// A result carrying a previous epoch (e.g. fetched before a Reset/replace)
	// must be dropped even though the clock is currently LOCKED.
	bc.handleDownstreamAnnounceIWF(&event.ParentTimeCurrentDS{
		Generation:          4,
		ParentTimeCurrentDS: pmc.ParentTimeCurrentDS{ParentDataSet: protocol.ParentDataSet{GrandmasterClockClass: 6}},
	})

	assert.Equal(t, uint8(0), bc.leadingClockData.upstreamParentDataSet.GrandmasterClockClass)
	assert.Equal(t, uint8(0), bc.leadingClockData.downstreamParentDataSet.GrandmasterClockClass)
	assert.Empty(t, mock.SnapshotSetCalls())
}

func TestReset_AdvancesGeneration(t *testing.T) {
	bc := newPMCTestTBCClock(&pmc.MockClient{})
	before := bc.announceToken
	bc.Reset()
	assert.NotEqual(t, before, bc.announceToken, "Reset must advance the epoch")
}

// TestHandleDownstreamAnnounceIWF_OutOfOrder_LateResultDoesNotClobber covers the
// core out-of-order hazard: a newer fetch result is applied, then an older fetch
// result (superseded but still in flight) lands late. The late result carries a
// stale token and must be dropped so it cannot overwrite the newer downstream
// data on the controlled ports.
func TestHandleDownstreamAnnounceIWF_OutOfOrder_LateResultDoesNotClobber(t *testing.T) {
	mock := &pmc.MockClient{}
	bc := newPMCTestTBCClock(mock)
	bc.controlledPortsConfig = testControlledCfg
	bc.syncState = SyncState{State: event.PTP_LOCKED}

	// Two requests were issued; the second (token 11) supersedes the first
	// (token 10). The struct holds the latest token.
	stale := &event.ParentTimeCurrentDS{
		Generation:          10,
		ParentTimeCurrentDS: pmc.ParentTimeCurrentDS{ParentDataSet: protocol.ParentDataSet{GrandmasterClockClass: 6}},
	}
	latest := &event.ParentTimeCurrentDS{
		Generation:          11,
		ParentTimeCurrentDS: pmc.ParentTimeCurrentDS{ParentDataSet: protocol.ParentDataSet{GrandmasterClockClass: 7}},
	}
	bc.announceToken = 11

	// Newer result lands first and is applied.
	bc.handleDownstreamAnnounceIWF(latest)
	assert.Equal(t, uint8(7), bc.leadingClockData.downstreamParentDataSet.GrandmasterClockClass)

	if !assert.Eventually(t, func() bool {
		return len(filterSetCalls(mock.SnapshotSetCalls(), "SetGMSettings")) == 1
	}, 1*time.Second, 10*time.Millisecond) {
		return
	}

	// The superseded older result lands late; it must be thrown out.
	bc.handleDownstreamAnnounceIWF(stale)

	assert.Equal(t, uint8(7), bc.leadingClockData.downstreamParentDataSet.GrandmasterClockClass,
		"late stale result must not clobber the newer downstream data")
	assert.Equal(t, uint8(7), bc.leadingClockData.upstreamParentDataSet.GrandmasterClockClass)

	// No additional PMC writes were dispatched for the dropped result.
	assert.Len(t, filterSetCalls(mock.SnapshotSetCalls(), "SetGMSettings"), 1)
	assert.Len(t, filterSetCalls(mock.SnapshotSetCalls(), "SetExternalGMPropertiesNP"), 1)
	gmCalls := filterSetCalls(mock.SnapshotSetCalls(), "SetGMSettings")
	assert.Equal(t, fbprotocol.ClockClass(7), gmCalls[0].GMSettings.ClockQuality.ClockClass)
}

// TestUpdateDownstreamData_SupersededFetch_Dropped exercises the full round-trip:
// a second downstream request is issued while the first fetch is still "in
// flight" (its result captured but not yet handled). When the results are then
// delivered out of order via AddEvent, only the latest is applied.
func TestUpdateDownstreamData_SupersededFetch_Dropped(t *testing.T) {
	mock := &pmc.MockClient{
		ParentTimeCurrentDSResult: pmc.ParentTimeCurrentDS{
			ParentDataSet: protocol.ParentDataSet{GrandmasterClockClass: 6},
		},
	}
	bc := newPMCTestTBCClock(mock)
	bc.controlledPortsConfig = testControlledCfg
	bc.syncState = SyncState{State: event.PTP_LOCKED}
	rec := &eventRecorder{}
	bc.sendEvent = rec.send

	// First request: fetch reads class 6 and emits an event carrying token T1.
	bc.updateDownstreamData(testCfgName)
	if !assert.Eventually(t, func() bool { return len(rec.snapshot()) >= 1 }, 1*time.Second, 10*time.Millisecond) {
		return
	}
	firstResult := rec.snapshot()[0]

	// Second request supersedes the first; make its fetch return class 7 so the
	// two results are distinguishable, and it carries a newer token T2.
	mock.ParentTimeCurrentDSResult = pmc.ParentTimeCurrentDS{
		ParentDataSet: protocol.ParentDataSet{GrandmasterClockClass: 7},
	}
	bc.updateDownstreamData(testCfgName)
	if !assert.Eventually(t, func() bool { return len(rec.snapshot()) >= 2 }, 1*time.Second, 10*time.Millisecond) {
		return
	}
	secondResult := rec.snapshot()[1]

	firstPayload := firstResult.Data.(*event.ParentTimeCurrentDS)
	secondPayload := secondResult.Data.(*event.ParentTimeCurrentDS)
	assert.NotEqual(t, firstPayload.Generation, secondPayload.Generation, "each request must carry a distinct token")
	assert.Equal(t, bc.announceToken, secondPayload.Generation, "the struct tracks the latest request token")

	// Deliver out of order: the latest result first (applied)...
	bc.AddEvent(secondResult)
	assert.Equal(t, uint8(7), bc.leadingClockData.downstreamParentDataSet.GrandmasterClockClass)

	// ...then the superseded first result arrives late and must be dropped.
	bc.AddEvent(firstResult)
	assert.Equal(t, uint8(7), bc.leadingClockData.downstreamParentDataSet.GrandmasterClockClass,
		"stale first result must not overwrite the applied latest result")
}

// --- updateDownstreamData ---

func TestUpdateDownstreamData_Locked_FetchesAndEmitsEvent(t *testing.T) {
	mock := &pmc.MockClient{
		ParentTimeCurrentDSResult: pmc.ParentTimeCurrentDS{
			ParentDataSet: protocol.ParentDataSet{GrandmasterClockClass: 6},
			CurrentDS:     protocol.CurrentDS{StepsRemoved: 1},
		},
	}
	bc := newPMCTestTBCClock(mock)
	rec := &eventRecorder{}
	bc.sendEvent = rec.send
	bc.controlledPortsConfig = testControlledCfg
	bc.syncState = SyncState{State: event.PTP_LOCKED}

	bc.updateDownstreamData(testCfgName)

	// The LOCKED branch spawns downstreamAnnounceIWF as a goroutine: it fetches
	// and emits a PMC event; it does not perform PMC writes itself.
	if !assert.Eventually(t, func() bool {
		return len(rec.snapshot()) >= 1
	}, 1*time.Second, 10*time.Millisecond) {
		return
	}
	assert.Equal(t, "GetParentTimeAndCurrentDS", mock.SnapshotGetCalls()[0].Method)
	assert.Empty(t, mock.SnapshotSetCalls())
	assert.IsType(t, &event.ParentTimeCurrentDS{}, rec.snapshot()[0].Data)
}

func TestUpdateDownstreamData_Freerun_CallsAnnounceLocalData(t *testing.T) {
	ensureLeapMocked(t)
	mock := &pmc.MockClient{}
	bc := newPMCTestTBCClock(mock)
	cfgName := testCfgName
	bc.leadingClockData.clockID = "001122.fffe.334455"
	bc.controlledPortsConfig = testControlledCfg
	bc.syncState = SyncState{
		State:      event.PTP_FREERUN,
		ClockClass: protocol.ClockClassFreerun,
	}

	bc.updateDownstreamData(cfgName)

	assert.Eventually(t, func() bool {
		return len(filterSetCalls(mock.SnapshotSetCalls(), "SetExternalGMPropertiesNP")) >= 1
	}, 1*time.Second, 10*time.Millisecond)
}

// --- TBC State Machine Tests ---

func TestUpdateLeadingClockData_PTP4lProcessName(t *testing.T) {
	ev := event.Event{
		Source: event.Ptp4lProcessName,
		Data: &event.StateData{
			ClockID: "clockID",
		},
	}

	bc := newPMCTestTBCClock(nil)
	bc.updateLeadingClockData(ev)

	assert.Equal(t, "clockID", bc.leadingClockData.clockID)
}

func TestUpdateLeadingClockData_DPLL(t *testing.T) {
	ev := event.Event{
		Source: event.DPLL,
		IFace:  testIface,
		Data: &event.DPLLData{
			LeadingSource:            true,
			InSyncConditionThreshold: 100,
			InSyncConditionTimes:     200,
			ToFreeRunThreshold:       300,
			MaxInSpecOffset:          400,
		},
	}

	bc := newPMCTestTBCClock(nil)
	bc.updateLeadingClockData(ev)

	assert.Equal(t, testIface, bc.leadingClockData.leadingInterface)
	assert.Equal(t, 100, bc.leadingClockData.inSyncConditionThreshold)
	assert.Equal(t, 200, bc.leadingClockData.inSyncConditionTimes)
	assert.Equal(t, 300, bc.leadingClockData.toFreeRunThreshold)
	assert.Equal(t, uint64(400), bc.leadingClockData.MaxInSpecOffset)
}

func TestGetLeadingInterfaceBC(t *testing.T) {
	tests := []struct {
		name     string
		lcp      *LeadingClockParams
		expected string
	}{
		{
			name:     "LeadingInterface is not empty",
			lcp:      &LeadingClockParams{leadingInterface: testEth0},
			expected: testEth0,
		},
		{
			name:     "LeadingInterface is empty",
			lcp:      &LeadingClockParams{},
			expected: event.LEADING_INTERFACE_UNKNOWN,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bc := newPMCTestTBCClock(nil)
			bc.leadingClockData = tt.lcp
			result := bc.getLeadingInterfaceBC()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGetLeadingInterfaceBC_UsesConfiguredProfileInterface(t *testing.T) {
	bc := newPMCTestTBCClock(nil)
	bc.SetConfiguredLeadingInterface(testEth0)
	assert.Equal(t, testEth0, bc.getLeadingInterfaceBC())

	bc.Reset()
	assert.Equal(t, testEth0, bc.getLeadingInterfaceBC(), "profile leadingInterface must survive Reset")

	bc.leadingClockData.leadingInterface = testEth1
	assert.Equal(t, testEth1, bc.getLeadingInterfaceBC(), "DPLL-learned interface takes precedence")
}

// TestInSyncCondition verifies the in-sync condition only holds after
// inSyncConditionTimes consecutive in-sync evaluations, and that a breach
// restarts the streak.
func TestInSyncCondition(t *testing.T) {
	newBC := func() *TBC {
		bc := newPMCTestTBCClock(nil)
		bc.leadingClockData.leadingInterface = testIFace1
		bc.leadingClockData.inSyncConditionThreshold = 100
		bc.leadingClockData.inSyncConditionTimes = 3
		bc.leadingClockData.toFreeRunThreshold = 1500
		bc.leadingClockData.initInSyncFilter()
		bc.syncState.LeadingIFace = testIFace1
		bc.data = []*event.Data{
			{ProcessName: event.Ptp4lProcessName, Details: []*event.DataDetails{{IFace: testIFace1, Offset: 0, Time: time.Now().UnixMilli()}}},
		}
		return bc
	}

	// sample refills the ptp4l window so getLargestOffset() reports the new
	// offset as the window mean, then evaluates the in-sync condition.
	sample := func(bc *TBC, offset int64) bool {
		fillBCDataWindows(bc, offset)
		return bc.inSyncCondition()
	}

	t.Run("pending initialization", func(t *testing.T) {
		bc := newPMCTestTBCClock(nil)
		assert.False(t, bc.inSyncCondition(), "condition must not hold before thresholds arrive")
	})

	t.Run("requires consecutive in-sync samples", func(t *testing.T) {
		bc := newBC()
		assert.False(t, sample(bc, 10), "first in-sync sample must not satisfy the condition")
		assert.False(t, sample(bc, 20), "second in-sync sample must not satisfy the condition")
		assert.True(t, sample(bc, 30), "third consecutive in-sync sample satisfies the condition")
		assert.True(t, sample(bc, 40), "condition holds while samples stay in sync")
	})

	t.Run("breach after satisfied revokes immediately", func(t *testing.T) {
		bc := newBC()
		sample(bc, 10)
		sample(bc, 20)
		sample(bc, 30)
		assert.True(t, sample(bc, 40), "condition satisfied")
		// 200 breaches the in-sync threshold: one sample revokes the condition.
		assert.False(t, sample(bc, 200), "single breach must revoke the condition")
		assert.False(t, sample(bc, 10), "streak restarted: first in-sync sample after a breach")
		assert.False(t, sample(bc, 10))
		assert.True(t, sample(bc, 10), "third consecutive in-sync sample after the breach")
	})

	t.Run("breach restarts the streak", func(t *testing.T) {
		bc := newBC()
		sample(bc, 10)
		sample(bc, 20)
		// 200 breaches the in-sync threshold (still below the free-run threshold).
		assert.False(t, sample(bc, 200), "breaching sample must not satisfy the condition")
		assert.False(t, sample(bc, 10), "streak restarted: first in-sync sample after a breach")
		assert.False(t, sample(bc, 10), "streak restarted: second in-sync sample after a breach")
		assert.True(t, sample(bc, 10), "third consecutive in-sync sample after the breach")
	})

	t.Run("out-of-sync sample restarts the streak", func(t *testing.T) {
		bc := newBC()
		sample(bc, 10)
		sample(bc, 20)
		// 2000 exceeds the free-run threshold as well.
		assert.False(t, sample(bc, 2000), "out-of-sync sample must not satisfy the condition")
		assert.False(t, sample(bc, 10))
		assert.False(t, sample(bc, 10))
		assert.True(t, sample(bc, 10))
	})
}

func TestInSpecCondition(t *testing.T) {
	t.Run("returns false when MaxInSpecOffset is 0", func(t *testing.T) {
		bc := newPMCTestTBCClock(nil)
		bc.leadingClockData.MaxInSpecOffset = 0
		result := bc.inSpecCondition()
		assert.False(t, result)
	})

	t.Run("returns false when offset is out of spec", func(t *testing.T) {
		bc := newPMCTestTBCClock(nil)
		bc.leadingClockData.MaxInSpecOffset = 5
		bc.data = []*event.Data{
			{ProcessName: event.DPLL, Details: []*event.DataDetails{{IFace: testIface1Lower, Offset: 10}}},
		}
		bc.syncState.LeadingIFace = testIface1Lower
		result := bc.inSpecCondition()
		assert.False(t, result)
	})

	t.Run("returns true when offset is in spec", func(t *testing.T) {
		bc := newPMCTestTBCClock(nil)
		bc.leadingClockData.MaxInSpecOffset = 5
		bc.data = []*event.Data{
			{ProcessName: event.DPLL, Details: []*event.DataDetails{{IFace: testIface1Lower, Offset: 3}}},
		}
		bc.syncState.LeadingIFace = testIface1Lower
		result := bc.inSpecCondition()
		assert.True(t, result)
	})
}

func TestFreeRunCondition(t *testing.T) {
	tests := []struct {
		name         string
		data         []*event.Data
		LeadingIFace string
		threshold    int
		fillWindow   bool
		expected     bool
	}{
		{
			name:         "Free run condition not met",
			data:         []*event.Data{{ProcessName: event.DPLL, Details: []*event.DataDetails{{IFace: testIFace1, Offset: 5}}}},
			LeadingIFace: testIFace1,
			threshold:    10,
			expected:     false,
		},
		{
			name:         "Free run condition met",
			data:         []*event.Data{{ProcessName: event.DPLL, Details: []*event.DataDetails{{IFace: testIFace1, Offset: 15}}}},
			LeadingIFace: testIFace1,
			threshold:    10,
			expected:     true,
		},
		{
			name:         "Free run condition pending initialization",
			data:         nil,
			LeadingIFace: testIFace1,
			threshold:    0,
			expected:     true,
		},
		{
			name:         "PTP average alone does not trigger free run",
			data:         []*event.Data{{ProcessName: event.PTP4l, Details: []*event.DataDetails{{IFace: testIFace1, Offset: 15}}}},
			LeadingIFace: testIFace1,
			threshold:    10,
			fillWindow:   true,
			expected:     false,
		},
		{
			name: "TS2PHC freerun on leading interface does not trigger free run",
			data: []*event.Data{
				{ProcessName: event.DPLL, Details: []*event.DataDetails{{IFace: testIFace1, State: event.PTP_HOLDOVER}}},
				{ProcessName: event.Ts2PhcProcessName, Details: []*event.DataDetails{{IFace: testIFace1, State: event.PTP_FREERUN}}},
			},
			LeadingIFace: testIFace1,
			threshold:    10,
			expected:     false,
		},
		{
			name: "TS2PHC freerun on non-leading interface triggers free run",
			data: []*event.Data{
				{ProcessName: event.DPLL, Details: []*event.DataDetails{{IFace: testIFace1, State: event.PTP_HOLDOVER}}},
				{ProcessName: event.Ts2PhcProcessName, Details: []*event.DataDetails{{IFace: testEno8703, State: event.PTP_FREERUN}}},
			},
			LeadingIFace: testIFace1,
			threshold:    10,
			expected:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.fillWindow {
				for _, d := range tt.data {
					if d.ProcessName == event.PTP4l && len(d.Details) > 0 {
						d.Window = utils.NewWindow(event.WindowSize)
						lastOffset := d.Details[len(d.Details)-1].Offset
						for i := 0; i < event.WindowSize; i++ {
							d.Window.Insert(float64(lastOffset))
						}
					}
				}
			}
			bc := newPMCTestTBCClock(nil)
			bc.leadingClockData.toFreeRunThreshold = tt.threshold
			bc.data = tt.data
			bc.syncState.LeadingIFace = tt.LeadingIFace

			result := bc.freeRunCondition(nil)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGetLargestOffset(t *testing.T) {
	currentTime := time.Now().Unix()
	recentTime := currentTime * 1000

	tests := []struct {
		name         string
		data         []*event.Data
		LeadingIFace string
		fillWindow   bool
		expected     int64
	}{
		{
			name:     "No data for config",
			data:     nil,
			expected: FaultyPhaseOffset,
		},
		{
			name:     "No process data",
			data:     []*event.Data{},
			expected: FaultyPhaseOffset,
		},
		{
			name: "Single offset value",
			data: []*event.Data{
				{ProcessName: event.DPLL, Details: []*event.DataDetails{
					{IFace: testEth0, Offset: 100, Time: recentTime},
				}},
			},
			LeadingIFace: testEth99,
			fillWindow:   true,
			expected:     100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.fillWindow {
				for _, d := range tt.data {
					if len(d.Details) == 0 {
						continue
					}
					d.Window = utils.NewWindow(event.WindowSize)
					for i := 0; i < event.WindowSize; i++ {
						offset := d.Details[i%len(d.Details)].Offset
						d.Window.Insert(float64(offset))
					}
				}
			}
			bc := newPMCTestTBCClock(nil)
			bc.data = tt.data
			bc.syncState.LeadingIFace = tt.LeadingIFace
			result := bc.getLargestOffset()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestAddEvent_SourceLostPropagation(t *testing.T) {
	now := time.Now().UnixMilli()

	tests := []struct {
		name            string
		initialDetails  []*event.DataDetails
		event           event.Event
		expectedStates  map[string]event.PTPState
		expectedSrcLost map[string]bool
	}{
		{
			name: "source-lost does not propagate to other iface (no cross-hardware bleeding)",
			initialDetails: []*event.DataDetails{
				{IFace: testEno8903, State: event.PTP_LOCKED, SourceLost: false, Time: now - 5000},
				{IFace: testEno8703, State: event.PTP_LOCKED, SourceLost: false, Time: now - 3000},
			},
			event: event.Event{
				Source: event.PTP4l,
				IFace:  testEno8703,
				Time:   now,
				Data:   &event.StateData{State: event.PTP_FREERUN, SourceLost: true},
			},
			expectedStates: map[string]event.PTPState{
				testEno8903: event.PTP_LOCKED,
				testEno8703: event.PTP_FREERUN,
			},
			expectedSrcLost: map[string]bool{
				testEno8903: false,
				testEno8703: true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &event.Data{
				ProcessName: event.PTP4l,
				Details:     tt.initialDetails,
			}
			d.AddEvent(tt.event)
			for _, dd := range d.Details {
				assert.Equal(t, tt.expectedStates[dd.IFace], dd.State, "state for %s", dd.IFace)
				assert.Equal(t, tt.expectedSrcLost[dd.IFace], dd.SourceLost, "sourceLost for %s", dd.IFace)
			}
		})
	}
}

func TestUnconfiguredSourceIgnoresRawLock(t *testing.T) {
	bc := newPMCTestTBCClock(nil)
	bc.GetData(event.PTP4l).AddEvent(makeTBCEvent(event.PTP4l, event.PTP_LOCKED, 10, false))
	require.True(t, bc.isSourceLostBC())
}

func TestSourceResetDiscardsQueuedHardwareActions(t *testing.T) {
	bc := newPMCTestTBCClock(nil)
	calls := make(chan bool, maxPendingSourceActions+1)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	_, err := bc.ConfigureSourceQualification([]string{testTBCIface}, utils.QualificationConfig{
		QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 1, DisqualifiedSamples: 1,
	}, func(qualified bool) error { calls <- qualified; <-release; return nil })
	require.NoError(t, err)
	bc.enqueueSourceAction(false)
	require.False(t, <-calls)
	for range maxPendingSourceActions + 1 {
		bc.enqueueSourceAction(true)
	}
	require.Len(t, bc.sourceActions.pending, maxPendingSourceActions)
	bc.ResetSource(event.PTP4l)
	finish()
	bc.WaitSourceActions()
	require.Empty(t, calls, "reset invalidates the queued enables")
}

func TestUpdateBCState(t *testing.T) {
	t.Run("FREERUN to LOCKED", func(t *testing.T) {
		bc, _ := newLockedTBCClock(t)
		assert.Equal(t, event.PTP_LOCKED, bc.syncState.State, "should be LOCKED")
	})

	t.Run("FREERUN does not recover while ts2phc remains undisciplined", func(t *testing.T) {
		bc, _ := newLockedTBCClock(t)
		bc.AddEvent(event.Event{
			Source: event.TS2PHC, IFace: "ens1f1", CfgName: "ts2phc.0.config",
			ClockType: event.BC, Time: time.Now().UnixMilli(),
			Data: &event.StateData{State: event.PTP_FREERUN},
		})
		assert.Equal(t, event.PTP_FREERUN, bc.syncState.State, "ts2phc failure should degrade the composite clock")

		result := bc.AddEvent(makeTBCEvent(event.DPLL, event.PTP_LOCKED, 10, false))
		assert.Equal(t, event.PTP_FREERUN, result.State,
			"healthy offsets and source state must not recover while ts2phc still reports FREERUN")

		result = bc.AddEvent(event.Event{
			Source: event.TS2PHC, IFace: "ens1f1", CfgName: "ts2phc.0.config",
			ClockType: event.BC, Time: time.Now().UnixMilli(),
			Data: &event.StateData{State: event.PTP_LOCKED},
		})
		assert.Equal(t, event.PTP_LOCKED, result.State, "the clock may recover after ts2phc reports LOCKED")
	})

	t.Run("LOCKED to FREERUN via offset", func(t *testing.T) {
		bc, _ := newLockedTBCClock(t)

		result := bc.AddEvent(makeTBCEvent(event.DPLL, event.PTP_LOCKED, 2000, false))
		assert.Equal(t, event.PTP_FREERUN, result.State, "should transition to FREERUN")
		assert.Equal(t, protocol.ClockClassFreerun, result.ClockClass, "clockClass should be 248")
	})

	t.Run("LOCKED to FREERUN when any ts2phc interface loses discipline", func(t *testing.T) {
		bc, _ := newLockedTBCClock(t)
		bc.AddEvent(event.Event{
			Source: event.TS2PHC, IFace: "ens1f1", CfgName: "ts2phc.0.config",
			ClockType: event.BC, Time: time.Now().UnixMilli(),
			Data: &event.StateData{State: event.PTP_LOCKED},
		})
		assert.Equal(t, event.PTP_LOCKED, bc.syncState.State, "precondition: clock should be LOCKED")

		result := bc.AddEvent(event.Event{
			Source: event.TS2PHC, IFace: "ens1f2", CfgName: "ts2phc.0.config",
			ClockType: event.BC, Time: time.Now().UnixMilli(),
			Data: &event.StateData{State: event.PTP_FREERUN},
		})
		assert.Equal(t, event.PTP_FREERUN, result.State, "one undisciplined PHC makes the T-BC FREERUN")
		assert.Equal(t, protocol.ClockClassFreerun, result.ClockClass, "downstream class must degrade to 248")
	})

	t.Run("LOCKED to HOLDOVER via source lost", func(t *testing.T) {
		bc, _ := newLockedTBCClock(t)

		result := observeTBCSource(bc, event.PTPSourceObservation{SourceLost: true})
		assert.Equal(t, event.PTP_HOLDOVER, result.State, "should transition to HOLDOVER")
		assert.Equal(t, fbprotocol.ClockClass(135), result.ClockClass, "clockClass should be 135 (holdover in-spec)")
	})

	t.Run("HOLDOVER ignores ts2phc freerun on the leading PHC", func(t *testing.T) {
		const upstream, follower = "upstream0", "follower0"
		alias.ClearAliases()
		t.Cleanup(alias.ClearAliases)
		alias.AddInterface("/dev/ptp0", testTBCIface)
		alias.AddInterface("/dev/ptp0", upstream)
		alias.AddInterface("/dev/ptp1", follower)

		bc, _ := newLockedTBCClock(t)
		result := bc.AddEvent(makeTBCEvent(event.DPLL, event.PTP_HOLDOVER, 10, true))
		require.Equal(t, event.PTP_HOLDOVER, result.State)

		sample := event.Event{
			Source: event.TS2PHC, IFace: upstream, CfgName: testCfgName,
			ClockType: event.TBC, Time: time.Now().UnixMilli(),
			Data: &event.OffsetData{State: event.PTP_FREERUN, Offset: 2},
		}
		result = bc.AddEvent(sample)
		require.Equal(t, event.PTP_HOLDOVER, result.State, "s0 on the shared PHC should not end holdover")
		assert.Equal(t, testTBCIface, result.LeadingIFace)

		sample.IFace = follower
		assert.Equal(t, event.PTP_FREERUN, bc.AddEvent(sample).State, "s0 on a separate PHC should end holdover")
	})

	t.Run("HOLDOVER to LOCKED", func(t *testing.T) {
		bc, _ := newLockedTBCClock(t)

		result := observeTBCSource(bc, event.PTPSourceObservation{SourceLost: true})
		assert.Equal(t, event.PTP_HOLDOVER, result.State, "setup: should be HOLDOVER")

		bc.leadingClockData.inSyncFilter.Reset()
		bc.AddEvent(makeTBCEvent(event.DPLL, event.PTP_LOCKED, 5, false))
		qualifyTBCSource(bc)
		fillBCDataWindows(bc, 5)
		result = bc.AddEvent(makeTBCEvent(event.PTP4l, event.PTP_LOCKED, 5, false))
		assert.Equal(t, event.PTP_LOCKED, result.State, "should transition back to LOCKED")
	})

	t.Run("HOLDOVER to FREERUN via offset", func(t *testing.T) {
		bc, _ := newLockedTBCClock(t)

		result := observeTBCSource(bc, event.PTPSourceObservation{SourceLost: true})
		assert.Equal(t, event.PTP_HOLDOVER, result.State, "setup: should be HOLDOVER")

		result = bc.AddEvent(makeTBCEvent(event.DPLL, event.PTP_HOLDOVER, 2000, false))
		assert.Equal(t, event.PTP_FREERUN, result.State, "should transition to FREERUN")
		assert.Equal(t, protocol.ClockClassFreerun, result.ClockClass, "clockClass should be 248")
	})

	t.Run("HOLDOVER in-spec to out-of-spec", func(t *testing.T) {
		bc, _ := newLockedTBCClock(t)

		result := observeTBCSource(bc, event.PTPSourceObservation{SourceLost: true})
		assert.Equal(t, event.PTP_HOLDOVER, result.State, "setup: should be HOLDOVER")
		assert.Equal(t, fbprotocol.ClockClass(135), result.ClockClass, "setup: should be in-spec (135)")

		fillBCDataWindows(bc, 600)
		result = bc.AddEvent(makeTBCEvent(event.DPLL, event.PTP_HOLDOVER, 600, false))
		assert.Equal(t, event.PTP_HOLDOVER, result.State, "should stay in HOLDOVER")
		assert.Equal(t, fbprotocol.ClockClass(165), result.ClockClass, "clockClass should change to 165 (out-of-spec)")
	})
}

func TestTBCSourceDisqualificationOffset(t *testing.T) {
	for _, tc := range []struct {
		name   string
		servo  string
		offset float64
		want   event.PTPState
	}{
		{"within holdover limit", "s2", 500, event.PTP_HOLDOVER},
		{"at holdover limit", "s2", 1500, event.PTP_HOLDOVER},
		{"above holdover limit", "s2", 1501, event.PTP_FREERUN},
		{"negative above holdover limit", "s2", -1501, event.PTP_FREERUN},
		{"servo loss at zero", "s1", 0, event.PTP_HOLDOVER},
		{"servo loss within limit", "s1", 5, event.PTP_HOLDOVER},
		{"servo loss above limit", "s1", 1501, event.PTP_FREERUN},
		{"invalid offset", "s2", math.NaN(), event.PTP_FREERUN},
		{"infinite offset", "s2", math.Inf(1), event.PTP_FREERUN},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bc, _ := newLockedTBCClock(t)
			result := observeTBCSource(bc, event.PTPSourceObservation{ServoState: tc.servo, Offset: tc.offset})
			require.False(t, bc.ptpSource.state.Qualified())
			require.Equal(t, tc.want, result.State)
		})
	}
}

func TestTBCDisqualificationStateFlow(t *testing.T) {
	t.Run("freerun persists until source requalifies", func(t *testing.T) {
		bc, _ := newLockedTBCClock(t)
		require.Equal(t, event.PTP_FREERUN, observeTBCSource(bc, event.PTPSourceObservation{ServoState: "s2", Offset: 1501}).State)
		require.False(t, bc.ptpSource.state.Qualified())
		require.False(t, bc.freeRunCondition(nil), "the triggering offset must not persist into later evaluations")
		require.Equal(t, event.PTP_FREERUN, bc.AddEvent(makeTBCEvent(event.DPLL, event.PTP_LOCKED, 5, false)).State)
		require.Equal(t, event.PTP_LOCKED, observeTBCSource(bc, event.PTPSourceObservation{ServoState: "s2", Offset: 5}).State)
	})

	t.Run("BMCA source loss is not an offset observation", func(t *testing.T) {
		bc, _ := newLockedTBCClock(t)
		state := observeTBCSource(bc, event.PTPSourceObservation{SourceLost: true, ServoState: "s2", Offset: 1501})
		require.Equal(t, event.PTP_HOLDOVER, state.State)
	})
}

func TestTBCPTPAverageContributesToWorstOffset(t *testing.T) {
	bc, _ := newLockedTBCClock(t)
	bc.syncState.State = event.PTP_FREERUN
	require.NoError(t, bc.ptpSource.state.Configure(utils.QualificationConfig{
		UseS3: true, QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 1, DisqualifiedSamples: 1,
	}))
	require.Equal(t, event.PTP_LOCKED, observeTBCSource(bc, event.PTPSourceObservation{ServoState: "s3", Offset: 5}).State)
	observeTBCSource(bc, event.PTPSourceObservation{ServoState: "s3", Offset: 2000})
	require.True(t, bc.ptpSource.state.Qualified())

	for i := 0; i < event.WindowSize; i++ {
		state := bc.AddEvent(makeTBCEvent(event.PTP4l, event.PTP_LOCKED, 2000, false))
		require.Equal(t, event.PTP_LOCKED, state.State, "a PTP average alone must not force FREERUN")
	}
	sample, ok := bc.ClockOffsetMetric()
	require.True(t, ok)
	require.Equal(t, int64(2000), sample.Offset)

	bc.syncState.State = event.PTP_FREERUN
	require.False(t, bc.freeRunCondition(nil))
	state := bc.AddEvent(makeTBCEvent(event.DPLL, event.PTP_LOCKED, 5, false))
	require.Equal(t, event.PTP_FREERUN, state.State, "the worst PTP offset must still prevent LOCKED")
}

func TestTBCSourceLossIgnoresPTPAverage(t *testing.T) {
	for _, tc := range []struct {
		name        string
		observation event.PTPSourceObservation
		want        event.PTPState
	}{
		{"local clock selected", event.PTPSourceObservation{SourceLost: true}, event.PTP_HOLDOVER},
		{"disqualification within limit", event.PTPSourceObservation{ServoState: "s2", Offset: 500}, event.PTP_HOLDOVER},
		{"disqualification above limit", event.PTPSourceObservation{ServoState: "s2", Offset: 1501}, event.PTP_FREERUN},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bc, _ := newLockedTBCClock(t)
			ptp := bc.GetData(event.PTP4l)
			for i := 0; i < event.WindowSize; i++ {
				ptp.Window.Insert(2000)
			}
			require.Equal(t, tc.want, observeTBCSource(bc, tc.observation).State)
		})
	}
}

func TestTBCSourceDisqualificationUsesLeadingHoldoverLimit(t *testing.T) {
	for _, tc := range []struct {
		followerLimit uint64
		offset        float64
		want          event.PTPState
	}{
		{50, 500, event.PTP_HOLDOVER},
		{5000, 1600, event.PTP_FREERUN},
	} {
		bc, _ := newLockedTBCClock(t)
		bc.updateLeadingClockData(event.Event{Source: event.DPLL, IFace: "follower", Data: &event.DPLLData{ToFreeRunThreshold: tc.followerLimit}})
		require.Equal(t, 1500, bc.leadingClockData.toFreeRunThreshold)
		require.Equal(t, tc.want, observeTBCSource(bc, event.PTPSourceObservation{ServoState: "s2", Offset: tc.offset}).State)
	}

	bc, _ := newLockedTBCClock(t)
	bc.leadingClockData.leadingInterface = ""
	bc.SetConfiguredLeadingInterface(testTBCIface)
	bc.updateLeadingClockData(event.Event{Source: event.DPLL, IFace: testTBCIface, Data: &event.DPLLData{ToFreeRunThreshold: 900}})
	require.Equal(t, 900, bc.leadingClockData.toFreeRunThreshold, "a PPS-fed leading DPLL still supplies the limit")
}

func TestTBCHitlessSwitchPreservesQualificationFilters(t *testing.T) {
	bc, _ := newLockedTBCClock(t)
	_, err := bc.ConfigureSourceQualification([]string{testTBCIface, "backup"}, utils.QualificationConfig{
		QualifiedThreshold: 100, DisqualifiedThreshold: 200, QualifiedSamples: 1, DisqualifiedSamples: 2,
	}, nil)
	require.NoError(t, err)
	qualifyTBCSource(bc)
	data := bc.GetData(event.PTP4l)
	window := data.Window
	require.True(t, bc.ptpSource.state.Qualified())

	// The first bad sample must remain in the disqualification filter across the switch.
	observeTBCSource(bc, event.PTPSourceObservation{ServoState: "s2", Offset: 201})
	observeTBCSource(bc, event.PTPSourceObservation{PortRole: utils.ToPtr(parserconstants.PortRoleFaulty)})
	require.True(t, bc.ptpSource.state.Qualified())
	observation := &event.PTPSourceObservation{Generation: bc.ptpSource.generation, PortRole: utils.ToPtr(parserconstants.PortRoleSlave)}
	bc.ObserveSource(event.Event{Source: event.PTP4l, CfgName: bc.cfgName, IFace: "backup"}, observation)
	require.True(t, bc.ptpSource.state.Qualified())
	require.Same(t, window, data.Window, "the PTP offset window must not be reset")
	result, ok := bc.SourceQualification(bc.cfgName)
	require.True(t, ok)
	require.Equal(t, PTPPortSource{Port: "backup"}, result.Source)

	observation = &event.PTPSourceObservation{Generation: bc.ptpSource.generation, ServoState: "s2", Offset: 201}
	bc.ObserveSource(event.Event{Source: event.PTP4l, CfgName: bc.cfgName, IFace: "backup"}, observation)
	require.False(t, bc.ptpSource.state.Qualified(), "the prior bad sample must still count")
	require.Equal(t, event.PTP_HOLDOVER, bc.GetState())
}

func TestTBCHitlessSwitchPreservesAcquisitionSamples(t *testing.T) {
	bc, _ := newLockedTBCClock(t)
	_, err := bc.ConfigureSourceQualification([]string{testTBCIface, "backup"}, utils.QualificationConfig{
		QualifiedThreshold: 100, DisqualifiedThreshold: 200, QualifiedSamples: 2, DisqualifiedSamples: 1,
	}, nil)
	require.NoError(t, err)
	bc.syncState.State = event.PTP_FREERUN
	observeTBCSource(bc, event.PTPSourceObservation{PortRole: utils.ToPtr(parserconstants.PortRoleSlave)})
	observeTBCSource(bc, event.PTPSourceObservation{ServoState: "s1", Offset: 5})
	require.Equal(t, event.PTP_FREERUN, bc.GetState())
	observeTBCSource(bc, event.PTPSourceObservation{ServoState: "s2", Offset: 5})
	require.False(t, bc.ptpSource.state.Qualified())
	require.Equal(t, event.PTP_FREERUN, bc.GetState())
	observation := &event.PTPSourceObservation{Generation: bc.ptpSource.generation, PortRole: utils.ToPtr(parserconstants.PortRoleSlave)}
	bc.ObserveSource(event.Event{Source: event.PTP4l, CfgName: bc.cfgName, IFace: "backup"}, observation)
	observation = &event.PTPSourceObservation{Generation: bc.ptpSource.generation, ServoState: "s2", Offset: 5}
	bc.ObserveSource(event.Event{Source: event.PTP4l, CfgName: bc.cfgName, IFace: "backup"}, observation)
	require.True(t, bc.ptpSource.state.Qualified(), "the first s2 sample must still count")
}

func TestUpdateBCStateHoldoverDisabled(t *testing.T) {
	dpllEvent := func(iface string, leading, holdoverDisabled bool) event.Event {
		offset := int64(10)
		return event.Event{
			Source:    event.DPLL,
			IFace:     iface,
			CfgName:   testPTP4lCfg,
			ClockType: event.BC,
			Time:      time.Now().UnixMilli(),
			Data: &event.DPLLData{
				State:            event.PTP_LOCKED,
				LeadingSource:    leading,
				Offset:           &offset,
				HoldoverDisabled: holdoverDisabled,
			},
		}
	}

	tests := []struct {
		name             string
		ppsFedLeader     bool
		leaderDisabled   bool
		follower         bool
		followerDisabled bool
		wantState        event.PTPState
		wantClass        fbprotocol.ClockClass
	}{
		{"disabled", false, true, false, false, event.PTP_FREERUN, protocol.ClockClassFreerun},
		{"enabled", false, false, false, false, event.PTP_HOLDOVER, 135},
		// On GNR-D the leading DPLL is fed by PPS: its events are not marked
		// LeadingSource and the leading interface comes from the profile.
		{"disabled, PPS-fed leader", true, true, false, false, event.PTP_FREERUN, protocol.ClockClassFreerun},
		{"follower cannot disable holdover", false, false, true, true, event.PTP_HOLDOVER, 135},
		{"follower cannot enable holdover", false, true, true, false, event.PTP_FREERUN, protocol.ClockClassFreerun},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bc, rec := newLockedTBCClock(t)
			if tt.ppsFedLeader {
				bc.leadingClockData.leadingInterface = ""
				bc.SetConfiguredLeadingInterface(testTBCIface)
			}
			bc.AddEvent(dpllEvent(testTBCIface, !tt.ppsFedLeader, tt.leaderDisabled))
			if tt.follower {
				bc.AddEvent(dpllEvent(testEth1, false, tt.followerDisabled))
			}
			rec.messages = nil

			// Upstream lost while the cached leading DPLL is still locked with a small offset.
			result := observeTBCSource(bc, event.PTPSourceObservation{SourceLost: true})
			assert.Equal(t, tt.wantState, result.State)
			assert.Equal(t, tt.wantClass, result.ClockClass)

			if tt.wantState == event.PTP_FREERUN {
				for _, msg := range rec.messages {
					if state, ok := msg.Values.(ipc.StateValue); ok {
						assert.NotEqual(t, ipc.StateHoldover, state.State)
					}
					if class, ok := msg.Values.(ipc.ClockClassValue); ok {
						assert.NotEqual(t, uint8(135), class.ClockClass)
					}
				}
			}
		})
	}
}

func TestProcessSyncE(t *testing.T) {
	t.Run("state event emits synce_state IPC", func(t *testing.T) {
		rio := &ipcRecorder{}
		bc := TBC{BaseClock: BaseClock{cfgName: testPTP4lCfg, sendIPC: rio.send}}
		ev := event.Event{
			Source: event.SYNCE,
			IFace:  testEns7f0,
			Data: &event.SyncEData{
				EECState: "EEC_LOCKED",
			},
		}
		bc.processSyncE(ev)
		assert.Len(t, rio.messages, 1)
		assert.Equal(t, ipc.TypeSyncEState, rio.messages[0].Type)
		assert.Equal(t, testPTP4lCfg, rio.messages[0].Profile)
		assert.Equal(t, testEns7f0, rio.messages[0].IFace)
		assert.Equal(t, ipc.SyncEStateValue{State: "EEC_LOCKED"}, rio.messages[0].Values)
	})

	t.Run("quality event emits synce_clock_quality IPC", func(t *testing.T) {
		rio := &ipcRecorder{}
		bc := TBC{BaseClock: BaseClock{cfgName: testPTP4lCfg, sendIPC: rio.send}}
		ev := event.Event{
			Source: event.SYNCE,
			IFace:  testEns7f0,
			Data: &event.SyncEData{
				QL:    utils.ToPtr[byte](4),
				ExtQL: utils.ToPtr[byte](0xFF),
			},
		}
		bc.processSyncE(ev)
		assert.Len(t, rio.messages, 1)
		assert.Equal(t, ipc.TypeSyncEClockQuality, rio.messages[0].Type)
		assert.Equal(t, testPTP4lCfg, rio.messages[0].Profile)
		assert.Equal(t, ipc.SyncEClockQualityValue{QL: 4, ExtendedQL: 0xFF}, rio.messages[0].Values)
	})

	t.Run("nil Data does not panic", func(t *testing.T) {
		rio := &ipcRecorder{}
		bc := TBC{BaseClock: BaseClock{cfgName: testPTP4lCfg, sendIPC: rio.send}}
		bc.processSyncE(event.Event{Source: event.SYNCE, Data: nil})
		assert.Empty(t, rio.messages)
	})
}

func TestUpdateOSClockState(t *testing.T) {
	t.Run("changes when PTP and OS clock differ", func(t *testing.T) {
		rio := &ipcRecorder{}
		bc := newPMCTestTBCClock(nil)
		bc.sendIPC = rio.send
		bc.syncState.State = event.PTP_LOCKED
		bc.overallSyncState = event.PTP_LOCKED

		bc.osClock.State = event.PTP_FREERUN // Set on osClock on Clock Manager which this is a pointer to
		bc.SystemClockUpdate()
		assert.Equal(t, event.PTP_FREERUN, bc.overallSyncState)
		assert.Equal(t, event.PTP_FREERUN, bc.osClock.State)
		require.Len(t, rio.messages, 1)
		assert.Equal(t, ipc.TypeSyncState, rio.messages[0].Type)
		assert.Equal(t, ipc.SyncStateValue{State: ipc.StateFreerun}, rio.messages[0].Values)
	})

	t.Run("no change when already correct", func(t *testing.T) {
		rio := &ipcRecorder{}
		bc := newPMCTestTBCClock(nil)
		bc.sendIPC = rio.send
		bc.syncState.State = event.PTP_LOCKED
		bc.overallSyncState = event.PTP_LOCKED

		bc.osClock.State = event.PTP_LOCKED // Set on osClock on Clock Manager which this is a pointer to
		bc.SystemClockUpdate()
		assert.Equal(t, event.PTP_LOCKED, bc.overallSyncState)
		assert.Empty(t, rio.messages)
	})
}

func TestTBCClock_ParentDSUpdate(t *testing.T) {
	t.Run("stores upstream parent dataset", func(t *testing.T) {
		bc := newPMCTestTBCClock(nil)
		parentDS := protocol.ParentDataSet{
			GrandmasterIdentity:   "001122.fffe.334455",
			GrandmasterClockClass: 6,
		}

		bc.AddEvent(event.Event{Source: event.PMC, Data: &event.ParentDSData{ParentDataSet: parentDS}})

		assert.True(t, parentDS.Equal(bc.leadingClockData.upstreamParentDataSet))
	})

	t.Run("LOCKED clock propagates upstream clock class immediately", func(t *testing.T) {
		bc, _ := newLockedTBCClock(t)
		assert.Equal(t, event.PTP_LOCKED, bc.syncState.State, "precondition: clock must be LOCKED")

		bc.AddEvent(event.Event{Source: event.PMC, Data: &event.ParentDSData{ParentDataSet: protocol.ParentDataSet{
			GrandmasterClockClass: 6,
		}}})

		assert.Equal(t, fbprotocol.ClockClass(6), bc.syncState.ClockClass,
			"clock class should update to upstream value")
		assert.True(t, bc.leadingClockData.upstreamParentDataSet.Equal(
			bc.leadingClockData.downstreamParentDataSet),
			"downstream ParentDataSet should match upstream after propagation")
	})

	t.Run("LOCKED clock sends IPC on clock class change", func(t *testing.T) {
		bc, rio := newLockedTBCClock(t)
		bc.AddEvent(event.Event{Source: event.PMC, Data: &event.ParentDSData{ParentDataSet: protocol.ParentDataSet{
			GrandmasterClockClass: 7,
		}}})

		var foundClockClassIPC bool
		for _, msg := range rio.messages {
			if msg.Type == ipc.TypeClockClass {
				foundClockClassIPC = true
				assert.Equal(t, ipc.ClockClassValue{ClockClass: 7}, msg.Values)
				assert.Equal(t, testTBCIface, msg.IFace)
			}
		}
		assert.True(t, foundClockClassIPC, "should send clock class IPC message")
	})
}

// Helper functions for TBC tests
func fillBCDataWindows(bc *TBC, offset int64) {
	for _, d := range bc.data {
		d.Window = utils.NewWindow(event.WindowSize)
		for i := 0; i < event.WindowSize; i++ {
			d.Window.Insert(float64(offset))
		}
	}
}

func makeTBCEvent(process event.EventSource, state event.PTPState, offset int64, sourceLost bool) event.Event {
	return event.Event{
		Source:     process,
		IFace:      testTBCIface,
		CfgName:    testPTP4lCfg,
		ClockType:  event.BC,
		Time:       time.Now().UnixMilli(),
		WriteToLog: true,
		Data: &event.OffsetData{
			State:      state,
			Offset:     offset,
			SourceLost: sourceLost,
		},
	}
}

func tbcLeadingClockParams() *LeadingClockParams {
	p := &LeadingClockParams{
		leadingInterface:         testTBCIface,
		inSyncConditionThreshold: 100,
		inSyncConditionTimes:     1,
		toFreeRunThreshold:       1500,
		MaxInSpecOffset:          500,
		upstreamParentDataSet:    &protocol.ParentDataSet{},
		upstreamTimeProperties:   &protocol.TimePropertiesDS{},
		downstreamParentDataSet:  &protocol.ParentDataSet{},
		downstreamTimeProperties: &protocol.TimePropertiesDS{},
	}
	p.initInSyncFilter()
	return p
}

func observeTBCSource(bc *TBC, observation event.PTPSourceObservation) SyncState {
	observation.Generation = bc.ptpSource.generation
	bc.ObserveSource(event.Event{Source: event.PTP4l, CfgName: bc.cfgName, IFace: testTBCIface}, &observation)
	return bc.syncState
}

func qualifyTBCSource(bc *TBC) {
	observeTBCSource(bc, event.PTPSourceObservation{PortRole: utils.ToPtr(parserconstants.PortRoleSlave)})
	observeTBCSource(bc, event.PTPSourceObservation{ServoState: "s2", Offset: 5})
}

func newLockedTBCClock(t *testing.T) (*TBC, *ipcRecorder) {
	t.Helper()
	rec := ipcRecorder{}
	bc := &TBC{
		BaseClock: BaseClock{
			cfgName:          testTS2PHCCfg,
			sendIPC:          rec.send,
			overallSyncState: event.PTP_NOTSET,
			osClock:          &OsClock{State: event.PTP_NOTSET},
		},
		sendEvent:        func(event.Event) {},
		getUtcOffset:     stubUtcOffset,
		pmcClient:        &pmc.MockClient{},
		leadingClockData: tbcLeadingClockParams(),
		syncState: SyncState{
			State:         event.PTP_FREERUN,
			ClockClass:    protocol.ClockClassUninitialized,
			ClockAccuracy: fbprotocol.ClockAccuracyUnknown,
		},
	}
	lockTBCClock(t, bc)
	return bc, &rec
}

func lockTBCClock(t *testing.T, bc *TBC) {
	t.Helper()
	bc.AddEvent(makeTBCEvent(event.DPLL, event.PTP_LOCKED, 10, false))
	_, err := bc.ConfigureSourceQualification([]string{testTBCIface}, utils.QualificationConfig{
		QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 1, DisqualifiedSamples: 1}, nil)
	require.NoError(t, err)
	qualifyTBCSource(bc)
	bc.AddEvent(makeTBCEvent(event.Ptp4lProcessName, event.PTP_LOCKED, 10, false))
	fillBCDataWindows(bc, 10)
	bc.AddEvent(makeTBCEvent(event.DPLL, event.PTP_LOCKED, 10, false))
}
