package clockmgr

import (
	"context"
	"fmt"
	"testing"
	"time"

	fbprotocol "github.com/facebook/time/ptp/protocol"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/alias"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clock"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ipc"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/protocol"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testClockmgrPtp4lConfig = "ptp4l.0.config"

type fixedStateClock struct {
	clock.Clock
	state event.PTPState
}

func (c fixedStateClock) GetState() event.PTPState { return c.state }

type fixedOffsetMetricClock struct {
	clock.Clock
	cfgName   string
	clockType event.ClockType
	syncState clock.SyncState
}

func (c *fixedOffsetMetricClock) AddEvent(event.Event) clock.SyncState { return c.syncState }
func (c *fixedOffsetMetricClock) GetState() event.PTPState             { return c.syncState.State }
func (c *fixedOffsetMetricClock) ClockType() event.ClockType           { return c.clockType }
func (c *fixedOffsetMetricClock) ConfigName() string                   { return c.cfgName }
func (c *fixedOffsetMetricClock) ProcessData() []*event.Data           { return nil }

func (c *fixedOffsetMetricClock) ClockOffsetMetric() (clock.OffsetSample, bool) {
	if c.syncState.State == event.PTP_NOTSET || c.syncState.LeadingIFace == "" ||
		c.syncState.LeadingIFace == event.LEADING_INTERFACE_UNKNOWN {
		return clock.OffsetSample{}, false
	}
	return clock.OffsetSample{IFace: c.syncState.LeadingIFace, Offset: c.syncState.ClockOffset}, true
}

func TestClockStateMetricProcess(t *testing.T) {
	tests := []struct {
		name           string
		clockType      event.ClockType
		eventClockType event.ClockType
		want           string
	}{
		{
			name:      "T-BC fallback for event without clock type",
			clockType: event.TBC,
			want:      string(event.TBC),
		},
		{
			name:      "GM fallback for event without clock type",
			clockType: event.GM,
			want:      string(event.GM),
		},
		{
			name:      "BC uses ptp4l process label",
			clockType: event.BC,
			want:      string(event.PTP4l),
		},
		{
			name:           "HA BC member uses ptp4l process label",
			clockType:      event.HA,
			eventClockType: event.BC,
			want:           string(event.PTP4l),
		},
		{
			name:           "HA OC member uses ptp4l process label",
			clockType:      event.HA,
			eventClockType: event.OC,
			want:           string(event.PTP4l),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, clockStateMetricProcess(tt.clockType, tt.eventClockType))
		})
	}
}

func TestClockManager_EmitsClockProvidedOffsetMetric(t *testing.T) {
	const cfgName = "ptp4l.tbc-metric.config"
	const nodeName = "tbc-offset-metric-test"
	const processName = "GM"
	const ifaceName = "clock-metric-iface"
	offsetMetric := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: "tbc_test_offset_ns"},
		[]string{fromLabel, processLabel, nodeLabel, ifaceLabel},
	)
	cm := Init(nodeName, make(chan event.Event), offsetMetric, nil, nil, nil)
	clk := &fixedOffsetMetricClock{
		cfgName:   cfgName,
		clockType: event.GM,
		syncState: clock.SyncState{
			State:        event.PTP_LOCKED,
			ClockOffset:  42,
			LeadingIFace: ifaceName,
		},
	}
	cm.clocks[cfgName] = clk

	labels := func(iface string) prometheus.Labels {
		return prometheus.Labels{
			fromLabel: processName, processLabel: processName,
			nodeLabel: nodeName, ifaceLabel: alias.GetAlias(iface),
		}
	}
	cm.ProcessEvent(event.Event{Source: event.PMC, CfgName: cfgName, Data: &event.ParentDSData{}})
	metricLabels := labels(ifaceName)
	assert.Equal(t, float64(42), testutil.ToFloat64(offsetMetric.With(metricLabels)))

	clk.syncState = clock.SyncState{
		State:        event.PTP_LOCKED,
		ClockOffset:  43,
		LeadingIFace: ifaceName,
	}
	cm.ProcessEvent(event.Event{Source: event.PMC, CfgName: cfgName, Data: &event.ParentDSData{}})
	assert.Equal(t, float64(43), testutil.ToFloat64(offsetMetric.With(metricLabels)))

	cm.unregisterMetrics(cfgName, processName)
	assert.False(t, offsetMetric.Delete(metricLabels), "aggregate series should be removable through the metric cache")
}

func TestClockManagerResetDeletesAggregateTBCOffsetMetric(t *testing.T) {
	const cfgName = "ptp4l.tbc-reset-metric.config"
	const nodeName = "tbc-offset-reset-test"
	offsetMetric := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: "tbc_reset_test_offset_ns"},
		[]string{fromLabel, processLabel, nodeLabel, ifaceLabel},
	)
	cm := Init(nodeName, make(chan event.Event), offsetMetric, nil, nil, nil)
	tbc, err := clock.NewTBC(cfgName, cm.GetUtcOffset, &pmc.MockClient{}, "")
	require.NoError(t, err)
	require.NoError(t, cm.AddClock(tbc))
	const ifaceName = "tbc-reset-iface"
	cm.updateClockOffsetMetric(cfgName, string(event.TBC), clock.OffsetSample{
		IFace: ifaceName, Offset: 7,
	}, true)
	labels := prometheus.Labels{
		fromLabel: string(event.TBC), processLabel: string(event.TBC),
		nodeLabel: nodeName, ifaceLabel: alias.GetAlias(ifaceName),
	}
	assert.Equal(t, float64(7), testutil.ToFloat64(offsetMetric.With(labels)))

	cm.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: cfgName, Reset: true})
	assert.False(t, offsetMetric.Delete(labels), "reset should delete the aggregate T-BC series")
}

// SnapshotStatsForTest exposes filtered snapshots only to tests, not production callers.
func SnapshotStatsForTest(m *ClockManager, requests []process.StatsRequest) process.EventStats {
	m.clockManagementMu.Lock()
	defer m.clockManagementMu.Unlock()
	return m.snapshotStats(requests)
}

func TestClockManager_WorstClockState(t *testing.T) {
	tests := []struct {
		name     string
		states   []event.PTPState
		expected event.PTPState
	}{
		{"no clocks", nil, event.PTP_NOTSET},
		{"unset states ignored", []event.PTPState{event.PTP_NOTSET, event.PTP_UNKNOWN}, event.PTP_NOTSET},
		{"locked", []event.PTPState{event.PTP_NOTSET, event.PTP_LOCKED}, event.PTP_LOCKED},
		{"holdover wins", []event.PTPState{event.PTP_LOCKED, event.PTP_HOLDOVER}, event.PTP_HOLDOVER},
		{"freerun wins", []event.PTPState{event.PTP_LOCKED, event.PTP_HOLDOVER, event.PTP_FREERUN}, event.PTP_FREERUN},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cm := &ClockManager{clocks: make(map[string]clock.Clock, len(tt.states))}
			for i, state := range tt.states {
				cm.clocks[fmt.Sprintf("clock-%d", i)] = fixedStateClock{state: state}
			}
			assert.Equal(t, tt.expected, cm.worstClockState())
		})
	}
}

// GetPTPState returns the stored PTP state for source under cfgName.
func (m *ClockManager) GetPTPState(source event.EventSource, cfgName string) event.PTPState {
	clk := m.GetClock(cfgName)
	if clk == nil {
		return event.PTP_UNKNOWN
	}
	d := clk.GetData(source)
	if d == nil {
		return event.PTP_UNKNOWN
	}
	return d.State
}

func TestClockManager_AddHAClock(t *testing.T) {
	cm := Init("test-node", make(chan event.Event), nil, nil, nil, nil)
	th := event.PtpClockThreshold{MaxOffsetThreshold: 100, MinOffsetThreshold: -100}
	bc1, err := clock.NewBC("ptp4l.0.config", false, th)
	require.NoError(t, err)
	bc2, err := clock.NewBC("ptp4l.1.config", false, th)
	require.NoError(t, err)
	ha, err := clock.NewHA("phc2sys.2.config",
		clock.HAMember{Profile: "bc1", Clock: bc1},
		clock.HAMember{Profile: "bc2", Clock: bc2})
	require.NoError(t, err)
	require.NoError(t, cm.AddClock(ha))

	// The HA clock is reachable under its own config (source-selection events) and
	// under each member config (member ptp4l events).
	for _, cfg := range []string{"phc2sys.2.config", "ptp4l.0.config", "ptp4l.1.config"} {
		clk := cm.GetClock(cfg)
		require.NotNil(t, clk, "expected HA clock registered under %s", cfg)
		assert.Equal(t, event.HA, clk.ClockType())
	}
}

func TestClockManager_HAClockClassPerMember(t *testing.T) {
	// Regression: clock_class is keyed per member config, so a composite HA clock
	// must report each member's own class — not the active member's. Previously
	// clockmgr used clk.ClockClass() (the active member), so a freerun member (248)
	// was wrongly reported with the locked active member's class (6).
	clockClassMetric := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Namespace: "openshift", Subsystem: "ptp", Name: "clock_class"},
		[]string{"process", nodeLabel, configLabel})

	evCh := make(chan event.Event, 10)
	cm := Init("test-node", evCh, nil, nil, clockClassMetric, nil)

	th := event.PtpClockThreshold{MaxOffsetThreshold: 100, MinOffsetThreshold: -100}
	bc1, err := clock.NewBC("ptp4l.0.config", false, th)
	require.NoError(t, err)
	bc2, err := clock.NewBC("ptp4l.1.config", false, th)
	require.NoError(t, err)
	ha, err := clock.NewHA("phc2sys.2.config",
		clock.HAMember{Profile: "bc1", Clock: bc1},
		clock.HAMember{Profile: "bc2", Clock: bc2})
	require.NoError(t, err)
	require.NoError(t, cm.AddClock(ha))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cm.ProcessEvents(ctx)

	// Member 1 locks to GM class 6 and becomes the active (phc2sys-selected) source.
	evCh <- event.Event{Source: event.PMC, CfgName: "ptp4l.0.config",
		Data: &event.ParentDSData{ParentDataSet: protocol.ParentDataSet{GrandmasterClockClass: 6}}}
	evCh <- event.Event{Source: event.PTP4l, CfgName: "ptp4l.0.config", IFace: "eth0",
		ClockType: event.BC, Data: &event.OffsetData{Offset: 10}}
	evCh <- event.Event{Source: event.PHC2SYS, CfgName: "phc2sys.2.config", IFace: "eth0",
		Data: &event.SelectedSourceData{IFace: "eth0"}}
	// Member 2 is freerun with class 248.
	evCh <- event.Event{Source: event.PMC, CfgName: "ptp4l.1.config",
		Data: &event.ParentDSData{ParentDataSet: protocol.ParentDataSet{GrandmasterClockClass: 248}}}

	member2Gauge := clockClassMetric.With(prometheus.Labels{
		"process": "ptp4l", nodeLabel: "test-node", configLabel: "ptp4l.1.config"})
	assert.Eventually(t, func() bool {
		return testutil.ToFloat64(member2Gauge) == 248
	}, 2*time.Second, 10*time.Millisecond,
		"member 2 clock_class must be its own (248), not the active member's (6)")

	// Sanity: the active member reports its own class too.
	member1Gauge := clockClassMetric.With(prometheus.Labels{
		"process": "ptp4l", nodeLabel: "test-node", configLabel: "ptp4l.0.config"})
	assert.Equal(t, float64(6), testutil.ToFloat64(member1Gauge))
}

func TestClockManager_GetDataAndPTPState(t *testing.T) {
	cm := Init("test-node", make(chan event.Event), nil, nil, nil, nil)
	oc, err := clock.NewBC(testClockmgrPtp4lConfig, true, event.PtpClockThreshold{})
	require.NoError(t, err)
	err = cm.AddClock(oc)
	require.NoError(t, err)

	d := cm.GetClock("ts2phc.0.config").GetData(event.TS2PHC)
	require.NotNil(t, d)
	assert.Equal(t, event.PTP_UNKNOWN, cm.GetPTPState(event.TS2PHC, "ts2phc.0.config"))

	ev := event.Event{
		Source:  event.TS2PHC,
		CfgName: "ts2phc.0.config",
		IFace:   "eth0",
		Data: &event.OffsetData{
			State:  event.PTP_LOCKED,
			Offset: 100,
		},
	}
	d.AddEvent(ev)
	d.UpdateState()
	assert.Equal(t, event.PTP_LOCKED, cm.GetPTPState(event.TS2PHC, "ts2phc.0.config"))
	assert.Nil(t, cm.GetClock("missing.config"))
	assert.Equal(t, event.PTP_UNKNOWN, cm.GetPTPState(event.TS2PHC, "missing.config"))
}

func TestClockManager_EmitClockClassAndIPCCache(t *testing.T) {
	cache := ipc.NewCache(10)
	cm := Init("test-node", make(chan event.Event), nil, nil, nil, cache)
	assert.Equal(t, cache, cm.ipcCache)
	bc, err := clock.NewBC(testClockmgrPtp4lConfig, false, event.PtpClockThreshold{})
	require.NoError(t, err)
	err = cm.AddClock(bc)
	require.NoError(t, err)

	bc.AddEvent(event.Event{
		Source: event.PMC,
		Data:   &event.ParentDSData{ParentDataSet: protocol.ParentDataSet{GrandmasterClockClass: 6}},
	})
	require.Equal(t, fbprotocol.ClockClass(6), bc.ClockClass())
	for _, msg := range cache.Snapshot() {
		assert.NotEqual(t, ipc.TypeClockClass, msg.Type, "clock class must wait for an interface")
	}
	bc.AddEvent(event.Event{Source: event.PTP4l, IFace: "eth0", Data: &event.OffsetData{Offset: 0}})

	found := false
	for _, msg := range cache.Snapshot() {
		if msg.Type == ipc.TypeClockClass {
			found = true
			assert.Equal(t, "eth0", msg.IFace)
			assert.Equal(t, uint8(6), msg.Values.(ipc.ClockClassValue).ClockClass)
		}
	}
	assert.True(t, found, "clock class IPC should be cached after ParentDS update")
}

func TestClockManager_EmitClockClassAndIPCCach_OC(t *testing.T) {
	cache := ipc.NewCache(10)
	cm := Init("test-node", make(chan event.Event), nil, nil, nil, cache)
	assert.Equal(t, cache, cm.ipcCache)
	bc, err := clock.NewBC(testClockmgrPtp4lConfig, true, event.PtpClockThreshold{})
	require.NoError(t, err)
	err = cm.AddClock(bc)
	require.NoError(t, err)

	bc.AddEvent(event.Event{
		Source: event.PMC,
		Data:   &event.ParentDSData{ParentDataSet: protocol.ParentDataSet{GrandmasterClockClass: 6}},
	})
	require.Equal(t, fbprotocol.ClockClass(255), bc.ClockClass())
	for _, msg := range cache.Snapshot() {
		assert.NotEqual(t, ipc.TypeClockClass, msg.Type, "clock class must wait for an interface")
	}
	bc.AddEvent(event.Event{Source: event.PTP4l, IFace: "eth0", Data: &event.OffsetData{Offset: 0}})

	found := false
	for _, msg := range cache.Snapshot() {
		if msg.Type == ipc.TypeClockClass {
			found = true
			assert.Equal(t, "eth0", msg.IFace)
			assert.Equal(t, uint8(255), msg.Values.(ipc.ClockClassValue).ClockClass)
		}
	}
	assert.True(t, found, "clock class IPC should be cached after ParentDS update")
}

func TestClockManager_SnapshotStatsPrefersMatchingProcess(t *testing.T) {
	cm := Init("test-node", make(chan event.Event), nil, nil, nil, nil)
	bc1, err := clock.NewBC("ptp4l.0.config", true, event.PtpClockThreshold{})
	require.NoError(t, err)
	err = cm.AddClock(bc1)
	require.NoError(t, err)

	ptp4lEv := event.Event{
		Source:  event.PTP4l,
		CfgName: "ptp4l.0.config",
		IFace:   "eth0",
		Data:    &event.OffsetData{State: event.PTP_LOCKED, Offset: 10},
	}
	ts2phcEv := event.Event{
		Source:  event.TS2PHC,
		CfgName: "ts2phc.0.config",
		IFace:   "eth0",
		Data:    &event.OffsetData{State: event.PTP_LOCKED, Offset: 99},
	}
	// AddEvent only records the offset window after the iface already exists.
	cm.GetClock("ptp4l.0.config").GetData(event.PTP4l).AddEvent(ptp4lEv)
	cm.GetClock("ptp4l.0.config").GetData(event.PTP4l).AddEvent(ptp4lEv)
	cm.GetClock("ts2phc.0.config").GetData(event.TS2PHC).AddEvent(ts2phcEv)
	cm.GetClock("ts2phc.0.config").GetData(event.TS2PHC).AddEvent(ts2phcEv)

	stats := SnapshotStatsForTest(cm, []process.StatsRequest{{ClockID: "ptp4l.0.config", Source: event.PTP4l}, {ClockID: "ts2phc.0.config", Source: event.TS2PHC}})
	windows := stats.Windows
	require.NotNil(t, windows["ptp4l.0.config"])
	require.NotNil(t, windows["ts2phc.0.config"])
	assert.Equal(t, float64(10), windows["ptp4l.0.config"][event.PTP4l].LastInserted())
	assert.Equal(t, float64(99), windows["ts2phc.0.config"][event.TS2PHC].LastInserted())
	assert.Nil(t, windows["missing.config"])
}

func TestClockManager_PHC2SYS_ReturnedViaProcessData(t *testing.T) {
	cm := Init("test-node", make(chan event.Event), nil, nil, nil, nil)
	clk, err := clock.NewBC("ptp4l.0.config", true, event.PtpClockThreshold{})
	require.NoError(t, err)
	err = cm.AddClock(clk)
	require.NoError(t, err)

	phc2sysEv1 := event.Event{
		Source:  event.PHC2SYS,
		CfgName: "ptp4l.0.config",
		IFace:   "eth0",
		Data: &event.OffsetData{
			State:  event.PTP_LOCKED,
			Offset: 1234,
		},
	}
	phc2sysEv2 := event.Event{
		Source:  event.PHC2SYS,
		CfgName: "ptp4l.0.config",
		IFace:   "eth0",
		Data: &event.OffsetData{
			State:  event.PTP_LOCKED,
			Offset: 5678,
		},
	}

	cm.handleOSClockEvent(phc2sysEv1)
	cm.handleOSClockEvent(phc2sysEv2)

	dataList := clk.ProcessData()
	require.NotEmpty(t, dataList)

	var phc2sysData *event.Data
	for _, d := range dataList {
		if d.ProcessName == event.PHC2SYS {
			phc2sysData = d
			break
		}
	}
	require.NotNil(t, phc2sysData, "ProcessData from clock must include PHC2SYS data")
	offset, ok := phc2sysData.LatestOffset()
	require.True(t, ok)
	assert.Equal(t, float64(5678), offset)
	assert.Nil(t, phc2sysData.Window)
	assert.Equal(t, event.PTP_LOCKED, phc2sysData.State)
}

func TestClockManager_PHC2SYS_ProcessEventsLoop(t *testing.T) {
	evCh := make(chan event.Event, 10)
	cm := Init("test-node", evCh, nil, nil, nil, nil)
	oc, err := clock.NewBC("ptp4l.0.config", true, event.PtpClockThreshold{})
	require.NoError(t, err)
	err = cm.AddClock(oc)
	require.NoError(t, err)

	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cm.ProcessEvents(ctx)

	// Every sample updates the latest offset without retaining a history.
	for _, offset := range []int64{100, 200, 300} {
		evCh <- event.Event{
			Source:  event.PHC2SYS,
			CfgName: "ptp4l.0.config",
			IFace:   "eth0",
			Data: &event.OffsetData{
				State:  event.PTP_LOCKED,
				Offset: offset,
			},
		}
	}

	assert.Eventually(t, func() bool {
		cm.clockManagementMu.Lock()
		defer cm.clockManagementMu.Unlock()
		for _, d := range oc.ProcessData() {
			offset, ok := d.LatestOffset()
			if d.ProcessName == event.PHC2SYS && ok && offset == 300 {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond, "PHC2SYS event should be processed and reflected in clock ProcessData")
}

func TestClockManager_PHC2SYS_SharedAcrossMultipleClocks(t *testing.T) {
	cm := Init("test-node", make(chan event.Event), nil, nil, nil, nil)

	clk1, err := clock.NewBC("ptp4l.0.config", true, event.PtpClockThreshold{})
	require.NoError(t, err)
	err = cm.AddClock(clk1)
	require.NoError(t, err)

	clk2, err := clock.NewBC("ptp4l.1.config", true, event.PtpClockThreshold{})
	require.NoError(t, err)
	err = cm.AddClock(clk2)
	require.NoError(t, err)

	clk3, err := clock.NewBC("ptp4l.2.config", true, event.PtpClockThreshold{})
	require.NoError(t, err)
	err = cm.AddClock(clk3)
	require.NoError(t, err)

	// Send PHC2SYS offset event
	for _, offset := range []int64{500, 1500} {
		cm.handleOSClockEvent(event.Event{
			Source:  event.PHC2SYS,
			CfgName: "ptp4l.0.config",
			IFace:   "eth0",
			Data: &event.OffsetData{
				State:  event.PTP_LOCKED,
				Offset: offset,
			},
		})
	}

	// Verify all clocks receive the shared PHC2SYS data via their ProcessData()
	for _, clk := range []clock.Clock{clk1, clk2, clk3} {
		var foundPHC2SYS bool
		for _, d := range clk.ProcessData() {
			if d.ProcessName == event.PHC2SYS {
				foundPHC2SYS = true
				offset, ok := d.LatestOffset()
				require.True(t, ok)
				assert.Equal(t, float64(1500), offset)
				assert.Nil(t, d.Window)
				assert.Equal(t, event.PTP_LOCKED, d.State)
			}
		}
		assert.True(t, foundPHC2SYS, "clock %s should contain PHC2SYS in ProcessData()", clk.ConfigName())
	}
}

func TestClockManager_PHC2SYS_SnapshotStatsWithoutWindow(t *testing.T) {
	cm := Init("test-node", make(chan event.Event), nil, nil, nil, nil)
	clk, err := clock.NewBC("ptp4l.0.config", true, event.PtpClockThreshold{})
	require.NoError(t, err)
	err = cm.AddClock(clk)
	require.NoError(t, err)

	for _, offset := range []int64{25, 50} {
		cm.handleOSClockEvent(event.Event{
			Source:  event.PHC2SYS,
			CfgName: "ptp4l.0.config",
			IFace:   "eth0",
			Data: &event.OffsetData{
				State:  event.PTP_LOCKED,
				Offset: offset,
			},
		})
	}

	// Source state is available to conditions, but there is no offset window.
	requests := []process.StatsRequest{
		{ClockID: "ptp4l.0.config", Source: event.PHC2SYS},
	}
	stats := SnapshotStatsForTest(cm, requests)
	assert.Equal(t, event.PTP_LOCKED, stats.States["ptp4l.0.config"][event.PHC2SYS])
	assert.Nil(t, stats.Windows["ptp4l.0.config"][event.PHC2SYS])

	// Also verify directly from ProcessData
	var phc2sysData *event.Data
	for _, d := range clk.ProcessData() {
		if d.ProcessName == event.PHC2SYS {
			phc2sysData = d
			break
		}
	}
	require.NotNil(t, phc2sysData)
	assert.Nil(t, phc2sysData.Window)
	offset, ok := phc2sysData.LatestOffset()
	require.True(t, ok)
	assert.Equal(t, float64(50), offset)
}

func TestClockManager_PHC2SYS_RemoveAllClocksResetsData(t *testing.T) {
	cm := Init("test-node", make(chan event.Event), nil, nil, nil, nil)
	clk, err := clock.NewBC("ptp4l.1.config", true, event.PtpClockThreshold{})
	require.NoError(t, err)
	err = cm.AddClock(clk)
	require.NoError(t, err)

	for _, offset := range []int64{100, 200} {
		cm.handleOSClockEvent(event.Event{
			Source:  event.PHC2SYS,
			CfgName: "ptp4l.0.config",
			IFace:   "eth0",
			Data: &event.OffsetData{
				State:  event.PTP_LOCKED,
				Offset: offset,
			},
		})
	}

	// Verify data is present
	require.NotEmpty(t, clk.ProcessData())

	// Reset via RemoveAllClocks
	cm.RemoveAllClocks()

	// Re-add clock and verify ProcessData has no stale PHC2SYS data
	newClk, err := clock.NewBC("ptp4l.1.config", true, event.PtpClockThreshold{})
	require.NoError(t, err)
	err = cm.AddClock(newClk)
	require.NoError(t, err)

	for _, d := range newClk.ProcessData() {
		assert.NotEqual(t, event.PHC2SYS, d.ProcessName, "stale PHC2SYS data must be cleared on Reset")
	}
}

func TestConvertToFloat(t *testing.T) {
	got, ok := convertToFloat(int64(6))
	require.True(t, ok)
	assert.Equal(t, 6.0, got)

	got, ok = convertToFloat(1.5)
	require.True(t, ok)
	assert.Equal(t, 1.5, got)

	got, ok = convertToFloat(true)
	require.True(t, ok)
	assert.Equal(t, 1.0, got)

	got, ok = convertToFloat(false)
	require.True(t, ok)
	assert.Equal(t, 0.0, got)

	_, ok = convertToFloat("true")
	assert.False(t, ok)
}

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
