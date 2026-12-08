package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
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
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	"github.com/stretchr/testify/require"
)

func TestSourceQualificationPolicy(t *testing.T) {
	// Cover omitted settings, partial overrides, invalid values, and profiles
	// that do not own an upstream qualification policy.
	t.Parallel()
	for _, tc := range []struct {
		name       string
		profile    string
		applicable bool
		want       utils.QualificationConfig
		wantErr    bool
	}{
		{name: "omitted thresholds use defaults", profile: `{"ptpSettings":{"clockType":"T-BC"}}`, applicable: true,
			want: utils.QualificationConfig{QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 5, DisqualifiedSamples: 5}},
		{name: "explicit false selects offset mode", profile: `{"ptpSettings":{"clockType":"T-BC"},"ptpClockThreshold":{"ptpSourceUseS3":false}}`, applicable: true,
			want: utils.QualificationConfig{QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 5, DisqualifiedSamples: 5}},
		{name: "non TBC", profile: `{"ptpClockThreshold":{"ptpSourceQualifiedSamples":1}}`},
		{name: "controlled TT", profile: `{"ptpSettings":{"clockType":"T-BC","controllingProfile":"tr"},"ptpClockThreshold":{"ptpSourceQualifiedSamples":0}}`},
		{name: "HA system clock", profile: `{"ptpSettings":{"clockType":"T-BC","haProfiles":"member0,member1"}}`},
		{name: "max offset fallback without source settings", profile: `{"ptpSettings":{"clockType":"T-BC"},"ptpClockThreshold":{"maxOffsetThreshold":250}}`, applicable: true,
			want: utils.QualificationConfig{QualifiedThreshold: 250, DisqualifiedThreshold: 250, QualifiedSamples: 5, DisqualifiedSamples: 5}},
		{name: "in sync fallback without thresholds", profile: `{"ptpSettings":{"clockType":"T-BC","inSyncConditionThreshold":"500"}}`, applicable: true,
			want: utils.QualificationConfig{QualifiedThreshold: 500, DisqualifiedThreshold: 500, QualifiedSamples: 5, DisqualifiedSamples: 5}},
		{name: "leading zero in sync fallback is decimal", profile: `{"ptpSettings":{"clockType":"T-BC","inSyncConditionThreshold":"0100"}}`, applicable: true,
			want: utils.QualificationConfig{QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 5, DisqualifiedSamples: 5}},
		{name: "defaults", profile: `{"ptpSettings":{"clockType":"T-BC"},"ptpClockThreshold":{"ptpSourceQualifiedSamples":2}}`, applicable: true,
			want: utils.QualificationConfig{QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 2, DisqualifiedSamples: 5}},
		{name: "in sync migration fallback", profile: `{"ptpSettings":{"clockType":"T-BC","inSyncConditionThreshold":"500"},"ptpClockThreshold":{"ptpSourceQualifiedSamples":1}}`, applicable: true,
			want: utils.QualificationConfig{QualifiedThreshold: 500, DisqualifiedThreshold: 500, QualifiedSamples: 1, DisqualifiedSamples: 5}},
		{name: "partial pair", profile: `{"ptpSettings":{"clockType":"T-BC"},"ptpClockThreshold":{"maxOffsetThreshold":200,"ptpSourceQualifiedThreshold":50}}`, applicable: true,
			want: utils.QualificationConfig{QualifiedThreshold: 50, DisqualifiedThreshold: 200, QualifiedSamples: 5, DisqualifiedSamples: 5}},
		{name: "invalid resolved pair", profile: `{"ptpSettings":{"clockType":"T-BC"},"ptpClockThreshold":{"ptpSourceQualifiedThreshold":500}}`, wantErr: true},
		{name: "explicit source values independent of invalid InSync", profile: `{"ptpSettings":{"clockType":"T-BC","inSyncConditionThreshold":"invalid"},"ptpClockThreshold":{"ptpSourceQualifiedThreshold":20,"ptpSourceDisqualifiedThreshold":40,"ptpSourceQualifiedSamples":2,"ptpSourceDisqualifiedSamples":3}}`, applicable: true,
			want: utils.QualificationConfig{QualifiedThreshold: 20, DisqualifiedThreshold: 40, QualifiedSamples: 2, DisqualifiedSamples: 3}},
		{name: "S3 mode", profile: `{"ptpSettings":{"clockType":"T-BC"},"ptpClockThreshold":{"ptpSourceUseS3":true}}`, applicable: true,
			want: utils.QualificationConfig{UseS3: true, QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 5, DisqualifiedSamples: 5}},
		{name: "NTP fallback", profile: `{"ptpSettings":{"clockType":"T-BC"},"plugins":{"ntpfailover":{"gnssFailover":true}},"ptpClockThreshold":{"ptpSourceUseS3":true}}`, applicable: true,
			want: utils.QualificationConfig{UseS3: true, QualifiedThreshold: 1000, DisqualifiedThreshold: 1000, QualifiedSamples: 5, DisqualifiedSamples: 5}},
		{name: "NTP fallback without thresholds", profile: `{"ptpSettings":{"clockType":"T-BC"},"plugins":{"ntpfailover":{"gnssFailover":true}}}`, applicable: true,
			want: utils.QualificationConfig{QualifiedThreshold: 1000, DisqualifiedThreshold: 1000, QualifiedSamples: 5, DisqualifiedSamples: 5}},
		{name: "zero threshold", profile: `{"ptpSettings":{"clockType":"T-BC"},"ptpClockThreshold":{"ptpSourceQualifiedThreshold":0}}`, wantErr: true},
		{name: "negative count", profile: `{"ptpSettings":{"clockType":"T-BC"},"ptpClockThreshold":{"ptpSourceDisqualifiedSamples":-1}}`, wantErr: true},
		{name: "invalid fallback", profile: `{"ptpSettings":{"clockType":"T-BC","inSyncConditionThreshold":"NaN"},"ptpClockThreshold":{"ptpSourceQualifiedSamples":1}}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var p ptpv1.PtpProfile
			require.NoError(t, json.Unmarshal([]byte(tc.profile), &p))
			policy, err := resolveSourceQualificationPolicy(&p)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.applicable, policy.applicable)
			if tc.applicable {
				require.Equal(t, tc.want, policy.config)
			}
		})
	}
}

func TestSourceQualificationFreshSamplesAndHardware(t *testing.T) {
	// Both offset and S3 policies require a selected port; switching ports
	// preserves qualification until the timing source is actually lost.
	t.Parallel()
	for _, useS3 := range []bool{false, true} {
		name := "offset"
		if useS3 {
			name = "s3"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var actions []bool
			p := &ptpProcess{
				ExecProcess:   ExecProcess{name: event.Ptp4lProcessName, configName: "ptp4l.0.config", eventCh: make(chan event.Event, 20)},
				nodeProfile:   &ptpv1.PtpProfile{},
				tBCAttributes: tBCProcessAttributes{trIfaceNames: []string{"tr0", "tr1"}},
				pm:            sourceInputPlugin(func(v bool) error { actions = append(actions, v); return nil }),
			}
			cm := attachQualificationClock(t, p, utils.QualificationConfig{UseS3: useS3, QualifiedThreshold: 100, DisqualifiedThreshold: 200, QualifiedSamples: 2, DisqualifiedSamples: 1})
			qualified := func() bool {
				qualificationSnapshot(t, p, cm)
				result, exists := cm.SourceQualification(p.configName)
				return exists && result.Qualified
			}
			metric := &parser.Metrics{Iface: "master", Offset: 10, ServoState: "s3"}
			p.forwardSourceData(metric, nil)
			require.False(t, qualified(), "no active valid source yet")
			p.forwardSourceData(nil, &parser.PTPEvent{Iface: "tr0", Role: parserconstants.PortRoleSlave})
			p.forwardSourceData(metric, nil)
			p.forwardSourceData(nil, nil) // unrelated line is not another sample
			if !useS3 {
				require.False(t, qualified())
			}
			p.forwardSourceData(metric, nil)
			require.True(t, qualified())
			require.Equal(t, []bool{false, true}, actions)
			p.forwardSourceData(metric, nil)
			qualificationSnapshot(t, p, cm)
			require.Len(t, actions, 2, "no repeated pin application on unchanged readiness")
			p.forwardSourceData(nil, &parser.PTPEvent{Iface: "tr0", Role: parserconstants.PortRoleUnknown})
			require.True(t, qualified(), "unknown port diagnostics are not role-loss events")
			metric.ServoState = "s2"
			metric.Offset = 201
			p.forwardSourceData(metric, nil)
			require.False(t, qualified())
			metric.ServoState = "s3"
			metric.Offset = 10
			p.forwardSourceData(metric, nil)
			p.forwardSourceData(metric, nil)
			require.True(t, qualified(), "servo degradation is not port loss; no extra aggregate InSync prerequisite")
			p.forwardSourceData(nil, &parser.PTPEvent{Iface: "tr1", Role: parserconstants.PortRoleSlave})
			require.True(t, qualified(), "a hitless switch must preserve qualification")
			wrongPort := *metric
			wrongPort.Iface = "tr0"
			p.forwardSourceData(&wrongPort, nil)
			require.True(t, qualified())
			p.forwardSourceData(nil, &parser.PTPEvent{Iface: "tr1", Role: parserconstants.PortRoleMaster})
			require.True(t, qualified())
			p.observeSource("", &event.PTPSourceObservation{SourceLost: true})
			require.False(t, qualified())
		})
	}
}

func TestSourceQualificationHardwareFailure(t *testing.T) {
	// A failed enable must not change qualification or be retried on unchanged
	// samples. A later loss and recovery are new transitions with new actions.
	t.Parallel()
	failEnable := true
	var actions []bool
	var actionMu sync.Mutex
	p := &ptpProcess{ExecProcess: ExecProcess{name: event.Ptp4lProcessName, configName: "ptp4l.0.config", eventCh: make(chan event.Event, 10)}, nodeProfile: &ptpv1.PtpProfile{},
		tBCAttributes: tBCProcessAttributes{activePort: "tr0", trIfaceNames: []string{"tr0"}},
		pm: sourceInputPlugin(func(qualified bool) error {
			// The action worker and test share the recorded actions and failure switch.
			actionMu.Lock()
			defer actionMu.Unlock()
			actions = append(actions, qualified)
			if qualified && failEnable {
				return errors.New("pin update failed")
			}
			return nil
		}),
	}
	cm := attachQualificationClock(t, p, utils.QualificationConfig{QualifiedThreshold: 100, DisqualifiedThreshold: 200, QualifiedSamples: 1, DisqualifiedSamples: 1})
	p.forwardSourceData(nil, &parser.PTPEvent{Iface: "tr0", Role: parserconstants.PortRoleSlave})
	p.forwardSourceData(&parser.Metrics{Iface: "tr0", Offset: 10, ServoState: "s2"}, nil)
	qualificationSnapshot(t, p, cm)
	result, exists := cm.SourceQualification(p.configName)
	require.True(t, exists && result.Qualified, "hardware failure must not hide source facts")
	// The test and action worker share the recorded actions and failure switch.
	actionMu.Lock()
	attempts := append([]bool(nil), actions...)
	failEnable = false
	actionMu.Unlock()
	require.Equal(t, []bool{false, true}, attempts)
	p.forwardSourceData(&parser.Metrics{Iface: "tr0", Offset: 10, ServoState: "s2"}, nil)
	qualificationSnapshot(t, p, cm)
	// The test and action worker share the recorded actions.
	actionMu.Lock()
	attempts = append([]bool(nil), actions...)
	actionMu.Unlock()
	require.Equal(t, []bool{false, true}, attempts, "unchanged samples must not retry a failed action")
	p.observeSource("", &event.PTPSourceObservation{SourceLost: true})
	p.forwardSourceData(nil, &parser.PTPEvent{Iface: "tr0", Role: parserconstants.PortRoleSlave})
	p.forwardSourceData(&parser.Metrics{Iface: "tr0", Offset: 10, ServoState: "s2"}, nil)
	qualificationSnapshot(t, p, cm)
	// The test and action worker share the recorded actions.
	actionMu.Lock()
	attempts = append([]bool(nil), actions...)
	actionMu.Unlock()
	require.Equal(t, []bool{false, true, false, true}, attempts)
}

func TestSourceQualificationRejectsInvalidProfileWithoutPanic(t *testing.T) {
	t.Parallel()
	p := &ptpv1.PtpProfile{Name: utils.ToPtr("invalid"), Ptp4lOpts: utils.ToPtr("-2 -m"), PtpSettings: map[string]string{"clockType": TBC},
		PtpClockThreshold: &ptpv1.PtpClockThreshold{PtpSourceQualifiedThreshold: utils.ToPtr(int64(0))}}
	dn := &Daemon{}
	var err error
	require.NotPanics(t, func() {
		err = dn.createProcesses(0, p, &ProfileTopology{}, event.TBC, "leading", []string{"tr0"})
	})
	require.Error(t, err)
}

func TestSourceQualificationDoesNotUseUnrelatedHAGroup(t *testing.T) {
	t.Parallel()
	p := &ptpv1.PtpProfile{Name: utils.ToPtr("standalone"), Phc2sysOpts: utils.ToPtr("-a -r"), PtpSettings: map[string]string{"clockType": TBC},
		PtpClockThreshold: &ptpv1.PtpClockThreshold{PtpSourceQualifiedSamples: utils.ToPtr(int64(1))}}
	env := ptpProcessEnv{runID: 3, nodeProfile: p, clockType: event.TBC, topology: &ProfileTopology{
		haProfile: "ha", haMembers: []string{"member0", "member1"}, profileRunID: map[string]int{"member0": 0, "member1": 1},
	}}
	cond := phc2sysOffsetStartCondition(env).(process.StateAwareCondition)
	require.False(t, cond.MetByCurrentState(nil, nil, process.EventStats{SourceQualified: map[string]bool{"ptp4l.0.config": true}}))
	require.True(t, cond.MetByCurrentState(nil, nil, process.EventStats{SourceQualified: map[string]bool{"ptp4l.3.config": true}}))
	ts := ts2phcConditionsForTBC(&ptpProcess{}, env)[process.ActionStart].(process.StateAwareCondition)
	stats := process.EventStats{SourceQualified: map[string]bool{"ptp4l.3.config": true}, States: map[string]map[event.EventSource]event.PTPState{
		"ptp4l.3.config": {event.PHC2SYS: event.PTP_LOCKED},
	}}
	require.True(t, ts.MetByCurrentState(nil, nil, stats), "normal phc2sys still reports under its ptp4l tag even with another HA group present")
}

func TestQualifiedStartupRetainsPhc2sysLock(t *testing.T) {
	// A TR profile with phc2sys starts ts2phc only after both source
	// qualification and the separately evaluated OS-clock lock are present.
	t.Parallel()
	profile := &ptpv1.PtpProfile{Name: utils.ToPtr("test"), PtpSettings: map[string]string{"clockType": TBC}, Phc2sysOpts: utils.ToPtr("-a -r"),
		PtpClockThreshold: &ptpv1.PtpClockThreshold{PtpSourceQualifiedSamples: utils.ToPtr(int64(2))}}
	env := ptpProcessEnv{nodeProfile: profile, clockType: event.TBC, topology: &ProfileTopology{}}
	p := &ptpProcess{}
	cond := ts2phcConditionsForTBC(p, env)[process.ActionStart].(process.StateAwareCondition)
	stats := process.EventStats{SourceQualified: map[string]bool{"ptp4l.0.config": true}, States: map[string]map[event.EventSource]event.PTPState{}}
	require.False(t, cond.MetByCurrentState(p, func(string, string) bool { return true }, stats))
	stats.States["ptp4l.0.config"] = map[event.EventSource]event.PTPState{event.PHC2SYS: event.PTP_LOCKED}
	require.True(t, cond.MetByCurrentState(p, nil, stats))
	stats.SourceQualified["ptp4l.0.config"] = false
	require.False(t, cond.MetByCurrentState(p, nil, stats))
	phc := phc2sysOffsetStartCondition(env).(process.StateAwareCondition)
	require.False(t, phc.MetByCurrentState(p, nil, stats))
	stats.SourceQualified["ptp4l.0.config"] = true
	require.True(t, phc.MetByCurrentState(p, nil, stats), "aggregate InSync is not a startup condition")
}

func TestSourceQualificationDefaultConditions(t *testing.T) {
	// Omitting source settings still enables the default startup gate; an
	// invalid policy must not release dependent processes.
	t.Parallel()
	profile := &ptpv1.PtpProfile{Name: utils.ToPtr("test"), PtpSettings: map[string]string{"clockType": TBC}}
	env := ptpProcessEnv{nodeProfile: profile, clockType: event.TBC, topology: &ProfileTopology{}}
	require.Equal(t, process.OnSourceQualified{ConfigName: "ptp4l.0.config"}, phc2sysOffsetStartCondition(env), "omitted source settings still gate startup on qualification")
	profile.PtpClockThreshold = &ptpv1.PtpClockThreshold{PtpSourceQualifiedSamples: utils.ToPtr(int64(1))}
	cond := ts2phcConditionsForTBC(&ptpProcess{}, env)[process.ActionStart].(process.StateAwareCondition)
	stats := process.EventStats{SourceQualified: map[string]bool{"ptp4l.0.config": true}}
	require.True(t, cond.MetByCurrentState(nil, nil, stats), "no phc2sys configured means no synthetic lock prerequisite")
	profile.PtpClockThreshold.PtpSourceQualifiedSamples = utils.ToPtr(int64(0))
	require.IsType(t, process.Never{}, phc2sysOffsetStartCondition(env), "invalid policy fails closed")
	require.IsType(t, process.Never{}, ts2phcConditionsForTBC(&ptpProcess{}, env)[process.ActionStart])
}

func TestSourceQualificationDefaultConfiguration(t *testing.T) {
	t.Parallel()
	profile := &ptpv1.PtpProfile{Name: utils.ToPtr("default-policy"), PtpSettings: map[string]string{"clockType": TBC}}
	cm := clockmgr.Init("test", make(chan event.Event), nil, nil, nil, nil)
	clk, err := clock.NewTBC("ptp4l.0.config", cm.GetUtcOffset, &pmc.MockClient{}, "ptp4l.1.config")
	require.NoError(t, err)
	require.NoError(t, cm.AddClock(clk))
	p := &ptpProcess{
		ExecProcess: ExecProcess{configName: "ptp4l.0.config"}, nodeProfile: profile,
		tBCAttributes: tBCProcessAttributes{trIfaceNames: []string{"tr0"}},
		dn:            &Daemon{processManager: &ProcessManager{clockMgr: cm}},
	}
	policy, err := resolveSourceQualificationPolicy(profile)
	require.NoError(t, err)
	require.True(t, policy.applicable)
	require.NotPanics(t, func() { err = p.configureSourceQualification(policy) })
	require.NoError(t, err)
	require.NotNil(t, p.sourceQualification, "qualification does not require source settings or HardwareConfig")
	require.Nil(t, profile.PtpClockThreshold, "default resolution must not mutate the profile")
}

func TestSourceQualificationPropagatesPluginFailure(t *testing.T) {
	t.Parallel()
	profile := &ptpv1.PtpProfile{Name: utils.ToPtr("plugin-failure"), PtpSettings: map[string]string{"clockType": TBC},
		PtpClockThreshold: &ptpv1.PtpClockThreshold{PtpSourceQualifiedSamples: utils.ToPtr(int64(1))}}
	p := &ptpProcess{nodeProfile: profile, tBCAttributes: tBCProcessAttributes{trIfaceNames: []string{"tr0"}},
		dn: &Daemon{processManager: &ProcessManager{clockMgr: clockmgr.Init("test", make(chan event.Event), nil, nil, nil, nil)}},
		pm: &plugin.PluginManager{Plugins: map[string]*plugin.Plugin{
			"failing": {AfterRunPTPCommand: func(_ *interface{}, _ *ptpv1.PtpProfile, _ string) error {
				return errors.New("pin command failed")
			}},
		}},
	}
	clk, err := clock.NewTBC(p.configName, p.dn.processManager.clockMgr.GetUtcOffset, &pmc.MockClient{}, "ptp4.1.config")
	require.NoError(t, err)
	require.NoError(t, p.dn.processManager.clockMgr.AddClock(clk))
	policy, err := resolveSourceQualificationPolicy(profile)
	require.NoError(t, err)
	require.NoError(t, p.configureSourceQualification(policy))
	require.ErrorContains(t, p.applySourceCondition(true), "pin command failed")
	require.ErrorContains(t, p.applySourceCondition(false), "pin command failed")
}

func TestSourceThresholdPassthrough(t *testing.T) {
	t.Parallel()
	p := &ptpv1.PtpProfile{PtpClockThreshold: &ptpv1.PtpClockThreshold{
		HoldOverTimeout: 5, MaxOffsetThreshold: 100,
		PtpSourceQualifiedThreshold: utils.ToPtr(int64(20)), PtpSourceDisqualifiedThreshold: utils.ToPtr(int64(40)),
		PtpSourceQualifiedSamples: utils.ToPtr(int64(2)), PtpSourceDisqualifiedSamples: utils.ToPtr(int64(3)), PtpSourceUseS3: true,
	}}
	got := getPTPThreshold(p)
	require.Equal(t, p.PtpClockThreshold, got)
	*got.PtpSourceQualifiedSamples = 9
	require.EqualValues(t, 2, *p.PtpClockThreshold.PtpSourceQualifiedSamples, "resolved settings must not mutate API input")
}

func TestSourceQualificationParsedPipeline(t *testing.T) {
	// The real metrics adapter uses shared metric/offset maps; keep this test
	// sequential like the existing parser-to-daemon integration tests.
	// Parsed role/servo lines must drive qualification and the matching hooks;
	// unrelated log lines must not replay the last offset as a new sample.
	InitializeOffsetMaps()
	profile := &ptpv1.PtpProfile{Name: utils.ToPtr("qualified"), PtpSettings: map[string]string{"clockType": TBC},
		PtpClockThreshold: &ptpv1.PtpClockThreshold{MaxOffsetThreshold: 100, PtpSourceQualifiedThreshold: utils.ToPtr(int64(20)), PtpSourceDisqualifiedThreshold: utils.ToPtr(int64(40)), PtpSourceQualifiedSamples: utils.ToPtr(int64(2))}}
	events := make(chan event.Event, 20)
	cm := clockmgr.Init("node", events, nil, nil, nil, nil)
	clk, err := clock.NewTBC("ptp4l.0.config", cm.GetUtcOffset, &pmc.MockClient{}, "ptp4.1.config")
	require.NoError(t, err)
	require.NoError(t, cm.AddClock(clk))
	var hooks []string
	plugins := &plugin.PluginManager{Plugins: map[string]*plugin.Plugin{
		"observer": {AfterRunPTPCommand: func(_ *interface{}, _ *ptpv1.PtpProfile, command string) error {
			hooks = append(hooks, command)
			return nil
		}},
	}}
	p := &ptpProcess{
		ExecProcess: ExecProcess{name: event.Ptp4lProcessName, configName: "ptp4l.0.config", messageTag: "[ptp4l.0.config:{level}]", eventCh: events},
		nodeProfile: profile, clockType: event.TBC, logParser: parser.NewPTP4LExtractor(), ptpClockThreshold: getPTPThreshold(profile),
		ifaces: config.IFaces{{Name: "tr0"}}, pm: plugins,
		dn:            &Daemon{processManager: &ProcessManager{clockMgr: cm}},
		tBCAttributes: tBCProcessAttributes{trPortsConfigFile: "ptp4l.0.config", trIfaceNames: []string{"tr0"}},
	}
	policy, err := resolveSourceQualificationPolicy(profile)
	require.NoError(t, err)
	require.NoError(t, p.configureSourceQualification(policy))
	startQualificationClock(t, cm, p)
	readiness := func() bool {
		return qualificationSnapshot(t, p, cm).SourceQualified[p.configName]
	}
	p.processOutput("ptp4l[4268779.809]: [ptp4l.0.config] port 1: UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED")
	line := "ptp4l[365195.391]: [ptp4l.0.config] master offset -10 s2 freq -3972 path delay 89"
	require.Equal(t, line, p.processOutput(line))
	require.False(t, readiness())
	p.processOutput("unrelated diagnostic")
	require.False(t, readiness(), "unrelated logs cannot count cached offsets")
	p.processOutput(line)
	require.True(t, readiness(), "fresh samples qualify independently of the legacy threshold/filter")
	p.processOutput("another unrelated diagnostic")
	require.True(t, readiness(), "without a new snapshot, retain the last evaluated readiness")
	p.processOutput("ptp4l[4268780.809]: [ptp4l.0.config] port 1: SLAVE to MASTER on ANNOUNCE_RECEIPT_TIMEOUT_EXPIRES")
	require.True(t, readiness())
	p.processOutput("ptp4l[4268780.810]: [ptp4l.0.config] selected local clock b4e9b8.fffe.5ec390 as best master")
	require.False(t, readiness())
	p.observeSource("", &event.PTPSourceObservation{SourceLost: true})
	require.False(t, readiness())
	require.Equal(t, []string{"tbc-ho-entry", "tbc-ho-exit", "tbc-ho-entry"}, hooks)
	policy.config.UseS3 = true
	require.ErrorContains(t, p.configureSourceQualification(policy), "requires HardwareConfig")
}

// attachQualificationClock connects a test process without reading a profile.
func attachQualificationClock(t *testing.T, p *ptpProcess, policy utils.QualificationConfig) *clockmgr.ClockManager {
	t.Helper()
	cm := clockmgr.Init("test", p.eventCh, nil, nil, nil, nil)
	clk, err := clock.NewTBC(p.configName, cm.GetUtcOffset, &pmc.MockClient{}, "ptp4.1.config")
	require.NoError(t, err)
	require.NoError(t, cm.AddClock(clk))
	generation, err := cm.ConfigureSourceQualification(p.configName, p.tBCAttributes.trIfaceNames, policy, p.applySourceCondition)
	require.NoError(t, err)
	p.sourceQualification = &sourceQualificationRuntime{generation: generation}
	startQualificationClock(t, cm, p)
	return cm
}

func sourceInputPlugin(apply func(bool) error) *plugin.PluginManager {
	return &plugin.PluginManager{Plugins: map[string]*plugin.Plugin{
		"source-input": {AfterRunPTPCommand: func(_ *interface{}, _ *ptpv1.PtpProfile, command string) error {
			switch command {
			case tbcHoldoverEntryHook:
				return apply(false)
			case tbcHoldoverExitHook:
				return apply(true)
			}
			return nil
		}},
	}}
}

var qualificationTestBarriers sync.Map

func qualificationTestBarrier(events chan event.Event) chan struct{} {
	barrier, _ := qualificationTestBarriers.LoadOrStore(events, make(chan struct{}, 1))
	return barrier.(chan struct{})
}

// startQualificationClock processes observations before signalling the test barrier.
func startQualificationClock(t *testing.T, cm *clockmgr.ClockManager, p *ptpProcess) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	events := p.eventCh
	barrier := qualificationTestBarrier(events)
	pm := &ProcessManager{clockMgr: cm, process: []process.Process{p}}
	if p.dn == nil {
		p.dn = &Daemon{}
	}
	p.dn.processManager = pm
	p.sourceQualification.ctx = ctx
	go func() {
		defer close(done)
		for {
			select {
			case ev, ok := <-events:
				if !ok {
					return
				}
				cm.ProcessEvent(ev)
				if ev.Source == event.MONITORING {
					select {
					case barrier <- struct{}{}:
					case <-ctx.Done():
						return
					}
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done; qualificationTestBarriers.Delete(events) })
	t.Cleanup(cm.GetClock(p.configName).(*clock.TBC).DrainSourceActions)
}

func waitForQualificationSnapshot(ctx context.Context, p *ptpProcess, cm *clockmgr.ClockManager) (process.EventStats, error) {
	barrier := qualificationTestBarrier(p.eventCh)
	select {
	case p.eventCh <- event.Event{Source: event.MONITORING, CfgName: p.configName, Data: &event.PTPSourceObservation{}}:
	case <-ctx.Done():
		return process.EventStats{}, fmt.Errorf("send snapshot barrier: %w", ctx.Err())
	}
	select {
	case <-barrier:
	case <-ctx.Done():
		return process.EventStats{}, fmt.Errorf("wait for snapshot barrier: %w", ctx.Err())
	}
	select {
	case stats := <-cm.StatsUpdatesCh():
		return stats, nil
	case <-ctx.Done():
		return process.EventStats{}, fmt.Errorf("wait for clock snapshot: %w", ctx.Err())
	}
}

// qualificationSnapshot waits for both clock evaluation and queued input actions.
func qualificationSnapshot(t *testing.T, p *ptpProcess, cm *clockmgr.ClockManager) process.EventStats {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stats, err := waitForQualificationSnapshot(ctx, p, cm)
	require.NoError(t, err)
	cm.GetClock(p.configName).(*clock.TBC).WaitSourceActions()
	return stats
}

func TestSourceQualificationHardwareDoesNotBlockEventPipeline(t *testing.T) {
	// The process and clock managers use separate channels; a blocked enable
	// must not delay the scanner or a subsequent disqualification.
	in := make(chan event.Event, 20)
	out := make(chan event.Event, 20)
	cm := clockmgr.Init("test", out, nil, nil, nil, nil)
	clk, err := clock.NewTBC("ptp4l.0.config", cm.GetUtcOffset, &pmc.MockClient{}, "ptp4.1.config")
	require.NoError(t, err)
	require.NoError(t, cm.AddClock(clk))
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	scanDone := make(chan struct{})
	calls := make(chan bool, 4)
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	p := &ptpProcess{ExecProcess: ExecProcess{name: event.Ptp4lProcessName, configName: "ptp4l.0.config", eventCh: in}, nodeProfile: &ptpv1.PtpProfile{},
		tBCAttributes:       tBCProcessAttributes{trIfaceNames: []string{"tr0"}},
		sourceQualification: &sourceQualificationRuntime{ctx: ctx},
		pm: sourceInputPlugin(func(qualified bool) error {
			calls <- qualified
			if qualified {
				close(started)
				<-release
			}
			return nil
		})}
	generation, err := cm.ConfigureSourceQualification("ptp4l.0.config", []string{"tr0"}, utils.QualificationConfig{
		QualifiedThreshold: 100, DisqualifiedThreshold: 200, QualifiedSamples: 1, DisqualifiedSamples: 1}, p.applySourceCondition)
	require.NoError(t, err)
	p.sourceQualification.generation = generation
	pm := &ProcessManager{process: []process.Process{p}, eventsIn: in, eventsOut: out, clockMgr: cm, statsIn: cm.StatsUpdatesCh()}
	p.dn = &Daemon{processManager: pm}
	pmDone := make(chan struct{})
	cmDone := make(chan struct{})
	go func() { defer close(pmDone); pm.processEvents(ctx) }()
	go func() { defer close(cmDone); cm.ProcessEvents(ctx) }()
	t.Cleanup(func() { finish(); cancel(); <-scanDone; <-pmDone; <-cmDone })
	go func() {
		defer close(scanDone)
		p.forwardSourceData(nil, &parser.PTPEvent{Iface: "tr0", Role: parserconstants.PortRoleSlave})
		p.forwardSourceData(&parser.Metrics{Iface: "master", Offset: 10, ServoState: "s2"}, nil)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("hardware action did not start")
	}
	select {
	case <-scanDone:
	case <-time.After(time.Second):
		t.Fatal("scanner waited for the hardware action")
	}
	// Other observations must reach the clock while hardware is blocked.
	in <- event.Event{Source: event.PTP4l, CfgName: p.configName, IFace: "tr0", Data: &event.PTPSourceObservation{
		Generation: generation, ServoState: "s2", Offset: 250}}
	require.Eventually(t, func() bool {
		result, exists := cm.SourceQualification(p.configName)
		return exists && !result.Qualified
	}, time.Second, time.Millisecond, "hardware action blocked the event pipeline")
	finish()
	require.Eventually(t, func() bool { return len(calls) == 3 }, time.Second, time.Millisecond)
	require.Equal(t, []bool{false, true, false}, []bool{<-calls, <-calls, <-calls})
	closed := make(chan struct{})
	go func() { cm.RemoveAllClocks(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("teardown did not join the hardware action")
	}
}

func TestSourceQualificationShutdownSkipsObservations(t *testing.T) {
	// A cancelled publisher must return without queueing a source-loss event.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := &ptpProcess{ExecProcess: ExecProcess{eventCh: make(chan event.Event, 1)}, sourceQualification: &sourceQualificationRuntime{ctx: ctx}}
	done := make(chan struct{})
	go func() { p.observeSource("", &event.PTPSourceObservation{SourceLost: true}); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scanner remained blocked after its consumer stopped")
	}
	require.Empty(t, p.eventCh)
}

func TestSourceQualificationDropsWhenEventChannelFull(t *testing.T) {
	// Neither an unbuffered channel without a receiver nor a full buffer may
	// block the producer or invoke hardware actions.
	for _, tc := range []struct {
		name     string
		capacity int
	}{{"unbuffered without receiver", 0}, {"full buffered channel", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			applied := make(chan bool, 1)
			p := &ptpProcess{ExecProcess: ExecProcess{name: event.Ptp4lProcessName, configName: "ptp4l.0.config", eventCh: make(chan event.Event, tc.capacity)},
				sourceQualification: &sourceQualificationRuntime{ctx: ctx}, pm: sourceInputPlugin(func(value bool) error { applied <- value; return nil })}
			if tc.capacity > 0 {
				p.eventCh <- event.Event{}
			}
			done := make(chan struct{})
			go func() { p.observeSource("tr0", &event.PTPSourceObservation{ServoState: "s2", Offset: 10}); close(done) }()
			t.Cleanup(func() { cancel(); <-done })
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("full event channel blocked source forwarding")
			}
			require.Len(t, p.eventCh, tc.capacity, "a dropped observation must not replace pending events")
			require.Empty(t, applied, "dropped observations must not apply hardware changes")
		})
	}
}

func TestCriticalSourceDeliveryWithFullQueue(t *testing.T) {
	for _, tc := range []struct {
		name        string
		observation event.PTPSourceObservation
	}{
		{"local clock", event.PTPSourceObservation{SourceLost: true}},
		{"selected port", event.PTPSourceObservation{PortRole: utils.ToPtr(parserconstants.PortRoleSlave)}},
	} {
		for _, mode := range []string{"drain", "cancel", "process exit"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					events := make(chan event.Event, 1)
					cm := clockmgr.Init("test", events, nil, nil, nil, nil)
					clk, err := clock.NewTBC("ptp4l.0.config", cm.GetUtcOffset, &pmc.MockClient{}, "")
					require.NoError(t, err)
					require.NoError(t, cm.AddClock(clk))
					generation, err := cm.ConfigureSourceQualification("ptp4l.0.config", []string{"tr0"}, utils.QualificationConfig{
						QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 1, DisqualifiedSamples: 1,
					}, nil)
					require.NoError(t, err)
					p := &ptpProcess{ExecProcess: ExecProcess{name: event.Ptp4lProcessName, configName: "ptp4l.0.config", eventCh: events},
						sourceQualification: &sourceQualificationRuntime{}, dn: &Daemon{processManager: &ProcessManager{clockMgr: cm}}}
					p.sourceQualification.start(ctx, generation)
					events <- event.Event{CfgName: "pending"}
					done := make(chan struct{})
					observation := tc.observation
					go func() { p.observeSource("tr0", &observation); close(done) }()
					synctest.Wait()
					select {
					case <-done:
						t.Fatal("a full queue must not discard a one-shot source decision")
					default:
					}
					switch mode {
					case "drain":
						<-events
					case "cancel":
						cancel()
					case "process exit":
						p.finishSourceRun()
					}
					synctest.Wait()
					select {
					case <-done:
					default:
						t.Fatal("source publisher remained blocked")
					}
					if mode == "drain" {
						got := (<-events).Data.(*event.PTPSourceObservation)
						require.Equal(t, tc.observation.SourceLost, got.SourceLost)
						require.Equal(t, tc.observation.PortRole, got.PortRole)
						require.Equal(t, generation, got.Generation)
					} else {
						require.Equal(t, "pending", (<-events).CfgName)
					}
				})
			})
		}
	}
	t.Run("ordered decisions", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			events := make(chan event.Event, 1)
			p := &ptpProcess{ExecProcess: ExecProcess{name: event.Ptp4lProcessName, eventCh: events},
				tBCAttributes: tBCProcessAttributes{trIfaceNames: []string{"tr1"}}, sourceQualification: &sourceQualificationRuntime{}}
			p.sourceQualification.start(ctx, 1)
			events <- event.Event{CfgName: "pending"}
			done := make(chan struct{})
			go func() {
				p.forwardSourceData(nil, &parser.PTPEvent{LocalClockSelected: true})
				p.forwardSourceData(nil, &parser.PTPEvent{Iface: "tr1", Role: parserconstants.PortRoleSlave})
				close(done)
			}()
			synctest.Wait()
			<-events
			synctest.Wait()
			require.True(t, (<-events).Data.(*event.PTPSourceObservation).SourceLost)
			synctest.Wait()
			require.Equal(t, parserconstants.PortRoleSlave, *(<-events).Data.(*event.PTPSourceObservation).PortRole)
			<-done
		})
	})
}
