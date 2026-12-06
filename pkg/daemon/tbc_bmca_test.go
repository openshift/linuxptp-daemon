package daemon

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/alias"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clockmgr"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/hardwareconfig"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	ptpv2alpha1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func lockedBMCAProcess(t *testing.T) (*ptpProcess, *clockmgr.ClockManager, func() []bool) {
	t.Helper()
	p, cm := newSourceTestProcess(t)
	var mu sync.Mutex
	var actions []bool
	p.pm = sourceInputPlugin(func(enabled bool) error {
		mu.Lock()
		defer mu.Unlock()
		actions = append(actions, enabled)
		return nil
	})
	readActions := func() []bool {
		mu.Lock()
		defer mu.Unlock()
		return append([]bool(nil), actions...)
	}
	p.processOutput(sourceLine("port 1 (tr0): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED"))
	p.processOutput(sourceLine("master offset -11 s2 freq 1 path delay 80"))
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
	require.Equal(t, []bool{false, true}, readActions())
	return p, cm, readActions
}

func TestTBCHitlessBMCAFailover(t *testing.T) {
	p, cm, actions := lockedBMCAProcess(t)
	p.processOutput(sourceLine("port 2 (tr1): LISTENING to PASSIVE on RS_PASSIVE"))
	for _, line := range []string{
		"port 1 (tr0): SLAVE to FAULTY on FAULT_DETECTED (FT_UNSPECIFIED)",
		"port 1 (tr0): link down",
		"selected best master clock 40a6b7.fffe.821f4d",
		"port 2 (tr1): PASSIVE to UNCALIBRATED on RS_SLAVE",
		"master offset -15 s2 freq -2 path delay 81",
		"port 2 (tr1): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED",
		"master offset -12 s2 freq 0 path delay 81",
		"port 1 (tr0): FAULTY to LISTENING on INIT_COMPLETE",
		"port 1 (tr0): LISTENING to UNCALIBRATED on RS_SLAVE",
		"selected best master clock 40a6b7.fffe.821f4e",
		"port 2 (tr1): SLAVE to PASSIVE on RS_PASSIVE",
		"port 1 (tr0): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED",
		"master offset -10 s2 freq 0 path delay 81",
	} {
		p.processOutput(sourceLine(line))
		stats := qualificationSnapshot(t, p, cm)
		require.Equal(t, event.PTP_LOCKED, stats.ClockStates[sourceTestConfig], line)
		require.True(t, stats.SourceQualified[sourceTestConfig], "qualification must be preserved: %s", line)
		require.Equal(t, []bool{false, true}, actions(), "the input must not be reconfigured: %s", line)
		switch line {
		case "port 1 (tr0): SLAVE to FAULTY on FAULT_DETECTED (FT_UNSPECIFIED)":
			require.Equal(t, float64(FAULTY), testutil.ToFloat64(InterfaceRole.WithLabelValues(event.Ptp4lProcessName, NodeName, "tr0")))
			require.Equal(t, float64(-11), testutil.ToFloat64(Offset.WithLabelValues(parserconstants.Master, event.Ptp4lProcessName, NodeName, alias.GetAlias("tr0"))))
			require.Equal(t, "tr0", slaveIface.get(sourceTestConfig))
		case "port 2 (tr1): PASSIVE to UNCALIBRATED on RS_SLAVE":
			require.Equal(t, float64(LISTENING), testutil.ToFloat64(InterfaceRole.WithLabelValues(event.Ptp4lProcessName, NodeName, "tr1")))
		case "port 2 (tr1): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED":
			require.Equal(t, float64(SLAVE), testutil.ToFloat64(InterfaceRole.WithLabelValues(event.Ptp4lProcessName, NodeName, "tr1")))
			source, exists := cm.SourceQualification(sourceTestConfig)
			require.True(t, exists)
			require.Equal(t, "tr1", source.IFace)
		case "port 2 (tr1): SLAVE to PASSIVE on RS_PASSIVE":
			require.Equal(t, float64(PASSIVE), testutil.ToFloat64(InterfaceRole.WithLabelValues(event.Ptp4lProcessName, NodeName, "tr1")))
		case "port 1 (tr0): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED":
			require.Equal(t, float64(SLAVE), testutil.ToFloat64(InterfaceRole.WithLabelValues(event.Ptp4lProcessName, NodeName, "tr0")))
		}
	}
	stats := qualificationSnapshot(t, p, cm)
	require.True(t, stats.SourceQualified[sourceTestConfig])
	source, exists := cm.SourceQualification(sourceTestConfig)
	require.True(t, exists)
	require.Equal(t, "tr0", source.IFace)
}

func TestTBCIgnoresNonUpstreamPortSelection(t *testing.T) {
	p, cm, actions := lockedBMCAProcess(t)
	p.ifaces = append(p.ifaces, config.Iface{Name: "tr10"})
	p.processOutput(sourceLine("port 3 (tr10): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED"))
	stats := qualificationSnapshot(t, p, cm)
	require.Equal(t, event.PTP_LOCKED, stats.ClockStates[sourceTestConfig])
	require.True(t, stats.SourceQualified[sourceTestConfig])
	source, exists := cm.SourceQualification(sourceTestConfig)
	require.True(t, exists)
	require.Equal(t, "tr0", source.IFace)
	require.Equal(t, "tr0", p.tBCAttributes.activePort)
	require.Equal(t, "tr0", slaveIface.get(sourceTestConfig))
	require.Equal(t, []bool{false, true}, actions())
}

func TestTBCLocalBMCASelectionEntersHoldover(t *testing.T) {
	p, cm, actions := lockedBMCAProcess(t)
	p.processOutput(sourceLine("selected best master clock 40a6b7.fffe.821f4d"))
	require.Equal(t, event.PTP_LOCKED, qualificationSnapshot(t, p, cm).ClockStates[sourceTestConfig])

	p.processOutput(sourceLine("selected local clock b4e9b8.fffe.5ec390 as best master"))
	stats := qualificationSnapshot(t, p, cm)
	require.Equal(t, event.PTP_HOLDOVER, stats.ClockStates[sourceTestConfig])
	require.False(t, stats.SourceQualified[sourceTestConfig])
	require.Equal(t, []bool{false, true, false}, actions())
	require.Empty(t, slaveIface.get(sourceTestConfig))
	p.processOutput(sourceLine("selected local clock b4e9b8.fffe.5ec390 as best master"))
	qualificationSnapshot(t, p, cm)
	require.Equal(t, []bool{false, true, false}, actions())

	// A stale servo sample cannot recover without a newly selected port.
	p.processOutput(sourceLine("master offset -11 s2 freq 1 path delay 80"))
	require.False(t, qualificationSnapshot(t, p, cm).SourceQualified[sourceTestConfig])
	p.processOutput(sourceLine("port 2 (tr1): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED"))
	p.processOutput(sourceLine("master offset 5 s1 freq 1 path delay 80"))
	stats = qualificationSnapshot(t, p, cm)
	require.False(t, stats.SourceQualified[sourceTestConfig])
	require.Equal(t, event.PTP_HOLDOVER, stats.ClockStates[sourceTestConfig])
	p.processOutput(sourceLine("master offset 101 s2 freq 1 path delay 80"))
	require.False(t, qualificationSnapshot(t, p, cm).SourceQualified[sourceTestConfig])
	p.processOutput(sourceLine("master offset 5 s2 freq 1 path delay 80"))
	require.True(t, qualificationSnapshot(t, p, cm).SourceQualified[sourceTestConfig])
	for i := 0; i <= event.WindowSize; i++ {
		cm.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: sourceTestConfig, IFace: "tr1", Time: time.Now().UnixMilli(),
			Data: &event.OffsetData{Offset: 5}})
	}
	require.Equal(t, event.PTP_LOCKED, qualificationSnapshot(t, p, cm).ClockStates[sourceTestConfig])
	require.Equal(t, []bool{false, true, false, true}, actions())
}

func TestTBCLocalClockSelectionIsScopedToTR(t *testing.T) {
	p, cm, actions := lockedBMCAProcess(t)
	tt := &ptpProcess{
		ExecProcess: ExecProcess{name: event.Ptp4lProcessName, configName: "ptp4l.1.config", messageTag: "[ptp4l.1.config:5]", eventCh: make(chan event.Event, 1)},
		nodeProfile: &ptpv1.PtpProfile{PtpSettings: map[string]string{"clockType": TBC, "controllingProfile": "tr"}},
		clockType:   event.TBC, logParser: parser.NewPTP4LExtractor(), pm: p.pm,
	}
	tt.processOutput("ptp4l[1.123]: [ptp4l.1.config:5] selected local clock b4e9b8.fffe.5ec390 as best master")
	require.Equal(t, event.PTP_LOCKED, qualificationSnapshot(t, p, cm).ClockStates[sourceTestConfig])
	require.Equal(t, []bool{false, true}, actions())
	require.Empty(t, tt.eventCh)
}

func TestTBCLocalClockAtStartupDoesNotEnterHoldover(t *testing.T) {
	p, cm := newSourceTestProcess(t)
	p.processOutput(sourceLine("selected local clock b4e9b8.fffe.5ec390 as best master"))
	stats := qualificationSnapshot(t, p, cm)
	require.False(t, stats.SourceQualified[sourceTestConfig])
	require.NotEqual(t, event.PTP_HOLDOVER, stats.ClockStates[sourceTestConfig])
}

func TestTBCHardwareConfigFollowsBMCA(t *testing.T) {
	pin := filepath.Join(t.TempDir(), "pin")
	hardwareconfig.SetPtpDeviceResolver(func(string) ([]string, error) { return []string{pin}, nil })
	hardwareconfig.SetDpllPinsGetter(hardwareconfig.CreateMockDpllPinsGetter(nil, nil))
	t.Cleanup(hardwareconfig.ResetPtpDeviceResolver)
	t.Cleanup(hardwareconfig.ResetDpllPinsGetter)
	hcm := hardwareconfig.NewHardwareConfigManager(nil, "", nil)
	condition := func(name string, function ptpv2alpha1.PTPPinFunction, channel int64) ptpv2alpha1.Condition {
		return ptpv2alpha1.Condition{Name: name, Triggers: []ptpv2alpha1.SourceState{{SourceName: "PTP", ConditionType: name}},
			DesiredStates: []ptpv2alpha1.DesiredState{{PTPPin: &ptpv2alpha1.PTPPinDesiredState{
				Name: "pin", SourceName: "PTP", Func: function, Chan: channel,
			}}}}
	}
	hw := ptpv2alpha1.HardwareConfig{ObjectMeta: metav1.ObjectMeta{Name: "source-test"}, Spec: ptpv2alpha1.HardwareConfigSpec{
		RelatedPtpProfileName: "source-test", Profile: ptpv2alpha1.HardwareProfile{ClockChain: &ptpv2alpha1.ClockChain{
			Behavior: &ptpv2alpha1.Behavior{
				Sources: []ptpv2alpha1.SourceConfig{{Name: "PTP", SourceType: "ptpTimeReceiver", Subsystem: "leader", PTPTimeReceivers: []string{"tr0", "tr1"}}},
				Conditions: []ptpv2alpha1.Condition{
					condition(hardwareconfig.ConditionTypeLocked, ptpv2alpha1.PTPPinFunctionTX, 1),
					condition(hardwareconfig.ConditionTypeLost, ptpv2alpha1.PTPPinFunctionDisabled, 0),
				},
			},
			Structure: []ptpv2alpha1.Subsystem{{Name: "leader", Ethernet: []ptpv2alpha1.Ethernet{{Ports: []string{"eno5", "tr0", "tr1"}}}}},
		}},
	}}
	require.NoError(t, hcm.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw}))

	p, cm := newSourceTestProcess(t)
	p.nodeProfile.Name = utils.ToPtr("tbc_source-test")
	p.dn.hardwareConfigManager = hcm
	ctx := p.sourceQualification.ctx
	policy, err := resolveSourceQualificationPolicy(p.nodeProfile)
	require.NoError(t, err)
	require.NoError(t, p.configureSourceQualification(policy))
	p.sourceQualification.start(ctx, p.sourceQualification.generation)
	require.True(t, p.sourceQualification.hasHardware)
	p.processOutput(sourceLine("port 1 (tr0): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED"))
	p.processOutput(sourceLine("master offset -11 s2 freq 1 path delay 80"))
	require.True(t, qualificationSnapshot(t, p, cm).SourceQualified[sourceTestConfig])
	readPin := func() string {
		data, readErr := os.ReadFile(pin)
		require.NoError(t, readErr)
		return string(data)
	}
	require.Equal(t, "2 1", readPin())
	for _, line := range []string{
		"port 1 (tr0): SLAVE to FAULTY on FAULT_DETECTED (FT_UNSPECIFIED)",
		"selected best master clock 40a6b7.fffe.821f4d",
		"port 2 (tr1): PASSIVE to UNCALIBRATED on RS_SLAVE",
		"port 2 (tr1): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED",
	} {
		p.processOutput(sourceLine(line))
		require.True(t, qualificationSnapshot(t, p, cm).SourceQualified[sourceTestConfig], line)
		require.Equal(t, "2 1", readPin(), line)
	}
	p.processOutput(sourceLine("selected local clock b4e9b8.fffe.5ec390 as best master"))
	require.False(t, qualificationSnapshot(t, p, cm).SourceQualified[sourceTestConfig])
	require.Equal(t, "0 0", readPin())
}
